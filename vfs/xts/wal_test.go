// Copyright 2026 The Sqlite Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package xts

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"math/rand"
	"testing"
)

// walHeader makes a header as SQLite writes it on a little-endian machine.
func walHeader(pageSize int, ckpt, salt1, salt2 uint32) []byte {
	h := make([]byte, walHeaderSize)
	binary.BigEndian.PutUint32(h[0:], walMagic)
	binary.BigEndian.PutUint32(h[8:], uint32(pageSize))
	binary.BigEndian.PutUint32(h[12:], ckpt)
	binary.BigEndian.PutUint32(h[16:], salt1)
	binary.BigEndian.PutUint32(h[20:], salt2)
	walHeaderSet(h, walVersion)
	return h
}

func newTestWAL(t testing.TB, st store) *walFile {
	return newWALFile(st, testCipher(t, labelWAL), &walShared{})
}

// extent is where a frame is stored: the frame that begins on a block has
// the block its page ends in, the frame after it begins 8 bytes late.
func extent(start, pageSize int64) (lo, hi int64) {
	if start%blockSize == 0 {
		return start, start + walFrameHeader + pageSize + 8
	}

	return start + 8, start + walFrameHeader + pageSize
}

// walWriter writes a log the way wal.c does, through a layout and into a
// model, and checks what the layout does to the store at every step.
type walWriter struct {
	t        *testing.T
	f        *walFile
	st       *memStore
	m        *plainModel
	pageSize int64
	sector   int64
	salts    []byte
	synced   int64 // the sync point of the last syncing commit
	marker   []byte
	rnd      *rand.Rand
}

func (w *walWriter) frameOff(i int64) int64 {
	return walHeaderSize + (i-1)*(walFrameHeader+w.pageSize)
}

// header writes the header of a new generation of the log.
func (w *walWriter) header(ckpt, salt1, salt2 uint32) {
	h := walHeader(int(w.pageSize), ckpt, salt1, salt2)
	w.salts = bytes.Clone(h[walSaltsAt:walCksumAt])
	w.synced = 0
	w.write(h, 0)

	// What the log held before is of another generation.
	clear(w.m.written[min(walHeaderSize, len(w.m.written)):])
}

// write is one xWrite of SQLite. The store may change only where the frame
// that is written is stored, not below the block of the first byte written,
// and not below the last sync point. It changes only sectors the write
// touches, but for the first 8 bytes of a frame that begins in the middle of
// a block, which are stored in the block after them.
func (w *walWriter) write(p []byte, off int64) {
	w.t.Helper()
	before := len(w.st.writes)
	if err := w.f.write(p, off); err != nil {
		w.t.Fatalf("write [%d, %d): %v", off, off+int64(len(p)), err)
	}

	w.m.write(p, off)
	end := off + int64(len(p))
	lo, hi, floor := int64(0), int64(walHeaderSize), int64(0)
	alone := false
	if off >= walHeaderSize {
		start := w.frameOff((off-walHeaderSize)/(walFrameHeader+w.pageSize) + 1)
		if end > start+walFrameHeader+w.pageSize {
			w.t.Fatalf("write [%d, %d) is not in one frame", off, end)
		}

		lo, hi = extent(start, w.pageSize)
		floor = roundDown(off)
		alone = start%blockSize != 0 && end <= start+8
	}

	for _, s := range w.st.writes[before:] {
		if s.off < lo || s.off+s.n > hi {
			w.t.Fatalf("write [%d, %d) changed the store at [%d, %d), outside of its frame at [%d, %d)", off, end, s.off, s.off+s.n, lo, hi)
		}

		if s.off < floor {
			w.t.Fatalf("write [%d, %d) changed the store at %d, below its first block", off, end, s.off)
		}

		if !alone && (s.off/w.sector < off/w.sector || (s.off+s.n-1)/w.sector > (end-1)/w.sector) {
			w.t.Fatalf("write [%d, %d) changed the store at [%d, %d), in a sector of %d it does not touch", off, end, s.off, s.off+s.n, w.sector)
		}

		if s.off < w.synced && off >= w.synced {
			w.t.Fatalf("write [%d, %d) changed the store at %d, below the sync point %d", off, end, s.off, w.synced)
		}
	}
}

// log is walWriteToLog: a write that crosses the sync point is cut there.
func (w *walWriter) log(p []byte, off, syncPoint int64) {
	if off < syncPoint && off+int64(len(p)) >= syncPoint {
		first := syncPoint - off
		w.write(p[:first], off)
		w.synced = syncPoint
		p, off = p[first:], off+first
		if len(p) == 0 {
			return
		}
	}

	w.write(p, off)
}

// frameHeader makes the header of a frame in its final form: a page number
// that is not 0, the salts of the log, and the rest random.
func (w *walWriter) frameHeader() []byte {
	hdr := make([]byte, walFrameHeader)
	w.rnd.Read(hdr)
	hdr[3] |= 1
	copy(hdr[8:], w.salts)
	return hdr
}

// provisional makes the header of a frame as SQLite writes it while the
// checksums of the transaction are to be computed again: the page number
// and the size of the database, and 16 zero bytes.
func (w *walWriter) provisional() []byte {
	hdr := w.frameHeader()
	clear(hdr[8:])
	return hdr
}

// frame is walWriteOneFrame: the header, then the page.
func (w *walWriter) frame(i int64, syncPoint int64) {
	page := make([]byte, w.pageSize)
	w.rnd.Read(page)
	copy(page[w.rnd.Intn(len(page)-len(w.marker)):], w.marker)
	w.log(w.frameHeader(), w.frameOff(i), syncPoint)
	w.log(page, w.frameOff(i)+walFrameHeader, syncPoint)
}

// commit writes n frames and syncs as a commit under synchronous=FULL does:
// copies of the last frame up to the next sector boundary, cut at it.
func (w *walWriter) commit(first, n int64) (next int64) {
	for i := first; i < first+n; i++ {
		w.frame(i, 0)
	}

	off := w.frameOff(first + n)
	syncPoint := (off + w.sector - 1) / w.sector * w.sector
	next = first + n
	if syncPoint == off {
		w.synced = syncPoint
		return next
	}

	for ; w.frameOff(next) < syncPoint; next++ {
		w.frame(next, syncPoint)
	}

	return next
}

// check reads the log back in the ways wal.c reads it.
func (w *walWriter) check(frames int64) {
	w.t.Helper()
	size, err := w.f.size()
	if err != nil {
		w.t.Fatal(err)
	}

	if want := w.frameOff(frames + 1); size < want || size >= want+blockSize {
		w.t.Fatalf("the log of %d frames is %d bytes, want %d or up to the end of that block", frames, size, want)
	}

	checkRead(w.t, "header", w.f, w.m, size, 0, walHeaderSize)
	checkRead(w.t, "header checksum", w.f, w.m, size, walCksumAt, 8)
	checkRead(w.t, "all of it", w.f, w.m, size, 0, size)
	checkRead(w.t, "across the end of the header", w.f, w.m, size, walCksumAt, 40)
	for i := int64(1); i <= frames; i++ {
		off := w.frameOff(i)
		what := fmt.Sprintf("frame %d", i)
		checkRead(w.t, what, w.f, w.m, size, off, walFrameHeader+w.pageSize)
		checkRead(w.t, what+", page", w.f, w.m, size, off+walFrameHeader, w.pageSize)
		checkRead(w.t, what+", checksum", w.f, w.m, size, off+16, 8)
		checkRead(w.t, what+", header", w.f, w.m, size, off, walFrameHeader)
		checkRead(w.t, what+", page number", w.f, w.m, size, off, 8)
		checkRead(w.t, what+", salts", w.f, w.m, size, off+8, 8)
		if lo, hi := extent(off, w.pageSize); lo == off {
			// The block the page of this frame ends in: zeros after
			// the page.
			last := bytes.Clone(w.st.b[hi-blockSize : hi])
			w.f.c.decryptSalted(last, last, hi-blockSize, binary.LittleEndian.Uint64(w.salts))
			if !bytes.Equal(last[8:], make([]byte, 8)) {
				w.t.Fatalf("%s: the block its page ends in has % x after the page", what, last[8:])
			}
		}
	}

	if bytes.Contains(w.st.b, w.marker) {
		w.t.Fatal("the store holds page content in plain text")
	}
}

func newWALWriter(t *testing.T, pageSize, sector int64) *walWriter {
	st := &memStore{}
	return &walWriter{
		t: t, f: newTestWAL(t, st), st: st, m: &plainModel{},
		pageSize: pageSize, sector: sector,
		marker: []byte("plain text that must not reach the store"),
		rnd:    rand.New(rand.NewSource(pageSize + sector)),
	}
}

// The write shapes of wal.c: the header, frames as two writes each, commits
// that are padded to a sector and cut at its boundary, pages and frame
// headers rewritten in place, and the truncations.
func TestWALFileShapes(t *testing.T) {
	for _, pageSize := range []int64{512, 1024, 4096, 8192, 65536} {
		for _, sector := range []int64{512, 4096, 65536} {
			t.Run(fmt.Sprintf("page%d/sector%d", pageSize, sector), func(t *testing.T) {
				w := newWALWriter(t, pageSize, sector)
				w.header(0, 1, 2)
				if !walHeaderHas(w.st.b, walStoredVersion) || walHeaderHas(w.st.b, walVersion) {
					t.Fatalf("stored header % x: not the stored form", w.st.b[:walHeaderSize])
				}

				next := int64(1)
				for _, n := range []int64{1, 1, 2, 3, 1, 5, 1} {
					next = w.commit(next, n)
					w.check(next - 1)
				}

				// A page and then the frame headers rewritten in place,
				// as when a transaction writes a page twice.
				for _, i := range []int64{2, next - 1, 1} {
					page := make([]byte, pageSize)
					w.rnd.Read(page)
					w.synced = 0
					w.write(page, w.frameOff(i)+walFrameHeader)
					for j := i; j < next; j++ {
						w.write(w.frameHeader(), w.frameOff(j))
					}

					w.check(next - 1)
				}

				// A transaction that writes a page twice after the page
				// has gone to the log: the page is written in place, the
				// frames after it get provisional headers, and before
				// the commit every header from that page on is written
				// in its final form. A header cut at a sync point is
				// provisional in its two parts.
				first := next
				for i := first; i < first+5; i++ {
					w.frame(i, 0)
				}

				page := make([]byte, pageSize)
				w.rnd.Read(page)
				w.write(page, w.frameOff(first+1)+walFrameHeader)
				for i := first + 5; i < first+9; i++ {
					cut := int64(0)
					if i >= first+7 {
						cut = w.frameOff(i) + 8 + 8*(i%2)
					}

					w.log(w.provisional(), w.frameOff(i), cut)
					w.rnd.Read(page)
					w.log(page, w.frameOff(i)+walFrameHeader, cut)
				}

				next = first + 9
				w.synced = 0
				w.check(next - 1)
				for i := first + 1; i < next; i++ {
					w.write(w.frameHeader(), w.frameOff(i))
				}

				w.check(next - 1)

				// journal_size_limit: the log is cut at the end of a
				// frame of either kind and at sizes of no meaning. The
				// store is cut at the next block and nothing of it is
				// written.
				for _, size := range []int64{w.frameOff(5) + 1000, w.frameOff(5), w.frameOff(4), w.frameOff(3) + walFrameHeader + 7, w.frameOff(2) + 8, walHeaderSize + 1, walHeaderSize} {
					before, writes := bytes.Clone(w.st.b), len(w.st.writes)
					if err := w.f.truncate(size); err != nil {
						t.Fatal(err)
					}

					if want := min(roundUp(size), int64(len(before))); int64(len(w.st.b)) != want || !bytes.Equal(w.st.b, before[:want]) || len(w.st.writes) != writes {
						t.Fatalf("truncated to %d: the store is %d bytes, want the first %d as they were", size, len(w.st.b), want)
					}

					got, err := w.f.size()
					if err != nil {
						t.Fatal(err)
					}

					if got != roundUp(size) {
						t.Fatalf("truncated to %d, the file is %d bytes", size, got)
					}

					// Every frame that ends at or before the cut is
					// whole.
					w.m.b, w.m.written = w.m.b[:size], w.m.written[:size]
					frames := (size - walHeaderSize) / (walFrameHeader + pageSize)
					for i := int64(1); i <= frames; i++ {
						checkRead(t, fmt.Sprintf("frame %d after a cut at %d", i, size), w.f, w.m, got, w.frameOff(i), walFrameHeader+pageSize)
					}

					// The same cut again finds nothing to do.
					if err := w.f.truncate(size); err != nil || int64(len(w.st.b)) != roundUp(size) {
						t.Fatalf("truncated to %d again: %v, the store is %d bytes", size, err, len(w.st.b))
					}
				}

				// A cut does not make a log longer.
				if err := w.f.truncate(1 << 20); err != nil || len(w.st.b) != walHeaderSize {
					t.Fatalf("truncated to more than there is: %v, the store is %d bytes", err, len(w.st.b))
				}

				for _, size := range []int64{5, 0} {
					if err := w.f.truncate(size); err != nil {
						t.Fatal(err)
					}

					w.m.b, w.m.written = w.m.b[:size], w.m.written[:size]
					if got, err := w.f.size(); err != nil || got != size {
						t.Fatalf("truncated to %d, the file is %d bytes (%v)", size, got, err)
					}

					checkRead(t, fmt.Sprintf("after a cut at %d", size), w.f, w.m, size, 0, walHeaderSize)
				}

				// The next generation, over nothing.
				w.header(1, 3, 4)
				next = w.commit(1, 2)
				w.check(next - 1)
			})
		}
	}
}

// A log restarted over the frames of the generation before it: they read as
// noise, not as frames with the salts of the new header.
func TestWALFileRestart(t *testing.T) {
	w := newWALWriter(t, 1024, 512)
	w.header(0, 1, 2)
	next := w.commit(1, 6)
	frames := next - 1
	old := bytes.Clone(w.m.b)
	stored := bytes.Clone(w.st.b)
	w.header(1, 2, 0x55555555)
	for i := int64(1); i <= frames; i++ {
		off := w.frameOff(i)
		got := make([]byte, walFrameHeader+w.pageSize)
		if n, err := w.f.read(got, off); err != nil || n != len(got) {
			t.Fatalf("frame %d of the generation before: %d, %v", i, n, err)
		}

		was := old[off : off+int64(len(got))]
		if bytes.Equal(got[:8], was[:8]) || bytes.Equal(got[16:walFrameHeader], was[16:walFrameHeader]) || bytes.Equal(got[walFrameHeader:], was[walFrameHeader:]) {
			t.Fatalf("frame %d of the generation before reads as it was written", i)
		}

		// The frame that begins in the middle of a block gets its salts
		// from the header: the rest of its header must not check out.
		if i%2 == 0 && !bytes.Equal(got[8:16], w.salts) {
			t.Fatalf("frame %d: salts % x, want those of the header % x", i, got[8:16], w.salts)
		}

		if i%2 == 1 && bytes.Equal(got[8:16], w.salts) {
			t.Fatalf("frame %d of the generation before has the salts of the new header", i)
		}
	}

	// The same frames written again under the new salts are other bytes
	// in the store.
	w.rnd = rand.New(rand.NewSource(1024 + 512))
	if got := w.commit(1, 6) - 1; got != frames {
		t.Fatalf("%d frames the second time, %d the first", got, frames)
	}

	w.check(frames)
	for off := int64(walHeaderSize); off+blockSize <= int64(len(stored)); off += blockSize {
		if bytes.Equal(stored[off:off+blockSize], w.st.b[off:off+blockSize]) {
			t.Fatalf("the block at %d of two generations is the same", off)
		}
	}
}

// faultStore is a store whose next write applies only its first bytes and
// then fails.
type faultStore struct {
	memStore
	at   int // the write to fail, counted from 0; -1 for none
	keep int // how many of its bytes are written
	n    int
}

var errFault = errors.New("the store failed")

// uncutStore is a store that cannot be truncated.
type uncutStore struct{ memStore }

func (s *uncutStore) truncate(int64) error { return errFault }

// A log that cannot be cut, which SQLite does not take for an error when it
// only limits the size of a log: nothing of it is changed, what it holds is
// read as before, by this handle and by one that comes later, and it is
// written further.
func TestWALFileFailedCut(t *testing.T) {
	st := &uncutStore{}
	c := testCipher(t, labelWAL)
	f := newWALFile(st, c, &walShared{})
	m := &plainModel{}
	h := walHeader(512, 0, 3, 4)
	write := func(p []byte, off int64) {
		t.Helper()
		if err := f.write(bytes.Clone(p), off); err != nil {
			t.Fatal(err)
		}

		m.write(p, off)
	}

	frame := func(i int64, n byte) {
		p := bytes.Repeat([]byte{n}, walFrameHeader+512)
		copy(p[8:], h[walSaltsAt:walCksumAt])
		off := walHeaderSize + (i-1)*(walFrameHeader+512)
		write(p[:walFrameHeader], off)
		write(p[walFrameHeader:], off+walFrameHeader)
	}

	write(h, 0)
	for i := int64(1); i <= 5; i++ {
		frame(i, byte(i))
	}

	whole := bytes.Clone(st.b)
	for _, size := range []int64{walHeaderSize + 3*(walFrameHeader+512), walHeaderSize + 2*(walFrameHeader+512), walHeaderSize, 7, 0} {
		if err := f.truncate(size); !errors.Is(err, errFault) || !bytes.Equal(st.b, whole) {
			t.Fatalf("a cut at %d of a store that cannot be cut: %v, the store changed: %v", size, err, !bytes.Equal(st.b, whole))
		}

		for what, g := range map[string]*walFile{"the same handle": f, "a later handle": newWALFile(st, c, &walShared{})} {
			size, err := g.size()
			if err != nil || size != int64(len(whole)) {
				t.Fatalf("after the cut that failed, the size for %s: %d, %v", what, size, err)
			}

			checkRead(t, "after the cut that failed, "+what, g, m, size, 0, size)
		}
	}

	// The transaction after the one that asked for the cut.
	frame(4, 14)
	frame(5, 15)
	frame(6, 16)
	size, _ := f.size()
	checkRead(t, "written further", newWALFile(st, c, &walShared{}), m, size, 0, size)
}

// hookedStore is a store that calls before, once, when it is about to write.
type hookedStore struct {
	store
	before func()
}

func (s *hookedStore) writeAt(p []byte, off int64) error {
	if f := s.before; f != nil {
		s.before = nil
		f()
	}

	return s.store.writeAt(p, off)
}

func (s *faultStore) writeAt(p []byte, off int64) error {
	n := s.n
	s.n++
	if n != s.at {
		return s.memStore.writeAt(p, off)
	}

	if err := s.memStore.writeAt(p[:min(s.keep, len(p))], off); err != nil {
		return err
	}

	return errFault
}

// A write that fails after any number of its bytes damages the frame it
// writes and no other: every frame written before reads as it was written,
// the size counts no frame that cannot be read, and the log can be written
// further.
func TestWALFileFailedWrite(t *testing.T) {
	const pageSize, frames = 512, 7
	type op struct {
		p   []byte
		off int64
	}

	rnd := rand.New(rand.NewSource(7))
	h := walHeader(pageSize, 0, 9, 10)
	ops := []op{{h, 0}}
	for i := int64(0); i < frames; i++ {
		off := walHeaderSize + i*(walFrameHeader+pageSize)
		hdr := make([]byte, walFrameHeader)
		rnd.Read(hdr)
		copy(hdr[8:], h[walSaltsAt:walCksumAt])
		page := make([]byte, pageSize)
		rnd.Read(page)
		ops = append(ops, op{hdr, off}, op{page, off + walFrameHeader})
	}

	// A page rewritten in place and then its frame header, of both kinds
	// of frame, after everything else.
	for _, i := range []int64{6, 5} {
		off := walHeaderSize + (i-1)*(walFrameHeader+pageSize)
		hdr := bytes.Clone(ops[2*i-1].p)
		rnd.Read(hdr[:8])
		rnd.Read(hdr[16:])
		page := make([]byte, pageSize)
		rnd.Read(page)
		ops = append(ops, op{page, off + walFrameHeader}, op{hdr, off})
	}

	frameOf := func(o op) int64 {
		if o.off < walHeaderSize {
			return 0
		}

		return (o.off-walHeaderSize)/(walFrameHeader+pageSize) + 1
	}

	for fail := 1; fail < len(ops); fail++ {
		for keep := 0; keep < pageSize+2*blockSize; keep++ {
			st := &faultStore{at: -1}
			f := newTestWAL(t, st)
			m := &plainModel{}
			for _, o := range ops[:fail] {
				if err := f.write(bytes.Clone(o.p), o.off); err != nil {
					t.Fatal(err)
				}

				m.write(o.p, o.off)
			}

			st.at, st.keep = st.n, keep
			o := ops[fail]
			err := f.write(bytes.Clone(o.p), o.off)
			if st.n == st.at {
				t.Fatalf("op %d wrote nothing to the store", fail)
			}

			if !errors.Is(err, errFault) {
				t.Fatalf("op %d failing after %d bytes: %v", fail, keep, err)
			}

			what := fmt.Sprintf("op %d failing after %d bytes", fail, keep)
			size, err := f.size()
			if err != nil {
				t.Fatal(err)
			}

			// Every frame the size counts can be read, and every frame
			// but the one that was being written is as it was.
			bad := frameOf(o)
			for i := int64(1); walHeaderSize+i*(walFrameHeader+pageSize) <= size; i++ {
				off := walHeaderSize + (i-1)*(walFrameHeader+pageSize)
				got := make([]byte, walFrameHeader+pageSize)
				n, err := f.read(got, off)
				if err != nil || n != len(got) {
					t.Fatalf("%s: frame %d: %d, %v", what, i, n, err)
				}

				if i != bad && int64(len(m.b)) >= off+int64(len(got)) && !bytes.Equal(got, m.b[off:off+int64(len(got))]) {
					t.Fatalf("%s: frame %d is not as it was written", what, i)
				}
			}

			// No frame written before is lost from the count.
			if whole := (int64(len(m.b)) - walHeaderSize) / (walFrameHeader + pageSize); (size-walHeaderSize)/(walFrameHeader+pageSize) < min(whole, bad-1) {
				t.Fatalf("%s: the file is %d bytes, which is not the %d frames written before", what, size, min(whole, bad-1))
			}

			// SQLite gives up the transaction and writes its frames
			// again from the first: the frame that was being written,
			// whole, and the rest.
			again := 0
			for frameOf(ops[again]) != bad {
				again++
			}

			for _, o := range ops[again:] {
				if err := f.write(bytes.Clone(o.p), o.off); err != nil {
					t.Fatalf("%s: going on: %v", what, err)
				}

				m.write(o.p, o.off)
			}

			size, _ = f.size()
			checkRead(t, what+", then all of it", f, m, size, 0, size)
			if size < int64(len(m.b)) {
				t.Fatalf("%s: the file is %d bytes in the end, written %d", what, size, len(m.b))
			}
		}
	}
}

// A store that ends anywhere: the size counts a frame only when all of it
// can be read, and the frames before it are read as they were written.
func TestWALFileCutStore(t *testing.T) {
	for _, pageSize := range []int64{512, 4096} {
		w := newWALWriter(t, pageSize, 512)
		w.header(0, 1, 2)
		for i := int64(1); i <= 4; i++ {
			w.frame(i, 0)
		}

		whole := bytes.Clone(w.st.b)
		for cut := int64(len(whole)); cut >= 0; cut-- {
			if pageSize > 512 && cut > w.frameOff(2)+walFrameHeader+2*blockSize && cut < int64(len(whole))-2*blockSize-walFrameHeader && cut%97 != 0 {
				// Of the middle of a large page a sample is enough.
				continue
			}

			st := &memStore{b: bytes.Clone(whole[:cut])}
			f := newTestWAL(t, st)
			size, err := f.size()
			if err != nil {
				t.Fatal(err)
			}

			want := cut
			if cut >= walHeaderSize {
				want = roundDown(cut)
			}

			if size != want {
				t.Fatalf("page %d: a store of %d bytes is a file of %d, want %d", pageSize, cut, size, want)
			}

			if size <= walHeaderSize {
				continue
			}

			for i := int64(1); w.frameOff(i+1) <= size; i++ {
				lo, hi := extent(w.frameOff(i), pageSize)
				if hi > cut {
					t.Fatalf("page %d: a store of %d bytes counts frame %d, stored at [%d, %d)", pageSize, cut, i, lo, hi)
				}

				checkRead(t, fmt.Sprintf("page %d, store of %d bytes, frame %d", pageSize, cut, i), f, w.m, size, w.frameOff(i), walFrameHeader+pageSize)
			}

			// What is past the end reads as nothing, at any place.
			p := bytes.Repeat([]byte{0xee}, 100)
			for off := size - 40; off < size+40; off += 4 {
				if off < walHeaderSize {
					continue
				}

				n, err := f.read(p, off)
				if err != nil {
					t.Fatal(err)
				}

				if want := int(min(max(size-off, 0), 100)); n != want || !bytes.Equal(p[n:], make([]byte, 100-n)) {
					t.Fatalf("page %d, store of %d bytes: read at %d gives %d bytes, want %d and zeros after", pageSize, cut, off, n, want)
				}
			}
		}
	}
}

// The header: what is stored, what is read back, and what is passed on as
// it is.
func TestWALFileHeader(t *testing.T) {
	for _, magic := range []uint32{walMagic, walMagic | 1} {
		st := &memStore{}
		f := newTestWAL(t, st)
		h := walHeader(4096, 7, 0x11111111, 0x22222222)
		binary.BigEndian.PutUint32(h, magic)
		walHeaderSet(h, walVersion)
		if err := f.write(bytes.Clone(h), 0); err != nil {
			t.Fatal(err)
		}

		// Stored: the same but for version and checksum, and valid for a
		// reader that does not know the version.
		want := bytes.Clone(h)
		walHeaderSet(want, walStoredVersion)
		if !bytes.Equal(st.b, want) {
			t.Fatalf("magic %#x: stored % x, want % x", magic, st.b, want)
		}

		if bytes.Equal(st.b[walCksumAt:], h[walCksumAt:]) {
			t.Fatalf("magic %#x: the stored checksum is the one of SQLite's header", magic)
		}

		got := make([]byte, walHeaderSize)
		if n, err := f.read(got, 0); err != nil || n != walHeaderSize || !bytes.Equal(got, h) {
			t.Fatalf("magic %#x: read back % x (%d, %v), want % x", magic, got, n, err, h)
		}

		// The eight bytes wal.c reads when it recomputes checksums.
		part := make([]byte, 8)
		if n, err := f.read(part, walCksumAt); err != nil || n != 8 || !bytes.Equal(part, h[walCksumAt:]) {
			t.Fatalf("magic %#x: checksum read back % x (%d, %v), want % x", magic, part, n, err, h[walCksumAt:])
		}

		// Another handle of the same log, which has not seen the header
		// written, finds the page size and the salts in the store.
		g, err := newTestWAL(t, st).geom()
		if err != nil || g.page != 4096 || !bytes.Equal(g.salts[:], h[walSaltsAt:walCksumAt]) {
			t.Fatalf("magic %#x: the geometry from the store: %+v, %v", magic, g, err)
		}
	}

	// Headers SQLite does not write are stored and read back as they are:
	// a wrong checksum, another version, no magic at all. None of them
	// says how large the frames are.
	bad := walHeader(4096, 0, 1, 2)
	bad[walCksumAt] ^= 1
	other := walHeader(4096, 0, 1, 2)
	walHeaderSet(other, 3021000)
	noMagic := walHeader(4096, 0, 1, 2)
	binary.BigEndian.PutUint32(noMagic, 0x12345678)
	walHeaderSet(noMagic, walVersion)
	small := walHeader(256, 0, 1, 2)
	odd := walHeader(4097, 0, 1, 2)
	for name, h := range map[string][]byte{"wrong checksum": bad, "another version": other, "zeros": make([]byte, walHeaderSize)} {
		st := &memStore{}
		f := newTestWAL(t, st)
		if err := f.write(bytes.Clone(h), 0); err != nil {
			t.Fatalf("%s: %v", name, err)
		}

		got := make([]byte, walHeaderSize)
		if _, err := f.read(got, 0); err != nil || !bytes.Equal(st.b, h) || !bytes.Equal(got, h) {
			t.Fatalf("%s: stored % x, read back % x (%v), want % x both", name, st.b, got, err, h)
		}

		if err := f.write(make([]byte, 24), walHeaderSize); !errors.Is(err, errWALNoHeader) || len(st.b) != walHeaderSize {
			t.Fatalf("%s: a frame written after it: %v, store of %d bytes", name, err, len(st.b))
		}

		if _, err := f.read(got, walHeaderSize); !errors.Is(err, errWALNoHeader) {
			t.Fatalf("%s: a frame read after it: %v", name, err)
		}
	}

	for name, h := range map[string][]byte{"no magic": noMagic, "a page of 256": small, "a page of 4097": odd} {
		st := &memStore{}
		f := newTestWAL(t, st)
		if err := f.write(bytes.Clone(h), 0); err != nil {
			t.Fatalf("%s: %v", name, err)
		}

		got := make([]byte, walHeaderSize)
		if _, err := f.read(got, 0); err != nil || !bytes.Equal(got, h) {
			t.Fatalf("%s: read back % x (%v), want % x", name, got, err, h)
		}

		if err := f.write(make([]byte, 24), walHeaderSize); !errors.Is(err, errWALNoHeader) {
			t.Fatalf("%s: a frame written after it: %v", name, err)
		}

		if _, err := newTestWAL(t, st).read(got, walHeaderSize); !errors.Is(err, errWALNoHeader) {
			t.Fatalf("%s: a frame read after it by another handle: %v", name, err)
		}
	}

	// A log SQLite wrote without the package has a header of SQLite's
	// version in the store. Through the package it is of a version SQLite
	// does not know, with a checksum that is right, and its frames are
	// not read.
	plain := walHeader(4096, 0, 1, 2)
	st := &memStore{b: append(bytes.Clone(plain), make([]byte, 4096+24)...)}
	f := newTestWAL(t, st)
	got := make([]byte, walHeaderSize)
	if n, err := f.read(got, 0); err != nil || n != walHeaderSize || !walHeaderHas(got, walStoredVersion) {
		t.Fatalf("a header of plain SQLite reads % x (%d, %v)", got, n, err)
	}

	if _, err := f.read(got, walHeaderSize); !errors.Is(err, errWALNoHeader) {
		t.Fatalf("a frame of a log of plain SQLite: %v", err)
	}

	// A header that is already of the stored form would be read back as
	// another one: it is refused, and the store is as it was.
	st = &memStore{}
	f = newTestWAL(t, st)
	stored := walHeader(4096, 0, 1, 2)
	walHeaderSet(stored, walStoredVersion)
	if err := f.write(stored, 0); !errors.Is(err, errWALHeader) || len(st.b) != 0 {
		t.Fatalf("a header of the stored form: %v, store of %d bytes", err, len(st.b))
	}

	// A header written in two parts is the same as one written whole, and
	// a store that ends inside the header reads as that many bytes.
	h := walHeader(4096, 0, 5, 6)
	if err := f.write(bytes.Clone(h[:12]), 0); err != nil {
		t.Fatal(err)
	}

	got = bytes.Repeat([]byte{0xee}, walHeaderSize)
	if n, err := f.read(got, 0); err != nil || n != 12 || !bytes.Equal(got[:12], h[:12]) || !bytes.Equal(got[12:], make([]byte, 20)) {
		t.Fatalf("a header of 12 bytes reads % x (%d, %v)", got, n, err)
	}

	if err := f.write(bytes.Clone(h[12:]), 12); err != nil {
		t.Fatal(err)
	}

	if n, err := f.read(got, 0); err != nil || n != walHeaderSize || !bytes.Equal(got, h) || !walHeaderHas(st.b, walStoredVersion) {
		t.Fatalf("a header written in two parts reads % x (%d, %v), stored % x", got, n, err, st.b)
	}

	// The header of a frame that begins in the middle of a block is one
	// block in the store, in the two forms SQLite writes: final, with the
	// salts of the log and a page number, and provisional, with zeros
	// after the page number and the size of the database. Each reads back
	// as it was written, whole and in the parts a sync point cuts it in.
	salts := h[walSaltsAt:walCksumAt]
	second := int64(walHeaderSize + walFrameHeader + 4096)
	final := append(append([]byte{0, 0, 0, 7, 0, 0, 0, 9}, salts...), 1, 2, 3, 4, 5, 6, 7, 8)
	provisional := append([]byte{0, 0, 0, 7, 0, 0, 0, 9}, make([]byte, 16)...)
	noPage := append([]byte{0, 0, 0, 0, 0, 0, 0, 9}, make([]byte, 16)...)
	for _, hdr := range [][]byte{final, provisional, final, noPage, provisional} {
		for _, cut := range []int{walFrameHeader, 8} {
			if err := f.write(bytes.Clone(hdr[:cut]), second); err != nil {
				t.Fatalf("header % x, first %d bytes: %v", hdr, cut, err)
			}

			if err := f.write(bytes.Clone(hdr[cut:]), second+int64(cut)); err != nil {
				t.Fatalf("header % x, after the first %d bytes: %v", hdr, cut, err)
			}

			if len(st.b) != int(second)+walFrameHeader {
				t.Fatalf("header % x: the store is %d bytes", hdr, len(st.b))
			}

			// What is stored: the first 8 bytes and the last 8 of a
			// final header, 8 zero bytes and the first 8 of a
			// provisional one.
			want := append(bytes.Clone(hdr[:8]), hdr[16:]...)
			if !bytes.Equal(hdr[8:16], salts) {
				want = append(make([]byte, 8), hdr[:8]...)
			}

			block := bytes.Clone(st.b[second+8:])
			testCipher(t, labelWAL).decryptSalted(block, block, second+8, binary.LittleEndian.Uint64(salts))
			if !bytes.Equal(block, want) {
				t.Fatalf("header % x is stored as % x, want % x", hdr, block, want)
			}

			for _, r := range [][2]int{{0, 24}, {0, 8}, {8, 16}, {16, 24}, {4, 20}} {
				got := make([]byte, r[1]-r[0])
				if n, err := f.read(got, second+int64(r[0])); err != nil || n != len(got) || !bytes.Equal(got, hdr[r[0]:r[1]]) {
					t.Fatalf("header % x reads % x at [%d, %d) (%d, %v)", hdr, got, r[0], r[1], n, err)
				}
			}
		}
	}

	// A header that is neither is refused, whole or in the part that makes
	// it so, and the store is as it was: other salts, the salts of the log
	// without a page number, zero salts with a checksum.
	if err := f.write(bytes.Clone(final), second); err != nil {
		t.Fatal(err)
	}

	before := bytes.Clone(st.b)
	salted := bytes.Clone(final)
	salted[9] ^= 1
	unnumbered := bytes.Clone(final)
	clear(unnumbered[:4])
	summed := bytes.Clone(provisional)
	summed[20] = 1
	for what, hdr := range map[string][]byte{"other salts": salted, "no page number": unnumbered, "zero salts and a checksum": summed} {
		if err := f.write(bytes.Clone(hdr), second); !errors.Is(err, errWALFrame) || !bytes.Equal(st.b, before) {
			t.Fatalf("a frame header with %s: %v", what, err)
		}
	}

	if err := f.write(salted[8:], second+8); !errors.Is(err, errWALFrame) || !bytes.Equal(st.b, before) {
		t.Fatalf("the second part of a frame header with other salts: %v", err)
	}

	if err := f.write(unnumbered[:8], second); !errors.Is(err, errWALFrame) || !bytes.Equal(st.b, before) {
		t.Fatalf("the first part of a frame header without a page number: %v", err)
	}

	// A log whose salts are zero has final headers with zero salts.
	zst := &memStore{}
	zf := newTestWAL(t, zst)
	if err := zf.write(walHeader(4096, 0, 0, 0), 0); err != nil {
		t.Fatal(err)
	}

	// The form is the final one whenever the salts are those of the log
	// and there is a page number, so with zero salts also for a header
	// that ends in 16 zero bytes; only one without a page number is
	// stored in the other form.
	for _, c := range []struct{ hdr, stored []byte }{
		{append([]byte{0, 0, 0, 7, 0, 0, 0, 9}, append(make([]byte, 8), 1, 2, 3, 4, 5, 6, 7, 8)...), []byte{0, 0, 0, 7, 0, 0, 0, 9, 1, 2, 3, 4, 5, 6, 7, 8}},
		{provisional, append([]byte{0, 0, 0, 7, 0, 0, 0, 9}, make([]byte, 8)...)},
		{noPage, append(make([]byte, 8), 0, 0, 0, 0, 0, 0, 0, 9)},
	} {
		if err := zf.write(bytes.Clone(c.hdr), second); err != nil {
			t.Fatalf("zero salts, header % x: %v", c.hdr, err)
		}

		got := make([]byte, walFrameHeader)
		if n, err := zf.read(got, second); err != nil || n != len(got) || !bytes.Equal(got, c.hdr) {
			t.Fatalf("zero salts, header % x reads % x (%d, %v)", c.hdr, got, n, err)
		}

		block := bytes.Clone(zst.b[second+8:])
		testCipher(t, labelWAL).decryptSalted(block, block, second+8, 0)
		if !bytes.Equal(block, c.stored) {
			t.Fatalf("zero salts, header % x is stored as % x, want % x", c.hdr, block, c.stored)
		}
	}

	// Errors of the store come back.
	st.fail = errors.New("store failure")
	if _, err := f.read(got, 0); !errors.Is(err, st.fail) {
		t.Fatalf("read with a failing store: %v", err)
	}

	if err := f.write(h, 0); !errors.Is(err, st.fail) {
		t.Fatalf("write with a failing store: %v", err)
	}

	if err := f.truncate(0); !errors.Is(err, st.fail) {
		t.Fatalf("truncate with a failing store: %v", err)
	}

	if err := f.truncate(walHeaderSize); !errors.Is(err, st.fail) {
		t.Fatalf("truncate of the frames with a failing store: %v", err)
	}

	if _, err := f.size(); !errors.Is(err, st.fail) {
		t.Fatalf("size with a failing store: %v", err)
	}

	if _, err := newTestWAL(t, st).read(got, walHeaderSize); !errors.Is(err, st.fail) {
		t.Fatalf("read of a frame with a failing store: %v", err)
	}
}

// The proof that a log was written under a key: the header the package
// stores and a first frame under the salts of that header.
func TestWALProof(t *testing.T) {
	w := newWALWriter(t, 4096, 512)
	w.header(3, 0x01020304, 0x05060708)
	w.frame(1, 0)
	c := testCipher(t, labelWAL)
	if ok, err := walProof(w.st, c); err != nil || !ok {
		t.Fatalf("the log under its key: %v, %v", ok, err)
	}

	other, err := derive(bytes.Repeat([]byte{0xa5}, KeySize), labelWAL)
	if err != nil {
		t.Fatal(err)
	}

	if ok, err := walProof(w.st, other); err != nil || ok {
		t.Fatalf("the log under another key: %v, %v", ok, err)
	}

	// The key of databases is not the key of logs.
	if ok, err := walProof(w.st, testCipher(t, labelDatabase)); err != nil || ok {
		t.Fatalf("the log under the key of databases: %v, %v", ok, err)
	}

	whole := bytes.Clone(w.st.b)
	flip := func(at int) []byte {
		b := bytes.Clone(whole)
		b[at] ^= 1
		return b
	}

	for name, b := range map[string][]byte{
		"no first block":     bytes.Clone(whole[:walHeaderSize+blockSize-1]),
		"nothing":            nil,
		"a header of SQLite": append(walHeader(4096, 3, 0x01020304, 0x05060708), whole[walHeaderSize:]...),
		"a damaged header":   flip(10),
		"a damaged block":    flip(40),
	} {
		if ok, err := walProof(&memStore{b: b}, c); err != nil || ok {
			t.Fatalf("%s: %v, %v", name, ok, err)
		}
	}

	// A header for the next generation over the frames of this one: the
	// first frame is not of the new salts, and proves nothing.
	w.header(4, 0x01020305, 0x0a0b0c0d)
	if ok, err := walProof(w.st, c); err != nil || ok {
		t.Fatalf("a restarted log with no frame yet: %v, %v", ok, err)
	}

	fail := &memStore{fail: errors.New("store failure")}
	if _, err := walProof(fail, c); !errors.Is(err, fail.fail) {
		t.Fatalf("with a failing store: %v", err)
	}
}

// The layout against the plain model with writes, cuts and reads at any
// place.
func TestWALFileModel(t *testing.T) {
	for seed := int64(1); seed <= 40; seed++ {
		rnd := rand.New(rand.NewSource(seed))
		st := &memStore{}
		f := newTestWAL(t, st)
		m := &plainModel{}
		var g *walGeom
		for step := 0; step < 400; step++ {
			size, err := f.size()
			if err != nil {
				t.Fatal(err)
			}

			what := fmt.Sprintf("seed %d step %d", seed, step)
			switch k := rnd.Intn(12); {
			case k == 0 || g == nil:
				// A new generation, of small pages so that the writes
				// below cross frames of both kinds.
				h := walHeader(512<<rnd.Intn(2), rnd.Uint32(), rnd.Uint32(), rnd.Uint32())
				if err := f.write(bytes.Clone(h), 0); err != nil {
					t.Fatalf("%s: %v", what, err)
				}

				m.write(h, 0)
				clear(m.written[walHeaderSize:])
				g = walGeomOf(h)
			case k < 8:
				off := int64(walHeaderSize + 4*rnd.Intn(1200))
				p := make([]byte, 1+rnd.Intn(700))
				if rnd.Intn(3) == 0 {
					p = make([]byte, 8*(1+rnd.Intn(8)))
				}

				rnd.Read(p)
				if off > size {
					// SQLite does not leave holes in a log; the bytes
					// of one read as what the store gives.
					off = max(size, walHeaderSize)
				}

				// A frame that begins in the middle of a block has a
				// header of one of the two forms, and is written whole
				// here: the parts are in the tests of the shapes.
				if s, mid := g.frameAt(off); mid && off < s+walFrameHeader {
					off = s
					if size < off {
						break
					}
				}

				for {
					s, mid := g.frameAt(off + int64(len(p)) - 1)
					if !mid || off+int64(len(p)) >= s+walFrameHeader {
						break
					}

					p = append(p, 0)
				}

				rnd.Read(p)
				for s, _ := g.frameAt(off); s < off+int64(len(p)); s += walFrameHeader + g.page {
					if s%blockSize == 0 || s < off {
						continue
					}

					hdr := p[s-off : s-off+walFrameHeader]
					if hdr[3] |= 1; rnd.Intn(3) == 0 {
						clear(hdr[8:])
					} else {
						copy(hdr[8:], g.salts[:])
					}
				}

				if err := f.write(bytes.Clone(p), off); err != nil {
					t.Fatalf("%s: write [%d, %d): %v", what, off, off+int64(len(p)), err)
				}

				m.write(p, off)
			case k == 8 && size > 0:
				cut := rnd.Int63n(size + 1)
				if err := f.truncate(cut); err != nil {
					t.Fatalf("%s: %v", what, err)
				}

				m.grow(cut)
				m.b, m.written = m.b[:cut], m.written[:cut]
				if cut < walHeaderSize {
					g = nil
					break
				}

				// A frame that begins in the middle of a block and is
				// cut before the end of its header has lost the block
				// its header is in.
				if s, mid := g.frameAt(cut); mid && cut < s+walFrameHeader {
					clear(m.written[min(s, cut):])
				}
			default:
				off := rnd.Int63n(size + 40)
				checkRead(t, what, f, m, size, off, 1+rnd.Int63n(700))
			}
		}

		size, _ := f.size()
		checkRead(t, fmt.Sprintf("seed %d, all of it", seed), f, m, size, 0, size+64)
	}
}

// What the layout knows of the header of the log, the page size and the
// salts, through two handles of one log: it follows the header that is in
// the store, also when a write of a header fails half way, when the log is
// cut to nothing, and when the log is one that was there before.
func TestWALFileGeometry(t *testing.T) {
	st := &faultStore{at: -1}
	sh := &walShared{}
	c := testCipher(t, labelWAL)
	a, b := newWALFile(st, c, sh), newWALFile(st, c, sh)
	frame := func(h []byte, n byte) []byte {
		f := bytes.Repeat([]byte{n}, walFrameHeader+int(binary.BigEndian.Uint32(h[8:])))
		copy(f[8:], h[walSaltsAt:walCksumAt])
		return f
	}

	read := func(f *walFile, n int) ([]byte, error) {
		p := make([]byte, n)
		_, err := f.read(p, walHeaderSize)
		return p, err
	}

	h1 := walHeader(1024, 0, 1, 2)
	if err := a.write(bytes.Clone(h1), 0); err != nil {
		t.Fatal(err)
	}

	if err := b.write(frame(h1, 1), walHeaderSize); err != nil {
		t.Fatalf("a frame through the other handle: %v", err)
	}

	if got, err := read(a, walFrameHeader+1024); err != nil || !bytes.Equal(got, frame(h1, 1)) {
		t.Fatalf("the frame read back: %v", err)
	}

	// A header of another page size and other salts, written through one
	// handle, is the header for the other at once.
	h2 := walHeader(512, 1, 7, 8)
	if err := b.write(bytes.Clone(h2), 0); err != nil {
		t.Fatal(err)
	}

	if err := a.write(frame(h2, 2), walHeaderSize); err != nil {
		t.Fatalf("a frame of the new generation through the other handle: %v", err)
	}

	if got, err := read(b, walFrameHeader+512); err != nil || !bytes.Equal(got, frame(h2, 2)) {
		t.Fatalf("the frame of the new generation read back: %v", err)
	}

	if int64(len(st.b)) != walHeaderSize+walFrameHeader+1024+8 {
		t.Fatalf("the store is %d bytes", len(st.b))
	}

	// A header whose write fails after some bytes: the store has no
	// header that is whole, and neither handle goes on with the old one.
	st.at, st.keep = st.n, 20
	if err := a.write(walHeader(512, 2, 9, 10), 0); !errors.Is(err, errFault) {
		t.Fatalf("the write of a header on a store that fails: %v", err)
	}

	for what, f := range map[string]*walFile{"the handle that wrote": a, "the other handle": b} {
		if _, err := read(f, 16); !errors.Is(err, errWALNoHeader) {
			t.Fatalf("after the write of a header failed, a read of frames through %s: %v", what, err)
		}

		if err := f.write(frame(h2, 3), walHeaderSize); !errors.Is(err, errWALNoHeader) {
			t.Fatalf("after the write of a header failed, a write of frames through %s: %v", what, err)
		}
	}

	// The header written again, whole.
	if err := b.write(walHeader(512, 2, 9, 10), 0); err != nil {
		t.Fatal(err)
	}

	if g, err := a.geom(); err != nil || g.page != 512 || g.salts != [8]byte{0, 0, 0, 9, 0, 0, 0, 10} {
		t.Fatalf("after the header was written again: %+v, %v", g, err)
	}

	// The log cut to nothing has no header, for either handle.
	if err := a.truncate(0); err != nil {
		t.Fatal(err)
	}

	for what, f := range map[string]*walFile{"the handle that cut": a, "the other handle": b} {
		if err := f.write(frame(h2, 4), walHeaderSize); !errors.Is(err, errWALNoHeader) || len(st.b) != 0 {
			t.Fatalf("after the log was cut to nothing, a write of frames through %s: %v", what, err)
		}
	}

	// A handle that looks for the header while another is writing one
	// finds the old one. When the write is done, it has the new one.
	hs := &hookedStore{store: &memStore{}}
	racing := &walShared{}
	w, r := newWALFile(hs, c, racing), newWALFile(hs, c, racing)
	if err := w.write(bytes.Clone(h1), 0); err != nil {
		t.Fatal(err)
	}

	hs.before = func() {
		if g, err := r.geom(); err != nil || g.page != 1024 {
			t.Fatalf("the header while another is being written: %+v, %v", g, err)
		}
	}

	if err := w.write(bytes.Clone(h2), 0); err != nil {
		t.Fatal(err)
	}

	if g, err := r.geom(); err != nil || g.page != 512 || g.salts != [8]byte{0, 0, 0, 7, 0, 0, 0, 8} {
		t.Fatalf("the header after another was written, for the handle that looked meanwhile: %+v, %v", g, err)
	}

	// A log that is there already, of a page size of its own: handles
	// that have seen no header written read it by the header it has.
	if err := a.write(bytes.Clone(h1), 0); err != nil {
		t.Fatal(err)
	}

	if err := a.write(frame(h1, 5), walHeaderSize); err != nil {
		t.Fatal(err)
	}

	fresh := newWALFile(&memStore{b: bytes.Clone(st.b)}, c, &walShared{})
	if got, err := read(fresh, walFrameHeader+1024); err != nil || !bytes.Equal(got, frame(h1, 5)) {
		t.Fatalf("a log found in the store: %v", err)
	}
}
