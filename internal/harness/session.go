package harness

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/minhtri2710/munsu/internal/proc"
	"github.com/minhtri2710/munsu/internal/store"
)

// Sessions is where a built-in harness keeps its conversations, so munsu adopt can resume one a
// process munsu did not launch runs. home is the user's HOME.
type Sessions struct {
	// Running is the session the process fg runs, read from a record the harness keeps of it.
	Running func(home string, fg proc.Ident) (string, error)
	// File is the file that holds session sid, which a process ran in cwd.
	File func(home, cwd, sid string) (string, error)
	// CwdScoped is a harness that resumes a session only in the dir it ran in.
	CwdScoped bool
	// CutsFile is a harness munsu rewinds by cutting a copy of the session file itself, which
	// the next launch starts from. Any other harness writes the cut copy with its own command.
	CutsFile bool
	// claude is the session format a Transcript reads: claude's, else pi's.
	claude bool
	// entries reads a session file's tree and the id of its current leaf.
	entries func(data []byte) (map[string]entry, string, error)
	// Limit is what holds an adoption back, "" for nothing.
	Limit string
}

// ErrNoSessionFile is a session id with no file: a mistyped id, or a conversation that has not
// taken a turn, which the harness writes no file for.
var ErrNoSessionFile = errors.New("no file holds that session")

var sessionID = regexp.MustCompile(`^[0-9a-f][0-9a-f-]{7,63}$`)

var stores = map[string]Sessions{
	"claude": {claude: true, Running: claudeRunning, File: claudeFile, entries: claudeEntries},
	"pi": {Running: func(string, proc.Ident) (string, error) {
		return "", errors.New("pi keeps no record of the session a process runs")
	}, File: piFile, CwdScoped: true, CutsFile: true, entries: piEntries, Limit: "munsu adopt needs the conversation named with --session, and only a seat in that conversation's own dir takes it over"},
}

// SessionsOf is a's session_store; ok is false for an adapter that names none.
func SessionsOf(a *Adapter) (Sessions, bool) {
	s, ok := stores[a.SessionStore]
	return s, ok
}

// claudeRunning reads ~/.claude/sessions/<pid>.json, which an interactive claude writes while it
// runs: its pid, kind and start, to the second in UTC, must be fg's.
func claudeRunning(home string, fg proc.Ident) (string, error) {
	p := filepath.Join(home, ".claude", "sessions", fmt.Sprintf("%d.json", fg.PID))
	data, err := store.ReadNoFollow(p, 64<<10)
	if errors.Is(err, fs.ErrNotExist) {
		return "", fmt.Errorf("claude keeps no record of pid %d in %s", fg.PID, filepath.Dir(p))
	}
	if err != nil {
		return "", err
	}
	var r struct {
		PID       int    `json:"pid"`
		SessionID string `json:"sessionId"`
		ProcStart string `json:"procStart"`
		Kind      string `json:"kind"`
	}
	if err := json.Unmarshal(data, &r); err != nil {
		return "", fmt.Errorf("%s: %w", p, err)
	}
	start, err := time.ParseInLocation("Mon Jan _2 15:04:05 2006", r.ProcStart, time.UTC)
	switch {
	case err != nil || r.PID != fg.PID || !start.Equal(fg.Start.UTC().Truncate(time.Second)):
		return "", fmt.Errorf("%s names another process than pid %d started %s", p, fg.PID, fg.Start.UTC().Format(time.DateTime))
	case r.Kind != "interactive":
		return "", fmt.Errorf("%s is of a %q claude, not an interactive one", p, r.Kind)
	case !sessionID.MatchString(r.SessionID):
		return "", fmt.Errorf("%s names session %q", p, r.SessionID)
	}
	return r.SessionID, nil
}

// claudeFile finds ~/.claude/projects/<slug>/<sid>.jsonl in any project: claude --resume takes a
// session from any cwd.
func claudeFile(home, _, sid string) (string, error) {
	if !sessionID.MatchString(sid) {
		return "", fmt.Errorf("%q is not a session id", sid)
	}
	root := filepath.Join(home, ".claude", "projects")
	dirs, err := os.ReadDir(root)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return "", err
	}
	for _, d := range dirs {
		if p := filepath.Join(root, d.Name(), sid+".jsonl"); d.IsDir() && regular(p) {
			return p, nil
		}
	}
	return "", ErrNoSessionFile
}

// piFile finds ~/.pi/agent/sessions/--<cwd, its slashes as dashes>--/<time>_<sid>.jsonl, the
// one file of that session there; the dir is read as named, never as a pattern.
func piFile(home, cwd, sid string) (string, error) {
	if !sessionID.MatchString(sid) {
		return "", fmt.Errorf("%q is not a session id", sid)
	}
	dir := filepath.Join(home, ".pi", "agent", "sessions", "--"+strings.ReplaceAll(strings.Trim(cwd, "/"), "/", "-")+"--")
	ents, err := os.ReadDir(dir)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return "", err
	}
	var m []string
	for _, d := range ents {
		if strings.HasSuffix(d.Name(), "_"+sid+".jsonl") {
			m = append(m, filepath.Join(dir, d.Name()))
		}
	}
	if len(m) != 1 || !regular(m[0]) {
		return "", ErrNoSessionFile
	}
	return m[0], nil
}

// regular is whether p is a regular file itself, not a link, dir or device.
func regular(p string) bool {
	fi, err := os.Lstat(p)
	return err == nil && fi.Mode().IsRegular()
}
