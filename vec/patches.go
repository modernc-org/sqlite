//go:build linux || darwin || freebsd || illumos || netbsd || openbsd || windows

// Package vec bundles sqlite-vec, the vector search extension for SQLite, in
// the same CGo-free form as the rest of this module. The bundled version is
// v0.1.9; see https://github.com/asg017/sqlite-vec for the extension's own
// documentation.
//
// The package exports no API. Import it for its side effect, which installs
// the extension with sqlite3_auto_extension so that every connection opened
// afterwards has it loaded:
//
//	import (
//		"database/sql"
//
//		_ "modernc.org/sqlite"
//		_ "modernc.org/sqlite/vec"
//	)
//
// The vec0 virtual table module and the vec_* SQL functions are then
// available:
//
//	CREATE VIRTUAL TABLE vec_examples USING vec0(embedding float[8])
//
// Importing this package rules out [modernc.org/sqlite.RegisterPageCache].
// sqlite3_auto_extension initializes SQLite, which then refuses the page
// cache configuration, and this package's init runs before any code in a
// package importing it.
//
// # Vector BLOB Encoding
//
// A vec0 float[N] column accepts vectors as JSON text or as a compact BLOB
// of IEEE 754 float32 values in the machine's native byte order (4 bytes
// per dimension). Passing a []byte BLOB avoids JSON encoding and parsing
// overhead and can be built with encoding/binary and math from the standard
// library:
//
//	func encodeFloat32(v []float32) []byte {
//		b := make([]byte, len(v)*4)
//		for i, x := range v {
//			binary.NativeEndian.PutUint32(b[i*4:], math.Float32bits(x))
//		}
//		return b
//	}
//
// # KNN Queries with JOIN
//
// For standalone KNN queries, sqlite-vec derives k from the query's LIMIT
// clause. When joining a vec0 table with another table, SQLite's query
// planner cannot push a top-level LIMIT down to the virtual table and the
// query fails with "A LIMIT or 'k = ?' constraint is required on vec0 knn
// queries.", so specify k explicitly with an AND v.k = ? predicate instead:
//
//	SELECT d.id, d.title, v.distance
//	FROM vec_examples v
//	JOIN documents d ON d.id = v.rowid
//	WHERE v.embedding MATCH ? AND v.k = ?
//	ORDER BY v.distance
//
// # License
//
// sqlite-vec is Copyright (c) 2024 Alex Garcia and is dual-licensed Apache-2.0
// OR MIT; it is used here under the MIT license. That is a different license
// from the rest of this module -- SQLite itself is public domain and this
// module's own code is BSD-3-Clause -- and the MIT notice must accompany
// redistribution of the sources in this package. It travels with them as
// LICENSE-SQLITE_VEC in the module root.
package vec

import (
	"modernc.org/libc"
	sqlite3 "modernc.org/sqlite/lib"
)

func init() {
	tls := libc.NewTLS()
	defer tls.Close()
	sqlite3.Xsqlite3_auto_extension(tls, __ccgo_fp(Xsqlite3_vec_init))
}
