// Copyright 2026 The Sqlite Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package xts

import (
	"bytes"
	"crypto/aes"
	"encoding/binary"
	"encoding/hex"
	"math/big"
	"math/rand"
	"testing"
)

func unhex(t *testing.T, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}

	return b
}

// The vectors of IEEE Std 1619, Annex B, that golang.org/x/crypto/xts is
// tested with: numbers 1, 2, 3, 4 and 5 for XTS-AES-128 and number 10 for
// XTS-AES-256, in ieee1619_test.go.
func TestIEEE1619(t *testing.T) {
	for i, v := range ieee1619 {
		x, err := newXTS(unhex(t, v.key))
		if err != nil {
			t.Fatal(i, err)
		}

		plain, want := unhex(t, v.plain), unhex(t, v.cipher)
		got := make([]byte, len(plain))
		x.encrypt(got, plain, v.unit, 0)
		if !bytes.Equal(got, want) {
			t.Errorf("vector %d: encrypt\n got %x\nwant %x", i, got, want)
		}

		x.decrypt(got, want, v.unit, 0)
		if !bytes.Equal(got, plain) {
			t.Errorf("vector %d: decrypt\n got %x\nwant %x", i, got, plain)
		}

		// From any block of the unit on, and in place.
		for b := 0; b < len(plain)/blockSize; b++ {
			part := bytes.Clone(plain[b*blockSize:])
			x.encrypt(part, part, v.unit, b)
			if !bytes.Equal(part, want[b*blockSize:]) {
				t.Errorf("vector %d: encrypt from block %d", i, b)
			}

			x.decrypt(part, part, v.unit, b)
			if !bytes.Equal(part, plain[b*blockSize:]) {
				t.Errorf("vector %d: decrypt from block %d", i, b)
			}
		}
	}
}

// A range of a file is encrypted the same whether it goes in one call or in
// pieces, and every 4096 bytes are a data unit of their own.
func TestCryptAt(t *testing.T) {
	x, err := derive(bytes.Repeat([]byte{7}, KeySize), labelDatabase)
	if err != nil {
		t.Fatal(err)
	}

	rnd := rand.New(rand.NewSource(1))
	plain := make([]byte, 3*unitSize+5*blockSize)
	rnd.Read(plain)
	const base = 7 * unitSize
	whole := make([]byte, len(plain))
	x.encryptAt(whole, plain, base)

	for u := 0; u*unitSize < len(plain); u++ {
		end := min((u+1)*unitSize, len(plain))
		want := make([]byte, end-u*unitSize)
		x.encrypt(want, plain[u*unitSize:end], uint64(7+u), 0)
		if !bytes.Equal(whole[u*unitSize:end], want) {
			t.Fatalf("unit %d is not encrypted on its own", u)
		}
	}

	for range 2000 {
		a := rnd.Intn(len(plain)/blockSize) * blockSize
		b := a + rnd.Intn((len(plain)-a)/blockSize+1)*blockSize
		got := make([]byte, b-a)
		x.encryptAt(got, plain[a:b], base+int64(a))
		if !bytes.Equal(got, whole[a:b]) {
			t.Fatalf("encrypt [%d, %d) differs from the whole", a, b)
		}

		x.decryptAt(got, got, base+int64(a))
		if !bytes.Equal(got, plain[a:b]) {
			t.Fatalf("decrypt [%d, %d)", a, b)
		}
	}
}

func TestMulAlpha(t *testing.T) {
	// alpha^128 = alpha^7 + alpha^2 + alpha + 1.
	lo, hi := uint64(1), uint64(0)
	for range 128 {
		lo, hi = mulAlpha(lo, hi)
	}

	if lo != 0x87 || hi != 0 {
		t.Fatalf("alpha^128 = %#x %#x", hi, lo)
	}
}

func TestDerive(t *testing.T) {
	key := bytes.Repeat([]byte{1}, KeySize)
	if _, err := derive(key[:31], labelDatabase); err == nil {
		t.Fatal("a key of 31 bytes was taken")
	}

	block := make([]byte, blockSize)
	seen := map[string]string{}
	for _, label := range []string{labelDatabase, labelJournal, labelJournalLength, labelKeyCheck} {
		x, err := derive(key, label)
		if err != nil {
			t.Fatal(err)
		}

		out := make([]byte, blockSize)
		x.encrypt(out, block, 0, 0)
		if other, ok := seen[string(out)]; ok {
			t.Fatalf("%q and %q give one key", label, other)
		}

		seen[string(out)] = label
	}
}

func BenchmarkEncryptPage(b *testing.B) {
	x, err := derive(make([]byte, KeySize), labelDatabase)
	if err != nil {
		b.Fatal(err)
	}

	page := make([]byte, 4096)
	b.SetBytes(int64(len(page)))
	for i := 0; b.Loop(); i++ {
		x.encryptAt(page, page, int64(i)*4096)
	}
}

// slowXTS encrypts whole blocks the way the standard writes it down, one
// block at a time, with the multiplication by alpha to a power done on big
// integers: nothing of it is shared with the cipher of the package. The
// number of the data unit is 128 bits, unit in its low half and salt in its
// high half.
func slowXTS(t *testing.T, key, plain []byte, unit, salt uint64, block int) []byte {
	t.Helper()
	data, err := aes.NewCipher(key[:len(key)/2])
	if err != nil {
		t.Fatal(err)
	}

	tweak, err := aes.NewCipher(key[len(key)/2:])
	if err != nil {
		t.Fatal(err)
	}

	var n [16]byte
	binary.LittleEndian.PutUint64(n[:], unit)
	binary.LittleEndian.PutUint64(n[8:], salt)
	tweak.Encrypt(n[:], n[:])
	modulus := new(big.Int).SetBit(big.NewInt(0x87), 128, 1)
	out := make([]byte, len(plain))
	for i := 0; i < len(plain); i += 16 {
		// The tweak as a polynomial over GF(2), its first byte the low
		// one, times x to the power of the number of the block, modulo
		// x^128 + x^7 + x^2 + x + 1.
		be := make([]byte, 16)
		for j := range be {
			be[j] = n[15-j]
		}

		v := new(big.Int).Lsh(new(big.Int).SetBytes(be), uint(block+i/16))
		for bit := v.BitLen() - 1; bit >= 128; bit-- {
			if v.Bit(bit) == 1 {
				v.Xor(v, new(big.Int).Lsh(modulus, uint(bit-128)))
			}
		}

		var tw [16]byte
		for j, c := range v.FillBytes(be) {
			tw[15-j] = c
		}

		var b [16]byte
		for j := range b {
			b[j] = plain[i+j] ^ tw[j]
		}

		data.Encrypt(b[:], b[:])
		for j := range b {
			out[i+j] = b[j] ^ tw[j]
		}
	}

	return out
}

// The tweak of a write-ahead log has the salts of the log in the high half
// of the number of the data unit. The cipher against the standard done the
// slow way, at places a log has blocks at and across the end of a data
// unit; then what the salt is for: the same blocks at the same places under
// two salts have nothing in common.
func TestSalted(t *testing.T) {
	key := make([]byte, 2*KeySize)
	for i := range key {
		key[i] = byte(i*13 + 5)
	}

	x, err := newXTS(key)
	if err != nil {
		t.Fatal(err)
	}

	plain := make([]byte, 3*unitSize)
	for i := range plain {
		plain[i] = byte(i * 31 >> 3)
	}

	for _, salt := range []uint64{0, 1, 0x0102030405060708, 1 << 63, ^uint64(0)} {
		for _, c := range []struct{ off, n int64 }{{32, 16}, {48, 4096}, {4080, 32}, {8192 - 16, 4096 + 32}, {1 << 40, 64}, {5 * unitSize, 3 * unitSize}} {
			got := make([]byte, c.n)
			x.encryptSalted(got, plain[:c.n], c.off, salt)
			var want []byte
			for done := int64(0); done < c.n; {
				at := c.off + done
				k := min(c.n-done, unitSize-at%unitSize)
				want = append(want, slowXTS(t, key, plain[done:done+k], uint64(at/unitSize), salt, int(at%unitSize/blockSize))...)
				done += k
			}

			if !bytes.Equal(got, want) {
				t.Fatalf("salt %#x, %d bytes at %d: the cipher and the standard done the slow way differ", salt, c.n, c.off)
			}

			back := make([]byte, c.n)
			x.decryptSalted(back, got, c.off, salt)
			if !bytes.Equal(back, plain[:c.n]) {
				t.Fatalf("salt %#x, %d bytes at %d: not decrypted to what was encrypted", salt, c.n, c.off)
			}

			if salt == 0 {
				x.encryptAt(back, plain[:c.n], c.off)
				if !bytes.Equal(back, got) {
					t.Fatalf("%d bytes at %d: a salt of zero is not the tweak of a database", c.n, c.off)
				}
			}
		}
	}

	a, b := make([]byte, len(plain)), make([]byte, len(plain))
	x.encryptSalted(a, plain, 0, 0x1111111122222222)
	x.encryptSalted(b, plain, 0, 0x1111111222222222)
	for off := 0; off < len(plain); off += blockSize {
		if bytes.Equal(a[off:off+blockSize], b[off:off+blockSize]) {
			t.Fatalf("the block at %d is the same under two salts", off)
		}
	}
}
