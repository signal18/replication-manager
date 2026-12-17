// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package hostres

import (
	"os"
	"path/filepath"
	"testing"
)

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

const meminfoText = "MemTotal:       16000000 kB\nMemFree:         1000000 kB\nMemAvailable:    8000000 kB\n"

// TestMemoryCgroupV2Container: a container with its own cgroup namespace ("0::/"), a limit of
// 1.5 GB, 600 MB held of which 100 MB inactive file cache: 1 GB left, under the host's 8 GB.
func TestMemoryCgroupV2Container(t *testing.T) {
	d := t.TempDir()
	proc, cg := filepath.Join(d, "proc"), filepath.Join(d, "cg")
	write(t, filepath.Join(proc, "meminfo"), meminfoText)
	write(t, filepath.Join(proc, "self", "cgroup"), "0::/\n")
	write(t, filepath.Join(cg, "memory.max"), "1500000000\n")
	write(t, filepath.Join(cg, "memory.current"), "600000000\n")
	write(t, filepath.Join(cg, "memory.stat"), "anon 400000000\ninactive_file 100000000\n")
	m := readMemory(proc, cg)
	if m.Source != "cgroup v2" || m.LimitBytes != 1500000000 || m.UsedBytes != 500000000 || m.AvailableBytes != 1000000000 {
		t.Fatalf("%+v", m)
	}
}

// TestMemoryCgroupV2HostService: a systemd service, the lowest limit of its hierarchy wins.
func TestMemoryCgroupV2HostService(t *testing.T) {
	d := t.TempDir()
	proc, cg := filepath.Join(d, "proc"), filepath.Join(d, "cg")
	write(t, filepath.Join(proc, "meminfo"), meminfoText)
	write(t, filepath.Join(proc, "self", "cgroup"), "0::/system.slice/repman.service\n")
	write(t, filepath.Join(cg, "system.slice", "memory.max"), "3000000000\n")
	write(t, filepath.Join(cg, "system.slice", "memory.current"), "2000000000\n")
	write(t, filepath.Join(cg, "system.slice", "repman.service", "memory.max"), "max\n")
	write(t, filepath.Join(cg, "system.slice", "repman.service", "memory.current"), "300000000\n")
	m := readMemory(proc, cg)
	if m.LimitBytes != 3000000000 || m.AvailableBytes != 1000000000 {
		t.Fatalf("%+v", m)
	}
}

// TestMemoryNoLimit: no cgroup limit (v1 writes a page-rounded MaxInt64): the host's available.
func TestMemoryNoLimit(t *testing.T) {
	d := t.TempDir()
	proc, cg := filepath.Join(d, "proc"), filepath.Join(d, "cg")
	write(t, filepath.Join(proc, "meminfo"), meminfoText)
	write(t, filepath.Join(proc, "self", "cgroup"), "12:memory:/docker/abc\n")
	write(t, filepath.Join(cg, "memory", "memory.limit_in_bytes"), "9223372036854771712\n")
	write(t, filepath.Join(cg, "memory", "memory.usage_in_bytes"), "100\n")
	m := readMemory(proc, cg)
	if m.Source != "host" || m.LimitBytes != 0 || m.AvailableBytes != 8000000*1024 {
		t.Fatalf("%+v", m)
	}
}

// TestMemoryHostBound: a limit above what the host has free leaves the host's available.
func TestMemoryHostBound(t *testing.T) {
	d := t.TempDir()
	proc, cg := filepath.Join(d, "proc"), filepath.Join(d, "cg")
	write(t, filepath.Join(proc, "meminfo"), "MemTotal: 16000000 kB\nMemAvailable: 500000 kB\n")
	write(t, filepath.Join(proc, "self", "cgroup"), "0::/\n")
	write(t, filepath.Join(cg, "memory.max"), "8000000000\n")
	write(t, filepath.Join(cg, "memory.current"), "100000000\n")
	m := readMemory(proc, cg)
	if m.AvailableBytes != 500000*1024 {
		t.Fatalf("%+v", m)
	}
}

func TestCPUQuota(t *testing.T) {
	d := t.TempDir()
	proc, cg := filepath.Join(d, "proc"), filepath.Join(d, "cg")
	write(t, filepath.Join(proc, "self", "cgroup"), "0::/\n")
	write(t, filepath.Join(cg, "cpu.max"), "max 100000\n")
	if q := cpuQuota(proc, cg); q != 0 {
		t.Fatalf("no quota: %v", q)
	}
	write(t, filepath.Join(cg, "cpu.max"), "250000 100000\n")
	if q := cpuQuota(proc, cg); q != 2.5 {
		t.Fatalf("2.5 CPUs: %v", q)
	}
	// v1
	write(t, filepath.Join(proc, "self", "cgroup"), "4:cpu,cpuacct:/\n")
	cg1 := filepath.Join(d, "cg1")
	write(t, filepath.Join(cg1, "cpu", "cpu.cfs_quota_us"), "-1\n")
	write(t, filepath.Join(cg1, "cpu", "cpu.cfs_period_us"), "100000\n")
	if q := cpuQuota(proc, cg1); q != 0 {
		t.Fatalf("v1 no quota: %v", q)
	}
	write(t, filepath.Join(cg1, "cpu", "cpu.cfs_quota_us"), "200000\n")
	if q := cpuQuota(proc, cg1); q != 2 {
		t.Fatalf("v1 2 CPUs: %v", q)
	}
}

func TestBaseline(t *testing.T) {
	for _, c := range []struct {
		arch                  string
		avx, avx2, fma, armdp bool
		want                  string
	}{
		{"amd64", true, true, true, false, BaselineAVX2},
		{"amd64", true, true, false, false, BaselineAVX}, // AVX2 without FMA: the AVX build
		{"amd64", true, false, false, false, BaselineAVX},
		{"amd64", false, false, false, false, BaselineNone},
		{"arm64", false, false, false, true, BaselineARM64},
		{"386", true, true, true, false, BaselineNone},
	} {
		if got := baselineOf(c.arch, c.avx, c.avx2, c.fma, c.armdp); got != c.want {
			t.Errorf("%+v: %s", c, got)
		}
	}
	if b := Baseline(); b == "" {
		t.Fatal("empty baseline")
	}
}
