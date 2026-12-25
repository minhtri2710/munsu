package proc

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// pfExiting is PF_EXITING in /proc/<pid>/stat's flags: set as the process starts to exit, before
// it frees its memory, cmdline included, and closes its files.
const pfExiting = 0x4

// userHZ is the clock tick of /proc/<pid>/stat's starttime: USER_HZ, 100 on every Linux port Go
// supports.
const userHZ = 100

type procTable struct {
	root string
	stat func(root string, pid int) (procStat, error)
}

func (t procTable) loadAvg() ([]byte, error) { return os.ReadFile(filepath.Join(t.root, "loadavg")) }

func (t procTable) tpgid(pid int) (int, error) {
	s, err := t.stat(t.root, pid)
	return s.tpgid, err
}

// boot reads root's boot id and its btime, the wall-clock second the kernel now puts the boot at,
// which moves whenever the wall clock is stepped.
func boot(root string) (id string, btime int64, err error) {
	b, err := os.ReadFile(filepath.Join(root, "sys", "kernel", "random", "boot_id"))
	if err != nil {
		return "", 0, fmt.Errorf("read process table: %w", err)
	}
	stat, err := os.ReadFile(filepath.Join(root, "stat"))
	if err != nil {
		return "", 0, fmt.Errorf("read process table: %w", err)
	}
	for l := range strings.Lines(string(stat)) {
		if v, ok := strings.CutPrefix(l, "btime "); ok {
			btime, err = strconv.ParseInt(strings.TrimSpace(v), 10, 64)
			if id = strings.TrimSpace(string(b)); err == nil && id != "" {
				return id, btime, nil
			}
		}
	}
	return "", 0, fmt.Errorf("read process table: no boot id or btime under %s", root)
}

// zombie and exiting are its main thread's.
type procStat struct {
	comm            string
	zombie, exiting bool
	ppid            int
	pgid            int
	tpgid           int
	ticks           uint64
}

// readStat reads pid's stat under root; comm may hold spaces and parentheses, so the fields
// after it start at the last ')'.
func readStat(root string, pid int) (procStat, error) {
	data, err := os.ReadFile(filepath.Join(root, strconv.Itoa(pid), "stat"))
	if err != nil {
		return procStat{}, procErr(err)
	}
	open, end := bytes.IndexByte(data, '('), bytes.LastIndexByte(data, ')')
	var f []string
	if open >= 0 && end > open {
		f = strings.Fields(string(data[end+1:]))
	}
	// f[0] is field 3, state; f[1] field 4, ppid; f[2] field 5, pgrp; f[5] field 8, tpgid; f[6]
	// field 9, flags; f[19] field 22, starttime.
	if len(f) < 20 {
		return procStat{}, fmt.Errorf("read process table: unexpected stat %q", data)
	}
	ppid, perr := strconv.Atoi(f[1])
	pgid, gerr := strconv.Atoi(f[2])
	tpgid, terr0 := strconv.Atoi(f[5])
	flags, ferr := strconv.ParseUint(f[6], 10, 64)
	ticks, terr := strconv.ParseUint(f[19], 10, 64)
	if err := errors.Join(perr, gerr, terr0, ferr, terr); err != nil {
		return procStat{}, fmt.Errorf("read process table: %w", err)
	}
	return procStat{string(data[open+1 : end]), f[0] == "Z", flags&pfExiting != 0, ppid, pgid, tpgid, ticks}, nil
}

func procErr(err error) error {
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ESRCH) {
		return ErrNoProcess
	}
	return fmt.Errorf("read process table: %w", err)
}

// ident names program as ps does a zombie's, " <defunct>" after it, when defunct.
func (s procStat) ident(pid int, bootID string, btime int64, program string, defunct bool) Ident {
	if defunct {
		program += " <defunct>"
	}
	return Ident{PID: pid, Start: time.Unix(btime+int64(s.ticks/userHZ), 0), Boot: bootID, Ticks: s.ticks, Program: program, Defunct: defunct}
}

// args is pid's arguments under root joined by spaces, "" when it has none.
func args(root string, pid int) (string, error) {
	cmdline, err := os.ReadFile(filepath.Join(root, strconv.Itoa(pid), "cmdline"))
	if err != nil {
		return "", procErr(err)
	}
	return strings.ReplaceAll(strings.TrimRight(string(cmdline), "\x00"), "\x00", " "), nil
}

// command is what ps's command prints for a process of args: args, or [comm] when there are none.
func command(args string, s procStat) string {
	if args == "" {
		return "[" + s.comm + "]"
	}
	return args
}

func (t procTable) probe(pid int) (Ident, error) {
	bootID, btime, err := boot(t.root)
	if err != nil {
		return Ident{}, err
	}
	// cmdline is read before stat: an exiting process is flagged before it frees the memory
	// cmdline is read from, so an empty one is followed by a stat that shows the exit. One that
	// keeps its cmdline reads as its program, as before its exit; a zombie, whose cmdline may be
	// read before it died, as [comm]. A main thread that exits alone leaves the process to run on,
	// with the arguments its other threads read.
	a, err := args(t.root, pid)
	if err != nil {
		return Ident{}, err
	}
	s, err := t.stat(t.root, pid)
	if err != nil {
		return Ident{}, err
	}
	if s.zombie {
		a = ""
	}
	defunct := s.zombie || s.exiting && a == ""
	if defunct {
		var live bool
		if a, live, err = t.thread(pid); err != nil {
			return Ident{}, err
		}
		defunct = !live
	}
	return s.ident(pid, bootID, btime, command(a, s), defunct), nil
}

// thread is the arguments of a thread of pid's other than its main one that is neither a zombie
// nor exiting, and whether there is one.
func (t procTable) thread(pid int) (string, bool, error) {
	dir := filepath.Join(t.root, strconv.Itoa(pid), "task")
	ents, err := os.ReadDir(dir)
	if err != nil {
		if err = procErr(err); unseen(err) {
			return "", false, nil
		}
		return "", false, err
	}
	for _, d := range ents {
		tid, err := strconv.Atoi(d.Name())
		if err != nil || tid == pid {
			continue
		}
		s, err := t.stat(dir, tid)
		if err == nil && (s.zombie || s.exiting) {
			continue
		}
		var a string
		if err == nil {
			a, err = args(dir, tid)
		}
		switch {
		case unseen(err):
			continue
		case err != nil:
			return "", false, err
		}
		return a, true, nil
	}
	return "", false, nil
}

// procs leaves out, as ps does, a process it cannot see: one gone while it reads, or one whose
// stat it may not read; any other error fails it.
func (t procTable) procs() (map[int]Proc, error) {
	bootID, btime, err := boot(t.root)
	if err != nil {
		return nil, err
	}
	ents, err := os.ReadDir(t.root)
	if err != nil {
		return nil, fmt.Errorf("read process table: %w", err)
	}
	ps := map[int]Proc{}
	for _, d := range ents {
		pid, err := strconv.Atoi(d.Name())
		if err != nil {
			continue
		}
		s, err := t.stat(t.root, pid)
		switch {
		case unseen(err):
			continue
		case err != nil:
			return nil, err
		}
		// No cmdline is read here, so only a zombie with no live thread reads defunct.
		defunct := s.zombie
		if defunct {
			_, live, err := t.thread(pid)
			if err != nil {
				return nil, err
			}
			defunct = !live
		}
		ps[pid] = Proc{s.ident(pid, bootID, btime, s.comm, defunct), s.pgid}
	}
	return ps, nil
}

func (t procTable) ancestry(pid int) ([]ancestor, error) {
	var above []ancestor
	for seen := map[int]bool{}; !seen[pid]; {
		s, err := t.stat(t.root, pid)
		var a string
		if err == nil {
			a, err = args(t.root, pid)
		}
		switch {
		case unseen(err):
			return above, nil
		case err != nil:
			return nil, err
		}
		seen[pid] = true
		above = append(above, ancestor{pid, command(a, s)})
		pid = s.ppid
	}
	return above, nil
}

func unseen(err error) bool { return errors.Is(err, ErrNoProcess) || errors.Is(err, fs.ErrPermission) }
