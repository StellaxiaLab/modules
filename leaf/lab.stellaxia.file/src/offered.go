package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"strings"
	"sync"

	"github.com/StellaxiaLab/modules/leaf/lab.stellaxia.file/store"
)

// offeredRootsFileEnv names the Daemon's folder-offer root file (Derra 1-04,
// DD-17). The host sets it next to TERRA_MODULE_SHARED_ROOTS, for the same
// modules: those that declared shared-roots and cleared the trust gate.
const offeredRootsFileEnv = "TERRA_MODULE_OFFERED_ROOTS_FILE"

const offeredRootsSchemaVersion = 1

// offeredRoots keeps the store's offered roots equal to the Daemon's file.
//
// The file is read before every call rather than watched. It is a few hundred
// bytes, reading it costs less than the call it guards, and it makes the
// promise exact: an offer withdrawn before a call is refused by that call. A
// watcher would leave a window between the Daemon's write and the event, and
// a second goroutine whose failure nobody would see.
type offeredRoots struct {
	path    string
	manager *store.Manager
	read    func(string) ([]byte, error)
	logf    func(format string, args ...any)

	mu     sync.Mutex
	last   []byte
	loaded bool
}

func newOfferedRoots(path string, manager *store.Manager) *offeredRoots {
	return &offeredRoots{
		path: strings.TrimSpace(path), manager: manager, read: os.ReadFile,
		logf: func(format string, args ...any) { fmt.Fprintf(os.Stderr, "terra-file: "+format+"\n", args...) },
	}
}

// sync applies the file if it changed. A missing file is no offered roots (the
// Daemon has not written one, or Derra is off). A file that cannot be read or
// parsed also closes every offered root: an offer the module cannot see is
// one it must not keep serving.
func (o *offeredRoots) sync() {
	if o == nil || o.path == "" {
		return
	}
	raw, err := o.read(o.path)
	o.mu.Lock()
	defer o.mu.Unlock()
	if errors.Is(err, fs.ErrNotExist) {
		raw, err = nil, nil
	}
	if err != nil {
		o.closeAll("read %s: %v", o.path, err)
		return
	}
	if o.loaded && bytes.Equal(raw, o.last) {
		return
	}
	var roots []store.OfferedRoot
	if raw != nil {
		var file struct {
			SchemaVersion int                 `json:"schema_version"`
			Roots         []store.OfferedRoot `json:"roots"`
		}
		if err := json.Unmarshal(raw, &file); err != nil {
			o.closeAll("parse %s: %v", o.path, err)
			return
		}
		if file.SchemaVersion != offeredRootsSchemaVersion {
			o.closeAll("%s has schema_version %d, this module reads %d", o.path, file.SchemaVersion, offeredRootsSchemaVersion)
			return
		}
		roots = file.Roots
	}
	if skipped := o.manager.SetOffered(roots); len(skipped) > 0 {
		o.logf("offered roots not opened (name taken, or folder unreadable): %s", strings.Join(skipped, ", "))
	}
	o.last, o.loaded = raw, true
}

// closeAll drops every offered root and forgets the last file, so the next
// readable one is applied. Callers hold mu.
func (o *offeredRoots) closeAll(format string, args ...any) {
	o.manager.SetOffered(nil)
	o.last, o.loaded = nil, false
	o.logf("offered roots closed: "+format, args...)
}

// handler brings the offered roots up to date before each call.
func (o *offeredRoots) handler(next http.Handler) http.Handler {
	if o == nil || o.path == "" {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		o.sync()
		next.ServeHTTP(w, r)
	})
}
