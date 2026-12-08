// Copyright 2026 The Sqlite Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package xts

import (
	"bytes"
	"encoding/binary"
	"errors"
	"sync/atomic"
)

// A write-ahead log, as wal.c has it: a header of 32 bytes, then frames of a
// header of 24 bytes and a page each. The header of the log is the magic,
// the version of the format, the page size, the checkpoint sequence, two
// salts and a checksum of those 24 bytes. The header of a frame is the page
// number and the size of the database, the two salts again, and a checksum.
const (
	walHeaderSize  = 32
	walCksumAt     = 24
	walSaltsAt     = 16
	walFrameHeader = 24

	// walMagic is the magic without its low bit, which says in which byte
	// order the checksums are computed.
	walMagic = 0x377f0682

	// walVersion is the only version SQLite writes and the only one it
	// reads: with any other in a header that is otherwise valid it fails
	// with SQLITE_CANTOPEN and leaves the file alone.
	walVersion = 3007000

	// walStoredVersion stands in the stored header in place of walVersion:
	// "XTS" and the number of the format.
	walStoredVersion = 0x58545301
)

var (
	// errWALHeader is the answer to a header SQLite does not write: one
	// that already carries the version of the stored form.
	errWALHeader = errors.New("xts: a write-ahead log header with the version of the stored form")

	// errWALNoHeader is the answer to a read or a write of frames in a log
	// that has no header to say how large they are.
	errWALNoHeader = errors.New("xts: frames of a write-ahead log without a valid header")

	// errWALFrame is the answer to a frame header SQLite does not write,
	// which would not be read back as it was written.
	errWALFrame = errors.New("xts: a frame header of a write-ahead log that is neither final nor provisional")
)

// walGeom is what the layout of the frames takes from the header of the log.
type walGeom struct {
	page  int64   // the page size
	salts [8]byte // as they are in the header and in every frame header
	salt  uint64  // the same, as the tweak takes them
}

// walShared is what the handles of one log have in common.
type walShared struct {
	// geom is of the header the log has now, or nil when it is to be read
	// from the store. A handle that writes a header sets it to nil before
	// and to the new one after; a handle that reads the header sets it only
	// if it is still nil.
	geom atomic.Pointer[walGeom]
}

// walFile is the layout of a write-ahead log.
//
// The first 32 bytes, the header, hold no content and are stored without
// the cipher, with the version and the checksum changed as walHeaderSwap
// says. A program without the key that finds such a log finds a header that
// is valid but of a version it does not know. SQLite then fails with
// SQLITE_CANTOPEN and deletes nothing; a header it could not make sense of
// at all it would take for an empty log, and delete the file when the
// connection closes.
//
// The frames are stored at the offsets SQLite gives them, in blocks at
// multiples of 16 of the file. A frame is 24 bytes and a page, which is 8
// more than whole blocks: the first frame begins on a block and ends in the
// middle of one, the second begins there and ends on a block, and so on.
// No block holds bytes of two frames:
//
//   - A frame that begins on a block is stored as it is, and the block its
//     page ends in is its own, with zeros in the other half.
//   - A frame that begins in the middle of a block leaves that block to the
//     frame before it, and its header is the one block after it: see
//     encodeMid.
//
// So a write that fails half way damages the frame it writes and no other,
// as it does without the cipher, and the log is cut at any size by cutting
// the store at the next block.
//
// The tweak of a block is the one of its place, as in a database file, with
// the salts of the header of the log as the high half of the number of the
// data unit. A frame left from before the log was last restarted decrypts
// to noise, and equal blocks of two generations of a log do not show as
// equal.
//
// SQLite cuts a write in two where it syncs in between, at a multiple of
// the sector size, which is the edge of a block. Whatever is written after
// the sync is stored at or above the cut: the only bytes that are stored
// away from their place, the first 8 of a frame that begins in the middle
// of a block, are stored 8 bytes above it.
type walFile struct {
	st  store
	c   *xts
	sh  *walShared
	buf []byte
}

func newWALFile(st store, c *xts, sh *walShared) *walFile {
	return &walFile{st: st, c: c, sh: sh}
}

func (f *walFile) scratch(n int64) []byte {
	if int64(cap(f.buf)) < n {
		f.buf = make([]byte, n)
	}

	return f.buf[:n]
}

// walChecksum is walChecksumBytes of wal.c over the first 24 bytes of a
// header: the low bit of the magic says in which byte order the words are
// summed.
func walChecksum(h []byte) (s1, s2 uint32) {
	order := binary.ByteOrder(binary.LittleEndian)
	if binary.BigEndian.Uint32(h)&1 != 0 {
		order = binary.BigEndian
	}

	for i := 0; i < walCksumAt; i += 8 {
		s1 += order.Uint32(h[i:]) + s2
		s2 += order.Uint32(h[i+4:]) + s1
	}

	return s1, s2
}

// walHeaderHas reports whether the header h has the given version and the
// checksum of its own first 24 bytes.
func walHeaderHas(h []byte, version uint32) bool {
	s1, s2 := walChecksum(h)
	return binary.BigEndian.Uint32(h[4:]) == version &&
		binary.BigEndian.Uint32(h[walCksumAt:]) == s1 &&
		binary.BigEndian.Uint32(h[walCksumAt+4:]) == s2
}

// walHeaderSet gives the header h the version and the checksum that goes
// with it.
func walHeaderSet(h []byte, version uint32) {
	binary.BigEndian.PutUint32(h[4:], version)
	s1, s2 := walChecksum(h)
	binary.BigEndian.PutUint32(h[walCksumAt:], s1)
	binary.BigEndian.PutUint32(h[walCksumAt+4:], s2)
}

// walHeaderSwap turns a header as SQLite has it into the header as it is
// stored, and back: the two versions change places, and the checksum
// follows. A header with a wrong checksum or another version stays as it
// is. So the log of the package is of a version SQLite does not know when
// it is read without the package, and a log SQLite wrote without the
// package is of a version it does not know when it is read with it.
func walHeaderSwap(h []byte) {
	switch {
	case walHeaderHas(h, walVersion):
		walHeaderSet(h, walStoredVersion)
	case walHeaderHas(h, walStoredVersion):
		walHeaderSet(h, walVersion)
	}
}

// walGeomOf reads the page size and the salts from a header as SQLite has
// it, or returns nil if SQLite would not take it for the header of a log.
func walGeomOf(h []byte) *walGeom {
	page := int64(binary.BigEndian.Uint32(h[8:]))
	if binary.BigEndian.Uint32(h)&^1 != walMagic || !walHeaderHas(h, walVersion) ||
		page < 512 || page > 65536 || page&(page-1) != 0 {
		return nil
	}

	g := &walGeom{page: page}
	copy(g.salts[:], h[walSaltsAt:])
	g.salt = binary.LittleEndian.Uint64(g.salts[:])
	return g
}

// SQLite writes the header of a frame in one of two forms. In the final one
// the salts are those of the header of the log, and the page number, which
// comes first, is not 0. In the provisional one, which it writes while the
// checksums of the transaction are to be computed again and replaces before
// the commit, the salts and the checksum are 16 zero bytes.
//
// encodeMid makes the one block that is stored of the header hdr of a frame
// that begins in the middle of a block: of a final header the page number
// and the database size followed by the checksum, of a provisional one 8
// zero bytes followed by the page number and the database size. The salts
// are not stored. It reports whether hdr is of one of the two forms.
func (g *walGeom) encodeMid(block, hdr []byte) bool {
	switch {
	case bytes.Equal(hdr[8:16], g.salts[:]) && binary.BigEndian.Uint32(hdr) != 0:
		copy(block, hdr[:8])
		copy(block[8:blockSize], hdr[16:])
	case bytes.Equal(hdr[8:walFrameHeader], make([]byte, 16)):
		clear(block[:8])
		copy(block[8:blockSize], hdr)
	default:
		return false
	}

	return true
}

// decodeMid is the inverse of encodeMid: a block that begins with a page
// number of 0 is of a provisional header.
func (g *walGeom) decodeMid(hdr, block []byte) {
	if binary.BigEndian.Uint32(block) == 0 {
		copy(hdr, block[8:blockSize])
		clear(hdr[8:walFrameHeader])
		return
	}

	copy(hdr, block[:8])
	copy(hdr[8:], g.salts[:])
	copy(hdr[16:walFrameHeader], block[8:])
}

// frameAt returns where the frame begins that holds offset off of the
// content, which is not in the header of the log, and whether the frame
// begins in the middle of a block.
func (g *walGeom) frameAt(off int64) (start int64, mid bool) {
	size := walFrameHeader + g.page
	i := (off - walHeaderSize) / size
	return walHeaderSize + i*size, i&1 != 0
}

// header reads the header as SQLite is to see it, and how many of its 32
// bytes the store has.
func (f *walFile) header(h []byte) (int, error) {
	n, err := f.st.readAt(h[:walHeaderSize], 0)
	if err != nil {
		return 0, err
	}

	clear(h[n:walHeaderSize])
	if n == walHeaderSize {
		walHeaderSwap(h)
	}

	return n, nil
}

// putHeader stores the first n bytes of the header h, which is what SQLite
// is to read back. A header that would be read back as something else is
// refused.
func (f *walFile) putHeader(h []byte, n int) error {
	f.sh.geom.Store(nil)
	var g *walGeom
	if n == walHeaderSize {
		if walHeaderHas(h, walStoredVersion) {
			return errWALHeader
		}

		g = walGeomOf(h)
		walHeaderSwap(h)
	}

	if err := f.st.writeAt(h[:n], 0); err != nil {
		return err
	}

	f.sh.geom.Store(g)
	return nil
}

// geom returns the page size and the salts of the log.
func (f *walFile) geom() (*walGeom, error) {
	if g := f.sh.geom.Load(); g != nil {
		return g, nil
	}

	var h [walHeaderSize]byte
	n, err := f.header(h[:])
	if err != nil {
		return nil, err
	}

	g := walGeomOf(h[:])
	if n < walHeaderSize || g == nil {
		return nil, errWALNoHeader
	}

	f.sh.geom.CompareAndSwap(nil, g)
	return g, nil
}

func (f *walFile) read(p []byte, off int64) (int, error) {
	got := 0
	if off < walHeaderSize {
		var h [walHeaderSize]byte
		n, err := f.header(h[:])
		if err != nil {
			return 0, err
		}

		// The part of p that lies in the header, and how much of it the
		// store has.
		k := copy(p, h[off:])
		got = min(max(n-int(off), 0), k)
		if got < k || k == len(p) {
			clear(p[got:])
			return got, nil
		}

		p, off = p[k:], walHeaderSize
	}

	n, err := f.readFrames(p, off)
	if err != nil {
		return 0, err
	}

	return got + n, nil
}

// readFrames is read for a range that begins at or after the first frame.
func (f *walFile) readFrames(p []byte, off int64) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}

	g, err := f.geom()
	if err != nil {
		return 0, err
	}

	end := off + int64(len(p))
	lo, hi := g.blocks(off, end)
	buf := f.scratch(hi - lo)
	raw, err := f.st.readAt(buf, lo)
	if err != nil {
		return 0, err
	}

	// A block the end of the store cuts through is not there.
	n := int(roundDown(int64(raw)))
	f.c.decryptSalted(buf[:n], buf[:n], lo, g.salt)
	clear(buf[n:])
	have := lo + int64(n)
	for c := off; c < end; {
		s, mid := g.frameAt(c)
		q := p[c-off:]
		switch {
		case mid && c < s+walFrameHeader:
			// The header of a frame that begins in the middle of a
			// block, from its one block.
			var hdr [walFrameHeader]byte
			if have >= s+walFrameHeader {
				g.decodeMid(hdr[:], buf[s+8-lo:])
			}

			c += int64(copy(q, hdr[c-s:]))
		default:
			// As it is, to the end of the frame.
			next := s + walFrameHeader + g.page
			c += int64(copy(q[:min(end, next)-c], buf[c-lo:]))
		}
	}

	if raw == len(buf) {
		return len(p), nil
	}

	// The store ends in the range or before it.
	size, err := f.size()
	if err != nil {
		return 0, err
	}

	return int(min(max(size-off, 0), int64(len(p)))), nil
}

// walProof reports whether the log in st was written under the cipher c:
// its header is one the package stores, and the first block of its first
// frame, which ends in the salts, decrypts to the salts of that header.
// With another key the block is noise.
func walProof(st store, c *xts) (bool, error) {
	var b [walHeaderSize + blockSize]byte
	n, err := st.readAt(b[:], 0)
	if err != nil || n < len(b) || !walHeaderHas(b[:], walStoredVersion) {
		return false, err
	}

	walHeaderSwap(b[:walHeaderSize])
	g := walGeomOf(b[:walHeaderSize])
	if g == nil {
		return false, nil
	}

	first := b[walHeaderSize:]
	c.decryptSalted(first, first, walHeaderSize, g.salt)
	return bytes.Equal(first[8:], g.salts[:]), nil
}

func (f *walFile) write(p []byte, off int64) error {
	if len(p) == 0 {
		return nil
	}

	if off < walHeaderSize {
		// SQLite writes the header whole. Anything else is brought to
		// that: what the store has, changed by what is written.
		var h [walHeaderSize]byte
		n, err := f.header(h[:])
		if err != nil {
			return err
		}

		k := copy(h[off:], p)
		if err := f.putHeader(h[:], max(n, int(off)+k)); err != nil {
			return err
		}

		if k == len(p) {
			return nil
		}

		p, off = p[k:], walHeaderSize
	}

	return f.writeFrames(p, off)
}

// block reads the block at off into dst, decrypted. A block that is not, or
// not wholly, in the store reads as zeros.
func (f *walFile) block(dst []byte, off int64, g *walGeom) error {
	n, err := f.st.readAt(dst[:blockSize], off)
	if err != nil {
		return err
	}

	if n < blockSize {
		clear(dst[:blockSize])
		return nil
	}

	f.c.decryptSalted(dst[:blockSize], dst[:blockSize], off, g.salt)
	return nil
}

// blocks returns the blocks that back the content from off to end. The
// first 8 bytes of a frame that begins in the middle of a block are in the
// block after it.
func (g *walGeom) blocks(off, end int64) (lo, hi int64) {
	lo, hi = roundDown(off), roundUp(end)
	if s, mid := g.frameAt(off); mid && off < s+8 {
		lo = s + 8
	}

	if s, mid := g.frameAt(end - 1); mid && end-1 < s+8 {
		hi = s + walFrameHeader
	}

	return lo, hi
}

// given reports whether a write of the content from off to end gives every
// byte the block at x is made of.
func (g *walGeom) given(x, off, end int64) bool {
	if s, mid := g.frameAt(x + 8); mid && s == x+8 {
		// The block a page ends in: its second half is zeros.
		return off <= x && end >= x+8
	}

	if x >= walHeaderSize+8 {
		if s, mid := g.frameAt(x - 8); mid && s == x-8 {
			// The block after the beginning of a frame: its header.
			return off <= s && end >= s+walFrameHeader
		}
	}

	return off <= x && end >= x+blockSize
}

// writeFrames is write for a range that begins at or after the first frame.
func (f *walFile) writeFrames(p []byte, off int64) error {
	g, err := f.geom()
	if err != nil {
		return err
	}

	// The blocks the range changes, of which the first and the last are
	// read if the write does not give all they are made of.
	end := off + int64(len(p))
	lo, hi := g.blocks(off, end)
	buf := f.scratch(hi - lo)
	if !g.given(lo, off, end) {
		if err := f.block(buf, lo, g); err != nil {
			return err
		}
	}

	if last := hi - blockSize; last != lo && !g.given(last, off, end) {
		if err := f.block(buf[last-lo:], last, g); err != nil {
			return err
		}
	}

	for c := off; c < end; {
		s, mid := g.frameAt(c)
		q := p[c-off:]
		switch {
		case mid && c < s+walFrameHeader:
			// The header of a frame that begins in the middle of a
			// block: what its block holds, changed by what is written.
			var hdr [walFrameHeader]byte
			block := buf[s+8-lo : s+walFrameHeader-lo]
			if c != s || end < s+walFrameHeader {
				g.decodeMid(hdr[:], block)
			}

			c += int64(copy(hdr[c-s:], q))
			if !g.encodeMid(block, hdr[:]) {
				return errWALFrame
			}
		default:
			// As it is, to the end of the frame.
			next := s + walFrameHeader + g.page
			if !mid && end > next-8 {
				// The block this page ends in is in the range: the
				// half after the page is zeros.
				clear(buf[next-lo : next+8-lo])
			}

			c += int64(copy(buf[c-lo:], q[:min(end, next)-c]))
		}
	}

	f.c.encryptSalted(buf, buf, lo, g.salt)
	return f.st.writeAt(buf, lo)
}

func (f *walFile) truncate(size int64) error {
	if size < walHeaderSize {
		// Nothing of the frames is left, and the header is not under the
		// cipher: the file ends where SQLite says. A part of a header is
		// stored as it is, so what stays of a header in the stored form
		// is put back to what SQLite wrote.
		var h [walHeaderSize]byte
		n, err := f.header(h[:])
		if err != nil {
			return err
		}

		f.sh.geom.Store(nil)
		if err := f.st.truncate(size); err != nil {
			return err
		}

		if k := min(int64(n), size); k > 0 {
			return f.st.writeAt(h[:k], 0)
		}

		return nil
	}

	// The store is cut at the next block, so that the block a page ends in
	// stays whole. Nothing is rewritten, and a log is never made longer.
	n, err := f.st.size()
	if err != nil {
		return err
	}

	if hi := roundUp(size); n > hi {
		return f.st.truncate(hi)
	}

	return nil
}

// size is the size of the store without a block its end cuts through: a
// frame counts only when every block of it is there.
func (f *walFile) size() (int64, error) {
	n, err := f.st.size()
	if err != nil || n < walHeaderSize {
		return n, err
	}

	return roundDown(n), nil
}
