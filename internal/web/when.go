package web

import "time"

// when is t as every page shows a time: serve's local time with its offset, as the CLI's text
// views do. Records, JSON and the API stay in UTC. What ends within minutes shows the time of day alone.
func when(t time.Time) string { return t.Local().Format("2006-01-02 15:04:05 -07:00") }

// whenAt is a record's UTC time at as when shows it, at itself when it does not parse.
func whenAt(at string) string {
	if t, err := time.Parse(time.RFC3339, at); err == nil {
		return when(t)
	}
	return at
}

// zoneMinutes is serve's offset from UTC now, for the rows a page draws itself.
func zoneMinutes() int {
	_, s := time.Now().Zone()
	return s / 60
}
