package pane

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

// userHZ is the clock tick of /proc/<pid>/stat's starttime: USER_HZ, 100 on every Linux port Go
// supports.
const userHZ = 100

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

// procStat is one /proc/<pid>/stat: comm, whether it is a zombie, its process group and its
// start in clock ticks since boot.
type procStat struct {
	comm   string
	zombie bool
	pgid   int
	ticks  uint64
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
	// f[0] is field 3, state; f[2] field 5, pgrp; f[19] field 22, starttime.
	if len(f) < 20 {
		return procStat{}, fmt.Errorf("read process table: unexpected stat %q", data)
	}
	pgid, gerr := strconv.Atoi(f[2])
	ticks, terr := strconv.ParseUint(f[19], 10, 64)
	if err := errors.Join(gerr, terr); err != nil {
		return procStat{}, fmt.Errorf("read process table: %w", err)
	}
	return procStat{string(data[open+1 : end]), f[0] == "Z", pgid, ticks}, nil
}

func procErr(err error) error {
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ESRCH) {
		return ErrNoProcess
	}
	return fmt.Errorf("read process table: %w", err)
}

// ident names program as ps does, " <defunct>" after a zombie's.
func (s procStat) ident(pid int, bootID string, btime int64, program string) Ident {
	if s.zombie {
		program += " <defunct>"
	}
	return Ident{PID: pid, Start: time.Unix(btime+int64(s.ticks/userHZ), 0), Boot: bootID, Ticks: s.ticks, Program: program}
}

// probeProc is Probe read from the procfs at root. Program is what ps's command prints: the
// arguments joined by spaces, or [comm] when there are none.
func probeProc(root string, pid int) (Ident, error) {
	bootID, btime, err := boot(root)
	if err != nil {
		return Ident{}, err
	}
	s, err := readStat(root, pid)
	if err != nil {
		return Ident{}, err
	}
	cmdline, err := os.ReadFile(filepath.Join(root, strconv.Itoa(pid), "cmdline"))
	if err != nil {
		return Ident{}, procErr(err)
	}
	program := strings.ReplaceAll(strings.TrimRight(string(cmdline), "\x00"), "\x00", " ")
	if program == "" {
		program = "[" + s.comm + "]"
	}
	return s.ident(pid, bootID, btime, program), nil
}

// procsProc is Procs read from the procfs at root, each pid's stat through stat. As ps does, it
// leaves out a process it cannot see: one gone while it reads, or one whose stat it may not read;
// any other error fails it.
func procsProc(root string, stat func(root string, pid int) (procStat, error)) (map[int]Proc, error) {
	bootID, btime, err := boot(root)
	if err != nil {
		return nil, err
	}
	ents, err := os.ReadDir(root)
	if err != nil {
		return nil, fmt.Errorf("read process table: %w", err)
	}
	ps := map[int]Proc{}
	for _, d := range ents {
		pid, err := strconv.Atoi(d.Name())
		if err != nil {
			continue
		}
		s, err := stat(root, pid)
		switch {
		case errors.Is(err, ErrNoProcess) || errors.Is(err, fs.ErrPermission):
			continue
		case err != nil:
			return nil, err
		}
		ps[pid] = Proc{s.ident(pid, bootID, btime, s.comm), s.pgid}
	}
	return ps, nil
}
