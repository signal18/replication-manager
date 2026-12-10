package configurator

import (
	"testing"
)

func newConfiguratorWithMem(mem string) *Configurator {
	c := &Configurator{}
	c.ClusterConfig.ProvMem = mem
	c.ClusterConfig.ProvMemSharedPct = "threads:10,innodb:45,myisam:4,aria:8,rocksdb:1,tokudb:0,s3:1,archive:1,querycache:0,tidesdb:1,pfs:4,fscache:20"
	c.ClusterConfig.ProvMemThreadedPct = "tmp:70,join:20,sort:10"
	return c
}

func TestGetUsableMemoryMB(t *testing.T) {
	tests := []struct {
		name    string
		mem     string
		want    int64
		wantErr bool
	}{
		// usable == total memory now; the FS-cache reserve is not subtracted here
		// (it is held out by the shares summing below 100).
		{"4G", "4G", 4096, false},
		{"4g lowercase", "4g", 4096, false},
		{"4096M same as 4G", "4096M", 4096, false},
		{"4096m lowercase", "4096m", 4096, false},
		{"4096 bare number", "4096", 4096, false},
		{"8G", "8G", 8192, false},
		{"256M", "256M", 256, false},
		{"256 bare", "256", 256, false},
		{"empty required", "", 0, true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := newConfiguratorWithMem(tt.mem)
			got, err := c.getUsableMemoryMB()
			if (err != nil) != tt.wantErr {
				t.Fatalf("getUsableMemoryMB(%q) error = %v, wantErr %v", tt.mem, err, tt.wantErr)
			}
			if !tt.wantErr && got != tt.want {
				t.Errorf("getUsableMemoryMB(%q) = %d, want %d", tt.mem, got, tt.want)
			}
		})
	}
}

func TestGetConfigInnoDBBPSize(t *testing.T) {
	// innodb share is 45% of total memory (usable = total), rounded down to a power of two
	tests := []struct {
		name string
		mem  string
		want string
	}{
		{"4G default", "4G", "1792"}, // 4096*45/100=1843 -> 128 MB multiple 1792 (#1950)
		{"4g lowercase", "4g", "1792"},
		{"4096M", "4096M", "1792"},
		{"4096m lowercase", "4096m", "1792"},
		{"4096 bare", "4096", "1792"},
		{"8G", "8G", "3584"},                 // 8192*45/100=3686 -> 3584
		{"16G, a 4 DBU plan", "16G", "7296"}, // 16384*45/100=7372 -> 7296 (a power of two gave 4096)
		{"128G", "128G", "58880"},            // 131072*45/100=58982 -> 58880
		{"256M floored", "256M", "128"},      // 256*45/100=115 -> floor 128
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := newConfiguratorWithMem(tt.mem)
			got := c.GetConfigInnoDBBPSize()
			if got != tt.want {
				t.Errorf("GetConfigInnoDBBPSize(%q) = %q, want %q", tt.mem, got, tt.want)
			}
		})
	}
}

// TestGetConfigQueryCacheSizeDisabled guards the deliberate exception: an engine
// with a 0% share (query cache is off by default) must stay 0 and NOT be floored
// to 128M — flooring it would silently enable a feature that is meant to be off.
func TestGetConfigQueryCacheSizeDisabled(t *testing.T) {
	c := newConfiguratorWithMem("8G") // plenty of usable memory
	if got := c.GetConfigQueryCacheSize(); got != "0" {
		t.Errorf("GetConfigQueryCacheSize(disabled 0%%) = %q, want %q", got, "0")
	}
}

func TestGetConfigMyISAMKeyBufferSize(t *testing.T) {
	// myisam share is 4% of total memory, pow2
	tests := []struct {
		name string
		mem  string
		want string
	}{
		{"4G", "4G", "128"}, // pow2(4096*4/100=163)=128
		{"4096m", "4096m", "128"},
		{"8G", "8G", "256"}, // pow2(8192*4/100=327)=256
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := newConfiguratorWithMem(tt.mem)
			got := c.GetConfigMyISAMKeyBufferSize()
			if got != tt.want {
				t.Errorf("GetConfigMyISAMKeyBufferSize(%q) = %q, want %q", tt.mem, got, tt.want)
			}
		})
	}
}

func TestGetConfigMaxSessionMemUsedMB(t *testing.T) {
	// per-session ceiling = "threads" share (10%) of usable memory, pow2, floor 64
	tests := []struct {
		name string
		mem  string
		want int64
	}{
		{"4G", "4G", 256},            // pow2(4096*10/100=409)=256
		{"8G", "8G", 512},            // pow2(8192*10/100=819)=512
		{"768M floored", "768M", 64}, // pow2(76)=64
		{"256M floored", "256M", 64}, // pow2(25)=16 -> floor 64
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := newConfiguratorWithMem(tt.mem)
			if got := c.GetConfigMaxSessionMemUsedMB(); got != tt.want {
				t.Errorf("GetConfigMaxSessionMemUsedMB(%q) = %d, want %d", tt.mem, got, tt.want)
			}
		})
	}
}

// TestGetConfigMaxSessionMemUsedDisabled guards the off-switch: a "threads" share
// of 0 disables the per-session cap (0 -> template emits MariaDB's unlimited
// default), so the feature can be turned off via prov-db-memory-shared-pct.
func TestGetConfigMaxSessionMemUsedDisabled(t *testing.T) {
	c := newConfiguratorWithMem("8G")
	c.ClusterConfig.ProvMemSharedPct = "threads:0,innodb:45,myisam:4,aria:8,pfs:4,fscache:20"
	if got := c.GetConfigMaxSessionMemUsedMB(); got != 0 {
		t.Errorf("GetConfigMaxSessionMemUsedMB(threads:0) = %d, want 0 (disabled)", got)
	}
}

func TestGetConfigAriaCacheSize(t *testing.T) {
	// the aria share (8% here, pow2), never below the floor of the internal temporary tables:
	// max(2 x tmp_table_size, 1 GB) within 25% of the memory
	tests := []struct {
		name   string
		mem    string
		shares string
		want   string
	}{
		{"4G floor", "4G", "", "1024"},   // share 256, tmp 256: floor 1 GB, the cap 1024
		{"1G capped", "1G", "", "256"},   // share 64 -> 128, floor 1 GB capped at 25% = 256
		{"16G floor", "16G", "", "2048"}, // share 1024, tmp 1024: floor 2 x tmp = 2048
		{"64G floor", "64G", "", "8192"}, // share 4096, tmp 4096: floor 8192
		{"16G aria 1%", "16G", "threads:10,innodb:45,aria:1,fscache:20", "2048"},
		{"16G aria 0", "16G", "threads:10,innodb:45,aria:0,fscache:20", "2048"},    // the temporary tables are there without Aria tables
		{"16G aria 25%", "16G", "threads:10,innodb:45,aria:25,fscache:20", "4096"}, // the share over the floor: kept
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := newConfiguratorWithMem(tt.mem)
			if tt.shares != "" {
				c.ClusterConfig.ProvMemSharedPct = tt.shares
			}
			got := c.GetConfigAriaCacheSize()
			if got != tt.want {
				t.Errorf("GetConfigAriaCacheSize(%q) = %q, want %q", tt.mem, got, tt.want)
			}
		})
	}
}

func TestAriaFloorMB(t *testing.T) {
	for _, tc := range []struct{ usable, tmp, want int64 }{
		{16384, 16, 1024},   // 1 GB at least
		{16384, 1024, 2048}, // 2 x tmp_table_size
		{16384, 4096, 4096}, // capped at 25%
		{12000, 4096, 2048}, // the cap a power of two
		{256, 16, 128},      // never under the engine floor
	} {
		if got := ariaFloorMB(tc.usable, tc.tmp); got != tc.want {
			t.Errorf("ariaFloorMB(%d, %d) = %d, want %d", tc.usable, tc.tmp, got, tc.want)
		}
	}
}

// TestThreadedBuffers locks the %-driven per-thread buffers (#1765): sized from
// the "threads" share (10%) of usable memory, split by prov-db-memory-threaded-pct
// (tmp:70, join:20), rounded down to a power of two.
func TestThreadedBuffers(t *testing.T) {
	tests := []struct {
		name                      string
		mem                       string
		tmp, join, joinSpace, mrr string
	}{
		// 768M: threadBudget=76 -> tmp=pow2(53)=32, join=pow2(15)=8, space=8*8=64, mrr=8
		{"768M", "768M", "32", "8", "64", "8"},
		// 4G: threadBudget=409 -> tmp=pow2(286)=256, join=pow2(81)=64, space=64*8=512, mrr=64
		{"4G", "4G", "256", "64", "512", "64"},
		// 64G: join=pow2(1310)=1024, space=1024*8=8192 -> capped at 1024
		{"64G cap", "64G", "4096", "1024", "1024", "1024"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := newConfiguratorWithMem(tt.mem)
			if got := c.GetConfigTmpTableSize(); got != tt.tmp {
				t.Errorf("GetConfigTmpTableSize(%q) = %q, want %q", tt.mem, got, tt.tmp)
			}
			if got := c.GetConfigJoinBufferSize(); got != tt.join {
				t.Errorf("GetConfigJoinBufferSize(%q) = %q, want %q", tt.mem, got, tt.join)
			}
			if got := c.GetConfigJoinBufferSpaceLimit(); got != tt.joinSpace {
				t.Errorf("GetConfigJoinBufferSpaceLimit(%q) = %q, want %q", tt.mem, got, tt.joinSpace)
			}
			if got := c.GetConfigMRRBufferSize(); got != tt.mrr {
				t.Errorf("GetConfigMRRBufferSize(%q) = %q, want %q", tt.mem, got, tt.mrr)
			}
		})
	}
}

// innodbBufferPoolMB directly: disabled engine, floor, and values around a 128 MB multiple (#1950).
func TestInnodbBufferPoolMB(t *testing.T) {
	for _, tt := range []struct {
		usable, pct, want int64
	}{
		{16384, 0, 0},     // disabled engine stays off
		{256, 45, 128},    // 115 -> under the floor -> 128
		{2843, 10, 256},   // 284 -> 256
		{100000, 1, 896},  // 1000 -> 896
		{1279, 100, 1152}, // just below a multiple
		{1280, 100, 1280}, // exactly a multiple
		{1281, 100, 1280}, // just above
	} {
		if got := innodbBufferPoolMB(tt.usable, tt.pct); got != tt.want {
			t.Errorf("innodbBufferPoolMB(%d, %d) = %d, want %d", tt.usable, tt.pct, got, tt.want)
		}
	}
}
