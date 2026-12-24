// Copyright 2026 The Sqlite Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

//go:build none
// +build none

// Command licensegen regenerates LICENSE-3RD-PARTY.md from the module graph,
// from the third-party material vendored in this repository and from the
// notices the generated code carries, LICENSE-3RD-PARTY-NOTICES.md with the
// texts of those notices (headers.go), and the SBOM documents from the same
// inventory.
//
// Usage:
//
//	make licenses
//
// or, by hand:
//
//	cd licensegen && go build -tags none -o ../licgen .
//	./licgen [-C dir] [-o file] [-check]
//
// -check writes nothing and exits with status 3 if a file on disk is not what
// the current tree would produce. That is the form to wire into CI. Any other
// failure exits with status 1, among them checkProse refusing a sentence of the
// documents that no longer holds, which no regeneration can fix.
//
// The output is deterministic: it carries no timestamp and changes only when
// the tree's third-party content changes. It does not depend on the platform
// of the machine that runs the generator either: what is linked into a program
// is asked for every target of builder.json, not for the host.
//
// The file is named for the LICENSE prefix, not for looks: `go mod vendor`
// selects metadata files by case-sensitive prefix (cmd/go, matchMetadata), so a
// name like 3RD_PARTY_LICENSES.md would never reach a downstream vendor/ tree.
// modernc.org/libc names its own equivalent file the same way.
package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io/fs"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
)

const (
	defaultOut = "LICENSE-3RD-PARTY.md"
	noticeMark = "\x00notices\x00"
	maxDepth   = 3

	// exitStale is the exit status of -check when a document is stale.
	exitStale = 3

	// otherLicensesMark stands in the intro of section 3 for the sentence
	// otherLicenses writes.
	otherLicensesMark = "\x00other licenses\x00"
)

var (
	oC     = flag.String("C", ".", "directory of the modernc.org/sqlite checkout")
	oOut   = flag.String("o", defaultOut, "license document, relative to -C")
	oMD    = flag.String("sbom-md", "SBOM.md", "SBOM overview document, relative to -C")
	oCDX   = flag.String("sbom-cdx", "sbom.cdx.json", "CycloneDX SBOM, relative to -C")
	oSPDX  = flag.String("sbom-spdx", "sbom.spdx.json", "SPDX SBOM, relative to -C")
	oNotes = flag.String("notices", noticesFile, "texts of the notices in the generated code, relative to -C")
	oCheck = flag.Bool("check", false, "do not write; exit with status 3 if a file is stale")

	root string

	licNameRE    = regexp.MustCompile(`(?i)^(licen[cs]e|copying)`)
	noticeNameRE = regexp.MustCompile(`(?i)^(licen[cs]e-3rd-party|notice|third[-_ ]?party)`)
	anyLicNameRE = regexp.MustCompile(`(?i)(licen[cs]e|copying|copyleft|copyright|legal|notice|third[-_ ]?party)`)
	licDirRE     = regexp.MustCompile(`(?i)^licen[cs]es$`)
	headingRE    = regexp.MustCompile(`^#{1,6}\s`)
	skipDirs     = map[string]bool{".git": true, "testdata": true, "vendor": true, "node_modules": true, "internal": false}
)

// ----------------------------------------------------------------- data model

type sectionID int

const (
	secLinked sectionID = iota
	secTest
	secGraph
	numModSections
)

var sectionTitle = [numModSections]string{
	secLinked: "1. Components linked into your program",
	secTest:   "2. Components used only by the test suite",
	secGraph:  "3. Components in the module graph, not compiled into anything",
}

var sectionIntro = [numModSections]string{
	secLinked: "Everything below ends up in a binary that imports `modernc.org/sqlite` on at least " +
		"one of the targets the builders test. A component that is not linked on all of them, or only " +
		"when an optional package is imported, has a note under the table saying so. " +
		"This is the section that matters when you redistribute software built on this driver: of " +
		"the notices and license texts it points at, the ones you have to carry with you are those of " +
		"the components your target links.",
	secTest: "Compiled into this repository's own tests only. It is not part of the library and " +
		"does not reach a program that imports `modernc.org/sqlite`.",
	secGraph: "Reachable in the module graph -- `go list -m all` reports them, and the Go module " +
		"proxy will fetch them -- but no package of theirs is compiled into the library or into its " +
		"tests. They are listed for completeness, because tools that read `go.sum` or an SBOM " +
		"generated from the module graph will report them. Note in particular that MPL-2.0, the " +
		"license of `" + mplModule + "`, appears here and only here. " + otherLicensesMark +
		" Copyleft licenses named in comments of the Go sources are in section 5. " +
		"`modernc.org/ccgo` and `modernc.org/cc` are in this section because `modernc.org/libc` " +
		"requires them; they are separately the transpilers that produced the Go code in `lib/`, " +
		"`vec/` and `vfs/`, but none of that happens in a build of this repository: `lib/` is " +
		"transpiled in the sibling `libsqlite3` repository, `vec/` in `libsqlite_vec`, and `vfs/` by " +
		"`vfs/Makefile`.",
}

// A licFile is one license or notice file found in the tree.
type licFile struct {
	label   string // path as shown to the reader, e.g. "simplelru/LICENSE_list"
	text    string
	notices []string
	grp     *licGroup
}

// A licGroup is a set of licFiles sharing one license text, modulo the
// copyright notices, which are merged and rendered in place.
type licGroup struct {
	id      string
	spdx    string
	masked  string
	notices []string
	members []grpMember
}

// A grpMember is one component covered by a shared license text, together with
// the copyright notice that came with its own copy.
type grpMember struct {
	name    string
	notices []string
}

type component struct {
	name    string
	version string
	url     string
	via     string
	note    string
	sec     sectionID
	kind    string // module, vendored, inherited
	purl    string
	files   []*licFile
	inh     *inheritEntry
}

func (c *component) display() string {
	if c.url == "" {
		return c.name
	}

	return fmt.Sprintf("[%s](%s)", c.name, c.url)
}

// An inherited is a third-party notices document carried by a dependency, the
// transitive tail of the flattening.
type inherited struct {
	id      string
	owner   string // module path
	label   string // file name within the module
	body    string
	entries []*inheritEntry
}

// An inheritEntry is one upstream named by a dependency's notices document.
// These are the transitive tail: musl libc reaches this module this way, and
// nothing in the module graph names it.
type inheritEntry struct {
	name string
	url  string
	body string
	spdx string
	doc  *inherited
}

var urlLineRE = regexp.MustCompile(`(?m)^\s*\*\s+\*\*URL:\*\*\s+(\S+)`)

// parse splits a notices document into one entry per "##" heading and reads the
// license out of each, so the upstreams get real SPDX identifiers instead of a
// pointer at a wall of prose.
func (inh *inherited) parse() {
	var cur *inheritEntry
	var buf []string
	flush := func() {
		if cur == nil {
			return
		}

		cur.body = strings.Trim(strings.Join(buf, "\n"), "\n")
		cur.spdx = spdxOf(cur.body)
		if m := urlLineRE.FindStringSubmatch(cur.body); m != nil {
			cur.url = m[1]
		}
		inh.entries = append(inh.entries, cur)
		buf = nil
	}
	for _, line := range strings.Split(inh.body, "\n") {
		if strings.HasPrefix(line, "## ") {
			flush()
			cur = &inheritEntry{name: strings.TrimSpace(line[3:]), doc: inh}
			continue
		}

		buf = append(buf, line)
	}
	flush()
}

// A repoItem is third-party material living in this repository that is not a Go
// module dependency.
type repoItem struct {
	material string
	location string
	origin   string
	url      string
	file     *licFile
}

// A skippedFile is a license or notice file of a module, as licenseLike sees
// it, that scan does not read: one under testdata/, vendor/ or node_modules/,
// deeper than maxDepth, or named in a way scan does not look for, such as
// GO-LICENSE, COPYRIGHT or LICENSES/GPL-3.0-or-later.txt. The documents do not
// list it, but copyleftProse checks it like every text they do, and
// otherLicenses names it if it is copyleft and under testdata/.
type skippedFile struct {
	owner    string // module path
	path     string // relative to the module root, slash-separated
	text     string
	testdata bool // under a directory named testdata
}

var (
	sections  [numModSections][]*component
	inherits  []*inherited
	skipped   []*skippedFile
	repoItems []*repoItem
	repoComps []*component
	groups    []*licGroup
	byMasked  = map[string]*licGroup{}

	// allTargets is the GOOS/GOARCH pairs the components are classified for.
	allTargets []string

	// mainModule is the path of this module, which is the import path of the
	// driver, its root package.
	mainModule string
)

// --------------------------------------------------------------------- go(1)

func run(args ...string) string {
	cmd := exec.Command("go", args...)
	cmd.Dir = root
	cmd.Env = append(os.Environ(), "GOWORK=off")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	b, err := cmd.Output()
	if err != nil {
		log.Fatalf("go %s: %v\n%s", strings.Join(args, " "), err, stderr.String())
	}

	return string(b)
}

// runEnv is run with env added to the environment. What env sets wins over
// what the environment of the generator has, so its own GOOS and GOARCH do not
// reach a command that names a target.
func runEnv(env []string, args ...string) string {
	cmd := exec.Command("go", args...)
	cmd.Dir = root
	cmd.Env = append(append(os.Environ(), "GOWORK=off"), env...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	b, err := cmd.Output()
	if err != nil {
		log.Fatalf("%s go %s: %v\n%s", strings.Join(env, " "), strings.Join(args, " "), err, stderr.String())
	}

	return string(b)
}

// targets returns the GOOS/GOARCH pairs the builders test, the targets
// builder.json names in its "test" pattern.
func targets() []string {
	var cfg struct{ Test string }
	if err := json.Unmarshal([]byte(mustRead(filepath.Join(root, "builder.json"))), &cfg); err != nil {
		log.Fatalf("builder.json: %v", err)
	}

	re, err := regexp.Compile(cfg.Test)
	if err != nil {
		log.Fatalf("builder.json: test: %v", err)
	}

	var r []string
	for _, v := range strings.Fields(run("tool", "dist", "list")) {
		if re.MatchString(v) {
			r = append(r, v)
		}
	}
	if len(r) == 0 {
		log.Fatalf("builder.json: test: %q matches no target", cfg.Test)
	}

	sort.Strings(r)
	return r
}

type modJSON struct {
	Path    string
	Version string
	Dir     string
	Main    bool
}

func modules() (r []modJSON) {
	dec := json.NewDecoder(strings.NewReader(run("list", "-m", "-json", "all")))
	for {
		var m modJSON
		switch err := dec.Decode(&m); err {
		case nil:
			r = append(r, m)
		default:
			return r
		}
	}
}

// download fetches modules into the module cache and reports their
// directories. It deliberately runs in a scratch module: `go mod download` in
// the repository itself would add hashes for modules that no build of this
// module needs to go.sum, and go.sum here is load-bearing.
func download(mods []string) map[string]string {
	dir, err := os.MkdirTemp("", "licensegen")
	if err != nil {
		log.Fatal(err)
	}

	defer os.RemoveAll(dir)

	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module licensegen.invalid\n\ngo 1.21\n"), 0o644); err != nil {
		log.Fatal(err)
	}

	cmd := exec.Command("go", append([]string{"mod", "download", "-json"}, mods...)...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GOWORK=off")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	b, err := cmd.Output()
	if err != nil {
		// When a module cannot be fetched, go mod download -json exits 1 with
		// that module's error in its JSON object on stdout and nothing on
		// stderr. The exit status alone said nothing about which module or
		// why, so report every error the output carries.
		var msg strings.Builder
		dec := json.NewDecoder(bytes.NewReader(b))
		for {
			var m struct{ Path, Version, Error string }
			if dec.Decode(&m) != nil {
				break
			}

			if m.Error != "" {
				fmt.Fprintf(&msg, "\n\t%s@%s: %s", m.Path, m.Version, strings.TrimPrefix(m.Error, m.Path+"@"+m.Version+": "))
			}
		}
		if s := strings.TrimSpace(stderr.String()); s != "" {
			fmt.Fprintf(&msg, "\n%s", s)
		}
		if msg.Len() == 0 {
			fmt.Fprintf(&msg, "\n\t%s", strings.Join(mods, " "))
		}
		log.Fatalf("go mod download: %v%s", err, msg.String())
	}

	r := map[string]string{}
	dec := json.NewDecoder(bytes.NewReader(b))
	for {
		var m modJSON
		if err := dec.Decode(&m); err != nil {
			return r
		}

		r[m.Path+"@"+m.Version] = m.Dir
	}
}

func modSet(env []string, args ...string) map[string]bool {
	r := map[string]bool{}
	for _, v := range strings.Split(runEnv(env, args...), "\n") {
		if v = strings.TrimSpace(v); v != "" {
			r[v] = true
		}
	}
	return r
}

// A targetUse is what the builds for one target do with the modules.
type targetUse struct {
	root   map[string]bool            // linked into a program that imports the driver
	with   map[string]map[string]bool // by importable package of this module: linked into a program that imports it
	tested map[string]bool            // linked into the tests of this repository
}

// goListUse asks go list what the builds for target link.
func goListUse(target string) targetUse {
	goos, goarch, _ := strings.Cut(target, "/")
	// GOFLAGS is emptied: build tags in it change what a target links, and the
	// documents describe the default build.
	env := []string{"GOOS=" + goos, "GOARCH=" + goarch, "CGO_ENABLED=0", "GOFLAGS="}
	root, with := closures(mainModule,
		runEnv(env, "list", "-deps", "-f", "{{.ImportPath}}\t{{if .Module}}{{.Module.Path}}{{end}}", "./..."),
		runEnv(env, "list", "-f", "{{.ImportPath}}\t{{.Name}}\t{{join .Deps \" \"}}", "./..."))
	return targetUse{root, with, modSet(env, "list", "-deps", "-test", "-f", "{{if .Module}}{{.Module.Path}}{{end}}", "./...")}
}

// closures reads two listings of `go list ./...` for one target: modules, with
// -deps, a line "import path<TAB>module path" for every package of a build,
// and pkgs, a line "import path<TAB>package name<TAB>dependencies" for every
// package of this module. It returns the modules the root package of the
// module links, and for every other package of the module that a program can
// import, the modules that package links.
//
// A program can import a package that is not a command and has no element
// named internal in its path: lib, pcache, vec, vfs, vfs/xts and vtab today.
// A module that only one of them links is linked into a program all the same,
// when that package is imported.
//
// The pattern ./... does not match a directory named testdata or one whose
// name begins with "." or "_", so a package placed in one is not asked.
func closures(main, modules, pkgs string) (root map[string]bool, with map[string]map[string]bool) {
	modOf := map[string]string{}
	for _, line := range strings.Split(modules, "\n") {
		if f := strings.Split(line, "\t"); len(f) == 2 && f[1] != "" {
			modOf[f[0]] = f[1]
		}
	}
	root, with = map[string]bool{}, map[string]map[string]bool{}
	seenRoot := false
	for _, line := range strings.Split(pkgs, "\n") {
		f := strings.Split(line, "\t")
		if len(f) != 3 {
			continue
		}

		path, name := f[0], f[1]
		if name == "main" || slices.Contains(strings.Split(path, "/"), "internal") {
			continue
		}

		set := map[string]bool{}
		for _, dep := range strings.Fields(f[2]) {
			if m := modOf[dep]; m != "" && m != main {
				set[m] = true
			}
		}
		if path == main {
			root, seenRoot = set, true
			continue
		}

		with[path] = set
	}
	if !seenRoot {
		log.Fatalf("go list ./...: the root package %s is not in the listing", main)
	}

	return root, with
}

// A linkage says where a module is linked into a program.
type linkage struct {
	root map[string]bool            // the targets where importing the driver links it
	with map[string]map[string]bool // by importable package: the targets where only importing that package does
}

// linked reports whether some program links the module on some target.
func (l *linkage) linked() bool {
	if l == nil {
		return false
	}

	if len(l.root) != 0 {
		return true
	}

	for _, on := range l.with {
		if len(on) != 0 {
			return true
		}
	}
	return false
}

// usage asks use about every target and returns, for each module, where it is
// linked, and the modules some target compiles into this repository's tests.
//
// A program for one target does not link what a program for another does:
// modernc.org/libc imports different modules on linux than elsewhere. Asking
// for the host alone made the documents say what is true of that one platform,
// and made them differ with the machine that generated them.
func usage(targets []string, use func(target string) targetUse) (links map[string]*linkage, tested map[string]bool) {
	links = map[string]*linkage{}
	tested = map[string]bool{}
	get := func(m string) *linkage {
		if links[m] == nil {
			links[m] = &linkage{root: map[string]bool{}, with: map[string]map[string]bool{}}
		}
		return links[m]
	}
	for _, t := range targets {
		u := use(t)
		for m := range u.root {
			get(m).root[t] = true
		}
		for pkg, mods := range u.with {
			for m := range mods {
				if u.root[m] {
					continue
				}

				l := get(m)
				if l.with[pkg] == nil {
					l.with[pkg] = map[string]bool{}
				}
				l.with[pkg][t] = true
			}
		}
		for m := range u.tested {
			tested[m] = true
		}
	}
	return links, tested
}

// sectionOf files a module by what the targets do with it: linked into a
// program on at least one of them, by the driver or by a package of this
// module a program can import, else compiled into this repository's tests on
// at least one, else in the module graph only.
func sectionOf(l *linkage, tested bool) sectionID {
	switch {
	case l.linked():
		return secLinked
	case tested:
		return secTest
	}
	return secGraph
}

// linkedWhere says where a module is linked, for the notes: "" if importing
// the driver links it on every target, "on every target but linux" if on some,
// "only when `modernc.org/sqlite/vec` is imported" if only a package of this
// module does, and both joined when the package adds targets: "on every target
// but linux; on linux only when `modernc.org/sqlite/vec` is imported".
//
// On one target any of the packages that link the module there is enough, so
// a target is named once, with all of them: "on darwin only when `a` or `b`
// is imported; on every target but darwin only when `b` is imported".
func linkedWhere(l *linkage, all []string) string {
	if !l.linked() || len(l.root) == len(all) {
		return ""
	}

	// The targets where the driver alone does not link the module, grouped by
	// the packages that do, in the order of all.
	var keys []string
	regions := map[string][]string{}
	for _, t := range all {
		if l.root[t] {
			continue
		}

		var pkgs []string
		for pkg, on := range l.with {
			if on[t] {
				pkgs = append(pkgs, "`"+pkg+"`")
			}
		}
		if len(pkgs) == 0 {
			continue
		}

		sort.Strings(pkgs)
		k := anyOf(pkgs)
		if regions[k] == nil {
			keys = append(keys, k)
		}
		regions[k] = append(regions[k], t)
	}

	// One clause of several names its targets without "only": the others
	// name more.
	several := len(keys) > 1 || len(l.root) != 0 && len(keys) != 0
	var clauses []string
	if len(l.root) != 0 {
		p := linkedPhrase(l.root, all)
		if several {
			p = strings.TrimPrefix(p, "only ")
		}
		clauses = append(clauses, p)
	}
	for _, k := range keys {
		when := "only when " + k + " is imported"
		on := map[string]bool{}
		for _, t := range regions[k] {
			on[t] = true
		}
		switch {
		case several:
			clauses = append(clauses, strings.TrimPrefix(linkedPhrase(on, all), "only ")+" "+when)
		case len(on) == len(all):
			clauses = append(clauses, when)
		default:
			clauses = append(clauses, when+", and then "+linkedPhrase(on, all))
		}
	}
	return strings.Join(clauses, "; ")
}

// linkedPhrase says on which of the targets in all a module is linked, given
// the set on of those where it is: "on every target but linux", "only on
// windows/386 and windows/arm64". It returns "" for a module linked on all of
// them. Of the two ways to say it the one that names fewer things is used, and
// an operating system stands for all of its targets.
func linkedPhrase(on map[string]bool, all []string) string {
	var in, out []string
	for _, t := range all {
		if on[t] {
			in = append(in, t)
		} else {
			out = append(out, t)
		}
	}
	if len(out) == 0 {
		return ""
	}

	a, b := byOS(in, all), byOS(out, all)
	if len(a) <= len(b) {
		return "only on " + enumerate(a)
	}

	return "on every target but " + enumerate(b)
}

// byOS replaces, in a sorted list of targets, all the targets of an operating
// system by its name when the list has every one of them that all has.
func byOS(list, all []string) (r []string) {
	n := map[string]int{}
	for _, t := range all {
		goos, _, _ := strings.Cut(t, "/")
		n[goos]++
	}
	have := map[string]int{}
	for _, t := range list {
		goos, _, _ := strings.Cut(t, "/")
		have[goos]++
	}
	seen := map[string]bool{}
	for _, t := range list {
		goos, _, _ := strings.Cut(t, "/")
		switch {
		case have[goos] != n[goos]:
			r = append(r, t)
		case !seen[goos]:
			seen[goos] = true
			r = append(r, goos)
		}
	}
	return r
}

// moduleNote is the note of a module that importing the driver does not link
// on every target, given the phrase of linkedWhere; "" for one it does.
func moduleNote(on string) string {
	if on == "" {
		return ""
	}

	return "Linked " + on + "."
}

// inheritedNote is the note of an upstream reached through the notices of the
// module owner, when importing the driver does not link that module on every
// target.
func inheritedNote(owner, on string) string {
	if on == "" {
		return ""
	}

	return "Reached through `" + owner + "`, which is linked " + on + "."
}

// anyOf joins alternatives as prose: "a", "a or b", "a, b or c".
func anyOf(s []string) string {
	if n := len(s); n > 2 {
		return strings.Join(s[:n-1], ", ") + " or " + s[n-1]
	}

	return strings.Join(s, " or ")
}

// enumerate joins a list as prose: "a", "a and b", "a, b and c".
func enumerate(s []string) string {
	switch len(s) {
	case 0:
		return ""
	case 1:
		return s[0]
	}
	return strings.Join(s[:len(s)-1], ", ") + " and " + s[len(s)-1]
}

// modDeps maps a module path to the module paths it requires directly. It is
// the module graph as the SBOM's dependency section reports it.
var modDeps = map[string][]string{}

// requirers maps a module path to the module paths requiring it directly.
func requirers() map[string][]string {
	r := map[string]map[string]bool{}
	d := map[string]map[string]bool{}
	for _, line := range strings.Split(run("mod", "graph"), "\n") {
		f := strings.Fields(line)
		if len(f) != 2 {
			continue
		}

		from, to := strip(f[0]), strip(f[1])
		if from == "go" || from == "toolchain" || to == "go" || to == "toolchain" {
			continue
		}

		if r[to] == nil {
			r[to] = map[string]bool{}
		}
		r[to][from] = true
		if d[from] == nil {
			d[from] = map[string]bool{}
		}
		d[from][to] = true
	}
	for from, tos := range d {
		var s []string
		for to := range tos {
			s = append(s, to)
		}
		sort.Strings(s)
		modDeps[from] = s
	}
	m := map[string][]string{}
	for to, froms := range r {
		var s []string
		for from := range froms {
			s = append(s, from)
		}
		sort.Strings(s)
		m[to] = s
	}
	return m
}

func strip(s string) string {
	if i := strings.IndexByte(s, '@'); i >= 0 {
		return s[:i]
	}

	return s
}

// ------------------------------------------------------------- license texts

func normalize(b []byte) string {
	s := strings.ReplaceAll(string(b), "\r\n", "\n")
	lines := strings.Split(s, "\n")
	for i, v := range lines {
		lines[i] = strings.TrimRight(v, " \t")
	}
	return strings.Trim(strings.Join(lines, "\n"), "\n")
}

// mask replaces the first contiguous run of copyright notice lines with a
// marker and returns the notices separately. Later runs, such as the template
// notice in the appendix of Apache-2.0, are left in the body: they are part of
// the text, not an attribution.
func mask(text string) (masked string, notices []string) {
	lines := strings.Split(text, "\n")
	var out []string
	done := false
	for i := 0; i < len(lines); i++ {
		if done || !isNotice(lines[i]) {
			out = append(out, lines[i])
			continue
		}

		for i < len(lines) && isNotice(lines[i]) {
			notices = append(notices, strings.TrimRight(lines[i], " \t"))
			i++
		}
		i--
		out = append(out, noticeMark)
		done = true
	}
	return strings.Join(out, "\n"), notices
}

func isNotice(line string) bool {
	t := strings.TrimSpace(line)
	return strings.HasPrefix(t, "Copyright") || t == "All rights reserved."
}

var spaceRE = regexp.MustCompile(`\s+`)

func spdxOf(text string) string {
	flat := spaceRE.ReplaceAllString(text, " ")
	has := func(s string) bool { return strings.Contains(flat, s) }
	switch {
	case len(strings.Split(strings.TrimSpace(text), "\n")) < 3 && strings.Contains(text, "http"):
		return "attribution reference"
	case has("Apache License") && has("Version 2.0"):
		return "Apache-2.0"
	case has("Mozilla Public License"):
		return "MPL-2.0"
	case has("Permission is hereby granted, free of charge"):
		return "MIT"
	case has("Redistribution and use in source and binary forms"):
		if has("Neither the name") || has("neither the name") {
			return "BSD-3-Clause"
		}

		return "BSD-2-Clause"
	case has("dedicated to the public domain") || has("disclaims copyright"):
		return "public domain"
	}
	return "see text"
}

// newLicFile interns text into a group, merging copyright notices of identical
// texts.
func newLicFile(label, owner, text string) *licFile {
	masked, notices := mask(text)
	g := byMasked[masked]
	if g == nil {
		g = &licGroup{masked: masked, spdx: spdxOf(masked)}
		byMasked[masked] = g
		groups = append(groups, g)
	}
	for _, n := range notices {
		if !contains(g.notices, n) {
			g.notices = append(g.notices, n)
		}
	}
	m := owner
	if label != "LICENSE" && label != "" {
		m = fmt.Sprintf("%s (`%s`)", owner, label)
	}
	seen := false
	for _, v := range g.members {
		if v.name == m {
			seen = true
			break
		}
	}
	if !seen {
		g.members = append(g.members, grpMember{name: m, notices: notices})
	}
	return &licFile{label: label, text: text, notices: notices, grp: g}
}

func contains(s []string, v string) bool {
	for _, w := range s {
		if w == v {
			return true
		}
	}
	return false
}

// render returns the group's text with the merged notices back in place.
func (g *licGroup) render() string {
	if !strings.Contains(g.masked, noticeMark) {
		return g.masked
	}

	return strings.Replace(g.masked, noticeMark, strings.Join(g.notices, "\n"), 1)
}

// ---------------------------------------------------------------- collection

// scan finds the license and notice files of a module directory.
func scan(dir string) (lic []string, not []string) {
	base := filepath.Clean(dir)
	filepath.WalkDir(base, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}

		rel, _ := filepath.Rel(base, path)
		if d.IsDir() {
			if path == base {
				return nil
			}

			if skipDirs[d.Name()] || strings.Count(rel, string(filepath.Separator)) >= maxDepth {
				return fs.SkipDir
			}

			return nil
		}

		switch {
		case noticeNameRE.MatchString(d.Name()):
			not = append(not, rel)
		case licNameRE.MatchString(d.Name()):
			lic = append(lic, rel)
		}
		return nil
	})
	sort.Strings(lic)
	sort.Strings(not)
	return lic, not
}

// unscanned returns the files of a module directory that licenseLike takes for
// license or notice texts and that scan does not read, given the lists of those
// it does.
func unscanned(dir string, read ...[]string) (r []string) {
	seen := map[string]bool{}
	for _, v := range read {
		for _, w := range v {
			seen[w] = true
		}
	}
	base := filepath.Clean(dir)
	filepath.WalkDir(base, func(path string, d fs.DirEntry, err error) error {
		switch {
		case err != nil:
			return nil
		case d.IsDir() && d.Name() == ".git":
			return fs.SkipDir
		case d.IsDir():
			return nil
		}

		rel, _ := filepath.Rel(base, path)
		if licenseLike(filepath.ToSlash(rel)) && !seen[rel] {
			r = append(r, rel)
		}
		return nil
	})
	sort.Strings(r)
	return r
}

// licenseLike reports whether a file of a module, by its slash-separated path
// relative to the module root, may hold a license or notice text: every name
// scan reads where it looks, any other name with license, licence, copying,
// copyleft, copyright, legal, notice or third party in it, and every file of a
// directory named LICENSES, where the REUSE layout keeps the texts. COPYLEFT
// and LEGAL are there because go mod vendor copies files so named, as it does
// LICENSE, COPYING, COPYRIGHT and NOTICE. Go source is left out of
// the wider match: golang.org/x/tools has copyright/copyright.go, which is
// code, not a license text.
func licenseLike(rel string) bool {
	dirs := strings.Split(rel, "/")
	name := dirs[len(dirs)-1]
	switch {
	case licNameRE.MatchString(name), noticeNameRE.MatchString(name):
		return true
	case strings.HasSuffix(name, ".go"):
		return false
	case anyLicNameRE.MatchString(name):
		return true
	}
	return slices.ContainsFunc(dirs[:len(dirs)-1], licDirRE.MatchString)
}

func mustRead(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		log.Fatal(err)
	}

	return normalize(b)
}

func grep(path, expr string) string {
	re := regexp.MustCompile(expr)
	b, err := os.ReadFile(path)
	if err != nil {
		log.Fatal(err)
	}

	m := re.FindSubmatch(b)
	if m == nil {
		log.Fatalf("%s: no match for %s", path, expr)
	}

	return string(m[1])
}

func collect() {
	mods := modules()
	var missing []string
	for _, m := range mods {
		if !m.Main && m.Dir == "" {
			missing = append(missing, m.Path+"@"+m.Version)
		}
	}
	if len(missing) != 0 {
		// Modules reachable in the graph but not needed for any build are not
		// in the module cache. Their license still has to be read.
		dirs := download(missing)
		for i, m := range mods {
			if d := dirs[m.Path+"@"+m.Version]; d != "" {
				mods[i].Dir = d
			}
		}
	}

	allTargets = targets()
	for _, m := range mods {
		if m.Main {
			mainModule = m.Path
		}
	}
	links, tested := usage(allTargets, goListUse)
	req := requirers()

	for _, m := range mods {
		if m.Main {
			continue
		}

		if m.Dir == "" {
			log.Fatalf("%s@%s: not in the module cache", m.Path, m.Version)
		}

		sec := sectionOf(links[m.Path], tested[m.Path])
		on := linkedWhere(links[m.Path], allTargets)
		c := &component{
			name:    m.Path,
			version: m.Version,
			url:     "https://pkg.go.dev/" + m.Path,
			via:     viaOf(m.Path, req),
			sec:     sec,
			kind:    "module",
			purl:    "pkg:golang/" + m.Path + "@" + m.Version,
		}
		c.note = moduleNote(on)
		lic, not := scan(m.Dir)
		for _, v := range lic {
			c.files = append(c.files, newLicFile(filepath.ToSlash(v), m.Path, mustRead(filepath.Join(m.Dir, v))))
		}
		for _, v := range unscanned(m.Dir, lic, not) {
			v := filepath.ToSlash(v)
			skipped = append(skipped, &skippedFile{
				owner:    m.Path,
				path:     v,
				text:     mustRead(filepath.Join(m.Dir, v)),
				testdata: slices.Contains(strings.Split(v, "/"), "testdata"),
			})
		}
		sections[sec] = append(sections[sec], c)
		for _, v := range not {
			inh := &inherited{
				owner: m.Path,
				label: filepath.ToSlash(v),
				body:  mustRead(filepath.Join(m.Dir, v)),
			}
			inh.parse()
			inherits = append(inherits, inh)
			// The upstreams reached through that module belong in the same
			// section as the module itself: they are as linked as it is, and
			// on the same targets at most.
			for _, e := range inh.entries {
				ic := &component{
					name: e.name,
					url:  e.url,
					via:  m.Path,
					sec:  sec,
					kind: "inherited",
					inh:  e,
				}
				ic.note = inheritedNote(m.Path, on)
				sections[sec] = append(sections[sec], ic)
			}
		}
	}

	for i := range sections {
		s := sections[i]
		sort.SliceStable(s, func(a, b int) bool {
			return strings.ToLower(s[a].name) < strings.ToLower(s[b].name)
		})
	}

	collectVendored()
	collectRepo()
	checkProse()
	collectHeaders()
}

// mplModule is the module SBOM.md names as the component under MPL-2.0.
const mplModule = "github.com/hashicorp/golang-lru/v2"

// notCompiled are the modules that the intro of section 3 and SBOM.md name as
// compiled into nothing.
var notCompiled = []string{
	mplModule,
	"modernc.org/cc/v4",
	"modernc.org/ccgo/v4",
}

// notCopyleft are the licenses reviewed may record for a text the documents
// list without making a sentence of theirs false: the intro of section 3 and
// SBOM.md say that no license file of any component but mplModule is copyleft
// or copyleft-adjacent outside testdata/. MPL-2.0 may be recorded for
// mplModule only, and any license for a file under testdata/.
var notCopyleft = []string{"Apache-2.0", "BSD-2-Clause", "BSD-3-Clause", "CC-BY-2.5", "MIT", "public domain"}

// noLicense is what reviewed records, alone, for a file scan skips that
// licenseLike takes for a license text but that holds none, such as C source
// named for its copyright under testdata/ or a README in LICENSES/. A file the
// documents list as a license text has to hold a license.
const noLicense = "no license"

// checkProse refuses to go on when a sentence of the documents that names a
// module or a license has stopped being true: the intro of section 3 and
// SBOM.md say that the modules of notCompiled are in section 3, compiled into
// nothing, that MPL-2.0 is the license of mplModule there and of no component
// outside section 3, and that no license file of any other component is
// copyleft or copyleft-adjacent, but the ones under testdata/ they name. A new
// import, in the driver or in a package of this module a program can import,
// can move one of them, a version bump can drop one or bring a new license,
// and a license file of this repository can change; the sentences then have to
// change with it.
//
// It checks those statements and no other. It has to run when every component
// of sections 1 to 4 and every skipped file is collected.
func checkProse() {
	if s := staleProse(); s != "" {
		log.Fatal(s)
	}

	if s := copyleftProse(); s != "" {
		log.Fatal(s)
	}
}

// staleProse checks where the modules and the license the sentences name are.
func staleProse() string {
	const fix = "correct sectionIntro in main.go and generateSBOMmd in sbom.go"
	for sec := range sections {
		if sectionID(sec) == secGraph {
			continue
		}

		for _, c := range sections[sec] {
			if slices.Contains(notCompiled, c.name) {
				return fmt.Sprintf("%s is now in %q, and the intro of section 3 and SBOM.md say it is compiled into nothing: %s, and take it out of notCompiled", c.name, sectionTitle[sec], fix)
			}

			if strings.Contains(c.licenses(), "MPL") {
				return fmt.Sprintf("%s (%s) is now in %q, and the intro of section 3 and SBOM.md say MPL-2.0 is the license of no component outside section 3: %s, and this check in staleProse", c.name, c.licenses(), sectionTitle[sec], fix)
			}
		}
	}
	for _, c := range repoComps {
		if strings.Contains(c.licenses(), "MPL") {
			return fmt.Sprintf("%s (%s) is material in the repository, section 4, and the intro of section 3 and SBOM.md say MPL-2.0 is the license of no component outside section 3: %s, and this check in staleProse", c.name, c.licenses(), fix)
		}
	}

	// The modules the sentences name in section 3 are there, and the one they
	// name for MPL-2.0 is under it.
	for _, m := range notCompiled {
		i := slices.IndexFunc(sections[secGraph], func(c *component) bool { return c.name == m })
		switch {
		case i < 0:
			return fmt.Sprintf("%s is no longer in %q, and the intro of section 3 and SBOM.md name it there: %s, and take it out of notCompiled", m, sectionTitle[secGraph], fix)
		case m == mplModule && !strings.Contains(sections[secGraph][i].licenses(), "MPL-2.0"):
			return fmt.Sprintf("%s (%s) is no longer under MPL-2.0, and the intro of section 3 and SBOM.md name it as the component that is: %s, change mplModule and notCompiled in main.go, and this check in staleProse", m, sections[secGraph][i].licenses(), fix)
		}
	}
	return ""
}

// A licText is a text copyleftProse checks.
type licText struct {
	where    string   // the component or module and the file, for the messages
	owner    string   // the component, or the module of a notice or skipped file
	body     string   // as the generator reads it
	labels   []string // the labels the documents show for it
	skipped  bool     // a file scan skips, which the documents do not list
	testdata bool     // a skipped file under testdata/
}

// licTexts returns every text the generator reads: the license files of the
// components of sections 1 to 4, the notice files of their modules, whole,
// and the skipped files. It also returns the components that have no license
// file, apart from those that come from a notice file.
func licTexts() (texts []*licText, none []*component) {
	var all []*component
	for _, v := range sections {
		all = append(all, v...)
	}
	for _, c := range append(all, repoComps...) {
		if c.inh == nil && len(c.files) == 0 {
			none = append(none, c)
		}

		for _, f := range c.files {
			t := &licText{where: c.name, owner: c.name, body: f.text}
			if f.label != "" {
				t.where += " `" + f.label + "`"
			}
			// An attribution reference is a pointer, not a license: what it
			// points at is recorded in reviewed.
			if f.grp.spdx != "attribution reference" {
				t.labels = []string{f.grp.spdx}
			}
			texts = append(texts, t)
		}
	}
	// A notice file is read whole, so what is not under a "## " heading of
	// it is read too.
	for _, inh := range inherits {
		t := &licText{where: inh.owner + " `" + inh.label + "`", owner: inh.owner, body: inh.body}
		for _, e := range inh.entries {
			t.labels = append(t.labels, e.spdx)
		}
		texts = append(texts, t)
	}
	for _, f := range skipped {
		texts = append(texts, &licText{where: f.owner + " `" + f.path + "`", owner: f.owner, body: f.text, skipped: true, testdata: f.testdata})
	}
	return texts, none
}

// copyleftProse checks the sentences on copyleft licenses of the intro of
// section 3 and of SBOM.md: no license file of any component but mplModule is
// copyleft or copyleft-adjacent, but the ones under testdata/ they name. A
// label cannot tell: spdxOf names the first license it recognizes, not every
// license of a text. So every text the generator reads, and every license or
// notice file of a module that it skips, has to be in reviewed, with the
// licenses a person found in it, and those have to be in notCopyleft. A
// skipped file may instead be recorded as holding noLicense.
func copyleftProse() string {
	const fix = "change the sentences on copyleft licenses, in sectionIntro in main.go and generateSBOMmd in sbom.go, and this check, copyleftProse in main.go"
	texts, none := licTexts()
	if len(none) != 0 {
		c := none[0]
		var there []string
		for _, f := range skipped {
			if f.owner == c.name && !f.testdata {
				there = append(there, "`"+f.path+"`")
			}
		}
		if len(there) != 0 {
			return fmt.Sprintf("%s has no license file scan reads, so the documents say \"none found\" for it, but it keeps %s, which licenseLike takes for license texts: if its license is there, teach scan in main.go to read it, so that the documents list it; if not, find its license, then %s", c.name, enumerate(there), fix)
		}

		return fmt.Sprintf("%s has no license file, so the documents say \"none found\" for it and cannot say it is not copyleft: find its license, then %s", c.name, fix)
	}

	// Every text nobody has read, at once.
	var missing []string
	where := map[string][]string{}
	for _, t := range texts {
		sum := digest(t.body)
		if _, ok := reviewed[sum]; ok {
			continue
		}

		if where[sum] == nil {
			missing = append(missing, sum)
		}
		if !contains(where[sum], t.where) {
			where[sum] = append(where[sum], t.where)
		}
	}
	if len(missing) != 0 {
		var b strings.Builder
		n := fmt.Sprintf("%d license texts are", len(missing))
		if len(missing) == 1 {
			n = "1 license text is"
		}
		fmt.Fprintf(&b, "%s not in reviewed, in reviewed.go. Read each, and add its line with the licenses the text holds, named as notCopyleft names them, or {%q} for a file the documents do not list that holds none:\n", n, noLicense)
		for _, sum := range missing {
			fmt.Fprintf(&b, "\t%q: {}, // %s\n", sum, strings.Join(where[sum], ", "))
		}
		fmt.Fprintf(&b, "A file under testdata/ may hold any license, and the sentences name a copyleft one. If another text holds a copyleft or copyleft-adjacent license, but MPL-2.0 in a file of %s, %s.", mplModule, fix)
		return b.String()
	}

	for _, t := range texts {
		got := reviewed[digest(t.body)]
		switch {
		case len(got) == 0 && t.skipped:
			return fmt.Sprintf("%s: its line in reviewed.go names no license: read the text, and name the licenses it holds, or record %q if it holds none", t.where, noLicense)
		case len(got) == 0:
			return fmt.Sprintf("%s: its line in reviewed.go names no license: read the text, and name the licenses it holds", t.where)
		case slices.Contains(got, noLicense) && len(got) != 1:
			return fmt.Sprintf("%s: its line in reviewed.go records %q together with licenses: record the licenses the text holds, or that it holds none", t.where, noLicense)
		case slices.Contains(got, noLicense) && !t.skipped:
			return fmt.Sprintf("%s: reviewed.go records %q for its text, but the documents list it as a license text: if it holds none, teach scan in main.go to leave it out; if it holds one, correct the line in reviewed.go", t.where, noLicense)
		case slices.Contains(got, noLicense):
			// A file the documents do not list, which holds no license.
			continue
		}

		for _, l := range got {
			switch {
			case t.testdata || slices.Contains(notCopyleft, l):
				// The sentences allow it.
			case l == "MPL-2.0" && t.owner != mplModule:
				return fmt.Sprintf("%s holds MPL-2.0, as reviewed.go records, and the intro of section 3 and SBOM.md say %s is the only component under it: %s, and mplModule", t.where, mplModule, fix)
			case l != "MPL-2.0":
				return fmt.Sprintf("%s holds %s, as reviewed.go records, and the intro of section 3 and SBOM.md say no license file of any component but %s is copyleft or copyleft-adjacent outside testdata/: if %s is neither, add it to notCopyleft in main.go; if it is, %s", t.where, l, mplModule, l, fix)
			}
		}
		for _, l := range t.labels {
			if !slices.Contains(got, l) {
				return fmt.Sprintf("%s is labeled %q in the documents, but reviewed.go records %s for its text: teach spdxOf in main.go to name it, or correct the line in reviewed.go", t.where, l, strings.Join(got, ", "))
			}
		}
	}
	return ""
}

// otherLicenses is the sentence of the intro of section 3 and of SBOM.md on
// the licenses of every component but mplModule: no license file of theirs is
// copyleft or copyleft-adjacent, but the ones under testdata/ it names.
// copyleftProse holds it to the texts.
func otherLicenses() string {
	const s = "No license file of any other component is copyleft or copyleft-adjacent"
	var there []string
	for _, f := range skipped {
		if !f.testdata {
			continue
		}

		var l []string
		for _, v := range reviewed[digest(f.text)] {
			if !slices.Contains(notCopyleft, v) && v != noLicense {
				l = append(l, v)
			}
		}
		if len(l) != 0 {
			there = append(there, fmt.Sprintf("`%s` has %s, in `%s`", f.owner, enumerate(l), f.path))
		}
	}
	if len(there) == 0 {
		return s + ", under `testdata/` or elsewhere."
	}

	return s + ", except under `testdata/`, which no build compiles and `go mod vendor` does not copy: there " + enumerate(there) + "."
}

// digest is the key of a text in reviewed: its SHA-256, in hex.
func digest(text string) string {
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:])
}

func viaOf(path string, req map[string][]string) string {
	v := req[path]
	if len(v) == 0 {
		return "`go.mod`"
	}

	var s []string
	for _, w := range v {
		if w == "modernc.org/sqlite" {
			s = append(s, "`go.mod`")
			continue
		}

		s = append(s, w)
	}
	return strings.Join(s, ", ")
}

// collectVendored adds the third-party C that was transpiled into this
// repository. It is not a Go module, so nothing in the module graph names it,
// yet it is the largest single body of third-party code we ship.
func collectVendored() {
	sqliteVer := grep(filepath.Join(root, "lib", "sqlite.go"), `(?m)^const SQLITE_VERSION = "([^"]+)"`)
	vecVer := grep(filepath.Join(root, "vec", "vec.go"), `(?m)^const m_SQLITE_VEC_VERSION = "([^"]+)"`)
	sqliteText := mustRead(filepath.Join(root, "LICENSE-SQLITE"))

	add := func(c *component) {
		c.sec = secLinked
		c.kind = "vendored"
		sections[secLinked] = append(sections[secLinked], c)
	}

	c := &component{
		name:    "SQLite",
		version: sqliteVer,
		url:     "https://sqlite.org/",
		via:     "transpiled into `lib/`",
		purl:    "pkg:generic/sqlite@" + sqliteVer,
		note:    "The SQLite C amalgamation, translated to Go by `modernc.org/ccgo`. Local copy of the upstream dedication: `LICENSE-SQLITE`.",
	}
	c.files = append(c.files, newLicFile("LICENSE-SQLITE", "SQLite "+sqliteVer, sqliteText))
	add(c)

	c = &component{
		name:    "sqlite-vec",
		version: vecVer,
		url:     "https://github.com/asg017/sqlite-vec",
		via:     "transpiled into `vec/`",
		purl:    "pkg:github/asg017/sqlite-vec@" + vecVer,
		note:    "Vector-search extension, linked only when `modernc.org/sqlite/vec` is imported. Dual-licensed Apache-2.0 OR MIT upstream and used here under MIT. Local copy: `LICENSE-SQLITE_VEC`.",
	}
	c.files = append(c.files, newLicFile("LICENSE-SQLITE_VEC", "sqlite-vec "+vecVer, mustRead(filepath.Join(root, "LICENSE-SQLITE_VEC"))))
	add(c)

	c = &component{
		name:    "SQLite `test_demovfs.c`",
		version: "--",
		url:     "https://www.sqlite.org/src/doc/trunk/src/test_demovfs.c",
		via:     "`vfs/c/vfs.c`, transpiled into `vfs/`",
		note:    "Starting point of the Go-fs VFS bridge, linked only when `modernc.org/sqlite/vfs` is imported. Carries SQLite's own copyright disclaimer.",
	}
	c.files = append(c.files, newLicFile("", "SQLite `test_demovfs.c`", sqliteText))
	add(c)
}

func collectRepo() {
	sqliteText := mustRead(filepath.Join(root, "LICENSE-SQLITE"))
	suite := newLicFile("", "SQLite test suite (`testdata/`)", sqliteText)
	repoItems = append(repoItems,
		&repoItem{
			material: "SQLite TCL test suite",
			location: "`testdata/tcl/`, `testdata/overlay/`, `testdata/mptest.c`",
			origin:   "SQLite",
			url:      "https://sqlite.org/",
			file:     suite,
		},
		&repoItem{
			material: "Sponsor logos and word marks",
			location: "`sponsors/`",
			origin:   "the respective sponsors",
			url:      "",
		},
	)
	// The test suite is third-party code in the tree, so it is an SBOM
	// component too, scoped as compiled into nothing. Criticizing module-graph
	// SBOMs for omitting what they cannot see is only honest if this one omits
	// nothing it can see.
	repoComps = append(repoComps, &component{
		name:    "SQLite TCL test suite",
		version: "",
		url:     "https://sqlite.org/",
		via:     "`testdata/`",
		note:    "SQLite's own TCL and C test suite, vendored under `testdata/`. Present in a clone and in the module zip; compiled into nothing.",
		sec:     secGraph,
		kind:    "repo",
		files:   []*licFile{suite},
	})
}

// ------------------------------------------------------------------ rendering

func fence(text string) string {
	n := 0
	run := 0
	for _, r := range text {
		if r == '`' {
			run++
			if run > n {
				n = run
			}
			continue
		}

		run = 0
	}
	if n < 3 {
		n = 3
	} else {
		n++
	}
	return strings.Repeat("`", n)
}

func demote(body string) string {
	lines := strings.Split(body, "\n")
	for i, v := range lines {
		if headingRE.MatchString(v) {
			lines[i] = "###" + v
		}
	}
	return strings.Join(lines, "\n")
}

func (c *component) textRef() string {
	if c.inh != nil {
		return fmt.Sprintf("[%s](#%s)", c.inh.doc.id, c.inh.doc.id)
	}
	var s []string
	for _, f := range c.files {
		if v := fmt.Sprintf("[%s](#%s)", f.grp.id, f.grp.id); !contains(s, v) {
			s = append(s, v)
		}
	}
	if len(s) == 0 {
		return "--"
	}

	return strings.Join(s, ", ")
}

func (c *component) licenses() string {
	if c.inh != nil {
		return c.inh.spdx
	}

	var s []string
	for _, f := range c.files {
		if !contains(s, f.grp.spdx) {
			s = append(s, f.grp.spdx)
		}
	}
	if len(s) == 0 {
		return "**none found**"
	}

	return strings.Join(s, ", ")
}

func generate() string {
	// Identifiers are assigned in the order the reader meets them.
	n := 0
	for _, sec := range sections {
		for _, c := range sec {
			for _, f := range c.files {
				if f.grp.id == "" {
					n++
					f.grp.id = fmt.Sprintf("L%d", n)
				}
			}
		}
	}
	for _, it := range repoItems {
		if it.file != nil && it.file.grp.id == "" {
			n++
			it.file.grp.id = fmt.Sprintf("L%d", n)
		}
	}
	for i, inh := range inherits {
		inh.id = fmt.Sprintf("N%d", i+1)
	}
	var used []*licGroup
	for _, g := range groups {
		if g.id != "" {
			used = append(used, g)
		}
	}
	sort.Slice(used, func(i, j int) bool { return idNum(used[i].id) < idNum(used[j].id) })
	groups = used

	w := &strings.Builder{}
	p := func(f string, args ...any) { fmt.Fprintf(w, f+"\n", args...) }

	p("# Third-Party Licenses")
	p("")
	p("`modernc.org/sqlite` is BSD-3-Clause; that license is in [LICENSE](LICENSE) and it is")
	p("not repeated here. This file accounts for everything else -- every other body of code,")
	p("of any origin, that reaches you through this repository.")
	p("")
	p("The list is **transitively flattened**. It is not the direct dependencies of")
	p("`go.mod`: it is the whole module graph, `go list -m all`, plus the third-party C that")
	p("was transpiled into Go and committed here, plus the upstream notices that dependencies")
	p("carry in turn -- musl libc, for one, reaches you through `modernc.org/libc` and appears")
	p("below on its own account. Each component is classified by what it actually does to a")
	p("program that imports this driver, because \"a dependency\" and \"code in your binary\"")
	p("are not the same question:")
	p("")
	for i := range sections {
		p("- [%s](#%s)", sectionTitle[i], anchor(sectionTitle[i]))
	}
	p("- [4. Third-party material in the repository, outside any build](#4-third-party-material-in-the-repository-outside-any-build)")
	p("- [%s](#%s)", headerSectionTitle, anchor(headerSectionTitle))
	p("- [Appendix A: license texts](#appendix-a-license-texts)")
	if len(inherits) != 0 {
		p("- [Appendix B: inherited third-party notices](#appendix-b-inherited-third-party-notices)")
	}
	p("")
	p("%s", wrap(fmt.Sprintf("The classification is made for each of the %d targets the builders test, with "+
		"`CGO_ENABLED=0`, and merged: a component is in section 1 if a program built for at least one of "+
		"them links it, and in section 2 if none does and the tests of this repository built for at least "+
		"one of them do. The targets: %s.", len(allTargets), strings.Join(allTargets, ", "))))
	p("")
	p("Every license text referenced by the tables is reproduced in full in Appendix A. Where")
	p("several components share one text, it appears once, with every copyright notice that")
	p("came with it merged in place -- nothing is summarized, truncated or linked away.")
	p("")
	p("<!--")
	p("Generated by licensegen. Do not edit by hand: run `make licenses`.")
	p("The output is deterministic and carries no timestamp, so a diff here means the tree's")
	p("third-party content really changed.")
	p("-->")

	for i := range sections {
		p("")
		p("## %s", sectionTitle[i])
		p("")
		p("%s", wrap(strings.Replace(sectionIntro[i], otherLicensesMark, otherLicenses(), 1)))
		p("")
		p("| Component | Version | License | Reached via | Text |")
		p("| --- | --- | --- | --- | --- |")
		for _, c := range sections[i] {
			p("| %s | %s | %s | %s | %s |", c.display(), dash(c.version), c.licenses(), dash(c.via), c.textRef())
		}
		var notes []*component
		for _, c := range sections[i] {
			if c.note != "" {
				notes = append(notes, c)
			}
		}
		if len(notes) != 0 {
			p("")
			for _, c := range notes {
				p("- **%s** -- %s", c.name, c.note)
			}
		}
	}

	p("")
	p("## 4. Third-party material in the repository, outside any build")
	p("")
	p("%s", wrap("Present in a clone or a source tarball of this repository, compiled into nothing. "+
		"Listed so that a redistribution of the source tree is covered as well as a redistribution of a binary."))
	p("")
	p("| Material | Location | Origin | License | Text |")
	p("| --- | --- | --- | --- | --- |")
	for _, it := range repoItems {
		lic, ref := "--", "--"
		if it.file != nil {
			lic = it.file.grp.spdx
			ref = fmt.Sprintf("[%s](#%s)", it.file.grp.id, it.file.grp.id)
		}
		origin := it.origin
		if it.url != "" {
			origin = fmt.Sprintf("[%s](%s)", it.origin, it.url)
		}
		p("| %s | %s | %s | %s | %s |", it.material, it.location, origin, lic, ref)
	}
	p("")
	p("%s", wrap("The sponsor logos and word marks in `sponsors/` are the trademarks of their owners. "+
		"They are reproduced to acknowledge sponsorship, are not licensed under this project's license, "+
		"and confer no right to use those marks."))
	p("")
	p("%s", wrap("`vendor_libs/` is a second, self-contained Go module holding the regeneration tool "+
		"invoked by `make vendor`. Its own dependencies are a subset of the modules already listed above."))
	headerSection(p)

	p("")
	p("## Appendix A: license texts")
	p("")
	p("%s", wrap("Verbatim. The only editing is the merging of copyright notices where one text is "+
		"shared by several components; where a component's text is unique, it is byte-for-byte the file "+
		"shipped upstream."))
	for _, g := range groups {
		if g.id == "" {
			continue
		}

		p("")
		p("<a id=\"%s\"></a>", g.id)
		p("")
		p("### %s: %s", g.id, g.spdx)
		p("")
		p("Applies to:")
		p("")
		for _, m := range g.members {
			switch {
			case len(m.notices) == 0:
				p("- %s", m.name)
			default:
				p("- %s -- %s", m.name, strings.Join(m.notices, " "))
			}
		}
		p("")
		f := fence(g.render())
		p("%stext", f)
		p("%s", g.render())
		p("%s", f)
	}

	if len(inherits) != 0 {
		p("")
		p("## Appendix B: inherited third-party notices")
		p("")
		p("%s", wrap("These documents are the transitive tail: notices that a dependency carries for "+
			"code of its own that came from somewhere else. They are reproduced verbatim, with only the "+
			"Markdown heading levels shifted so they nest inside this file."))
		for _, inh := range inherits {
			p("")
			p("<a id=\"%s\"></a>", inh.id)
			p("")
			p("### %s: `%s` from %s", inh.id, inh.label, inh.owner)
			p("")
			var names []string
			for _, e := range inh.entries {
				names = append(names, fmt.Sprintf("%s (%s)", e.name, e.spdx))
			}
			p("Covers: %s.", strings.Join(names, ", "))
			p("")
			p("---")
			p("")
			p("%s", demote(inh.body))
			p("")
			p("---")
		}
	}
	return w.String()
}

func idNum(id string) int {
	n := 0
	fmt.Sscanf(id, "L%d", &n)
	return n
}

func dash(s string) string {
	if s == "" {
		return "--"
	}

	return s
}

func anchor(title string) string {
	s := strings.ToLower(title)
	s = regexp.MustCompile(`[^a-z0-9 -]`).ReplaceAllString(s, "")
	return strings.ReplaceAll(s, " ", "-")
}

// wrap breaks a paragraph at 88 columns so the Markdown source stays readable.
func wrap(s string) string {
	var out []string
	line := ""
	for _, w := range strings.Fields(s) {
		switch {
		case line == "":
			line = w
		case len(line)+1+len(w) > 88:
			out = append(out, line)
			line = w
		default:
			line += " " + w
		}
	}
	if line != "" {
		out = append(out, line)
	}
	return strings.Join(out, "\n")
}

// An output is a document and the file it goes to, relative to -C unless
// absolute.
type output struct{ name, content string }

// writeOrCheck writes the documents into dir, or with check compares them with
// the files there, and returns the exit status: 0, or exitStale when check
// finds a file that differs or cannot be read. The generated-docs job of
// .gitlab-ci.yml tells exitStale from every other failure, which exits with
// status 1 through log.Fatal, as a failure to write does here.
func writeOrCheck(dir string, outs []output, check bool) int {
	stale := false
	for _, o := range outs {
		path := o.name
		if !filepath.IsAbs(path) {
			path = filepath.Join(dir, path)
		}
		if check {
			old, err := os.ReadFile(path)
			switch {
			case err != nil:
				log.Printf("%v", err)
				stale = true
			case string(old) != o.content:
				log.Printf("%s is stale", o.name)
				stale = true
			}
			continue
		}

		if err := os.WriteFile(path, []byte(o.content), 0o644); err != nil {
			log.Fatal(err)
		}
	}
	if stale {
		log.Print("run `make sbom`")
		return exitStale
	}

	return 0
}

func main() {
	log.SetFlags(0)
	log.SetPrefix("licensegen: ")
	flag.Parse()
	abs, err := filepath.Abs(*oC)
	if err != nil {
		log.Fatal(err)
	}

	root = abs
	if _, err := os.Stat(filepath.Join(root, "go.mod")); err != nil {
		log.Fatalf("%s: not a module root", root)
	}

	collect()
	// generate() assigns the appendix identifiers the SBOM's LicenseRef names
	// are built from, so it runs first.
	outs := []output{
		{*oOut, generate()},
		{*oMD, generateSBOMmd()},
		{*oCDX, generateCDX()},
		{*oSPDX, generateSPDX()},
		{*oNotes, generateNotices()},
	}
	if status := writeOrCheck(root, outs, *oCheck); status != 0 {
		os.Exit(status)
	}

	if *oCheck {
		fmt.Println("license and SBOM documents are up to date")
		return
	}

	fmt.Printf("%d components, %d license texts, %d inherited notice files, %d notices in comments -> %s, %s, %s, %s, %s\n",
		len(sections[0])+len(sections[1])+len(sections[2])+len(repoItems), len(groups), len(inherits), len(headerNotices),
		*oOut, *oMD, *oCDX, *oSPDX, *oNotes)
}
