package web

import (
	"fmt"
	"strings"
)

// domID is an element id built from data, such as a seat, a sha or a file path: prefix, then
// each part after "__", with every byte of a part outside [A-Za-z0-9-] written as _XX (its hex).
// The id is a CSS identifier that "#"+id selects unescaped, as a page's hx-preserve and hx-target
// do; a seat's or a task's dot would read there as a class. Escapes never hold "__", so two part
// lists never give one id. prefix is a constant that opens with a letter.
func domID(prefix string, parts ...string) string {
	var b strings.Builder
	b.WriteString(prefix)
	for _, p := range parts {
		b.WriteString("__")
		for i := 0; i < len(p); i++ {
			c := p[i]
			if 'a' <= c && c <= 'z' || 'A' <= c && c <= 'Z' || '0' <= c && c <= '9' || c == '-' {
				b.WriteByte(c)
			} else {
				fmt.Fprintf(&b, "_%02x", c)
			}
		}
	}
	return b.String()
}
