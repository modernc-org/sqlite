// Copyright 2026 The Sqlite Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package xts

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"

	sqlite3 "modernc.org/sqlite/lib"
)

// copyDir copies every file of src into a new directory.
func copyDir(t testing.TB, src string) string {
	t.Helper()
	dst := t.TempDir()
	ents, err := os.ReadDir(src)
	if err != nil {
		t.Fatal(err)
	}

	for _, e := range ents {
		b, err := readFile(filepath.Join(src, e.Name()))
		if err != nil {
			t.Fatal(err)
		}

		if err := os.WriteFile(filepath.Join(dst, e.Name()), b, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	return dst
}

// openQuick opens a database for a connection that is to find it busy: it
// waits for a short time only.
func openQuick(t testing.TB, path, vfs string) *sql.DB {
	t.Helper()
	dsn := "file:" + path + "?_pragma=busy_timeout(300)"
	if vfs != "" {
		dsn += "&vfs=" + vfs
	}

	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		t.Fatal(err)
	}

	db.SetMaxOpenConns(1)
	t.Cleanup(func() { db.Close() })
	return db
}

// walFrames reads the log at path as the package stores it under key: the
// headers of its frames, of all the store has, also of those no commit has
// made valid.
func walFrames(t testing.TB, path string, key []byte) (salts []byte, hdrs [][]byte) {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	c, err := derive(key, labelWAL)
	if err != nil {
		t.Fatal(err)
	}

	f := newWALFile(&memStore{b: b}, c, &walShared{})
	g, err := f.geom()
	if err != nil {
		t.Fatalf("the log at %s: %v", path, err)
	}

	size, err := f.size()
	if err != nil {
		t.Fatal(err)
	}

	for off := int64(walHeaderSize); off+walFrameHeader+g.page <= size; off += walFrameHeader + g.page {
		hdr := make([]byte, walFrameHeader)
		if n, err := f.read(hdr, off); err != nil || n != len(hdr) {
			t.Fatalf("the frame at %d: %d, %v", off, n, err)
		}

		hdrs = append(hdrs, hdr)
	}

	return g.salts[:], hdrs
}

// noFrameData fails the test if the log at path, as it is stored, shows
// what the header of one of its frames holds: the page number with the size
// of the database, or the checksums, which SQLite computes over the content
// of the pages.
func noFrameData(t testing.TB, path string, key []byte) {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	_, hdrs := walFrames(t, path, key)
	if len(hdrs) < 4 {
		t.Fatalf("the log at %s has %d frames", path, len(hdrs))
	}

	size := (int64(len(b)) - walHeaderSize) / int64(len(hdrs))
	for i, hdr := range hdrs {
		lo := walHeaderSize + int64(i)*size
		stored := b[lo:min(int64(len(b)), lo+size+8)]
		for what, part := range map[string][]byte{"page number and database size": hdr[:8], "checksums": hdr[16:]} {
			if !bytes.Equal(part, make([]byte, 8)) && bytes.Contains(stored, part) {
				t.Fatalf("frame %d of the log at %s: its %s are in the store as they are", i+1, path, what)
			}
		}
	}
}

// zeros reports whether the file at path exists and holds nothing but zero
// bytes.
func zeros(t testing.TB, path string) bool {
	t.Helper()
	b, err := readFile(path)
	if err != nil {
		t.Fatal(err)
	}

	return bytes.Equal(b, make([]byte, len(b)))
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// A database in WAL mode with several connections: into the mode, readers
// while a writer writes, the checkpoints, and out of it again. Nothing plain
// reaches a file, and the wal-index does not reach one at all.
func TestWAL(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "a.db")
	key := testKey(1)
	vfs := register(t, key)
	db := open(t, path, vfs, "")
	db.SetMaxOpenConns(6)
	if got := queryString(t, db, "pragma journal_mode=wal"); got != "wal" {
		t.Fatalf("journal_mode=wal gives %q", got)
	}

	mustExec(t, db, "create table t(a integer primary key, w, i, b, sum)")
	const writers, each = 3, 150
	var wg sync.WaitGroup
	stop := make(chan struct{})
	errs := make(chan error, writers+2)
	for w := range writers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range each {
				if _, err := db.Exec("insert into t(w, i, b, sum) values(?1, ?2, ?3 || hex(randomblob(?2)), ?1 * 1000 + ?2)", w, i, marker); err != nil {
					errs <- fmt.Errorf("writer %d: %w", w, err)
					return
				}
			}
		}()
	}

	// Readers meanwhile: what a reader sees is the rows of whole
	// transactions, each as it was written.
	var readers sync.WaitGroup
	for r := range 2 {
		readers.Add(1)
		go func() {
			defer readers.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}

				var n, bad int
				if err := db.QueryRow("select count(*), count(*) filter (where sum != w * 1000 + i or substr(b, 1, ?1) != ?2) from t", len(marker), marker).Scan(&n, &bad); err != nil || bad != 0 {
					errs <- fmt.Errorf("reader %d: %d rows, %d of them wrong, %v", r, n, bad, err)
					return
				}
			}
		}()
	}

	wg.Wait()
	close(stop)
	readers.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}

	if got := queryString(t, db, "select count(*) || '/' || count(distinct w * 1000 + i) from t"); got != fmt.Sprintf("%d/%d", writers*each, writers*each) {
		t.Fatalf("rows after the writers: %s", got)
	}

	// The files while the log is in use: a log with the header the package
	// stores, the file the base keeps its index in with nothing in it, and
	// no plain text anywhere.
	wal, err := os.ReadFile(path + "-wal")
	if err != nil {
		t.Fatal(err)
	}

	if len(wal) <= walHeaderSize || !walHeaderHas(wal, walStoredVersion) {
		t.Fatalf("the log is %d bytes and its header % x is not of the stored form", len(wal), wal[:min(len(wal), walHeaderSize)])
	}

	if !zeros(t, path+"-shm") {
		t.Fatal("the file of the wal-index of the base holds something")
	}

	noMarker(t, dir)
	noFrameData(t, path+"-wal", key)

	// The checkpoints, by a connection of the pool.
	for _, mode := range []string{"passive", "full", "restart", "truncate"} {
		var busy, log, done int
		if err := db.QueryRow("pragma wal_checkpoint("+mode+")").Scan(&busy, &log, &done); err != nil || busy != 0 || log != done {
			t.Fatalf("wal_checkpoint(%s): busy %d, %d of %d frames, %v", mode, busy, done, log, err)
		}

		mustExec(t, db, "insert into t(w, i, b, sum) values(9, ?1, ?2, 9000 + ?1)", len(mode), marker)
	}

	if got := queryString(t, db, "pragma integrity_check"); got != "ok" {
		t.Fatalf("integrity_check: %s", got)
	}

	if !zeros(t, path+"-shm") {
		t.Fatal("the file of the wal-index of the base holds something after the checkpoints")
	}

	// The last connection that closes copies the log into the database
	// and deletes it, and the file of the base with it.
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	if exists(path+"-wal") || exists(path+"-shm") {
		t.Fatal("the log or the file of the wal-index is there after the last connection closed")
	}

	noMarker(t, dir)
	db = open(t, path, vfs, "")
	db.SetMaxOpenConns(1)
	if got := queryString(t, db, "select count(*) || '/' || (select journal_mode from pragma_journal_mode) from t"); got != fmt.Sprintf("%d/wal", writers*each+4) {
		t.Fatalf("after a reopen: %s", got)
	}

	// Out of WAL mode and in again.
	if got := queryString(t, db, "pragma journal_mode=delete"); got != "delete" {
		t.Fatalf("journal_mode=delete gives %q", got)
	}

	if exists(path + "-wal") {
		t.Fatal("the log is there in rollback mode")
	}

	mustExec(t, db, "insert into t(w, i, b, sum) values(8, 1, ?, 8001)", marker)
	if got := queryString(t, db, "pragma journal_mode=wal"); got != "wal" {
		t.Fatalf("journal_mode=wal the second time gives %q", got)
	}

	mustExec(t, db, "insert into t(w, i, b, sum) values(8, 2, ?, 8002)", marker)
	if got := queryString(t, db, "select count(*) from t"); got != fmt.Sprint(writers*each+6) {
		t.Fatalf("rows in the end: %s", got)
	}

	noMarker(t, dir)
}

// Page sizes and synchronous modes: a log is written, recovered from the
// files as a loss of power would leave them with everything written, and
// kept to a size.
func TestWALPagesAndModes(t *testing.T) {
	vfs := register(t, testKey(2))
	for _, pageSize := range []int{512, 1024, 4096, 8192, 65536} {
		for _, mode := range []string{"off", "normal", "full", "extra"} {
			t.Run(fmt.Sprintf("page%d/%s", pageSize, mode), func(t *testing.T) {
				dir := t.TempDir()
				path := filepath.Join(dir, "a.db")
				db := open(t, path, vfs, "")
				db.SetMaxOpenConns(1)
				mustExec(t, db, fmt.Sprintf("pragma page_size=%d", pageSize))
				mustExec(t, db, "pragma journal_mode=wal")
				mustExec(t, db, "pragma synchronous="+mode)
				mustExec(t, db, "pragma wal_autocheckpoint=0")
				mustExec(t, db, "pragma journal_size_limit=100000")
				mustExec(t, db, "create table t(a integer primary key, b)")
				for i := range 40 {
					mustExec(t, db, "insert into t(b) values(? || hex(randomblob(?)))", marker, 50*i)
				}

				if got := queryString(t, db, "select page_size || '/' || (select journal_mode from pragma_journal_mode) from pragma_page_size"); got != fmt.Sprintf("%d/wal", pageSize) {
					t.Fatalf("page size and mode: %s", got)
				}

				want := queryString(t, db, "select count(*) || '/' || sum(length(b)) from t")
				crashed := copyDir(t, dir)
				noMarker(t, crashed)
				rec := open(t, filepath.Join(crashed, "a.db"), vfs, "")
				if got := queryString(t, rec, "select count(*) || '/' || sum(length(b)) from t"); got != want {
					t.Fatalf("recovered from the log: %s, want %s", got, want)
				}

				if got := queryString(t, rec, "pragma integrity_check"); got != "ok" {
					t.Fatalf("integrity_check of the recovered database: %s", got)
				}

				// A restart, and the first commit after it cuts the log
				// to the limit.
				mustExec(t, db, "pragma wal_checkpoint(restart)")
				mustExec(t, db, "insert into t(b) values(?)", marker)
				st, err := os.Stat(path + "-wal")
				if err != nil {
					t.Fatal(err)
				}

				if limit := max(int64(100000), int64(walHeaderSize+2*(walFrameHeader+pageSize))) + blockSize; st.Size() > limit {
					t.Fatalf("the log is %d bytes after the limit of 100000", st.Size())
				}

				for i := range 20 {
					mustExec(t, db, "insert into t(b) values(? || hex(randomblob(?)))", marker, 100*i)
				}

				if got := queryString(t, db, "pragma integrity_check"); got != "ok" {
					t.Fatalf("integrity_check: %s", got)
				}

				noMarker(t, dir)
			})
		}
	}
}

// A connection in exclusive locking mode keeps the wal-index in its own
// memory and calls no method of shared memory. The log is the same, and
// other processes are kept out the same way.
func TestWALExclusive(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "a.db")
	vfs := register(t, testKey(1))
	db := open(t, path, vfs, "_pragma=locking_mode(EXCLUSIVE)")
	db.SetMaxOpenConns(1)
	if got := queryString(t, db, "pragma journal_mode=wal"); got != "wal" {
		t.Fatalf("journal_mode=wal gives %q", got)
	}

	mustExec(t, db, "pragma wal_autocheckpoint=0")
	mustExec(t, db, "create table t(a integer primary key, b)")
	for i := range 200 {
		mustExec(t, db, "insert into t values(?, ?)", i, marker)
	}

	wal, err := os.ReadFile(path + "-wal")
	if err != nil {
		t.Fatal(err)
	}

	if len(wal) <= walHeaderSize || !walHeaderHas(wal, walStoredVersion) {
		t.Fatalf("the log is %d bytes and its header % x is not of the stored form", len(wal), wal[:min(len(wal), walHeaderSize)])
	}

	noMarker(t, dir)

	// As a loss of power would leave it: the database file without the
	// rows, the log with them.
	crashed := copyDir(t, dir)
	if got := queryString(t, db, "select count(*) from t"); got != "200" {
		t.Fatalf("%s rows before the checkpoint", got)
	}

	mustExec(t, db, "pragma wal_checkpoint(truncate)")
	mustExec(t, db, "insert into t values(1000, ?)", marker)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	if exists(path+"-wal") || exists(path+"-shm") {
		t.Fatal("the log or the file of the wal-index is there after the connection closed")
	}

	noMarker(t, dir)
	db = open(t, path, vfs, "_pragma=locking_mode(EXCLUSIVE)")
	if got := queryString(t, db, "select count(*) || '/' || (select journal_mode from pragma_journal_mode) from t"); got != "201/wal" {
		t.Fatalf("after a reopen: %s", got)
	}

	// Another connection recovers the log of the copy, in the other mode.
	rec := open(t, filepath.Join(crashed, "a.db"), vfs, "")
	if got := queryString(t, rec, "select count(*) || '/' || sum(b = ?) from t", marker); got != "200/200" {
		t.Fatalf("recovered from the log: %s", got)
	}

	if err := rec.Close(); err != nil {
		t.Fatal(err)
	}
}

// A transaction that writes a page twice after the page has gone to the
// log: SQLite writes the page in place and gives the frames it appends from
// then on provisional headers, which it replaces before the commit.
func TestWALProvisionalHeaders(t *testing.T) {
	key := testKey(3)
	vfs := register(t, key)
	for _, end := range []string{"commit", "rollback", "rollback to s", "lost"} {
		t.Run(end, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "a.db")
			db := open(t, path, vfs, "_pragma=journal_mode(wal)&_pragma=cache_size(5)")
			db.SetMaxOpenConns(1)
			mustExec(t, db, "pragma wal_autocheckpoint=0")
			mustExec(t, db, "create table t(a integer primary key, b)")
			mustExec(t, db, fmt.Sprintf(fill, 300)+"insert into t(b) select ? || v from s", marker)
			_, before := walFrames(t, path+"-wal", key)
			tx, err := db.BeginTx(context.Background(), nil)
			if err != nil {
				t.Fatal(err)
			}

			// A subtest that fails must not keep the transaction, and with
			// it the connection and its files, open.
			defer tx.Rollback()
			exec := func(q string, args ...any) {
				t.Helper()
				if _, err := tx.Exec(q, args...); err != nil {
					t.Fatalf("%s: %v", q, err)
				}
			}

			// More pages than the cache holds, so that they go to the
			// log; the same pages again; then new ones.
			exec("update t set b = b || hex(randomblob(200))")
			exec("savepoint s")
			exec("update t set b = substr(b, 1, 100) || 'again'")
			exec(fmt.Sprintf(fill, 300)+"insert into t(b) select ? || hex(randomblob(300)) from s", marker)
			salts, during := walFrames(t, path+"-wal", key)
			provisional := [2]int{}
			for i, hdr := range during[len(before):] {
				switch {
				case bytes.Equal(hdr[8:], make([]byte, 16)):
					provisional[(len(before)+i)%2]++
				case !bytes.Equal(hdr[8:16], salts):
					t.Fatalf("frame %d of the transaction has neither the salts of the log nor zeros", len(before)+i+1)
				}
			}

			if provisional[0] == 0 || provisional[1] == 0 {
				t.Fatalf("%d and %d provisional headers in frames of the two kinds: the transaction did not write any", provisional[0], provisional[1])
			}

			lost := copyDir(t, dir)
			want := "300"
			switch end {
			case "commit":
				if err := tx.Commit(); err != nil {
					t.Fatal(err)
				}

				want = "600"
			case "rollback":
				if err := tx.Rollback(); err != nil {
					t.Fatal(err)
				}
			case "rollback to s":
				exec("rollback to s")
				exec("insert into t(b) values(?)", marker)
				if err := tx.Commit(); err != nil {
					t.Fatal(err)
				}

				want = "301"
			case "lost":
				// The process dies before the commit: the log as it is
				// now, provisional headers and all.
				tx.Rollback()
				dir, path = lost, filepath.Join(lost, "a.db")
				db = open(t, path, vfs, "")
			}

			if got := queryString(t, db, "select count(*) from t"); got != want {
				t.Fatalf("%s rows, want %s", got, want)
			}

			if got := queryString(t, db, "pragma integrity_check"); got != "ok" {
				t.Fatalf("integrity_check: %s", got)
			}

			if end == "commit" || end == "rollback to s" {
				// Every frame the commit made valid has a final header,
				// and another connection, which reads the log from the
				// files alone, finds the same.
				_, after := walFrames(t, path+"-wal", key)
				final := 0
				for _, hdr := range after {
					if bytes.Equal(hdr[8:16], salts) {
						final++
					}
				}

				if final <= len(before) {
					t.Fatalf("%d frames with final headers after the commit, %d before the transaction", final, len(before))
				}

				rec := open(t, filepath.Join(copyDir(t, dir), "a.db"), vfs, "")
				if got := queryString(t, rec, "select count(*) from t"); got != want {
					t.Fatalf("recovered from the log: %s rows, want %s", got, want)
				}
			}

			noMarker(t, dir)
		})
	}
}

// A program that has no key, after the package has left a log: it finds a
// log of a version it does not know and changes nothing. With another key
// the database is not one.
func TestWALWithoutTheKey(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "a.db")
	vfs := register(t, testKey(1))
	db := open(t, path, vfs, "_pragma=journal_mode(wal)")
	db.SetMaxOpenConns(1)
	mustExec(t, db, "pragma wal_autocheckpoint=0")
	mustExec(t, db, "create table t(a integer primary key, b)")
	mustExec(t, db, "insert into t values(1, ?)", marker)
	left := copyDir(t, dir)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	// The file of the wal-index of the base is the base's own: a program
	// that uses it may make it, change it and delete it.
	files := func() map[string][32]byte {
		m := filesOf(t, left)
		delete(m, "a.db-shm")
		return m
	}

	before := files()
	for _, c := range []struct {
		what, vfs string
		code      int
	}{
		{"SQLite's own VFS", "", sqlite3.SQLITE_CANTOPEN},
		{"another key", register(t, testKey(2)), sqlite3.SQLITE_NOTADB},
	} {
		other := open(t, filepath.Join(left, "a.db"), c.vfs, "")
		other.SetMaxOpenConns(1)
		for _, q := range []string{
			"select count(*) from t", "insert into t values(2, 'x')", "pragma wal_checkpoint(truncate)",
			"pragma journal_mode=delete", "vacuum", "create table u(a)",
		} {
			if _, err := other.Exec(q); codeOf(err) != c.code {
				t.Errorf("%s, %s: %v, want code %d", c.what, q, err, c.code)
			}
		}

		if err := other.Close(); err != nil {
			t.Fatal(err)
		}

		sameFiles(t, c.what, before, files())
	}

	// With the key the rows of the log are there.
	rec := open(t, filepath.Join(left, "a.db"), vfs, "")
	if got := queryString(t, rec, "select count(*) from t"); got != "1" {
		t.Fatalf("recovered with the key after the others had tried: %s rows", got)
	}
}

// While the package has a log open, nobody else gets to it: a program
// without the key and a second registration with the key find the database
// busy, and neither changes a file.
func TestWALOneOwner(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "a.db")
	key := testKey(4)
	vfs := register(t, key)
	for _, mode := range []string{"normal", "exclusive"} {
		t.Run(mode, func(t *testing.T) {
			db := open(t, path, vfs, "_pragma=journal_mode(wal)")
			db.SetMaxOpenConns(1)
			mustExec(t, db, "pragma wal_autocheckpoint=0")
			mustExec(t, db, "create table if not exists t(a integer primary key, b)")
			mustExec(t, db, "insert into t(b) values(?)", marker)
			if mode == "exclusive" {
				// The connection gives up the log and takes it again
				// with the database locked for itself alone.
				db.Close()
				db = open(t, path, vfs, "_pragma=locking_mode(exclusive)")
				db.SetMaxOpenConns(1)
				mustExec(t, db, "insert into t(b) values(?)", marker)
			}

			before := filesOf(t, dir)
			second := register(t, key)
			for what, name := range map[string]string{"SQLite's own VFS": "", "a second registration": second} {
				other := openQuick(t, path, name)
				for _, q := range []string{"select count(*) from t", "insert into t(b) values('x')", "pragma journal_mode=delete", "pragma wal_checkpoint(truncate)"} {
					if _, err := other.Exec(q); codeOf(err) != sqlite3.SQLITE_BUSY {
						t.Errorf("%s, %s: %v, want SQLITE_BUSY", what, q, err)
					}
				}

				if err := other.Close(); err != nil {
					t.Fatal(err)
				}
			}

			sameFiles(t, "after the others had tried", before, filesOf(t, dir))
			if runtime.GOOS != "windows" {
				// Another name of the same file is another database for
				// the package and the same one for the base.
				link := filepath.Join(dir, "link.db")
				if err := os.Link(path, link); err != nil {
					t.Fatal(err)
				}

				other := openQuick(t, link, vfs)
				if _, err := other.Exec("select count(*) from t"); codeOf(err) != sqlite3.SQLITE_BUSY {
					t.Errorf("through a hard link: %v, want SQLITE_BUSY", err)
				}

				other.Close()
				for _, name := range []string{link, link + "-wal", link + "-shm"} {
					os.Remove(name)
				}
			}

			mustExec(t, db, "insert into t(b) values(?)", marker)
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}

			// When the owner is gone the second registration is one.
			other := open(t, path, second, "")
			if got := queryString(t, other, "select count(*) > 1 from t"); got != "1" {
				t.Fatalf("the second registration after the first had closed: %s", got)
			}

			other.Close()
		})
	}
}

// A program without the key that had the database open before the package
// made its log, and so had an index of an empty log, must not take the log
// for still empty when it closes: it would delete the commits in it. It has
// such an index when it found a log of a header and nothing else; a log of
// no bytes the default VFSs take for no log.
func TestWALPlainProgramFirst(t *testing.T) {
	key := testKey(5)
	vfs := register(t, key)
	for _, size := range []int{0, walHeaderSize} {
		t.Run(fmt.Sprintf("a log of %d bytes", size), func(t *testing.T) {
			src := t.TempDir()
			db := open(t, filepath.Join(src, "a.db"), vfs, "_pragma=journal_mode(wal)")
			db.SetMaxOpenConns(1)
			mustExec(t, db, "create table t(a integer primary key, b)")
			mustExec(t, db, "insert into t(b) values(?)", marker)
			hdr, err := os.ReadFile(filepath.Join(src, "a.db-wal"))
			if err != nil {
				t.Fatal(err)
			}

			mustExec(t, db, "pragma wal_checkpoint(truncate)")
			dir := copyDir(t, src)
			db.Close()
			path := filepath.Join(dir, "a.db")
			os.Remove(path + "-shm")
			if err := os.WriteFile(path+"-wal", hdr[:size], 0o600); err != nil {
				t.Fatal(err)
			}

			// The program without the key: it cannot read the database,
			// and stays.
			plain := openQuick(t, path, "")
			if _, err := plain.Exec("select count(*) from t"); codeOf(err) != sqlite3.SQLITE_NOTADB {
				t.Fatalf("without the key: %v, want SQLITE_NOTADB", err)
			}

			// The package commits and closes. The other still has the
			// database open, so the log stays.
			db = open(t, path, vfs, "_pragma=synchronous(full)")
			db.SetMaxOpenConns(1)
			for i := range 50 {
				mustExec(t, db, "insert into t(b) values(? || ?)", marker, i)
			}

			if err := db.Close(); err != nil {
				t.Fatal(err)
			}

			// With a log to hold on to, the other program kept the
			// package from copying its commits into the database: they
			// are in the log, which that program must leave alone. With
			// none, it held nothing, and the log is gone the usual way.
			want := sqlite3.SQLITE_NOTADB
			if size > 0 {
				want = sqlite3.SQLITE_CANTOPEN
				if st, err := os.Stat(path + "-wal"); err != nil || st.Size() <= walHeaderSize {
					t.Fatalf("the log after the package closed: %v", err)
				}
			}

			before := filesOf(t, dir)
			delete(before, "a.db-shm")
			for _, q := range []string{"select count(*) from t", "pragma wal_checkpoint(truncate)", "pragma journal_mode=delete"} {
				if _, err := plain.Exec(q); codeOf(err) != want {
					t.Errorf("without the key, %s: %v, want code %d", q, err, want)
				}
			}

			if err := plain.Close(); err != nil {
				t.Fatal(err)
			}

			after := filesOf(t, dir)
			delete(after, "a.db-shm")
			sameFiles(t, "after the program without the key closed", before, after)
			db = open(t, path, vfs, "")
			if got := queryString(t, db, "select count(*) from t"); got != "51" {
				t.Fatalf("%s rows in the end, want 51", got)
			}
		})
	}
}

// Page 1 torn by a loss of power during a checkpoint: the database file no
// longer shows that the key is right, the log does.
func TestWALTornPageOne(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "a.db")
	vfs := register(t, testKey(6))
	db := open(t, path, vfs, "_pragma=journal_mode(wal)")
	db.SetMaxOpenConns(1)
	mustExec(t, db, "pragma wal_autocheckpoint=0")
	mustExec(t, db, "create table t(a integer primary key, b)")
	mustExec(t, db, fmt.Sprintf(fill, 100)+"insert into t(b) select ? || v from s", marker)
	torn := copyDir(t, dir)
	db.Close()
	path = filepath.Join(torn, "a.db")
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	for i := range 512 {
		b[i] = byte(i*7 + 1)
	}

	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}

	before := filesOf(t, torn)
	delete(before, "a.db-shm")
	other := open(t, path, register(t, testKey(7)), "")
	if _, err := other.Exec("select count(*) from t"); codeOf(err) != sqlite3.SQLITE_NOTADB {
		t.Fatalf("with another key: %v, want SQLITE_NOTADB", err)
	}

	other.Close()
	after := filesOf(t, torn)
	delete(after, "a.db-shm")
	sameFiles(t, "after the open with another key", before, after)
	db = open(t, path, vfs, "")
	if got := queryString(t, db, "select count(*) || '/' || sum(b like ? || '%') from t", marker); got != "100/100" {
		t.Fatalf("with the key: %s", got)
	}

	mustExec(t, db, "pragma wal_checkpoint(truncate)")
	if got := queryString(t, db, "pragma integrity_check"); got != "ok" {
		t.Fatalf("integrity_check: %s", got)
	}

	// Without a log that says so, a database that does not begin as one
	// under the key is not one.
	db.Close()
	for i := range 512 {
		b[i] = byte(i*11 + 3)
	}

	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}

	db = open(t, path, vfs, "")
	if _, err := db.Exec("select count(*) from t"); codeOf(err) != sqlite3.SQLITE_NOTADB {
		t.Fatalf("a torn page and no log: %v, want SQLITE_NOTADB", err)
	}
}

// What the package does not do in WAL mode: a wal-index of the base that is
// not to be written.
func TestWALReadonlyShm(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "a.db")
	vfs := register(t, testKey(8))
	db := open(t, path, vfs, "_pragma=journal_mode(wal)")
	mustExec(t, db, "create table t(a)")
	left := copyDir(t, dir)
	db.Close()
	os.Remove(filepath.Join(left, "a.db-shm"))
	ro := open(t, filepath.Join(left, "a.db"), vfs, "readonly_shm=1")
	if _, err := ro.Exec("select count(*) from t"); codeOf(err) != sqlite3.SQLITE_CANTOPEN {
		t.Fatalf("with readonly_shm=1: %v, want SQLITE_CANTOPEN", err)
	}

	ro.Close()
	if exists(filepath.Join(left, "a.db-shm")) {
		t.Fatal("with readonly_shm=1 the file of the wal-index was made")
	}

	// A connection that only reads is not that: it works.
	ro = open(t, filepath.Join(left, "a.db"), vfs, "mode=ro")
	if got := queryString(t, ro, "select count(*) from t"); got != "0" {
		t.Fatalf("a read-only connection: %s", got)
	}
}

// With exclusive=1 the VFS of Windows keeps every other handle off the
// file, the one of the package for the node of a log among them. A database
// opened that way has no write-ahead log, on any platform, and is told so
// before it is one that says WAL in its header.
func TestWALExclusiveParameter(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "a.db")
	vfs := register(t, testKey(9))
	db := open(t, path, vfs, "exclusive=1")
	db.SetMaxOpenConns(1)
	mustExec(t, db, "create table t(a)")
	var mode string
	if err := db.QueryRow("pragma journal_mode=wal").Scan(&mode); err == nil || !strings.Contains(err.Error(), "not with exclusive=1") {
		t.Fatalf("journal_mode=wal with exclusive=1: mode %q, error %v", mode, err)
	}

	mustExec(t, db, "insert into t values(1)")
	if got := queryString(t, db, "select count(*) || ' ' || (select * from pragma_journal_mode) from t"); got != "1 delete" {
		t.Fatalf("after the refusal: %s", got)
	}

	db.Close()
	if exists(path + "-wal") {
		t.Fatal("there is a log")
	}

	// A database that is in WAL mode is not opened that way.
	db = open(t, path, vfs, "")
	if got := queryString(t, db, "pragma journal_mode=wal"); got != "wal" {
		t.Fatalf("journal_mode=wal without the parameter gives %q", got)
	}

	mustExec(t, db, "insert into t values(2)")
	db.Close()
	db = open(t, path, vfs, "exclusive=1")
	if _, err := db.Exec("select count(*) from t"); codeOf(err) != sqlite3.SQLITE_CANTOPEN {
		t.Fatalf("a database in WAL mode with exclusive=1: %v, want SQLITE_CANTOPEN", err)
	}

	db.Close()

	// Also not by a connection that locks the database for itself alone,
	// for which SQLite keeps a log without the methods of shared memory.
	before := filesOf(t, dir)
	db = open(t, path, vfs, "exclusive=1")
	db.SetMaxOpenConns(1)
	mustExec(t, db, "pragma locking_mode=exclusive")
	for _, q := range []string{"select count(*) from t", "create table u(a)", "insert into t values(3)"} {
		if _, err := db.Exec(q); codeOf(err) != sqlite3.SQLITE_CANTOPEN {
			t.Fatalf("a database in WAL mode with exclusive=1 and exclusive locking, %s: %v, want SQLITE_CANTOPEN", q, err)
		}
	}

	db.Close()
	sameFiles(t, "after the refusals", before, filesOf(t, dir))
	db = open(t, path, vfs, "")
	if got := queryString(t, db, "select count(*) from t"); got != "2" {
		t.Fatalf("without the parameter again: %s rows", got)
	}
}
