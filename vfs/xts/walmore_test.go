// Copyright 2026 The Sqlite Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package xts

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

// A write to the log that fails after any number of its bytes, through SQL:
// the transaction fails, the other connection sees what was committed
// before and can checkpoint it, a process that finds the files as they are
// recovers the same, and the transaction succeeds the next time.
func TestWALFailedWrites(t *testing.T) {
	h := newHookVFSOver(t, "", true)
	vfs := registerOver(t, h.name, testKey(60))
	dir := t.TempDir()
	path := filepath.Join(dir, "a.db")
	writer := open(t, path, vfs, "_pragma=cache_size(5)")
	writer.SetMaxOpenConns(1)
	mustExec(t, writer, "pragma page_size=512")
	if got := queryString(t, writer, "pragma journal_mode=wal"); got != "wal" {
		t.Fatalf("journal_mode=wal gives %q", got)
	}

	mustExec(t, writer, "pragma wal_autocheckpoint=0")
	mustExec(t, writer, "pragma synchronous=full")
	mustExec(t, writer, "create table t(a integer primary key, b, n)")
	mustExec(t, writer, fmt.Sprintf(fill, 60)+"insert into t(b, n) select ? || v, 0 from s", marker)
	reader := open(t, path, vfs, "")
	reader.SetMaxOpenConns(1)
	state := func(db *sql.DB) string {
		t.Helper()
		return queryString(t, db, "select count(*) || ' rows, ' || count(distinct n) || ' values of n, the largest ' || max(n) from t")
	}

	// The transaction: every row changed twice, so that pages are written
	// to the log, written again in place, and followed by frames with
	// provisional headers.
	work := func(n int) error {
		tx, err := writer.BeginTx(context.Background(), nil)
		if err != nil {
			return err
		}

		for _, q := range []string{
			"update t set n = ?1, b = b || 'x'",
			"update t set b = substr(b, 1, 60) || ?1",
			"insert into t(b, n) values('more', ?1)",
		} {
			if _, err := tx.Exec(q, n); err != nil {
				tx.Rollback()
				return err
			}
		}

		return tx.Commit()
	}

	// How many writes to the log the transaction makes.
	writes := 0
	count := func(name string, p []byte, off int64) (int, int32) {
		if strings.HasSuffix(name, "-wal") {
			writes++
		}

		return 0, sqlite3.SQLITE_OK
	}

	h.mu.Lock()
	h.onWrite = count
	h.mu.Unlock()
	if err := work(1); err != nil {
		t.Fatal(err)
	}

	total := writes
	if total < 20 {
		t.Fatalf("the transaction made %d writes to the log", total)
	}

	committed := 1
	want := state(reader)
	failed := 0
	for fail := 0; fail < total; fail++ {
		for _, keep := range []int{0, 1, 8, 15, 16, 17, 40, 300} {
			n := committed + 1
			writes = 0
			hit := false
			h.mu.Lock()
			h.onWrite = func(name string, p []byte, off int64) (int, int32) {
				if !strings.HasSuffix(name, "-wal") {
					return 0, sqlite3.SQLITE_OK
				}

				writes++
				if writes-1 != fail || hit {
					return 0, sqlite3.SQLITE_OK
				}

				hit = true
				return min(keep, len(p)-1), sqlite3.SQLITE_IOERR_WRITE
			}
			h.mu.Unlock()
			err := work(n)
			h.mu.Lock()
			h.onWrite = nil
			h.mu.Unlock()
			what := fmt.Sprintf("write %d of the log failing after %d bytes", fail, keep)
			if !hit {
				// The log was restarted and the transaction needed fewer
				// writes this time.
				if err != nil {
					t.Fatalf("%s: no write failed and the transaction did: %v", what, err)
				}

				committed, want = n, state(reader)
				continue
			}

			if err == nil {
				t.Fatalf("%s: the transaction succeeded", what)
			}

			failed++
			if got := state(reader); got != want {
				t.Fatalf("%s: the other connection sees %s, want %s", what, got, want)
			}

			// As a process that comes after a loss of power finds it.
			rec := open(t, filepath.Join(copyDir(t, dir), "a.db"), vfs, "")
			if got := state(rec); got != want {
				t.Fatalf("%s: recovered from the files: %s, want %s", what, got, want)
			}

			rec.Close()
			if fail%3 == 0 {
				if _, err := reader.Exec("pragma wal_checkpoint(passive)"); err != nil {
					t.Fatalf("%s: checkpoint by the other connection: %v", what, err)
				}

				if got := state(reader); got != want {
					t.Fatalf("%s: after a checkpoint the other connection sees %s, want %s", what, got, want)
				}
			}

			if got := state(writer); got != want {
				t.Fatalf("%s: the connection that failed sees %s, want %s", what, got, want)
			}

			if err := work(n); err != nil {
				t.Fatalf("%s: the transaction the next time: %v", what, err)
			}

			committed, want = n, state(reader)
			if !strings.HasSuffix(want, fmt.Sprint(" ", n)) {
				t.Fatalf("%s: after the transaction succeeded: %s", what, want)
			}
		}
	}

	if failed < total {
		t.Fatalf("%d transactions failed, of %d writes times 8", failed, total)
	}

	for _, db := range []*sql.DB{reader, writer} {
		if got := queryString(t, db, "pragma integrity_check"); got != "ok" {
			t.Fatalf("integrity_check: %s", got)
		}
	}

	noMarker(t, dir)
}

// persistWAL sets, on the one connection of db, whether the log stays when
// the last connection closes.
func persistWAL(t testing.TB, db *sql.DB, on int) {
	t.Helper()
	c, err := db.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}

	defer c.Close()

	if err := c.Raw(func(dc any) error {
		_, err := dc.(sqlite.FileControl).FileControlPersistWAL("main", on)
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

// A log that is to stay when the last connection closes: it stays, as long
// as journal_size_limit says, and is read again. The file of the wal-index
// of the base does not stay, which is a difference from SQLite.
func TestWALPersistent(t *testing.T) {
	vfs := register(t, testKey(61))
	for _, limit := range []int{-1, 0, 5000} {
		t.Run(fmt.Sprintf("limit %d", limit), func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "a.db")
			db := open(t, path, vfs, "_pragma=journal_mode(wal)")
			db.SetMaxOpenConns(1)
			persistWAL(t, db, 1)
			mustExec(t, db, fmt.Sprintf("pragma journal_size_limit=%d", limit))
			mustExec(t, db, "create table t(a integer primary key, b)")
			mustExec(t, db, fmt.Sprintf(fill, 200)+"insert into t(b) select ? || v from s", marker)
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}

			st, err := os.Stat(path + "-wal")
			if err != nil {
				t.Fatalf("the log after the last connection closed: %v", err)
			}

			switch {
			case limit < 0 && st.Size() <= walHeaderSize:
				t.Fatalf("the log is %d bytes without a limit", st.Size())
			case limit >= 0 && st.Size() != 0:
				t.Fatalf("the log is %d bytes with a limit, which SQLite takes for one of no bytes when it closes", st.Size())
			}

			if exists(path + "-shm") {
				t.Fatal("the file of the wal-index is there after the last connection closed")
			}

			noMarker(t, dir)
			for range 2 {
				db = open(t, path, vfs, "")
				db.SetMaxOpenConns(1)
				persistWAL(t, db, 1)
				if got := queryString(t, db, "select count(*) || '/' || (select journal_mode from pragma_journal_mode) from t"); got != "200/wal" {
					t.Fatalf("after a reopen: %s", got)
				}

				mustExec(t, db, "update t set b = b || 'x'")
				mustExec(t, db, "update t set b = substr(b, 1, length(b) - 1)")
				if err := db.Close(); err != nil {
					t.Fatal(err)
				}
			}

			noMarker(t, dir)
		})
	}
}

// The base that keeps a database for one process: its wal-index is memory
// of the process already, and there is no file for it when the database is
// opened for writing.
func TestWALOverUnixExcl(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no unix-excl on Windows")
	}

	vfs := registerOver(t, "unix-excl", testKey(62))
	dir := t.TempDir()
	path := filepath.Join(dir, "a.db")
	db := open(t, path, vfs, "_pragma=journal_mode(wal)")
	db.SetMaxOpenConns(4)
	mustExec(t, db, "pragma wal_autocheckpoint=0")
	mustExec(t, db, "create table t(a integer primary key, b)")
	mustExec(t, db, fmt.Sprintf(fill, 300)+"insert into t(b) select ? || v from s", marker)
	if got := queryString(t, db, "select count(*) || '/' || (select journal_mode from pragma_journal_mode) from t"); got != "300/wal" {
		t.Fatalf("over unix-excl: %s", got)
	}

	if exists(path + "-shm") {
		t.Fatal("over unix-excl there is a file of the wal-index")
	}

	// A second registration is kept out here too.
	other := openQuick(t, path, registerOver(t, "unix-excl", testKey(62)))
	if _, err := other.Exec("select count(*) from t"); codeOf(err) != sqlite3.SQLITE_BUSY {
		t.Fatalf("a second registration over unix-excl: %v, want SQLITE_BUSY", err)
	}

	other.Close()
	crashed := copyDir(t, dir)
	mustExec(t, db, "pragma wal_checkpoint(truncate)")
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	noMarker(t, dir)
	rec := open(t, filepath.Join(crashed, "a.db"), vfs, "")
	if got := queryString(t, rec, "select count(*) from t"); got != "300" {
		t.Fatalf("recovered from the log over unix-excl: %s", got)
	}
}

// The other things a database in WAL mode is used for: a checkpoint by a
// connection that has only read, VACUUM, the backup interface in both
// directions, and a transaction over an attached database in the other
// mode.
func TestWALUses(t *testing.T) {
	key := testKey(63)
	vfs := register(t, key)
	dir := t.TempDir()
	path := filepath.Join(dir, "a.db")
	db := open(t, path, vfs, "_pragma=journal_mode(wal)")
	db.SetMaxOpenConns(1)
	mustExec(t, db, "pragma wal_autocheckpoint=0")
	mustExec(t, db, "create table t(a integer primary key, b)")
	mustExec(t, db, fmt.Sprintf(fill, 400)+"insert into t(b) select ? || hex(randomblob(40)) || v from s", marker)

	// A connection that has read and not written copies the log into the
	// database: every frame of it.
	_, frames := walFrames(t, path+"-wal", key)
	second := open(t, path, vfs, "")
	second.SetMaxOpenConns(1)
	if got := queryString(t, second, "select count(*) from t"); got != "400" {
		t.Fatalf("the second connection: %s rows", got)
	}

	var busy, log, done int
	if err := second.QueryRow("pragma wal_checkpoint(full)").Scan(&busy, &log, &done); err != nil || busy != 0 || log != len(frames) || done != log || log == 0 {
		t.Fatalf("a checkpoint by the second connection: busy %d, %d of %d frames, the log has %d, %v", busy, done, log, len(frames), err)
	}

	second.Close()

	// VACUUM in WAL mode writes the whole database through the log.
	mustExec(t, db, "delete from t where a % 2 = 0")
	mustExec(t, db, "vacuum")
	if got := queryString(t, db, "select count(*) || '/' || (select journal_mode from pragma_journal_mode) from t"); got != "200/wal" {
		t.Fatalf("after VACUUM: %s", got)
	}

	noMarker(t, dir)

	// The backup interface: out of a database in WAL mode into a plain
	// one, and back into an encrypted one that is open in WAL mode.
	plain := filepath.Join(dir, "plain.db")
	if err := backup(t, db, "file:"+plain+"?vfs="+defaultVFS(t)); err != nil {
		t.Fatalf("backup into a plain database: %v", err)
	}

	p := open(t, plain, "", "")
	p.SetMaxOpenConns(1)
	if got := queryString(t, p, "select count(*) || '/' || (select journal_mode from pragma_journal_mode) from t"); got != "200/wal" {
		t.Fatalf("the plain copy: %s", got)
	}

	mustExec(t, p, "insert into t(b) values('from the plain copy')")
	dst := filepath.Join(dir, "dst.db")
	d := open(t, dst, vfs, "_pragma=journal_mode(wal)")
	d.SetMaxOpenConns(1)
	mustExec(t, d, "create table old(x); insert into old values(1)")
	if err := backup(t, p, fmt.Sprintf("file:%s?vfs=%s", dst, vfs)); err != nil {
		t.Fatalf("backup into an encrypted database in WAL mode: %v", err)
	}

	if got := queryString(t, d, "select count(*) || '/' || (select count(*) from sqlite_schema where name = 'old') from t"); got != "201/0" {
		t.Fatalf("the encrypted copy: %s", got)
	}

	if got := queryString(t, d, "pragma integrity_check"); got != "ok" {
		t.Fatalf("integrity_check of the encrypted copy: %s", got)
	}

	p.Close()
	d.Close()
	os.Remove(plain)
	os.Remove(plain + "-wal")
	os.Remove(plain + "-shm")

	// A transaction over this database and one in rollback mode.
	mustExec(t, db, fmt.Sprintf("attach database 'file:%s?vfs=%s' as r", filepath.Join(dir, "r.db"), vfs))
	mustExec(t, db, "create table r.t(a integer primary key, b)")
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}

	defer tx.Rollback()
	for _, q := range []string{"insert into main.t(b) values(?)", "insert into r.t(b) values(?)"} {
		if _, err := tx.Exec(q, marker); err != nil {
			t.Fatal(err)
		}
	}

	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	if got := queryString(t, db, "select (select count(*) from main.t) || '/' || (select count(*) from r.t) || '/' || (select journal_mode from pragma_journal_mode('r'))"); got != "201/1/delete" {
		t.Fatalf("after the transaction over two databases: %s", got)
	}

	// The attached one into WAL mode as well: each has its own log and
	// its own index.
	if got := queryString(t, db, "pragma r.journal_mode=wal"); got != "wal" {
		t.Fatalf("journal_mode=wal of the attached database gives %q", got)
	}

	mustExec(t, db, "insert into r.t(b) values(?)", marker)
	if !exists(filepath.Join(dir, "r.db-wal")) || !exists(path+"-wal") {
		t.Fatal("the two databases do not have a log each")
	}

	for _, schema := range []string{"main", "r"} {
		if got := queryString(t, db, "pragma "+schema+".integrity_check"); got != "ok" {
			t.Fatalf("integrity_check of %s: %s", schema, got)
		}
	}

	noMarker(t, dir)
}
