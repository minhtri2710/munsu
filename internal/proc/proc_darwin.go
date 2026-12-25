//go:build darwin

package proc

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"strings"
	"syscall"
	"time"
	"unsafe"
)

// Darwin sysctl MIB constants and struct kinfo_proc / struct loadavg offsets (LP64, little-endian).
const (
	ctlKern       = 1
	kernProc      = 14
	kernProcAll   = 0
	kernProcPID   = 1
	kernProcArgs2 = 49
	ctlVM         = 2
	vmLoadAvg     = 2

	szomb  = 5
	pWexit = 0x2000

	kinfoProcSize = 648
	offStartSec   = 0
	offFlag       = 32
	offStat       = 36
	offPID        = 40
	offComm       = 243
	lenComm       = 17
	offPPID       = 560
	offPGID       = 564
	offTPGID      = 576

	loadAvgSize   = 24
	offLoadFscale = 16
)

func newSys() table { return darwinTable{} }

type darwinTable struct{}

func sysctlRaw(mib []int32, buf []byte) (int, error) {
	n := uintptr(len(buf))
	var out unsafe.Pointer
	if len(buf) > 0 {
		out = unsafe.Pointer(&buf[0])
	}
	_, _, errno := syscall.Syscall6(
		syscall.SYS___SYSCTL,
		uintptr(unsafe.Pointer(&mib[0])),
		uintptr(len(mib)),
		uintptr(out),
		uintptr(unsafe.Pointer(&n)),
		0,
		0,
	)
	if errno != 0 {
		return int(n), errno
	}
	return int(n), nil
}

// sysctlAlloc fetches a variable-length sysctl value, retrying on ENOMEM if the kernel buffer
// grew between the size query and the read.
func sysctlAlloc(mib []int32) ([]byte, error) {
	for range 8 {
		n, err := sysctlRaw(mib, nil)
		if err != nil {
			return nil, err
		}
		if n == 0 {
			return nil, nil
		}
		buf := make([]byte, n+n/8+64)
		got, err := sysctlRaw(mib, buf)
		if errors.Is(err, syscall.ENOMEM) {
			continue
		}
		if err != nil {
			return nil, err
		}
		return buf[:got], nil
	}
	return nil, syscall.ENOMEM
}

type kinfo struct {
	pid   int
	ppid  int
	pgid  int
	tpgid int
	start time.Time
	stat  byte
	flag  int32
	comm  string
}

func parseKinfo(b []byte) kinfo {
	sec := int64(binary.LittleEndian.Uint64(b[offStartSec : offStartSec+8]))
	flag := int32(binary.LittleEndian.Uint32(b[offFlag : offFlag+4]))
	stat := b[offStat]
	pid := int(int32(binary.LittleEndian.Uint32(b[offPID : offPID+4])))
	ppid := int(int32(binary.LittleEndian.Uint32(b[offPPID : offPPID+4])))
	pgid := int(int32(binary.LittleEndian.Uint32(b[offPGID : offPGID+4])))
	tpgid := int(int32(binary.LittleEndian.Uint32(b[offTPGID : offTPGID+4])))
	commBytes := b[offComm : offComm+lenComm]
	if i := bytes.IndexByte(commBytes, 0); i >= 0 {
		commBytes = commBytes[:i]
	}
	return kinfo{
		pid:   pid,
		ppid:  ppid,
		pgid:  pgid,
		tpgid: tpgid,
		start: time.Unix(sec, 0).In(time.Local),
		stat:  stat,
		flag:  flag,
		comm:  string(commBytes),
	}
}

func readKinfoPID(pid int) (kinfo, error) {
	var buf [kinfoProcSize]byte
	mib := []int32{ctlKern, kernProc, kernProcPID, int32(pid)}
	n, err := sysctlRaw(mib, buf[:])
	if errors.Is(err, syscall.ESRCH) {
		return kinfo{}, ErrNoProcess
	}
	if err != nil {
		return kinfo{}, fmt.Errorf("read process table: %w", err)
	}
	if n == 0 {
		return kinfo{}, ErrNoProcess
	}
	if n < kinfoProcSize {
		return kinfo{}, fmt.Errorf("read process table: short kinfo_proc (%d bytes)", n)
	}
	return parseKinfo(buf[:kinfoProcSize]), nil
}

// readProcArgs reads KERN_PROCARGS2 for pid and returns the space-joined argv, or "" if
// unavailable (exiting, zombie, or permission denied).
func readProcArgs(pid int) string {
	mib := []int32{ctlKern, kernProcArgs2, int32(pid)}
	// KERN_PROCARGS2 includes envp and returns ENOMEM or EINVAL when the buffer is too small.
	var stackBuf [16384]byte
	var buf []byte
	n, err := sysctlRaw(mib, stackBuf[:])
	if err == nil {
		buf = stackBuf[:n]
	} else if errors.Is(err, syscall.ENOMEM) || errors.Is(err, syscall.EINVAL) {
		buf, err = sysctlAlloc(mib)
	}
	if err != nil || len(buf) < 4 {
		return ""
	}
	argc := int(int32(binary.LittleEndian.Uint32(buf[:4])))
	p := buf[4:]
	// Skip exec_path and the NUL padding that follows it.
	if i := bytes.IndexByte(p, 0); i >= 0 {
		p = p[i:]
	} else {
		return ""
	}
	for len(p) > 0 && p[0] == 0 {
		p = p[1:]
	}
	if argc <= 0 || len(p) == 0 {
		return ""
	}
	args := make([]string, 0, min(argc, 64))
	for range argc {
		if len(p) == 0 {
			break
		}
		i := bytes.IndexByte(p, 0)
		if i < 0 {
			args = append(args, string(p))
			break
		}
		args = append(args, string(p[:i]))
		p = p[i+1:]
	}
	return strings.TrimSpace(strings.Join(args, " "))
}

func (darwinTable) tpgid(pid int) (int, error) {
	kp, err := readKinfoPID(pid)
	return kp.tpgid, err
}

func (darwinTable) probe(pid int) (Ident, error) {
	kp, err := readKinfoPID(pid)
	if err != nil {
		return Ident{}, err
	}
	zombie := kp.stat == szomb
	exiting := kp.flag&pWexit != 0
	var cmd string
	if !zombie {
		cmd = readProcArgs(pid)
	}
	defunct := zombie || (exiting && cmd == "")
	program := cmd
	if program == "" {
		program = "(" + kp.comm + ")"
	}
	return Ident{
		PID:     kp.pid,
		Start:   kp.start,
		Program: program,
		Defunct: defunct,
	}, nil
}

func readAllKinfo() ([]kinfo, error) {
	mib := []int32{ctlKern, kernProc, kernProcAll}
	buf, err := sysctlAlloc(mib)
	if err != nil {
		return nil, fmt.Errorf("read process table: %w", err)
	}
	count := len(buf) / kinfoProcSize
	out := make([]kinfo, 0, count)
	for i := range count {
		off := i * kinfoProcSize
		out = append(out, parseKinfo(buf[off:off+kinfoProcSize]))
	}
	return out, nil
}

func (darwinTable) procs() (map[int]Proc, error) {
	list, err := readAllKinfo()
	if err != nil {
		return nil, err
	}
	ps := make(map[int]Proc, len(list))
	for _, kp := range list {
		defunct := kp.stat == szomb
		program := kp.comm
		if defunct {
			program = "(" + kp.comm + ")"
		}
		ps[kp.pid] = Proc{
			Ident: Ident{
				PID:     kp.pid,
				Start:   kp.start,
				Program: program,
				Defunct: defunct,
			},
			PGID: kp.pgid,
		}
	}
	return ps, nil
}

func (darwinTable) ancestry(pid int) ([]ancestor, error) {
	list, err := readAllKinfo()
	if err != nil {
		return nil, err
	}
	byPID := make(map[int]kinfo, len(list))
	for _, kp := range list {
		byPID[kp.pid] = kp
	}
	var above []ancestor
	for seen := map[int]bool{}; !seen[pid]; {
		kp, ok := byPID[pid]
		if !ok {
			break
		}
		seen[pid] = true
		cmd := ""
		if kp.stat != szomb {
			cmd = readProcArgs(pid)
		}
		if cmd == "" {
			cmd = "(" + kp.comm + ")"
		}
		above = append(above, ancestor{pid, cmd})
		pid = kp.ppid
	}
	return above, nil
}

func (darwinTable) loadAvg() ([]byte, error) {
	var buf [loadAvgSize]byte
	mib := []int32{ctlVM, vmLoadAvg}
	n, err := sysctlRaw(mib, buf[:])
	if err != nil {
		return nil, fmt.Errorf("read loadavg: %w", err)
	}
	if n < loadAvgSize {
		return nil, fmt.Errorf("read loadavg: short buffer (%d bytes)", n)
	}
	fscale := float64(binary.LittleEndian.Uint64(buf[offLoadFscale : offLoadFscale+8]))
	if fscale == 0 {
		return nil, errors.New("read loadavg: zero fscale")
	}
	l1 := float64(binary.LittleEndian.Uint32(buf[0:4])) / fscale
	l5 := float64(binary.LittleEndian.Uint32(buf[4:8])) / fscale
	l15 := float64(binary.LittleEndian.Uint32(buf[8:12])) / fscale
	return fmt.Appendf(nil, "{ %.2f %.2f %.2f }\n", l1, l5, l15), nil
}
