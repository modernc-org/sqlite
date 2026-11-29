// Copyright 2026 The Sqlite Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package sqlite // import "modernc.org/sqlite"

import (
	"context"
	"database/sql"
	"fmt"
	"testing"
)

// TestPrepareContextLeavesLookasideFree checks that statements prepared
// through PrepareContext, which database/sql keeps for reuse (*sql.Stmt),
// leave the connection's lookaside memory to the statements it runs: the
// driver prepares them with SQLITE_PREPARE_PERSISTENT. A statement prepared
// with sqlite3_prepare_v2 holds lookaside slots until it is finalized, so a
// few dozen open ones fill the connection's lookaside, and every small
// allocation SQLite makes after that goes to malloc.
func TestPrepareContextLeavesLookasideFree(t *testing.T) {
	conn, status := dbStatusConn(t)
	ctx := context.Background()
	if _, err := conn.ExecContext(ctx, `create table t (a integer primary key, b text, c real)`); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.ExecContext(ctx, `insert into t values (1, 'x10y', 0.5), (2, 'x20y', 1.5)`); err != nil {
		t.Fatal(err)
	}

	before, _ := status(DBStatusLookasideUsed, false)
	var stmts []*sql.Stmt
	t.Cleanup(func() {
		for _, s := range stmts {
			s.Close()
		}
	})
	for i := range 32 {
		q := fmt.Sprintf(`select a, b, c from t where a > ? and b like '%%%d%%' order by c, a`, i)
		s, err := conn.PrepareContext(ctx, q)
		if err != nil {
			t.Fatal(err)
		}
		stmts = append(stmts, s)
	}
	prepared, _ := status(DBStatusLookasideUsed, false)

	// A statement database/sql keeps is run and kept again: its run must not
	// leave lookaside behind either.
	for i, s := range stmts {
		rows, err := s.QueryContext(ctx, 0)
		if err != nil {
			t.Fatalf("statement %d: %v", i, err)
		}
		for rows.Next() {
		}
		if err := rows.Close(); err != nil {
			t.Fatalf("statement %d: %v", i, err)
		}
	}
	run, _ := status(DBStatusLookasideUsed, false)

	t.Logf("lookaside slots in use: %d before, %d with %d prepared statements open, %d after each ran once", before, prepared, len(stmts), run)
	if prepared != before || run != before {
		t.Errorf("lookaside slots in use with %d prepared statements open: %d, and after each ran once: %d; want %d, as before them", len(stmts), prepared, run, before)
	}
}
