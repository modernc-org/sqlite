// Copyright 2026 The Sqlite Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package sqlite // import "modernc.org/sqlite"

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"runtime"
	"testing"
	"time"
)

// TestColdStart runs the tests of internal/coldstart, which need a process in
// which nothing has initialized SQLite yet. This test binary is not one: it
// imports modernc.org/sqlite/vec, or, built with -tags pcachepool, registers a
// page cache. The builders run only the tests of this package, so they reach
// internal/coldstart only through this test.
func TestColdStart(t *testing.T) {
	goTest(t, "./internal/coldstart", ".", "TestRegisterPageCache", "TestSeparatePageCaches")
}

// TestPageMemoryMutex runs the test of that name in pcache, which needs a
// process with a page cache registered. This test binary is one only when it is
// built with -tags pcachepool, and the builders do not do that.
func TestPageMemoryMutex(t *testing.T) {
	goTest(t, "./pcache", "^TestPageMemoryMutex$", "TestPageMemoryMutex")
}

// goTest runs the tests of pkg matching run with the go command, for the target
// this binary was built for, and checks that each of the tests named passed.
func goTest(t *testing.T, pkg, run string, tests ...string) {
	t.Helper()
	if testing.Short() {
		t.Skip("runs the go command")
	}
	goCmd, err := exec.LookPath("go")
	if err != nil {
		t.Skipf("no go command: %v", err)
	}

	ctx, cancel := context.WithTimeout(t.Context(), time.Hour)
	defer cancel()
	cmd := exec.CommandContext(ctx, goCmd, "test", "-count=1", "-vet=off", "-v", "-run", run, pkg)
	cmd.Env = append(os.Environ(), "GOOS="+runtime.GOOS, "GOARCH="+runtime.GOARCH)
	cmd.WaitDelay = 5 * time.Second
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("go test %s: %v\n%s", pkg, err, out)
	}

	// -count=1 rules out a cached result, but not a run that found no tests.
	for _, s := range tests {
		if s = "--- PASS: " + s + " "; !bytes.Contains(out, []byte(s)) {
			t.Fatalf("go test %s did not report %q:\n%s", pkg, s, out)
		}
	}
}
