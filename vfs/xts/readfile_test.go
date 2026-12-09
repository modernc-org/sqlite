// Copyright 2026 The Sqlite Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

//go:build !windows

package xts

import "os"

// readFile reads a file of a database for a test, also while SQLite has it
// open. See readfile_windows_test.go for why this is not os.ReadFile
// everywhere.
func readFile(path string) ([]byte, error) { return os.ReadFile(path) }
