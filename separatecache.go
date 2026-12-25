// Copyright 2026 The Sqlite Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package sqlite // import "modernc.org/sqlite"

import (
	"errors"
	"fmt"

	"modernc.org/libc"
	sqlite3 "modernc.org/sqlite/lib"
)

// ErrSeparatePageCachesTooLate is returned by [SeparatePageCaches] when the
// setting can no longer be changed: a connection has already been opened in
// this process, or an attempt to open one has been made. A page cache stays
// in the group it was created in, so switching later would leave the
// connections of one process on different settings. Call SeparatePageCaches
// before the first connection is opened.
var ErrSeparatePageCachesTooLate = errors.New(
	"sqlite: SeparatePageCaches called after the first connection was opened in this process")

// SeparatePageCaches(true) gives each SQLite page cache its own eviction
// group. SeparatePageCaches(false) restores the process-wide shared group
// (the default). SeparatePageCaches returns the previous setting, which
// remains in effect on error.
//
// This module builds SQLite with SQLITE_ENABLE_MEMORY_MANAGEMENT. By default,
// all page caches share one mutex, one LRU list and a target size equal to
// the sum of their cache_size settings. Parallel readers contend for the
// mutex even on cache hits. A large scan can evict other connections' pages,
// and PRAGMA shrink_memory frees all pages on the list. Pages in use or
// awaiting writeback are not on the list.
//
// With separate groups, each cache recycles only its own pages and serves
// cache hits without taking the group mutex. Connections that share a cache
// via cache=shared in a "file:" DSN still share that cache.
//
// In either mode cache_size is a target, not a hard limit. A cache can grow
// past it when there are no pages to recycle.
//
// sqlite3_release_memory frees pages only from the shared group, so it frees
// nothing with separate caches. This package never calls it.
//
// SeparatePageCaches must be called before the first connection is opened.
// From then on the setting is fixed and calls attempting to change it return
// [ErrSeparatePageCachesTooLate]; querying with [SeparatePageCachesEnabled],
// and calling SeparatePageCaches with the value already in effect, always
// work.
//
// Only connections opened through this package count. A program that opens
// connections with modernc.org/sqlite/lib itself must make the switch before
// those as well: a later call is not refused, and leaves the process with page
// caches of both kinds. It must also use this function and not
// SetSeparateCache of that package, which checks nothing and goes unnoticed by
// [SeparatePageCachesEnabled].
//
// The one exception is restoring the setting after sqlite3_shutdown, which
// this package never calls. Shutdown resets SQLite to the shared group but
// leaves [SeparatePageCachesEnabled] unchanged. If it still reports true,
// SeparatePageCaches(true) does nothing. Restore the setting before opening
// the next connection:
//
//	if rc := sqlite3.Xsqlite3_initialize(tls); rc != sqlite3.SQLITE_OK {
//		return fmt.Errorf("sqlite3_initialize returned %d", rc)
//	}
//	sqlite3.SetSeparateCache(sqlite.SeparatePageCachesEnabled())
//
// The switch has no effect together with [RegisterPageCache], which replaces
// the page cache it applies to. A program doing both must register the page
// cache first: changing the setting initializes SQLite, and SQLite accepts no
// page cache after that. Importing modernc.org/sqlite/vec, which initializes
// SQLite too, does not get in the way of SeparatePageCaches.
//
// SeparatePageCaches is safe for concurrent use, and may be called from a
// callback that runs while a connection is being opened, such as
// [PageCache].Create. See https://gitlab.com/cznic/sqlite/-/issues/266 for
// background and measurements.
func SeparatePageCaches(on bool) (prev bool, err error) {
	// The setting is fixed once a connection has been opened. Answer without
	// the gate then: an open holds it while SQLite runs callbacks of the
	// application, and one of those calling this function would wait for
	// itself.
	if pcacheState.opened.Load() {
		if prev = pcacheState.separate; on != prev {
			err = ErrSeparatePageCachesTooLate
		}
		return prev, err
	}

	pcacheState.openGate.Lock()
	defer pcacheState.openGate.Unlock()

	prev = pcacheState.separate
	if on == prev {
		return prev, nil
	}

	// Again, as a connection may have been opened while this call was waiting
	// for the gate.
	if pcacheState.opened.Load() {
		return prev, ErrSeparatePageCachesTooLate
	}

	tls := libc.NewTLS()
	defer tls.Close()

	// Initializing SQLite resets the flag, so that has to happen now and not
	// in the first open.
	if rc := sqlite3.Xsqlite3_initialize(tls); rc != sqlite3.SQLITE_OK {
		return prev, fmt.Errorf("sqlite: Xsqlite3_initialize returned %d", rc)
	}

	sqlite3.SetSeparateCache(on)
	pcacheState.separate = on
	return prev, nil
}

// SeparatePageCachesEnabled reports the setting made with
// [SeparatePageCaches]: whether every page cache in this process gets a group
// of its own. It does not notice that sqlite3_shutdown has reset SQLite to the
// shared group, see there.
func SeparatePageCachesEnabled() bool {
	// No gate once the setting is fixed, see SeparatePageCaches. A callback
	// could not even take the read lock again: it waits if a writer does.
	if !pcacheState.opened.Load() {
		pcacheState.openGate.RLock()
		defer pcacheState.openGate.RUnlock()
	}

	return pcacheState.separate
}
