// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"encoding/json"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/shirou/gopsutil/disk"
	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/plugins/monitors/rdbms"
	"github.com/signal18/replication-manager/utils/misc"
	"github.com/signal18/replication-manager/utils/state"
	"github.com/signal18/replication-manager/utils/version"
)

// jsonRaceCluster is a cluster with a healthy master: CheckFailed runs its whole
// false-positive chain every call, as the monitor tick does, and finds nothing to fail over.
func jsonRaceCluster(t *testing.T) *Cluster {
	t.Helper()
	cl := &Cluster{
		Name:         "c1",
		Conf:         &config.Config{WorkingDir: t.TempDir(), FailLimit: 5, Interactive: true},
		Topology:     config.TopoMasterSlave,
		StateMachine: &state.StateMachine{},
	}
	cl.StateMachine.Init()
	cl.FalsePositiveChecks.Store(map[string]bool{})
	master := &ServerMonitor{Observation: rdbms.Observation{Status: config.NewStringsMap(), DBVersion: &version.Version{Flavor: "MariaDB", Major: 10, Minor: 11}}, URL: "db1:3306", State: stateMaster, ClusterGroup: cl, SourceClusterName: cl.Name}
	cl.Servers = []*ServerMonitor{master}
	cl.master = master
	return cl
}

// runWhileMarshaling runs write in a loop while read marshals, for d. Under -race a map
// read by the marshal and written without a shared lock is reported (the race detector
// fails the test); without -race the runtime may die on "concurrent map iteration and
// map write", the crash of a production monitor on GET /api/clusters.
func runWhileMarshaling(t *testing.T, d time.Duration, write func(i int), read func() error) {
	t.Helper()
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
				write(i)
			}
		}
	}()
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if err := read(); err != nil {
			close(stop)
			wg.Wait()
			t.Fatalf("marshal: %v", err)
		}
	}
	close(stop)
	wg.Wait()
}

// The cluster list (GET /api/clusters, GetCompactJson) marshaled FalsePositiveChecks
// while the monitor tick (CheckFailed) rewrote its keys in place: the fatal error
// "concurrent map iteration and map write" that killed a production monitor.
func TestGetCompactJsonWhileCheckFailed(t *testing.T) {
	cl := jsonRaceCluster(t)
	runWhileMarshaling(t, 300*time.Millisecond, func(int) { cl.CheckFailed() }, func() error {
		b, err := cl.GetCompactJson()
		if err == nil && !json.Valid(b) {
			t.Fatalf("invalid JSON: %s", b)
		}
		return err
	})
	var out struct {
		FalsePositiveChecks map[string]bool `json:"falsePositiveChecks"`
	}
	b, err := cl.GetCompactJson()
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatal(err)
	}
	// the published checks are the whole chain of the last tick, the JSON shape unchanged
	if len(out.FalsePositiveChecks) != 14 {
		t.Fatalf("falsePositiveChecks = %v, want the 14 checks of the last tick", out.FalsePositiveChecks)
	}
	if out.FalsePositiveChecks["MasterFailed"] {
		t.Fatalf("a healthy master reported failed: %v", out.FalsePositiveChecks)
	}
}

// SST jobs take and give back their sender port in SstAvailablePorts from their own
// goroutines, while the cluster JSON reads it.
func TestGetCompactJsonWhileSSTPorts(t *testing.T) {
	cl := jsonRaceCluster(t)
	cl.Conf.SchedulerSenderPorts = "4444,4445"
	for _, p := range []string{"4444", "4445"} {
		cl.SSTSenderFreePort(p)
	}
	runWhileMarshaling(t, 300*time.Millisecond, func(i int) {
		port := cl.SSTGetSenderPort()
		if port == "0" {
			port = strconv.Itoa(4444 + i%2)
		}
		cl.SSTSenderFreePort(port)
	}, func() error {
		_, err := cl.GetCompactJson()
		return err
	})
}

// Two SST jobs running at once take and give back ports concurrently: the map writes
// race each other, with no API call involved.
func TestSSTPortsConcurrentJobs(t *testing.T) {
	cl := jsonRaceCluster(t)
	cl.Conf.SchedulerSenderPorts = "4444,4445,4446,4447"
	for _, p := range []string{"4444", "4445", "4446", "4447"} {
		cl.SSTSenderFreePort(p)
	}
	var wg sync.WaitGroup
	for g := 0; g < 4; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 2000; i++ {
				if port := cl.SSTGetSenderPort(); port != "0" {
					cl.SSTSenderFreePort(port)
				}
			}
		}()
	}
	wg.Wait()
	if n := len(cl.SstAvailablePorts.Load()); n != 4 {
		t.Fatalf("%d ports in the pool after the jobs, want the 4 given back", n)
	}
}

// The PFS explain capture writes a server's explain cache under PFSExplainCacheMu; the
// cluster JSON walked the servers (and the child servers) and read the map without it.
func TestClusterJsonWhilePFSExplainCache(t *testing.T) {
	cl := jsonRaceCluster(t)
	srv := cl.master
	srv.PFSExplainCache = make(map[string]PFSExplainRecord)
	cl.ChildServers = []*ServerMonitor{srv}
	runWhileMarshaling(t, 300*time.Millisecond, func(i int) {
		srv.PFSExplainCacheMu.Lock()
		srv.PFSExplainCache[strconv.Itoa(i%64)] = PFSExplainRecord{Digest: strconv.Itoa(i)}
		srv.PFSExplainCacheMu.Unlock()
	}, func() error {
		_, err := cl.GetCompactJson()
		return err
	})
}

// The disk stat manager adds a mount point under its own lock; the cluster JSON read the
// map without it.
func TestClusterJsonWhileDiskStat(t *testing.T) {
	cl := jsonRaceCluster(t)
	cl.DiskStatManager = misc.NewDiskStatManager()
	runWhileMarshaling(t, 300*time.Millisecond, func(i int) {
		cl.DiskStatManager.UpdateStat("/mnt/"+strconv.Itoa(i%64), &disk.UsageStat{Total: uint64(i)})
	}, func() error {
		_, err := cl.GetCompactJson()
		return err
	})
}
