package qr

import (
	"bufio"
	"fmt"
	"io"
	"strings"
)

const quiet = 4

// Terminal writes the symbol with a 4-module quiet zone as Unicode half blocks, two module rows
// per line. Ink marks dark modules; invert marks light ones instead, for light-on-dark terminals.
func (c *Code) Terminal(w io.Writer, invert bool) error {
	n := c.Size + 2*quiet
	ink := func(x, y int) bool {
		return y < n && c.Dark(x-quiet, y-quiet) != invert
	}
	bw := bufio.NewWriter(w)
	for y := 0; y < n; y += 2 {
		for x := range n {
			switch top, bot := ink(x, y), ink(x, y+1); {
			case top && bot:
				bw.WriteString("█")
			case top:
				bw.WriteString("▀")
			case bot:
				bw.WriteString("▄")
			default:
				bw.WriteByte(' ')
			}
		}
		bw.WriteByte('\n')
	}
	return bw.Flush()
}

// SVG renders the symbol at scale pixels per module (at least 1) with a 4-module quiet zone,
// a white background and one path for all dark modules.
func (c *Code) SVG(scale int) []byte {
	scale = max(scale, 1)
	n := c.Size + 2*quiet
	var p strings.Builder
	for y := range c.Size {
		for x := 0; x < c.Size; {
			if !c.Dark(x, y) {
				x++
				continue
			}
			run := 1
			for c.Dark(x+run, y) {
				run++
			}
			fmt.Fprintf(&p, "M%d %dh%dv1h-%dz", x+quiet, y+quiet, run, run)
			x += run
		}
	}
	return fmt.Appendf(nil, `<svg xmlns="http://www.w3.org/2000/svg" width="%d" height="%d" viewBox="0 0 %d %d" shape-rendering="crispEdges">`+
		`<rect width="%d" height="%d" fill="#fff"/><path fill="#000" d="%s"/></svg>`+"\n",
		n*scale, n*scale, n, n, n, n, p.String())
}
