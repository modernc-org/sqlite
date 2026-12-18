// Copyright 2026 The Sqlite Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

//go:build none
// +build none

package main

import (
	"bufio"
	"crypto/sha256"
	"fmt"
	"go/build/constraint"
	"go/scanner"
	"go/token"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"unicode"
)

// The Go sources of this module and of modernc.org/libc carry copyright and
// license notices in their comments. Most come from C: transpiling for a
// target means reading that target's system and compiler headers, and ccgo
// carries their comments into the generated Go, the license notices of the
// macOS SDK, glibc, the BSDs, illumos, mingw-w64, GCC and clang among them,
// plus a few of the C sources themselves. Some hand-written Go is adapted from
// other projects and carries their notices too. The inventory accounts for all
// of them: section 5 of LICENSE-3RD-PARTY.md summarizes them, and the notices
// file holds them, verbatim, with the targets, packages and a file they appear
// in. Nothing else in the inventory names them: they belong to no component.
//
// The files scanned are the ones `go mod vendor` copies for the packages some
// builder target builds: every Go file in the package's directory except
// tests and files tagged ignore, generated or not, compiled for a target or
// not. A review of a vendored tree thus finds every notice in it listed.
//
// The notices file changes only when the notices do. It names files, not
// lines, and no versions, and a notice's identifier is derived from its text,
// so a re-vendoring that only moves notices within their files, or a libc bump
// that keeps them where they were, leaves it as it was.

// noticesFile is the default name of the document generateNotices writes. Like
// LICENSE-3RD-PARTY.md, it is named for the LICENSE prefix, so that `go mod
// vendor` copies it.
const noticesFile = "LICENSE-3RD-PARTY-NOTICES.md"

// A headerNotice is one distinct notice found in a comment.
type headerNotice struct {
	id      string
	key     string // the notice's text from its first notice line and the author lines above it on, decoration and spacing normalized
	text    string // the whole comment as found in from
	from    string // the file text was taken from, as shown to the reader
	license string // the label it is filed under
	source  string // where the label comes from, as shown to the reader
	targets map[string]bool
	pkgs    map[string]bool
}

var (
	headerNotices []*headerNotice

	spdxLineRE = regexp.MustCompile(`SPDX-License-Identifier:\s*([^\n*]+?)\s*(?:\*/)?\s*(?:\n|$)`)

	// noticeWordRE finds a line that makes a comment a notice.
	noticeWordRE = regexp.MustCompile(`(?i)copyright|licen[cs]e|public\s+domain`)

	// authorLineRE matches a line that names the author of the notice below
	// it, as in "Written by J.T. Conklin" over "Public domain.".
	authorLineRE = regexp.MustCompile(`(?i)^((originally )?written|contributed|created) by\b|^authors?:`)

	copyrightRE  = regexp.MustCompile(`(?i)copyright`)
	permissionRE = regexp.MustCompile(`permission to use, copy, modify,? (and|and/or) distribute`)

	// ownLineRE matches the lines of the notices of the projects whose code
	// this inventory already accounts for: SQLite's blessing stands in for a
	// copyright notice in its sources, the rest are this module's own
	// authors, modernc.org/libc's and Go's, all covered by license files
	// listed above, with the two lines that follow them.
	ownLineRE = regexp.MustCompile(`The author disclaims copyright to this source code|` +
		`Copyright .*The (Sqlite|Libc|libsqlite3-go|Go) Authors|` +
		`^Use of this source code is governed by a BSD-style( license that can be found in the LICENSE[-A-Z]* file\.?)?$|` +
		`^license that can be found in the LICENSE[-A-Z]* file\.?$`)
)

// collectHeaders scans, for comments that hold a copyright or license notice,
// the Go files of this module and of modernc.org/libc that `go mod vendor`
// copies for the packages any of the targets builds.
func collectHeaders() {
	type pkgDir struct{ mod, modDir, pkg string }
	dirs := map[string]pkgDir{}
	compiled := map[string]map[string]bool{} // file -> the targets that compile it
	for _, target := range allTargets {
		goos, goarch, _ := strings.Cut(target, "/")
		out := runEnv([]string{"GOOS=" + goos, "GOARCH=" + goarch, "CGO_ENABLED=0", "GOFLAGS="},
			"list", "-deps", "-f", `{{if .Module}}{{.Module.Path}}{{"\t"}}{{.Module.Dir}}{{"\t"}}{{.ImportPath}}{{"\t"}}{{.Dir}}{{range .GoFiles}}{{"\t"}}{{.}}{{end}}{{end}}`, "./...")
		for _, line := range strings.Split(out, "\n") {
			f := strings.Split(line, "\t")
			if len(f) < 4 || (f[0] != "modernc.org/sqlite" && f[0] != "modernc.org/libc") {
				continue
			}

			dir := f[3]
			dirs[dir] = pkgDir{f[0], f[1], f[2]}
			for _, name := range f[4:] {
				path := filepath.Join(dir, name)
				if compiled[path] == nil {
					compiled[path] = map[string]bool{}
				}
				compiled[path][target] = true
			}
		}
	}

	var dirList []string
	for dir := range dirs {
		dirList = append(dirList, dir)
	}
	sort.Strings(dirList)
	byKey := map[string]*headerNotice{}
	for _, dir := range dirList {
		d := dirs[dir]
		for _, path := range vendoredGoFiles(dir) {
			rel, err := filepath.Rel(d.modDir, path)
			if err != nil {
				log.Fatal(err)
			}

			shown := filepath.ToSlash(rel)
			if d.mod != "modernc.org/sqlite" {
				shown = d.mod + "/" + shown
			}
			for _, nc := range noticeComments(path) {
				if nc.doc && d.mod == "modernc.org/sqlite" {
					// This module's own package documentation: what it
					// says about licenses, sections 1 to 4 say too.
					continue
				}

				n := byKey[nc.key]
				if n == nil {
					n = &headerNotice{key: nc.key, targets: map[string]bool{}, pkgs: map[string]bool{}}
					byKey[nc.key] = n
					headerNotices = append(headerNotices, n)
				}
				n.pkgs[d.pkg] = true
				for t := range compiled[path] {
					n.targets[t] = true
				}
				// Keep the copy from the file that sorts first, and of the
				// copies in it that differ only in layout or in the comment
				// lines around the notice, the one that sorts first.
				if n.text == "" || shown < n.from || shown == n.from && nc.text < n.text {
					n.text = nc.text
					n.from = shown
					n.license, n.source = noticeLicense(nc.text)
				}
			}
		}
	}
	sort.Slice(headerNotices, func(i, j int) bool {
		a, b := headerNotices[i], headerNotices[j]
		if a.license != b.license {
			return a.license < b.license
		}

		if x, y := a.firstPkg(), b.firstPkg(); x != y {
			return x < y
		}

		return a.key < b.key
	})
	// An identifier derived from the text, not from the position, keeps every
	// other identifier, and so every other line of the notices file, as it
	// was when a notice comes or goes.
	ids := map[string]string{}
	for _, n := range headerNotices {
		sum := sha256.Sum256([]byte(n.key))
		n.id = fmt.Sprintf("H-%x", sum[:4])
		if k, ok := ids[n.id]; ok {
			log.Fatalf("notice identifier %s names two notices; derive it from more of the hash:\n%s\n%s", n.id, k, n.key)
		}

		ids[n.id] = n.key
	}
	anchors := map[string]string{}
	for _, n := range headerNotices {
		a := licenseAnchor(n.license)
		if l, ok := anchors[a]; ok && l != n.license {
			log.Fatalf("licenses %q and %q get the same anchor %s", l, n.license, a)
		}

		anchors[a] = n.license
	}
}

func (n *headerNotice) firstPkg() string { return sorted(n.pkgs)[0] }

// vendoredGoFiles returns the Go files of a package directory that `go mod
// vendor` copies: all but tests and the files whose build constraint no set
// of tags satisfies without "ignore" (cmd/go, matchPotentialSourceFile).
func vendoredGoFiles(dir string) (r []string) {
	des, err := os.ReadDir(dir)
	if err != nil {
		log.Fatal(err)
	}

	for _, de := range des {
		name := de.Name()
		if !de.Type().IsRegular() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}

		path := filepath.Join(dir, name)
		if mayBuild(path) {
			r = append(r, path)
		}
	}
	sort.Strings(r)
	return r
}

// mayBuild reports whether some set of build tags that does not include
// "ignore" satisfies the build constraint of a Go file. A file whose
// constraint does not parse counts as buildable, as in cmd/go.
func mayBuild(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		log.Fatal(err)
	}

	defer f.Close()

	var goBuild, plusBuild []constraint.Expr
	s := bufio.NewScanner(f)
	s.Buffer(nil, 1<<20)
	for s.Scan() {
		line := strings.TrimSpace(s.Text())
		if strings.HasPrefix(line, "package ") {
			break
		}

		switch {
		case constraint.IsGoBuild(line):
			x, err := constraint.Parse(line)
			if err != nil {
				return true
			}

			goBuild = append(goBuild, x)
		case constraint.IsPlusBuild(line):
			x, err := constraint.Parse(line)
			if err != nil {
				return true
			}

			plusBuild = append(plusBuild, x)
		}
	}
	xs := goBuild
	if len(xs) == 0 {
		xs = plusBuild
	}
	for _, x := range xs {
		if !satisfiable(x, true) {
			return false
		}
	}
	return true
}

// satisfiable evaluates x as cmd/go does when it gathers every possible
// import: any tag but "ignore" is as present or absent as want needs.
func satisfiable(x constraint.Expr, want bool) bool {
	switch x := x.(type) {
	case *constraint.TagExpr:
		if x.Tag == "ignore" {
			return false
		}

		return want
	case *constraint.NotExpr:
		return !satisfiable(x.X, !want)
	case *constraint.AndExpr:
		return satisfiable(x.X, want) && satisfiable(x.Y, want)
	case *constraint.OrExpr:
		return satisfiable(x.X, want) || satisfiable(x.Y, want)
	}
	return true
}

// A noticeComment is a comment holding a notice, and the notice's key.
type noticeComment struct {
	text string // the comment, verbatim
	key  string // its text from its first notice line and the author lines above it on, decoration and spacing normalized
	doc  bool   // it is package documentation: right above the package clause, starting with "Package "
}

// noticeComments returns the comments of a Go file that hold a third-party
// copyright or license notice. A run of line comments on consecutive lines
// counts as one comment, as in go/ast. A comment that holds a notice word and
// ends with a colon, followed by another comment with only blank lines between
// them, introduces that comment and counts as part of it, as in "the original
// LICENSE file reproduced below:".
func noticeComments(path string) (r []noticeComment) {
	src, err := os.ReadFile(path)
	if err != nil {
		log.Fatal(err)
	}

	fset := token.NewFileSet()
	file := fset.AddFile(path, -1, len(src))
	var s scanner.Scanner
	s.Init(file, src, nil, scanner.ScanComments)
	var (
		group    []string // the comment being gathered, by line
		lead     string   // the comments that introduce it, and the blank lines after them
		lastLine = -1     // the line it ends on
		seen     = map[string]bool{}
	)
	// end ends the comment being gathered. byComment says that another comment
	// ends it, doc that the package clause does, on the next line.
	end := func(byComment, doc bool) {
		if len(group) == 0 {
			return
		}

		c := lead + strings.Join(group, "\n")
		lead, group = "", group[:0]
		if byComment && introduces(c) {
			lead = c
			return
		}

		if key := noticeKey(c); key != "" && !seen[c] {
			seen[c] = true
			r = append(r, noticeComment{c, key, doc && packageDoc(c)})
		}
	}
	for {
		pos, tok, lit := s.Scan()
		switch {
		case tok == token.EOF:
			end(false, false)
			return r
		case tok == token.COMMENT:
			line := file.Line(pos)
			if !strings.HasPrefix(lit, "//") || line != lastLine+1 || len(group) == 0 || !strings.HasPrefix(group[len(group)-1], "//") {
				end(true, false)
				if lead != "" {
					lead += strings.Repeat("\n", line-lastLine)
				}
			}
			group = append(group, strings.TrimRight(lit, " \t\r"))
			lastLine = line + strings.Count(lit, "\n")
		case tok == token.SEMICOLON && lit == "\n":
			// Inserted by the scanner, not in the source.
		default:
			end(false, tok == token.PACKAGE && file.Line(pos) == lastLine+1)
		}
	}
}

// packageDoc reports whether a comment right above the package clause is
// package documentation and nothing else: it starts with "Package ", as Go's
// convention has it. A license header with no blank line between it and the
// documentation makes one comment with it, which starts with the header.
func packageDoc(c string) bool {
	for _, v := range commentLines(c) {
		if v != "" {
			return strings.HasPrefix(v, "Package ")
		}
	}
	return false
}

// introduces reports whether a comment holds a notice word and the last of
// its lines with text in it ends with a colon.
func introduces(c string) bool {
	lines := commentLines(c)
	for i := len(lines) - 1; i >= 0; i-- {
		if lines[i] != "" {
			return strings.HasSuffix(lines[i], ":") &&
				slices.ContainsFunc(lines, func(s string) bool { return hasWord(noticeWordRE, s) })
		}
	}
	return false
}

// commentLines returns the lines of a comment without the comment markers and
// the leading asterisks of a block comment, trimmed.
func commentLines(c string) (r []string) {
	for _, v := range strings.Split(c, "\n") {
		v = strings.TrimSpace(v)
		switch {
		case strings.HasPrefix(v, "//"):
			v = v[2:]
		case strings.HasPrefix(v, "/*"):
			v = v[2:]
		}
		v = strings.TrimSuffix(v, "*/")
		v = strings.TrimSpace(strings.TrimLeft(strings.TrimSpace(v), "*"))
		r = append(r, v)
	}
	return r
}

// noticeKey returns the text of a comment from its first line with a notice
// word on, with the lines naming an author right above that line, leaving out
// the notices this inventory already accounts for, with decoration and
// spacing normalized. It returns "" if the comment holds no other notice.
//
// An author line is part of the notice below it: "Written by" over "Public
// domain." says whose dedication it is. The other lines above are not, such
// as the title of a glibc header over its copyright line, and are left out so
// that they do not set copies of one notice apart.
func noticeKey(c string) string {
	var keep []string
	for _, v := range commentLines(c) {
		if !ownLineRE.MatchString(v) {
			keep = append(keep, v)
		}
	}
	for i, v := range keep {
		if hasWord(noticeWordRE, v) {
			for i > 0 && authorLineRE.MatchString(keep[i-1]) {
				i--
			}
			return strings.Join(strings.Fields(strings.Join(keep[i:], " ")), " ")
		}
	}
	return ""
}

// hasWord reports whether s holds a match of re that is not part of a file
// name: "copyright.c" names a file of musl's, not a copyright.
func hasWord(re *regexp.Regexp, s string) bool {
	for _, m := range re.FindAllStringIndex(s, -1) {
		if e := m[1]; e+1 < len(s) && s[e] == '.' && isAlnum(rune(s[e+1])) {
			continue
		}

		return true
	}
	return false
}

func isAlnum(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) }

// noticeLicense returns the label a notice is filed under and where the label
// comes from. The label is what the notice's SPDX lines say, if it has any,
// plus every license read from the text that they do not cover; a comment
// that states two licenses is filed under both. It is a reading aid: the text
// itself is reproduced in full.
func noticeLicense(c string) (label, source string) {
	lines := commentLines(c)
	read := textLicenses(strings.Join(strings.Fields(strings.Join(lines, " ")), " "))
	var spdx []string
	for _, m := range spdxLineRE.FindAllStringSubmatch(c, -1) {
		if v := strings.TrimSpace(m[1]); !slices.Contains(spdx, v) {
			spdx = append(spdx, v)
		}
	}
	if len(spdx) != 0 {
		var more []string
		for _, v := range read {
			if !slices.ContainsFunc(spdx, func(s string) bool { return spdxCovers(s, v) }) {
				more = append(more, v)
			}
		}
		label, source = strings.Join(spdx, " + "), "from its SPDX line"
		if len(spdx) > 1 {
			source = "from its SPDX lines"
		}
		if len(more) == 0 {
			return label, source
		}

		other := strings.Join(more, " + ")
		return label + " + " + other, fmt.Sprintf("%s %s, %s read from the text", label, source, other)
	}

	switch {
	case len(read) != 0:
		return strings.Join(read, " + "), "read from the text, which has no SPDX line"
	case slices.ContainsFunc(lines, func(s string) bool { return hasWord(copyrightRE, s) }):
		return "copyright notice only", "no license recognized in the text"
	}
	return "no license recognized", "see the text"
}

// spdxCovers reports whether an SPDX expression names the license v read from
// a text, or a variant of it, such as BSD-2-Clause-FreeBSD of BSD-2-Clause.
func spdxCovers(spdx, v string) bool {
	expr := " " + strings.Join(strings.Fields(strings.NewReplacer("(", " ", ")", " ").Replace(spdx)), " ") + " "
	if strings.Contains(expr, " "+v+" ") {
		return true
	}

	for _, w := range strings.Fields(expr) {
		switch {
		case strings.HasPrefix(w, v+"-"):
			return true
		case strings.HasSuffix(v, "-only") && w == strings.TrimSuffix(v, "-only"):
			// GPL-2.0, SPDX's deprecated name of GPL-2.0-only.
			return true
		case strings.HasSuffix(v, "-or-later") && w == strings.TrimSuffix(v, "-or-later")+"+":
			// GPL-2.0+, of GPL-2.0-or-later.
			return true
		}
	}
	return false
}

// textLicenses returns, in a fixed order, the licenses the flattened text of
// a notice states, as SPDX identifiers where the text gives the license and
// its version unambiguously and in words otherwise.
func textLicenses(flat string) (r []string) {
	t := strings.ToLower(flat)
	has := func(s ...string) bool {
		for _, v := range s {
			if !strings.Contains(t, v) {
				return false
			}
		}
		return true
	}
	add := func(s string) {
		for _, v := range r {
			if v == s {
				return
			}
		}
		r = append(r, s)
	}

	switch {
	case has("apple public source license version 1.1"):
		add("APSL-1.1")
	case has("apple public source license version 2.0"):
		add("APSL-2.0")
	case has("apple public source license"):
		add("APSL, no version given")
	}
	switch {
	case has("apache license v2.0 with llvm exceptions"):
		add("Apache-2.0 WITH LLVM-exception")
	case has("apache license, version 2.0"):
		add("Apache-2.0")
	}
	gnu := false
	switch {
	case has("gcc runtime library exception"):
		add("GPL-3.0-or-later WITH GCC-exception-3.1")
		gnu = true
	case has("gnu lesser general public license") || has("gnu library general public license"):
		gnu = true
		switch {
		case has("version 2.1"):
			add("LGPL-2.1" + gnuLater(t))
		case has("gnu library general public license", "version 2"):
			add("LGPL-2.0" + gnuLater(t))
		case has("version 3"):
			add("LGPL-3.0" + gnuLater(t))
		default:
			add("LGPL, no version given")
		}
	}
	if !gnu && has("gnu general public license") {
		switch {
		case has("version 2"):
			add("GPL-2.0" + gnuLater(t))
		case has("version 3"):
			add("GPL-3.0" + gnuLater(t))
		default:
			add("GPL, no version given")
		}
	}
	switch {
	case has("common development and distribution license", "version 1.0"):
		add("CDDL-1.0")
	case has("common development and distribution license"):
		add("CDDL, no version given")
	}
	switch {
	case has("redistribution and use in source and binary forms are permitted"):
		// The Berkeley notice of the 1980s: one paragraph, no numbered
		// conditions.
		add("BSD, one paragraph")
	case has("redistribution and use in source and binary forms"):
		switch {
		case has("advertising materials"):
			add("BSD-4-Clause")
		case has("endorse or promote"):
			add("BSD-3-Clause")
		default:
			add("BSD-2-Clause")
		}
	}
	if has("2-clause bsd license") || has("two-clause bsd license") {
		// Named, not quoted, as in musl's COPYRIGHT.
		add("BSD-2-Clause")
	}
	switch {
	case has("not be used in advertising"):
		// The ISC wording plus a no-endorsement clause, as in DEC's
		// notices: not ISC itself.
		if permissionRE.MatchString(t) {
			add("permission notice: use, copy, modify, distribute")
		}
	case has("permission to use, copy, modify, and/or distribute this software for any purpose with or without fee is hereby granted"),
		has("permission to use, copy, modify, and distribute this software for any purpose with or without fee is hereby granted", "this permission notice appear in all copies"):
		add("ISC")
	case permissionRE.MatchString(t):
		add("permission notice: use, copy, modify, distribute")
	}
	if has("permission is hereby granted, free of charge") {
		add("MIT")
	}
	if has("permission is granted to anyone to use this software for any purpose", "alter it and redistribute it freely") {
		add("Zlib")
	}
	if has("permission is granted to make and distribute verbatim copies of this manual") {
		add("Linux-man-pages-copyleft")
	}
	if has("public domain") {
		add("public domain")
	}
	return r
}

func gnuLater(t string) string {
	if strings.Contains(t, "any later version") {
		return "-or-later"
	}

	return "-only"
}

func sorted(m map[string]bool) []string {
	var r []string
	for k := range m {
		r = append(r, k)
	}
	sort.Strings(r)
	return r
}

const headerSectionTitle = "5. Notices in comments of the Go sources"

// noticeLicenses groups the notices by license, in the order of headerNotices.
func noticeLicenses() (r [][]*headerNotice) {
	for i, n := range headerNotices {
		if i == 0 || n.license != headerNotices[i-1].license {
			r = append(r, nil)
		}
		r[len(r)-1] = append(r[len(r)-1], n)
	}
	return r
}

// docLink returns the path of the document to relative to the directory of
// the document from, both as given on the command line, for a Markdown link.
func docLink(from, to string) string {
	abs := func(p string) string {
		if filepath.IsAbs(p) {
			return p
		}

		return filepath.Join(root, p)
	}
	r, err := filepath.Rel(filepath.Dir(abs(from)), abs(to))
	if err != nil {
		return filepath.ToSlash(to)
	}

	return filepath.ToSlash(r)
}

// headerSection renders the summary of the notices found in comments, one row
// per license, for LICENSE-3RD-PARTY.md.
func headerSection(p func(string, ...any)) {
	libc := "`modernc.org/libc`"
	for _, c := range sections[secLinked] {
		if c.name == "modernc.org/libc" {
			libc = fmt.Sprintf("`modernc.org/libc` %s", c.version)
		}
	}
	notes := docLink(*oOut, *oNotes)
	p("")
	p("## %s", headerSectionTitle)
	p("")
	p("%s", wrap("Most of the Go code in `lib/`, `vec/`, `vfs/` and `modernc.org/libc` was generated "+
		"from C by `modernc.org/ccgo`, and the transpiler carries comments from the C it reads into the "+
		"generated files. The rest was written by hand, some of it adapted from other projects. Comments "+
		"in both kinds of file carry copyright and license notices. Most come from the system and "+
		"compiler headers of the target the code was generated for, such as the macOS SDK or GCC's own "+
		"headers; others from the C sources themselves, such as musl's, or from the projects hand-written "+
		"code was adapted from. They are listed so that a review of the sources finds every one of them "+
		"accounted for."))
	p("")
	p("%s", wrap("Comments are not compiled, so the text of a notice does not reach a binary. This section "+
		"records which notices the Go files contain and where. It does not say what the code around a "+
		"notice contributes to a program, nor what, if anything, a notice requires of you."))
	p("")
	p("%s", wrap(fmt.Sprintf("Scanned: for each package of this module and of %s that `go list -deps ./...` "+
		"reports, with `CGO_ENABLED=0`, for any of the %d targets the builders test, the Go files "+
		"`go mod vendor` copies: every one in the package's directory except tests and files tagged "+
		"`ignore`, generated or hand-written, whether a target compiles it or not. A notice only in "+
		"files no target compiles is listed with no targets. Left out are SQLite's blessing, the "+
		"notices of the authors of this module, of `modernc.org/libc` and of Go, whose licenses are "+
		"listed above, and the package documentation of this module, which only restates what "+
		"sections 1 to 4 say about licenses. A notice found in several files is listed once.", libc, len(allTargets))))
	p("")
	p("%s", wrap(fmt.Sprintf("The License column gives what a notice's SPDX lines say, if it has any, and "+
		"every license read from its text that they do not cover; a comment that states two "+
		"licenses is filed under both. It is a reading aid. The texts, each with the targets and "+
		"packages it appears in, a file it was taken from and where its label comes from, are in "+
		"[%s](%s), a file of their own because of their size.", filepath.Base(*oNotes), notes)))
	p("")
	if len(headerNotices) == 0 {
		p("None found.")
		return
	}

	p("%s", wrap("Each notice is counted once, in the row of its whole label, so a license that is also "+
		"part of combined labels, such as BSD-4-Clause in \"APSL-2.0 + BSD-4-Clause\", has notices in "+
		"those rows as well."))
	p("")
	p("| License | Notices | Targets |")
	p("| --- | --- | --- |")
	for _, g := range noticeLicenses() {
		targets := map[string]bool{}
		for _, n := range g {
			for t := range n.targets {
				targets[t] = true
			}
		}
		lic := g[0].license
		p("| [%s](%s#%s) | %d | %s |", lic, notes, licenseAnchor(lic), len(g), targetList(targets))
	}
}

// generateNotices renders the notices file: every notice of section 5,
// verbatim.
func generateNotices() string {
	w := &strings.Builder{}
	p := func(f string, args ...any) { fmt.Fprintf(w, f+"\n", args...) }

	p("# Notices in comments of the Go sources")
	p("")
	p("%s", wrap(fmt.Sprintf("Generated by `make sbom` from the tree; do not edit. This file holds the texts for "+
		"[section 5 of %s](%s#%s), which says what was scanned and how, and which version of "+
		"`modernc.org/libc`.", filepath.Base(*oOut), docLink(*oNotes, *oOut), anchor(headerSectionTitle))))
	p("")
	p("%s", wrap("Each notice below is in a comment of a Go file of this module or of `modernc.org/libc`. "+
		"Most were carried over by `modernc.org/ccgo` from the C it transpiled: from the system and "+
		"compiler headers of the target the code was generated for, and from the C sources themselves. "+
		"Others are in hand-written code adapted from other projects. Comments are not compiled, so the "+
		"text of a notice does not reach a binary. This file records which notices the Go files contain "+
		"and where. It does not say what the code around a notice contributes to a program, nor what, "+
		"if anything, a notice requires of you."))
	p("")
	p("%s", wrap("Each notice is listed once, verbatim as the whole comment that holds it, with the "+
		"comment above it if that one mentions a copyright or license and ends with a colon, such as "+
		"\"the original LICENSE file reproduced below:\", and with the targets "+
		"that compile a file carrying it (\"none\" if only files no target compiles do), the packages "+
		"whose directories have such a file, and the file its text was taken from: of the files that "+
		"have it, the one whose path sorts first. Paths are relative to the module root; those starting "+
		"with `modernc.org/libc/` are in that module. A notice is filed under what its SPDX lines say, "+
		"if it has any, and every license read from its text that they do not cover; each "+
		"entry says which is which. Labels are a reading aid, the text is what counts. A notice's "+
		"identifier is derived from its text, starting at its first line that mentions a copyright, a "+
		"license or the public domain, or at the lines naming an author right above that one, so it "+
		"stays the same as long as that text does."))
	p("")
	p("%s", wrap(fmt.Sprintf("Targets, and what \"all\" below stands for: %s.", strings.Join(allTargets, ", "))))
	if len(headerNotices) == 0 {
		p("")
		p("None found.")
		return w.String()
	}

	groups := noticeLicenses()
	p("")
	for _, g := range groups {
		p("- [%s](#%s): %d", g[0].license, licenseAnchor(g[0].license), len(g))
	}
	for _, g := range groups {
		p("")
		p("<a id=\"%s\"></a>", licenseAnchor(g[0].license))
		p("")
		p("## %s", g[0].license)
		for _, n := range g {
			p("")
			p("<a id=\"%s\"></a>", n.id)
			p("")
			p("### %s", n.id)
			p("")
			p("- License: %s", n.source)
			p("- Targets: %s", targetList(n.targets))
			var pkgs []string
			for _, v := range sorted(n.pkgs) {
				pkgs = append(pkgs, "`"+v+"`")
			}
			p("- Packages: %s", strings.Join(pkgs, ", "))
			p("- Text from: `%s`", n.from)
			p("")
			f := fence(n.text)
			p("%stext", f)
			p("%s", n.text)
			p("%s", f)
		}
	}
	return w.String()
}

// licenseAnchor returns the anchor of a license's group in the notices file.
// It is set explicitly, because renderers derive heading anchors from text
// like "APSL-2.0 + BSD-4-Clause" in different ways.
// A "+" is spelled out, so that GPL-2.0+ and GPL-2.0 get different anchors.
func licenseAnchor(label string) string {
	a := anchor(strings.ReplaceAll(label, "+", " plus "))
	return "license-" + strings.Join(strings.FieldsFunc(a, func(r rune) bool { return r == '-' }), "-")
}

func targetList(m map[string]bool) string {
	switch len(m) {
	case 0:
		return "none"
	case len(allTargets):
		return "all"
	}

	return strings.Join(sorted(m), ", ")
}
