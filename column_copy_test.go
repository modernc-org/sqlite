// Copyright 2026 The Sqlite Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package sqlite // import "modernc.org/sqlite"

import (
	"bytes"
	"context"
	"database/sql"
	"database/sql/driver"
	"io"
	"math/rand"
	"path/filepath"
	"testing"
)

// TestColumnTextBlobCopy reads TEXT and BLOB values of sizes around the
// allocator's small size classes and its 32 KiB large-object threshold, once
// through database/sql and once through the driver's Next, and requires each
// value whole. A BLOB from Next must have its capacity equal to its length.
func TestColumnTextBlobCopy(t *testing.T) {
	db, err := sql.Open(driverName, filepath.Join(t.TempDir(), "copy.db"))
	if err != nil {
		t.Fatal(err)
	}

	defer db.Close()

	if _, err := db.Exec("CREATE TABLE t(i INTEGER PRIMARY KEY, s TEXT, b BLOB)"); err != nil {
		t.Fatal(err)
	}

	sizes := []int{1, 2, 7, 8, 31, 32, 33, 4095, 4096, 32767, 32768, 32769, 200000}
	rng := rand.New(rand.NewSource(1))
	var want [][]byte
	for _, n := range sizes {
		v := make([]byte, n)
		for i := range v {
			v[i] = byte('!' + rng.Intn('~'-'!'+1))
		}
		want = append(want, v)
		if _, err := db.Exec("INSERT INTO t(s, b) VALUES(?, ?)", string(v), v); err != nil {
			t.Fatal(err)
		}
	}

	rows, err := db.Query("SELECT s, b FROM t ORDER BY i")
	if err != nil {
		t.Fatal(err)
	}

	i := 0
	for ; rows.Next(); i++ {
		var s string
		var b []byte
		if err := rows.Scan(&s, &b); err != nil {
			t.Fatal(err)
		}

		if s != string(want[i]) || !bytes.Equal(b, want[i]) {
			t.Errorf("size %d: Scan got a different value", sizes[i])
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}

	rows.Close()
	if i != len(sizes) {
		t.Fatalf("Scan: %d rows, want %d", i, len(sizes))
	}

	ctx := context.Background()
	c, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}

	defer c.Close()

	if err := c.Raw(func(dc any) error {
		r, err := dc.(driver.QueryerContext).QueryContext(ctx, "SELECT s, b FROM t ORDER BY i", nil)
		if err != nil {
			return err
		}

		defer r.Close()

		dest := make([]driver.Value, 2)
		i := 0
		for ; ; i++ {
			if err := r.Next(dest); err != nil {
				if err == io.EOF {
					break
				}

				return err
			}

			s, _ := dest[0].(string)
			b, _ := dest[1].([]byte)
			if s != string(want[i]) || !bytes.Equal(b, want[i]) {
				t.Errorf("size %d: Next got a different value", sizes[i])
			}
			if cap(b) != len(b) {
				t.Errorf("size %d: Next got a BLOB with cap %d, len %d", sizes[i], cap(b), len(b))
			}
		}
		if i != len(sizes) {
			t.Errorf("Next: %d rows, want %d", i, len(sizes))
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
