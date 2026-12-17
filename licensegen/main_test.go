// Copyright 2026 The Sqlite Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

//go:build none
// +build none

package main

import (
	"reflect"
	"strings"
	"testing"
)

// Seven targets of three operating systems, sorted as targets() returns them.
var testTargets = []string{
	"darwin/amd64", "darwin/arm64",
	"linux/386", "linux/amd64", "linux/riscv64",
	"windows/386", "windows/amd64",
}

func set(s ...string) map[string]bool {
	r := map[string]bool{}
	for _, v := range s {
		r[v] = true
	}
	return r
}

// TestUsage runs the classification over targets that disagree. The first
// target links less than a later one, so a rule that asked one target only,
// the first or the host, files "onlyLast" and "notOnDarwin" wrongly.
func TestUsage(t *testing.T) {
	linked := map[string][]string{
		"everywhere":      testTargets,
		"notOnDarwin":     {"linux/386", "linux/amd64", "linux/riscv64", "windows/386", "windows/amd64"},
		"onlyLast":        {"windows/amd64"},
		"linkedAndTested": {"linux/riscv64"},
	}
	tests := map[string][]string{
		"testOnly":        {"linux/386"},
		"testOnlyOnLast":  {"windows/amd64"},
		"linkedAndTested": testTargets,
	}
	type query struct {
		target string
		test   bool
	}
	asked := map[query]int{}
	list := func(target string, test bool) map[string]bool {
		asked[query{target, test}]++
		r := map[string]bool{}
		for m, ts := range linked {
			if set(ts...)[target] {
				r[m] = true // a test binary links what the program does
			}
		}
		if test {
			for m, ts := range tests {
				if set(ts...)[target] {
					r[m] = true
				}
			}
		}
		return r
	}

	linkedOn, tested := usage(testTargets, list)
	for _, target := range testTargets {
		for _, test := range []bool{false, true} {
			if g := asked[query{target, test}]; g != 1 {
				t.Errorf("%s, tests %v: asked %d times, want once", target, test, g)
			}
		}
	}
	if g, e := len(asked), 2*len(testTargets); g != e {
		t.Errorf("%d different questions, want %d", g, e)
	}

	for _, v := range []struct {
		module string
		sec    sectionID
		phrase string
	}{
		{"everywhere", secLinked, ""},
		{"notOnDarwin", secLinked, "on every target but darwin"},
		{"onlyLast", secLinked, "only on windows/amd64"},
		{"linkedAndTested", secLinked, "only on linux/riscv64"},
		{"testOnly", secTest, ""},
		{"testOnlyOnLast", secTest, ""},
		{"nowhere", secGraph, ""},
	} {
		sec := sectionOf(linkedOn[v.module], tested[v.module])
		if sec != v.sec {
			t.Errorf("%s: section %d, want %d", v.module, sec, v.sec)
		}

		if sec != secLinked {
			continue
		}

		if g := linkedPhrase(linkedOn[v.module], testTargets); g != v.phrase {
			t.Errorf("%s: %q, want %q", v.module, g, v.phrase)
		}
	}
	if g, e := linkedOn["notOnDarwin"], set("linux/386", "linux/amd64", "linux/riscv64", "windows/386", "windows/amd64"); !reflect.DeepEqual(g, e) {
		t.Errorf("notOnDarwin is linked on %v, want %v", g, e)
	}
}

func TestLinkedPhrase(t *testing.T) {
	for _, v := range []struct {
		on   []string
		want string
	}{
		{testTargets, ""},
		{[]string{"darwin/amd64", "darwin/arm64", "windows/386", "windows/amd64"}, "on every target but linux"},
		{[]string{"darwin/amd64", "darwin/arm64", "linux/386", "linux/amd64", "windows/386", "windows/amd64"}, "on every target but linux/riscv64"},
		{[]string{"darwin/amd64", "darwin/arm64", "linux/386", "windows/386", "windows/amd64"}, "on every target but linux/amd64 and linux/riscv64"},
		{[]string{"darwin/amd64", "darwin/arm64"}, "only on darwin"},
		{[]string{"windows/386"}, "only on windows/386"},
		{[]string{"darwin/amd64", "linux/386", "windows/386"}, "only on darwin/amd64, linux/386 and windows/386"},
		// Two things to name either way: say where it is.
		{[]string{"darwin/amd64", "darwin/arm64", "linux/386", "linux/amd64", "linux/riscv64", "windows/386"}, "on every target but windows/amd64"},
		{[]string{"linux/386", "linux/amd64", "linux/riscv64", "windows/386"}, "only on linux and windows/386"},
	} {
		if g := linkedPhrase(set(v.on...), testTargets); g != v.want {
			t.Errorf("%v: %q, want %q", v.on, g, v.want)
		}
	}
}

func TestSectionOf(t *testing.T) {
	for _, v := range []struct {
		linkedOn map[string]bool
		tested   bool
		want     sectionID
	}{
		{set("linux/386"), false, secLinked},
		{set("linux/386"), true, secLinked},
		{nil, true, secTest},
		{set(), true, secTest},
		{nil, false, secGraph},
	} {
		if g := sectionOf(v.linkedOn, v.tested); g != v.want {
			t.Errorf("%v %v: section %d, want %d", v.linkedOn, v.tested, g, v.want)
		}
	}
}

func TestEnumerate(t *testing.T) {
	for _, v := range []struct {
		in   []string
		want string
	}{
		{nil, ""},
		{[]string{"a"}, "a"},
		{[]string{"a", "b"}, "a and b"},
		{[]string{"a", "b", "c"}, "a, b and c"},
	} {
		if g := enumerate(v.in); g != v.want {
			t.Errorf("%v: %q, want %q", v.in, g, v.want)
		}
	}
}

// TestNotes checks the notes of a module linked on some targets only and of an
// upstream reached through it, and that the SPDX comment carries them: the
// SPDX document has no other place for them.
func TestNotes(t *testing.T) {
	if g := moduleNote(""); g != "" {
		t.Errorf("module linked everywhere: %q, want no note", g)
	}

	if g := inheritedNote("example.com/owner", ""); g != "" {
		t.Errorf("upstream of a module linked everywhere: %q, want no note", g)
	}

	on := linkedPhrase(set("darwin/amd64", "darwin/arm64", "windows/386", "windows/amd64"), testTargets)
	m := &component{name: "example.com/owner", via: "`go.mod`", kind: "module", note: moduleNote(on)}
	if g, e := m.note, "Linked on every target but linux."; g != e {
		t.Errorf("module: %q, want %q", g, e)
	}

	if g, e := spdxComment(m), "Reached via go.mod. Linked on every target but linux."; g != e {
		t.Errorf("SPDX comment of the module: %q, want %q", g, e)
	}

	u := &component{name: "upstream", via: "example.com/owner", kind: "inherited", note: inheritedNote("example.com/owner", on)}
	if g, e := u.note, "Reached through `example.com/owner`, which is linked on every target but linux."; g != e {
		t.Errorf("upstream: %q, want %q", g, e)
	}

	if g, e := spdxComment(u), "Reached through example.com/owner, which is linked on every target but linux."; !strings.HasSuffix(g, e) {
		t.Errorf("SPDX comment of the upstream: %q, want it to end with %q", g, e)
	}

	plain := &component{name: "example.com/plain", via: "`go.mod`", kind: "module"}
	if g, e := spdxComment(plain), "Reached via go.mod."; g != e {
		t.Errorf("SPDX comment of a module linked everywhere: %q, want %q", g, e)
	}
}
