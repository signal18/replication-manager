// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package server

import (
	"bufio"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/signal18/replication-manager/cluster"
	"github.com/signal18/replication-manager/config"
	"github.com/spf13/viper"
)

func newBlockPeer(t *testing.T, id int) *ReplicationManager {
	t.Helper()
	repman := &ReplicationManager{Conf: &config.Config{WorkingDir: t.TempDir()}}
	repman.SetDefaultFlags(viper.New())
	repman.Conf.SecretKey = []byte("0123456789abcdef") // the peers share the key
	repman.Conf.ArbitrationSasUniqueId = id
	return repman
}

// readBlockEvents: the events of an instance's own log.
func readBlockEvents(t *testing.T, repman *ReplicationManager) []cluster.ConfigChangeEvent {
	t.Helper()
	f, err := os.Open(cluster.EventLogPath(repman.Conf.WorkingDir, repman.Conf.ArbitrationSasUniqueId))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var out []cluster.ConfigChangeEvent
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		var ev cluster.ConfigChangeEvent
		if err := json.Unmarshal(sc.Bytes(), &ev); err != nil {
			t.Fatal(err)
		}
		out = append(out, ev)
	}
	return out
}

// replayGroups applies a peer's events as ReplayPeerConfigEvents does: one save of one block
// together.
func replayGroups(peer *ReplicationManager, evs []cluster.ConfigChangeEvent) int {
	applied := 0
	for i := 0; i < len(evs); i++ {
		group := []cluster.ConfigChangeEvent{evs[i]}
		for i+1 < len(evs) && sameOrchestratorChange(evs[i], evs[i+1]) {
			i++
			group = append(group, evs[i])
		}
		applied += peer.applyPeerOrchestratorEvents(group)
	}
	return applied
}

// TestOrchestratorBlockEventsReachPeer: a block set at runtime on the active instance reaches its
// peer through the config event log, as the other global settings: the global save appends the
// block's changes (type first, the secret as its ciphertext only, F9/F10), the peer applies them
// through the API's code (a script block whole, with its executable), its own next save emits
// nothing (echo subtraction), and a removal on the active removes the block on the peer.
func TestOrchestratorBlockEventsReachPeer(t *testing.T) {
	a := newBlockPeer(t, 1)
	b := newBlockPeer(t, 2)
	for _, r := range []*ReplicationManager{a, b} {
		if _, err := r.SaveDynamic(); err != nil { // the baseline
			t.Fatal(err)
		}
	}
	const token = "root@pam!repman=plain-token-value"
	if _, err := a.putOrchestrator("pve", OrchestratorSpec{Type: config.ConstOrchestratorProxmox, Keys: map[string]string{
		"proxmox-api-url": "https://pve.example:8006", "proxmox-api-token": token}}); err != nil {
		t.Fatal(err)
	}
	if _, err := a.putOrchestrator("lab", OrchestratorSpec{Type: config.ConstOrchestratorScript, Keys: map[string]string{
		"prov-orchestrator-script": "/usr/local/bin/repman-orchestrator"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := a.SaveDynamic(); err != nil {
		t.Fatal(err)
	}
	evs := readBlockEvents(t, a)
	if len(evs) == 0 {
		t.Fatal("no event for the new blocks")
	}
	seenType := map[string]bool{}
	for _, ev := range evs {
		if strings.Contains(ev.Value, "plain-token-value") {
			t.Fatalf("a secret in clear in the event log: %+v", ev)
		}
		if ev.Cluster != "" || !isOrchestratorEvent(ev) {
			t.Fatalf("not a block event: %+v", ev)
		}
		name, key, _ := splitOrchestratorEventKey(ev.Key)
		if key == "type" {
			seenType[name] = true
		} else if !seenType[name] {
			t.Fatalf("a key of %s before its type: %+v", name, ev)
		}
	}

	if n := replayGroups(b, evs); n == 0 {
		t.Fatal("the peer applied nothing")
	}
	pb := b.Conf.OrchestratorBlocks()
	if pb["pve"] == nil || pb["lab"] == nil {
		t.Fatalf("blocks on the peer: %v", pb)
	}
	if got := b.Conf.OrchestratorBlockValue(pb["pve"], "proxmox-api-token"); got != token {
		t.Fatalf("token on the peer %q", got)
	}
	if pb["lab"].ProvOrchestratorScript != "/usr/local/bin/repman-orchestrator" {
		t.Fatalf("script block on the peer %+v", pb["lab"])
	}
	// the peer's own save: the echo of the replay, never re-emitted
	if _, err := b.SaveDynamic(); err != nil {
		t.Fatal(err)
	}
	if echo := readBlockEvents(t, b); len(echo) != 0 {
		t.Fatalf("the peer re-emitted the replay: %+v", echo)
	}
	// a replay of the same events changes nothing (LWW)
	if n := replayGroups(b, evs); n != 0 {
		t.Fatalf("replayed twice: %d", n)
	}

	// a change, then a removal, on the active
	if _, err := a.putOrchestrator("pve", OrchestratorSpec{Keys: map[string]string{"proxmox-api-insecure": "true"}}); err != nil {
		t.Fatal(err)
	}
	if err := a.deleteOrchestrator("lab"); err != nil {
		t.Fatal(err)
	}
	if _, err := a.SaveDynamic(); err != nil {
		t.Fatal(err)
	}
	all := readBlockEvents(t, a)
	next := all[len(evs):]
	if len(next) == 0 {
		t.Fatal("no event for the change and the removal")
	}
	replayGroups(b, next)
	pb = b.Conf.OrchestratorBlocks()
	if pb["lab"] != nil {
		t.Fatal("the removed block stays on the peer")
	}
	if pb["pve"] == nil || !pb["pve"].ProxmoxAPIInsecure {
		t.Fatalf("the change did not reach the peer: %+v", pb["pve"])
	}
	var lab []cluster.ConfigChangeEvent
	for _, ev := range next {
		if name, _, _ := splitOrchestratorEventKey(ev.Key); name == "lab" {
			lab = append(lab, ev)
		}
	}
	if len(lab) == 0 || !removesOrchestrator(lab[len(lab)-1:]) {
		t.Fatalf("the removal's type unset is not last: %+v", lab)
	}
}

// A block is found whatever the case and the spaces of the name asked: the API stores it trimmed
// and lower case, and removes it so.
func TestOrchestratorBlockNameNormalised(t *testing.T) {
	r := newBlockPeer(t, 1)
	if _, err := r.putOrchestrator(" MyLab ", OrchestratorSpec{Type: config.ConstOrchestratorOnPremise}); err != nil {
		t.Fatal(err)
	}
	if r.Conf.OrchestratorBlocks()[orchestratorBlockName("MYLAB")] == nil {
		t.Fatal("not found by another case")
	}
	if err := r.deleteOrchestrator("MyLab"); err != nil {
		t.Fatalf("delete by another case: %v", err)
	}
	if len(r.Conf.OrchestratorBlocks()) != 0 {
		t.Fatal("not removed")
	}
}

// An event log that cannot be written loses no block change: the next save emits it again.
func TestOrchestratorBlockEventsRetried(t *testing.T) {
	a := newBlockPeer(t, 1)
	if _, err := a.SaveDynamic(); err != nil { // the baseline
		t.Fatal(err)
	}
	logPath := cluster.EventLogPath(a.Conf.WorkingDir, 1)
	if err := os.Mkdir(logPath, 0o755); err != nil { // the append fails: a directory in its place
		t.Fatal(err)
	}
	if _, err := a.putOrchestrator("lab", OrchestratorSpec{Type: config.ConstOrchestratorOnPremise}); err != nil {
		t.Fatal(err)
	}
	if _, err := a.SaveDynamic(); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(logPath); err != nil {
		t.Fatal(err)
	}
	if _, err := a.SaveDynamic(); err != nil {
		t.Fatal(err)
	}
	evs := readBlockEvents(t, a)
	if len(evs) == 0 || evs[0].Key != "orchestrator.lab.type" {
		t.Fatalf("the change was not emitted again: %+v", evs)
	}
}

// A retried emission spanning a peer's change does not send that change back as this
// instance's: the replay's provenance subtracts it.
func TestOrchestratorBlockEventsRetryKeepsPeerEcho(t *testing.T) {
	a := newBlockPeer(t, 1)
	b := newBlockPeer(t, 2)
	for _, r := range []*ReplicationManager{a, b} {
		if _, err := r.SaveDynamic(); err != nil {
			t.Fatal(err)
		}
	}
	// b fails to append its own change
	logPath := cluster.EventLogPath(b.Conf.WorkingDir, 2)
	if err := os.Mkdir(logPath, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := b.putOrchestrator("mine", OrchestratorSpec{Type: config.ConstOrchestratorOnPremise}); err != nil {
		t.Fatal(err)
	}
	if _, err := b.SaveDynamic(); err != nil {
		t.Fatal(err)
	}
	// a peer's change reaches b
	if _, err := a.putOrchestrator("theirs", OrchestratorSpec{Type: config.ConstOrchestratorOnPremise}); err != nil {
		t.Fatal(err)
	}
	if _, err := a.SaveDynamic(); err != nil {
		t.Fatal(err)
	}
	if n := replayGroups(b, readBlockEvents(t, a)); n == 0 {
		t.Fatal("the peer's change not applied")
	}
	if err := os.Remove(logPath); err != nil {
		t.Fatal(err)
	}
	if _, err := b.SaveDynamic(); err != nil {
		t.Fatal(err)
	}
	var mine, theirs int
	for _, ev := range readBlockEvents(t, b) {
		name, _, _ := splitOrchestratorEventKey(ev.Key)
		switch name {
		case "mine":
			mine++
		case "theirs":
			theirs++
		}
	}
	if mine == 0 || theirs != 0 {
		t.Fatalf("retry: %d events of its own block, %d of the peer's (want >0, 0)", mine, theirs)
	}
}
