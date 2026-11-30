package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/StellaxiaLab/modules/leaf/lab.stellaxia.file/store"
	"github.com/StellaxiaLab/modules/leaf/lab.stellaxia.file/transfer"
	modulert "github.com/StellaxiaLab/terra-sdk/modulert"
)

type offeredFixture struct {
	handler   http.Handler
	rootsFile string
	shared    string
	readDir   string
	writeDir  string
}

// newOfferedFixture is the real handler behind the real roots-file reader: a
// granted share-0, and a roots file the test rewrites the way the Daemon does.
func newOfferedFixture(t *testing.T) *offeredFixture {
	t.Helper()
	f := &offeredFixture{shared: t.TempDir(), readDir: t.TempDir(), writeDir: t.TempDir()}
	f.rootsFile = filepath.Join(t.TempDir(), "roots.json")
	if err := os.WriteFile(filepath.Join(f.readDir, "data.csv"), []byte("a,b\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	files, err := store.NewManager([]modulert.SharedRoot{{Name: "share-0", Path: f.shared}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = files.Close() })
	transfers, err := transfer.NewManager(transfer.Options{StateDir: t.TempDir(), Store: files, ChunkSize: 8})
	if err != nil {
		t.Fatal(err)
	}
	offered := newOfferedRoots(f.rootsFile, files)
	offered.logf = func(string, ...any) {}
	f.handler = offered.handler(newOperationsHandler(files, transfers))
	f.offer(t,
		store.OfferedRoot{Name: "derra-1", Path: f.readDir, ReadOnly: true, Accounts: []string{"alice"}, OfferID: "off_a"},
		store.OfferedRoot{Name: "derra-2", Path: f.writeDir, Accounts: []string{"*"}, OfferID: "off_b"},
	)
	return f
}

func (f *offeredFixture) offer(t *testing.T, roots ...store.OfferedRoot) {
	t.Helper()
	if roots == nil {
		roots = []store.OfferedRoot{}
	}
	encoded, _ := json.Marshal(map[string]any{"schema_version": 1, "roots": roots})
	if err := os.WriteFile(f.rootsFile, encoded, 0o600); err != nil {
		t.Fatal(err)
	}
}

// as calls the handler as a principal, the way the Gateway or relay sends it.
func (f *offeredFixture) as(t *testing.T, principal, method, path string, body any) (int, map[string]any) {
	t.Helper()
	var reader *bytes.Reader
	if body != nil {
		encoded, _ := json.Marshal(body)
		reader = bytes.NewReader(encoded)
	} else {
		reader = bytes.NewReader(nil)
	}
	request := httptest.NewRequest(method, apiPrefix+path, reader)
	if principal != "" {
		request.Header.Set("X-Terra-Principal", principal)
	}
	recorder := httptest.NewRecorder()
	f.handler.ServeHTTP(recorder, request)
	decoded := map[string]any{}
	_ = json.Unmarshal(recorder.Body.Bytes(), &decoded)
	return recorder.Code, decoded
}

func rootNames(answer map[string]any) map[string]map[string]any {
	names := map[string]map[string]any{}
	roots, _ := answer["roots"].([]any)
	for _, raw := range roots {
		root := raw.(map[string]any)
		names[root["name"].(string)] = root
	}
	return names
}

func TestOfferedRootsServeTheirAccountsOnly(t *testing.T) {
	f := newOfferedFixture(t)

	if code, answer := f.as(t, "alice", "GET", "/entries?root=derra-1", nil); code != http.StatusOK || answer["count"] != float64(1) {
		t.Fatalf("alice lists derra-1 = %d %v", code, answer)
	}
	// An app acting for alice on the remote path is alice.
	if code, _ := f.as(t, "alice via lab.stellaxia.file.web", "GET", "/entries/stat?root=derra-1&path=data.csv", nil); code != http.StatusOK {
		t.Fatalf("alice via an app = %d", code)
	}
	for _, principal := range []string{"bob", ""} {
		code, answer := f.as(t, principal, "GET", "/entries/read?root=derra-1&path=data.csv", nil)
		if code != http.StatusForbidden || errorCode(answer) != "FILE_ROOT_FORBIDDEN" {
			t.Fatalf("%q reads derra-1 = %d %v", principal, code, answer)
		}
	}
	code, answer := f.as(t, "bob", "POST", "/transfers/pulls", map[string]any{"root": "derra-1", "path": "data.csv"})
	if code != http.StatusForbidden || errorCode(answer) != "FILE_ROOT_FORBIDDEN" {
		t.Fatalf("bob pulls from derra-1 = %d %v", code, answer)
	}

	// roots.list shows a caller the roots they may use, and says which are
	// read-only.
	code, answer = f.as(t, "bob", "GET", "/roots", nil)
	bobs := rootNames(answer)
	if code != http.StatusOK || len(bobs) != 2 || bobs["derra-1"] != nil || bobs["share-0"] == nil || bobs["derra-2"]["offered"] != true {
		t.Fatalf("bob's roots = %d %v", code, answer)
	}
	alices := rootNames(func() map[string]any { _, a := f.as(t, "alice", "GET", "/roots", nil); return a }())
	if len(alices) != 3 || alices["derra-1"]["read_only"] != true || alices["share-0"]["read_only"] != false || alices["share-0"]["offered"] != false {
		t.Fatalf("alice's roots = %v", alices)
	}

	// Granted roots stay open to every caller, principal or not.
	if code, _ := f.as(t, "", "POST", "/entries/mkdir", map[string]any{"root": "share-0", "path": "new"}); code != http.StatusOK {
		t.Fatalf("mkdir in share-0 without a principal = %d", code)
	}
}

func TestReadOnlyOfferedRootRefusesEveryWrite(t *testing.T) {
	f := newOfferedFixture(t)
	writes := []struct {
		method, path string
		body         any
	}{
		{"PUT", "/entries/write", map[string]any{"root": "derra-1", "path": "x.txt", "data": ""}},
		{"POST", "/entries/truncate", map[string]any{"root": "derra-1", "path": "data.csv", "size": 0}},
		{"POST", "/entries/mkdir", map[string]any{"root": "derra-1", "path": "d"}},
		{"POST", "/entries/rename", map[string]any{"root": "derra-1", "path": "data.csv", "to": "b.csv"}},
		{"DELETE", "/entries?root=derra-1&path=data.csv", nil},
		{"POST", "/transfers", map[string]any{"direction": "push", "root": "derra-1", "path": "up.bin", "size_bytes": 4, "checksum_sha256": store.Checksum([]byte("abcd")), "mode": "create"}},
	}
	for _, write := range writes {
		code, answer := f.as(t, "alice", write.method, write.path, write.body)
		if code != http.StatusForbidden || errorCode(answer) != "FILE_ROOT_READ_ONLY" {
			t.Errorf("%s %s = %d %v, want 403 FILE_ROOT_READ_ONLY", write.method, write.path, code, answer)
		}
	}
	if raw, err := os.ReadFile(filepath.Join(f.readDir, "data.csv")); err != nil || string(raw) != "a,b\n" {
		t.Fatalf("the read-only folder changed: %q %v", raw, err)
	}
	entries, _ := os.ReadDir(f.readDir)
	if len(entries) != 1 {
		t.Fatalf("the read-only folder gained entries: %v", entries)
	}
	// Reading out of it is what it is for.
	if code, _ := f.as(t, "alice", "POST", "/transfers/pulls", map[string]any{"root": "derra-1", "path": "data.csv"}); code != http.StatusAccepted {
		t.Fatalf("pull from a read-only root = %d", code)
	}
	// A read_write offer takes writes, from any account it lists.
	if code, answer := f.as(t, "bob", "POST", "/entries/mkdir", map[string]any{"root": "derra-2", "path": "out"}); code != http.StatusOK {
		t.Fatalf("mkdir in derra-2 = %d %v", code, answer)
	}
	if info, err := os.Stat(filepath.Join(f.writeDir, "out")); err != nil || !info.IsDir() {
		t.Fatalf("derra-2/out on disk: %v", err)
	}
}

// TestWithdrawnOfferIsRefusedFromTheNextCall is DD-17: no restart, and the
// call after the Daemon's write is already refused.
func TestWithdrawnOfferIsRefusedFromTheNextCall(t *testing.T) {
	f := newOfferedFixture(t)
	if code, _ := f.as(t, "bob", "GET", "/entries?root=derra-2", nil); code != http.StatusOK {
		t.Fatalf("before withdraw = %d", code)
	}
	f.offer(t, store.OfferedRoot{Name: "derra-1", Path: f.readDir, ReadOnly: true, Accounts: []string{"alice"}})
	code, answer := f.as(t, "bob", "GET", "/entries?root=derra-2", nil)
	if code != http.StatusNotFound || errorCode(answer) != "ROOT_NOT_FOUND" {
		t.Fatalf("after withdraw = %d %v", code, answer)
	}
	// A new offer appears the same way.
	f.offer(t, store.OfferedRoot{Name: "derra-3", Path: f.writeDir, Accounts: []string{"*"}})
	if code, _ := f.as(t, "bob", "GET", "/entries?root=derra-3", nil); code != http.StatusOK {
		t.Fatalf("new offer = %d", code)
	}
	if code, _ := f.as(t, "alice", "GET", "/entries?root=derra-1", nil); code != http.StatusNotFound {
		t.Fatalf("derra-1 left the file but is still served: %d", code)
	}
	// Access changes without a new name: derra-3 turned read-only.
	f.offer(t, store.OfferedRoot{Name: "derra-3", Path: f.writeDir, ReadOnly: true, Accounts: []string{"*"}})
	if code, answer := f.as(t, "bob", "POST", "/entries/mkdir", map[string]any{"root": "derra-3", "path": "again"}); errorCode(answer) != "FILE_ROOT_READ_ONLY" {
		t.Fatalf("after access change = %d %v", code, answer)
	}
	// No file is no offered roots; the granted ones stay.
	if err := os.Remove(f.rootsFile); err != nil {
		t.Fatal(err)
	}
	if code, _ := f.as(t, "bob", "GET", "/entries?root=derra-3", nil); code != http.StatusNotFound {
		t.Fatalf("with the file gone = %d", code)
	}
	if code, _ := f.as(t, "bob", "GET", "/entries?root=share-0", nil); code != http.StatusOK {
		t.Fatalf("share-0 with the file gone = %d", code)
	}
}

// TestUnreadableRootsFileClosesOfferedRoots: what the module cannot read it
// does not keep serving; the next good file opens them again.
func TestUnreadableRootsFileClosesOfferedRoots(t *testing.T) {
	f := newOfferedFixture(t)
	for name, content := range map[string]string{
		"garbage":    "{not json",
		"new schema": `{"schema_version": 2, "roots": []}`,
	} {
		if err := os.WriteFile(f.rootsFile, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		if code, _ := f.as(t, "bob", "GET", "/entries?root=derra-2", nil); code != http.StatusNotFound {
			t.Fatalf("%s: derra-2 still served (%d)", name, code)
		}
		if code, _ := f.as(t, "bob", "GET", "/entries?root=share-0", nil); code != http.StatusOK {
			t.Fatalf("%s: share-0 = %d", name, code)
		}
	}
	f.offer(t, store.OfferedRoot{Name: "derra-2", Path: f.writeDir, Accounts: []string{"*"}})
	if code, _ := f.as(t, "bob", "GET", "/entries?root=derra-2", nil); code != http.StatusOK {
		t.Fatalf("after a good file = %d", code)
	}

}

// TestRootsFileReadErrorsKeepTheLastGoodList: a read that fails while the
// Daemon renames the file (a Windows sharing violation) is retried, and a
// lasting failure keeps the last good list for at most staleLimit — then
// every offered root closes, so a withdrawal is never held back longer.
func TestRootsFileReadErrorsKeepTheLastGoodList(t *testing.T) {
	f := newOfferedFixture(t)
	files, err := store.NewManager(nil)
	if err != nil {
		t.Fatal(err)
	}
	defer files.Close()
	clock := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	reader := newOfferedRoots(f.rootsFile, files)
	var slept []time.Duration
	reader.logf = func(string, ...any) {}
	reader.now = func() time.Time { return clock }
	reader.sleep = func(d time.Duration) { slept = append(slept, d) }
	reader.sync()
	if len(files.Roots()) != 2 {
		t.Fatalf("roots after a good read = %v", files.Roots())
	}

	// A transient violation: two failures, then the file reads.
	violation := errors.New("The process cannot access the file because it is being used by another process.")
	failures := 2
	reader.read = func(path string) ([]byte, error) {
		if failures > 0 {
			failures--
			return nil, violation
		}
		return os.ReadFile(path)
	}
	f.offer(t, store.OfferedRoot{Name: "derra-2", Path: f.writeDir, Accounts: []string{"*"}})
	reader.sync()
	if roots := files.Roots(); len(roots) != 1 || roots[0].Name != "derra-2" || len(slept) != 2 {
		t.Fatalf("after a transient violation: roots %v, slept %v", roots, slept)
	}

	// A lasting failure keeps the last good list…
	reader.read = func(string) ([]byte, error) { return nil, violation }
	slept = nil
	reader.sync()
	if len(files.Roots()) != 1 || len(slept) != readAttempts-1 {
		t.Fatalf("on a failed read: roots %v, slept %v", files.Roots(), slept)
	}
	clock = clock.Add(staleLimit - time.Millisecond)
	reader.sync()
	if len(files.Roots()) != 1 {
		t.Fatalf("closed before staleLimit: %v", files.Roots())
	}
	// …until staleLimit, when every offered root closes.
	clock = clock.Add(time.Millisecond)
	reader.sync()
	if len(files.Roots()) != 0 {
		t.Fatalf("still open after staleLimit: %v", files.Roots())
	}
	// A good read afterwards opens them again and resets the clock.
	reader.read = os.ReadFile
	reader.sync()
	if len(files.Roots()) != 1 || !reader.failingSince.IsZero() {
		t.Fatalf("after recovery: roots %v, failingSince %v", files.Roots(), reader.failingSince)
	}
}

func TestSetOfferedKeepsGrantedNamesAndSkipsBadFolders(t *testing.T) {
	shared, offered := t.TempDir(), t.TempDir()
	files, err := store.NewManager([]modulert.SharedRoot{{Name: "share-0", Path: shared}})
	if err != nil {
		t.Fatal(err)
	}
	defer files.Close()
	skipped := files.SetOffered([]store.OfferedRoot{
		{Name: "share-0", Path: offered, Accounts: []string{"*"}},
		{Name: "derra-1", Path: filepath.Join(offered, "missing"), Accounts: []string{"*"}},
		{Name: "derra-2", Path: offered, ReadOnly: true, Accounts: []string{"*"}},
	})
	if len(skipped) != 2 {
		t.Fatalf("skipped = %v", skipped)
	}
	roots := files.Roots()
	if len(roots) != 2 || roots[0].Name != "share-0" || roots[0].Path != shared || roots[1].Name != "derra-2" {
		t.Fatalf("roots = %+v", roots)
	}
	// The store refuses a write into a read-only root itself, whatever path
	// (entries or transfers) asks.
	if err := files.WriteChunk("derra-2", "x", store.Chunk{Data: []byte("x")}); !errors.Is(err, store.ErrRootReadOnly) {
		t.Fatalf("WriteChunk into a read-only root = %v", err)
	}
	if _, err := files.Mkdir("derra-2", "d", false); !errors.Is(err, store.ErrRootReadOnly) {
		t.Fatalf("Mkdir into a read-only root = %v", err)
	}
	if err := files.Allowed("derra-2", "", true); !errors.Is(err, store.ErrRootReadOnly) {
		t.Fatalf("Allowed write = %v", err)
	}
	if err := files.Allowed("nothing", "bob", true); err != nil {
		t.Fatalf("Allowed on an unknown root = %v, want nil (the operation says ROOT_NOT_FOUND)", err)
	}
}

// TestCallsDuringDaemonRewritesKeepTheirRoot is the production race: the
// Daemon renames a new roots file over the old one while calls read it. A
// root present in every version must answer every call.
func TestCallsDuringDaemonRewritesKeepTheirRoot(t *testing.T) {
	f := newOfferedFixture(t)
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		dir := filepath.Dir(f.rootsFile)
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			readOnly := i%2 == 0
			encoded, _ := json.Marshal(map[string]any{"schema_version": 1, "roots": []store.OfferedRoot{
				{Name: "derra-2", Path: f.writeDir, ReadOnly: readOnly, Accounts: []string{"*"}},
			}})
			temp, err := os.CreateTemp(dir, ".roots-*")
			if err != nil {
				continue
			}
			_, _ = temp.Write(encoded)
			_ = temp.Close()
			// The Daemon's WriteFileAtomic retries a rename a reader blocks.
			for attempt := 0; attempt < 5; attempt++ {
				if os.Rename(temp.Name(), f.rootsFile) == nil {
					break
				}
				time.Sleep(time.Duration(attempt+1) * 20 * time.Millisecond)
			}
			_ = os.Remove(temp.Name())
		}
	}()
	for call := 0; call < 200; call++ {
		if code, answer := f.as(t, "bob", "GET", "/entries?root=derra-2", nil); code != http.StatusOK {
			close(stop)
			<-done
			t.Fatalf("call %d during rewrites = %d %v", call, code, answer)
		}
	}
	close(stop)
	<-done
}
