// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

// Package hostres reads what the host gives replication-manager's process: the memory it may still
// use (its cgroup's limit less what the cgroup holds, bounded by the host's available memory), the
// CPU its cgroup allows, and the processor's baseline (the instructions a native build may use).
// Linux reads /proc and /sys/fs/cgroup (v2, else v1); elsewhere the host's figures only.
package hostres

import (
	"bufio"
	"bytes"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"

	"golang.org/x/sys/cpu"
)

// The processor baselines a native build is made for.
const (
	BaselineAVX2  = "avx2"  // x86-64 with AVX2 and FMA (x86-64-v3)
	BaselineAVX   = "avx"   // x86-64 with AVX, without AVX2 or FMA
	BaselineARM64 = "arm64" // ARMv8.2 with the dot product instructions
	BaselineNone  = "none"  // none of them: no native build runs
)

// Baseline is the processor's baseline, from the instructions it reports (CPUID on x86, the
// hwcaps on arm64), the ones the operating system enables only.
func Baseline() string {
	return baselineOf(runtime.GOARCH, cpu.X86.HasAVX, cpu.X86.HasAVX2, cpu.X86.HasFMA, cpu.ARM64.HasASIMDDP)
}

func baselineOf(arch string, avx, avx2, fma, armDotProd bool) string {
	switch arch {
	case "amd64":
		switch {
		case avx2 && fma:
			return BaselineAVX2
		case avx:
			return BaselineAVX
		}
	case "arm64":
		if armDotProd || runtime.GOOS == "darwin" { // every Apple processor has it
			return BaselineARM64
		}
	}
	return BaselineNone
}

// Memory is what the process may still use.
type Memory struct {
	// LimitBytes: the cgroup's memory limit (the lowest of its hierarchy), 0 when none.
	LimitBytes int64 `json:"limitBytes"`
	// UsedBytes: what that cgroup holds now, its reclaimable file cache excepted.
	UsedBytes int64 `json:"usedBytes"`
	// HostAvailableBytes: the host's MemAvailable; HostTotalBytes its MemTotal.
	HostAvailableBytes int64 `json:"hostAvailableBytes"`
	HostTotalBytes     int64 `json:"hostTotalBytes"`
	// AvailableBytes: what is left to use: the limit less the use, never more than what the host
	// has available.
	AvailableBytes int64 `json:"availableBytes"`
	// Source names where the limit comes from: "cgroup v2", "cgroup v1" or "host".
	Source string `json:"source"`
}

// ReadMemory reads the memory of the process's cgroup and of the host.
func ReadMemory() Memory {
	return readMemory("/proc", "/sys/fs/cgroup")
}

func readMemory(procDir, cgroupRoot string) Memory {
	var m Memory
	m.HostTotalBytes, m.HostAvailableBytes = meminfo(filepath.Join(procDir, "meminfo"))
	m.Source = "host"
	limit, used, src := cgroupMemory(procDir, cgroupRoot)
	if limit > 0 && (m.HostTotalBytes == 0 || limit < m.HostTotalBytes) {
		m.LimitBytes, m.UsedBytes, m.Source = limit, used, src
	}
	m.AvailableBytes = m.HostAvailableBytes
	if m.LimitBytes > 0 {
		left := m.LimitBytes - m.UsedBytes
		if left < 0 {
			left = 0
		}
		if m.HostAvailableBytes == 0 || left < m.HostAvailableBytes {
			m.AvailableBytes = left
		}
	}
	if m.HostTotalBytes == 0 && m.AvailableBytes == 0 && runtime.GOOS != "linux" {
		// no /proc: nothing is known, nothing is assumed (the caller refuses to load)
		m.Source = "unknown"
	}
	return m
}

// meminfo reads MemTotal and MemAvailable (kB in the file).
func meminfo(path string) (total, available int64) {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0, 0
	}
	sc := bufio.NewScanner(bytes.NewReader(b))
	for sc.Scan() {
		k, v, ok := strings.Cut(sc.Text(), ":")
		if !ok {
			continue
		}
		f := strings.Fields(v)
		if len(f) == 0 {
			continue
		}
		n, err := strconv.ParseInt(f[0], 10, 64)
		if err != nil {
			continue
		}
		switch k {
		case "MemTotal":
			total = n * 1024
		case "MemAvailable":
			available = n * 1024
		}
	}
	return total, available
}

// cgroupDirs are the directories of the process's cgroup and its parents, most specific first:
// under cgroupRoot (v2: the unified hierarchy; v1: cgroupRoot/<controller>). In a container with
// its own cgroup namespace the path of /proc/self/cgroup is "/" and cgroupRoot is the
// container's cgroup itself.
func cgroupDirs(procDir, cgroupRoot, controller string) (dirs []string, v2 bool) {
	b, err := os.ReadFile(filepath.Join(procDir, "self", "cgroup"))
	if err != nil {
		return nil, false
	}
	path := ""
	for _, l := range strings.Split(string(b), "\n") {
		parts := strings.SplitN(l, ":", 3)
		if len(parts) != 3 {
			continue
		}
		if parts[0] == "0" && parts[1] == "" { // the unified hierarchy
			path, v2 = parts[2], true
			break
		}
		for _, c := range strings.Split(parts[1], ",") {
			if c == controller {
				path = parts[2]
			}
		}
	}
	base := cgroupRoot
	if !v2 {
		base = filepath.Join(cgroupRoot, controller)
	}
	if path == "" && !v2 {
		return nil, false
	}
	p := filepath.Clean("/" + path)
	for {
		d := filepath.Join(base, p)
		if st, err := os.Stat(d); err == nil && st.IsDir() {
			dirs = append(dirs, d)
		}
		if p == "/" {
			break
		}
		p = filepath.Dir(p)
	}
	if len(dirs) == 0 {
		dirs = []string{base}
	}
	return dirs, v2
}

// cgroupMemory is the lowest limit of the process's cgroup hierarchy and what that cgroup holds,
// its inactive file cache excepted (reclaimed before anything is killed).
func cgroupMemory(procDir, cgroupRoot string) (limit, used int64, source string) {
	dirs, v2 := cgroupDirs(procDir, cgroupRoot, "memory")
	if v2 {
		for _, d := range dirs {
			l := readLimit(filepath.Join(d, "memory.max"))
			if l <= 0 || (limit > 0 && l >= limit) {
				continue
			}
			limit = l
			used = readInt(filepath.Join(d, "memory.current")) - statValue(filepath.Join(d, "memory.stat"), "inactive_file")
		}
		if limit > 0 {
			source = "cgroup v2"
		}
	} else {
		for _, d := range dirs {
			l := readLimit(filepath.Join(d, "memory.limit_in_bytes"))
			if l <= 0 || (limit > 0 && l >= limit) {
				continue
			}
			limit = l
			used = readInt(filepath.Join(d, "memory.usage_in_bytes")) - statValue(filepath.Join(d, "memory.stat"), "total_inactive_file")
		}
		if limit > 0 {
			source = "cgroup v1"
		}
	}
	if used < 0 {
		used = 0
	}
	// cgroup v1 writes "no limit" as a page-rounded MaxInt64
	if limit >= math.MaxInt64/2 {
		limit = 0
	}
	return limit, used, source
}

// readLimit reads a limit file: "max" (v2) or a number; 0 for none or unreadable.
func readLimit(path string) int64 {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0
	}
	s := strings.TrimSpace(string(b))
	if s == "" || s == "max" || s == "-1" {
		return 0
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil || n <= 0 {
		return 0
	}
	return n
}

func readInt(path string) int64 {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0
	}
	n, _ := strconv.ParseInt(strings.TrimSpace(string(b)), 10, 64)
	return n
}

// statValue reads one key of a memory.stat file.
func statValue(path, key string) int64 {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0
	}
	for _, l := range strings.Split(string(b), "\n") {
		f := strings.Fields(l)
		if len(f) == 2 && f[0] == key {
			n, _ := strconv.ParseInt(f[1], 10, 64)
			return n
		}
	}
	return 0
}

// CPUQuota is the CPU the process's cgroup allows, in CPUs (cpu.max or the v1 CFS quota, rounded
// up), 0 when it sets no quota.
func CPUQuota() float64 {
	return cpuQuota("/proc", "/sys/fs/cgroup")
}

func cpuQuota(procDir, cgroupRoot string) float64 {
	dirs, v2 := cgroupDirs(procDir, cgroupRoot, "cpu")
	if len(dirs) == 0 {
		// no /proc/self/cgroup (a test, another system): the root files, as the SMT check read them
		dirs = []string{cgroupRoot}
		if _, err := os.Stat(filepath.Join(cgroupRoot, "cpu.max")); err == nil {
			v2 = true
		} else {
			dirs = []string{filepath.Join(cgroupRoot, "cpu")}
		}
	}
	best := 0.0
	for _, d := range dirs {
		q := 0.0
		if v2 {
			f := strings.Fields(readString(filepath.Join(d, "cpu.max")))
			if len(f) == 2 && f[0] != "max" {
				quota, _ := strconv.ParseFloat(f[0], 64)
				period, _ := strconv.ParseFloat(f[1], 64)
				if quota > 0 && period > 0 {
					q = quota / period
				}
			}
		} else {
			quota, _ := strconv.ParseFloat(readString(filepath.Join(d, "cpu.cfs_quota_us")), 64)
			period, _ := strconv.ParseFloat(readString(filepath.Join(d, "cpu.cfs_period_us")), 64)
			if quota > 0 && period > 0 {
				q = quota / period
			}
		}
		if q > 0 && (best == 0 || q < best) {
			best = q
		}
	}
	return best
}

func readString(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

// CPUs is the number of CPUs the process may use: the cgroup's quota rounded up, else the CPUs of
// its affinity mask.
func CPUs() int {
	n := runtime.NumCPU()
	if q := CPUQuota(); q > 0 {
		if c := int(math.Ceil(q)); c < n {
			n = c
		}
	}
	if n < 1 {
		n = 1
	}
	return n
}
