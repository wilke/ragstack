package loadtool

import (
	"fmt"
	"os"
	"strconv"
	"strings"
)

type procSample struct {
	ok      bool
	cpuTick int64
	rssKB   int64
}

const userHZ = 100 // USER_HZ on Linux

// sampleProc reads /proc/<pid>/stat (utime+stime) and VmHWM. pid 0 = off.
func sampleProc(pid int) procSample {
	if pid <= 0 {
		return procSample{}
	}
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return procSample{}
	}
	s := string(b)
	i := strings.LastIndex(s, ")")
	if i < 0 {
		return procSample{}
	}
	f := strings.Fields(s[i+1:])
	if len(f) < 13 {
		return procSample{}
	}
	ut, e1 := strconv.ParseInt(f[11], 10, 64)
	st, e2 := strconv.ParseInt(f[12], 10, 64)
	if e1 != nil || e2 != nil {
		return procSample{}
	}
	p := procSample{ok: true, cpuTick: ut + st}
	if sb, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", pid)); err == nil {
		for _, l := range strings.Split(string(sb), "\n") {
			if strings.HasPrefix(l, "VmHWM:") {
				if g := strings.Fields(l); len(g) >= 2 {
					p.rssKB, _ = strconv.ParseInt(g[1], 10, 64)
				}
			}
		}
	}
	return p
}

func applyProc(res *LevelResult, before, after procSample) {
	if !before.ok || !after.ok {
		return
	}
	cpu := float64(after.cpuTick-before.cpuTick) / userHZ
	rss := after.rssKB
	res.ServerCPUSeconds, res.ServerRSSPeakKB = &cpu, &rss
}
