// Copyright 2026 The Sqlite Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package xts

import (
	"sync"
	"sync/atomic"
	"unsafe"

	"modernc.org/libc"
	sqlite3 "modernc.org/sqlite/lib"
)

// walRegion is the size of a region of the wal-index, WALINDEX_PGSZ of
// wal.c.
const walRegion = 32768

// walNode is a database that has a write-ahead log open through a
// registration: what the connections of the registration share of it.
//
// SQLite keeps an index of a log, the wal-index, in memory the VFS gives it,
// which the default VFSs keep in a file next to the database so that
// processes can share it. The index holds checksums of the content of pages,
// so the package does not let it reach a file: the node holds it in memory
// of the process, and the locks SQLite takes on it are kept here.
//
// That limits a log to one process. The others are kept out with the locks
// of the base: for as long as it exists, the node holds, on a file of the
// base of its own, every lock the wal-index of the base has, exclusively.
// A process that opens the log through the package fails to make its node
// and gets SQLITE_BUSY from the opening of the log.
//
// A process that opens the database without the package uses the wal-index
// of the base. The node sets the header of that index to zeros, which is the
// only thing the package ever writes there. An index without a header is one
// SQLite has to build again from the log before it does anything with the
// log: while the node is there it cannot, for want of the locks, and
// afterwards it reads a log of a version it does not know and gives up. This
// also holds for a process that had the database open before the node was
// made and had an index of an empty log then: without it, that process
// would take the log for still empty when it closes, and delete it.
//
// A node is made when the first log of a database is opened and is gone
// when the last is closed.
type walNode struct {
	reg  *registration
	name string // of the database, as SQLite opens it
	refs int    // the logs open; guarded by reg.nodesMu
	dead atomic.Bool

	// sh is what the layouts of the open logs share.
	sh walShared

	// file is a file of the base on the database, opened for the locks of
	// the wal-index of the base and for nothing else, and zName the name it
	// was opened under: the base keeps the pointer.
	file  uintptr
	zName uintptr

	mu      sync.Mutex
	regions []uintptr
	// locks is, for each of the locks of the wal-index, the number of
	// handles that hold it shared, or -1 if one holds it exclusively.
	locks [sqlite3.SQLITE_SHM_NLOCK]int
	held  map[*shimFile]*walHeld
}

// walHeld is what one database handle holds of the locks of a node.
type walHeld struct{ shared, excl uint16 }

// acquire returns the node of the database called name for one more log,
// and makes it if there is none.
func (r *registration) acquire(tls *libc.TLS, name string) (*walNode, int32) {
	r.nodesMu.Lock()
	defer r.nodesMu.Unlock()

	if n := r.nodes[name]; n != nil {
		n.refs++
		return n, sqlite3.SQLITE_OK
	}

	n := &walNode{reg: r, name: name, refs: 1, held: map[*shimFile]*walHeld{}}
	if rc := n.open(tls); rc != sqlite3.SQLITE_OK {
		return nil, rc
	}

	if r.nodes == nil {
		r.nodes = map[string]*walNode{}
	}

	r.nodes[name] = n
	r.open.Add(1)
	return n, sqlite3.SQLITE_OK
}

// drop gives back what acquire returned, for the log of the connection whose
// database file was opened under the name zDB, or under no name SQLite has.
// The node of the last log is taken apart before the count of open files
// goes down.
func (r *registration) drop(tls *libc.TLS, n *walNode, zDB uintptr) {
	r.nodesMu.Lock()
	defer r.nodesMu.Unlock()

	if n.refs--; n.refs > 0 {
		return
	}

	delete(r.nodes, n.name)

	// The file the base keeps its wal-index in may go when nobody can be
	// about to lock it: a process gets to the log only with a shared lock
	// on the database, and has none while the connection that closes this
	// log holds the exclusive one. SQLite holds it when it closes the last
	// connection, and all the time in exclusive locking mode. It is the
	// lock of that connection alone that counts: it cannot give the lock
	// up while it is here closing its log, and what is recorded of the
	// lock of another connection may be a moment old.
	remove := false
	for db := range r.dbs[n.name] {
		if zDB != 0 && db.zName == zDB && db.level.Load() >= sqlite3.SQLITE_LOCK_EXCLUSIVE {
			remove = true
		}
	}

	n.close(tls, remove)
	r.open.Add(-1)
}

// open opens the file of the node and takes the locks that keep other
// processes out. On failure nothing is left open.
func (n *walNode) open(tls *libc.TLS) int32 {
	r := n.reg
	b := vfsOf(r.base)
	name := cstring(tls, n.name)
	if name == 0 {
		return sqlite3.SQLITE_NOMEM
	}

	// The base may read query parameters behind the name it is given, as
	// the default VFSs do: the name is made the way SQLite makes its own,
	// with none.
	n.zName = sqlite3.Xsqlite3_create_filename(tls, name, name+uintptr(len(n.name)), name+uintptr(len(n.name)), 0, 0)
	sqlite3.Xsqlite3_free(tls, name)
	n.file = alloc(tls, int(b.FszOsFile))
	if n.zName == 0 || n.file == 0 {
		n.free(tls)
		return sqlite3.SQLITE_NOMEM
	}

	flags := int32(sqlite3.SQLITE_OPEN_READONLY | sqlite3.SQLITE_OPEN_MAIN_DB)
	rc := fn[func(*libc.TLS, uintptr, uintptr, uintptr, int32, uintptr) int32](b.FxOpen)(tls, r.base, n.zName, n.file, flags, 0)
	opened := (*sqlite3.Tsqlite3_file)(unsafe.Pointer(n.file)).FpMethods != 0
	if rc == sqlite3.SQLITE_OK && opened && hasShm(n.file) {
		if rc = n.lock(tls); rc == sqlite3.SQLITE_OK {
			return rc
		}
	} else if rc != sqlite3.SQLITE_NOMEM {
		rc = sqlite3.SQLITE_CANTOPEN
	}

	if opened {
		fn[func(*libc.TLS, uintptr) int32](methodsOf(n.file).FxClose)(tls, n.file)
	}

	n.free(tls)
	return rc
}

// hasShm reports whether a file of the base has the methods of shared
// memory, with which SQLite keeps a log that is not of one connection.
func hasShm(pFile uintptr) bool {
	m := methodsOf(pFile)
	return m.FiVersion >= 2 && m.FxShmMap != 0 && m.FxShmLock != 0 && m.FxShmBarrier != 0 && m.FxShmUnmap != 0
}

const (
	shmLockAll   = sqlite3.SQLITE_SHM_LOCK | sqlite3.SQLITE_SHM_EXCLUSIVE
	shmUnlockAll = sqlite3.SQLITE_SHM_UNLOCK | sqlite3.SQLITE_SHM_EXCLUSIVE

	// walIndexHeader is how the wal-index begins: two copies of its
	// header and the state of the checkpoints, WALINDEX_HDR_SIZE of wal.c.
	walIndexHeader = 136
)

// lock attaches the file of the node to the wal-index of the base, takes
// all of its locks, which a process has when it is the only one that can
// use the log, and sets the header of that index to zeros.
func (n *walNode) lock(tls *libc.TLS) int32 {
	m := methodsOf(n.file)
	out := alloc(tls, int(unsafe.Sizeof(uintptr(0))))
	if out == 0 {
		return sqlite3.SQLITE_NOMEM
	}

	defer sqlite3.Xsqlite3_free(tls, out)

	// First without making the region, as SQLite does before it has the
	// lock under which the index is written, then with.
	shmMap := func(extend int32) int32 {
		return fn[func(*libc.TLS, uintptr, int32, int32, int32, uintptr) int32](m.FxShmMap)(tls, n.file, 0, walRegion, extend, out)
	}

	rc := shmMap(0)
	if rc == sqlite3.SQLITE_OK {
		if rc = fn[func(*libc.TLS, uintptr, int32, int32, int32) int32](m.FxShmLock)(tls, n.file, 0, sqlite3.SQLITE_SHM_NLOCK, shmLockAll); rc == sqlite3.SQLITE_OK {
			if rc = shmMap(1); rc == sqlite3.SQLITE_OK {
				if p := *(*uintptr)(unsafe.Pointer(out)); p != 0 {
					clear(unsafe.Slice((*byte)(unsafe.Pointer(p)), walIndexHeader))
					fn[func(*libc.TLS, uintptr)](m.FxShmBarrier)(tls, n.file)
					return rc
				}

				rc = sqlite3.SQLITE_CANTOPEN
			}

			fn[func(*libc.TLS, uintptr, int32, int32, int32) int32](m.FxShmLock)(tls, n.file, 0, sqlite3.SQLITE_SHM_NLOCK, shmUnlockAll)
		}
	}

	if rc != sqlite3.SQLITE_BUSY && rc != sqlite3.SQLITE_NOMEM {
		// A wal-index of the base that cannot be written, or cannot be
		// made, among others.
		rc = sqlite3.SQLITE_CANTOPEN
	}

	fn[func(*libc.TLS, uintptr, int32) int32](m.FxShmUnmap)(tls, n.file, 0)
	return rc
}

// close gives up the locks and the file of the node, and with remove the
// file the base keeps its wal-index in.
func (n *walNode) close(tls *libc.TLS, remove bool) {
	n.mu.Lock()
	n.dead.Store(true)
	for _, p := range n.regions {
		sqlite3.Xsqlite3_free(tls, p)
	}

	n.regions, n.held = nil, nil
	n.mu.Unlock()
	m := methodsOf(n.file)
	fn[func(*libc.TLS, uintptr, int32, int32, int32) int32](m.FxShmLock)(tls, n.file, 0, sqlite3.SQLITE_SHM_NLOCK, shmUnlockAll)
	flag := int32(0)
	if remove {
		flag = 1
	}

	fn[func(*libc.TLS, uintptr, int32) int32](m.FxShmUnmap)(tls, n.file, flag)
	fn[func(*libc.TLS, uintptr) int32](m.FxClose)(tls, n.file)
	n.free(tls)
}

func (n *walNode) free(tls *libc.TLS) {
	sqlite3.Xsqlite3_free(tls, n.file)
	if n.zName != 0 {
		sqlite3.Xsqlite3_free_filename(tls, n.zName)
	}

	n.file, n.zName = 0, 0
}

// release gives up every lock of the wal-index the handle f holds. The
// caller holds n.mu.
func (n *walNode) release(f *shimFile, mask uint16) {
	h := n.held[f]
	if h == nil {
		return
	}

	for i := range n.locks {
		switch bit := uint16(1) << i; {
		case mask&bit == 0:
		case h.excl&bit != 0:
			n.locks[i] = 0
		case h.shared&bit != 0:
			n.locks[i]--
		}
	}

	h.excl &^= mask
	h.shared &^= mask
	if h.excl|h.shared == 0 {
		delete(n.held, f)
	}
}

// wal returns the node of the database f is, if a log of it is open.
func (f *shimFile) wal() *walNode {
	if n := f.node; n != nil && !n.dead.Load() {
		return n
	}

	r := f.reg
	r.nodesMu.Lock()
	f.node = r.nodes[f.name]
	r.nodesMu.Unlock()
	return f.node
}

// fShmMap gives SQLite a region of the wal-index: memory of the process,
// zero when the node was made, so that the first connection of a process
// builds the index from the log, as SQLite does after a crash.
func fShmMap(tls *libc.TLS, pFile uintptr, region, size, extend int32, pp uintptr) int32 {
	out := (*uintptr)(unsafe.Pointer(pp))
	*out = 0
	f := fileOf(pFile)
	n := f.wal()
	if n == nil || size != walRegion || region < 0 {
		return sqlite3.SQLITE_IOERR_SHMMAP
	}

	n.mu.Lock()
	defer n.mu.Unlock()

	for len(n.regions) <= int(region) {
		if extend == 0 {
			return sqlite3.SQLITE_OK
		}

		p := alloc(tls, walRegion)
		if p == 0 {
			return sqlite3.SQLITE_NOMEM
		}

		n.regions = append(n.regions, p)
	}

	*out = n.regions[region]
	return sqlite3.SQLITE_OK
}

// fShmLock is the locks of the wal-index among the connections of the
// process, by the rules of the default VFSs: a lock is held shared by any
// number of handles or exclusively by one, a range is locked exclusively as
// a whole or not at all, a shared lock a handle already holds is granted
// again, and an unlock gives up what the handle holds and nothing else.
func fShmLock(tls *libc.TLS, pFile uintptr, offset, count, flags int32) int32 {
	f := fileOf(pFile)
	n := f.wal()
	if n == nil || offset < 0 || count < 1 || offset+count > sqlite3.SQLITE_SHM_NLOCK {
		return sqlite3.SQLITE_IOERR_SHMLOCK
	}

	mask := uint16(1)<<(offset+count) - uint16(1)<<offset
	n.mu.Lock()
	defer n.mu.Unlock()

	if flags&sqlite3.SQLITE_SHM_UNLOCK != 0 {
		n.release(f, mask)
		return sqlite3.SQLITE_OK
	}

	h := n.held[f]
	if h == nil {
		h = &walHeld{}
	}

	shared := flags&sqlite3.SQLITE_SHM_SHARED != 0
	for i := offset; i < offset+count; i++ {
		switch bit := uint16(1) << i; {
		case shared && h.shared&bit != 0, !shared && h.excl&bit != 0:
		case shared && n.locks[i] < 0, !shared && n.locks[i] != 0:
			return sqlite3.SQLITE_BUSY
		}
	}

	for i := offset; i < offset+count; i++ {
		switch bit := uint16(1) << i; {
		case shared && h.shared&bit == 0:
			n.locks[i]++
			h.shared |= bit
		case !shared && h.excl&bit == 0:
			n.locks[i] = -1
			h.excl |= bit
		}
	}

	n.held[f] = h
	return sqlite3.SQLITE_OK
}

// fShmBarrier is a memory barrier: what one connection wrote to the
// wal-index before it is seen by another after it.
func fShmBarrier(tls *libc.TLS, pFile uintptr) {
	n := fileOf(pFile).wal()
	if n == nil {
		return
	}

	n.mu.Lock()
	defer n.mu.Unlock()
}

// fShmUnmap ends the use a handle makes of the wal-index. The memory stays
// for as long as the node; whether the file of the base goes is decided
// when the node does.
func fShmUnmap(tls *libc.TLS, pFile uintptr, _ int32) int32 {
	fShmRelease(fileOf(pFile))
	return sqlite3.SQLITE_OK
}

// fShmRelease gives up every lock of a wal-index the database handle f
// holds.
func fShmRelease(f *shimFile) {
	if n := f.wal(); n != nil {
		n.mu.Lock()
		n.release(f, 1<<sqlite3.SQLITE_SHM_NLOCK-1)
		n.mu.Unlock()
	}

	f.node = nil
}
