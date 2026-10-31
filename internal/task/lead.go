package task

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/minhtri2710/munsu/internal/harness"
	"github.com/minhtri2710/munsu/internal/pane"
	"github.com/minhtri2710/munsu/internal/store"
)

// The variables munsu lead sets for its assets: munsu's own path, which they run as the bell, and
// the lead process's pid, which munsu lead keeps as it execs the harness.
const (
	LeadBin = "MUNSU_BIN"
	LeadPID = "MUNSU_LEAD_PID"
)

// Lead execs harness name as the lead in the caller's terminal, with its lead_args after its
// command and args after those (§7 Harness config). It refuses in a seat (R-99) and a harness
// with no adapter or no lead_args (R-100).
func Lead(e Env, name string, args []string) error {
	if e.Seat != "" {
		return errors.New("munsu lead runs only in the Human's own terminal, never in a seat; " + Step(e.Up(), "ask %s"))
	}
	hdir := e.Home.Path("harnesses")
	a, err := harness.Load(name, hdir)
	switch {
	case errors.Is(err, harness.ErrNoHarness):
		return fmt.Errorf("%w; munsu lead runs %s, or start your harness yourself and keep munsu inbox --wait running for your mail", err, leadHarnesses(hdir))
	case err != nil:
		return err
	case len(a.LeadArgs) == 0:
		return fmt.Errorf("harness %s has no lead_args, so munsu lead cannot run it; munsu lead runs %s, or start %s yourself and keep munsu inbox --wait running for your mail", name, leadHarnesses(hdir), name)
	}
	v, err := a.Version()
	if err != nil {
		return err
	}
	if err := a.CheckMin(v, true); err != nil {
		return err
	}
	argv, err := a.Lead(e.Home.Path("lead", "cfg"))
	if err != nil {
		return err
	}
	bin, err := store.LookPath(argv[0], e.getenv("PATH"))
	if err != nil {
		return fmt.Errorf("munsu lead cannot run %s, which is not an executable on the filtered PATH; install it, then run munsu lead %s", argv[0], name)
	}
	self, err := os.Executable()
	if err != nil {
		return err
	}
	env := slices.DeleteFunc(slices.Clone(e.Environ), func(kv string) bool {
		return strings.HasPrefix(kv, LeadBin+"=") || strings.HasPrefix(kv, LeadPID+"=")
	})
	env = append(env, LeadBin+"="+self, LeadPID+"="+strconv.Itoa(os.Getpid()))
	return e.Sys.execve(bin, slices.Concat(argv, args), env)
}

// leadHarnesses names the adapters with lead_args.
func leadHarnesses(hdir string) string {
	var names []string
	for _, n := range harness.List(hdir) {
		if a, err := harness.Load(n, hdir); err == nil && len(a.LeadArgs) > 0 {
			names = append(names, n)
		}
	}
	if len(names) == 0 {
		return "no adapter here"
	}
	return strings.Join(names, ", ")
}

// LeadBell claims, in every lead box munsu inbox reads, each unacked message no bell has claimed,
// and reports whether it claimed any. A claim is a file in the box's rung/ dir, created
// exclusively, so one bell rings once for each message; it is not an ack (§6 Doorbell and ack).
func LeadBell(e Env) (bool, error) {
	rang, _, err := leadBell(e, nil)
	return rang, err
}

// leadBell is LeadBell; with seen set, it claims only a message that seen holds, by path, and
// returns the unacked, unclaimed messages it found.
func leadBell(e Env, seen map[string]bool) (bool, map[string]bool, error) {
	boxes, err := inboxDirs(e, "")
	if err != nil {
		return false, nil, err
	}
	rang, now := false, map[string]bool{}
	for _, b := range boxes {
		ents, err := os.ReadDir(b.in)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return rang, now, err
		}
		rung := filepath.Join(filepath.Dir(b.in), "rung")
		for _, d := range ents {
			path := filepath.Join(b.in, d.Name())
			_, acked := os.Lstat(filepath.Join(b.ack, d.Name()))
			_, claimed := os.Lstat(filepath.Join(rung, d.Name()))
			if acked == nil || claimed == nil {
				continue
			}
			if now[path] = true; seen != nil && !seen[path] {
				continue
			}
			c, err := claim(rung, d.Name())
			if err != nil {
				return rang, now, err
			}
			rang = rang || c
		}
	}
	return rang, now, nil
}

// UnclaimedLead is the lead box's unacked mail no bell has claimed.
func (t *Task) UnclaimedLead() []string {
	return slices.DeleteFunc(t.UnackedMail("lead"), func(n string) bool {
		_, err := os.Lstat(t.seatDir("lead", "rung", n))
		return err == nil
	})
}

// ClaimLead claims each of names in the lead box, as LeadBell does, and reports whether it
// claimed any.
func (t *Task) ClaimLead(names []string) (bool, error) {
	claimed := false
	for _, n := range names {
		c, err := claim(t.seatDir("lead", "rung"), n)
		if err != nil {
			return claimed, err
		}
		claimed = claimed || c
	}
	return claimed, nil
}

// claim creates rung/name exclusively, false when another bell holds it.
func claim(rung, name string) (bool, error) {
	if err := os.MkdirAll(rung, 0o700); err != nil {
		return false, err
	}
	err := store.WriteFileExcl(filepath.Join(rung, name), nil, 0o600)
	if errors.Is(err, fs.ErrExist) {
		return false, nil
	}
	return err == nil, err
}

// LeadWait runs LeadBell every poll until it claims a message, and reports whether it did. It
// claims only a message unacked on two polls in a row, so mail a running munsu inbox --wait takes
// within a poll rings nothing. Each lead process, named by LeadPID, has one waiter: another
// returns false at once, and the waiter returns false, removing its lock file, once that process
// is gone. At start it removes the lock files of gone leads that no waiter holds. A transient
// error, such as a store read racing munsu stop or a failed ps, is tried again the next poll.
func LeadWait(e Env, poll time.Duration) (bool, error) {
	pid, err := strconv.Atoi(e.getenv(LeadPID))
	if err != nil || pid <= 0 {
		return false, fmt.Errorf("munsu lead bell --wait runs under a lead that munsu lead started, which sets %s", LeadPID)
	}
	var lead pane.Ident
	var path string
	var f *os.File
	for {
		if lead, path, f, err = holdLeadWait(e, pid); err == nil {
			break
		}
		time.Sleep(poll)
	}
	if f == nil {
		return false, nil
	}
	defer store.Unflock(f)
	// The lead is its pid and start time: the harness may exec another program, as pi execs node.
	seen := map[string]bool{}
	for {
		if _, s := pane.Now(lead, e.Sys.probe); s == pane.Dead {
			os.Remove(path)
			return false, nil
		}
		rang, now, err := leadBell(e, seen)
		if rang {
			return true, nil
		}
		if err == nil {
			seen = now
		}
		time.Sleep(poll)
	}
}

// holdLeadWait probes the lead pid names and takes its waiter lock, after sweeping the locks of
// gone leads. A nil file with no error means the lead is gone or another waiter holds the lock.
func holdLeadWait(e Env, pid int) (pane.Ident, string, *os.File, error) {
	lead, err := e.Sys.probe(pid)
	if errors.Is(err, pane.ErrNoProcess) {
		return lead, "", nil, nil
	}
	if err != nil {
		return lead, "", nil, err
	}
	dir := e.Home.Path("lead", "wait")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return lead, "", nil, err
	}
	if err := sweepLeadWaits(e, dir); err != nil {
		return lead, "", nil, err
	}
	path := filepath.Join(dir, fmt.Sprintf("%d-%d", pid, lead.Start.Unix()))
	f, err := lockLeadWait(path)
	return lead, path, f, err
}

// lockLeadWait opens and flocks the waiter lock file at path; it returns no file while another
// holds the lock.
func lockLeadWait(path string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, nil
		}
		return nil, err
	}
	return f, nil
}

// sweepLeadWaits removes each lock file in dir whose pid and start time name no live process,
// once it holds the file's lock, so it never removes a running waiter's.
func sweepLeadWaits(e Env, dir string) error {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, d := range ents {
		var pid int
		var start int64
		if n, _ := fmt.Sscanf(d.Name(), "%d-%d", &pid, &start); n != 2 || pid <= 0 || d.Name() != fmt.Sprintf("%d-%d", pid, start) {
			continue
		}
		p, err := e.Sys.probe(pid)
		if err == nil && p.Start.Unix() == start {
			continue
		}
		if err != nil && !errors.Is(err, pane.ErrNoProcess) {
			return err
		}
		path := filepath.Join(dir, d.Name())
		f, err := lockLeadWait(path)
		if err != nil {
			return err
		}
		if f == nil {
			continue
		}
		err = os.Remove(path)
		store.Unflock(f)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	return nil
}
