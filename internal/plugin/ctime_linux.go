package plugin

import "syscall"

func ctime(st *syscall.Stat_t) int64 { return st.Ctim.Nano() }
