// Copyright 2026 The Sqlite Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package sqlite

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	sqlite3 "modernc.org/sqlite/lib"
)

// rowsCtxEndless returns one row at once, then computes without end for the
// second, as in GitHub issue #27.
const rowsCtxEndless = `SELECT 1 UNION ALL SELECT * FROM (
	WITH RECURSIVE n(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM n)
	SELECT count(*) FROM n)`

// rowsCtxConn returns a connection of a fresh in-memory database and the
// driver connection behind it.
func rowsCtxConn(t *testing.T) (*sql.Conn, *conn) {
	t.Helper()
	db, err := sql.Open(driverName, "file::memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	sc, err := db.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { sc.Close() })
	var c *conn
	if err := sc.Raw(func(dc any) error { c = dc.(*conn); return nil }); err != nil {
		t.Fatal(err)
	}
	return sc, c
}

// rowsCtxDrain reads rows to the end. If that takes longer than guard, it
// interrupts c, so that a step the context does not end still ends, and
// reports it.
func rowsCtxDrain(t *testing.T, c *conn, rows *sql.Rows, guard time.Duration) (elapsed time.Duration, err error) {
	t.Helper()
	var fired atomic.Bool
	tm := time.AfterFunc(guard, func() { fired.Store(true); c.interrupt(c.db) })
	start := time.Now()
	for rows.Next() {
	}
	elapsed = time.Since(start)
	tm.Stop()
	err = rows.Err()
	rows.Close()
	if fired.Load() {
		t.Errorf("the context did not end the step; interrupted by the guard after %v", elapsed)
	}
	return elapsed, err
}

// TestRowsNextEndsWithContext checks that the context of a query ends the
// steps Next takes, not only the first, which the query takes, on every path
// that returns rows. GitHub issue #27.
func TestRowsNextEndsWithContext(t *testing.T) {
	bg := context.Background()
	for _, tc := range []struct {
		name  string
		query func(ctx context.Context, sc *sql.Conn) (*sql.Rows, func(), error)
	}{
		{"conn", func(ctx context.Context, sc *sql.Conn) (*sql.Rows, func(), error) {
			rows, err := sc.QueryContext(ctx, rowsCtxEndless)
			return rows, func() {}, err
		}},
		{"script", func(ctx context.Context, sc *sql.Conn) (*sql.Rows, func(), error) {
			rows, err := sc.QueryContext(ctx, "SELECT 1 WHERE 0; "+rowsCtxEndless)
			return rows, func() {}, err
		}},
		{"stmt", func(ctx context.Context, sc *sql.Conn) (*sql.Rows, func(), error) {
			s, err := sc.PrepareContext(bg, rowsCtxEndless)
			if err != nil {
				return nil, nil, err
			}
			rows, err := s.QueryContext(ctx)
			return rows, func() { s.Close() }, err
		}},
		{"tx", func(ctx context.Context, sc *sql.Conn) (*sql.Rows, func(), error) {
			tx, err := sc.BeginTx(bg, nil)
			if err != nil {
				return nil, nil, err
			}
			rows, err := tx.QueryContext(ctx, rowsCtxEndless)
			return rows, func() { tx.Rollback() }, err
		}},
		{"txstmt", func(ctx context.Context, sc *sql.Conn) (*sql.Rows, func(), error) {
			tx, err := sc.BeginTx(bg, nil)
			if err != nil {
				return nil, nil, err
			}
			s, err := tx.PrepareContext(bg, rowsCtxEndless)
			if err != nil {
				tx.Rollback()
				return nil, nil, err
			}
			rows, err := s.QueryContext(ctx)
			return rows, func() { s.Close(); tx.Rollback() }, err
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sc, c := rowsCtxConn(t)
			ctx, cancel := context.WithTimeout(bg, 100*time.Millisecond)
			defer cancel()
			rows, done, err := tc.query(ctx, sc)
			if err != nil {
				t.Fatal(err)
			}
			elapsed, err := rowsCtxDrain(t, c, rows, 20*time.Second)
			done()
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Errorf("Err() = %v, want %v", err, context.DeadlineExceeded)
			}
			if elapsed > 5*time.Second {
				t.Errorf("Next ran %v past a 100ms deadline", elapsed)
			}

			var n int
			if err := sc.QueryRowContext(bg, "SELECT 42").Scan(&n); err != nil || n != 42 {
				t.Errorf("connection after the interrupt: %v, %v", n, err)
			}
		})
	}
}

// TestRowsNextContextLeavesTransaction checks that a read the context ends
// inside an explicit transaction does not roll it back: SQLite rolls back
// only for an interrupted write.
func TestRowsNextContextLeavesTransaction(t *testing.T) {
	bg := context.Background()
	sc, c := rowsCtxConn(t)
	if _, err := sc.ExecContext(bg, "CREATE TABLE t(x)"); err != nil {
		t.Fatal(err)
	}
	tx, err := sc.BeginTx(bg, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec("INSERT INTO t VALUES(1)"); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(bg, 100*time.Millisecond)
	defer cancel()
	rows, err := tx.QueryContext(ctx, rowsCtxEndless)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rowsCtxDrain(t, c, rows, 20*time.Second); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("Err() = %v, want %v", err, context.DeadlineExceeded)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("Commit: %v", err)
	}
	var n int
	if err := sc.QueryRowContext(bg, "SELECT count(*) FROM t").Scan(&n); err != nil || n != 1 {
		t.Fatalf("count after Commit: %v, %v, want 1", n, err)
	}
}

// rowsCtxWatchDone waits until w has seen its context end.
func rowsCtxWatchDone(t *testing.T, w *stepWatch) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		w.mu.Lock()
		done := w.done
		w.mu.Unlock()
		if done {
			return
		}
	}
	t.Fatal("the watcher did not see the context end")
}

// TestRowsNextContextDoneBetweenSteps checks that a context that ends between
// two steps ends the next without running it and leaves the connection
// usable.
func TestRowsNextContextDoneBetweenSteps(t *testing.T) {
	const tenRows = "WITH RECURSIVE n(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM n WHERE x<10) SELECT x FROM n"
	bg := context.Background()
	for _, tc := range []struct {
		name  string
		steps int // Rows read before the context ends.
	}{
		{"before the first step", 1}, // The query took that step.
		{"after a step", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sc, _ := rowsCtxConn(t)
			err := sc.Raw(func(dc any) error {
				c := dc.(*conn)
				ctx, cancel := context.WithCancel(bg)
				defer cancel()
				dr, err := c.QueryContext(ctx, tenRows, nil)
				if err != nil {
					return err
				}
				defer dr.Close()
				dest := make([]driver.Value, 1)
				for i := 0; i < tc.steps; i++ {
					if err := dr.Next(dest); err != nil {
						return err
					}
				}
				cancel()
				if w := dr.(*rows).watch; w != nil {
					rowsCtxWatchDone(t, w)
				}
				if err := dr.Next(dest); !errors.Is(err, context.Canceled) {
					t.Errorf("Next after the context ended: %v, %v, want %v", dest[0], err, context.Canceled)
				}
				dr.Close()
				if dr.(*rows).watch != nil {
					t.Error("Close left the watcher")
				}
				if sqlite3.Xsqlite3_is_interrupted(c.tls, c.db) != 0 {
					t.Error("the connection is left interrupted")
				}

				r, err := c.QueryContext(bg, "SELECT 42", nil)
				if err != nil {
					return err
				}
				defer r.Close()
				if err := r.Next(dest); err != nil || dest[0] != int64(42) {
					t.Errorf("connection after the context ended: %v, %v", dest[0], err)
				}
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
		})
	}
}

// TestRowsNextContextWriteRunsOn checks that the steps of a write with a
// RETURNING clause are not interrupted: SQLite would roll back the explicit
// transaction around it, and its first step made all its changes.
func TestRowsNextContextWriteRunsOn(t *testing.T) {
	bg := context.Background()
	sc, _ := rowsCtxConn(t)
	err := sc.Raw(func(dc any) error {
		c := dc.(*conn)
		for _, q := range []string{"CREATE TABLE u(x)", "BEGIN"} {
			if _, err := c.ExecContext(bg, q, nil); err != nil {
				return err
			}
		}
		ctx, cancel := context.WithCancel(bg)
		defer cancel()
		dr, err := c.QueryContext(ctx, "WITH RECURSIVE n(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM n WHERE x<100) INSERT INTO u SELECT x FROM n RETURNING x", nil)
		if err != nil {
			return err
		}
		defer dr.Close()
		dest := make([]driver.Value, 1)
		var n int
		for ; n < 2; n++ {
			if err := dr.Next(dest); err != nil {
				return err
			}
		}
		cancel()
		for {
			if err := dr.Next(dest); err != nil {
				if !errors.Is(err, io.EOF) {
					t.Errorf("Next after the context ended, row %d: %v", n+1, err)
				}
				break
			}
			n++
		}
		if n != 100 {
			t.Errorf("rows = %d, want 100", n)
		}
		if dr.(*rows).watch != nil {
			t.Error("a write is watched")
		}
		dr.Close()
		if sqlite3.Xsqlite3_get_autocommit(c.tls, c.db) != 0 {
			t.Fatal("the transaction was rolled back")
		}
		if _, err := c.ExecContext(bg, "COMMIT", nil); err != nil {
			return err
		}
		r, err := c.QueryContext(bg, "SELECT count(*) FROM u", nil)
		if err != nil {
			return err
		}
		defer r.Close()
		if err := r.Next(dest); err != nil || dest[0] != int64(100) {
			t.Errorf("count after COMMIT: %v, %v, want 100", dest[0], err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// TestRowsNextContextSparesOtherStatements checks that the context of open
// rows, ending while another statement of the connection runs, does not
// interrupt that statement, as GitHub issue #22 requires.
func TestRowsNextContextSparesOtherStatements(t *testing.T) {
	bg := context.Background()
	started := make(chan struct{})
	release := make(chan struct{})
	d := &Driver{}
	if err := d.RegisterScalarFunction("rows_ctx_block", 1, func(_ *FunctionContext, args []driver.Value) (driver.Value, error) {
		if args[0] == int64(1) {
			close(started)
			<-release
		}
		return args[0], nil
	}); err != nil {
		t.Fatal(err)
	}
	sc, err := openOn(t, d).Conn(bg)
	if err != nil {
		t.Fatal(err)
	}
	defer sc.Close()

	err = sc.Raw(func(dc any) error {
		c := dc.(*conn)
		ctx, cancel := context.WithCancel(bg)
		defer cancel()
		outer, err := c.QueryContext(ctx, "WITH RECURSIVE n(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM n WHERE x<10) SELECT x FROM n", nil)
		if err != nil {
			return err
		}
		defer outer.Close()
		dest := make([]driver.Value, 1)
		for i := 0; i < 2; i++ { // The second starts the watcher.
			if err := outer.Next(dest); err != nil {
				return err
			}
		}
		w := outer.(*rows).watch
		if w == nil {
			t.Fatal("no watcher")
		}

		type result struct {
			v   driver.Value
			err error
		}
		inner := make(chan result, 1)
		go func() {
			// The statement runs on through 9999 more rows after the
			// function returns, and would fail at the first check if
			// the connection were interrupted.
			r, err := c.QueryContext(bg, "WITH RECURSIVE n(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM n WHERE x<10000) SELECT sum(rows_ctx_block(x)) FROM n", nil)
			if err != nil {
				inner <- result{err: err}
				return
			}
			v := make([]driver.Value, 1)
			err = r.Next(v)
			r.Close()
			inner <- result{v[0], err}
		}()
		<-started
		cancel()
		rowsCtxWatchDone(t, w)
		close(release)
		if res := <-inner; res.err != nil || res.v != int64(50005000) {
			t.Errorf("the other statement: %v, %v, want 50005000", res.v, res.err)
		}
		if sqlite3.Xsqlite3_is_interrupted(c.tls, c.db) != 0 {
			t.Error("the connection is left interrupted")
		}

		if err := outer.Next(dest); !errors.Is(err, context.Canceled) {
			t.Errorf("Next of the rows whose context ended: %v, want %v", err, context.Canceled)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// TestRowsNextContextWatcherExits checks that Close ends the goroutine that
// watches the steps of the rows.
func TestRowsNextContextWatcherExits(t *testing.T) {
	bg := context.Background()
	sc, _ := rowsCtxConn(t)
	err := sc.Raw(func(dc any) error {
		c := dc.(*conn)
		ctx, cancel := context.WithCancel(bg)
		defer cancel()
		base := runtime.NumGoroutine()
		dest := make([]driver.Value, 1)
		for i := 0; i < 50; i++ {
			dr, err := c.QueryContext(ctx, "SELECT 1 UNION ALL SELECT 2 UNION ALL SELECT 3", nil)
			if err != nil {
				return err
			}
			for dr.Next(dest) == nil {
			}
			if dr.(*rows).watch == nil {
				t.Fatal("no watcher")
			}
			dr.Close()
		}
		for deadline := time.Now().Add(10 * time.Second); runtime.NumGoroutine() > base; time.Sleep(time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("goroutines: %d, %d before the queries", runtime.NumGoroutine(), base)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
