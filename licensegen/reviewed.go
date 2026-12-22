// Copyright 2026 The Sqlite Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

//go:build none
// +build none

package main

// reviewed holds every license text the generator reads, and every file of a
// module that licenseLike takes for one and scan skips, that a person has
// read, keyed by digest of the text as mustRead returns it, with the licenses
// that person found in it, named as notCopyleft names them. copyleftProse
// refuses a text that is not here, so a new or changed text stops the
// generator until someone reads it and adds its line; the change that adds the
// line is where the reading is reviewed. A text a person cannot vouch for does
// not get a line. A file scan skips that holds no license, such as source code
// named for its copyright, gets {noLicense}.
//
// The comment of a line says where the text was found when the line was
// added. The lines below were added on 2026-12-20, but where the comment gives
// another date, each text compared word by word with another copy of its
// license: the BSD texts with that of golang.org/x/mod, the MIT texts with that
// of github.com/dustin/go-humanize, Apache-2.0 with google.golang.org/grpc's,
// which it is byte for byte, and MPL-2.0 with
// github.com/hashicorp/go-multierror's.
var reviewed = map[string][]string{
	// github.com/chzyer/readline LICENSE
	"72dcc1b459af137bb4b3d919b51bdea63e7c55bbe99ac565abfcf675d8de8d9b": {"MIT"},
	// github.com/dustin/go-humanize LICENSE
	"a387ca71c7aabd58fc62bd0cf0ba19e33bc0577fa4b19eae8bfa77d960167c90": {"MIT"},
	// github.com/google/pprof LICENSE
	"43070e2d4e532684de521b885f385d0841030efa2b1a20bafb76133a5e1379c1": {"Apache-2.0"},
	// github.com/google/pprof third_party/svgpan/LICENSE, with a clause on
	// the views of the author.
	"c7287a4cbffa1871b367cd7ad6fab60741e3ba193853e784db3e7957e8f85969": {"BSD-3-Clause"},
	// github.com/google/uuid LICENSE
	"321fb0f91d22066280c16c283b4a52e20e0e356ebc78409b321aff26d7cd33d1": {"BSD-3-Clause"},
	// github.com/hashicorp/golang-lru/v2 LICENSE, Exhibits A and B included
	// as templates.
	"ba36895caa0717b51eacc64ad50ef0b399482e1b82b93cfcdd065307409b3d9d": {"MPL-2.0"},
	// github.com/hashicorp/golang-lru/v2 simplelru/LICENSE_list
	"6ee901d7b316cbec34128f33a958dd2ed2e3acf515fa3f0773e65a14dc5de939": {"BSD-3-Clause"},
	// github.com/ianlancetaylor/demangle LICENSE
	"85f443f07d59f2d078084211f41e09643655f2ced1dc59c21fc6d49ae5831fc5": {"BSD-3-Clause"},
	// github.com/mattn/go-isatty LICENSE
	"d89fcc814b3a952be93ec81dfe931000d4a806daa4136156179786d07e7f318c": {"MIT"},
	// github.com/ncruces/go-strftime LICENSE
	"947965049514d1723ceec907355fb729c78fe231f1c0965b5eda7c1a88475cab": {"MIT"},
	// github.com/remyoudompheng/bigfft LICENSE
	"fa5d72757c7d3472a835edbc1192f16e972bf8d1de261eaacc33f06ce47884b5": {"BSD-3-Clause"},
	// golang.org/x/mod, golang.org/x/sync, golang.org/x/sys and
	// golang.org/x/tools LICENSE
	"22975ebe413674bc619428a26e53412013dccffa69e2f27100dbd8d946fde287": {"BSD-3-Clause"},
	// modernc.org/cc/v4 LICENSE
	"8e69d2a23476b1aff15d04d02af3cc002fd3ac8f1b83c7bde15b71704f6089e7": {"BSD-3-Clause"},
	// modernc.org/cc/v4 testdata/jhjourdan/LICENSE
	"96321334576164206e22e39aa6728e04926ac66bc2783a1b0614124b4ac87a6c": {"BSD-3-Clause"},
	// modernc.org/ccgo/v4 LICENSE
	"a0bc18bafeb0635a4b011a5b8445a6c9bbe7d267dfdc26a44b6e28f8abac363c": {"BSD-3-Clause"},
	// modernc.org/fileutil LICENSE
	"0904586987de850ebddb6dc291d0f9d42092d264dd46d932685e8e0e17089c1c": {"BSD-3-Clause"},
	// modernc.org/fileutil falloc/LICENSE, hdb/LICENSE and storage/LICENSE
	"3c24bc9819665c8659d1f9bd8d022d4f5d29d255ed0d90030fcc0a919d25383f": {"BSD-3-Clause"},
	// modernc.org/gc/v2 and modernc.org/gc/v3 LICENSE, two BSD-3-Clause
	// texts, the second that of the Go code they are based on.
	"7d867fa37ee60dc93587937e8cbafaca264694e4a3609b881e819f2660bb7dba": {"BSD-3-Clause"},
	// modernc.org/goabi0 LICENSE
	"c62157a463e5e95225d74ea7ef79706e82df8e1d175c34d0c18b83de1bcd1d5d": {"BSD-3-Clause"},
	// modernc.org/libc LICENSE
	"7d1d14fc62bf1284cfe79e73337e8906503e7cfd7589b27801f343dc3b68bd51": {"BSD-3-Clause"},
	// modernc.org/libc LICENSE-3RD-PARTY.md: Go, musl libc, go-netdb and
	// NixOS/nixpkgs. Besides MIT, musl's COPYRIGHT names a 2-clause BSD
	// license, public domain with a permissive fallback, an unnamed BSD
	// license and "extremely permissive terms" for parts of musl; none is
	// copyleft.
	"de2e7c240a45e22cd9f3e4e627cee0f64e23425dee2ab3adb89862f208deb83a": {"BSD-3-Clause", "MIT", "BSD-2-Clause", "public domain"},
	// modernc.org/libc testdata/nsz.repo.hu/libc-test/src/math/crlibm/COPYING,
	// for the crlibm test vectors next to it.
	"f81b37841976c7e7b6b2ad25bfd437f358e9f9f2ef2c2e7611db2f18a8aa3677": {"GPL-2.0"},
	// modernc.org/libc testdata/nsz.repo.hu/libc-test/COPYRIGHT, added on
	// 2026-12-21. Its grant is the MIT text. It also says the math tests use
	// numbers under BSD and GPL licenses, and points to src/math/ucb and
	// src/math/crlibm: the GPL is crlibm's, whose COPYING has the line above.
	"a65632747f840b90a0e58ea1db8357a0afaedb8af6adf5a05033eef189cf0aa9": {"MIT"},
	// modernc.org/mathutil LICENSE
	"cb501d1d52603ec4eca54379a73ffe097a3de1b8c2cfdef7bd5f0a90f143c8c8": {"BSD-3-Clause"},
	// modernc.org/mathutil mersenne/LICENSE
	"f419c39af3507dd854686e72346456077f3f6df0a622b53471060c960007a102": {"BSD-3-Clause"},
	// modernc.org/memory LICENSE
	"548392101458709aa48b0f2eec64c26110c55a4052c5137eb226ff8449f3eef4": {"BSD-3-Clause"},
	// modernc.org/memory LICENSE-GO and modernc.org/token LICENSE; on
	// 2026-12-21 also modernc.org/gc/v3 GO-LICENSE, the same text
	"4214d8afcc3620b7fb7aa9c7695e8f659a90011a830caf0e0c72a385d7d3b2a5": {"BSD-3-Clause"},
	// modernc.org/memory LICENSE-LOGO, a link to the Wikimedia Commons page
	// of the logo, read 2026-12-20. The original file, by The Chromium
	// Project, is under CC BY 2.5. The changes that removed the Chrome icon
	// are under CC0 1.0, which leaves the retouched file under CC BY 2.5.
	"ce9c578c2968e316b80b180c3f5a5d70a8f32f37256c1bcf944a5de4f9f4eb59": {"CC-BY-2.5"},
	// modernc.org/memory LICENSE-MMAP-GO
	"8be7c4c565e0494bc141ccbb3afba66df40fddeb4fb4d23c24488fd52c257399": {"BSD-3-Clause"},
	// modernc.org/opt LICENSE
	"308c05e64fe56706f2409abd01b0ad5d164eadab0597f745fa1a98e0a35deec0": {"BSD-3-Clause"},
	// modernc.org/sortutil LICENSE
	"12794d5f71370f7629a09f130f67e6a3b45a1d6f1b18174c11e9bb8dbad1170b": {"BSD-3-Clause"},
	// modernc.org/strutil LICENSE
	"329dc7ec18248ad1946069fcb70783b30d630342363ef3728d79a132142af034": {"BSD-3-Clause"},
	// LICENSE-SQLITE of this repository, for SQLite, its test_demovfs.c and
	// its test suite.
	"14088888f59c8feb910cb6cad319c6f5cddc751201662f3c09ac7b3d4ae04bfa": {"public domain"},
	// LICENSE-SQLITE_VEC of this repository
	"6707baa83c08448bedb4ff73c75c1ab1ff64a03eff76206842d77b1394062226": {"MIT"},
}
