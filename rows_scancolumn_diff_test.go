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
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

// nextOnlyConnector hides ScanColumn from database/sql, so Scan takes the
// Next and convertAssign path ScanColumn must agree with.
type nextOnlyConnector struct{ driver.Connector }

func (c nextOnlyConnector) Connect(ctx context.Context) (driver.Conn, error) {
	cn, err := c.Connector.Connect(ctx)
	if err != nil {
		return nil, err
	}

	return nextOnlyConn{cn.(*conn)}, nil
}

type nextOnlyConn struct{ *conn }

func (c nextOnlyConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	r, err := c.conn.QueryContext(ctx, query, args)
	if err != nil {
		return nil, err
	}

	return nextOnlyRows{r.(*rows)}, nil
}

type nextOnlyRows struct{ r *rows }

func (w nextOnlyRows) Columns() []string              { return w.r.Columns() }
func (w nextOnlyRows) Close() error                   { return w.r.Close() }
func (w nextOnlyRows) Next(dest []driver.Value) error { return w.r.Next(dest) }

// TestScanColumnMatchesNext scans every value of every column type into every
// common destination type, once through ScanColumn and once through Next, and
// requires the same stored value and the same error.
func TestScanColumnMatchesNext(t *testing.T) {
	values := []string{
		"NULL", "0", "1", "2", "-1", "255", "256", "2147483647", "2147483648",
		"-2147483648", "-2147483649", "9007199254740993", "9223372036854775807",
		"-9223372036854775808", "1.5", "-0.0", "1e300", "0.1", "'abc'", "''",
		"'12'", "'1'", "'true'", "'2006-01-02 15:04:05'", "'2006-01-02T15:04:05Z'",
		"x'00'", "x''", "x'616263'", "1136214245", "1136214245000",
	}
	decls := []string{"INTEGER", "REAL", "TEXT", "BLOB", "DATE", "DATETIME", "TIMESTAMP", ""}
	dests := []func() any{
		func() any { return new(int64) },
		func() any { return new(int) },
		func() any { return new(int32) },
		func() any { return new(int8) },
		func() any { return new(uint64) },
		func() any { return new(bool) },
		func() any { return new(float64) },
		func() any { return new(float32) },
		func() any { return new(string) },
		func() any { return new([]byte) },
		func() any { return new(any) },
		func() any { return new(time.Time) },
		func() any { return new(*float64) },
		func() any { return new(sql.NullInt64) },
		func() any { return new(sql.NullInt32) },
		func() any { return new(sql.NullInt16) },
		func() any { return new(sql.NullBool) },
		func() any { return new(sql.NullFloat64) },
		func() any { return new(sql.NullString) },
		func() any { return new(sql.NullTime) },
		func() any { return (*int64)(nil) },
		func() any { return (*int32)(nil) },
		func() any { return (*bool)(nil) },
		func() any { return (*float64)(nil) },
		func() any { return (*string)(nil) },
		func() any { return (**float64)(nil) },
		func() any { return (*sql.NullInt64)(nil) },
		func() any { return (*sql.NullInt32)(nil) },
		func() any { return (*sql.NullBool)(nil) },
		func() any { return (*sql.NullFloat64)(nil) },
		func() any { return (*sql.NullString)(nil) },
	}
	for _, q := range []string{"", "_inttotime=1", "_texttotime=1", "_inttotime=1&_texttotime=1&_time_integer_format=unix_milli"} {
		dsn := filepath.Join(t.TempDir(), "diff.db")
		if q != "" {
			dsn = "file:" + dsn + "?" + q
		}
		cn, err := NewConnector(dsn)
		if err != nil {
			t.Fatal(err)
		}

		fast := sql.OpenDB(cn)
		slow := sql.OpenDB(nextOnlyConnector{cn})
		var cols, sels []string
		for i, d := range decls {
			cols = append(cols, fmt.Sprintf("c%d %s", i, d))
			sels = append(sels, fmt.Sprintf("c%d", i))
		}
		if _, err := fast.Exec(fmt.Sprintf("CREATE TABLE t(%s)", join(cols))); err != nil {
			t.Fatal(err)
		}

		for _, v := range values {
			args := make([]string, len(decls))
			for i := range args {
				args[i] = v
			}
			if _, err := fast.Exec(fmt.Sprintf("INSERT INTO t VALUES(%s)", join(args))); err != nil {
				t.Fatal(err)
			}
		}

		var queries []string
		for _, s := range sels {
			queries = append(queries, "SELECT "+s+" FROM t ORDER BY rowid")
		}
		for _, v := range values {
			// Empty decltype, the value not taken from a column.
			queries = append(queries, "SELECT "+v)
		}
		n := 0
		for _, query := range queries {
			for di, mk := range dests {
				fr, sr := scanAll(t, fast, query, mk), scanAll(t, slow, query, mk)
				if len(fr) != len(sr) {
					t.Fatalf("%q %q dest %d: %d rows vs %d", q, query, di, len(fr), len(sr))
				}

				for i := range fr {
					if fr[i] != sr[i] {
						t.Errorf("%q %q dest %d (%T) row %d:\nScanColumn %s\nNext       %s", q, query, di, mk(), i, fr[i], sr[i])
					}
					n++
				}
			}
		}
		t.Logf("%q: %d scans compared", q, n)
		fast.Close()
		slow.Close()
	}
}

func join(a []string) (r string) {
	for i, s := range a {
		if i != 0 {
			r += ", "
		}
		r += s
	}
	return r
}

// scanAll returns, per row, what Scan stored into a new destination made by
// mk, or the error it returned, or the panic it raised. database/sql itself
// panics for some typed nil destinations, such as a nil *string or *bool and
// a non-string value, or a nil *sql.NullInt64, on either path. After such a
// panic Rows.Close would wait forever for the read lock Scan still holds, and
// Conn.Close for the rows, so both are left open and the driver connection
// under them is closed directly. Left open, one connection per panic, their
// files would use up the file descriptors on OpenBSD and stop the TempDir
// cleanup on Windows.
func scanAll(t *testing.T, db *sql.DB, query string, mk func() any) (r []string) {
	ctx := context.Background()
	c, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}

	var dc driver.Conn
	if err := c.Raw(func(x any) error { dc = x.(driver.Conn); return nil }); err != nil {
		t.Fatal(err)
	}

	rows, err := c.QueryContext(ctx, query)
	if err != nil {
		t.Fatal(err)
	}

	defer func() {
		if e := recover(); e != nil {
			r = append(r, fmt.Sprint("panic: ", e))
			if err := dc.Close(); err != nil {
				t.Error(err)
			}
		}
	}()

	for rows.Next() {
		d := mk()
		if err := rows.Scan(d); err != nil {
			r = append(r, "error: "+err.Error())
			continue
		}

		r = append(r, show(reflect.ValueOf(d)))
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}

	rows.Close()
	c.Close()
	return r
}

// show formats what the pointer v points to, following pointers instead of
// printing their addresses.
func show(v reflect.Value) string {
	if v.IsNil() {
		return "nil pointer"
	}

	e := v.Elem()
	if e.Kind() == reflect.Pointer {
		if e.IsNil() {
			return fmt.Sprintf("(%s)(nil)", e.Type())
		}

		return "&" + show(e)
	}

	return fmt.Sprintf("%T %#v", e.Interface(), e.Interface())
}
