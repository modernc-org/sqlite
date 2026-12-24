// Copyright 2026 The Sqlite Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

// Package coldstart tests sqlite.SeparatePageCaches, and
// sqlite.RegisterPageCache after it, in a process where nothing has
// initialized SQLite before. The test binary of package sqlite cannot do that:
// it imports modernc.org/sqlite/vec, whose init initializes SQLite, and built
// with -tags pcachepool it registers a page cache, which replaces the one the
// setting applies to. Nothing imported here may do either.
package coldstart

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"modernc.org/libc"
	"modernc.org/libc/sys/types"
	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
	"modernc.org/sqlite/pcache"
)

// registerErr is what RegisterPageCache returned after the switch.
var registerErr error

// TestMain makes the switch, which has to come before anything else that
// initializes SQLite, and then tries to register a page cache, which has to
// come before the first connection is opened. Both work once per process.
func TestMain(m *testing.M) {
	if initialized() {
		fmt.Fprintln(os.Stderr, "SQLite is initialized already, this is not a cold start")
		os.Exit(1)
	}
	if prev, err := sqlite.SeparatePageCaches(true); prev || err != nil {
		fmt.Fprintf(os.Stderr, "SeparatePageCaches(true): prev = %v, err = %v, want false, nil\n", prev, err)
		os.Exit(1)
	}
	if !initialized() {
		// The first open would do it then, and clear the flag.
		fmt.Fprintln(os.Stderr, "SeparatePageCaches(true) did not initialize SQLite")
		os.Exit(1)
	}
	registerErr = sqlite.RegisterPageCache(pcache.New())
	os.Exit(m.Run())
}

// initialized reports whether SQLite has been initialized, after which
// sqlite3_config refuses SQLITE_CONFIG_MEMSTATUS. Before that the call changes
// nothing: the library is compiled with SQLITE_DEFAULT_MEMSTATUS=0.
func initialized() bool {
	tls := libc.NewTLS()
	defer tls.Close()

	const vaSlot = 8 // libc.VaList stride per argument, all targets
	args := libc.Xmalloc(tls, types.Size_t(vaSlot))
	if args == 0 {
		panic("out of memory")
	}
	defer libc.Xfree(tls, args)

	return sqlite3.Xsqlite3_config(tls, sqlite3.SQLITE_CONFIG_MEMSTATUS, libc.VaList(args, int32(0))) != sqlite3.SQLITE_OK
}

// TestRegisterPageCache checks that a page cache registered after the switch
// is refused, with an error that says why. Nothing but the switch can be the
// reason here: without it RegisterPageCache succeeds.
func TestRegisterPageCache(t *testing.T) {
	if registerErr == nil {
		t.Fatal("RegisterPageCache succeeded after SeparatePageCaches(true)")
	}
	for _, s := range []string{"already initialized", "SeparatePageCaches"} {
		if !strings.Contains(registerErr.Error(), s) {
			t.Errorf("RegisterPageCache after SeparatePageCaches(true): err = %v, want one containing %q", registerErr, s)
		}
	}
}

// TestSeparatePageCaches checks that a connection finds its pages still
// cached after another one has read a table ten times its own cache_size, and
// so that the first open has not cleared the flag SeparatePageCaches sets.
func TestSeparatePageCaches(t *testing.T) {
	if !sqlite.SeparatePageCachesEnabled() {
		t.Fatal("SeparatePageCachesEnabled() = false")
	}

	ctx := context.Background()
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "cache.db")+"?_pragma=cache_size(100)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	if _, err := db.ExecContext(ctx, `PRAGMA page_size=4096;
		CREATE TABLE t(id INTEGER PRIMARY KEY, v BLOB);
		WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i < 1000)
		INSERT INTO t SELECT i, zeroblob(3900) FROM n`); err != nil {
		t.Fatal(err)
	}

	var conns [2]*sql.Conn
	for i := range conns {
		if conns[i], err = db.Conn(ctx); err != nil {
			t.Fatal(err)
		}
		defer conns[i].Close()
	}
	idle, busy := conns[0], conns[1]
	read := func(c *sql.Conn, rows int) {
		var n int
		if err := c.QueryRowContext(ctx, "SELECT count(v) FROM t WHERE id <= ?", rows).Scan(&n); err != nil || n != rows {
			t.Fatalf("read %d rows, err = %v, want %d, nil", n, err, rows)
		}
	}
	misses := func(c *sql.Conn) (n int) {
		if err := c.Raw(func(dc any) (err error) {
			n, _, err = dc.(sqlite.DBStatus).Status(sqlite.DBStatusCacheMiss, true)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return n
	}

	misses(idle)
	read(idle, 50) // a page each
	if n := misses(idle); n == 0 {
		t.Fatal("the first read took no page from the file")
	}
	read(busy, 1000)
	read(idle, 50)
	if n := misses(idle); n != 0 {
		t.Fatalf("a connection lost cached pages to another one and read %d again", n)
	}
}
