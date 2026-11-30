package main

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"
)

var appCaller = caller{delegated: true, principal: "user-1 via app.notes"}

func TestURLAndPortsAreValidatedAndKept(t *testing.T) {
	s := newTestService(t)
	in := helperInput("local.web", "sleep")
	in.URL = "http://127.0.0.1:3000/"
	in.Ports = []PortSpec{{Port: 3000}, {Port: 5353, Protocol: "UDP"}}
	rec, err := s.register(in)
	if err != nil {
		t.Fatal(err)
	}
	if rec.Spec.URL != "http://127.0.0.1:3000/" || len(rec.Spec.Ports) != 2 || rec.Spec.Ports[0] != (PortSpec{3000, "tcp"}) || rec.Spec.Ports[1] != (PortSpec{5353, "udp"}) {
		t.Fatalf("spec = %+v", rec.Spec)
	}
	for _, bad := range []registerInput{
		func() registerInput { b := helperInput("local.b1", "sleep"); b.URL = "file:///etc/passwd"; return b }(),
		func() registerInput { b := helperInput("local.b2", "sleep"); b.URL = "javascript:alert(1)"; return b }(),
		func() registerInput { b := helperInput("local.b3", "sleep"); b.Ports = []PortSpec{{Port: 0}}; return b }(),
		func() registerInput {
			b := helperInput("local.b4", "sleep")
			b.Ports = []PortSpec{{Port: 80, Protocol: "sctp"}}
			return b
		}(),
		func() registerInput {
			b := helperInput("local.b5", "sleep")
			b.Ports = []PortSpec{{Port: 80}, {Port: 80, Protocol: "tcp"}}
			return b
		}(),
	} {
		if _, err := s.register(bad); code(err) != "WORKLOAD_ID_INVALID" {
			t.Fatalf("%s was registered: %v", bad.WorkloadID, err)
		}
	}
	clear := ""
	none := []PortSpec{}
	if rec, err := s.update(updateInput{WorkloadID: "local.web", URL: &clear, Ports: &none}); err != nil || rec.Spec.URL != "" || len(rec.Spec.Ports) != 0 {
		t.Fatalf("clearing url and ports = %+v %v", rec, err)
	}
	// The CLI sends ports as "3000" or "53/udp".
	var parsed registerInput
	if err := json.Unmarshal([]byte(`{"ports":["3000","53/udp",{"port":8080,"protocol":"tcp"}]}`), &parsed); err != nil || len(parsed.Ports) != 3 || parsed.Ports[1] != (PortSpec{53, "udp"}) {
		t.Fatalf("parsed ports = %+v %v", parsed.Ports, err)
	}
}

// DD-43: register and an update that changes what runs are T3 — an app or
// agent is refused; renaming, ports, the address and restart policy are not.
func TestDelegatedCallerNeedsApprovalForWhatRuns(t *testing.T) {
	s := newTestService(t)
	if _, err := s.registerAs(helperInput("local.app", "sleep"), appCaller); code(err) != "WORKLOAD_APPROVAL_REQUIRED" {
		t.Fatalf("delegated register = %v", err)
	}
	if _, err := s.register(helperInput("local.app", "sleep")); err != nil {
		t.Fatal(err)
	}
	args, dir, env := []string{"--evil"}, os.TempDir(), []string{"LD_PRELOAD=/tmp/x.so"}
	for name, in := range map[string]updateInput{
		"args":         {WorkloadID: "local.app", Args: &args},
		"working_dir":  {WorkloadID: "local.app", WorkingDir: &dir},
		"env":          {WorkloadID: "local.app", EnvOverride: &env},
		"env_snapshot": {WorkloadID: "local.app", Snapshot: map[string]string{"PATH": "/tmp"}},
	} {
		if _, err := s.updateAs(in, appCaller); code(err) != "WORKLOAD_APPROVAL_REQUIRED" {
			t.Fatalf("delegated update of %s = %v", name, err)
		}
	}
	name, address, policy := "노트", "http://127.0.0.1:8080", RestartOnFailure
	ports := []PortSpec{{Port: 8080}}
	rec, err := s.updateAs(updateInput{WorkloadID: "local.app", DisplayName: &name, URL: &address, Restart: &policy, Ports: &ports}, appCaller)
	if err != nil || rec.DisplayName != "노트" || rec.Spec.URL != address {
		t.Fatalf("delegated T1 update = %+v %v", rec, err)
	}
	if rec.Spec.Args == nil || len(rec.Spec.Args) != 0 {
		t.Fatalf("args changed: %v", rec.Spec.Args)
	}
}

// A start is T1, but an app may not start a program whose file changed since
// it was registered; a person (CLI) still starts it and sees drift reported.
func TestDelegatedStartRefusesDriftedExecutable(t *testing.T) {
	s := newTestService(t)
	in := helperInput("local.drift", "sleep")
	in.ExecPath = copyExec(t)
	if _, err := s.register(in); err != nil {
		t.Fatal(err)
	}
	if _, err := s.startAs(context.Background(), "local.drift", appCaller); err != nil {
		t.Fatalf("delegated start without drift = %v", err)
	}
	// A restart is T1: an app may restart an unchanged program.
	if _, err := s.restartAs(context.Background(), "local.drift", time.Second, appCaller); err != nil {
		t.Fatalf("delegated restart without drift = %v", err)
	}
	if mustGet(t, s, "local.drift").Status != StatusRunning {
		t.Fatal("delegated restart did not leave the program running")
	}
	if _, err := s.stop("local.drift", time.Second); err != nil {
		t.Fatal(err)
	}
	// Tamper by putting a changed file in place instead of writing into the
	// old one: Linux can keep a just-reaped program's file busy for a moment
	// (ETXTBSY), and a replaced file is just as much a drift.
	data, err := os.ReadFile(in.ExecPath)
	if err != nil {
		t.Fatal(err)
	}
	tampered := in.ExecPath + ".new"
	if err := os.WriteFile(tampered, append(data, "tampered"...), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tampered, in.ExecPath); err != nil {
		t.Fatal(err)
	}
	if _, err := s.startAs(context.Background(), "local.drift", appCaller); code(err) != "WORKLOAD_EXEC_DRIFT" {
		t.Fatalf("delegated start after drift = %v", err)
	}
	if _, err := s.restartAs(context.Background(), "local.drift", time.Second, appCaller); code(err) != "WORKLOAD_EXEC_DRIFT" {
		t.Fatalf("delegated restart after drift = %v", err)
	}
	if mustGet(t, s, "local.drift").Status == StatusRunning {
		t.Fatal("a refused start left the program running")
	}
	if _, err := s.startAs(context.Background(), "local.drift", caller{principal: "user-1"}); err != nil {
		t.Fatalf("a person's start after drift = %v", err)
	}
	if !mustGet(t, s, "local.drift").Source.Drift {
		t.Fatal("drift not reported")
	}
}

// B-12: a declared port that is taken refuses the start before anything
// runs, naming the holders; a holder that is one of this module's programs
// is named as that workload.
func TestStartRefusesATakenPort(t *testing.T) {
	s := newTestService(t)
	if _, err := s.register(helperInput("local.first", "sleep")); err != nil {
		t.Fatal(err)
	}
	first, err := s.start("local.first")
	if err != nil {
		t.Fatal(err)
	}
	s.probe = func(_ context.Context, port PortSpec) portAnswer {
		if port.Port == 3000 && port.Protocol == "tcp" {
			return portAnswer{Taken: true, ProcessKnown: true, Holders: []portHolder{{PID: first.Instance.PID, ProcessName: "helper"}, {PID: 4242, ProcessName: "node"}}}
		}
		return portAnswer{Holders: []portHolder{}, ProcessKnown: true}
	}
	in := helperInput("local.second", "sleep")
	in.Ports = []PortSpec{{Port: 4000}, {Port: 3000}}
	if _, err := s.register(in); err != nil {
		t.Fatal(err)
	}
	_, err = s.start("local.second")
	ae, ok := err.(*apiError)
	if !ok || ae.Status != 409 || ae.Code != "WORKLOAD_PORT_UNAVAILABLE" || ae.Details["port"] != 3000 || ae.Details["protocol"] != "tcp" || ae.Details["process_known"] != true {
		t.Fatalf("taken port = %#v", err)
	}
	holders := ae.Details["holders"].([]portHolder)
	if len(holders) != 2 || holders[0].Owner == nil || holders[0].Owner.Kind != "workload" || holders[0].Owner.ID != "local.first" || holders[1].Owner != nil {
		t.Fatalf("holders = %+v", holders)
	}
	if status := mustGet(t, s, "local.second").Status; status != StatusStopped {
		t.Fatalf("status after refusal = %s", status)
	}

	// The error body carries the conflict for a GUI to show.
	srv := httptest.NewServer(newOperationsHandler(s, "test"))
	defer srv.Close()
	response, err := http.Post(srv.URL+apiBase+"/workloads/local.second/start", "application/json", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	var body struct {
		Error struct {
			Code         string       `json:"code"`
			Port         int          `json:"port"`
			Protocol     string       `json:"protocol"`
			Holders      []portHolder `json:"holders"`
			ProcessKnown bool         `json:"process_known"`
		} `json:"error"`
	}
	if response.StatusCode != 409 || json.NewDecoder(response.Body).Decode(&body) != nil || body.Error.Code != "WORKLOAD_PORT_UNAVAILABLE" || body.Error.Port != 3000 || len(body.Error.Holders) != 2 {
		t.Fatalf("HTTP answer = %d %+v", response.StatusCode, body)
	}
}

func TestHTTPCallerHeadersDecideDelegation(t *testing.T) {
	s := newTestService(t)
	srv := httptest.NewServer(newOperationsHandler(s, "test"))
	defer srv.Close()
	exe, _ := os.Executable()
	body := `{"workload_id":"local.h","exec_path":` + strconv.Quote(exe) + `}`
	for name, header := range map[string][2]string{
		"local app":  {"X-Terra-Delegate", "app.notes"},
		"remote app": {"X-Terra-Principal", "user-1 via app.notes"},
	} {
		request, _ := http.NewRequest(http.MethodPost, srv.URL+apiBase+"/workloads", strings.NewReader(body))
		request.Header.Set(header[0], header[1])
		response, err := http.DefaultClient.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		response.Body.Close()
		if response.StatusCode != 403 {
			t.Fatalf("%s register = %d", name, response.StatusCode)
		}
	}
	request, _ := http.NewRequest(http.MethodPost, srv.URL+apiBase+"/workloads", strings.NewReader(body))
	request.Header.Set("X-Terra-Principal", "user-1")
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != 201 {
		t.Fatalf("a person's register = %d", response.StatusCode)
	}
}

func TestBindProbeSeesATakenPort(t *testing.T) {
	listener, err := net.Listen("tcp", ":0")
	if err != nil {
		t.Fatal(err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	if answer := bindProbe(PortSpec{Port: port, Protocol: "tcp"}); !answer.Taken || answer.ProcessKnown || answer.Holders == nil {
		t.Fatalf("held port = %+v", answer)
	}
	listener.Close()
	if answer := bindProbe(PortSpec{Port: port, Protocol: "tcp"}); answer.Taken {
		t.Fatalf("released port = %+v", answer)
	}
}

func TestUsageIsARateSinceTheLastReading(t *testing.T) {
	cpu := 2 * time.Second
	sampler := newUsageSampler(func(pid int) (time.Duration, uint64, error) { return cpu, 64 << 20, nil })
	clock := time.Date(2026, 12, 1, 9, 0, 10, 0, time.UTC)
	sampler.now = func() time.Time { return clock }
	first := sampler.measure(7, clock.Add(-10*time.Second))
	if first.CPUPercent == nil || *first.CPUPercent != 20 || first.RSSBytes == nil || *first.RSSBytes != 64<<20 {
		t.Fatalf("first reading = %+v", first)
	}
	clock = clock.Add(2 * time.Second)
	cpu += time.Second
	if second := sampler.measure(7, time.Time{}); second.CPUPercent == nil || *second.CPUPercent != 50 {
		t.Fatalf("second reading = %v", second.CPUPercent)
	}
	broken := newUsageSampler(func(int) (time.Duration, uint64, error) { return 0, 0, errUsageUnavailable })
	if unknown := broken.measure(7, clock); unknown.CPUPercent != nil || unknown.RSSBytes != nil {
		t.Fatalf("unmeasurable = %+v", unknown)
	}
}

// The real reader measures this process.
func TestProcessUsageReadsThisProcess(t *testing.T) {
	cpu, rss, err := processUsage(os.Getpid())
	if err == errUsageUnavailable {
		t.Skip("no usage reader on this platform")
	}
	if err != nil || rss == 0 || cpu < 0 {
		t.Fatalf("usage = %v %d %v", cpu, rss, err)
	}
}

func TestStatusCarriesUsageWhileRunning(t *testing.T) {
	s := newTestService(t)
	s.usage = newUsageSampler(func(int) (time.Duration, uint64, error) { return time.Second, 1 << 20, nil })
	if _, err := s.register(helperInput("local.u", "sleep")); err != nil {
		t.Fatal(err)
	}
	if usage := s.usageOf(mustGet(t, s, "local.u")); usage != nil {
		t.Fatalf("stopped usage = %+v", usage)
	}
	if _, err := s.start("local.u"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "running", func() bool { return mustGet(t, s, "local.u").Status == StatusRunning })
	usage := s.usageOf(mustGet(t, s, "local.u"))
	if usage == nil || usage.RSSBytes == nil || *usage.RSSBytes != 1<<20 {
		t.Fatalf("running usage = %+v", usage)
	}
}
