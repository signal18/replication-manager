// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package configurator

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const defaultSharedPct = "threads:10,innodb:45,myisam:4,aria:8,rocksdb:1,tokudb:0,s3:1,archive:1,querycache:0,tidesdb:1,pfs:4,fscache:20,columnstore:20,duckdb:10"

// One server carrying InnoDB, ColumnStore, DuckDB and S3: the analytic shares count only with
// their tag and come out of InnoDB's, so the sum of the shares never moves.
func TestAnalyticEngineMemory(t *testing.T) {
	for _, tc := range []struct {
		name, mem, shares         string
		tags                      []string
		innodb, csCache, csUM, dk string
		innodbPct, csPct, dkPct   int
	}{
		// the default split at 16 GB, all engines: InnoDB 15%, ColumnStore 20%, DuckDB 10%
		{"16G all engines", "16G", defaultSharedPct, []string{"innodb", "mcs", "duckdb", "s3"}, "2432", "1024", "2048", "1536", 15, 20, 10},
		// no analytic engine: InnoDB keeps its 45%, nothing for the others
		{"16G InnoDB only", "16G", defaultSharedPct, []string{"innodb", "s3"}, "7296", "0", "0", "0", 45, 0, 0},
		// DuckDB alone: InnoDB 35%
		{"16G DuckDB only", "16G", defaultSharedPct, []string{"duckdb"}, "5632", "0", "0", "1536", 35, 0, 10},
		// ColumnStore alone: InnoDB 25%
		{"16G ColumnStore only", "16G", defaultSharedPct, []string{"mcs"}, "4096", "1024", "2048", "0", 25, 20, 0},
		// shares that do not fit in InnoDB's: scaled down together, InnoDB kept at 10% at least
		{"over-configured", "16G", "innodb:45,columnstore:40,duckdb:20,fscache:20", []string{"mcs", "duckdb"}, "1792", "1152", "2432", "1792", 11, 23, 11},
		// a setting written before the analytic shares: nothing for them, InnoDB unchanged
		{"older setting", "16G", "threads:10,innodb:45,fscache:20", []string{"mcs", "duckdb"}, "7296", "0", "0", "0", 45, 0, 0},
		// a small node: each loaded engine at least the engine floor
		{"2G all engines", "2G", defaultSharedPct, []string{"mcs", "duckdb"}, "256", "128", "256", "128", 15, 20, 10},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := &Configurator{}
			c.ClusterConfig.ProvMem = tc.mem
			c.ClusterConfig.ProvMemSharedPct = tc.shares
			c.SetTags(TypeDB, tc.tags)
			pcts, err := c.memoryPctShared()
			if err != nil {
				t.Fatal(err)
			}
			if pcts["innodb"] != tc.innodbPct || pcts["columnstore"] != tc.csPct || pcts["duckdb"] != tc.dkPct {
				t.Errorf("shares innodb %d columnstore %d duckdb %d, want %d %d %d", pcts["innodb"], pcts["columnstore"], pcts["duckdb"], tc.innodbPct, tc.csPct, tc.dkPct)
			}
			raw, _ := c.ClusterConfig.GetMemoryPctShared()
			sumRaw, sum := 0, 0
			for k, v := range raw {
				if k != "columnstore" && k != "duckdb" {
					sumRaw += v
				}
			}
			for _, v := range pcts {
				sum += v
			}
			if sum > sumRaw {
				t.Errorf("effective shares sum %d, above the setting's without the analytic shares (%d)", sum, sumRaw)
			}
			if got := c.GetConfigInnoDBBPSize(); got != tc.innodb {
				t.Errorf("innodb %s, want %s", got, tc.innodb)
			}
			if got := c.GetConfigColumnstoreCacheSize(); got != tc.csCache {
				t.Errorf("columnstore cache %s, want %s", got, tc.csCache)
			}
			if got := c.GetConfigColumnstoreUMMemory(); got != tc.csUM {
				t.Errorf("columnstore UM %s, want %s", got, tc.csUM)
			}
			if got := c.GetConfigDuckDBMemoryLimit(); got != tc.dk {
				t.Errorf("duckdb %s, want %s", got, tc.dk)
			}
		})
	}
}

func TestDuckDBMaxThreads(t *testing.T) {
	for cores, want := range map[string]string{"8": "8", "2.5": "2", "": "1", "0": "1", " 4 ": "4"} {
		c := &Configurator{}
		c.ClusterConfig.ProvCores = cores
		if got := c.GetConfigDuckDBMaxThreads(); got != want {
			t.Errorf("cores %q: %s, want %s", cores, got, want)
		}
	}
}

// The sized lines are uncommented only for an engine with a share on the server.
func TestAnalyticEngineLineSwitch(t *testing.T) {
	c := &Configurator{}
	c.ClusterConfig.ProvMem = "16G"
	c.ClusterConfig.ProvMemSharedPct = defaultSharedPct
	c.SetTags(TypeDB, []string{"mcs"})
	if c.GetConfigColumnstoreMemory() != "\n" || c.GetConfigDuckDBMemory() != "" {
		t.Errorf("mcs only: columnstore %q duckdb %q", c.GetConfigColumnstoreMemory(), c.GetConfigDuckDBMemory())
	}
	c.SetTags(TypeDB, []string{"duckdb"})
	if c.GetConfigColumnstoreMemory() != "" || c.GetConfigDuckDBMemory() != "\n" {
		t.Errorf("duckdb only: columnstore %q duckdb %q", c.GetConfigColumnstoreMemory(), c.GetConfigDuckDBMemory())
	}
	// a share of 0 keeps the engine's own sizing
	c.ClusterConfig.ProvMemSharedPct = "innodb:45,duckdb:0"
	if c.GetConfigDuckDBMemory() != "" {
		t.Errorf("duckdb share 0: %q", c.GetConfigDuckDBMemory())
	}
}

// DuckDB's temp directory is bounded by the plan's disk whatever its memory share (F3).
func TestDuckDBMaxTempDirectorySize(t *testing.T) {
	for disk, want := range map[string]string{"500G": "51200", "100G": "10240", "20G": "2048", "5G": "1024", "": "1024", "x": "1024"} {
		c := &Configurator{}
		c.ClusterConfig.ProvDisk = disk
		if got := c.GetConfigDuckDBMaxTempDirectorySize(); got != want {
			t.Errorf("disk %q: %s, want %s", disk, got, want)
		}
	}
	c := &Configurator{}
	c.ClusterConfig.ProvMemSharedPct = "innodb:45,duckdb:0"
	c.SetTags(TypeDB, []string{"duckdb"})
	if c.GetConfigDuckDBDisk() != "\n" {
		t.Errorf("duckdb tag, no memory share: disk switch %q, want a line break", c.GetConfigDuckDBDisk())
	}
	c.SetTags(TypeDB, []string{"mcs"})
	if c.GetConfigDuckDBDisk() != "" {
		t.Errorf("no duckdb tag: disk switch %q", c.GetConfigDuckDBDisk())
	}
}

// The ColumnStore entrypoint lands executable in the init directory, under the name the database
// container runs (no extension: the official entrypoint never runs it as an init script).
func TestWriteColumnstoreEntrypoint(t *testing.T) {
	dir := t.TempDir()
	writeColumnstoreEntrypoint(dir, nil)
	fi, err := os.Stat(filepath.Join(dir, columnstoreEntrypointName))
	if err != nil || fi.Mode().Perm()&0100 == 0 || fi.Size() == 0 {
		t.Fatalf("%v %v", fi, err)
	}
	b, _ := os.ReadFile(filepath.Join(dir, columnstoreEntrypointName))
	if !strings.HasPrefix(string(b), "#!/bin/bash") || !strings.Contains(string(b), "install_from_bundle") {
		t.Fatal("not the ColumnStore entrypoint")
	}
}

// ColumnStore's threads follow the server's cores (prov-db-cpu-cores), not the host's it sees in a
// container; the file is written beside the entrypoint, and removed when the switch is off.
func TestColumnstoreThreads(t *testing.T) {
	c := &Configurator{}
	c.ClusterConfig.ProvCores = "16"
	// off by default: ColumnStore keeps its own sizing (capped, it ran slower on a test child)
	if got := c.ColumnstoreThreadSettings(); got != nil {
		t.Fatalf("switch off by default: %v", got)
	}
	c.ClusterConfig.ProvDbColumnstoreThreads = true
	want := "DBBC NumThreads 16,RowAggregation RowAggrThreads 16,RowAggregation RowAggrBuckets 64"
	if got := strings.Join(c.ColumnstoreThreadSettings(), ","); got != want {
		t.Fatalf("%s", got)
	}
	dir := t.TempDir()
	c.writeColumnstoreThreads(dir)
	b, err := os.ReadFile(filepath.Join(dir, columnstoreThreadsName))
	if err != nil || !strings.Contains(string(b), "RowAggregation RowAggrThreads 16\n") {
		t.Fatalf("%q %v", b, err)
	}
	c.ClusterConfig.ProvDbColumnstoreThreads = false
	c.writeColumnstoreThreads(dir)
	if _, err := os.Stat(filepath.Join(dir, columnstoreThreadsName)); !os.IsNotExist(err) {
		t.Fatalf("switch off: the file stays (%v)", err)
	}
	c.ClusterConfig.ProvCores = "0.5"
	c.ClusterConfig.ProvDbColumnstoreThreads = true
	if got := c.ColumnstoreThreadSettings()[0]; got != "DBBC NumThreads 1" {
		t.Fatalf("under one core: %s", got)
	}
}

// aria_pagecache_segments: one per core, at most 64, never under 128 MB of cache each, 1 at the least.
func TestAriaCacheSegments(t *testing.T) {
	for _, c := range []struct {
		mb    int64
		cores string
		want  int64
	}{{4096, "16", 16}, {14336, "16", 16}, {1024, "16", 8}, {4096, "128", 32}, {65536, "128", 64}, {64, "16", 1}, {4096, "", 1}, {4096, "0.5", 1}} {
		if got := ariaCacheSegments(c.mb, c.cores); got != c.want {
			t.Fatalf("%d MB %s cores: %d, want %d", c.mb, c.cores, got, c.want)
		}
	}
}

// ColumnStore's two memories in MB (prov-db-columnstore-block-cache-mb, prov-db-columnstore-um-mem-mb):
// each replaces its part of the share, the other part keeps the share's; without the mcs tag nothing.
// The bench profile of a 16 GB server: block cache 10 GB, join memory 4 GB, whatever the share.
func TestColumnstoreMemoryMB(t *testing.T) {
	for _, tc := range []struct {
		name, shares    string
		tags            []string
		cacheMB, umMB   int
		cache, um, line string
		explicit        bool
	}{
		{"share only", defaultSharedPct, []string{"mcs"}, 0, 0, "1024", "2048", "\n", false},
		{"both set", defaultSharedPct, []string{"mcs"}, 10240, 4096, "10240", "4096", "\n", true},
		{"block cache set", defaultSharedPct, []string{"mcs"}, 10240, 0, "10240", "2048", "\n", true},
		{"both set, no share", "threads:10,innodb:45,fscache:20", []string{"mcs"}, 10240, 4096, "10240", "4096", "\n", true},
		{"join memory set, no share", "threads:10,innodb:45,fscache:20", []string{"mcs"}, 0, 4096, "0", "4096", "\n", true},
		{"no mcs tag", defaultSharedPct, []string{"innodb"}, 10240, 4096, "0", "0", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := &Configurator{}
			c.ClusterConfig.ProvMem = "16G"
			c.ClusterConfig.ProvMemSharedPct = tc.shares
			c.ClusterConfig.ProvDbColumnstoreBlockCacheMb = tc.cacheMB
			c.ClusterConfig.ProvDbColumnstoreUmMemMb = tc.umMB
			c.SetTags(TypeDB, tc.tags)
			if got := c.GetConfigColumnstoreCacheSize(); got != tc.cache {
				t.Errorf("block cache %s, want %s", got, tc.cache)
			}
			if got := c.GetConfigColumnstoreUMMemory(); got != tc.um {
				t.Errorf("join memory %s, want %s", got, tc.um)
			}
			if got := c.GetConfigColumnstoreMemory(); got != tc.line {
				t.Errorf("line switch %q, want %q", got, tc.line)
			}
			if _, _, explicit := c.ColumnstoreMemoryMB(); explicit != tc.explicit {
				t.Errorf("explicit %v, want %v", explicit, tc.explicit)
			}
		})
	}
}

// ColumnStore's disk aggregation and join: each switch its line, the temporary files on the
// ColumnStore volume (not the container's /tmp tmpfs) with either; nothing with both off.
func TestColumnstoreDiskSettings(t *testing.T) {
	c := &Configurator{}
	if got := c.ColumnstoreDiskSettings(); got != nil {
		t.Fatalf("both off: %v", got)
	}
	c.ClusterConfig.ProvDbColumnstoreDiskAggregation = true
	c.ClusterConfig.ProvDbColumnstoreDiskJoin = true
	want := "RowAggregation AllowDiskBasedAggregation Y,HashJoin AllowDiskBasedJoin Y,SystemConfig SystemTempFileDir /var/lib/columnstore/tmp"
	if got := strings.Join(c.ColumnstoreDiskSettings(), ","); got != want {
		t.Fatalf("%s", got)
	}
	c.ClusterConfig.ProvDbColumnstoreDiskAggregation = false
	if got := strings.Join(c.ColumnstoreDiskSettings(), ","); got != "HashJoin AllowDiskBasedJoin Y,SystemConfig SystemTempFileDir /var/lib/columnstore/tmp" {
		t.Fatalf("join only: %s", got)
	}
	// written beside the entrypoint with the threads off
	dir := t.TempDir()
	c.writeColumnstoreThreads(dir)
	b, err := os.ReadFile(filepath.Join(dir, columnstoreThreadsName))
	if err != nil || !strings.Contains(string(b), "HashJoin AllowDiskBasedJoin Y\n") || strings.Contains(string(b), "NumThreads") {
		t.Fatalf("%q %v", b, err)
	}
}
