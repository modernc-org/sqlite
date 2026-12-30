// Copyright 2025 The Sqlite Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package sqlite // import "modernc.org/sqlite"

import (
	"context"
	"database/sql/driver"
	"strings"
	"sync/atomic"
	"unsafe"

	"modernc.org/libc"
	sqlite3 "modernc.org/sqlite/lib"
)

type stmt struct {
	c     *conn
	psql  uintptr
	sql   string  // The text at psql as SQLite sees it, up to the first NUL
	pstmt uintptr // The cached SQLite statement handle

	// bindBuf is reused by exec for the bindings of s.pstmt it must free
	// after each step.
	bindBuf []cBinding

	// rowsOpen is set while rows returned by query are using s.pstmt. A run
	// of the statement in the meantime gets a SQLite statement of its own:
	// binding or stepping s.pstmt would disturb those rows.
	rowsOpen bool
}

// isDone reports whether the watcher of a call's context saw it end.
func isDone(done *int32) bool { return done != nil && atomic.LoadInt32(done) != 0 }

// blank reports whether the script text rest holds no statement, lexically as
// singleStatement decides it, with comments as the connection allows them:
// preparing rest would compile its next statement before the earlier ones run.
func (c *conn) blank(rest string) bool {
	return blankSQL(rest, (*sqlite3.Tsqlite3)(unsafe.Pointer(c.db)).Fflags&sqlite3.SQLITE_Comments != 0)
}

// rest returns the text of s from psql, a position in s.psql, on.
func (s *stmt) rest(psql uintptr) string { return s.sql[psql-s.psql:] }

// newStmt prepares sql with the sqlite3_prepare_v3 flags prepFlags. A script's
// statements, prepared again one at a time as it runs, are prepared without
// them.
func newStmt(c *conn, sql string, prepFlags uint32) (*stmt, error) {
	p, err := libc.CString(sql)
	if err != nil {
		return nil, err
	}
	if i := strings.IndexByte(sql, 0); i >= 0 {
		sql = sql[:i]
	}
	s := &stmt{c: c, psql: p, sql: sql}

	// Attempt to prepare the statement immediately
	// We make a copy of the pointer because prepareV3 advances it
	psql := p
	pstmt, err := c.prepareV3(&psql, prepFlags)
	if err != nil {
		c.free(p)
		return nil, err
	}

	// A tail of only whitespace, semicolons and comments the connection
	// allows, as in "INSERT ...;\n", leaves a single statement.
	if pstmt != 0 && c.blank(s.rest(psql)) {
		// Optimization: Single statement. Cache it.
		s.pstmt = pstmt
		return s, nil
	}

	// It is either a script or text with no statement (pstmt==0).
	// For scripts: Finalize now. We will re-parse iteratively in Exec/Query
	// to handle the multiple statements correctly using the existing loop logic.
	if pstmt != 0 {
		if err := c.finalize(pstmt); err != nil {
			c.free(p)
			return nil, err
		}
	}

	return s, nil
}

// Close closes the statement.
//
// As of Go 1.1, a Stmt will not be closed if it's in use by any queries.
func (s *stmt) Close() (err error) {
	if s.pstmt != 0 {
		// After the connection is closed the statement is finalized
		// already, see conn.Close.
		if !s.c.closed() {
			if e := s.c.finalize(s.pstmt); e != nil {
				err = e
			}
		}
		s.pstmt = 0
	}
	if s.psql != 0 {
		// Also after conn.Close: free does not need the TLS of the
		// connection.
		s.c.free(s.psql)
		s.psql = 0
	}
	return err
}

// Exec executes a query that doesn't return rows, such as an INSERT or UPDATE.
//
// Deprecated: Drivers should implement StmtExecContext instead (or
// additionally).
func (s *stmt) Exec(args []driver.Value) (driver.Result, error) { //TODO StmtExecContext
	return s.exec(context.Background(), toNamedValues(args))
}

// toNamedValues converts []driver.Value to []driver.NamedValue
func toNamedValues(vals []driver.Value) (r []driver.NamedValue) {
	r = make([]driver.NamedValue, len(vals))
	for i, val := range vals {
		r[i] = driver.NamedValue{Value: val, Ordinal: i + 1}
	}
	return r
}

func (s *stmt) exec(ctx context.Context, args []driver.NamedValue) (r driver.Result, err error) {
	if s.c.closed() {
		return nil, driver.ErrBadConn
	}

	if s.rowsOpen {
		return s.c.exec(ctx, s.sql, args)
	}

	var pstmt uintptr
	var done *int32 // Non-nil only when ctx can end.
	var unrun bool  // A script stopped by ctx with a statement left to run.
	if ctx != nil {
		if ctxDone := ctx.Done(); ctxDone != nil {
			select {
			case <-ctxDone:
				return nil, ctx.Err()
			default:
			}
			done = new(int32)
			defer interruptOnDone(ctx, s.c, done)()
		}
	}

	defer func() {
		// done: the watcher goroutine saw the context end; canceled: so did
		// busyHandler, ending a wait for a lock, perhaps before the watcher ran;
		// either may be a nested call's, so ctx itself must have ended. A
		// success stands, since SQLite cannot interrupt a commit once begun.
		if ctx != nil && ctx.Err() != nil && (err != nil || unrun) && (isDone(done) || s.c.canceled.Load() != 0) {
			r, err = nil, ctx.Err()
		}
		if pstmt != 0 {
			// ensure stmt finalized.
			e := s.c.finalize(pstmt)

			if err == nil && e != nil {
				// prioritize original
				// returned error.
				err = e
			}
		}
	}()

	// OPTIMIZED PATH: Single Cached Statement
	if s.pstmt != 0 {
		var allocs []cBinding
		err = func() error {
			// Bind
			n, err := s.c.bindParameterCount(s.pstmt)
			if err != nil {
				return err
			}
			if n != 0 {
				allocs, err = s.c.bind(s.pstmt, n, args, s.bindBuf[:0])
				if err != nil {
					return err
				}
				// Free allocations after step
				if len(allocs) != 0 {
					defer func() { s.c.freeAllocs(allocs) }()
				}
			}

			// Step
			rc, err := s.c.step(s.pstmt)
			if err != nil {
				return err
			}

			// Handle Result
			switch rc & 0xff {
			case sqlite3.SQLITE_DONE:
				r, err = newResult(s.c)
			case sqlite3.SQLITE_ROW:
				// Step to completion, matching C sqlite3_exec()
				// semantics. Required for DML RETURNING correctness;
				// also drains SELECT results if passed to Exec. No done
				// check: an interrupt ends the drain's step with
				// SQLITE_INTERRUPT, and a drain that completes has run.
				for rc&0xff == sqlite3.SQLITE_ROW {
					rc, err = s.c.step(s.pstmt)
					if err != nil {
						return err
					}
				}
				if rc&0xff != sqlite3.SQLITE_DONE {
					return s.c.errstr(int32(rc))
				}
				r, err = newResult(s.c)
			default:
				return s.c.errstr(int32(rc))
			}
			return err
		}()

		// RESET (Crucial: Do not finalize)
		// We must reset the VM to allow reuse.
		// We also clear bindings to prevent leaking memory or state to next call.
		if resetErr := s.c.reset(s.pstmt); resetErr != nil && err == nil {
			err = resetErr
		}
		if clearErr := s.c.clearBindings(s.pstmt, allocs); clearErr != nil && err == nil {
			err = clearErr
		}
		s.bindBuf = allocs[:0]
		return r, err
	}

	// FALLBACK PATH: Multi-statement script
	psql := s.psql
	for !s.c.blank(s.rest(psql)) && !isDone(done) {
		if pstmt, err = s.c.prepareV3(&psql, 0); err != nil {
			return nil, err
		}

		if pstmt == 0 {
			continue
		}
		err = func() error {
			n, err := s.c.bindParameterCount(pstmt)
			if err != nil {
				return err
			}

			if n != 0 {
				allocs, err := s.c.bind(pstmt, n, args, nil)
				if err != nil {
					return err
				}

				if len(allocs) != 0 {
					defer func() { s.c.freeAllocs(allocs) }()
				}
			}

			rc, err := s.c.step(pstmt)
			if err != nil {
				return err
			}

			switch rc & 0xff {
			case sqlite3.SQLITE_DONE:
				r, err = newResult(s.c)
			case sqlite3.SQLITE_ROW:
				// Step to completion, matching C sqlite3_exec()
				// semantics. Required for DML RETURNING correctness;
				// also drains SELECT results if passed to Exec. No done
				// check: an interrupt ends the drain's step with
				// SQLITE_INTERRUPT, and a drain that completes has run.
				for rc&0xff == sqlite3.SQLITE_ROW {
					rc, err = s.c.step(pstmt)
					if err != nil {
						return err
					}
				}
				if rc&0xff != sqlite3.SQLITE_DONE {
					return s.c.errstr(int32(rc))
				}
				r, err = newResult(s.c)
			default:
				return s.c.errstr(int32(rc))
			}

			return err
		}()

		e := s.c.finalize(pstmt)
		pstmt = 0 // done with

		if err == nil && e != nil {
			// prioritize original
			// returned error.
			err = e
		}

		if err != nil {
			return nil, err
		}
	}
	unrun = !s.c.blank(s.rest(psql))
	return r, err
}

// NumInput returns the number of placeholder parameters.
//
// If NumInput returns >= 0, the sql package will sanity check argument counts
// from callers and return errors to the caller before the statement's Exec or
// Query methods are called.
//
// NumInput may also return -1, if the driver doesn't know its number of
// placeholders. In that case, the sql package will not sanity check Exec or
// Query argument counts.
func (s *stmt) NumInput() (n int) {
	return -1
}

// Query executes a query that may return rows, such as a
// SELECT.
//
// Deprecated: Drivers should implement StmtQueryContext instead (or
// additionally).
func (s *stmt) Query(args []driver.Value) (driver.Rows, error) { //TODO StmtQueryContext
	return s.query(context.Background(), toNamedValues(args))
}

func (s *stmt) query(ctx context.Context, args []driver.NamedValue) (r driver.Rows, err error) {
	if s.c.closed() {
		return nil, driver.ErrBadConn
	}

	if s.rowsOpen {
		return s.c.query(ctx, s.sql, args)
	}

	var pstmt uintptr
	var done *int32 // Non-nil only when ctx can end.
	var unrun bool  // A script stopped by ctx with a statement left to run.
	if ctx != nil {
		if ctxDone := ctx.Done(); ctxDone != nil {
			select {
			case <-ctxDone:
				return nil, ctx.Err()
			default:
			}
			done = new(int32)
			defer interruptOnDone(ctx, s.c, done)()
		}
	}

	defer func() {
		// done and canceled as in exec. A success stands unless the call was
		// a single read, so one whose interrupt SQLite dropped still ends; a
		// script may have written. stmt_readonly alone also counts COMMIT,
		// which has no columns.
		read := s.pstmt != 0 && sqlite3.Xsqlite3_column_count(s.c.tls, s.pstmt) != 0 && sqlite3.Xsqlite3_stmt_readonly(s.c.tls, s.pstmt) != 0
		if ctx != nil && ctx.Err() != nil && (err != nil || unrun || read) && (isDone(done) || s.c.canceled.Load() != 0) {
			if r != nil {
				r.Close()
			}
			r, err = nil, ctx.Err()
		} else if r == nil && err == nil {
			r, err = newRows(ctx, s.c, pstmt, nil, true)
		}

		if pstmt != 0 {
			// ensure stmt finalized.
			e := s.c.finalize(pstmt)

			if err == nil && e != nil {
				// prioritize original
				// returned error.
				err = e
			}
		}

	}()

	// OPTIMIZED PATH: Single Cached Statement
	if s.pstmt != 0 {
		var allocs []cBinding
		// Bind
		n, err := s.c.bindParameterCount(s.pstmt)
		if err != nil {
			return nil, err
		}
		if n != 0 {
			if allocs, err = s.c.bind(s.pstmt, n, args, nil); err != nil {
				return nil, err
			}
		}

		// Step
		rc, err := s.c.step(s.pstmt)
		if err != nil {
			// On error, we must free allocs manually because 'newRows' won't take ownership
			s.c.freeAllocs(allocs)
			s.c.reset(s.pstmt)
			s.c.clearBindings(s.pstmt, allocs)
			return nil, err
		}

		// Handle Result
		switch rc & 0xff {
		case sqlite3.SQLITE_ROW:
			// Pass reuseStmt=s
			if r, err = newRows(ctx, s.c, s.pstmt, &allocs, false); err != nil {
				s.c.reset(s.pstmt)
				s.c.clearBindings(s.pstmt, allocs)
				return nil, err
			}
			r.(*rows).reuseStmt = s
			s.rowsOpen = true
			return r, nil

		case sqlite3.SQLITE_DONE:
			// No rows. Reset immediately.
			// We still return a rows object (empty), but we can reset the stmt now
			// because the empty rows object won't call step() again.
			// However, standard newRows behavior expects a valid stmt to get columns.
			// Let's rely on newRows to read columns, then it returns.

			// Actually, if we pass reuseStmt=s to an empty set,
			// rows.Close() will eventually reset it.
			if r, err = newRows(ctx, s.c, s.pstmt, &allocs, true); err != nil {
				s.c.reset(s.pstmt)
				s.c.clearBindings(s.pstmt, allocs)
				return nil, err
			}
			r.(*rows).reuseStmt = s
			s.rowsOpen = true
			return r, nil

		default:
			// Error case
			s.c.freeAllocs(allocs)
			s.c.reset(s.pstmt)
			s.c.clearBindings(s.pstmt, allocs)
			return nil, s.c.errstr(int32(rc))
		}
	}

	// FALLBACK PATH: Multi-statement script
	// closePrev closes the rows of an earlier statement, whose close may be
	// where an autocommit write such as INSERT ... RETURNING commits.
	closePrev := func() error {
		if r == nil {
			return nil
		}
		err := r.Close()
		r = nil
		return err
	}
	psql := s.psql
	for !s.c.blank(s.rest(psql)) && !isDone(done) {
		if pstmt, err = s.c.prepareV3(&psql, 0); err != nil {
			if r != nil {
				r.Close()
			}
			return nil, err
		}

		if pstmt == 0 {
			continue
		}

		err = func() (err error) {
			var allocs []cBinding
			defer func() { s.c.freeAllocs(allocs) }()

			n, err := s.c.bindParameterCount(pstmt)
			if err != nil {
				return err
			}

			if n != 0 {
				if allocs, err = s.c.bind(pstmt, n, args, nil); err != nil {
					return err
				}
			}

			rc, err := s.c.step(pstmt)
			if err != nil {
				return err
			}

			switch rc & 0xff {
			case sqlite3.SQLITE_ROW:
				if err := closePrev(); err != nil {
					return err
				}
				if r, err = newRows(ctx, s.c, pstmt, &allocs, false); err != nil {
					return err
				}
				pstmt = 0
				return nil
			case sqlite3.SQLITE_DONE:
				if r == nil {
					if r, err = newRows(ctx, s.c, pstmt, &allocs, true); err != nil {
						return err
					}
					pstmt = 0
					return nil
				}

				// nop
			default:
				return s.c.errstr(int32(rc))
			}

			// By default a statement is the last only when no text follows
			// it, since callers rely on that; _script_last_result lets blank
			// text follow it too.
			last := *(*byte)(unsafe.Pointer(psql)) == 0
			if s.c.scriptLastResult {
				last = s.c.blank(s.rest(psql))
			}
			if last {
				if err := closePrev(); err != nil {
					return err
				}
				if r, err = newRows(ctx, s.c, pstmt, &allocs, true); err != nil {
					return err
				}
				pstmt = 0
			}
			return nil
		}()

		e := s.c.finalize(pstmt)
		pstmt = 0 // done with

		if err == nil && e != nil {
			// prioritize original
			// returned error.
			err = e
		}

		if err != nil {
			if r != nil {
				r.Close() // r is from a previous iteration; clean up since we won't return it
			}
			return nil, err
		}
	}
	unrun = !s.c.blank(s.rest(psql))
	return r, err
}

// ExecContext implements driver.StmtExecContext
func (s *stmt) ExecContext(ctx context.Context, args []driver.NamedValue) (dr driver.Result, err error) {
	if dmesgs {
		defer func() {
			dmesg("stmt %p, ctx %p, args %v: (driver.Result %p, err %v)", s, ctx, args, dr, err)
		}()
	}
	return s.exec(ctx, args)
}

// QueryContext implements driver.StmtQueryContext
func (s *stmt) QueryContext(ctx context.Context, args []driver.NamedValue) (dr driver.Rows, err error) {
	if dmesgs {
		defer func() {
			dmesg("stmt %p, ctx %p, args %v: (driver.Rows %p, err %v)", s, ctx, args, dr, err)
		}()
	}
	return s.query(ctx, args)
}

// clearBindings unbinds the parameters of pstmt bound to the buffers in
// allocs, which bind allocated for its text and blob arguments and which the
// caller frees; pstmt must be reset, as sqlite3_bind_null requires. The other
// parameters stay bound: an integer, float or NULL holds no memory the driver
// owns, and the next bind replaces it anyway, since bind refuses to run with
// an argument missing.
//
// Not sqlite3_clear_bindings, and not sqlite3_bind_null on every parameter:
// since SQLite 3.54 a "col = ?" term of a join or of an ORDER BY query makes
// the plan depend on whether the value is 0 or 1, so sqlite3_clear_bindings
// expires such a statement outright, and unbinding the parameter to NULL
// makes the next binding of 0 or 1 expire it. Either way the next step
// parses and plans the statement again. Leaving the value in place expires
// the statement only when the value changes to or from 0 or 1, as SQLite
// means it to. Unbinding every parameter also costs a call per parameter and
// execution, which a multi-row INSERT with thousands of parameters would pay
// for every one of them.
//
// https://gitlab.com/cznic/sqlite/-/issues/264
func (c *conn) clearBindings(pstmt uintptr, allocs []cBinding) error {
	for _, a := range allocs {
		if rc := sqlite3.Xsqlite3_bind_null(c.tls, pstmt, a.idx); rc != sqlite3.SQLITE_OK {
			return c.errstr(rc)
		}
	}
	return nil
}
