// Package qr encodes text as a QR Code (ISO/IEC 18004, byte mode) and renders it for a
// terminal or as SVG.
package qr

import (
	"errors"
	"fmt"
)

// Level is the error correction level.
type Level int

// The four error correction levels, from about 7% to about 30% recovery.
const (
	L Level = iota
	M
	Q
	H
)

// Code is an encoded symbol: Size modules per side, Size = 17+4*version.
type Code struct {
	Size    int
	version int
	level   Level
	mask    int
	dark    []bool
}

// eccPerBlock and numBlocks are ISO/IEC 18004 Table 9 per level (L, M, Q, H) and version 1..40.
var eccPerBlock = [4][40]int{
	{7, 10, 15, 20, 26, 18, 20, 24, 30, 18, 20, 24, 26, 30, 22, 24, 28, 30, 28, 28, 28, 28, 30, 30, 26, 28, 30, 30, 30, 30, 30, 30, 30, 30, 30, 30, 30, 30, 30, 30},
	{10, 16, 26, 18, 24, 16, 18, 22, 22, 26, 30, 22, 22, 24, 24, 28, 28, 26, 26, 26, 26, 28, 28, 28, 28, 28, 28, 28, 28, 28, 28, 28, 28, 28, 28, 28, 28, 28, 28, 28},
	{13, 22, 18, 26, 18, 24, 18, 22, 20, 24, 28, 26, 24, 20, 30, 24, 28, 28, 26, 30, 28, 30, 30, 30, 30, 28, 30, 30, 30, 30, 30, 30, 30, 30, 30, 30, 30, 30, 30, 30},
	{17, 28, 22, 16, 22, 28, 26, 26, 24, 28, 24, 28, 22, 24, 24, 30, 28, 28, 26, 28, 30, 24, 30, 30, 30, 30, 30, 30, 30, 30, 30, 30, 30, 30, 30, 30, 30, 30, 30, 30},
}

var numBlocks = [4][40]int{
	{1, 1, 1, 1, 1, 2, 2, 2, 2, 4, 4, 4, 4, 4, 6, 6, 6, 6, 7, 8, 8, 9, 9, 10, 12, 12, 12, 13, 14, 15, 16, 17, 18, 19, 19, 20, 21, 22, 24, 25},
	{1, 1, 1, 2, 2, 4, 4, 4, 5, 5, 5, 8, 9, 9, 10, 10, 11, 13, 14, 16, 17, 17, 18, 20, 21, 23, 25, 26, 28, 29, 31, 33, 35, 37, 38, 40, 43, 45, 47, 49},
	{1, 1, 2, 2, 4, 4, 6, 6, 8, 8, 8, 10, 12, 16, 12, 17, 16, 18, 21, 20, 23, 23, 25, 27, 29, 34, 34, 35, 38, 40, 43, 45, 48, 51, 53, 56, 59, 62, 65, 68},
	{1, 1, 2, 4, 4, 4, 5, 6, 8, 8, 11, 11, 16, 16, 18, 16, 19, 21, 25, 25, 25, 34, 30, 32, 35, 37, 40, 42, 45, 48, 51, 54, 57, 60, 63, 66, 70, 74, 77, 81},
}

// rawModules is the number of modules of version v left for codewords and remainder bits: the
// symbol minus finders with separators and format areas (3*64+31), timing (2*(size-16)),
// alignment patterns (25 each, 5 less where one sits on a timing line) and version areas.
func rawModules(v int) int {
	size := 17 + 4*v
	n := size*size - 3*64 - 31 - 2*(size-16)
	if v >= 2 {
		a := v/7 + 2
		n -= 25*(a*a-3) - 10*(a-2)
	}
	if v >= 7 {
		n -= 36
	}
	return n
}

func totalCodewords(v int) int { return rawModules(v) / 8 }

func dataCodewords(v int, lvl Level) int {
	return totalCodewords(v) - eccPerBlock[lvl][v-1]*numBlocks[lvl][v-1]
}

func countBits(v int) int {
	if v <= 9 {
		return 8
	}
	return 16
}

// Encode encodes text's UTF-8 bytes in byte mode at the smallest version that holds them.
func Encode(text string, lvl Level) (*Code, error) {
	if lvl < L || lvl > H {
		return nil, fmt.Errorf("qr: unknown error correction level %d", lvl)
	}
	data := []byte(text)
	v := 1
	for ; v <= 40; v++ {
		if 4+countBits(v)+8*len(data) <= 8*dataCodewords(v, lvl) {
			break
		}
	}
	if v > 40 {
		return nil, errors.New("qr: text too long for a QR Code at this level")
	}
	cw := interleave(v, lvl, dataBits(data, v, lvl))
	return build(v, lvl, cw), nil
}

// dataBits is the mode indicator, character count, data, terminator and padding as data
// codewords.
func dataBits(data []byte, v int, lvl Level) []byte {
	capBits := 8 * dataCodewords(v, lvl)
	var b bitBuf
	b.put(0b0100, 4)
	b.put(len(data), countBits(v))
	for _, c := range data {
		b.put(int(c), 8)
	}
	b.put(0, min(4, capBits-b.n))
	b.put(0, (8-b.n%8)%8)
	for pad := 0xEC; b.n < capBits; pad ^= 0xEC ^ 0x11 {
		b.put(pad, 8)
	}
	return b.bytes
}

type bitBuf struct {
	bytes []byte
	n     int
}

func (b *bitBuf) put(val, bits int) {
	for i := bits - 1; i >= 0; i-- {
		if b.n%8 == 0 {
			b.bytes = append(b.bytes, 0)
		}
		if val>>i&1 != 0 {
			b.bytes[b.n/8] |= 0x80 >> (b.n % 8)
		}
		b.n++
	}
}

// interleave splits data into the version's blocks, appends each block's EC codewords and
// interleaves data codewords, then EC codewords, block by block.
func interleave(v int, lvl Level, data []byte) []byte {
	nb, ecc := numBlocks[lvl][v-1], eccPerBlock[lvl][v-1]
	total := totalCodewords(v)
	short := nb - total%nb
	shortData := total/nb - ecc
	gen := generator(ecc)
	blocks := make([][]byte, nb)
	ecs := make([][]byte, nb)
	off := 0
	for i := range nb {
		n := shortData
		if i >= short {
			n++
		}
		blocks[i] = data[off : off+n]
		ecs[i] = ecCodewords(blocks[i], gen)
		off += n
	}
	out := make([]byte, 0, total)
	for i := 0; i <= shortData; i++ {
		for _, b := range blocks {
			if i < len(b) {
				out = append(out, b[i])
			}
		}
	}
	for i := range ecc {
		for _, e := range ecs {
			out = append(out, e[i])
		}
	}
	return out
}

// Version is the symbol version, 1..40.
func (c *Code) Version() int { return c.version }

// Dark reports whether module (x, y) is dark; it is false outside the symbol.
func (c *Code) Dark(x, y int) bool {
	if x < 0 || y < 0 || x >= c.Size || y >= c.Size {
		return false
	}
	return c.dark[y*c.Size+x]
}
