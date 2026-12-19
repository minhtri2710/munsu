package qr

import (
	"bytes"
	"encoding/xml"
	"strings"
	"testing"
	"unicode/utf8"
)

// polyMod is the remainder of a by the binary polynomial p, both as bit patterns.
func polyMod(a, p int) int {
	for d := bitLen(p) - 1; bitLen(a) > d; {
		a ^= p << (bitLen(a) - 1 - d)
	}
	return a
}

func mustEncode(t *testing.T, text string, lvl Level) *Code {
	t.Helper()
	c, err := Encode(text, lvl)
	if err != nil {
		t.Fatalf("Encode(%d bytes, %d): %v", len(text), lvl, err)
	}
	return c
}

// checkStructure asserts c's function patterns and that both format copies decode to lvl and
// c's mask, and for version 7 and up that both version copies decode to c's version.
func checkStructure(t *testing.T, c *Code, lvl Level) {
	t.Helper()
	s := c.Size
	if s != 17+4*c.Version() {
		t.Fatalf("size %d for version %d", s, c.Version())
	}
	for _, o := range [][2]int{{0, 0}, {s - 7, 0}, {0, s - 7}} {
		for dy := -1; dy <= 7; dy++ {
			for dx := -1; dx <= 7; dx++ {
				x, y := o[0]+dx, o[1]+dy
				if x < 0 || y < 0 || x >= s || y >= s {
					continue
				}
				d := max(abs(dx-3), abs(dy-3))
				if want := d != 2 && d != 4; c.Dark(x, y) != want {
					t.Fatalf("v%d finder at %v: module (%d,%d) dark=%v", c.Version(), o, x, y, !want)
				}
			}
		}
	}
	for i := 8; i < s-8; i++ {
		if c.Dark(i, 6) != (i%2 == 0) || c.Dark(6, i) != (i%2 == 0) {
			t.Fatalf("v%d timing broken at %d", c.Version(), i)
		}
	}
	if !c.Dark(8, s-8) {
		t.Fatalf("v%d: no dark module", c.Version())
	}
	bit := func(x, y, i int) int {
		if c.Dark(x, y) {
			return 1 << i
		}
		return 0
	}
	var f1, f2 int
	for i := range 6 {
		f1 |= bit(8, i, i) | bit(i, 8, 14-i)
	}
	f1 |= bit(8, 7, 6) | bit(8, 8, 7) | bit(7, 8, 8)
	for i := range 8 {
		f2 |= bit(s-1-i, 8, i)
	}
	for i := 8; i < 15; i++ {
		f2 |= bit(8, s-15+i, i)
	}
	if f1 != f2 {
		t.Fatalf("format copies differ: %015b %015b", f1, f2)
	}
	f := f1 ^ 0x5412
	if polyMod(f, 0x537) != 0 {
		t.Fatalf("format %015b fails its BCH check", f)
	}
	if ind, mask := f>>13, f>>10&7; ind != [...]int{1, 0, 3, 2}[lvl] || mask != c.mask {
		t.Fatalf("format decodes to level indicator %d mask %d, want level %d mask %d", ind, mask, lvl, c.mask)
	}
	if c.Version() < 7 {
		return
	}
	var v1, v2 int
	for i := range 18 {
		v1 |= bit(s-11+i%3, i/3, i)
		v2 |= bit(i/3, s-11+i%3, i)
	}
	if v1 != v2 || polyMod(v1, 0x1F25) != 0 || v1>>12 != c.Version() {
		t.Fatalf("version info %018b / %018b for version %d", v1, v2, c.Version())
	}
}

// byteCapacity is the byte-mode capacity of ISO/IEC 18004 Table 7 for some versions, per level.
var byteCapacity = map[int][4]int{
	1: {17, 14, 11, 7}, 2: {32, 26, 20, 14}, 5: {106, 84, 60, 44}, 7: {154, 122, 86, 64},
	10: {271, 213, 151, 119}, 15: {520, 412, 292, 220}, 25: {1273, 997, 715, 535},
	40: {2953, 2331, 1663, 1273},
}

func TestEncodeCapacityAndStructure(t *testing.T) {
	for v, caps := range byteCapacity {
		for lvl, n := range caps {
			c := mustEncode(t, strings.Repeat("a", n), Level(lvl))
			if c.Version() != v {
				t.Errorf("%d bytes at level %d: version %d, want %d", n, lvl, c.Version(), v)
			}
			checkStructure(t, c, Level(lvl))
			if v == 40 {
				if _, err := Encode(strings.Repeat("a", n+1), Level(lvl)); err == nil {
					t.Errorf("%d bytes at level %d: no error", n+1, lvl)
				}
				continue
			}
			if got := mustEncode(t, strings.Repeat("a", n+1), Level(lvl)).Version(); got != v+1 {
				t.Errorf("%d bytes at level %d: version %d, want %d", n+1, lvl, got, v+1)
			}
		}
	}
	for v := 1; v <= 40; v++ {
		checkStructure(t, mustEncode(t, strings.Repeat("é", dataCodewords(v, M)/2-2), M), M)
	}
	if _, err := Encode("x", H+1); err == nil {
		t.Error("an unknown level encoded")
	}
}

// TestReedSolomon de-interleaves each version's codewords at each level and checks that every
// block's codeword polynomial has zero syndromes at a^0..a^(ecc-1).
func TestReedSolomon(t *testing.T) {
	for v := 1; v <= 40; v++ {
		for lvl := L; lvl <= H; lvl++ {
			data := dataBits([]byte("munsu"), v, lvl)
			cw := interleave(v, lvl, data)
			nb, ecc := numBlocks[lvl][v-1], eccPerBlock[lvl][v-1]
			if len(cw) != totalCodewords(v) {
				t.Fatalf("v%d/%d: %d codewords, want %d", v, lvl, len(cw), totalCodewords(v))
			}
			nData := len(data)
			short := nb - nData%nb
			blocks := make([][]byte, nb)
			i := 0
			for k := 0; i < nData; k++ {
				for b := range nb {
					if k < nData/nb || b >= short {
						blocks[b] = append(blocks[b], cw[i])
						i++
					}
				}
			}
			if got := bytes.Join(blocks, nil); !bytes.Equal(got, data) {
				t.Fatalf("v%d/%d: data codewords reordered", v, lvl)
			}
			for ; i < len(cw); i++ {
				b := (i - nData) % nb
				blocks[b] = append(blocks[b], cw[i])
			}
			for b, blk := range blocks {
				for k := range ecc {
					var s byte
					for _, c := range blk {
						s = gfMul(s, gfExp[k]) ^ c
					}
					if s != 0 {
						t.Fatalf("v%d/%d block %d: syndrome %d is %d", v, lvl, b, k, s)
					}
				}
			}
		}
	}
}

func TestRender(t *testing.T) {
	c := mustEncode(t, "https://192.168.100.37:7373/pair?code=ABCDEFGHIJKLMNOPQRSTUVWXYZ", M)
	n := c.Size + 8
	for _, invert := range []bool{false, true} {
		var b bytes.Buffer
		if err := c.Terminal(&b, invert); err != nil {
			t.Fatal(err)
		}
		out := b.String()
		lines := strings.SplitAfter(out, "\n")
		if lines[len(lines)-1] != "" || len(lines)-1 != (n+1)/2 {
			t.Fatalf("invert=%v: %d lines, want %d each ending in a newline", invert, len(lines)-1, (n+1)/2)
		}
		for i, l := range lines[:len(lines)-1] {
			if utf8.RuneCountInString(l) != n+1 || strings.Trim(l, " ▀▄█\n") != "" {
				t.Fatalf("invert=%v line %d: %q", invert, i, l)
			}
		}
		// Line 2 holds module rows 4 and 5: quiet zone, then the finder's dark left edge. The
		// last line holds the bottom quiet row over nothing, as a top half block when inverted.
		row, last := []rune(lines[2]), lines[len(lines)-2]
		ink, edge, tail := " ", "█", strings.Repeat(" ", n)+"\n"
		if invert {
			ink, edge, tail = "█", " ", strings.Repeat("▀", n)+"\n"
		}
		if string(row[0]) != ink || string(row[4]) != edge || last != tail {
			t.Fatalf("invert=%v: line 2 starts %q, last line %q", invert, string(row[:6]), last)
		}
	}
	svg := c.SVG(4)
	var root struct {
		XMLName xml.Name
		Width   int    `xml:"width,attr"`
		Shape   string `xml:"shape-rendering,attr"`
		Rect    []struct {
			Fill string `xml:"fill,attr"`
		} `xml:"rect"`
		Path []struct {
			D string `xml:"d,attr"`
		} `xml:"path"`
		Script []struct{} `xml:"script"`
	}
	if err := xml.Unmarshal(svg, &root); err != nil {
		t.Fatalf("SVG is not well-formed: %v", err)
	}
	if root.XMLName.Local != "svg" || root.XMLName.Space != "http://www.w3.org/2000/svg" || root.Width != 4*n ||
		root.Shape != "crispEdges" || len(root.Rect) != 1 || root.Rect[0].Fill != "#fff" ||
		len(root.Path) != 1 || root.Path[0].D == "" || len(root.Script) != 0 {
		t.Fatalf("SVG shape: %+v", root)
	}
}
