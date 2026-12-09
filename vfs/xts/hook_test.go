// Copyright 2026 The Sqlite Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package xts

import (
	"sync"
	"testing"
	"unsafe"

	"modernc.org/libc"
	sqlite3 "modernc.org/sqlite/lib"
)

// hookVFS is a VFS for the tests that passes everything on to SQLite's
// default one and lets a test see and change what goes by: it is what the
// encrypting VFS is put on top of when a test needs to know what reached
// the storage, or to stop it.
type hookVFS struct {
	name string
	vfs  uintptr
	base uintptr

	mu sync.Mutex
	// written is everything written, by the name the file was opened
	// under; files without a name are under "".
	written map[string][]byte
	opens   map[string]int // opens by name
	// beforeDelete and afterDelete are called around the deletion of a file.
	beforeDelete, afterDelete func(name string)
	// failOpen, if it returns a result code other than SQLITE_OK, is the
	// result of the open; with leave set the file of the base stays open
	// with its methods, as a VFS may leave it.
	failOpen func(name string, flags int32) (rc int32, leave bool)
	// onName is called with the name of every open, as the pointer the
	// VFS was given.
	onName func(zName uintptr, flags int32)
	// onWrite is called with every write. If it returns a result code
	// other than SQLITE_OK, only the first keep bytes are written and the
	// code is the result of the write.
	onWrite func(name string, p []byte, off int64) (keep int, rc int32)
	// onShm is called with every call of a method of shared memory. If it
	// returns a result code other than SQLITE_OK for a map or a lock, the
	// call is not passed on and the code is its result.
	onShm func(name, call string) int32
	shm   bool // give the methods of shared memory where the base has them
	// own, if not nil, is shared memory the VFS keeps itself, by the name
	// of the database, for a base that has none: memory of the process and
	// the locks on it, as the default VFSs have them inside one process.
	own      map[string]*hookShm
	controls []int32 // the file controls that went by
	locks    int     // locks asked for
	opened   int     // files the VFS gave its methods to
	closes   int     // files closed
	gone     bool
	tls      *libc.TLS
}

// unregister takes the VFS away while the test is still running.
func (h *hookVFS) unregister() {
	if !h.gone {
		h.gone = true
		sqlite3.Xsqlite3_vfs_unregister(h.tls, h.vfs)
	}
}

type hookFile struct {
	v    *hookVFS
	name string
	p    uintptr

	shared, excl uint16 // the locks it holds in the shared memory of the VFS
}

type hookShm struct {
	regions []uintptr
	locks   [sqlite3.SQLITE_SHM_NLOCK]int // holders of a shared lock, or -1
}

var hookMethods, hookMethodsShm, hookMethodsOwn = sqlite3.Tsqlite3_io_methods{FiVersion: 1}, sqlite3.Tsqlite3_io_methods{FiVersion: 2}, sqlite3.Tsqlite3_io_methods{FiVersion: 2}

func init() {
	for _, m := range []*sqlite3.Tsqlite3_io_methods{&hookMethods, &hookMethodsShm, &hookMethodsOwn} {
		set(&m.FxClose, hClose)
		set(&m.FxRead, hRead)
		set(&m.FxWrite, hWrite)
		set(&m.FxTruncate, hTruncate)
		set(&m.FxSync, hSync)
		set(&m.FxFileSize, hFileSize)
		set(&m.FxLock, hLock)
		set(&m.FxUnlock, hUnlock)
		set(&m.FxCheckReservedLock, hCheckReservedLock)
		set(&m.FxFileControl, hFileControl)
		set(&m.FxSectorSize, hSectorSize)
		set(&m.FxDeviceCharacteristics, hDeviceCharacteristics)
	}

	set(&hookMethodsShm.FxShmMap, hShmMap)
	set(&hookMethodsShm.FxShmLock, hShmLock)
	set(&hookMethodsShm.FxShmBarrier, hShmBarrier)
	set(&hookMethodsShm.FxShmUnmap, hShmUnmap)
	set(&hookMethodsOwn.FxShmMap, hOwnMap)
	set(&hookMethodsOwn.FxShmLock, hOwnLock)
	set(&hookMethodsOwn.FxShmBarrier, hOwnBarrier)
	set(&hookMethodsOwn.FxShmUnmap, hOwnUnmap)
}

// newShmVFS registers a hookVFS over the VFS called base, which has no
// shared memory, and keeps one for it: a base on which SQLite has a
// write-ahead log for any number of connections of this process, and on
// which the encrypting VFS has one.
func newShmVFS(t testing.TB, base string) *hookVFS {
	h := newHookVFSOver(t, base, false)
	h.own = map[string]*hookShm{}
	t.Cleanup(func() {
		for _, m := range h.own {
			for _, p := range m.regions {
				sqlite3.Xsqlite3_free(h.tls, p)
			}
		}
	})
	return h
}

// newHookVFS registers a hookVFS over SQLite's default VFS for the time of
// the test. Its files have no shared memory: for the encrypting VFS on top
// of it, it is a base on which there is no write-ahead log.
func newHookVFS(t testing.TB) *hookVFS { return newHookVFSOver(t, "", false) }

// newHookVFSOver registers a hookVFS over the VFS called base, with the
// methods of shared memory passed on if shm is set.
func newHookVFSOver(t testing.TB, base string, shm bool) *hookVFS {
	t.Helper()
	tls := libc.NewTLS()
	h := &hookVFS{written: map[string][]byte{}, opens: map[string]int{}, tls: tls, shm: shm}
	if h.base = sqlite3.Xsqlite3_vfs_find(tls, 0); base != "" {
		name := cstring(tls, base)
		h.base = sqlite3.Xsqlite3_vfs_find(tls, name)
		sqlite3.Xsqlite3_free(tls, name)
		if h.base == 0 {
			t.Fatalf("no VFS called %s", base)
		}
	}

	handle := addObject(h)
	h.name = "hook" + string(rune('a'+handle%26)) + string(rune('a'+handle/26%26)) + string(rune('a'+handle/676%26))
	h.vfs = alloc(tls, int(unsafe.Sizeof(sqlite3.Tsqlite3_vfs{})))
	b, v := vfsOf(h.base), vfsOf(h.vfs)
	*v = *b // the methods that take no file and no name ignore the VFS they are given
	v.FiVersion = 1
	v.FpNext = 0
	v.FszOsFile = b.FszOsFile + int32(hdrSize)
	v.FzName = cstring(tls, h.name)
	v.FpAppData = handle
	set(&v.FxOpen, hOpen)
	set(&v.FxDelete, hDelete)
	set(&v.FxAccess, hAccess)
	set(&v.FxFullPathname, hFullPathname)
	if rc := sqlite3.Xsqlite3_vfs_register(tls, h.vfs, 0); rc != sqlite3.SQLITE_OK {
		t.Fatalf("registering the hook VFS: %d", rc)
	}

	t.Cleanup(func() {
		h.unregister()
		sqlite3.Xsqlite3_free(tls, v.FzName)
		sqlite3.Xsqlite3_free(tls, h.vfs)
		objects.Delete(handle)
		tls.Close()
	})
	return h
}

func hookOf(pVfs uintptr) *hookVFS {
	o, _ := objects.Load(vfsOf(pVfs).FpAppData)
	return o.(*hookVFS)
}

func hookFileOf(pFile uintptr) *hookFile {
	o, _ := objects.Load((*fileHdr)(unsafe.Pointer(pFile)).handle)
	return o.(*hookFile)
}

func hOpen(tls *libc.TLS, pVfs, zName, pFile uintptr, flags int32, pOut uintptr) int32 {
	h := hookOf(pVfs)
	hdr := (*fileHdr)(unsafe.Pointer(pFile))
	hdr.methods, hdr.handle = 0, 0
	name := ""
	if zName != 0 {
		name = libc.GoString(zName)
	}

	h.mu.Lock()
	onName := h.onName
	h.mu.Unlock()
	if onName != nil && zName != 0 {
		onName(zName, flags)
	}

	base := pFile + hdrSize
	rc := fn[func(*libc.TLS, uintptr, uintptr, uintptr, int32, uintptr) int32](vfsOf(h.base).FxOpen)(tls, h.base, zName, base, flags, pOut)
	if rc != sqlite3.SQLITE_OK {
		return rc
	}

	f := &hookFile{v: h, name: name, p: base}
	h.mu.Lock()
	fail := h.failOpen
	h.opens[name]++
	h.mu.Unlock()
	if fail != nil {
		if rc, leave := fail(name, flags); rc != sqlite3.SQLITE_OK {
			if leave {
				// The methods stay set: whoever opened the file closes it.
				h.mu.Lock()
				h.opened++
				h.mu.Unlock()
				hdr.handle = addObject(f)
				hdr.methods = uintptr(unsafe.Pointer(&hookMethods))
				return rc
			}

			fn[func(*libc.TLS, uintptr) int32](methodsOf(base).FxClose)(tls, base)
			return rc
		}
	}

	h.mu.Lock()
	h.opened++
	h.mu.Unlock()
	hdr.handle = addObject(f)
	hdr.methods = uintptr(unsafe.Pointer(&hookMethods))
	switch {
	case h.shm && hasShm(base):
		hdr.methods = uintptr(unsafe.Pointer(&hookMethodsShm))
	case h.own != nil && flags&sqlite3.SQLITE_OPEN_MAIN_DB != 0:
		hdr.methods = uintptr(unsafe.Pointer(&hookMethodsOwn))
	}

	return rc
}

func hOwnMap(tls *libc.TLS, pFile uintptr, region, size, extend int32, pp uintptr) int32 {
	f := hookFileOf(pFile)
	out := (*uintptr)(unsafe.Pointer(pp))
	*out = 0
	f.v.mu.Lock()
	defer f.v.mu.Unlock()

	m := f.v.own[f.name]
	if m == nil {
		m = &hookShm{}
		f.v.own[f.name] = m
	}

	for len(m.regions) <= int(region) {
		if extend == 0 {
			return sqlite3.SQLITE_OK
		}

		m.regions = append(m.regions, alloc(tls, int(size)))
	}

	*out = m.regions[region]
	return sqlite3.SQLITE_OK
}

func hOwnLock(tls *libc.TLS, pFile uintptr, offset, n, flags int32) int32 {
	f := hookFileOf(pFile)
	f.v.mu.Lock()
	defer f.v.mu.Unlock()

	m := f.v.own[f.name]
	if m == nil {
		return sqlite3.SQLITE_IOERR_SHMLOCK
	}

	for pass := 0; pass < 2; pass++ {
		for i := offset; i < offset+n; i++ {
			bit := uint16(1) << i
			switch {
			case flags&sqlite3.SQLITE_SHM_UNLOCK != 0:
				if pass == 1 && f.excl&bit != 0 {
					m.locks[i], f.excl = 0, f.excl&^bit
				} else if pass == 1 && f.shared&bit != 0 {
					m.locks[i], f.shared = m.locks[i]-1, f.shared&^bit
				}
			case flags&sqlite3.SQLITE_SHM_SHARED != 0:
				if f.shared&bit != 0 {
					continue
				}

				if pass == 0 && m.locks[i] < 0 {
					return sqlite3.SQLITE_BUSY
				} else if pass == 1 {
					m.locks[i], f.shared = m.locks[i]+1, f.shared|bit
				}
			default:
				if pass == 0 && m.locks[i] != 0 {
					return sqlite3.SQLITE_BUSY
				} else if pass == 1 {
					m.locks[i], f.excl = -1, f.excl|bit
				}
			}
		}
	}

	return sqlite3.SQLITE_OK
}

func hOwnBarrier(tls *libc.TLS, pFile uintptr) {
	f := hookFileOf(pFile)
	f.v.mu.Lock()
	defer f.v.mu.Unlock()
}

func hOwnUnmap(tls *libc.TLS, pFile uintptr, del int32) int32 {
	hOwnLock(tls, pFile, 0, sqlite3.SQLITE_SHM_NLOCK, sqlite3.SQLITE_SHM_UNLOCK)
	f := hookFileOf(pFile)
	f.v.mu.Lock()
	defer f.v.mu.Unlock()

	if m := f.v.own[f.name]; m != nil && del != 0 {
		for _, p := range m.regions {
			sqlite3.Xsqlite3_free(tls, p)
		}

		delete(f.v.own, f.name)
	}

	return sqlite3.SQLITE_OK
}

func hDelete(tls *libc.TLS, pVfs, zName uintptr, syncDir int32) int32 {
	h := hookOf(pVfs)
	name := libc.GoString(zName)
	h.mu.Lock()
	before, after := h.beforeDelete, h.afterDelete
	h.mu.Unlock()
	if before != nil {
		before(name)
	}

	rc := fn[func(*libc.TLS, uintptr, uintptr, int32) int32](vfsOf(h.base).FxDelete)(tls, h.base, zName, syncDir)
	if after != nil {
		after(name)
	}

	return rc
}

func hAccess(tls *libc.TLS, pVfs, zName uintptr, flags int32, pRes uintptr) int32 {
	h := hookOf(pVfs)
	return fn[func(*libc.TLS, uintptr, uintptr, int32, uintptr) int32](vfsOf(h.base).FxAccess)(tls, h.base, zName, flags, pRes)
}

func hFullPathname(tls *libc.TLS, pVfs, zName uintptr, nOut int32, zOut uintptr) int32 {
	h := hookOf(pVfs)
	return fn[func(*libc.TLS, uintptr, uintptr, int32, uintptr) int32](vfsOf(h.base).FxFullPathname)(tls, h.base, zName, nOut, zOut)
}

func hClose(tls *libc.TLS, pFile uintptr) int32 {
	hdr := (*fileHdr)(unsafe.Pointer(pFile))
	f := hookFileOf(pFile)
	f.v.mu.Lock()
	f.v.closes++
	f.v.mu.Unlock()
	rc := fn[func(*libc.TLS, uintptr) int32](methodsOf(f.p).FxClose)(tls, f.p)
	objects.Delete(hdr.handle)
	hdr.methods, hdr.handle = 0, 0
	return rc
}

func hRead(tls *libc.TLS, pFile, zBuf uintptr, n int32, off int64) int32 {
	f := hookFileOf(pFile)
	return fn[func(*libc.TLS, uintptr, uintptr, int32, int64) int32](methodsOf(f.p).FxRead)(tls, f.p, zBuf, n, off)
}

func hWrite(tls *libc.TLS, pFile, zBuf uintptr, n int32, off int64) int32 {
	f := hookFileOf(pFile)
	p := unsafe.Slice((*byte)(unsafe.Pointer(zBuf)), n)
	f.v.mu.Lock()
	f.v.written[f.name] = append(f.v.written[f.name], p...)
	onWrite := f.v.onWrite
	f.v.mu.Unlock()
	if onWrite != nil {
		if keep, rc := onWrite(f.name, p, off); rc != sqlite3.SQLITE_OK {
			if keep > 0 {
				fn[func(*libc.TLS, uintptr, uintptr, int32, int64) int32](methodsOf(f.p).FxWrite)(tls, f.p, zBuf, int32(min(keep, int(n))), off)
			}

			return rc
		}
	}

	return fn[func(*libc.TLS, uintptr, uintptr, int32, int64) int32](methodsOf(f.p).FxWrite)(tls, f.p, zBuf, n, off)
}

func (f *hookFile) shm(call string) int32 {
	f.v.mu.Lock()
	onShm := f.v.onShm
	f.v.mu.Unlock()
	if onShm != nil {
		return onShm(f.name, call)
	}

	return sqlite3.SQLITE_OK
}

func hShmMap(tls *libc.TLS, pFile uintptr, region, size, extend int32, pp uintptr) int32 {
	f := hookFileOf(pFile)
	call := "map"
	if extend != 0 {
		call = "map and make"
	}

	if rc := f.shm(call); rc != sqlite3.SQLITE_OK {
		*(*uintptr)(unsafe.Pointer(pp)) = 0
		return rc
	}

	return fn[func(*libc.TLS, uintptr, int32, int32, int32, uintptr) int32](methodsOf(f.p).FxShmMap)(tls, f.p, region, size, extend, pp)
}

func hShmLock(tls *libc.TLS, pFile uintptr, offset, n, flags int32) int32 {
	f := hookFileOf(pFile)
	call := "lock"
	if flags&sqlite3.SQLITE_SHM_UNLOCK != 0 {
		call = "unlock"
	}

	if rc := f.shm(call); rc != sqlite3.SQLITE_OK && call == "lock" {
		return rc
	}

	return fn[func(*libc.TLS, uintptr, int32, int32, int32) int32](methodsOf(f.p).FxShmLock)(tls, f.p, offset, n, flags)
}

func hShmBarrier(tls *libc.TLS, pFile uintptr) {
	f := hookFileOf(pFile)
	f.shm("barrier")
	fn[func(*libc.TLS, uintptr)](methodsOf(f.p).FxShmBarrier)(tls, f.p)
}

func hShmUnmap(tls *libc.TLS, pFile uintptr, del int32) int32 {
	f := hookFileOf(pFile)
	f.shm("unmap")
	return fn[func(*libc.TLS, uintptr, int32) int32](methodsOf(f.p).FxShmUnmap)(tls, f.p, del)
}

func hTruncate(tls *libc.TLS, pFile uintptr, size int64) int32 {
	f := hookFileOf(pFile)
	return fn[func(*libc.TLS, uintptr, int64) int32](methodsOf(f.p).FxTruncate)(tls, f.p, size)
}

func hSync(tls *libc.TLS, pFile uintptr, flags int32) int32 {
	f := hookFileOf(pFile)
	return fn[func(*libc.TLS, uintptr, int32) int32](methodsOf(f.p).FxSync)(tls, f.p, flags)
}

func hFileSize(tls *libc.TLS, pFile, pSize uintptr) int32 {
	f := hookFileOf(pFile)
	return fn[func(*libc.TLS, uintptr, uintptr) int32](methodsOf(f.p).FxFileSize)(tls, f.p, pSize)
}

func hLock(tls *libc.TLS, pFile uintptr, level int32) int32 {
	f := hookFileOf(pFile)
	f.v.mu.Lock()
	f.v.locks++
	f.v.mu.Unlock()
	return fn[func(*libc.TLS, uintptr, int32) int32](methodsOf(f.p).FxLock)(tls, f.p, level)
}

func hUnlock(tls *libc.TLS, pFile uintptr, level int32) int32 {
	f := hookFileOf(pFile)
	return fn[func(*libc.TLS, uintptr, int32) int32](methodsOf(f.p).FxUnlock)(tls, f.p, level)
}

func hCheckReservedLock(tls *libc.TLS, pFile, pRes uintptr) int32 {
	f := hookFileOf(pFile)
	return fn[func(*libc.TLS, uintptr, uintptr) int32](methodsOf(f.p).FxCheckReservedLock)(tls, f.p, pRes)
}

func hFileControl(tls *libc.TLS, pFile uintptr, op int32, pArg uintptr) int32 {
	f := hookFileOf(pFile)
	f.v.mu.Lock()
	f.v.controls = append(f.v.controls, op)
	f.v.mu.Unlock()
	return fn[func(*libc.TLS, uintptr, int32, uintptr) int32](methodsOf(f.p).FxFileControl)(tls, f.p, op, pArg)
}

func hSectorSize(tls *libc.TLS, pFile uintptr) int32 {
	f := hookFileOf(pFile)
	return fn[func(*libc.TLS, uintptr) int32](methodsOf(f.p).FxSectorSize)(tls, f.p)
}

func hDeviceCharacteristics(tls *libc.TLS, pFile uintptr) int32 {
	f := hookFileOf(pFile)
	return fn[func(*libc.TLS, uintptr) int32](methodsOf(f.p).FxDeviceCharacteristics)(tls, f.p)
}
