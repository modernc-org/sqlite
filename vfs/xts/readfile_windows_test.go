// Copyright 2026 The Sqlite Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package xts

import (
	"os"
	"strings"
	"syscall"
	"unsafe"
)

// readFile reads a file of a database for a test, also while SQLite has it
// open. SQLite keeps the locks of a wal-index as byte-range locks on the
// "-shm" file, and on Windows such a lock fails a read of those bytes through
// another handle. It does not apply to a mapped view of the file, which is
// how SQLite reads it too, so that file is read through a read-only mapping.
func readFile(path string) ([]byte, error) {
	if !strings.HasSuffix(path, "-shm") {
		return os.ReadFile(path)
	}

	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}

	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}

	// A file of no length cannot be mapped.
	size := fi.Size()
	if size == 0 {
		return []byte{}, nil
	}

	// The mapping is of exactly the size just seen: if the file is shorter
	// by now, the call fails, and nothing is read past its end.
	m, err := syscall.CreateFileMapping(syscall.Handle(f.Fd()), nil, syscall.PAGE_READONLY, uint32(uint64(size)>>32), uint32(size), nil)
	if err != nil {
		return nil, &os.PathError{Op: "CreateFileMapping", Path: path, Err: err}
	}

	defer syscall.CloseHandle(m)
	addr, err := syscall.MapViewOfFile(m, syscall.FILE_MAP_READ, 0, 0, uintptr(size))
	if err != nil {
		return nil, &os.PathError{Op: "MapViewOfFile", Path: path, Err: err}
	}

	defer syscall.UnmapViewOfFile(addr)
	b := make([]byte, size)
	copy(b, unsafe.Slice((*byte)(unsafe.Pointer(addr)), size))
	return b, nil
}
