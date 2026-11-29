// Copyright 2026 The Sqlite Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

//go:build go1.27

package sqlite // import "modernc.org/sqlite"

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"fmt"
	"strings"
	"testing"
)

func TestScanColumn(t *testing.T) {
	db, err := sql.Open(driverName, "file::memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1) // one in-memory database

	if _, err := db.Exec(`
		CREATE TABLE t(i INTEGER, f REAL, n REAL, s TEXT);
		INSERT INTO t VALUES (1234567, 1.5, NULL, 'x'), (-7, 2.25, 3.5, NULL);
	`); err != nil {
		t.Fatal(err)
	}

	rows, err := db.Query("SELECT i, i, f, f, n, n, s FROM t ORDER BY rowid")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()

	type row struct {
		i  int64
		fi float64
		f  float64
		pf *float64
		pn *float64
		nf sql.NullFloat64
		s  sql.NullString
	}

	var got []row
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.i, &r.fi, &r.f, &r.pf, &r.pn, &r.nf, &r.s); err != nil {
			t.Fatal(err)
		}
		got = append(got, r)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}

	if len(got) != 2 {
		t.Fatalf("got %d rows, want 2", len(got))
	}

	r := got[0]
	if r.i != 1234567 || r.fi != 1234567 || r.f != 1.5 || r.pf == nil || *r.pf != 1.5 || r.pn != nil || r.nf.Valid || r.s != (sql.NullString{String: "x", Valid: true}) {
		t.Errorf("row 0: %+v", r)
	}

	r = got[1]
	if r.i != -7 || r.fi != -7 || r.f != 2.25 || r.pf == nil || *r.pf != 2.25 || r.pn == nil || *r.pn != 3.5 || r.nf != (sql.NullFloat64{Float64: 3.5, Valid: true}) || r.s.Valid {
		t.Errorf("row 1: %+v", r)
	}

	// conversion errors still come from sql.ConvertAssign
	var i int64
	if err := db.QueryRow("SELECT 'x'").Scan(&i); err == nil {
		t.Error("scanning text into int64 succeeded")
	}
}

// TestScanColumnNilDest checks that a typed nil destination fails as with
// Next. The fast paths used to dereference it, and the panic left Rows.Close
// waiting for good, because Go 1.27 Rows.Scan holds a read lock it releases
// only when it returns.
func TestScanColumnNilDest(t *testing.T) {
	db, err := sql.Open(driverName, "file::memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	for _, tc := range []struct {
		query string
		dest  any
	}{
		{"SELECT 42", (*int64)(nil)},
		{"SELECT 42", (*float64)(nil)},
		{"SELECT 1.5", (*float64)(nil)},
		{"SELECT 1.5", (**float64)(nil)},
		{"SELECT NULL", (**float64)(nil)},
	} {
		if err := scanOnce(db, tc.query, tc.dest); err == nil || !strings.Contains(err.Error(), "destination pointer is nil") {
			t.Errorf("%s into %T: %v", tc.query, tc.dest, err)
		}
	}
}

// scanOnce scans the first row of query into dest and closes the rows,
// turning a panic of Scan into an error without closing them.
func scanOnce(db *sql.DB, query string, dest any) (err error) {
	rows, err := db.Query(query)
	if err != nil {
		return err
	}

	defer func() {
		if e := recover(); e != nil {
			err = fmt.Errorf("panic: %v", e)
		}
	}()

	if !rows.Next() {
		rows.Close()
		return fmt.Errorf("no row: %v", rows.Err())
	}

	err = rows.Scan(dest)
	rows.Close()
	return err
}

// TestScanColumnClosedConn checks that ScanColumn after Close of the
// connection returns driver.ErrBadConn, as NextRow does.
func TestScanColumnClosedConn(t *testing.T) {
	cn, err := NewConnector("file::memory:")
	if err != nil {
		t.Fatal(err)
	}

	c, err := cn.Connect(context.Background())
	if err != nil {
		t.Fatal(err)
	}

	r, err := c.(driver.QueryerContext).QueryContext(context.Background(), "SELECT 42", nil)
	if err != nil {
		t.Fatal(err)
	}

	rs := r.(driver.RowsColumnScanner)
	if err := rs.NextRow(); err != nil {
		t.Fatal(err)
	}

	if err := c.Close(); err != nil {
		t.Fatal(err)
	}

	var ctx driver.ScanContext
	var v int64
	if err := rs.ScanColumn(ctx, 0, &v); err != driver.ErrBadConn {
		t.Fatalf("ScanColumn after Close: %v, want driver.ErrBadConn", err)
	}

	if err := rs.Close(); err != nil {
		t.Fatal(err)
	}
}

func BenchmarkScanColumn(b *testing.B) {
	db, err := sql.Open(driverName, "file::memory:")
	if err != nil {
		b.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1) // one in-memory database

	if _, err := db.Exec(`
		CREATE TABLE t(i INTEGER, f REAL);
		WITH RECURSIVE c(x) AS (SELECT 1000 UNION ALL SELECT x+1 FROM c WHERE x < 11000)
		INSERT INTO t SELECT x, x * 1.5 FROM c;
	`); err != nil {
		b.Fatal(err)
	}

	b.ReportAllocs()
	for b.Loop() {
		rows, err := db.Query("SELECT i, f FROM t")
		if err != nil {
			b.Fatal(err)
		}

		for rows.Next() {
			var i int64
			var f float64
			if err := rows.Scan(&i, &f); err != nil {
				b.Fatal(err)
			}
		}

		if err := rows.Close(); err != nil {
			b.Fatal(err)
		}
	}
}
