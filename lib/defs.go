// Copyright 2022 The Sqlite Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package sqlite3

import "modernc.org/libc"

const (
	SQLITE_STATIC    = uintptr(0)  // ((sqlite3_destructor_type)0)
	SQLITE_TRANSIENT = ^uintptr(0) // ((sqlite3_destructor_type)-1)
)

type (
	Sqlite3_index_constraint       = sqlite3_index_constraint
	Sqlite3_index_orderby          = sqlite3_index_orderby
	Sqlite3_index_constraint_usage = sqlite3_index_constraint_usage
)

// SetSeparateCache controls whether new page caches get a private PGroup
// or join pcache1.grp. It neither checks for existing connections nor
// changes their caches.
//
// Prefer SeparatePageCaches in modernc.org/sqlite. SetSeparateCache bypasses
// its locking and does not update SeparatePageCachesEnabled. Call it only
// after [Xsqlite3_initialize] succeeds and while no page cache is being
// created. Both pcache1Init and [Xsqlite3_shutdown] clear the flag.
func SetSeparateCache(on bool) {
	// Exactly 0 or 1: pcache1Create multiplies the size of a PGroup by it.
	_pcache1_g.FseparateCache = 0
	if on {
		_pcache1_g.FseparateCache = 1
	}
}

// SetPcache1Mutex sets the mutex that guards the page memory counters of
// [Xsqlite3_status], as pcache1Init does. pcache1Init does not run when
// another page cache is configured with SQLITE_CONFIG_PCACHE2, but
// sqlite3PageMalloc and sqlite3PageFree still go through pcache1Alloc and
// pcache1Free, which update those counters. Without the mutex connections
// running at the same time race on them.
//
// Call it from the xInit method of such a page cache only: SQLite runs that
// after setting up its mutexes and before any page memory is allocated. The
// mutex is 0 when core mutexes are off, as in pcache1Init.
func SetPcache1Mutex(tls *libc.TLS) {
	_pcache1_g.Fmutex = _sqlite3MutexAlloc(tls, SQLITE_MUTEX_STATIC_PMEM)
}
