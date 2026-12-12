package schedule

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

type Cron struct {
	fields [5]map[int]bool
	wild   [5]bool
}

func Parse(spec string) (*Cron, error) {
	aliases := map[string]string{"@hourly": "0 * * * *", "@daily": "0 0 * * *", "@weekly": "0 0 * * sun", "@monthly": "0 0 1 * *", "@yearly": "0 0 1 jan *"}
	if v, ok := aliases[spec]; ok {
		spec = v
	}
	parts := strings.Fields(strings.ToLower(spec))
	if len(parts) != 5 {
		return nil, fmt.Errorf("cron: expected five fields")
	}
	c := &Cron{}
	for i, part := range parts {
		lo, hi := [5]int{0, 0, 1, 1, 0}[i], [5]int{59, 23, 31, 12, 7}[i]
		c.fields[i] = map[int]bool{}
		c.wild[i] = strings.HasPrefix(part, "*")
		number := func(s string) (int, error) {
			names := ""
			if i == 3 {
				names = "jan feb mar apr may jun jul aug sep oct nov dec"
			}
			if i == 4 {
				names = "sun mon tue wed thu fri sat"
			}
			for n, name := range strings.Fields(names) {
				if s == name {
					if i == 3 {
						n++
					}
					return n, nil
				}
			}
			n, err := strconv.Atoi(s)
			if err != nil || n < lo || n > hi {
				return 0, fmt.Errorf("cron: invalid field %d value %q", i+1, s)
			}
			return n, nil
		}
		for _, item := range strings.Split(part, ",") {
			base, stepText, stepped := strings.Cut(item, "/")
			step := 1
			if stepped {
				var err error
				step, err = strconv.Atoi(stepText)
				if err != nil || step < 1 {
					return nil, fmt.Errorf("cron: invalid step %q", item)
				}
			}
			a, b := lo, hi
			if base != "*" {
				left, right, ranged := strings.Cut(base, "-")
				var err error
				a, err = number(left)
				if err != nil {
					return nil, err
				}
				b = a
				if ranged {
					b, err = number(right)
					if err != nil {
						return nil, err
					}
				} else if stepped {
					return nil, fmt.Errorf("cron: step needs * or range: %q", item)
				}
				if a > b {
					return nil, fmt.Errorf("cron: reversed range %q", item)
				}
			}
			for n := a; n <= b; {
				v := n
				if i == 4 && v == 7 {
					v = 0
				}
				c.fields[i][v] = true
				if step > b-n {
					break
				}
				n += step
			}
		}
	}
	if c.wild[4] && !c.domFits() {
		return nil, fmt.Errorf("cron: day of month never falls in the listed months")
	}
	return c, nil
}

// domFits reports whether some listed month has some listed day of month.
// A restricted day of week ORs with a restricted day of month, so Parse checks
// this only when day of week is wild.
func (c *Cron) domFits() bool {
	for m := range c.fields[3] {
		days := time.Date(2000, time.Month(m)+1, 0, 0, 0, 0, 0, time.UTC).Day()
		for d := range c.fields[2] {
			if d <= days {
				return true
			}
		}
	}
	return false
}

func (c *Cron) Next(after time.Time) time.Time {
	t := after.In(time.Local).Truncate(time.Minute).Add(time.Minute)
	// The Gregorian calendar repeats every 400 years, a whole number of weeks.
	limit := t.AddDate(400, 0, 0)
	for t.Before(limit) {
		if !c.fields[3][int(t.Month())] {
			t = time.Date(t.Year(), t.Month()+1, 1, 0, 0, 0, 0, t.Location())
			continue
		}
		dom, dow := c.fields[2][t.Day()], c.fields[4][int(t.Weekday())]
		day := dom && dow
		if !c.wild[2] && !c.wild[4] {
			day = dom || dow
		}
		if day && c.fields[1][t.Hour()] && c.fields[0][t.Minute()] {
			return t
		}
		if !day || !c.fields[1][t.Hour()] {
			// Skip to the next hour; across an offset change, walk minutes instead.
			next := t.Add(time.Hour - time.Duration(t.Minute())*time.Minute)
			_, from := t.Zone()
			if _, to := next.Zone(); from == to {
				t = next
				continue
			}
		}
		t = t.Add(time.Minute)
	}
	return time.Time{}
}
