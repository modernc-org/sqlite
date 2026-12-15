// Copyright 2026 The Sqlite Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

//go:build none
// +build none

package main

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"go/scanner"
	"go/token"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

// Transpiling C for a target means reading that target's system and compiler
// headers, and ccgo carries comments from them into the generated Go: the
// license notices of the macOS SDK, glibc, the BSDs, illumos, mingw-w64, GCC
// and clang among them, plus a few from the C sources themselves. Those
// notices are in the sources this module and modernc.org/libc ship, so the
// inventory accounts for them: section 5 of LICENSE-3RD-PARTY.md summarizes
// them, and noticesFile holds them, verbatim, with the targets, packages and a
// file they appear in. Nothing else in the inventory names them: they belong
// to no component.
//
// noticesFile changes only when the notices do. It names files, not lines,
// and no versions, and a notice's identifier is derived from its words, so a
// re-vendoring that only moves notices within their files, or a libc bump that
// keeps them where they were, leaves it as it was.

// noticesFile is the default name of the document generateNotices writes. Like
// LICENSE-3RD-PARTY.md, it is named for the LICENSE prefix, so that `go mod
// vendor` copies it.
const noticesFile = "LICENSE-3RD-PARTY-NOTICES.md"

// A headerNotice is one distinct notice comment found in generated code.
type headerNotice struct {
	id      string
	key     string // the comment's words, decoration and layout stripped
	text    string // the comment as found in from
	from    string // the file text was taken from, as shown to the reader
	license string
	targets map[string]bool
	pkgs    map[string]bool
}

var (
	headerNotices []*headerNotice

	generatedRE = regexp.MustCompile(`(?m)^// Code generated .* DO NOT EDIT\.$`)
	spdxLineRE  = regexp.MustCompile(`SPDX-License-Identifier:\s*([^\n*]+?)\s*(?:\*/)?\s*(?:\n|$)`)
	wordsRE     = regexp.MustCompile(`[A-Za-z0-9]+`)

	// Notices of the projects whose code this inventory already accounts for:
	// SQLite's blessing stands in for a copyright notice in its sources, the
	// rest are this module's own authors, modernc.org/libc's and Go's, all
	// covered by license files listed above.
	ownNotices = []string{
		"The author disclaims copyright to this source code",
		"The Sqlite Authors",
		"The Libc Authors",
		"The libsqlite3-go Authors",
		"The Go Authors",
	}
)

// collectHeaders scans the generated Go files of this module and of
// modernc.org/libc that are compiled for any of the targets, for comments that
// look like a copyright or license notice.
func collectHeaders() {
	byKey := map[string]*headerNotice{}
	scanned := map[string][]string{}
	for _, target := range allTargets {
		goos, goarch, _ := strings.Cut(target, "/")
		out := runEnv([]string{"GOOS=" + goos, "GOARCH=" + goarch, "CGO_ENABLED=0", "GOFLAGS="},
			"list", "-deps", "-f", `{{if .Module}}{{.Module.Path}}{{"\t"}}{{.Module.Dir}}{{"\t"}}{{.ImportPath}}{{"\t"}}{{.Dir}}{{range .GoFiles}}{{"\t"}}{{.}}{{end}}{{end}}`, "./...")
		for _, line := range strings.Split(out, "\n") {
			f := strings.Split(line, "\t")
			if len(f) < 4 || (f[0] != "modernc.org/sqlite" && f[0] != "modernc.org/libc") {
				continue
			}

			mod, modDir, pkg, dir := f[0], f[1], f[2], f[3]
			for _, name := range f[4:] {
				path := filepath.Join(dir, name)
				rel, err := filepath.Rel(modDir, path)
				if err != nil {
					log.Fatal(err)
				}

				shown := filepath.ToSlash(rel)
				if mod != "modernc.org/sqlite" {
					shown = mod + "/" + shown
				}
				raws, ok := scanned[path]
				if !ok {
					raws = noticeComments(path)
					scanned[path] = raws
				}
				for _, raw := range raws {
					key := strings.Join(wordsRE.FindAllString(raw, -1), " ")
					n := byKey[key]
					if n == nil {
						n = &headerNotice{key: key, targets: map[string]bool{}, pkgs: map[string]bool{}}
						byKey[key] = n
						headerNotices = append(headerNotices, n)
					}
					n.targets[target] = true
					n.pkgs[pkg] = true
					// go list's order depends on the target, so keep the copy
					// from the file that sorts first, and of the copies in it
					// that differ only in layout, the one that sorts first.
					if n.text == "" || shown < n.from || shown == n.from && raw < n.text {
						n.text = raw
						n.from = shown
						n.license = noticeLicense(raw)
					}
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
	// An identifier derived from the words, not from the position, keeps every
	// other identifier, and so every other line of noticesFile, as it was when
	// a notice comes or goes.
	ids := map[string]string{}
	for _, n := range headerNotices {
		sum := sha256.Sum256([]byte(n.key))
		n.id = fmt.Sprintf("H-%x", sum[:4])
		if k, ok := ids[n.id]; ok {
			log.Fatalf("notice identifier %s names two notices; derive it from more of the hash:\n%s\n%s", n.id, k, n.key)
		}

		ids[n.id] = n.key
	}
}

func (n *headerNotice) firstPkg() string { return sorted(n.pkgs)[0] }

// noticeComments returns the comments of a generated Go file that look like a
// third-party copyright or license notice. A run of line comments on
// consecutive lines counts as one comment, as in go/ast.
func noticeComments(path string) (r []string) {
	src, err := os.ReadFile(path)
	if err != nil {
		log.Fatal(err)
	}

	head := src
	if i := bytes.Index(src, []byte("\npackage ")); i >= 0 {
		head = src[:i]
	}
	if !generatedRE.Match(head) {
		return nil
	}

	fset := token.NewFileSet()
	file := fset.AddFile(path, -1, len(src))
	var s scanner.Scanner
	s.Init(file, src, nil, scanner.ScanComments)
	var group []string
	lastLine := -1
	seen := map[string]bool{}
	flush := func() {
		if len(group) != 0 {
			if c := strings.Join(group, "\n"); isHeaderNotice(c) && !seen[c] {
				seen[c] = true
				r = append(r, c)
			}
		}
		group = group[:0]
	}
	for {
		pos, tok, lit := s.Scan()
		switch {
		case tok == token.EOF:
			flush()
			return r
		case tok == token.COMMENT:
			line := file.Line(pos)
			if !strings.HasPrefix(lit, "//") || line != lastLine+1 || len(group) == 0 || !strings.HasPrefix(group[len(group)-1], "//") {
				flush()
			}
			group = append(group, strings.TrimRight(lit, " \t\r"))
			lastLine = line + strings.Count(lit, "\n")
		case tok == token.SEMICOLON && lit == "\n":
			// Inserted by the scanner, not in the source.
		default:
			flush()
		}
	}
}

func isHeaderNotice(c string) bool {
	for _, v := range ownNotices {
		if strings.Contains(c, v) {
			return false
		}
	}

	for _, v := range []string{"Copyright", "COPYRIGHT", "SPDX-License-Identifier", "License", "LICENSE", "Public Domain", "public domain"} {
		if strings.Contains(c, v) {
			return true
		}
	}
	return false
}

// noticeLicense names the license a notice states, as an SPDX expression where
// the notice gives one or the text is unambiguous. It is a reading aid: the
// text itself is reproduced in full.
func noticeLicense(c string) string {
	if m := spdxLineRE.FindStringSubmatch(c); m != nil {
		return strings.TrimSpace(m[1])
	}

	flat := spaceRE.ReplaceAllString(strings.NewReplacer("//", " ", "/*", " ", "*/", " ", "*", " ").Replace(c), " ")
	has := func(s string) bool { return strings.Contains(flat, s) }
	switch {
	case has("Apple Public Source License Version 1.1"):
		return "APSL-1.1"
	case has("Apple Public Source License Version 2.0"):
		return "APSL-2.0"
	case has("Apache License v2.0 with LLVM Exceptions"):
		return "Apache-2.0 WITH LLVM-exception"
	case has("GCC Runtime Library Exception"):
		return "GPL-3.0-or-later WITH GCC-exception-3.1"
	case has("GNU Lesser General Public License") && has("version 2.1") && has("any later version"):
		return "LGPL-2.1-or-later"
	case has("GNU Lesser General Public License"):
		return "LGPL"
	case has("GNU General Public License"):
		return "GPL"
	case has("Common Development and Distribution License"):
		return "CDDL-1.0"
	case has("Redistribution and use in source and binary forms"):
		switch {
		case has("advertising materials"):
			return "BSD-4-Clause"
		case has("Neither the name") || has("neither the name") || has("may be used to endorse"):
			return "BSD-3-Clause"
		}
		return "BSD-2-Clause"
	case has("Permission to use, copy, modify, and") && has("distribute this software for any"):
		return "ISC"
	case has("Permission is hereby granted, free of charge"):
		return "MIT"
	case has("Public Domain") || has("public domain"):
		return "public domain"
	case has("Copyright") || has("COPYRIGHT"):
		return "copyright notice only"
	}
	return "see text"
}

func sorted(m map[string]bool) []string {
	var r []string
	for k := range m {
		r = append(r, k)
	}
	sort.Strings(r)
	return r
}

const headerSectionTitle = "5. Notices in the generated code"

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

// headerSection renders the summary of the notices found in generated code,
// one row per license, for LICENSE-3RD-PARTY.md.
func headerSection(p func(string, ...any)) {
	libc := "`modernc.org/libc`"
	for _, c := range sections[secLinked] {
		if c.name == "modernc.org/libc" {
			libc = fmt.Sprintf("`modernc.org/libc` %s", c.version)
		}
	}
	p("")
	p("## %s", headerSectionTitle)
	p("")
	p("%s", wrap("The Go code in `lib/`, `vec/` and `vfs/`, and much of `modernc.org/libc`, was generated "+
		"from C by `modernc.org/ccgo`, and the transpiler carries comments from the C it reads into the "+
		"generated files. Most of the copyright and license notices among them come from the system and "+
		"compiler headers of the target the code was generated for, such as the macOS SDK or GCC's own "+
		"headers; a few come from the C sources themselves, such as musl's. They are listed so that "+
		"a review of the sources finds every one of them accounted for."))
	p("")
	p("%s", wrap("Comments are not compiled, so the text of a notice does not reach a binary. This section "+
		"records which notices the generated files contain and where. It does not say what the C around "+
		"a notice contributed to the generated code, nor what, if anything, a notice requires of you."))
	p("")
	p("%s", wrap(fmt.Sprintf("Scanned: every generated file (one carrying a `// Code generated ... DO NOT EDIT.` "+
		"line) of this module and of %s that `go list -deps ./...` reports compiled, with `CGO_ENABLED=0`, "+
		"for any of the %d targets the builders test. Left out are SQLite's blessing and the notices of "+
		"the authors of this module, of `modernc.org/libc` and of Go, whose licenses are listed above. "+
		"A notice found in several files is listed once. The License column reads the notice's "+
		"own SPDX line where it has one and its text otherwise. It is a reading aid: the texts, each "+
		"with the targets and packages it appears in and a file it was taken from, are in "+
		"[%s](%s), a file of their own because of their size.", libc, len(allTargets), noticesFile, noticesFile)))
	p("")
	if len(headerNotices) == 0 {
		p("None found.")
		return
	}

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
		p("| [%s](%s#%s) | %d | %s |", lic, noticesFile, anchor(lic), len(g), targetList(targets))
	}
}

// generateNotices renders noticesFile: every notice of section 5, verbatim.
func generateNotices() string {
	w := &strings.Builder{}
	p := func(f string, args ...any) { fmt.Fprintf(w, f+"\n", args...) }

	p("# Notices in the generated code")
	p("")
	p("%s", wrap(fmt.Sprintf("Generated by `make sbom` from the tree; do not edit. This file holds the texts for "+
		"[section 5 of LICENSE-3RD-PARTY.md](LICENSE-3RD-PARTY.md#%s), which says what was scanned and "+
		"how, and which version of `modernc.org/libc`.", anchor(headerSectionTitle))))
	p("")
	p("%s", wrap("Each notice below is a comment that `modernc.org/ccgo` carried from the C it transpiled "+
		"into the generated Go files of this module or of `modernc.org/libc`. Most come from the system "+
		"and compiler headers of the target the code was generated for, a few from the C sources "+
		"themselves. Comments are not compiled, so the text of a notice does not reach a binary. This "+
		"file records which notices the generated files contain and where. It does not say what the C "+
		"around a notice contributed to the generated code, nor what, if anything, a notice requires of you."))
	p("")
	p("%s", wrap("Each notice is listed once, verbatim, with the targets and packages whose generated files "+
		"carry it, and the file its text was taken from: of the files that have it, the one whose path "+
		"sorts first. Paths are relative to the module root; those starting with `modernc.org/libc/` are "+
		"in that module. A notice is filed under the license it states, read from its own SPDX line "+
		"where it has one and from its text otherwise; that is a reading aid, the text is what counts. "+
		"Its identifier is derived from its words, so it stays the same as long as the text does."))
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
		p("- [%s](#%s): %d", g[0].license, anchor(g[0].license), len(g))
	}
	for _, g := range groups {
		p("")
		p("## %s", g[0].license)
		for _, n := range g {
			p("")
			p("<a id=\"%s\"></a>", n.id)
			p("")
			p("### %s", n.id)
			p("")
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

func targetList(m map[string]bool) string {
	if len(m) == len(allTargets) {
		return "all"
	}

	return strings.Join(sorted(m), ", ")
}
