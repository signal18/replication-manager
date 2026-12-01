// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2021 SIGNAL18 CLOUD SAS
// Authors: Guillaume Lefranc <guillaume@signal18.io>
//          Stephane Varoqui  <svaroqui@gmail.com>
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

// TestCheckRestartContainerCookies_NoCookies tests when no cookies exist
func TestCheckRestartContainerCookies_NoCookies(t *testing.T) {
	cluster := setupTestCluster(t, 3)
	defer cleanupTestCluster(t, cluster)

	// Test: Check when no cookies exist
	cluster.CheckRestartContainerCookies()

	// Verify: Should complete without error
	// All servers should still have no cookies
	for i, srv := range cluster.Servers {
		if srv != nil && srv.HasRestartContainerCookie() {
			t.Errorf("Server %d should not have cookie", i)
		}
	}

	t.Log("No-cookie scenario handled correctly")
}

// TestCheckRestartContainerCookies_WithCookie tests processing when cookie exists
func TestCheckRestartContainerCookies_WithCookie(t *testing.T) {
	tempDir := t.TempDir()
	systemDir := filepath.Join(tempDir, ".system")
	os.MkdirAll(systemDir, 0755)

	server := &ServerMonitor{
		Datadir: tempDir,
		Host:    "127.0.0.1",
		Port:    "3306",
	}

	// Test: Set parameters and cookie
	server.SetRestartParams("node1", "container#jobs")
	err := server.SetRestartContainerCookie()
	if err != nil {
		t.Fatalf("Failed to create cookie: %v", err)
	}

	// Verify: Cookie exists
	if !server.HasRestartContainerCookie() {
		t.Error("Cookie should exist")
	}

	// Verify: Parameters are stored
	if restartNodeOf(server) != "node1" {
		t.Errorf("Expected RestartNode 'node1', got: %s", restartNodeOf(server))
	}
	if restartRidOf(server) != "container#jobs" {
		t.Errorf("Expected RestartRid 'container#jobs', got: %s", restartRidOf(server))
	}

	// Test: Delete cookie manually
	server.DelRestartContainerCookie()
	server.SetRestartParams("", "")

	// Verify: Cookie deleted and parameters cleared
	if server.HasRestartContainerCookie() {
		t.Error("Cookie should be deleted")
	}
	if restartNodeOf(server) != "" || restartRidOf(server) != "" {
		t.Error("Parameters should be cleared")
	}

	t.Log("Cookie processing test completed")
}

// TestCheckRestartContainerCookies_ConcurrentCalls tests concurrent calls to checker
func TestCheckRestartContainerCookies_ConcurrentCalls(t *testing.T) {
	cluster := setupTestCluster(t, 3)
	defer cleanupTestCluster(t, cluster)

	// Test: Multiple concurrent calls to checker with no cookies
	// This tests thread safety of the checker function itself
	done := make(chan bool, 5)

	for i := 0; i < 5; i++ {
		go func() {
			defer func() {
				if r := recover(); r != nil {
					t.Errorf("Concurrent call panicked: %v", r)
				}
				done <- true
			}()
			cluster.CheckRestartContainerCookies()
		}()
	}

	// Wait for all goroutines
	for i := 0; i < 5; i++ {
		<-done
	}

	t.Log("Concurrent calls handled correctly")
}

// TestRestartParameterStorage tests storing and retrieving restart parameters
func TestRestartParameterStorage(t *testing.T) {
	tempDir := t.TempDir()
	systemDir := filepath.Join(tempDir, ".system")
	os.MkdirAll(systemDir, 0755)

	server := &ServerMonitor{
		Datadir: tempDir,
		Host:    "127.0.0.1",
		Port:    "3306",
	}

	// Test: Set parameters
	server.SetRestartNode("test-node")
	server.SetRestartRid("container#jobs")

	// Verify: Parameters are stored
	if restartNodeOf(server) != "test-node" {
		t.Errorf("Expected RestartNode 'test-node', got: %s", restartNodeOf(server))
	}
	if restartRidOf(server) != "container#jobs" {
		t.Errorf("Expected RestartRid 'container#jobs', got: %s", restartRidOf(server))
	}

	// Test: Create cookie
	err := server.SetRestartContainerCookie()
	if err != nil {
		t.Fatalf("Failed to create cookie: %v", err)
	}

	// Verify: Cookie exists
	if !server.HasRestartContainerCookie() {
		t.Error("Cookie should exist")
	}

	// Test: Clear parameters
	server.SetRestartParams("", "")

	// Verify: Parameters cleared
	if restartNodeOf(server) != "" {
		t.Error("RestartNode should be empty")
	}
	if restartRidOf(server) != "" {
		t.Error("RestartRid should be empty")
	}

	t.Log("Parameter storage test passed")
}

// Benchmark restart cookie checking
func BenchmarkCheckRestartContainerCookies_NoCookies(b *testing.B) {
	cluster := &Cluster{
		Servers: make([]*ServerMonitor, 10),
	}

	for i := 0; i < 10; i++ {
		tempDir := b.TempDir()
		systemDir := filepath.Join(tempDir, ".system")
		os.MkdirAll(systemDir, 0755)

		cluster.Servers[i] = &ServerMonitor{
			Datadir: tempDir,
			Host:    "127.0.0.1",
			Port:    string(rune(3306 + i)),
		}
	}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		cluster.CheckRestartContainerCookies()
	}
}

func BenchmarkCheckRestartContainerCookies_WithCookies(b *testing.B) {
	cluster := &Cluster{
		Servers: make([]*ServerMonitor, 10),
	}

	for i := 0; i < 10; i++ {
		tempDir := b.TempDir()
		systemDir := filepath.Join(tempDir, ".system")
		os.MkdirAll(systemDir, 0755)

		cluster.Servers[i] = &ServerMonitor{
			Datadir: tempDir,
			Host:    "127.0.0.1",
			Port:    string(rune(3306 + i)),
		}
	}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		// Create cookies
		for _, srv := range cluster.Servers {
			srv.SetRestartParams("node1", "")
			srv.SetRestartContainerCookie()
		}

		// Process
		cluster.CheckRestartContainerCookies()
	}
}

// TestCleanupRestartCookies tests the cleanup of lingering restart cookies at startup
func TestCleanupRestartCookies(t *testing.T) {
	// Setup
	cluster := setupTestCluster(t, 4)
	defer cleanupTestCluster(t, cluster)

	// Simulate lingering cookies from previous run by setting cookies and parameters
	for i, srv := range cluster.Servers {
		if i%2 == 0 { // Set cookies on even-indexed servers
			srv.SetRestartParams(fmt.Sprintf("node-%d", i), fmt.Sprintf("rid-%d", i))
			err := srv.SetRestartContainerCookie()
			if err != nil {
				t.Fatalf("Failed to set restart cookie for server %d: %v", i, err)
			}
		} else { // Set parameters without cookies on odd-indexed servers
			srv.SetRestartParams(fmt.Sprintf("orphan-node-%d", i), fmt.Sprintf("orphan-rid-%d", i))
		}
	}

	// Verify cookies were created
	cookieCount := 0
	paramCount := 0
	for i, srv := range cluster.Servers {
		if srv.HasRestartContainerCookie() {
			cookieCount++
		}
		if restartNodeOf(srv) != "" || restartRidOf(srv) != "" {
			paramCount++
		}
		if i%2 == 0 && !srv.HasRestartContainerCookie() {
			t.Errorf("Expected cookie for server %d", i)
		}
	}

	if cookieCount == 0 {
		t.Fatal("No cookies were set up for test")
	}
	if paramCount == 0 {
		t.Fatal("No parameters were set up for test")
	}

	t.Logf("Before cleanup: %d cookies, %d servers with parameters", cookieCount, paramCount)

	// Run cleanup
	cluster.CleanupRestartCookies()

	// Verify all cookies and parameters are cleaned up
	for i, srv := range cluster.Servers {
		if srv.HasRestartContainerCookie() {
			t.Errorf("Server %d still has restart cookie after cleanup", i)
		}
		if restartNodeOf(srv) != "" {
			t.Errorf("Server %d still has RestartNode='%s' after cleanup", i, restartNodeOf(srv))
		}
		if restartRidOf(srv) != "" {
			t.Errorf("Server %d still has RestartRid='%s' after cleanup", i, restartRidOf(srv))
		}
	}
}

func TestCleanupResticReseedCookies(t *testing.T) {
	cluster := setupTestCluster(t, 3)
	defer cleanupTestCluster(t, cluster)

	for _, srv := range cluster.Servers {
		if srv == nil {
			continue
		}
		if err := srv.SetWaitResticReseedCookie(); err != nil {
			t.Fatalf("failed to set restic reseed cookie: %v", err)
		}
	}

	cluster.CleanupRestartCookies()

	for i, srv := range cluster.Servers {
		if srv == nil {
			continue
		}
		if srv.HasWaitResticReseedCookie() {
			t.Fatalf("server %d still has restic reseed cookie", i)
		}
	}
}

// TestCleanupRestartCookies_EmptyCluster tests cleanup with no cookies present
func TestCleanupRestartCookies_EmptyCluster(t *testing.T) {
	cluster := setupTestCluster(t, 3)
	defer cleanupTestCluster(t, cluster)

	// Ensure no cookies exist
	for _, srv := range cluster.Servers {
		if srv.HasRestartContainerCookie() {
			srv.DelRestartContainerCookie()
		}
		srv.SetRestartParams("", "")
	}

	// Cleanup should not error on empty cluster
	cluster.CleanupRestartCookies()

	// Verify state unchanged
	for i, srv := range cluster.Servers {
		if srv.HasRestartContainerCookie() {
			t.Errorf("Server %d unexpectedly has restart cookie", i)
		}
		if restartNodeOf(srv) != "" || restartRidOf(srv) != "" {
			t.Errorf("Server %d has unexpected parameters", i)
		}
	}
}

// TestCleanupRestartCookies_NilServers tests cleanup with nil servers in list
func TestCleanupRestartCookies_NilServers(t *testing.T) {
	cluster := setupTestCluster(t, 2)
	defer cleanupTestCluster(t, cluster)

	// Add some nil servers to the list
	cluster.Servers = append(cluster.Servers, nil, nil)

	// Set a cookie on first server
	if len(cluster.Servers) > 0 && cluster.Servers[0] != nil {
		cluster.Servers[0].SetRestartParams("test-node", "test-rid")
		err := cluster.Servers[0].SetRestartContainerCookie()
		if err != nil {
			t.Fatalf("Failed to set cookie: %v", err)
		}
	}

	// Cleanup should handle nil servers gracefully
	cluster.CleanupRestartCookies()

	// Verify cleanup worked on non-nil servers
	for i, srv := range cluster.Servers {
		if srv != nil {
			if srv.HasRestartContainerCookie() {
				t.Errorf("Server %d still has cookie after cleanup", i)
			}
			if restartNodeOf(srv) != "" || restartRidOf(srv) != "" {
				t.Errorf("Server %d still has parameters after cleanup", i)
			}
		}
	}
}

// TestCheckRestartContainerCookies_RestartInProgressSkipped: a server whose restart already
// runs in the background is not restarted a second time, and the check returns at once
// (the monitor tick waits for it, so it must never wait for a restart). The guard is keyed
// by URL: a replaced server object with the same URL is skipped too.
func TestCheckRestartContainerCookies_RestartInProgressSkipped(t *testing.T) {
	cluster := setupTestCluster(t, 1)
	defer cleanupTestCluster(t, cluster)

	srv := cluster.Servers[0]
	srv.SetRestartNode("node1")
	if err := srv.SetRestartContainerCookie(); err != nil {
		t.Fatalf("Failed to create cookie: %v", err)
	}
	cluster.restartsRunning.Store(srv.URL, struct{}{})

	cluster.CheckRestartContainerCookies()

	if _, running := cluster.restartsRunning.Load(srv.URL); !running {
		t.Error("the running restart's guard must stay set")
	}
	if !srv.HasRestartContainerCookie() {
		t.Error("the cookie belongs to the running restart and must not be consumed")
	}
	if node, _ := srv.GetRestartParams(); node != "node1" {
		t.Errorf("the running restart's parameters must be kept, got node %q", node)
	}
}

// TestRunRestartContainerCookie_PanicRecovered: a panic in the background restart never
// reaches the monitor (F2): it is logged, the cookie and the parameters are consumed so the
// next tick does not retry it, and the guard is released.
func TestRunRestartContainerCookie_PanicRecovered(t *testing.T) {
	cluster := setupTestCluster(t, 1)
	defer cleanupTestCluster(t, cluster)

	srv := cluster.Servers[0]
	srv.SetRestartParams("node1", "")
	if err := srv.SetRestartContainerCookie(); err != nil {
		t.Fatalf("Failed to create cookie: %v", err)
	}
	cluster.restartsRunning.Store(srv.URL, struct{}{})
	savedConf := cluster.Conf
	cluster.Conf = nil // RestartDatabaseService dereferences the configuration: a panic
	func() {
		defer func() { cluster.Conf = savedConf }()
		cluster.runRestartContainerCookie(srv, "node1", "")
	}()

	if _, running := cluster.restartsRunning.Load(srv.URL); running {
		t.Error("the guard must be released after a panic")
	}
	if srv.HasRestartContainerCookie() {
		t.Error("the cookie must be consumed after a panic, or every tick retries the restart")
	}
	if node, rid := srv.GetRestartParams(); node != "" || rid != "" {
		t.Errorf("the parameters must be cleared after a panic, got %q %q", node, rid)
	}
}

// restartNodeOf and restartRidOf read the restart parameters under their lock: a
// background restart started by CheckRestartContainerCookies may clear them meanwhile.
func restartNodeOf(s *ServerMonitor) string { n, _ := s.GetRestartParams(); return n }
func restartRidOf(s *ServerMonitor) string  { _, r := s.GetRestartParams(); return r }
