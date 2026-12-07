// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017 Signal 18 Cloud SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/state"
)

func TestLoadPreservedVarsFromCNF(t *testing.T) {
	tests := []struct {
		name               string
		content            string
		expectedVars       map[string]string
		expectedExclusions map[string]map[string]bool
		description        string
	}{
		{
			name: "Basic variables without exclusions",
			content: `[mysqld]
max_connections = 500
innodb_buffer_pool_size = 2G`,
			expectedVars: map[string]string{
				"MAX_CONNECTIONS":         "500",
				"INNODB_BUFFER_POOL_SIZE": "2G",
			},
			expectedExclusions: map[string]map[string]bool{},
			description:        "Should parse basic variables",
		},
		{
			name: "Variables with single server exclusion",
			content: `[mysqld]
max_connections = 500
max_connections.exclude = db1234567890`,
			expectedVars: map[string]string{
				"MAX_CONNECTIONS": "500",
			},
			expectedExclusions: map[string]map[string]bool{
				"MAX_CONNECTIONS": {
					"db1234567890": true,
				},
			},
			description: "Should parse single exclusion",
		},
		{
			name: "Variables with multiple server exclusions",
			content: `[mysqld]
max_connections = 1000
max_connections.exclude = db1234567890,db9876543210,db5555555555`,
			expectedVars: map[string]string{
				"MAX_CONNECTIONS": "1000",
			},
			expectedExclusions: map[string]map[string]bool{
				"MAX_CONNECTIONS": {
					"db1234567890": true,
					"db9876543210": true,
					"db5555555555": true,
				},
			},
			description: "Should parse multiple exclusions",
		},
		{
			name: "Multiple variables with mixed exclusions",
			content: `[mysqld]
max_connections = 500
max_connections.exclude = db1111111111

innodb_buffer_pool_size = 2G
innodb_buffer_pool_size.exclude = db2222222222,db3333333333

read_only = 0`,
			expectedVars: map[string]string{
				"MAX_CONNECTIONS":         "500",
				"INNODB_BUFFER_POOL_SIZE": "2G",
				"READ_ONLY":               "0",
			},
			expectedExclusions: map[string]map[string]bool{
				"MAX_CONNECTIONS": {
					"db1111111111": true,
				},
				"INNODB_BUFFER_POOL_SIZE": {
					"db2222222222": true,
					"db3333333333": true,
				},
			},
			description: "Should parse multiple variables with different exclusions",
		},
		{
			name: "Empty value preservation",
			content: `[mysqld]
datadir = 
max_connections = 500`,
			expectedVars: map[string]string{
				"DATADIR":         "",
				"MAX_CONNECTIONS": "500",
			},
			expectedExclusions: map[string]map[string]bool{},
			description:        "Should preserve empty values",
		},
		{
			name: "Variable names with dashes",
			content: `[mysqld]
max-connections = 500
innodb-buffer-pool-size = 2G`,
			expectedVars: map[string]string{
				"MAX_CONNECTIONS":         "500",
				"INNODB_BUFFER_POOL_SIZE": "2G",
			},
			expectedExclusions: map[string]map[string]bool{},
			description:        "Should normalize dashes to underscores",
		},
		{
			name: "Comments and empty lines",
			content: `# This is a comment
[mysqld]
# Another comment
max_connections = 500

# Empty line above
innodb_buffer_pool_size = 2G`,
			expectedVars: map[string]string{
				"MAX_CONNECTIONS":         "500",
				"INNODB_BUFFER_POOL_SIZE": "2G",
			},
			expectedExclusions: map[string]map[string]bool{},
			description:        "Should ignore comments and empty lines",
		},
		{
			name: "Exclusions with spaces in comma-separated list",
			content: `[mysqld]
max_connections = 500
max_connections.exclude = db1111111111, db2222222222 , db3333333333`,
			expectedVars: map[string]string{
				"MAX_CONNECTIONS": "500",
			},
			expectedExclusions: map[string]map[string]bool{
				"MAX_CONNECTIONS": {
					"db1111111111": true,
					"db2222222222": true,
					"db3333333333": true,
				},
			},
			description: "Should handle spaces in exclusion lists",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			vars, exclusions := loadPreservedVarsFromCNF(tt.content)

			// Check variables
			if len(vars) != len(tt.expectedVars) {
				t.Errorf("%s: Expected %d variables, got %d", tt.description, len(tt.expectedVars), len(vars))
			}

			for key, expectedValue := range tt.expectedVars {
				if value, ok := vars[key]; !ok {
					t.Errorf("%s: Variable %s not found", tt.description, key)
				} else if value != expectedValue {
					t.Errorf("%s: Variable %s = %s, expected %s", tt.description, key, value, expectedValue)
				}
			}

			// Check exclusions
			if len(exclusions) != len(tt.expectedExclusions) {
				t.Errorf("%s: Expected %d exclusion entries, got %d", tt.description, len(tt.expectedExclusions), len(exclusions))
			}

			for varName, expectedServers := range tt.expectedExclusions {
				if servers, ok := exclusions[varName]; !ok {
					t.Errorf("%s: Exclusion for variable %s not found", tt.description, varName)
				} else {
					if len(servers) != len(expectedServers) {
						t.Errorf("%s: Variable %s: Expected %d excluded servers, got %d", tt.description, varName, len(expectedServers), len(servers))
					}
					for serverID := range expectedServers {
						if !servers[serverID] {
							t.Errorf("%s: Variable %s: Server %s not in exclusion list", tt.description, varName, serverID)
						}
					}
				}
			}
		})
	}
}

func TestIsServerExcludedFromPreservedVar(t *testing.T) {
	// Create a mock cluster with exclusions
	cluster := &Cluster{
		preservedVars: map[string]string{
			"MAX_CONNECTIONS": "500",
			"READ_ONLY":       "0",
		},
		preservedVarsExcludeServers: map[string]map[string]bool{
			"MAX_CONNECTIONS": {
				"db1234567890": true,
				"db9876543210": true,
			},
			"READ_ONLY": {
				"db5555555555": true,
			},
		},
	}

	tests := []struct {
		varName     string
		serverID    string
		expected    bool
		description string
	}{
		{
			varName:     "MAX_CONNECTIONS",
			serverID:    "db1234567890",
			expected:    true,
			description: "Should be excluded",
		},
		{
			varName:     "MAX_CONNECTIONS",
			serverID:    "db9876543210",
			expected:    true,
			description: "Should be excluded",
		},
		{
			varName:     "MAX_CONNECTIONS",
			serverID:    "db1111111111",
			expected:    false,
			description: "Should not be excluded",
		},
		{
			varName:     "READ_ONLY",
			serverID:    "db5555555555",
			expected:    true,
			description: "Should be excluded",
		},
		{
			varName:     "READ_ONLY",
			serverID:    "db1234567890",
			expected:    false,
			description: "Should not be excluded (different variable)",
		},
		{
			varName:     "INNODB_BUFFER_POOL_SIZE",
			serverID:    "db1234567890",
			expected:    false,
			description: "Should not be excluded (no exclusions defined)",
		},
	}

	for _, tt := range tests {
		t.Run(tt.description, func(t *testing.T) {
			result := cluster.IsServerExcludedFromPreservedVar(tt.varName, tt.serverID)
			if result != tt.expected {
				t.Errorf("%s: Expected %v, got %v for variable %s and server %s",
					tt.description, tt.expected, result, tt.varName, tt.serverID)
			}
		})
	}
}

func TestGetPreservedVarsPath(t *testing.T) {
	cluster := &Cluster{
		Conf: &config.Config{
			WorkingDir: "/tmp/test",
		},
		Name: "test_cluster",
	}

	expected := "/tmp/test/test_cluster/preserved_variables.cnf"
	result := cluster.GetPreservedVarsPath()

	if result != expected {
		t.Errorf("Expected path %s, got %s", expected, result)
	}
}

func TestPreservedVarsFileOperations(t *testing.T) {
	// Create temporary directory
	tempDir := t.TempDir()

	cluster := &Cluster{
		Conf: &config.Config{
			WorkingDir: tempDir,
			Verbose:    false,
		},
		Name: "test_cluster",
		preservedVars: map[string]string{
			"MAX_CONNECTIONS":         "500",
			"INNODB_BUFFER_POOL_SIZE": "2G",
		},
		preservedVarsExcludeServers: map[string]map[string]bool{
			"MAX_CONNECTIONS": {
				"db1234567890": true,
				"db9876543210": true,
			},
		},
		preservedVarsLoaded: true,
	}

	// Create cluster directory
	clusterDir := filepath.Join(tempDir, "test_cluster")
	err := os.MkdirAll(clusterDir, 0755)
	if err != nil {
		t.Fatalf("Failed to create cluster directory: %v", err)
	}

	// Test SavePreservedVars
	err = cluster.SavePreservedVars()
	if err != nil {
		t.Errorf("SavePreservedVars failed: %v", err)
	}

	// Check if file was created
	filePath := cluster.GetPreservedVarsPath()
	if _, err := os.Stat(filePath); os.IsNotExist(err) {
		t.Errorf("Preserved variables file was not created at %s", filePath)
	}

	// Test GetPreservedVarsCnfContent
	content, err := cluster.GetPreservedVarsCnfContent()
	if err != nil {
		t.Errorf("GetPreservedVarsCnfContent failed: %v", err)
	}

	// Verify content
	if !strings.Contains(content, "max-connections = 500") {
		t.Errorf("Content does not contain expected variable")
	}
	if !strings.Contains(content, "max-connections.exclude = db1234567890,db9876543210") {
		t.Errorf("Content does not contain expected exclusions")
	}
	if !strings.Contains(content, "innodb-buffer-pool-size = 2G") {
		t.Errorf("Content does not contain expected variable")
	}

	// Test ReloadPreservedVars
	err = cluster.ReloadPreservedVars()
	if err != nil {
		t.Errorf("ReloadPreservedVars failed: %v", err)
	}

	// Verify reloaded data
	if cluster.preservedVars["MAX_CONNECTIONS"] != "500" {
		t.Errorf("Variable not reloaded correctly")
	}
	if !cluster.preservedVarsExcludeServers["MAX_CONNECTIONS"]["db1234567890"] {
		t.Errorf("Exclusions not reloaded correctly")
	}
}

func TestAddRemovePreservedVarExclusion(t *testing.T) {
	cluster := &Cluster{
		Conf: &config.Config{
			Verbose: false,
		},
		preservedVars:               make(map[string]string),
		preservedVarsExcludeServers: make(map[string]map[string]bool),
		preservedVarsLoaded:         true,
	}

	// Test adding exclusion for non-existent variable
	err := cluster.AddPreservedVarExclusion("MAX_CONNECTIONS", "db1234567890")
	if err != nil {
		t.Errorf("AddPreservedVarExclusion failed: %v", err)
	}

	// Verify exclusion was added
	if !cluster.IsServerExcludedFromPreservedVar("MAX_CONNECTIONS", "db1234567890") {
		t.Errorf("Exclusion was not added correctly")
	}

	// Add another exclusion for the same variable
	err = cluster.AddPreservedVarExclusion("MAX_CONNECTIONS", "db9876543210")
	if err != nil {
		t.Errorf("AddPreservedVarExclusion failed: %v", err)
	}

	// Verify both exclusions exist
	if len(cluster.preservedVarsExcludeServers["MAX_CONNECTIONS"]) != 2 {
		t.Errorf("Expected 2 exclusions, got %d", len(cluster.preservedVarsExcludeServers["MAX_CONNECTIONS"]))
	}

	// Test removing exclusion
	err = cluster.RemovePreservedVarExclusion("MAX_CONNECTIONS", "db1234567890")
	if err != nil {
		t.Errorf("RemovePreservedVarExclusion failed: %v", err)
	}

	// Verify exclusion was removed
	if cluster.IsServerExcludedFromPreservedVar("MAX_CONNECTIONS", "db1234567890") {
		t.Errorf("Exclusion was not removed correctly")
	}

	// Verify other exclusion still exists
	if !cluster.IsServerExcludedFromPreservedVar("MAX_CONNECTIONS", "db9876543210") {
		t.Errorf("Other exclusion should still exist")
	}

	// Remove last exclusion
	err = cluster.RemovePreservedVarExclusion("MAX_CONNECTIONS", "db9876543210")
	if err != nil {
		t.Errorf("RemovePreservedVarExclusion failed: %v", err)
	}

	// Verify map is cleaned up
	if _, exists := cluster.preservedVarsExcludeServers["MAX_CONNECTIONS"]; exists {
		if len(cluster.preservedVarsExcludeServers["MAX_CONNECTIONS"]) > 0 {
			t.Errorf("Exclusion map should be empty")
		}
	}
}

// The cluster's preserved variables reach every server when the file is saved, a variable the
// server already knows included (only a server-specific preserved value wins): the cluster file's
// tmpdir never reached a test child before (04/12), as tmpdir was known from its config. A value
// taken out of the file is released.
func TestClusterPreservedVarsReachServers(t *testing.T) {
	tempDir := t.TempDir()
	cl := &Cluster{Conf: &config.Config{WorkingDir: tempDir}, Name: "c1"}
	if err := os.MkdirAll(filepath.Join(tempDir, "c1"), 0755); err != nil {
		t.Fatal(err)
	}
	s := &ServerMonitor{URL: "db1:3306", Id: "db1", ClusterGroup: cl, Datadir: t.TempDir(), VariablesMap: config.NewVariablesMap()}
	known := config.NewVariableState("tmpdir")
	known.SetConfigValue("/tmp")
	known.SetDeployedValue("/tmp")
	s.VariablesMap.Set("tmpdir", known)
	cl.Servers = []*ServerMonitor{s}
	if err := cl.WritePreservedVarsCnfContent("[mysqld]\ntmpdir = ./.system/tmp\n"); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(s.Datadir, "01_preserved.cnf"))
	if err != nil || !strings.Contains(string(b), "tmpdir=./.system/tmp") {
		t.Fatalf("%v\n%s", err, b)
	}
	// a second pass (the monitor reads the preserved variables again) keeps it the cluster's
	if err := s.ReadPreservedVariables(); err != nil {
		t.Fatal(err)
	}
	if v, ok := s.VariablesMap.CheckAndGet("tmpdir"); !ok || v.PreservedSource != "cluster-level" {
		t.Fatalf("%+v", v)
	}
	if err := cl.WritePreservedVarsCnfContent("[mysqld]\n"); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(s.Datadir, "01_preserved.cnf")); strings.Contains(string(b), "tmpdir") {
		t.Fatalf("a value taken out of the cluster file must be released:\n%s", b)
	}
}

// A cluster preserved value wins over the value a server agreed or accepted (03_agreed.cnf): it is
// written to 01_preserved.cnf, never left to the agreed one (rocksdb_block_cache_size agreed at the
// configurator's 128M beat the cluster's 10G on a test child, 05/12 and 07/12), a LOOSE_ name
// included; a server-specific preserve still wins; a variable the database does not know is not
// applied and WARN0381 says which server value holds it.
func TestClusterPreservedBeatsAgreed(t *testing.T) {
	tempDir := t.TempDir()
	cl := &Cluster{Conf: &config.Config{WorkingDir: tempDir}, Name: "c1", ConfigStateMachine: new(state.StateMachine),
		preservedVars: map[string]string{"ROCKSDB_BLOCK_CACHE_SIZE": "10G", "LOOSE_DUCKDB_MAX_THREADS": "8", "MAX_CONNECTIONS": "500", "SPIDER_QUICK_MODE": "1"},
		preservedVarsLoaded: true}
	cl.ConfigStateMachine.Init()
	s := &ServerMonitor{URL: "db1:3306", Id: "db1", ClusterGroup: cl, Datadir: t.TempDir(), VariablesMap: config.NewVariablesMap()}
	agreed := func(name, value string) {
		v := config.NewVariableState(name)
		v.SetConfigValue(value)
		v.SetDeployedValue("1")
		v.SetRuntimeValue("1")
		v.SetPreservedValue(value) // accepted: Preserved == Config, written to 03_agreed.cnf
		s.VariablesMap.Set(name, v)
	}
	agreed("rocksdb_block_cache_size", "128M")
	agreed("duckdb_max_threads", "16")
	own := config.NewVariableState("max_connections")
	own.SetConfigValue("200")
	own.SetRuntimeValue("200")
	own.SetPreservedValue("300")
	own.PreservedSource = "server-specific"
	s.VariablesMap.Set("max_connections", own)
	unknown := config.NewVariableState("spider_quick_mode")
	unknown.SetConfigValue("3")
	unknown.SetPreservedValue("3")
	unknown.PreservedSource = "unknown-variable"
	s.VariablesMap.Set("spider_quick_mode", unknown)
	// marked unknown by the config check, but the running server reports it (its plugin loaded)
	s3 := config.NewVariableState("s3_pagecache_buffer_size")
	s3.SetConfigValue("128M")
	s3.SetRuntimeValue("134217728")
	s3.SetPreservedValue("128M")
	s3.PreservedSource = "unknown-variable"
	s.VariablesMap.Set("s3_pagecache_buffer_size", s3)
	cl.preservedVars["S3_PAGECACHE_BUFFER_SIZE"] = "10737418240"
	cl.Servers = []*ServerMonitor{s}

	if err := s.WritePreservedVariables(); err != nil {
		t.Fatal(err)
	}
	pres, _ := os.ReadFile(filepath.Join(s.Datadir, "01_preserved.cnf"))
	agr, _ := os.ReadFile(filepath.Join(s.Datadir, "03_agreed.cnf"))
	for _, want := range []string{"# preserved:cluster-level\nrocksdb_block_cache_size=10G", "# preserved:cluster-level\nduckdb_max_threads=8", "# preserved:server-specific\nmax_connections=300"} {
		if !strings.Contains(string(pres), want) {
			t.Fatalf("01_preserved.cnf misses %q:\n%s", want, pres)
		}
	}
	// truly unknown: applied with loose_ (a server that does not know it starts); reported: bare
	if !strings.Contains(string(pres), "# preserved:cluster-level\nloose_spider_quick_mode=1") || !strings.Contains(string(pres), "# preserved:cluster-level\ns3_pagecache_buffer_size=10737418240") {
		t.Fatalf("01_preserved.cnf:\n%s", pres)
	}
	if strings.Contains(string(agr), "rocksdb_block_cache_size") || strings.Contains(string(agr), "duckdb_max_threads") {
		t.Fatalf("agreed:\n%s\npreserved:\n%s", agr, pres)
	}
	if !cl.ConfigStateMachine.CurState.Search(state.BuildStateKey("WARN0381", s.URL)) {
		t.Fatal("WARN0381 not raised for the variable the server does not report")
	}
	// read again (a restart): still the cluster's
	if err := s.ReadPreservedVariables(); err != nil {
		t.Fatal(err)
	}
	if v, ok := s.VariablesMap.CheckAndGet("rocksdb_block_cache_size"); !ok || v.PreservedSource != "cluster-level" || v.Preserved.String() != "10G" {
		t.Fatalf("%+v", v)
	}
}

// A variable the server does not report (performance_schema off: performance_schema_max_digest_text_length)
// is written with loose_ in either file, whatever its source: its bare name stopped mariadbd at its
// start ("unknown variable", a test child 07/12). An agreed value read back is not promoted to a
// preserve.
func TestPreservedUnknownToServerKeepsLoose(t *testing.T) {
	cl := &Cluster{Conf: &config.Config{WorkingDir: t.TempDir()}, Name: "c1", ConfigStateMachine: new(state.StateMachine), preservedVars: map[string]string{}, preservedVarsLoaded: true}
	cl.ConfigStateMachine.Init()
	s := &ServerMonitor{URL: "db1:3306", Id: "db1", ClusterGroup: cl, Datadir: t.TempDir(), VariablesMap: config.NewVariablesMap()}
	cl.Servers = []*ServerMonitor{s}
	if err := os.WriteFile(filepath.Join(s.Datadir, "03_agreed.cnf"), []byte("[mysqld]\n# agreed:accepted\nloose_performance_schema_max_digest_text_length=4096\n"), 0644); err != nil {
		t.Fatal(err)
	}
	v := config.NewVariableState("performance_schema_max_digest_text_length")
	v.SetConfigValue("4096")
	s.VariablesMap.Set("performance_schema_max_digest_text_length", v)
	known := config.NewVariableState("max_connections")
	known.SetConfigValue("200")
	known.SetRuntimeValue("200")
	known.SetPreservedValue("300")
	known.PreservedSource = "server-specific"
	s.VariablesMap.Set("max_connections", known)
	for i := 0; i < 3; i++ { // reads and writes again, as the monitor does
		if err := s.ReadPreservedVariables(); err != nil {
			t.Fatal(err)
		}
		if err := s.WritePreservedVariables(); err != nil {
			t.Fatal(err)
		}
	}
	pres, _ := os.ReadFile(filepath.Join(s.Datadir, "01_preserved.cnf"))
	agr, _ := os.ReadFile(filepath.Join(s.Datadir, "03_agreed.cnf"))
	for _, b := range [][]byte{pres, agr} {
		for _, line := range strings.Split(string(b), "\n") {
			if strings.HasPrefix(line, "performance_schema_max_digest_text_length") {
				t.Fatalf("a bare unknown variable written:\n%s\n--\n%s", pres, agr)
			}
		}
	}
	if strings.Contains(string(pres), "performance_schema_max_digest_text_length") {
		t.Fatalf("an agreed value promoted to a preserve:\n%s", pres)
	}
	if !strings.Contains(string(agr), "loose_performance_schema_max_digest_text_length=4096") || !strings.Contains(string(pres), "max_connections=300") {
		t.Fatalf("preserved:\n%s\nagreed:\n%s", pres, agr)
	}
}

// A value held in memory from 03_agreed.cnf is no server-specific preserve when the preserved
// variables are read again: the cluster value still wins (an agreed s3_pagecache_buffer_size of
// 128M kept the cluster's 10G out of 01_preserved.cnf on a test child, 07/12).
func TestAgreedInMemoryNotServerSpecific(t *testing.T) {
	cl := &Cluster{Conf: &config.Config{WorkingDir: t.TempDir()}, Name: "c1", ConfigStateMachine: new(state.StateMachine),
		preservedVars: map[string]string{"S3_PAGECACHE_BUFFER_SIZE": "10737418240"}, preservedVarsLoaded: true}
	cl.ConfigStateMachine.Init()
	s := &ServerMonitor{URL: "db1:3306", Id: "db1", ClusterGroup: cl, Datadir: t.TempDir(), VariablesMap: config.NewVariablesMap()}
	cl.Servers = []*ServerMonitor{s}
	if err := os.WriteFile(filepath.Join(s.Datadir, "01_preserved.cnf"), []byte("[mysqld]\n# preserved:server-specific\nmax_connections=300\n"), 0644); err != nil {
		t.Fatal(err)
	}
	v := config.NewVariableState("s3_pagecache_buffer_size")
	v.SetConfigValue("128M")
	v.SetRuntimeValue("134217728")
	v.SetPreservedValue("128M") // agreed, in memory
	s.VariablesMap.Set("s3_pagecache_buffer_size", v)
	for i := 0; i < 2; i++ {
		if err := s.ReadPreservedVariables(); err != nil {
			t.Fatal(err)
		}
		if err := s.WritePreservedVariables(); err != nil {
			t.Fatal(err)
		}
	}
	pres, _ := os.ReadFile(filepath.Join(s.Datadir, "01_preserved.cnf"))
	if !strings.Contains(string(pres), "# preserved:cluster-level\ns3_pagecache_buffer_size=10737418240") || !strings.Contains(string(pres), "max_connections=300") {
		t.Fatalf("01_preserved.cnf:\n%s", pres)
	}
}
