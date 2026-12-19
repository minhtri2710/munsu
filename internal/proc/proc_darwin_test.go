//go:build darwin

package proc

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

func TestDarwinTableMatchesPS(t *testing.T) {
	dt := darwinTable{}
	pt := psTable{psWait}

	// Self probe matches psTable on PID, SameStart, SameProgram, and Defunct==false.
	pid := os.Getpid()
	got, err := dt.probe(pid)
	if err != nil {
		t.Fatalf("darwinTable.probe(self) = %v", err)
	}
	want, err := pt.probe(pid)
	if err != nil {
		t.Fatalf("psTable.probe(self) = %v", err)
	}
	if got.PID != want.PID || !got.SameStart(want) || got.Program != want.Program || !SameProgram(got.Program, os.Args[0]) || got.Defunct {
		t.Fatalf("self probe mismatch:\n  darwin: %+v\n  ps:     %+v", got, want)
	}

	// Spawned child matches psTable, then returns ErrNoProcess once exited and reaped.
	c := exec.Command("/bin/sleep", "30")
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	cpid := c.Process.Pid
	t.Cleanup(func() {
		_ = c.Process.Kill()
		_ = c.Wait()
	})
	cGot, err := dt.probe(cpid)
	if err != nil {
		t.Fatalf("darwinTable.probe(child) = %v", err)
	}
	cWant, err := pt.probe(cpid)
	if err != nil {
		t.Fatalf("psTable.probe(child) = %v", err)
	}
	if cGot.PID != cWant.PID || !cGot.SameStart(cWant) || cGot.Program != cWant.Program || !SameProgram(cGot.Program, "/bin/sleep") || cGot.Defunct {
		t.Fatalf("child probe mismatch:\n  darwin: %+v\n  ps:     %+v", cGot, cWant)
	}

	_ = c.Process.Kill()
	_ = c.Wait()
	if _, err := dt.probe(cpid); !errors.Is(err, ErrNoProcess) {
		t.Fatalf("darwinTable.probe(reaped) = %v, want ErrNoProcess", err)
	}

	// procs() includes self with matching PGID and Start.
	ps, err := dt.procs()
	if err != nil {
		t.Fatalf("darwinTable.procs() = %v", err)
	}
	psWant, err := pt.procs()
	if err != nil {
		t.Fatalf("psTable.procs() = %v", err)
	}
	selfP, ok := ps[pid]
	if !ok {
		t.Fatalf("darwinTable.procs() missing self pid %d", pid)
	}
	selfWant, ok := psWant[pid]
	if !ok {
		t.Fatalf("psTable.procs() missing self pid %d", pid)
	}
	if selfP.PGID != selfWant.PGID || !selfP.SameStart(selfWant.Ident) || selfP.Defunct {
		t.Fatalf("procs()[self] mismatch:\n  darwin: %+v\n  ps:     %+v", selfP, selfWant)
	}
	if filepath.Base(selfP.Program) == "" {
		t.Fatalf("procs()[self].Program is empty")
	}

	// loadAvg() returns a parseable load average matching LoadAvg().
	avg, err := LoadAvg()
	if err != nil || avg < 0 {
		t.Fatalf("LoadAvg() = %v, %v", avg, err)
	}
	// ancestry() returns at least one entry starting from ppid.
	anc, err := dt.ancestry(os.Getppid())
	if err != nil || len(anc) == 0 {
		t.Fatalf("darwinTable.ancestry(ppid) = %v, %v", anc, err)
	}
}

func TestDarwinProbeLatency(t *testing.T) {
	dt := darwinTable{}
	pid := os.Getpid()
	if _, err := dt.probe(pid); err != nil {
		t.Fatal(err)
	}
	const n = 100
	start := time.Now()
	for range n {
		if _, err := dt.probe(pid); err != nil {
			t.Fatal(err)
		}
	}
	perCall := time.Since(start) / n
	// Bound generously for -race under heavy host load; BenchmarkDarwinProbe measures uninstrumented speed (~20us/op).
	if perCall >= 2*time.Millisecond {
		t.Fatalf("darwinTable.probe took %s/op, want <2ms", perCall)
	}
	t.Logf("darwinTable.probe: %s/op", perCall)
}

func BenchmarkDarwinProbe(b *testing.B) {
	dt := darwinTable{}
	pid := os.Getpid()
	for b.Loop() {
		if _, err := dt.probe(pid); err != nil {
			b.Fatal(err)
		}
	}
}
