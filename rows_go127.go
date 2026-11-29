// Copyright 2026 The Sqlite Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

//go:build go1.27

package sqlite // import "modernc.org/sqlite"

import (
	"database/sql"
	"database/sql/driver"

	sqlite3 "modernc.org/sqlite/lib"
)

// Since Go 1.27 database/sql calls NextRow and ScanColumn instead of Next, so
// numeric columns can be stored without boxing them into a driver.Value.
var _ driver.RowsColumnScanner = (*rows)(nil)

// ScanColumn stores INTEGER and FLOAT columns into *int64, *float64 and
// **float64 directly. Everything else, a nil destination included, is
// converted by value and sql.ConvertAssign, exactly as with Next.
func (r *rows) ScanColumn(scanCtx driver.ScanContext, index int, dest any) (err error) {
	if r.c.closed() {
		return driver.ErrBadConn
	}

	ct, err := r.c.columnType(r.pstmt, index)
	if err != nil {
		return err
	}

	switch ct {
	case sqlite3.SQLITE_INTEGER:
		if r.c.intToTime {
			break
		}

		switch d := dest.(type) {
		case *int64:
			if d != nil {
				*d, err = r.c.columnInt64(r.pstmt, index)
				return err
			}
		case *float64:
			if d != nil {
				v, err := r.c.columnInt64(r.pstmt, index)
				*d = float64(v)
				return err
			}
		}
	case sqlite3.SQLITE_FLOAT:
		switch d := dest.(type) {
		case *float64:
			if d != nil {
				*d, err = r.c.columnDouble(r.pstmt, index)
				return err
			}
		case **float64:
			if d != nil {
				v, err := r.c.columnDouble(r.pstmt, index)
				*d = &v
				return err
			}
		}
	case sqlite3.SQLITE_NULL:
		if d, ok := dest.(**float64); ok && d != nil {
			*d = nil
			return nil
		}
	}

	v, err := r.value(index)
	if err != nil {
		return err
	}

	return sql.ConvertAssign(scanCtx, dest, v)
}
