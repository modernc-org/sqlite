// Copyright 2026 The Sqlite Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package xts

import (
	"bytes"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"unsafe"

	"modernc.org/libc"
	sqlite3 "modernc.org/sqlite/lib"
)

// wal opens, through the same VFS, the write-ahead log of the database f
// is, under the name SQLite has for it, and returns nil with the result
// code if it cannot.
func (f *rawFile) wal() (*rawFile, int32) {
	f.t.Helper()
	w := &rawFile{t: f.t, tls: f.tls, vfs: f.vfs, buf: f.buf}
	w.name = sqlite3.Xsqlite3_filename_wal(f.tls, f.name)
	w.p = alloc(f.tls, int(vfsOf(f.vfs).FszOsFile))
	f.t.Cleanup(func() { sqlite3.Xsqlite3_free(f.tls, w.p) })
	// Registered after the buffer is, so that a test that ends early
	// closes the log before its memory goes.
	f.t.Cleanup(func() { w.close() })
	rc := fn[func(*libc.TLS, uintptr, uintptr, uintptr, int32, uintptr) int32](vfsOf(f.vfs).FxOpen)(f.tls, f.vfs, w.name, w.p, rawWAL, 0)
	if rc != sqlite3.SQLITE_OK {
		if (*sqlite3.Tsqlite3_file)(unsafe.Pointer(w.p)).FpMethods != 0 {
			f.t.Fatalf("a log that was not opened (%d) has methods", rc)
		}

		return nil, rc
	}

	return w, rc
}

// The methods of shared memory, as wal.c calls them on the file of the
// database.
func (f *rawFile) shmMap(region int, extend bool) (uintptr, int32) {
	e := int32(0)
	if extend {
		e = 1
	}

	out := alloc(f.tls, 8)
	defer sqlite3.Xsqlite3_free(f.tls, out)

	*(*uintptr)(unsafe.Pointer(out)) = 0xdead
	rc := fn[func(*libc.TLS, uintptr, int32, int32, int32, uintptr) int32](f.m().FxShmMap)(f.tls, f.p, int32(region), walRegion, e, out)
	return *(*uintptr)(unsafe.Pointer(out)), rc
}

func (f *rawFile) shmLock(offset, n int, flags int32) int32 {
	return fn[func(*libc.TLS, uintptr, int32, int32, int32) int32](f.m().FxShmLock)(f.tls, f.p, int32(offset), int32(n), flags)
}

func (f *rawFile) shmUnmap(del int32) int32 {
	return fn[func(*libc.TLS, uintptr, int32) int32](f.m().FxShmUnmap)(f.tls, f.p, del)
}

const (
	shmShared    = sqlite3.SQLITE_SHM_LOCK | sqlite3.SQLITE_SHM_SHARED
	shmExcl      = sqlite3.SQLITE_SHM_LOCK | sqlite3.SQLITE_SHM_EXCLUSIVE
	shmUnshared  = sqlite3.SQLITE_SHM_UNLOCK | sqlite3.SQLITE_SHM_SHARED
	shmUnexcl    = sqlite3.SQLITE_SHM_UNLOCK | sqlite3.SQLITE_SHM_EXCLUSIVE
	rcOK, rcBusy = sqlite3.SQLITE_OK, sqlite3.SQLITE_BUSY
)

// The wal-index of a database is memory of the process that the handles of
// the database share, with the locks SQLite takes on it, for as long as a
// log of the database is open.
func TestWALNode(t *testing.T) {
	vfs := register(t, testKey(40))
	dir := t.TempDir()
	path := filepath.Join(dir, "a.db")
	open := func() *rawFile {
		t.Helper()
		f, rc := rawOpen(t, vfs, path, rawDB)
		if rc != rcOK {
			t.Fatalf("open: %d", rc)
		}

		return f
	}

	db1, db2 := open(), open()
	defer db1.close()
	defer db2.close()

	// Without a log there is no wal-index.
	if p, rc := db1.shmMap(0, true); rc != sqlite3.SQLITE_IOERR_SHMMAP || p != 0 {
		t.Fatalf("a map without a log: %#x, %d", p, rc)
	}

	if rc := db1.shmLock(0, 1, shmExcl); rc != sqlite3.SQLITE_IOERR_SHMLOCK {
		t.Fatalf("a lock without a log: %d", rc)
	}

	if rc := db1.shmUnmap(0); rc != rcOK {
		t.Fatalf("an unmap without a log: %d", rc)
	}

	r := regOf(db1.vfs)
	files := r.open.Load()
	wal1, rc := db1.wal()
	if rc != rcOK {
		t.Fatalf("opening the log: %d", rc)
	}

	// The log and the file of the node.
	if got := r.open.Load(); got != files+2 {
		t.Fatalf("%d files open with the first log, %d before", got, files)
	}

	wal2, rc := db2.wal()
	if rc != rcOK || r.open.Load() != files+3 {
		t.Fatalf("opening the log a second time: %d, %d files open", rc, r.open.Load())
	}

	// A handle that has not mapped anything locks, as a checkpoint by a
	// connection that has done nothing else does.
	if rc := db2.shmLock(1, 1, shmExcl); rc != rcOK {
		t.Fatalf("a lock before a map: %d", rc)
	}

	if rc := db2.shmLock(1, 1, shmUnexcl); rc != rcOK {
		t.Fatalf("its unlock: %d", rc)
	}

	// A region is there when a handle that may write the index asked for
	// it, is zero then, and is the same memory for every handle.
	if p, rc := db1.shmMap(0, false); rc != rcOK || p != 0 {
		t.Fatalf("a map of a region that is not there: %#x, %d", p, rc)
	}

	p1, rc := db1.shmMap(1, true)
	if rc != rcOK || p1 == 0 {
		t.Fatalf("a map that makes two regions: %#x, %d", p1, rc)
	}

	p0, rc := db2.shmMap(0, false)
	if rc != rcOK || p0 == 0 || p0 == p1 {
		t.Fatalf("a map of the first region by the other handle: %#x, %d", p0, rc)
	}

	if q, rc := db1.shmMap(0, true); rc != rcOK || q != p0 {
		t.Fatalf("the first region again: %#x, %d, want %#x", q, rc, p0)
	}

	for _, p := range []uintptr{p0, p1} {
		if !bytes.Equal(unsafe.Slice((*byte)(unsafe.Pointer(p)), walRegion), make([]byte, walRegion)) {
			t.Fatal("a new region is not zero")
		}
	}

	if rc := fn[func(*libc.TLS, uintptr, int32, int32, int32, uintptr) int32](db1.m().FxShmMap)(db1.tls, db1.p, 0, 4096, 1, db1.buf); rc != sqlite3.SQLITE_IOERR_SHMMAP {
		t.Fatalf("a map of regions of another size: %d", rc)
	}

	fn[func(*libc.TLS, uintptr)](db1.m().FxShmBarrier)(db1.tls, db1.p)

	// The locks: shared by many or exclusive for one.
	step := func(what string, f *rawFile, offset, n int, flags, want int32) {
		t.Helper()
		if rc := f.shmLock(offset, n, flags); rc != want {
			t.Fatalf("%s: %d, want %d", what, rc, want)
		}
	}

	step("a shared lock", db1, 3, 1, shmShared, rcOK)
	step("the same shared lock by the same handle", db1, 3, 1, shmShared, rcOK)
	step("the same shared lock by the other handle", db2, 3, 1, shmShared, rcOK)
	step("an exclusive lock on a lock held shared by both", db2, 3, 1, shmExcl, rcBusy)
	step("its unlock by the first handle, once for the two times", db1, 3, 1, shmUnshared, rcOK)
	step("an exclusive lock on a lock the other holds shared", db1, 3, 1, shmExcl, rcBusy)
	step("the unlock by the other handle", db2, 3, 1, shmUnshared, rcOK)
	step("the exclusive lock now", db2, 3, 1, shmExcl, rcOK)
	step("a shared lock on a lock held exclusively", db1, 3, 1, shmShared, rcBusy)
	step("an exclusive lock on a lock held exclusively", db1, 3, 1, shmExcl, rcBusy)

	// A range is locked as a whole or not at all.
	step("a shared lock elsewhere", db1, 5, 1, shmShared, rcOK)
	step("a range over a lock the other holds", db2, 4, 4, shmExcl, rcBusy)
	step("a lock of the range that was refused", db1, 4, 1, shmExcl, rcOK)
	step("its unlock", db1, 4, 1, shmUnexcl, rcOK)
	step("a range over a lock of its own", db2, 0, 5, shmExcl, rcOK)
	step("a lock inside the range", db1, 0, 1, shmShared, rcBusy)

	// An unlock gives up what the handle holds and nothing else.
	step("an unlock of what the other handle holds", db1, 0, 8, shmUnexcl, rcOK)
	step("a lock the other handle still holds", db1, 2, 1, shmExcl, rcBusy)
	step("the shared lock of the first handle is gone with its unlock", db2, 5, 1, shmExcl, rcOK)

	for _, c := range [][2]int{{-1, 1}, {0, 0}, {7, 2}, {8, 1}, {0, 9}} {
		step(fmt.Sprintf("a lock of %d from %d", c[1], c[0]), db1, c[0], c[1], shmExcl, sqlite3.SQLITE_IOERR_SHMLOCK)
	}

	// The end of the use of the index by a handle gives up its locks.
	if rc := db2.shmUnmap(1); rc != rcOK {
		t.Fatalf("unmap: %d", rc)
	}

	step("everything, after the other handle is done", db1, 0, 8, shmExcl, rcOK)
	step("an unlock by the handle that holds nothing", db2, 0, 8, shmUnexcl, rcOK)
	step("a lock the first handle still holds", db2, 7, 1, shmShared, rcBusy)

	// The handle that opened the log first closes it first: the index
	// stays for the other.
	*(*byte)(unsafe.Pointer(p0)) = 0x5a
	if rc := wal1.close(); rc != rcOK {
		t.Fatalf("closing the first log: %d", rc)
	}

	if q, rc := db2.shmMap(0, false); rc != rcOK || q != p0 || *(*byte)(unsafe.Pointer(q)) != 0x5a {
		t.Fatalf("the first region after the first log was closed: %#x, %d", q, rc)
	}

	step("a lock the first handle holds, after its log was closed", db2, 6, 1, shmShared, rcBusy)

	// A database that is closed gives up what it holds.
	if rc := db1.close(); rc != rcOK {
		t.Fatalf("closing the first database: %d", rc)
	}

	step("a lock the closed database held", db2, 6, 1, shmShared, rcOK)

	// The last log closed: no index, and the files are counted as before.
	if rc := wal2.close(); rc != rcOK {
		t.Fatalf("closing the second log: %d", rc)
	}

	if got := r.open.Load(); got != files-1 {
		t.Fatalf("%d files open in the end, %d with the two databases", got, files)
	}

	if p, rc := db2.shmMap(0, false); rc != sqlite3.SQLITE_IOERR_SHMMAP || p != 0 {
		t.Fatalf("a map after the last log was closed: %#x, %d", p, rc)
	}

	// Nobody held the database exclusively: the file of the wal-index of
	// the base stays, with nothing in it.
	if !zeros(t, path+"-shm") {
		t.Fatal("the file of the wal-index of the base holds something")
	}

	// The next log is a new index.
	wal3, rc := db2.wal()
	if rc != rcOK {
		t.Fatalf("opening the log again: %d", rc)
	}

	if q, rc := db2.shmMap(0, true); rc != rcOK || q == 0 || *(*byte)(unsafe.Pointer(q)) != 0 {
		t.Fatalf("the first region of the next index: %#x, %d", q, rc)
	}

	// Closed by a connection that holds the database for itself alone,
	// as the last connection does, the file of the base goes too.
	for _, level := range []int32{sqlite3.SQLITE_LOCK_SHARED, sqlite3.SQLITE_LOCK_RESERVED, sqlite3.SQLITE_LOCK_EXCLUSIVE} {
		if rc := db2.lock(level); rc != rcOK {
			t.Fatalf("lock %d: %d", level, rc)
		}
	}

	if rc := wal3.close(); rc != rcOK || exists(path+"-shm") {
		t.Fatalf("closing the log with the database locked exclusively: %d, the file of the wal-index is there: %v", rc, exists(path+"-shm"))
	}

	// It is the lock of the connection that closes the log that counts,
	// not one another connection is known to have had: that one may be
	// gone by now, and a third process be at the file.
	db3 := open()
	defer db3.close()

	wal5, rc := db3.wal()
	if rc != rcOK {
		t.Fatalf("opening the log through a third handle: %d", rc)
	}

	if rc := wal5.close(); rc != rcOK || !exists(path+"-shm") {
		t.Fatalf("closing the log while another handle has the database locked exclusively: %d, the file of the wal-index is there: %v", rc, exists(path+"-shm"))
	}

	// With the lock given back, the file stays the next time.
	if rc := db2.unlock(sqlite3.SQLITE_LOCK_SHARED); rc != rcOK {
		t.Fatalf("unlock: %d", rc)
	}

	wal4, rc := db2.wal()
	if rc != rcOK {
		t.Fatalf("opening the log a last time: %d", rc)
	}

	if rc := wal4.close(); rc != rcOK || !exists(path+"-shm") {
		t.Fatalf("closing the log with the database locked shared: %d, the file of the wal-index is there: %v", rc, exists(path+"-shm"))
	}
}

// What the base does when the log of a database is opened, and what is
// left when it fails at any step: nothing open, and the next open works.
func TestWALNodeBase(t *testing.T) {
	h := newHookVFSOver(t, "", true)
	vfs := registerOver(t, h.name, testKey(41))
	dir := t.TempDir()
	path := filepath.Join(dir, "a.db")
	db, rc := rawOpen(t, vfs, path, rawDB)
	if rc != rcOK {
		t.Fatalf("open: %d", rc)
	}

	defer db.close()

	if db.m().FiVersion != 2 {
		t.Fatalf("over a base that passes shared memory on, the methods are version %d", db.m().FiVersion)
	}

	var calls []string
	failAt, failWith := "", int32(0)
	h.mu.Lock()
	h.onShm = func(name, call string) int32 {
		calls = append(calls, filepath.Base(name)+": "+call)
		if call == failAt {
			return failWith
		}

		return rcOK
	}
	h.failOpen = func(name string, flags int32) (int32, bool) {
		what := "open the log"
		if flags&sqlite3.SQLITE_OPEN_MAIN_DB != 0 {
			what = "open the database"
		}

		if what == failAt {
			return failWith, false
		}

		return rcOK, false
	}
	h.mu.Unlock()

	// The file of the node is attached to the wal-index of the base, takes
	// its locks, makes its first region, and gives all of it back in the
	// end. SQLite's own calls for the index do not reach the base.
	r := regOf(db.vfs)
	files := r.open.Load()
	wal, rc := db.wal()
	if rc != rcOK {
		t.Fatalf("opening the log: %d", rc)
	}

	if p, rc := db.shmMap(0, true); rc != rcOK || p == 0 {
		t.Fatalf("map: %#x, %d", p, rc)
	}

	if rc := db.shmLock(0, 1, shmShared); rc != rcOK {
		t.Fatalf("lock: %d", rc)
	}

	if rc := db.shmUnmap(1); rc != rcOK {
		t.Fatalf("unmap: %d", rc)
	}

	if rc := wal.close(); rc != rcOK {
		t.Fatalf("close: %d", rc)
	}

	want := []string{"a.db: map", "a.db: lock", "a.db: map and make", "a.db: barrier", "a.db: unlock", "a.db: unmap"}
	if !slices.Equal(calls, want) {
		t.Fatalf("the calls of shared memory on the base:\n%s\nwant\n%s", strings.Join(calls, "\n"), strings.Join(want, "\n"))
	}

	if got := r.open.Load(); got != files {
		t.Fatalf("%d files open after the log was closed, %d before", got, files)
	}

	for _, c := range []struct {
		at         string
		with, want int32
	}{
		{"open the database", sqlite3.SQLITE_CANTOPEN, sqlite3.SQLITE_CANTOPEN},
		{"open the database", sqlite3.SQLITE_IOERR, sqlite3.SQLITE_CANTOPEN},
		{"map", sqlite3.SQLITE_READONLY_CANTINIT, sqlite3.SQLITE_CANTOPEN},
		{"map", sqlite3.SQLITE_BUSY, sqlite3.SQLITE_BUSY},
		{"lock", sqlite3.SQLITE_BUSY, sqlite3.SQLITE_BUSY},
		{"lock", sqlite3.SQLITE_IOERR_SHMLOCK, sqlite3.SQLITE_CANTOPEN},
		{"map and make", sqlite3.SQLITE_READONLY, sqlite3.SQLITE_CANTOPEN},
		{"map and make", sqlite3.SQLITE_NOMEM, sqlite3.SQLITE_NOMEM},
		{"open the log", sqlite3.SQLITE_CANTOPEN, sqlite3.SQLITE_CANTOPEN},
		{"open the log", sqlite3.SQLITE_IOERR, sqlite3.SQLITE_IOERR},
	} {
		what := fmt.Sprintf("failing to %s with %d", c.at, c.with)
		calls = nil
		h.mu.Lock()
		failAt, failWith = c.at, c.with
		h.mu.Unlock()
		if w, rc := db.wal(); rc != c.want || w != nil {
			t.Fatalf("%s: %d, want %d", what, rc, c.want)
		}

		if got := r.open.Load(); got != files {
			t.Fatalf("%s: %d files open, %d before", what, got, files)
		}

		r.nodesMu.Lock()
		nodes := len(r.nodes)
		r.nodesMu.Unlock()
		if nodes != 0 {
			t.Fatalf("%s: a node is left", what)
		}

		// What was locked is unlocked, and what was attached is detached
		// without deleting the file.
		locked := slices.Contains(calls, "a.db: lock") && c.at != "lock"
		if locked != slices.Contains(calls, "a.db: unlock") {
			t.Fatalf("%s: the calls\n%s", what, strings.Join(calls, "\n"))
		}

		if c.at != "open the database" && !slices.Contains(calls, "a.db: unmap") {
			t.Fatalf("%s: no unmap among the calls\n%s", what, strings.Join(calls, "\n"))
		}

		h.mu.Lock()
		failAt = ""
		h.mu.Unlock()
		w, rc := db.wal()
		if rc != rcOK {
			t.Fatalf("%s: opening the log afterwards: %d", what, rc)
		}

		if rc := w.close(); rc != rcOK {
			t.Fatalf("%s: closing the log afterwards: %d", what, rc)
		}
	}

	// SQLite asks whether locks can wait. Those of the wal-index are in
	// the process and do not: the answer is that the question is not
	// known, and the base, whose locks are not the ones meant, is not
	// asked.
	h.mu.Lock()
	h.controls = nil
	h.mu.Unlock()
	if rc := db.fileControl(sqlite3.SQLITE_FCNTL_LOCK_TIMEOUT, db.buf); rc != sqlite3.SQLITE_NOTFOUND {
		t.Fatalf("the file control for locks that wait: %d", rc)
	}

	// A hint of a size of zero, which the VFSs of every platform take
	// and do nothing about.
	*(*int64)(unsafe.Pointer(db.buf)) = 0
	if rc := db.fileControl(sqlite3.SQLITE_FCNTL_SIZE_HINT, db.buf); rc != rcOK {
		t.Fatalf("another file control: %d", rc)
	}

	h.mu.Lock()
	controls := slices.Clone(h.controls)
	h.mu.Unlock()
	if !slices.Equal(controls, []int32{sqlite3.SQLITE_FCNTL_SIZE_HINT}) {
		t.Fatalf("the file controls that reached the base: %v", controls)
	}

	// A base that does not pass shared memory on: no log.
	plain := registerOver(t, newHookVFS(t).name, testKey(41))
	d, rc := rawOpen(t, plain, filepath.Join(dir, "b.db"), rawDB)
	if rc != rcOK {
		t.Fatalf("open on a base without shared memory: %d", rc)
	}

	defer d.close()

	if w, rc := d.wal(); rc != sqlite3.SQLITE_CANTOPEN || w != nil {
		t.Fatalf("a log on a base without shared memory: %d", rc)
	}
}
