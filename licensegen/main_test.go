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
	if g := staleProse(); !strings.Contains(g, mplModule+" (BSD-3-Clause) is no longer under MPL-2.0") {
		t.Errorf("the module the prose names for MPL-2.0 is not under it: %q", g)
	}
}

// TestStaleProseCopyleft checks the guard of "MPL-2.0, the only
// copyleft-adjacent license of any component": a license spdxOf does not
// recognize may be copyleft, in any section, and so may what an unread
// attribution reference points at.
func TestStaleProseCopyleft(t *testing.T) {
	save, saveRepo := sections, repoComps
	defer func() { sections, repoComps = save, saveRepo }()
	repoComps = nil

	lic := func(spdx, text string) []*licFile {
		return []*licFile{{text: text, grp: &licGroup{spdx: spdx}}}
	}
	lru := &component{name: mplModule, files: append(lic("MPL-2.0", ""), lic("BSD-3-Clause", "")...)}
	cc := &component{name: "modernc.org/cc/v4", files: lic("BSD-3-Clause", "")}
	ccgo := &component{name: "modernc.org/ccgo/v4", files: lic("BSD-3-Clause", "")}
	graph := func(more ...*component) []*component { return append([]*component{lru, cc, ccgo}, more...) }
	const only = "the only copyleft-adjacent license of any component"

	unknown := &component{name: "example.com/gpl", files: lic("see text", "GNU GENERAL PUBLIC LICENSE")}
	for _, sec := range []sectionID{secLinked, secTest, secGraph} {
		sections = [numModSections][]*component{secGraph: graph()}
		sections[sec] = append(sections[sec], unknown)
		if g := staleProse(); !strings.Contains(g, `example.com/gpl has a license text labeled "see text"`) || !strings.Contains(g, only) {
			t.Errorf("an unrecognized license in %q: %q", sectionTitle[sec], g)
		}
	}

	up := &component{name: "upstream", kind: "inherited", inh: &inheritEntry{name: "upstream", spdx: "see text"}}
	sections = [numModSections][]*component{secLinked: {up}, secGraph: graph()}
	if g := staleProse(); !strings.Contains(g, `upstream has a license text labeled "see text"`) {
		t.Errorf("an unrecognized license of an upstream: %q", g)
	}

	sections = [numModSections][]*component{secGraph: graph()}
	repoComps = []*component{{name: "test suite", kind: "repo", files: lic("see text", "")}}
	if g := staleProse(); !strings.Contains(g, `test suite has a license text labeled "see text"`) {
		t.Errorf("an unrecognized license of repository material: %q", g)
	}

	// An attribution reference passes when someone has read its target.
	repoComps = nil
	const logo = "https://commons.wikimedia.org/wiki/File:Memory_infra_logo.png"
	memory := &component{name: "modernc.org/memory", files: append(lic("BSD-3-Clause", ""), lic("attribution reference", logo+"\n")...)}
	sections = [numModSections][]*component{secLinked: {memory}, secGraph: graph()}
	if g := staleProse(); g != "" {
		t.Errorf("a checked attribution reference: %q, want nothing", g)
	}

	other := &component{name: "example.com/logo", files: lic("attribution reference", "https://example.com/logo.png")}
	sections = [numModSections][]*component{secLinked: {memory, other}, secGraph: graph()}
	if g := staleProse(); !strings.Contains(g, "example.com/logo points at https://example.com/logo.png") || !strings.Contains(g, "checkedReferences") {
		t.Errorf("an unread attribution reference: %q", g)
	}

	// Every label spdxOf gives a license that is not copyleft passes.
	var all []*licFile
	for _, v := range notCopyleft {
		all = append(all, lic(v, "")...)
	}
	sections = [numModSections][]*component{secLinked: {{name: "example.com/all", files: all}}, secGraph: graph()}
	if g := staleProse(); g != "" {
		t.Errorf("licenses that are not copyleft: %q, want nothing", g)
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
