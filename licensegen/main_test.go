// Copyright 2026 The Sqlite Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

//go:build none
// +build none

package main

import (
	"bytes"
	"log"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strconv"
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

const (
	testVec = "modernc.org/sqlite/vec"
	testVFS = "modernc.org/sqlite/vfs"
)

// TestUsage runs the classification over targets that disagree. The first
// target links less than a later one, so a rule that asked one target only,
// the first or the host, files "onlyLast" and "notOnDarwin" wrongly. Some
// modules are linked only by a package of this module a program can import.
func TestUsage(t *testing.T) {
	root := map[string][]string{
		"everywhere":      testTargets,
		"notOnDarwin":     {"linux/386", "linux/amd64", "linux/riscv64", "windows/386", "windows/amd64"},
		"onlyLast":        {"windows/amd64"},
		"linkedAndTested": {"linux/riscv64"},
		"rootAndVec":      {"darwin/amd64", "darwin/arm64", "windows/386", "windows/amd64"},
	}
	with := map[string]map[string][]string{
		testVec: {
			"everywhere": testTargets, // what the driver links too is not the package's doing
			"vecOnly":    testTargets,
			"vecOnLinux": {"linux/386", "linux/amd64", "linux/riscv64"},
			"rootAndVec": testTargets,
			"twoPkgs":    {"linux/386", "linux/amd64", "linux/riscv64"},
		},
		testVFS: {
			"twoPkgs": {"windows/386", "windows/amd64"},
		},
	}
	tests := map[string][]string{
		"testOnly":        {"linux/386"},
		"testOnlyOnLast":  {"windows/amd64"},
		"linkedAndTested": testTargets,
	}
	asked := map[string]int{}
	use := func(target string) targetUse {
		asked[target]++
		u := targetUse{map[string]bool{}, map[string]map[string]bool{}, map[string]bool{}}
		for m, ts := range root {
			if set(ts...)[target] {
				u.root[m] = true
				u.tested[m] = true // a test binary links what the program does
			}
		}
		for pkg, mods := range with {
			u.with[pkg] = map[string]bool{}
			for m, ts := range mods {
				if set(ts...)[target] {
					u.with[pkg][m] = true
					u.tested[m] = true // ./... with -test covers the package
				}
			}
		}
		for m, ts := range tests {
			if set(ts...)[target] {
				u.tested[m] = true
			}
		}
		return u
	}

	links, tested := usage(testTargets, use)
	for _, target := range testTargets {
		if g := asked[target]; g != 1 {
			t.Errorf("%s: asked %d times, want once", target, g)
		}
	}
	if g, e := len(asked), len(testTargets); g != e {
		t.Errorf("%d targets asked, want %d", g, e)
	}

	for _, v := range []struct {
		module string
		sec    sectionID
		where  string
	}{
		{"everywhere", secLinked, ""},
		{"notOnDarwin", secLinked, "on every target but darwin"},
		{"onlyLast", secLinked, "only on windows/amd64"},
		{"linkedAndTested", secLinked, "only on linux/riscv64"},
		{"vecOnly", secLinked, "only when `modernc.org/sqlite/vec` is imported"},
		{"vecOnLinux", secLinked, "only when `modernc.org/sqlite/vec` is imported, and then only on linux"},
		{"rootAndVec", secLinked, "on every target but linux; on linux only when `modernc.org/sqlite/vec` is imported"},
		{"twoPkgs", secLinked, "on linux only when `modernc.org/sqlite/vec` is imported; on windows only when `modernc.org/sqlite/vfs` is imported"},
		{"testOnly", secTest, ""},
		{"testOnlyOnLast", secTest, ""},
		{"nowhere", secGraph, ""},
	} {
		sec := sectionOf(links[v.module], tested[v.module])
		if sec != v.sec {
			t.Errorf("%s: section %d, want %d", v.module, sec, v.sec)
		}

		if g := linkedWhere(links[v.module], testTargets); g != v.where {
			t.Errorf("%s:\ngot  %q\nwant %q", v.module, g, v.where)
		}
	}
	if g, e := links["notOnDarwin"].root, set("linux/386", "linux/amd64", "linux/riscv64", "windows/386", "windows/amd64"); !reflect.DeepEqual(g, e) {
		t.Errorf("notOnDarwin is linked on %v, want %v", g, e)
	}

	// Where the driver links a module the package adds nothing.
	if g := links["everywhere"].with; len(g) != 0 {
		t.Errorf("everywhere: packages %v, want none", g)
	}

	if g, e := links["rootAndVec"].with[testVec], set("linux/386", "linux/amd64", "linux/riscv64"); !reflect.DeepEqual(g, e) {
		t.Errorf("rootAndVec: vec adds %v, want %v", g, e)
	}
}

// TestLinkedWhere checks the wording when several packages link one module.
func TestLinkedWhere(t *testing.T) {
	for _, v := range []struct {
		l    *linkage
		want string
	}{
		{nil, ""},
		{&linkage{}, ""},
		{&linkage{root: set(testTargets...)}, ""},
		{&linkage{with: map[string]map[string]bool{testVec: set(testTargets...), testVFS: set(testTargets...)}},
			"only when `modernc.org/sqlite/vec` or `modernc.org/sqlite/vfs` is imported"},
		{&linkage{with: map[string]map[string]bool{testVec: set()}}, ""},
		{&linkage{root: set("darwin/amd64", "darwin/arm64")}, "only on darwin"},
		{&linkage{with: map[string]map[string]bool{testVec: set("darwin/amd64", "darwin/arm64")}},
			"only when `modernc.org/sqlite/vec` is imported, and then only on darwin"},
		{&linkage{with: map[string]map[string]bool{testVec: set("darwin/amd64", "darwin/arm64"), testVFS: set("windows/386", "windows/amd64")}},
			"on darwin only when `modernc.org/sqlite/vec` is imported; on windows only when `modernc.org/sqlite/vfs` is imported"},
		// Where two packages link the module on the same target, either is
		// enough there: the target is named once, with both.
		{&linkage{with: map[string]map[string]bool{testVFS: set(testTargets...), testVec: set("darwin/amd64", "darwin/arm64")}},
			"on darwin only when `modernc.org/sqlite/vec` or `modernc.org/sqlite/vfs` is imported; on every target but darwin only when `modernc.org/sqlite/vfs` is imported"},
		{&linkage{root: set("linux/386", "linux/amd64", "linux/riscv64"), with: map[string]map[string]bool{
			testVec: set("darwin/amd64", "darwin/arm64"),
			testVFS: set("darwin/amd64", "darwin/arm64", "windows/386", "windows/amd64")}},
			"on linux; on darwin only when `modernc.org/sqlite/vec` or `modernc.org/sqlite/vfs` is imported; on windows only when `modernc.org/sqlite/vfs` is imported"},
		{&linkage{root: set("darwin/amd64", "darwin/arm64"), with: map[string]map[string]bool{testVec: set("windows/386"), testVFS: set("windows/386")}},
			"on darwin; on windows/386 only when `modernc.org/sqlite/vec` or `modernc.org/sqlite/vfs` is imported"},
		{&linkage{root: set("darwin/amd64", "darwin/arm64", "windows/386", "windows/amd64"), with: map[string]map[string]bool{testVec: set("linux/386", "linux/amd64", "linux/riscv64")}},
			"on every target but linux; on linux only when `modernc.org/sqlite/vec` is imported"},
		// The clauses follow the targets, not the names of the packages.
		{&linkage{with: map[string]map[string]bool{testVFS: set("darwin/amd64", "darwin/arm64"), testVec: set("windows/386", "windows/amd64")}},
			"on darwin only when `modernc.org/sqlite/vfs` is imported; on windows only when `modernc.org/sqlite/vec` is imported"},
		// The same packages on targets that are not neighbors are one clause.
		{&linkage{with: map[string]map[string]bool{testVec: set("darwin/amd64", "darwin/arm64", "windows/386", "windows/amd64"), testVFS: set("linux/386", "linux/amd64", "linux/riscv64")}},
			"on every target but linux only when `modernc.org/sqlite/vec` is imported; on linux only when `modernc.org/sqlite/vfs` is imported"},
		// Two sets that overlap in part: three groups of targets.
		{&linkage{with: map[string]map[string]bool{
			testVec: set("darwin/amd64", "darwin/arm64", "linux/386", "linux/amd64", "linux/riscv64"),
			testVFS: set("linux/386", "linux/amd64", "linux/riscv64", "windows/386", "windows/amd64")}},
			"on darwin only when `modernc.org/sqlite/vec` is imported; on linux only when `modernc.org/sqlite/vec` or `modernc.org/sqlite/vfs` is imported; on windows only when `modernc.org/sqlite/vfs` is imported"},
		{&linkage{with: map[string]map[string]bool{testVec: set(testTargets...), testVFS: set(testTargets...), "modernc.org/sqlite/pcache": set(testTargets...)}},
			"only when `modernc.org/sqlite/pcache`, `modernc.org/sqlite/vec` or `modernc.org/sqlite/vfs` is imported"},
		// A package with no target next to one with some.
		{&linkage{with: map[string]map[string]bool{testVec: set(), testVFS: set("darwin/amd64", "darwin/arm64")}},
			"only when `modernc.org/sqlite/vfs` is imported, and then only on darwin"},
		// A target the driver links the module on is not a package's doing.
		{&linkage{root: set("darwin/amd64", "darwin/arm64"), with: map[string]map[string]bool{testVec: set("darwin/amd64", "windows/386")}},
			"on darwin; on windows/386 only when `modernc.org/sqlite/vec` is imported"},
	} {
		if g := linkedWhere(v.l, testTargets); g != v.want {
			t.Errorf("%+v:\ngot  %q\nwant %q", v.l, g, v.want)
		}
	}
}

// TestClosures reads listings in the form go list prints them. A command and
// an internal package are not packages a program imports; the standard
// library has no module; what a package of another module depends on counts
// for the package that imports it.
func TestClosures(t *testing.T) {
	const modules = "unsafe\t\n" +
		"modernc.org/libc\tmodernc.org/libc\n" +
		"modernc.org/libc/sys/types\tmodernc.org/libc\n" +
		"github.com/google/uuid\tgithub.com/google/uuid\n" +
		"example.com/onlyvec\texample.com/onlyvec\n" +
		"example.com/onlyvec/sub\texample.com/onlyvec\n" +
		"example.com/onlycmd\texample.com/onlycmd\n" +
		"example.com/onlyinternal\texample.com/onlyinternal\n" +
		"modernc.org/sqlite/lib\tmodernc.org/sqlite\n" +
		"modernc.org/sqlite\tmodernc.org/sqlite\n" +
		"modernc.org/sqlite/vec\tmodernc.org/sqlite\n" +
		"modernc.org/sqlite/internal/vendorstamp\tmodernc.org/sqlite\n" +
		"modernc.org/sqlite/examples/example1\tmodernc.org/sqlite\n"
	const pkgs = "modernc.org/sqlite\tsqlite\tunsafe modernc.org/libc modernc.org/libc/sys/types github.com/google/uuid modernc.org/sqlite/lib\n" +
		"modernc.org/sqlite/examples/example1\tmain\tunsafe modernc.org/sqlite example.com/onlycmd\n" +
		"modernc.org/sqlite/internal/vendorstamp\tvendorstamp\tunsafe example.com/onlyinternal\n" +
		"modernc.org/sqlite/lib\tsqlite3\tunsafe modernc.org/libc\n" +
		"modernc.org/sqlite/vec\tvec\tunsafe modernc.org/libc modernc.org/sqlite/lib example.com/onlyvec example.com/onlyvec/sub\n"
	root, with := closures("modernc.org/sqlite", modules, pkgs)
	if g, e := root, set("modernc.org/libc", "github.com/google/uuid"); !reflect.DeepEqual(g, e) {
		t.Errorf("root links %v, want %v", g, e)
	}

	e := map[string]map[string]bool{
		"modernc.org/sqlite/lib": set("modernc.org/libc"),
		"modernc.org/sqlite/vec": set("modernc.org/libc", "example.com/onlyvec"),
	}
	if !reflect.DeepEqual(with, e) {
		t.Errorf("packages link %v, want %v", with, e)
	}
}

// TestStaleProse checks the guard of the sentences that name modules.
func TestStaleProse(t *testing.T) {
	save, saveRepo := sections, repoComps
	defer func() { sections, repoComps = save, saveRepo }()
	repoComps = nil

	lic := func(spdx string) []*licFile { return []*licFile{{grp: &licGroup{spdx: spdx}}} }
	lru := &component{name: "github.com/hashicorp/golang-lru/v2", files: lic("MPL-2.0")}
	cc := &component{name: "modernc.org/cc/v4", files: lic("BSD-3-Clause")}
	ccgo := &component{name: "modernc.org/ccgo/v4", files: lic("BSD-3-Clause")}
	plain := &component{name: "example.com/plain", files: lic("MIT")}
	mpl := &component{name: "example.com/other", files: lic("MPL-2.0")}

	sections = [numModSections][]*component{secLinked: {plain}, secGraph: {lru, cc, ccgo, mpl}}
	if g := staleProse(); g != "" {
		t.Errorf("the tree as the prose describes it: %q, want nothing", g)
	}

	// Each rule is tried with a component that the other rule lets through.
	sections = [numModSections][]*component{secLinked: {plain, cc}, secGraph: {lru}}
	if g := staleProse(); !strings.Contains(g, "modernc.org/cc/v4 is now in") || !strings.Contains(g, "compiled into nothing") || !strings.Contains(g, "take it out of notCompiled") {
		t.Errorf("a module the prose calls not compiled is linked: %q", g)
	}

	sections = [numModSections][]*component{secTest: {mpl}, secGraph: {lru, cc, ccgo}}
	if g := staleProse(); !strings.Contains(g, "example.com/other (MPL-2.0) is now in") || !strings.Contains(g, "the license of no component outside section 3") {
		t.Errorf("an MPL component is in the tests: %q", g)
	}

	// A module the prose calls not compiled is as wrong in the tests as in a
	// program.
	sections = [numModSections][]*component{secLinked: {plain}, secTest: {cc}, secGraph: {lru}}
	if g := staleProse(); !strings.Contains(g, "modernc.org/cc/v4 is now in \"2. ") {
		t.Errorf("a module the prose calls not compiled is in the tests: %q", g)
	}

	// MPL next to another license of the same component, and MPL of an
	// upstream reached through a module.
	two := &component{name: "example.com/two", files: append(lic("MIT"), lic("MPL-2.0")...)}
	sections = [numModSections][]*component{secLinked: {plain, two}, secGraph: {lru, cc, ccgo}}
	if g := staleProse(); !strings.Contains(g, "example.com/two (MIT, MPL-2.0) is now in") {
		t.Errorf("a component with MPL among its licenses: %q", g)
	}

	up := &component{name: "upstream", kind: "inherited", inh: &inheritEntry{name: "upstream", spdx: "MPL-2.0"}}
	sections = [numModSections][]*component{secLinked: {plain, up}, secGraph: {lru, cc, ccgo}}
	if g := staleProse(); !strings.Contains(g, "upstream (MPL-2.0) is now in") {
		t.Errorf("an upstream under MPL reached through a linked module: %q", g)
	}

	// The components added after the modules count too: the transpiled C in
	// section 1 and the material of section 4.
	vendored := &component{name: "sqlite-vec", kind: "vendored", files: lic("Apache-2.0"), sec: secLinked}
	sections = [numModSections][]*component{secLinked: {plain, vendored}, secGraph: {lru, cc, ccgo}}
	if g := staleProse(); g != "" {
		t.Errorf("a vendored component under another license: %q, want nothing", g)
	}

	vendored.files = lic("MPL-2.0")
	if g := staleProse(); !strings.Contains(g, "sqlite-vec (MPL-2.0) is now in") {
		t.Errorf("a vendored component under MPL: %q", g)
	}

	suite := &component{name: "test suite", kind: "repo", files: lic("public domain"), sec: secGraph}
	sections = [numModSections][]*component{secLinked: {plain}, secGraph: {lru, cc, ccgo}}
	repoComps = []*component{suite}
	if g := staleProse(); g != "" {
		t.Errorf("repository material under another license: %q, want nothing", g)
	}

	suite.files = lic("MPL-2.0")
	if g := staleProse(); !strings.Contains(g, "test suite (MPL-2.0) is material in the repository") {
		t.Errorf("repository material under MPL: %q", g)
	}

	// The modules the prose names in section 3 are there, and the one it
	// names for MPL-2.0 is under it.
	repoComps = nil
	sections = [numModSections][]*component{secLinked: {plain}, secGraph: {lru, cc}}
	if g := staleProse(); !strings.Contains(g, "modernc.org/ccgo/v4 is no longer in \"3. ") || !strings.Contains(g, "take it out of notCompiled") {
		t.Errorf("a module the prose names in section 3 is gone: %q", g)
	}

	bsdLRU := &component{name: mplModule, files: lic("BSD-3-Clause")}
	sections = [numModSections][]*component{secLinked: {plain}, secGraph: {bsdLRU, cc, ccgo}}
	if g := staleProse(); !strings.Contains(g, mplModule+" (BSD-3-Clause) is no longer under MPL-2.0") || !strings.Contains(g, "change mplModule and notCompiled") {
		t.Errorf("the module the prose names for MPL-2.0 is not under it: %q", g)
	}
}

// TestCopyleftProse checks the guard of the sentences on copyleft licenses:
// every text the generator reads, wherever it is, has been read by a person,
// and holds no copyleft or copyleft-adjacent license, but MPL-2.0 in a file of
// mplModule and any license in a file under testdata/, which the sentences
// name.
func TestCopyleftProse(t *testing.T) {
	save, saveRepo, saveInh, saveSkipped, saveReviewed := sections, repoComps, inherits, skipped, reviewed
	defer func() {
		sections, repoComps, inherits, skipped, reviewed = save, saveRepo, saveInh, saveSkipped, saveReviewed
	}()

	const (
		mit  = "MIT text"
		bsd  = "BSD text"
		mpl  = "MPL-2.0 text"
		gpl  = "GPL-2.0 text"
		lgpl = "LGPL-2.1 text"
		logo = "https://example.com/logo"
	)
	reviewed = map[string][]string{
		digest(mit):          {"MIT"},
		digest(bsd):          {"BSD-3-Clause"},
		digest(mpl):          {"MPL-2.0"},
		digest(gpl):          {"GPL-2.0"},
		digest(lgpl):         {"LGPL-2.1"},
		digest(logo):         {"CC-BY-2.5"},
		digest("all"):        notCopyleft,
		digest("MPL-1.1"):    {"MPL-1.1"},
		digest("blank line"): {},

		// Lines of several licenses, a copyleft one in each place.
		digest("GPL-2.0 first"):   {"GPL-2.0", "MIT", "BSD-3-Clause"},
		digest("GPL-2.0 between"): {"MIT", "GPL-2.0", "BSD-3-Clause"},
		digest("GPL-2.0 last"):    {"MIT", "BSD-3-Clause", "GPL-2.0"},
		digest("MPL-2.0 last"):    {"MIT", "MPL-2.0"},
		digest("three"):           {"MIT", "BSD-3-Clause", "public domain"},
		digest("vectors"):         {"MIT", "GPL-2.0", "LGPL-2.1"},

		// A file that holds no license, and a line that says both.
		digest("readme"):             {noLicense},
		digest("no license and MIT"): {noLicense, "MIT"},
	}
	file := func(label, spdx, text string) *licFile {
		return &licFile{label: label, text: text, grp: &licGroup{spdx: spdx}}
	}
	lru := &component{name: mplModule, files: []*licFile{file("LICENSE", "MPL-2.0", mpl), file("simplelru/LICENSE_list", "BSD-3-Clause", bsd)}}
	plain := &component{name: "example.com/plain", files: []*licFile{file("LICENSE", "MIT", mit)}}
	reset := func(more ...*component) {
		sections = [numModSections][]*component{secLinked: append([]*component{plain}, more...), secGraph: {lru}}
		repoComps, inherits, skipped = nil, nil, nil
	}
	want := func(what string, subs ...string) {
		t.Helper()
		g := copyleftProse()
		for _, s := range subs {
			if !strings.Contains(g, s) {
				t.Errorf("%s: %q, want %q in it", what, g, s)
			}
		}
	}

	reset()
	if g := copyleftProse(); g != "" {
		t.Errorf("every text read and allowed: %q, want nothing", g)
	}

	// Every text nobody has read is reported, at once: a second file of a
	// component, repository material, a notice file of a module, whole, and
	// a file scan skips. The same text in two places is reported once.
	reset(&component{name: "example.com/two", files: []*licFile{file("LICENSE", "MIT", mit), file("COPYING", "MIT", mit+"\nand the GPL")}})
	sections[secTest] = []*component{{name: "example.com/again", files: []*licFile{file("LICENSE", "MIT", mit+"\nand the GPL")}}}
	repoComps = []*component{{name: "test suite", files: []*licFile{file("", "public domain", "unread")}}}
	inherits = []*inherited{{owner: "example.com/up", label: "NOTICE", body: "no heading at all"}}
	skipped = []*skippedFile{{owner: "example.com/plain", path: "testdata/x/COPYING", text: "test vectors", testdata: true}}
	want("unread texts",
		"4 license texts are not in reviewed",
		"\t\""+digest(mit+"\nand the GPL")+"\": {}, // example.com/two `COPYING`, example.com/again `LICENSE`\n",
		"\t\""+digest("unread")+"\": {}, // test suite\n",
		"\t\""+digest("no heading at all")+"\": {}, // example.com/up `NOTICE`\n",
		"\t\""+digest("test vectors")+"\": {}, // example.com/plain `testdata/x/COPYING`\n",
		"or {\"no license\"} for a file the documents do not list that holds none",
		"copyleftProse in main.go")

	// A component without a license file.
	reset(&component{name: "example.com/bare"})
	want("no license file", "example.com/bare has no license file", "\"none found\"", "copyleftProse in main.go")

	// A copyleft license, in the second file of a component, in any section
	// and in repository material, whatever its label says. The message says
	// what clears the stop.
	gplToo := &component{name: "example.com/gpl", files: []*licFile{file("LICENSE", "MIT", mit), file("COPYING", "MIT", gpl)}}
	for _, sec := range []sectionID{secLinked, secTest, secGraph} {
		reset()
		sections[sec] = append(sections[sec], gplToo)
		want(sectionTitle[sec], "example.com/gpl `COPYING` holds GPL-2.0, as reviewed.go records", "add it to notCopyleft", "copyleftProse in main.go")
	}

	reset()
	repoComps = []*component{{name: "test suite", files: []*licFile{file("", "see text", lgpl)}}}
	want("repository material", "test suite holds LGPL-2.1")

	// A notice file holding one.
	reset()
	inherits = []*inherited{{owner: "example.com/up", label: "NOTICE", body: lgpl, entries: []*inheritEntry{{spdx: "see text"}}}}
	want("a notice file", "example.com/up `NOTICE` holds LGPL-2.1")

	// MPL-2.0 is allowed in a file of mplModule only, and MPL-1.1 nowhere,
	// though spdxOf labels it MPL-2.0.
	reset(&component{name: "example.com/mpl", files: []*licFile{file("LICENSE", "MPL-2.0", mpl)}})
	want("MPL-2.0 of another component", "example.com/mpl `LICENSE` holds MPL-2.0", mplModule+" is the only component under it", "and mplModule")

	reset()
	lru.files[0].text = "MPL-1.1"
	want("MPL-1.1 labeled MPL-2.0", mplModule+" `LICENSE` holds MPL-1.1")
	lru.files[0].text = mpl

	// A skipped file holding a copyleft license is allowed under testdata/,
	// and the sentence names it; anywhere else it is not.
	reset()
	skipped = []*skippedFile{
		{owner: "example.com/plain", path: "testdata/BSD", text: bsd, testdata: true},
		{owner: "example.com/plain", path: "testdata/crlibm/COPYING", text: gpl, testdata: true},
		{owner: "example.com/z", path: "a/testdata/LICENSE", text: lgpl, testdata: true},
	}
	if g := copyleftProse(); g != "" {
		t.Errorf("copyleft under testdata/: %q, want nothing", g)
	}
	if g, w := otherLicenses(), "No license file of any other component is copyleft or copyleft-adjacent, except under `testdata/`, "+
		"which no build compiles and `go mod vendor` does not copy: there `example.com/plain` has GPL-2.0, in `testdata/crlibm/COPYING` "+
		"and `example.com/z` has LGPL-2.1, in `a/testdata/LICENSE`."; g != w {
		t.Errorf("the sentence on copyleft under testdata/:\ngot  %q\nwant %q", g, w)
	}

	skipped = append(skipped, &skippedFile{owner: "example.com/plain", path: "a/b/c/d/COPYING", text: gpl})
	want("copyleft deeper than scan reads", "example.com/plain `a/b/c/d/COPYING` holds GPL-2.0")

	reset()
	skipped = []*skippedFile{{owner: "example.com/plain", path: "testdata/BSD", text: bsd, testdata: true}}
	if g, w := otherLicenses(), "No license file of any other component is copyleft or copyleft-adjacent, under `testdata/` or elsewhere."; g != w {
		t.Errorf("the sentence with no copyleft under testdata/:\ngot  %q\nwant %q", g, w)
	}

	// The label the documents show has to be one of the licenses the reader
	// found, "see text" included, in a license file and for every entry of a
	// notice file. A line that names no license does not count as read.
	reset(&component{name: "example.com/label", files: []*licFile{file("LICENSE", "BSD-3-Clause", mit)}})
	want("a wrong label", "example.com/label `LICENSE` is labeled \"BSD-3-Clause\" in the documents, but reviewed.go records MIT", "teach spdxOf")

	reset(&component{name: "example.com/label", files: []*licFile{file("LICENSE", "see text", mit)}})
	want("see text", "is labeled \"see text\"")

	reset()
	inherits = []*inherited{{owner: "example.com/up", label: "NOTICE", body: mit, entries: []*inheritEntry{{spdx: "MIT"}, {spdx: "BSD-3-Clause"}}}}
	want("a wrong label of a notice entry", "example.com/up `NOTICE` is labeled \"BSD-3-Clause\"")

	reset(&component{name: "example.com/blank", files: []*licFile{file("LICENSE", "MIT", "blank line")}})
	want("a line with no license", "example.com/blank `LICENSE`: its line in reviewed.go names no license")

	// An attribution reference passes on what it points at, as recorded.
	reset(&component{name: "example.com/logo", files: []*licFile{file("LICENSE-LOGO", "attribution reference", logo)}})
	if g := copyleftProse(); g != "" {
		t.Errorf("a read attribution reference: %q, want nothing", g)
	}

	reset(&component{name: "example.com/logo", files: []*licFile{file("LICENSE-LOGO", "attribution reference", "https://example.com/other")}})
	want("an unread attribution reference", "1 license text is not in reviewed", "example.com/logo `LICENSE-LOGO`")

	// Every license of notCopyleft passes.
	reset(&component{name: "example.com/all", files: []*licFile{file("LICENSE", "MIT", "all")}})
	if g := copyleftProse(); g != "" {
		t.Errorf("licenses that are not copyleft: %q, want nothing", g)
	}

	// Every license a line records counts, wherever it stands: a copyleft
	// one first, between others or last stops the generator, and so does
	// MPL-2.0 after another license outside mplModule.
	for _, text := range []string{"GPL-2.0 first", "GPL-2.0 between", "GPL-2.0 last"} {
		reset(&component{name: "example.com/many", files: []*licFile{file("LICENSE", "MIT", text)}})
		want(text, "example.com/many `LICENSE` holds GPL-2.0")
	}
	reset(&component{name: "example.com/many", files: []*licFile{file("LICENSE", "MIT", "MPL-2.0 last")}})
	want("MPL-2.0 last", "example.com/many `LICENSE` holds MPL-2.0")

	// So does every label of a notice file: labels that are all among the
	// licenses recorded pass, in any order, and a label that is not stops the
	// generator first, between others or last.
	notice := func(labels ...string) {
		reset()
		n := &inherited{owner: "example.com/up", label: "NOTICE", body: "three"}
		for _, l := range labels {
			n.entries = append(n.entries, &inheritEntry{spdx: l})
		}
		inherits = []*inherited{n}
	}
	notice("public domain", "BSD-3-Clause", "MIT")
	if g := copyleftProse(); g != "" {
		t.Errorf("every label among the licenses recorded: %q, want nothing", g)
	}
	for _, labels := range [][]string{
		{"Apache-2.0", "MIT", "BSD-3-Clause"},
		{"MIT", "Apache-2.0", "public domain"},
		{"MIT", "BSD-3-Clause", "Apache-2.0"},
	} {
		notice(labels...)
		want(strings.Join(labels, ", "), "example.com/up `NOTICE` is labeled \"Apache-2.0\"")
	}

	// Under testdata/ the sentence names every copyleft license of a line,
	// and no other.
	reset()
	skipped = []*skippedFile{{owner: "example.com/plain", path: "testdata/vectors/COPYING", text: "vectors", testdata: true}}
	if g := copyleftProse(); g != "" {
		t.Errorf("several licenses under testdata/: %q, want nothing", g)
	}
	if g, w := otherLicenses(), "No license file of any other component is copyleft or copyleft-adjacent, except under `testdata/`, "+
		"which no build compiles and `go mod vendor` does not copy: there `example.com/plain` has GPL-2.0 and LGPL-2.1, in `testdata/vectors/COPYING`."; g != w {
		t.Errorf("the sentence on several licenses under testdata/:\ngot  %q\nwant %q", g, w)
	}

	// MPL-2.0 in a file of mplModule that scan skips outside testdata/
	// passes, and the sentence, which names files under testdata/ only,
	// leaves it out.
	const none = "No license file of any other component is copyleft or copyleft-adjacent, under `testdata/` or elsewhere."
	reset()
	skipped = []*skippedFile{{owner: mplModule, path: "a/b/c/d/LICENSE", text: mpl}}
	if g := copyleftProse(); g != "" {
		t.Errorf("MPL-2.0 in a skipped file of %s: %q, want nothing", mplModule, g)
	}
	if g := otherLicenses(); g != none {
		t.Errorf("the sentence with MPL-2.0 skipped outside testdata/:\ngot  %q\nwant %q", g, none)
	}

	// A file scan skips may hold no license, recorded as noLicense alone, and
	// the sentence leaves it out, under testdata/ too. A text the documents
	// list has to hold one.
	reset()
	skipped = []*skippedFile{
		{owner: "example.com/plain", path: "LICENSES/README.md", text: "readme"},
		{owner: "example.com/plain", path: "testdata/copyright.c", text: "readme", testdata: true},
	}
	if g := copyleftProse(); g != "" {
		t.Errorf("skipped files that hold no license: %q, want nothing", g)
	}
	if g := otherLicenses(); g != none {
		t.Errorf("the sentence with a file that holds no license under testdata/:\ngot  %q\nwant %q", g, none)
	}

	reset(&component{name: "example.com/readme", files: []*licFile{file("LICENSE", "MIT", "readme")}})
	want("no license in a license file", "example.com/readme `LICENSE`: reviewed.go records \"no license\"", "the documents list it as a license text")

	reset()
	inherits = []*inherited{{owner: "example.com/up", label: "NOTICE", body: "readme"}}
	want("no license in a notice file", "example.com/up `NOTICE`: reviewed.go records \"no license\"")

	reset()
	skipped = []*skippedFile{{owner: "example.com/plain", path: "COPYRIGHT", text: "no license and MIT"}}
	want("no license and a license", "example.com/plain `COPYRIGHT`: its line in reviewed.go records \"no license\" together with licenses")

	reset()
	skipped = []*skippedFile{{owner: "example.com/plain", path: "COPYRIGHT", text: "blank line"}}
	want("a skipped file with a blank line", "example.com/plain `COPYRIGHT`: its line in reviewed.go names no license", "or record \"no license\"")

	// A component with no license file scan reads, which keeps texts
	// licenseLike finds: the message names them, but those under testdata/
	// and those of other modules, and says to teach scan.
	reset(&component{name: "example.com/bare"})
	skipped = []*skippedFile{
		{owner: "example.com/bare", path: "COPYRIGHT", text: mit},
		{owner: "example.com/bare", path: "LICENSES/MIT.txt", text: mit},
		{owner: "example.com/bare", path: "testdata/COPYING", text: gpl, testdata: true},
		{owner: "example.com/plain", path: "GO-LICENSE", text: bsd},
	}
	want("no license file scan reads", "example.com/bare has no license file scan reads", "it keeps `COPYRIGHT` and `LICENSES/MIT.txt`, which licenseLike", "teach scan in main.go")
	if g := copyleftProse(); strings.Contains(g, "testdata/COPYING") || strings.Contains(g, "GO-LICENSE") {
		t.Errorf("no license file scan reads: %q names a file under testdata/ or of another module", g)
	}
}

// TestUnscanned builds a module directory holding license and notice texts
// where scan reads them, where it does not and under names it does not look
// for, and files that are no such texts, among them a Go file named for
// copyrights, as golang.org/x/tools has one.
func TestUnscanned(t *testing.T) {
	read := []string{"LICENSE", "COPYING.LIB", "NOTICE", "a/b/c/LICENSE.md"}
	want := []string{
		"COPYLEFT",
		"COPYRIGHT",
		"GO-LICENSE",
		"LICENSES/GPL-3.0-or-later.txt",
		"a/b/c/d/NOTICE",
		"debian/copyright",
		"docs/LEGAL.md",
		"sub/licenses/MIT.txt",
		"testdata/x/COPYING",
		"vendor/example.com/m/LICENSE",
	}
	other := []string{"AUTHORS", "PATENTS", "README.md", "tools/copyright/copyright.go", "tools/copyright/copyright_test.go", ".git/COPYING"}
	all := append(append(append([]string(nil), read...), want...), other...)

	// The file systems of macOS and Windows ignore case, so no two files or
	// directories of the fixture may differ in case only, such as a file
	// COPYRIGHT and a directory copyright.
	seen := map[string]string{}
	for _, v := range all {
		parts := strings.Split(v, "/")
		for i := range parts {
			p := strings.Join(parts[:i+1], "/")
			if q, ok := seen[strings.ToLower(p)]; ok && q != p {
				t.Fatalf("the fixture has %q and %q, which differ in case only", q, p)
			}

			seen[strings.ToLower(p)] = p
		}
	}

	dir := t.TempDir()
	for _, v := range all {
		path := filepath.Join(dir, filepath.FromSlash(v))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}

		if err := os.WriteFile(path, []byte(v), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	lic, not := scan(dir)
	var got []string
	for _, v := range append(lic, not...) {
		got = append(got, filepath.ToSlash(v))
	}
	sort.Strings(got)
	if w := slices.Sorted(slices.Values(read)); !reflect.DeepEqual(got, w) {
		t.Fatalf("scan reads %q, want %q", got, w)
	}

	got = nil
	for _, v := range unscanned(dir, lic, not) {
		got = append(got, filepath.ToSlash(v))
	}
	sort.Strings(got)
	if !reflect.DeepEqual(got, want) {
		t.Errorf("unscanned:\ngot  %q\nwant %q", got, want)
	}
}

// TestWriteOrCheck checks the exit status -check gives, which the
// generated-docs job of .gitlab-ci.yml branches on: 0 when every document is
// as generated, exitStale when one differs or is missing, and that writing
// makes them all as generated.
func TestWriteOrCheck(t *testing.T) {
	var msg bytes.Buffer
	log.SetOutput(&msg)
	defer log.SetOutput(os.Stderr)

	dir := t.TempDir()
	outs := []output{{"a.md", "a\n"}, {"b.json", "{}\n"}}
	same := func() {
		t.Helper()
		for _, o := range outs {
			b, err := os.ReadFile(filepath.Join(dir, o.name))
			if err != nil || string(b) != o.content {
				t.Fatalf("%s: %q, %v, want %q", o.name, b, err, o.content)
			}
		}
	}
	check := func(what string, want int, msgs ...string) {
		t.Helper()
		msg.Reset()
		if g := writeOrCheck(dir, outs, true); g != want {
			t.Errorf("%s: status %d, want %d", what, g, want)
		}
		for _, s := range msgs {
			if !strings.Contains(msg.String(), s) {
				t.Errorf("%s: %q, want %q in it", what, msg.String(), s)
			}
		}
	}

	check("nothing written yet", exitStale, "a.md", "b.json", "run `make sbom`")
	if g := writeOrCheck(dir, outs, false); g != 0 {
		t.Fatalf("writing: status %d, want 0", g)
	}
	same()
	check("as written", 0)
	if msg.Len() != 0 {
		t.Errorf("as written: %q, want no message", msg.String())
	}

	if err := os.WriteFile(filepath.Join(dir, "b.json"), []byte("{}\nx"), 0o644); err != nil {
		t.Fatal(err)
	}
	check("a stale document", exitStale, "b.json is stale", "run `make sbom`")

	if err := os.Remove(filepath.Join(dir, "a.md")); err != nil {
		t.Fatal(err)
	}
	check("a missing document", exitStale, "a.md", "run `make sbom`")
	if _, err := os.Stat(filepath.Join(dir, "a.md")); err == nil {
		t.Error("-check wrote a.md")
	}

	if g := writeOrCheck(dir, outs, false); g != 0 {
		t.Fatalf("writing again: status %d, want 0", g)
	}
	same()
}

// TestCIStatus checks that the generated-docs job of .gitlab-ci.yml takes
// exitStale for a stale document and tells it from the status 1 of log.Fatal,
// which every other failure of -check exits with.
func TestCIStatus(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("..", ".gitlab-ci.yml"))
	if err != nil {
		t.Fatal(err)
	}

	if exitStale == 0 || exitStale == 1 {
		t.Fatalf("exitStale is %d, which is success or log.Fatal's status", exitStale)
	}

	// Git may check the file out with CRLF line ends, as on Windows with
	// core.autocrlf, and YAML reads them as LF.
	lf := strings.ReplaceAll(string(b), "\r\n", "\n")
	ciStatus(t, "LF", lf)
	ciStatus(t, "CRLF", strings.ReplaceAll(lf, "\n", "\r\n"))
}

// ciStatus checks the generated-docs job in the text of .gitlab-ci.yml, with
// the line ends what says.
func ciStatus(t *testing.T, what, s string) {
	t.Helper()
	s = strings.ReplaceAll(s, "\r\n", "\n")
	for _, re := range []string{
		`\./licgen -check \|\| status=\$\?\n`,
		`case \$status in\n`,
		`\n\s*0\)\n\s*;;\n`,
		`\n\s*` + strconv.Itoa(exitStale) + `\)\n(?:[^;]|;[^;])*The generated documents are stale(?:[^;]|;[^;])*exit 1\n\s*;;\n`,
		`\n\s*\*\)\n(?:[^;]|;[^;])*licgen stopped before comparing the documents(?:[^;]|;[^;])*exit 1\n\s*;;\n`,
	} {
		if !regexp.MustCompile(re).MatchString(s) {
			t.Errorf(".gitlab-ci.yml, %s: no match for %s", what, re)
		}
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
		l      *linkage
		tested bool
		want   sectionID
	}{
		{&linkage{root: set("linux/386")}, false, secLinked},
		{&linkage{root: set("linux/386")}, true, secLinked},
		{&linkage{with: map[string]map[string]bool{testVec: set("linux/386")}}, true, secLinked},
		{nil, true, secTest},
		{&linkage{}, true, secTest},
		{&linkage{with: map[string]map[string]bool{testVec: set()}}, true, secTest},
		{&linkage{with: map[string]map[string]bool{testVec: set()}}, false, secGraph},
		{nil, false, secGraph},
	} {
		if g := sectionOf(v.l, v.tested); g != v.want {
			t.Errorf("%+v %v: section %d, want %d", v.l, v.tested, g, v.want)
		}
	}
}

func TestAnyOf(t *testing.T) {
	for _, v := range []struct {
		in   []string
		want string
	}{
		{nil, ""},
		{[]string{"a"}, "a"},
		{[]string{"a", "b"}, "a or b"},
		{[]string{"a", "b", "c"}, "a, b or c"},
		{[]string{"a", "b", "c", "d"}, "a, b, c or d"},
	} {
		if g := anyOf(v.in); g != v.want {
			t.Errorf("%v: %q, want %q", v.in, g, v.want)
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

	// Only a package of this module links the owner: the upstream's note must
	// not speak of targets.
	only := linkedWhere(&linkage{with: map[string]map[string]bool{testVec: set(testTargets...)}}, testTargets)
	if g, e := moduleNote(only), "Linked only when `modernc.org/sqlite/vec` is imported."; g != e {
		t.Errorf("module of an optional package: %q, want %q", g, e)
	}

	if g, e := inheritedNote("example.com/owner", only), "Reached through `example.com/owner`, which is linked only when `modernc.org/sqlite/vec` is imported."; g != e {
		t.Errorf("upstream of a module of an optional package: %q, want %q", g, e)
	}

	plain := &component{name: "example.com/plain", via: "`go.mod`", kind: "module"}
	if g, e := spdxComment(plain), "Reached via go.mod."; g != e {
		t.Errorf("SPDX comment of a module linked everywhere: %q, want %q", g, e)
	}
}
