package redact

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/minhtri2710/munsu/internal/esc"
)

// ToolInput is a call's arguments as lines a person reads: what a credential's key holds is
// redacted on the decoded tree, then every value is named by its path, so redaction matches the
// rest as it would on a screen, however deeply it was nested.
func ToolInput(raw json.RawMessage) string {
	v, ok := decoded(string(raw))
	if !ok {
		return string(raw)
	}
	v, _ = scrub(v)
	var b strings.Builder
	var walk func(path string, v any)
	walk = func(path string, v any) {
		switch v := v.(type) {
		case map[string]any:
			for _, k := range slices.Sorted(maps.Keys(v)) {
				walk(strings.TrimPrefix(path+"."+esc.Strip(k), "."), v[k])
			}
		case []any:
			for i, x := range v {
				walk(fmt.Sprintf("%s[%d]", path, i), x)
			}
		default:
			if path != "" {
				b.WriteString(path + ": ")
			}
			fmt.Fprintln(&b, v)
		}
	}
	walk("", v)
	return strings.TrimSuffix(b.String(), "\n")
}

// decoded is s as one JSON value, numbers as they are written.
func decoded(s string) (any, bool) {
	var v any
	d := json.NewDecoder(strings.NewReader(s))
	d.UseNumber()
	if d.Decode(&v) != nil {
		return nil, false
	}
	_, err := d.Token()
	return v, errors.Is(err, io.EOF)
}

var (
	credentialKeyRE = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile("(?i)" + credentialKey) })
	// A key that counts something, as max_tokens does, whose number is no credential.
	countKeyRE = sync.OnceValue(func() *regexp.Regexp {
		return regexp.MustCompile("(?i)tokens$|(^|[_-])(max|min|num|count|limit|total|budget)([_-]|$)")
	})
)

// hidden is what key k keeps of v: all of it is redacted but a yes or no, and a count.
func hidden(k string, v any) (any, bool) {
	var n string
	switch v := v.(type) {
	case bool, nil:
		return v, false
	case json.Number:
		n = v.String()
	case string:
		n = v
	}
	if _, err := strconv.ParseFloat(n, 64); err == nil && countKeyRE().MatchString(k) {
		return v, false
	}
	return "[redacted]", true
}

// scrub redacts in a decoded JSON tree everything under a credential's key, the value of a pair
// that names one, and the same in JSON a string holds; it reports whether it changed anything.
func scrub(v any) (any, bool) {
	changed := false
	switch v := v.(type) {
	case map[string]any:
		named := ""
		for k, x := range v {
			if s, ok := x.(string); ok && (strings.EqualFold(k, "name") || strings.EqualFold(k, "key")) && credentialKeyRE().MatchString(esc.Strip(s)) {
				named = esc.Strip(s)
			}
		}
		for k, x := range v {
			plain, did := esc.Strip(k), false
			switch {
			case credentialKeyRE().MatchString(plain):
				v[k], did = hidden(plain, x)
			case named != "" && strings.EqualFold(plain, "value"):
				v[k], did = hidden(named, x)
			}
			if !did {
				v[k], did = scrub(x)
			}
			changed = changed || did
		}
		return v, changed
	case []any:
		for i, x := range v {
			did := false
			v[i], did = scrub(x)
			changed = changed || did
		}
		return v, changed
	case string:
		s := structured(v)
		return s, s != v
	}
	return v, false
}

// structured is s with its credentials redacted by their keys, when s is a JSON object or list
// that holds one; anything else is s as it is, for Text to read.
func structured(s string) string {
	t := strings.TrimSpace(esc.Strip(s))
	if t == "" || t[0] != '{' && t[0] != '[' {
		return s
	}
	v, ok := decoded(t)
	if !ok {
		return s
	}
	v, changed := scrub(v)
	if !changed {
		return s
	}
	var b strings.Builder
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if enc.Encode(v) != nil {
		return "[redacted]"
	}
	return strings.TrimSuffix(b.String(), "\n")
}
