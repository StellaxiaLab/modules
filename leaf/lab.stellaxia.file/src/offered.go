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
	"time"

	"github.com/StellaxiaLab/modules/leaf/lab.stellaxia.file/store"
)

// offeredRootsFileEnv names the Daemon's folder-offer root file (Derra 1-04,
// DD-17). The host sets it next to TERRA_MODULE_SHARED_ROOTS, for the same
// modules: those that declared shared-roots and cleared the trust gate.
const offeredRootsFileEnv = "TERRA_MODULE_OFFERED_ROOTS_FILE"

const offeredRootsSchemaVersion = 1

// readAttempts and readBackoff ride out the moment the Daemon renames a new
// file over the old one: on Windows a read that lands then gets a sharing
// violation. Five tries spread over about 150 ms.
const (
	readAttempts = 5
	readBackoff  = 10 * time.Millisecond
)

// staleLimit is how long the last good root list is kept while the file
// cannot be read at all. Past it, every offered root closes: a withdrawal
// is never held back longer than this, however long reads keep failing.
const staleLimit = 5 * time.Second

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
	now     func() time.Time
	sleep   func(time.Duration)

	mu     sync.Mutex
	last   []byte
	loaded bool
	// failingSince is when reads started failing; zero while they succeed.
	failingSince time.Time
}

func newOfferedRoots(path string, manager *store.Manager) *offeredRoots {
	return &offeredRoots{
		path: strings.TrimSpace(path), manager: manager, read: os.ReadFile, now: time.Now, sleep: time.Sleep,
		logf: func(format string, args ...any) { fmt.Fprintf(os.Stderr, "terra-file: "+format+"\n", args...) },
	}
}

// sync applies the file if it changed.
//
//   - Missing: no offered roots (the Daemon has not written one, or Derra is
//     off).
//   - Unparseable or another schema_version: every offered root closes. The
//     Daemon writes atomically, so this is never a half-written file — it is a
//     file this module must not trust.
//   - Unreadable: retried for about 150 ms (the Daemon's rename), then the last
//     good list is kept, for at most staleLimit of continuous failure. A
//     transient lock must not refuse calls on offers that are fine; a lasting
//     one must not keep a withdrawn offer open.
func (o *offeredRoots) sync() {
	if o == nil || o.path == "" {
		return
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	raw, err := o.readWithRetry()
	if errors.Is(err, fs.ErrNotExist) {
		raw, err = nil, nil
	}
	if err != nil {
		now := o.now()
		if o.failingSince.IsZero() {
			o.failingSince = now
		}
		if o.loaded && now.Sub(o.failingSince) >= staleLimit {
			o.closeAll("read %s failing for %s: %v", o.path, now.Sub(o.failingSince).Round(time.Millisecond), err)
		}
		return
	}
	o.failingSince = time.Time{}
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

// readWithRetry reads the file, retrying anything but "missing". Callers
// hold mu, so concurrent calls do not multiply the reads.
func (o *offeredRoots) readWithRetry() ([]byte, error) {
	var err error
	for attempt := 1; ; attempt++ {
		var raw []byte
		if raw, err = o.read(o.path); err == nil || errors.Is(err, fs.ErrNotExist) || attempt == readAttempts {
			return raw, err
		}
		o.sleep(time.Duration(attempt) * readBackoff)
	}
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
