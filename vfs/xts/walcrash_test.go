// Copyright 2026 The Sqlite Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package xts

import (
	"database/sql"
	"fmt"
	"io"
	"math/rand"
	"slices"
	"strings"
	"sync"
	"testing"

	"modernc.org/sqlite/vfs"
)

// walRig is a crash store with what a database in WAL mode needs on it. The
// VFS of package vfs has no shared memory, so a VFS that keeps one in the
// process stands on it, new for every storage that is opened: plain is that
// VFS, for SQLite alone, and enc the encrypting VFS over it.
type walRig struct {
	t          testing.TB
	plain, enc string
	close      func()
}

func newWALRig(t testing.TB, s *crashStore, key []byte) *walRig {
	t.Helper()
	base, fsys, err := vfs.Register(s)
	if err != nil {
		t.Fatal(err)
	}

	// Closed by the test when it is done with the storage, and by the
	// cleanup if the test ends before that: what was made so far, in the
	// order opposite to the making.
	var (
		once   sync.Once
		h      *hookVFS
		closer io.Closer
	)

	r := &walRig{t: t}
	r.close = func() {
		once.Do(func() {
			if closer != nil {
				if err := closer.Close(); err != nil {
					t.Errorf("closing the encrypting VFS: %v", err)
				}
			}

			if h != nil {
				h.unregister()
			}

			if err := fsys.Close(); err != nil {
				t.Errorf("closing the VFS: %v", err)
			}
		})
	}
	t.Cleanup(r.close)
	h = newShmVFS(t, base)
	r.plain = h.name
	if r.enc, closer, err = Register(h.name, key); err != nil {
		t.Fatal(err)
	}

	return r
}

// db opens the database through the VFS called name, with a cache of five
// pages.
func (r *walRig) db(name string, pragmas ...string) *sql.DB {
	r.t.Helper()
	db, err := sql.Open("sqlite", "file:test.db?vfs="+name)
	if err != nil {
		r.t.Fatal(err)
	}

	// Registered after the cleanup of the rig, so that it runs before it.
	r.t.Cleanup(func() { db.Close() })
	db.SetMaxOpenConns(1)
	for _, p := range append([]string{"PRAGMA cache_size=5"}, pragmas...) {
		if _, err := db.Exec(p); err != nil {
			r.t.Fatalf("%s: %v", p, err)
		}
	}

	return db
}

// The transactions of the WAL crash test, in order: two, a checkpoint that
// copies them into the database, and two more, of which the first begins
// the log again.
var walCrashSteps = [][]string{
	crashChange,
	{"UPDATE t SET v=" + crashBlob(250, 20011) + " WHERE id%3=0", "DELETE FROM t WHERE id>1030"},
	nil, // the checkpoint
	{"INSERT INTO t SELECT id+2000, " + crashBlob(280, 7) + " FROM t WHERE id<30", "UPDATE t SET v=" + crashBlob(120, 3) + " WHERE id%7=1"},
	{"DELETE FROM t WHERE id%4=3", "INSERT INTO t SELECT id+3000, " + crashBlob(300, 11) + " FROM t WHERE id<20"},
}

// TestWALPowerLoss cuts the power after every operation on the storage
// under a database in WAL mode, through two transactions, a checkpoint and
// two more transactions, and opens what is left. It must be a sound
// database in the state after one of the transactions, in order: not older
// than the last one SQLite promises to have kept, and not newer than the
// one in progress. The same is asked of SQLite without the encrypting VFS,
// on the same storage, so that the test asks nothing of the package that
// SQLite itself does not do.
//
// One connection does all of it, so a checkpoint and a transaction do not
// run at the same time. The states a loss of power may leave are sampled,
// five for each operation, as in the test for the rollback journal.
func TestWALPowerLoss(t *testing.T) {
	key := testKey(42)
	for _, who := range []string{"SQLite alone", "the encrypting VFS"} {
		for _, mode := range []string{"FULL", "EXTRA", "NORMAL"} {
			t.Run(who+"/"+mode, func(t *testing.T) {
				name := func(r *walRig) string {
					if who == "SQLite alone" {
						return r.plain
					}

					return r.enc
				}

				// The database before the first transaction, in WAL mode
				// and with no log.
				first := newCrashStore()
				rig := newWALRig(t, first, key)
				db := rig.db(name(rig), "PRAGMA journal_mode=WAL")
				execAll(t, db, "", crashSetup)
				states := []string{queryString(t, db, crashQuery)}
				db.Close()
				rig.close()
				start := map[string][]byte{}
				for _, n := range first.names() {
					start[n] = first.content(n)
				}

				if len(start["test.db-wal"]) != 0 {
					t.Fatalf("the log is %d bytes after the last connection closed", len(start["test.db-wal"]))
				}

				type point struct {
					n      int
					images [5]map[string][]byte
				}

				var points []point
				s := reopened(start)
				rng := rand.New(rand.NewSource(1))
				rig = newWALRig(t, s, key)
				db = rig.db(name(rig), "PRAGMA synchronous="+mode, "PRAGMA wal_autocheckpoint=0")
				if got := queryString(t, db, "PRAGMA journal_mode"); got != "wal" {
					t.Fatalf("the database is in journal mode %s", got)
				}

				s.mu.Lock()
				s.after = func(n int) { points = append(points, point{n, crashImages(s, rng)}) }
				s.mu.Unlock()

				// kept[i] is the number of operations on the storage
				// after which SQLite promises that state i is not lost:
				// in the modes that sync the log at every commit, the
				// return of its COMMIT; otherwise the return of the
				// checkpoint that copied it into the database. began[i]
				// is the number before the transaction that leaves
				// state i began: before that the state cannot be there.
				kept, began := []int{0}, []int{0}
				ops := func() int {
					s.mu.Lock()
					defer s.mu.Unlock()

					return s.ops
				}

				for _, step := range walCrashSteps {
					if step == nil {
						var busy, log, done int
						if err := db.QueryRow("PRAGMA wal_checkpoint(FULL)").Scan(&busy, &log, &done); err != nil || busy != 0 || log == 0 || done != log {
							t.Fatalf("checkpoint: busy %d, %d of %d frames, %v", busy, done, log, err)
						}

						for i := range kept {
							kept[i] = min(kept[i], ops())
						}

						continue
					}

					began = append(began, ops())
					mustExec(t, db, "BEGIN")
					execAll(t, db, "", step)
					mustExec(t, db, "COMMIT")
					states = append(states, queryString(t, db, crashQuery))
					kept = append(kept, 1<<30)
					if mode != "NORMAL" {
						kept[len(kept)-1] = ops()
					}
				}

				s.mu.Lock()
				s.after = nil
				final := crashImages(s, rng)
				wal := len(s.files["test.db-wal"].b)
				s.mu.Unlock()
				db.Close()
				rig.close()
				if len(points) < 60 || wal <= walHeaderSize {
					t.Fatalf("%d operations on the storage, a log of %d bytes: the test did not run in WAL mode", len(points), wal)
				}

				for i, st := range states {
					if slices.Index(states, st) != i {
						t.Fatalf("transaction %d left the database in the state after transaction %d", i, slices.Index(states, st))
					}
				}

				recovered := func(img map[string][]byte, what string) int {
					rig := newWALRig(t, reopened(img), key)
					defer rig.close()

					db := rig.db(name(rig))
					defer db.Close()

					if got := queryString(t, db, "PRAGMA integrity_check"); got != "ok" {
						t.Fatalf("%s: integrity_check: %s", what, got)
					}

					return slices.Index(states, queryString(t, db, crashQuery))
				}

				saw := make([]int, len(states))
				fromLog := 0
				check := func(img map[string][]byte, what string, n int) {
					t.Helper()
					got := recovered(img, what)
					if got < 0 {
						t.Fatalf("%s: the database is in none of the states the transactions left\n%s", what, strings.Join(s.trace[max(0, min(n, len(s.trace))-8):min(n, len(s.trace))], "\n"))
					}

					for i, k := range kept {
						if n >= k && got < i {
							t.Fatalf("%s: the database is in state %d; state %d was to be kept from operation %d on\n%s", what, got, i, k, strings.Join(s.trace[max(0, min(n, len(s.trace))-8):min(n, len(s.trace))], "\n"))
						}
					}

					if n <= began[got] && got > 0 {
						t.Fatalf("%s: the database is in state %d, whose transaction began after operation %d", what, got, began[got])
					}

					saw[got]++
					if len(img["test.db-wal"]) > walHeaderSize {
						fromLog++
					}
				}

				for _, p := range points {
					for i, img := range p.images {
						check(img, fmt.Sprintf("power lost after operation %d (%s)", p.n, crashKinds[i]), p.n)
					}
				}

				for i, img := range final {
					check(img, "power lost after everything ("+crashKinds[i]+")", 1<<29)
				}

				for i, n := range saw {
					if n == 0 && (mode != "NORMAL" || i == 0 || i == 2) {
						t.Fatalf("of %d crashes none came up in state %d (%v): the sweep did not cover the transactions", 5*len(points), i, saw)
					}
				}

				if fromLog < len(points) {
					t.Fatalf("%d crashes left a log with frames, of %d", fromLog, 5*len(points))
				}
			})
		}
	}
}
