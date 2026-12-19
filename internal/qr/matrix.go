package qr

type grid struct {
	size     int
	dark, fn []bool
}

func (g *grid) set(x, y int, d bool) {
	i := y*g.size + x
	g.dark[i], g.fn[i] = d, true
}

// alignCenters is the row/column coordinates of version v's alignment pattern centers: 6, then
// evenly spaced down from size-7 by an even step (26 for version 32, the one exception).
func alignCenters(v int) []int {
	if v == 1 {
		return nil
	}
	n := v/7 + 2
	size := 17 + 4*v
	step := 26
	if v != 32 {
		step = (size - 13 + 2*n - 3) / (2*n - 2) * 2
	}
	out := make([]int, n)
	out[0] = 6
	for i := n - 1; i > 0; i-- {
		out[i] = size - 7 - (n-1-i)*step
	}
	return out
}

// template draws version v's function patterns, with format areas reserved.
func template(v int) *grid {
	size := 17 + 4*v
	g := &grid{size, make([]bool, size*size), make([]bool, size*size)}
	for i := range size {
		g.set(6, i, i%2 == 0)
		g.set(i, 6, i%2 == 0)
	}
	for _, c := range [][2]int{{3, 3}, {size - 4, 3}, {3, size - 4}} {
		for dy := -4; dy <= 4; dy++ {
			for dx := -4; dx <= 4; dx++ {
				x, y := c[0]+dx, c[1]+dy
				if x < 0 || y < 0 || x >= size || y >= size {
					continue
				}
				d := max(abs(dx), abs(dy))
				g.set(x, y, d != 2 && d != 4)
			}
		}
	}
	al := alignCenters(v)
	for i, cy := range al {
		for j, cx := range al {
			last := len(al) - 1
			if i == 0 && j == 0 || i == 0 && j == last || i == last && j == 0 {
				continue
			}
			for dy := -2; dy <= 2; dy++ {
				for dx := -2; dx <= 2; dx++ {
					g.set(cx+dx, cy+dy, max(abs(dx), abs(dy)) != 1)
				}
			}
		}
	}
	g.drawFormat(0)
	g.set(8, size-8, true)
	if v >= 7 {
		bits := versionBits(v)
		for i := range 18 {
			a, b := size-11+i%3, i/3
			d := bits>>i&1 != 0
			g.set(a, b, d)
			g.set(b, a, d)
		}
	}
	return g
}

func abs(n int) int {
	if n < 0 {
		return -n
	}
	return n
}

// bch appends to data the remainder of data*x^deg(poly) divided by poly.
func bch(data, poly, deg int) int {
	r := data << deg
	for i := bitLen(r) - 1; i >= deg; i-- {
		if r>>i&1 != 0 {
			r ^= poly << (i - deg)
		}
	}
	return data<<deg | r
}

func bitLen(n int) int {
	l := 0
	for ; n > 0; n >>= 1 {
		l++
	}
	return l
}

// formatBits is the 15-bit format information: level indicator and mask, BCH(15,5) with
// generator 0x537, XORed with 0x5412.
func formatBits(lvl Level, mask int) int {
	ind := [...]int{L: 1, M: 0, Q: 3, H: 2}[lvl]
	return bch(ind<<3|mask, 0x537, 10) ^ 0x5412
}

// versionBits is the 18-bit version information, BCH(18,6) with generator 0x1F25.
func versionBits(v int) int { return bch(v, 0x1F25, 12) }

// drawFormat writes both copies of the format information, bit 0 the least significant.
func (g *grid) drawFormat(bits int) {
	bit := func(i int) bool { return bits>>i&1 != 0 }
	s := g.size
	for i := range 6 {
		g.set(8, i, bit(i))
		g.set(i, 8, bit(14-i))
	}
	g.set(8, 7, bit(6))
	g.set(8, 8, bit(7))
	g.set(7, 8, bit(8))
	for i := range 8 {
		g.set(s-1-i, 8, bit(i))
	}
	for i := 8; i < 15; i++ {
		g.set(8, s-15+i, bit(i))
	}
}

// place fills the non-function modules in the zigzag order, two columns at a time from the
// right, skipping the vertical timing column; modules past the codewords are remainder bits (0).
func (g *grid) place(cw []byte) {
	s := g.size
	i := 0
	for right := s - 1; right >= 1; right -= 2 {
		if right == 6 {
			right = 5
		}
		up := (right+1)&2 == 0
		for k := range s {
			y := k
			if up {
				y = s - 1 - k
			}
			for _, x := range []int{right, right - 1} {
				if g.fn[y*s+x] {
					continue
				}
				if i < 8*len(cw) {
					g.dark[y*s+x] = cw[i/8]>>(7-i%8)&1 != 0
				}
				i++
			}
		}
	}
}

var masks = [8]func(x, y int) bool{
	func(x, y int) bool { return (x+y)%2 == 0 },
	func(x, y int) bool { return y%2 == 0 },
	func(x, y int) bool { return x%3 == 0 },
	func(x, y int) bool { return (x+y)%3 == 0 },
	func(x, y int) bool { return (y/2+x/3)%2 == 0 },
	func(x, y int) bool { return x*y%2+x*y%3 == 0 },
	func(x, y int) bool { return (x*y%2+x*y%3)%2 == 0 },
	func(x, y int) bool { return ((x+y)%2+x*y%3)%2 == 0 },
}

// masked is a copy of g with mask m applied to its data modules and its format bits drawn.
func (g *grid) masked(lvl Level, m int) *grid {
	out := &grid{g.size, append([]bool(nil), g.dark...), g.fn}
	for y := range g.size {
		for x := range g.size {
			if !g.fn[y*g.size+x] && masks[m](x, y) {
				out.dark[y*g.size+x] = !out.dark[y*g.size+x]
			}
		}
	}
	out.drawFormat(formatBits(lvl, m))
	return out
}

func build(v int, lvl Level, cw []byte) *Code {
	g := template(v)
	g.place(cw)
	var best *grid
	bestMask, bestScore := 0, 0
	for m := range masks {
		c := g.masked(lvl, m)
		if s := c.penalty(); best == nil || s < bestScore {
			best, bestMask, bestScore = c, m, s
		}
	}
	return &Code{Size: g.size, version: v, level: lvl, mask: bestMask, dark: best.dark}
}

// penalty scores the symbol by the four rules: runs of five or more, 2x2 blocks, finder-like
// 1:1:3:1:1 patterns with four light modules on a side, and dark/light imbalance.
func (g *grid) penalty() int {
	s := g.size
	score := 0
	line := make([]bool, s+8)
	for dir := range 2 {
		for a := range s {
			for b := range s {
				x, y := b, a
				if dir == 1 {
					x, y = a, b
				}
				line[b+4] = g.dark[y*s+x]
			}
			run := 1
			for b := 1; b <= s; b++ {
				if b < s && line[b+4] == line[b+3] {
					run++
					continue
				}
				if run >= 5 {
					score += 3 + run - 5
				}
				run = 1
			}
			for b := 0; b+11 <= len(line); b++ {
				w := line[b : b+11]
				if finderLike(w[4:]) && !any4(w[:4]) || finderLike(w[:7]) && !any4(w[7:]) {
					score += 40
				}
			}
		}
	}
	dark := 0
	for y := range s {
		for x := range s {
			d := g.dark[y*s+x]
			if d {
				dark++
			}
			if x+1 < s && y+1 < s && d == g.dark[y*s+x+1] && d == g.dark[(y+1)*s+x] && d == g.dark[(y+1)*s+x+1] {
				score += 3
			}
		}
	}
	return score + 10*(abs(20*dark-10*s*s)/(s*s))
}

func finderLike(w []bool) bool {
	return w[0] && !w[1] && w[2] && w[3] && w[4] && !w[5] && w[6]
}

func any4(w []bool) bool { return w[0] || w[1] || w[2] || w[3] }
