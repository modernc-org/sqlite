// Copyright 2026 The Sqlite Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package sqlite

import (
	"database/sql"
	"slices"
	"testing"
)

// In a transaction every run of a *sql.Stmt uses the same driver.Stmt, so a run
// can start while the rows of an earlier one are still open.
func openRowsTx(t *testing.T) *sql.Tx {
	t.Helper()
	db, err := sql.Open(driverName, ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(`
		CREATE TABLE node(id INTEGER PRIMARY KEY, parent INTEGER);
		INSERT INTO node VALUES (1, 0), (2, 0), (3, 1), (4, 1), (5, 3);
	`); err != nil {
		t.Fatal(err)
	}
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { tx.Rollback() })
	return tx
}

func TestStmtQueryWithOpenRowsRecursive(t *testing.T) {
	tx := openRowsTx(t)
	stmt, err := tx.Prepare("SELECT id FROM node WHERE parent = ? ORDER BY id")
	if err != nil {
		t.Fatal(err)
	}
	defer stmt.Close()

	var got []int
	var walk func(parent int)
	walk = func(parent int) {
		rows, err := stmt.Query(parent)
		if err != nil {
			t.Fatalf("children of %d: %v", parent, err)
		}
		defer rows.Close()
		for rows.Next() {
			var id int
			if err := rows.Scan(&id); err != nil {
				t.Fatal(err)
			}
			got = append(got, id)
			walk(id)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
	}
	// Twice, so that the statement is also used again once its rows closed.
	walk(0)
	walk(0)
	if want := []int{1, 3, 5, 4, 2, 1, 3, 5, 4, 2}; !slices.Equal(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

func TestStmtRunWithOpenRows(t *testing.T) {
	for _, tc := range []struct {
		name string
		run  func(t *testing.T, stmt *sql.Stmt)
	}{
		{"query", func(t *testing.T, stmt *sql.Stmt) {
			var id int
			if err := stmt.QueryRow().Scan(&id); err != nil {
				t.Fatal(err)
			}
			if id != 1 {
				t.Errorf("inner query: got first id %d, want 1", id)
			}
		}},
		{"exec", func(t *testing.T, stmt *sql.Stmt) {
			if _, err := stmt.Exec(); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tx := openRowsTx(t)
			stmt, err := tx.Prepare("SELECT id FROM node ORDER BY id")
			if err != nil {
				t.Fatal(err)
			}
			defer stmt.Close()

			rows, err := stmt.Query()
			if err != nil {
				t.Fatal(err)
			}
			defer rows.Close()

			want := []int{1, 2, 3, 4, 5}
			var got []int
			// The limit ends the test when the rows start over each time.
			for len(got) <= len(want) && rows.Next() {
				var id int
				if err := rows.Scan(&id); err != nil {
					t.Fatal(err)
				}
				got = append(got, id)
				tc.run(t, stmt)
			}
			if err := rows.Err(); err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(got, want) {
				t.Errorf("outer rows: got %v, want %v", got, want)
			}
		})
	}
}
