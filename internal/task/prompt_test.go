package task

import "testing"

// TestLoadAvgReadsHost reads this host's load the way max_load does: /proc/loadavg on linux,
// sysctl vm.loadavg on darwin, in any locale of the caller.
func TestLoadAvgReadsHost(t *testing.T) {
	for _, lc := range []string{"C", "de_DE.UTF-8"} {
		t.Run(lc, func(t *testing.T) {
			t.Setenv("LC_ALL", lc)
			if l, err := loadAvg(); err != nil || l < 0 {
				t.Fatalf("load %v: %v", l, err)
			}
		})
	}
}
