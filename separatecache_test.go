// Copyright 2026 The Sqlite Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package sqlite // import "modernc.org/sqlite"

import (
	"context"
	"database/sql"
	iofs "io/fs"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	"modernc.org/libc"
	sqlite3 "modernc.org/sqlite/lib"
	"modernc.org/sqlite/vfs"
)

// inFreshProcess makes the calling test run in a process of its own. The
// setting of SeparatePageCaches is process-wide and fixed by the first
// connection, so a test can neither change it in the process the rest of the
// suite runs in nor put it back. In the child it returns true and the caller
// proceeds; in the parent it runs the child, propagates its outcome and
// returns false.
func inFreshProcess(t *testing.T) bool {
	t.Helper()
	const childEnvVar = "MODERNC_SQLITE_TEST_FRESH_PROCESS"
	if os.Getenv(childEnvVar) != "" {
		return true
	}

	reexecTest(t, append(os.Environ(), childEnvVar+"=1"))
	return false
}

// pageCacheContest is what runPageCacheContest measured, in pages.
type pageCacheContest struct {
	idleBefore int // cached by idle after it read its 50 rows
	idleShrunk int // cached by idle after PRAGMA shrink_memory on busy
	idleAfter  int // cached by idle after busy read the whole table
	idleMisses int // read from the file by idle to read its rows again
	busy       int // cached by busy after it read the whole table
	released   int // freed by sqlite3_release_memory after all that
}

// shared reports whether the connections took cached pages from each other.
func (r pageCacheContest) shared() bool {
	return r.idleBefore >= 50 && r.idleShrunk <= 10 && r.idleAfter <= 10 && r.idleMisses >= 50 && r.busy >= 130
}

// separate reports whether idle kept all of its cached pages.
func (r pageCacheContest) separate() bool {
	return r.idleBefore >= 50 && r.idleShrunk == r.idleBefore && r.idleAfter == r.idleBefore && r.idleMisses == 0
}

// runPageCacheContest opens two connections to a table of 1000 pages, each
// with a cache_size of 100 pages. The first, idle, reads 50 rows, a page each.
// The second, busy, empties its cache and then reads the whole table, after
// each of which idle reads its 50 rows again.
func runPageCacheContest(t *testing.T) (r pageCacheContest) {
	t.Helper()
	ctx := context.Background()
	db, err := sql.Open(driverName, filepath.Join(t.TempDir(), "cache.db")+"?_pragma=cache_size(100)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	open := func() *sql.Conn {
		c, err := db.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	exec := func(c *sql.Conn, query string) {
		if _, err := c.ExecContext(ctx, query); err != nil {
			t.Fatal(err)
		}
	}
	read := func(c *sql.Conn, rows int) {
		var n int
		if err := c.QueryRowContext(ctx, "SELECT count(v) FROM t WHERE id <= ?", rows).Scan(&n); err != nil || n != rows {
			t.Fatalf("read %d rows, err = %v, want %d, nil", n, err, rows)
		}
	}
	status := func(c *sql.Conn, op DBStatusOp) (n int) {
		if err := c.Raw(func(dc any) (err error) {
			n, _, err = dc.(DBStatus).Status(op, true)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return n
	}
	// The value includes what SQLite adds to each page, about 250 bytes.
	cached := func(c *sql.Conn) int { return status(c, DBStatusCacheUsed) / 4096 }

	idle, busy := open(), open()
	defer idle.Close()
	defer busy.Close()

	exec(busy, `PRAGMA page_size=4096;
		CREATE TABLE t(id INTEGER PRIMARY KEY, v BLOB);
		WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i < 1000)
		INSERT INTO t SELECT i, zeroblob(3900) FROM n;
		PRAGMA shrink_memory`)

	read(idle, 50)
	r.idleBefore = cached(idle)
	exec(busy, "PRAGMA shrink_memory")
	r.idleShrunk = cached(idle)
	read(idle, 50)

	read(busy, 1000)
	r.busy = cached(busy)
	r.idleAfter = cached(idle)
	status(idle, DBStatusCacheMiss)
	read(idle, 50)
	r.idleMisses = status(idle, DBStatusCacheMiss)

	tls := libc.NewTLS()
	defer tls.Close()
	r.released = int(sqlite3.Xsqlite3_release_memory(tls, 1<<30)) / 4096
	return r
}

// inFreshProcessWithBuiltinCache is like inFreshProcess but skips the test
// if a registered page cache replaces SQLite's own.
func inFreshProcessWithBuiltinCache(t *testing.T) bool {
	t.Helper()
	if pcacheState.registered != nil {
		t.Skip("a registered page cache replaces the one the setting applies to")
	}
	return inFreshProcess(t)
}

// checkLateEnable checks that a late attempt to enable separate page caches
// returns ErrSeparatePageCachesTooLate and leaves the default in effect.
func checkLateEnable(t *testing.T) {
	t.Helper()
	if prev, err := SeparatePageCaches(true); prev || err != ErrSeparatePageCachesTooLate {
		t.Fatalf("SeparatePageCaches(true) after open: prev = %v, err = %v, want false, %v", prev, err, ErrSeparatePageCachesTooLate)
	}
	if SeparatePageCachesEnabled() {
		t.Fatal("late call enabled separate page caches")
	}
}

// TestSharedPageCacheGroup checks the default and that the first open fixes it.
func TestSharedPageCacheGroup(t *testing.T) {
	if !inFreshProcessWithBuiltinCache(t) {
		return
	}

	r := runPageCacheContest(t)
	if !r.shared() || r.released < 50 {
		t.Fatalf("connections do not share one group of page caches: %+v", r)
	}
	checkLateEnable(t)
}

// TestSeparatePageCachesOff checks that turning separate page caches off
// again restores SQLite's shared group, not just the setting reported by Go.
func TestSeparatePageCachesOff(t *testing.T) {
	if !inFreshProcessWithBuiltinCache(t) {
		return
	}

	if _, err := SeparatePageCaches(true); err != nil {
		t.Fatal(err)
	}
	if prev, err := SeparatePageCaches(false); !prev || err != nil {
		t.Fatalf("SeparatePageCaches(false): prev = %v, err = %v, want true, nil", prev, err)
	}
	if r := runPageCacheContest(t); !r.shared() || r.released < 50 {
		t.Fatalf("SeparatePageCaches(false) did not restore the shared group: %+v", r)
	}
}

// TestSeparatePageCaches checks that connections keep their own cached pages
// after SeparatePageCaches(true), and what the switch answers before and after
// the first connection is opened. The test binary imports
// modernc.org/sqlite/vec, so SQLite is initialized before the switch is made;
// internal/coldstart tests the switch where it is not. Built with
// -tags pcachepool this binary does not import vec and registers a page cache:
// the switch then succeeds without effect and the registered cache, which
// keeps connections apart itself, passes the contest.
func TestSeparatePageCaches(t *testing.T) {
	if !inFreshProcess(t) {
		return
	}

	if SeparatePageCachesEnabled() {
		t.Fatal("separate page caches on by default")
	}
	set := func(on, wantPrev bool, wantErr error, want bool) {
		t.Helper()
		if prev, err := SeparatePageCaches(on); prev != wantPrev || err != wantErr {
			t.Fatalf("SeparatePageCaches(%v): prev = %v, err = %v, want %v, %v", on, prev, err, wantPrev, wantErr)
		}
		if got := SeparatePageCachesEnabled(); got != want {
			t.Fatalf("SeparatePageCachesEnabled() = %v, want %v", got, want)
		}
	}
	set(false, false, nil, false)
	set(true, false, nil, true)
	set(true, true, nil, true)
	set(false, true, nil, false)
	set(true, false, nil, true)

	r := runPageCacheContest(t)
	if !r.separate() {
		t.Errorf("a connection lost cached pages to another one: %+v", r)
	}
	if r.busy > 120 {
		t.Errorf("a connection outgrew its cache_size of 100 pages: %+v", r)
	}
	if r.released != 0 {
		t.Errorf("sqlite3_release_memory freed pages of separate page caches: %+v", r)
	}

	set(false, true, ErrSeparatePageCachesTooLate, true)
	set(true, true, nil, true)
}

// With the gate held for reading, TryRLock fails once a writer is waiting.
func waitForOpenGateWriter() {
	for pcacheState.openGate.TryRLock() {
		pcacheState.openGate.RUnlock()
		runtime.Gosched()
	}
}

// TestSeparatePageCachesOpenWhileWaiting checks that the switch is too late
// if the first open sets the opened flag while the switch waits for the gate.
func TestSeparatePageCachesOpenWhileWaiting(t *testing.T) {
	if !inFreshProcess(t) {
		return
	}

	// Pause withOpenGate between RLock and markConnectionOpened until
	// SeparatePageCaches has passed its first check of opened.
	pcacheState.openGate.RLock()
	go func() {
		waitForOpenGateWriter()
		markConnectionOpened()
		pcacheState.openGate.RUnlock()
	}()
	checkLateEnable(t)
}

// TestSeparatePageCachesRacesOpen makes the switch while connections are
// being opened. Whichever comes first, all calls agree: either the setting
// was changed before the first open, or every one of them came too late.
func TestSeparatePageCachesRacesOpen(t *testing.T) {
	if !inFreshProcess(t) {
		return
	}

	const switches = 8
	opens := 8
	if pcacheState.registered != nil {
		// SQLite does not set up pcache1.mutex then, and opens running at the
		// same time race on the status counter it guards.
		opens = 1
	}
	dir := t.TempDir()
	start := make(chan struct{})
	switchErrs, openErrs := make([]error, switches), make([]error, opens)
	var wg sync.WaitGroup
	for i := range switchErrs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			_, switchErrs[i] = SeparatePageCaches(true)
		}()
	}
	for i := range openErrs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			db, err := sql.Open(driverName, filepath.Join(dir, "race.db"))
			if err != nil {
				openErrs[i] = err
				return
			}
			defer db.Close()
			<-start
			_, openErrs[i] = db.Exec("SELECT 1")
		}()
	}
	close(start)
	wg.Wait()

	var want error
	if !SeparatePageCachesEnabled() {
		want = ErrSeparatePageCachesTooLate
	}
	for _, err := range switchErrs {
		if err != want {
			t.Errorf("SeparatePageCaches(true): err = %v, want %v", err, want)
		}
	}
	for _, err := range openErrs {
		if err != nil {
			t.Errorf("open: %v", err)
		}
	}
}

// callbackFS is a file system holding an empty database, which calls the
// function whenever a file is opened.
type callbackFS func()

func (f callbackFS) Open(name string) (iofs.File, error) {
	f()
	return fstest.MapFS{"callback.db": {}}.Open(name)
}

// TestSeparatePageCachesFromCallback calls the functions from a callback that
// SQLite runs while a connection is being opened, here the Open of a file
// system. The open holds the gate then, so a call that waits for the gate
// never returns.
func TestSeparatePageCachesFromCallback(t *testing.T) {
	if !inFreshProcess(t) {
		return
	}

	if _, err := SeparatePageCaches(true); err != nil {
		t.Fatal(err)
	}

	var at atomic.Value // the call the callback is in
	at.Store("no callback yet")
	var once sync.Once
	callback := func() {
		if pcacheState.openGate.TryLock() {
			pcacheState.openGate.Unlock()
			t.Error("the callback does not run under the open gate")
			return
		}

		go RegisterPageCache(&noopModulePtr{})
		waitForOpenGateWriter()

		at.Store("SeparatePageCachesEnabled()")
		if !SeparatePageCachesEnabled() {
			t.Error("SeparatePageCachesEnabled() = false, want true")
		}
		at.Store("SeparatePageCaches(true)")
		if prev, err := SeparatePageCaches(true); !prev || err != nil {
			t.Errorf("SeparatePageCaches(true): prev = %v, err = %v, want true, nil", prev, err)
		}
		at.Store("SeparatePageCaches(false)")
		if prev, err := SeparatePageCaches(false); !prev || err != ErrSeparatePageCachesTooLate {
			t.Errorf("SeparatePageCaches(false): prev = %v, err = %v, want true, %v", prev, err, ErrSeparatePageCachesTooLate)
		}
		at.Store("done")
	}
	name, f, err := vfs.New(callbackFS(func() { once.Do(callback) }))
	if err != nil {
		t.Fatal(err)
	}

	opened := make(chan error, 1)
	go func() {
		c, err := newConn("file:callback.db?vfs=" + name)
		if err == nil {
			err = c.Close()
		}
		opened <- err
	}()
	select {
	case err := <-opened:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatalf("deadlock, the callback is at: %v", at.Load())
	}

	if g, e := at.Load(), "done"; g != e {
		t.Errorf("the callback is at: %v, want %v", g, e)
	}
	if err := f.Close(); err != nil {
		t.Error(err)
	}
}

// TestSeparatePageCachesShutdown checks what SeparatePageCaches documents
// about sqlite3_shutdown: it takes the switch back unnoticed, and
// SetSeparateCache restores it.
func TestSeparatePageCachesShutdown(t *testing.T) {
	if !inFreshProcessWithBuiltinCache(t) {
		return
	}

	tls := libc.NewTLS()
	defer tls.Close()
	shutdown := func() {
		t.Helper()
		if rc := sqlite3.Xsqlite3_shutdown(tls); rc != sqlite3.SQLITE_OK {
			t.Fatalf("Xsqlite3_shutdown returned %d", rc)
		}
	}

	if _, err := SeparatePageCaches(true); err != nil {
		t.Fatal(err)
	}
	if r := runPageCacheContest(t); !r.separate() {
		t.Fatalf("a connection lost cached pages to another one: %+v", r)
	}

	shutdown()
	if prev, err := SeparatePageCaches(true); !prev || err != nil || !SeparatePageCachesEnabled() {
		t.Fatalf("SeparatePageCaches(true) after sqlite3_shutdown: prev = %v, err = %v, want true, nil", prev, err)
	}
	if r := runPageCacheContest(t); !r.shared() {
		t.Fatalf("sqlite3_shutdown did not reset the setting: %+v", r)
	}

	shutdown()
	if rc := sqlite3.Xsqlite3_initialize(tls); rc != sqlite3.SQLITE_OK {
		t.Fatalf("Xsqlite3_initialize returned %d", rc)
	}
	sqlite3.SetSeparateCache(SeparatePageCachesEnabled())
	if r := runPageCacheContest(t); !r.separate() {
		t.Fatalf("SetSeparateCache did not restore the setting: %+v", r)
	}
}
