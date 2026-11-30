package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/StellaxiaLab/terra-sdk/modulert"
	modulesdk "github.com/StellaxiaLab/terra-sdk/modulesdk"
)

// PortSpec is one port a program says it listens on (Spec.ports[]). The
// module checks it is free before a start (B-12, FR-LC13).
type PortSpec struct {
	Port     int    `json:"port"`
	Protocol string `json:"protocol"`
}

const (
	protocolTCP = "tcp"
	protocolUDP = "udp"
	// maxDeclaredPorts bounds one registration's list.
	maxDeclaredPorts = 32
)

// normalizePorts validates a declared port list and fills the default
// protocol (tcp).
func normalizePorts(in []PortSpec) ([]PortSpec, error) {
	if len(in) > maxDeclaredPorts {
		return nil, errf(400, "WORKLOAD_ID_INVALID", "at most %d ports may be declared", maxDeclaredPorts)
	}
	out := make([]PortSpec, 0, len(in))
	seen := map[string]bool{}
	for _, p := range in {
		protocol := strings.ToLower(strings.TrimSpace(p.Protocol))
		if protocol == "" {
			protocol = protocolTCP
		}
		if protocol != protocolTCP && protocol != protocolUDP {
			return nil, errf(400, "WORKLOAD_ID_INVALID", "port protocol %q must be tcp or udp", p.Protocol)
		}
		if p.Port < 1 || p.Port > 65535 {
			return nil, errf(400, "WORKLOAD_ID_INVALID", "port %d must be 1-65535", p.Port)
		}
		key := protocol + "/" + strconv.Itoa(p.Port)
		if seen[key] {
			return nil, errf(400, "WORKLOAD_ID_INVALID", "port %s is declared twice", key)
		}
		seen[key] = true
		out = append(out, PortSpec{Port: p.Port, Protocol: protocol})
	}
	return out, nil
}

// parsePortFlags reads the CLI's "3000", "3000/tcp", "53/udp" forms, which
// arrive as strings; JSON objects pass through unchanged.
func (p *PortSpec) UnmarshalJSON(data []byte) error {
	var text string
	if json.Unmarshal(data, &text) == nil {
		number, protocol, _ := strings.Cut(strings.TrimSpace(text), "/")
		port, err := strconv.Atoi(number)
		if err != nil {
			return fmt.Errorf("port %q must be <n> or <n>/<tcp|udp>", text)
		}
		*p = PortSpec{Port: port, Protocol: protocol}
		return nil
	}
	type plain PortSpec
	var decoded plain
	if err := json.Unmarshal(data, &decoded); err != nil {
		return err
	}
	*p = PortSpec(decoded)
	return nil
}

// portOwner and portHolder are terra.daemon.ports.get's holder shape.
type portOwner struct {
	Kind string `json:"kind"`
	ID   string `json:"id"`
	Name string `json:"name"`
}

type portHolder struct {
	PID         int        `json:"pid"`
	ProcessName string     `json:"process_name,omitempty"`
	Owner       *portOwner `json:"owner,omitempty"`
}

// portAnswer is whether a port is taken and by whom. ProcessKnown is false
// when the holders could not be read; Holders is then [] (or partial).
type portAnswer struct {
	Taken        bool
	Holders      []portHolder
	ProcessKnown bool
}

// portProbe answers one port; replaced by tests so the runner's sockets never
// decide a start.
type portProbe func(ctx context.Context, port PortSpec) portAnswer

// corePortsOperation is the Daemon op the probe asks first (declared in
// module.json permissions.coreOperations).
const corePortsOperation = "terra.daemon.ports.get"

// newPortProbe asks the Daemon (terra.daemon.ports.get) who holds a port,
// and when the Daemon cannot answer — an older Daemon without the op, no
// core channel — falls back to trying to bind the port itself, which tells
// "taken" without telling by whom.
func newPortProbe() portProbe {
	var once sync.Once
	var core *modulesdk.CoreClient
	return func(ctx context.Context, port PortSpec) portAnswer {
		once.Do(func() { core, _ = modulesdk.CoreFromEnv() })
		if core != nil {
			if answer, ok := askDaemon(ctx, core, port); ok {
				return answer
			}
		}
		return bindProbe(port)
	}
}

func askDaemon(ctx context.Context, core *modulesdk.CoreClient, port PortSpec) (portAnswer, bool) {
	input, _ := json.Marshal(map[string]any{"port": port.Port, "protocol": port.Protocol})
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	result, err := core.Invoke(ctx, modulert.CoreInvocation{OperationID: corePortsOperation, VersionRange: ">=1.0.0 <2.0.0", Input: input, TimeoutMS: 3000})
	if err != nil {
		return portAnswer{}, false
	}
	var answer struct {
		Ports []struct {
			Port         int          `json:"port"`
			Protocol     string       `json:"protocol"`
			Holders      []portHolder `json:"holders"`
			ProcessKnown bool         `json:"process_known"`
		} `json:"ports"`
		PortsKnown bool `json:"ports_known"`
	}
	if json.Unmarshal(result.Output, &answer) != nil || !answer.PortsKnown {
		return portAnswer{}, false
	}
	for _, entry := range answer.Ports {
		if entry.Port == port.Port && strings.EqualFold(entry.Protocol, port.Protocol) {
			holders := entry.Holders
			if holders == nil {
				holders = []portHolder{}
			}
			return portAnswer{Taken: true, Holders: holders, ProcessKnown: entry.ProcessKnown}, true
		}
	}
	return portAnswer{Holders: []portHolder{}, ProcessKnown: true}, true
}

// bindProbe tries the port on every address. A port it cannot bind is taken
// by someone it cannot name.
func bindProbe(port PortSpec) portAnswer {
	address := net.JoinHostPort("", strconv.Itoa(port.Port))
	if port.Protocol == protocolUDP {
		conn, err := net.ListenPacket("udp", address)
		if err != nil {
			return portAnswer{Taken: true, Holders: []portHolder{}}
		}
		conn.Close()
		return portAnswer{Holders: []portHolder{}, ProcessKnown: true}
	}
	listener, err := net.Listen("tcp", address)
	if err != nil {
		return portAnswer{Taken: true, Holders: []portHolder{}}
	}
	listener.Close()
	return portAnswer{Holders: []portHolder{}, ProcessKnown: true}
}

// checkPorts refuses a start whose declared port is taken, naming the
// holders (409 WORKLOAD_PORT_UNAVAILABLE, B-12). A holder that is one of
// this module's own programs is named as that workload.
func (s *service) checkPorts(ctx context.Context, w *Workload) error {
	if len(w.Spec.Ports) == 0 || s.probe == nil {
		return nil
	}
	for _, port := range w.Spec.Ports {
		answer := s.probe(ctx, port)
		if !answer.Taken {
			continue
		}
		holders := s.nameWorkloadHolders(answer.Holders)
		return &apiError{Status: 409, Code: "WORKLOAD_PORT_UNAVAILABLE",
			Message: fmt.Sprintf("%s declares %s port %d, which is already in use", w.WorkloadID, port.Protocol, port.Port),
			Details: map[string]any{"port": port.Port, "protocol": port.Protocol, "holders": holders, "process_known": answer.ProcessKnown}}
	}
	return nil
}

func (s *service) nameWorkloadHolders(holders []portHolder) []portHolder {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]portHolder, 0, len(holders))
	for _, holder := range holders {
		for _, e := range s.entries {
			if e.w.Instance != nil && e.w.Instance.PID == holder.PID && holder.PID > 0 {
				holder.Owner = &portOwner{Kind: "workload", ID: e.w.WorkloadID, Name: e.w.DisplayName}
			}
		}
		out = append(out, holder)
	}
	return out
}
