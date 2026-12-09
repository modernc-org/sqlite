// Copyright 2026 The Sqlite Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package xts

import (
	"bufio"
	"bytes"
	"database/sql"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	sqlite3 "modernc.org/sqlite/lib"
)

// The tests below run this test binary again as other processes on one
// database. What such a process does is in the environment.
const (
	childRole = "XTS_TEST_ROLE"
	childPath = "XTS_TEST_PATH"
	childKey  = "XTS_TEST_KEY"
)

func child(t *testing.T, role, path string, key byte) *exec.Cmd {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestChildProcess$", "-test.v")
	cmd.Env = append(os.Environ(), childRole+"="+role, childPath+"="+path, childKey+"="+strconv.Itoa(int(key)))
	cmd.Stderr = os.Stderr
	return cmd
}

// TestChildProcess is the other process. It does nothing unless it is asked.
func TestChildProcess(t *testing.T) {
	role := os.Getenv(childRole)
	if role == "" {
		t.Skip("run by the tests that need another process")
	}

	k, err := strconv.Atoi(os.Getenv(childKey))
	if err != nil {
		t.Fatal(err)
	}

	vfs := register(t, testKey(byte(k)))
	db := open(t, os.Getenv(childPath), vfs, "_pragma=cache_size(10)")
	db.SetMaxOpenConns(1)
	switch role {
	case "die in a transaction":
		tx, err := db.Begin()
		if err != nil {
			t.Fatal(err)
		}

		if _, err := tx.Exec("create table u(x)"); err != nil {
			t.Fatal(err)
		}

		if _, err := tx.Exec("update t set b = 'changed ' || b"); err != nil {
			t.Fatal(err)
		}

		fmt.Println("READY")
		time.Sleep(time.Minute) // killed before that
	case "insert":
		for i := range 200 {
			insertWaiting(t, db, fmt.Sprintf("%d from %d", i, os.Getpid()))
		}
	case "die with a log":
		// Rows that are committed and only in the log, then a
		// transaction of more pages than the cache holds, so that frames
		// of it are in the log too when the process is killed.
		if got := queryString(t, db, "pragma journal_mode=wal"); got != "wal" {
			t.Fatalf("journal_mode=wal gives %q", got)
		}

		mustExec(t, db, "pragma wal_autocheckpoint=0")
		mustExec(t, db, fmt.Sprintf(fill, 500)+"insert into t(b) select 'committed ' || ? || v from s", marker)
		tx, err := db.Begin()
		if err != nil {
			t.Fatal(err)
		}

		if _, err := tx.Exec("update t set b = 'changed ' || b || hex(randomblob(100))"); err != nil {
			t.Fatal(err)
		}

		fmt.Println("READY")
		time.Sleep(time.Minute) // killed before that
	default:
		t.Fatalf("role %q", role)
	}
}

// insertWaiting adds a row to t. The other writers can keep this one
// waiting for longer than its busy timeout, on a slow machine for much
// longer: an insert that finds the database busy is made again, for as
// long as the test may run.
func insertWaiting(t testing.TB, db *sql.DB, b string) {
	t.Helper()
	for {
		_, err := db.Exec("insert into t(b) values(?)", b)
		if codeOf(err) == sqlite3.SQLITE_BUSY {
			continue
		}

		if err != nil {
			t.Fatalf("insert: %v", err)
		}

		return
	}
}

// started runs another process in a role and returns when it says that it
// is ready.
func started(t *testing.T, role, path string, key byte) *exec.Cmd {
	t.Helper()
	cmd := child(t, role, path, key)
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}

	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		cmd.Process.Kill()
		cmd.Wait()
	})
	ready := make(chan bool, 1)
	go func() {
		sc := bufio.NewScanner(out)
		for sc.Scan() {
			if sc.Text() == "READY" {
				ready <- true
				return
			}
		}

		ready <- false
	}()

	select {
	case ok := <-ready:
		if !ok {
			cmd.Wait()
			t.Fatal("the other process ended before it was ready")
		}
	case <-time.After(time.Minute):
		cmd.Process.Kill()
		t.Fatal("the other process did not get ready")
	}

	return cmd
}

// A writer is killed in the middle of a transaction that has already put
// pages into the database file. The next process with the key rolls it back.
func TestKilledWriter(t *testing.T) {
	const key = 50
	vfs := register(t, testKey(key))
	dir := t.TempDir()
	path := filepath.Join(dir, "a.db")
	db := open(t, path, vfs, "")
	mustExec(t, db, "create table t(a integer primary key, b text)")
	mustExec(t, db, fmt.Sprintf(fill, 2000)+"insert into t(b) select ? || v from s", marker)
	db.Close()

	cmd := started(t, "die in a transaction", path, key)
	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}

	cmd.Wait()
	if _, err := os.Stat(path + "-journal"); err != nil {
		t.Fatalf("the killed writer left no journal: %v", err)
	}

	noMarker(t, dir)
	db = open(t, path, vfs, "")
	if got := queryString(t, db, "select count(*) || ' ' || count(*) filter (where b like 'changed%') || ' ' || (select count(*) from sqlite_schema where name = 'u') from t"); got != "2000 0 0" {
		t.Fatalf("after the recovery: %s", got)
	}

	if got := queryString(t, db, "pragma integrity_check"); got != "ok" {
		t.Fatalf("integrity_check: %s", got)
	}

	if _, err := os.Stat(path + "-journal"); err == nil {
		t.Fatal("the journal is still there")
	}
}

// Processes write one encrypted database at the same time: the locks are
// those of the VFS underneath, and they hold.
func TestProcesses(t *testing.T) {
	const key = 51
	vfs := register(t, testKey(key))
	path := filepath.Join(t.TempDir(), "a.db")
	db := open(t, path, vfs, "")
	db.SetMaxOpenConns(1)
	mustExec(t, db, "create table t(a integer primary key, b text)")
	var cmds []*exec.Cmd
	var outs []*bytes.Buffer
	for range 3 {
		// What a writer prints says why it failed.
		out := &bytes.Buffer{}
		cmd := child(t, "insert", path, key)
		cmd.Stdout, cmd.Stderr = out, out
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}

		cmds, outs = append(cmds, cmd), append(outs, out)
	}

	for i := range 200 {
		insertWaiting(t, db, fmt.Sprintf("%d from the test", i))
	}

	for i, cmd := range cmds {
		if err := cmd.Wait(); err != nil {
			t.Errorf("a writer failed: %v\n%s", err, outs[i])
		}
	}

	if got := queryString(t, db, "select count(*) || ' ' || count(distinct substr(b, instr(b, 'from'))) from t"); got != "800 4" {
		t.Fatalf("rows and writers: %s", got)
	}

	if got := queryString(t, db, "pragma integrity_check"); got != "ok" {
		t.Fatalf("integrity_check: %s", got)
	}
}

// Another process has the write-ahead log of a database open: this one
// finds the database busy, with the key and without it, within the time it
// is willing to wait, and changes nothing. Then the other process is killed
// in the middle of a transaction: what it had committed is in the log, and
// this process gets it from there, and nothing of the transaction.
func TestWALProcesses(t *testing.T) {
	const key = 52
	vfs := register(t, testKey(key))
	dir := t.TempDir()
	path := filepath.Join(dir, "a.db")
	db := open(t, path, vfs, "")
	mustExec(t, db, "create table t(a integer primary key, b text)")
	db.Close()

	cmd := started(t, "die with a log", path, key)
	before := filesOf(t, dir)
	for what, name := range map[string]string{"with the key": vfs, "without the key": ""} {
		other := openQuick(t, path, name)
		for _, q := range []string{"select count(*) from t", "insert into t(b) values('x')", "pragma journal_mode=delete", "pragma wal_checkpoint(truncate)"} {
			start := time.Now()
			if _, err := other.Exec(q); codeOf(err) != sqlite3.SQLITE_BUSY {
				t.Errorf("%s, %s: %v, want SQLITE_BUSY", what, q, err)
			}

			if d := time.Since(start); d > 5*time.Second {
				t.Errorf("%s, %s: answered after %v", what, q, d)
			}
		}

		other.Close()
	}

	sameFiles(t, "after this process had tried", before, filesOf(t, dir))
	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}

	cmd.Wait()
	noMarker(t, dir)

	// Without the key the log is of a version SQLite does not know.
	before = filesOf(t, dir)
	delete(before, "a.db-shm")
	plain := openQuick(t, path, "")
	for _, q := range []string{"select count(*) from t", "pragma wal_checkpoint(truncate)"} {
		if _, err := plain.Exec(q); codeOf(err) != sqlite3.SQLITE_CANTOPEN {
			t.Errorf("without the key, after the other process died, %s: %v, want SQLITE_CANTOPEN", q, err)
		}
	}

	plain.Close()
	after := filesOf(t, dir)
	delete(after, "a.db-shm")
	sameFiles(t, "after the process without the key", before, after)
	db = open(t, path, vfs, "")
	if got := queryString(t, db, "select count(*) || ' ' || count(*) filter (where b like 'committed %') || ' ' || (select journal_mode from pragma_journal_mode) from t"); got != "500 500 wal" {
		t.Fatalf("after the recovery: %s", got)
	}

	if got := queryString(t, db, "pragma integrity_check"); got != "ok" {
		t.Fatalf("integrity_check: %s", got)
	}

	mustExec(t, db, "insert into t(b) values('after')")
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	if exists(path+"-wal") || exists(path+"-shm") {
		t.Fatal("the log or the file of the wal-index is there after the last connection closed")
	}

	noMarker(t, dir)
}
