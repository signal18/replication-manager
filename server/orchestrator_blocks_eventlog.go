// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package server

import (
	"bytes"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/signal18/replication-manager/cluster"
	"github.com/signal18/replication-manager/config"
)

// The orchestrator blocks set at runtime reach the peer instance (arbitration standby, DR) the
// way every other global setting does: through the config event log
// (doc/implementation/config/CONFIG_EVENT_LOG.md). The global save key-diffs the blocks of
// default.toml against its previous save and appends each locally-born change to this
// instance's event-changed.<id>.log, as "orchestrator.<name>.<key>" with an empty cluster (a
// block is the instance's, not a cluster's); the peer's replay applies it through the same code
// as the API (putOrchestrator, deleteOrchestrator), under the same per-key LWW and echo
// subtraction, its provenance kept at the server level (event-log-state.json, cluster "").
// Secrets travel as their hash_ ciphertext only; the peers share the key.

// orchestratorEventCluster is the cluster field of a block's event, and its provenance's entry
// in the event-log state.
const orchestratorEventCluster = ""

// orchestratorEventProvenance is the blocks' provenance table: the LWW table of the replay and
// the echo subtraction of the save diff, as a cluster's (cluster.EventProvenanceEntry).
type orchestratorEventProvenance struct {
	// emitMu makes one emission at a time (the global save runs on the config-sync gate, and at
	// a shutdown or a registration): the base is read, diffed and moved by one of them only
	emitMu sync.Mutex
	mu     sync.Mutex
	prov map[string]cluster.EventProvenanceEntry
	// base is the global file as of the last save whose block events were appended (nil before
	// the first: the file on disk then): an append that fails leaves it, and the next save
	// emits the same change again instead of losing it
	base []byte
}

func (p *orchestratorEventProvenance) get(key string) (cluster.EventProvenanceEntry, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	e, ok := p.prov[key]
	return e, ok
}

func (p *orchestratorEventProvenance) record(key, value string, ts time.Time, author int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.prov == nil {
		p.prov = map[string]cluster.EventProvenanceEntry{}
	}
	p.prov[key] = cluster.EventProvenanceEntry{Value: value, Ts: ts, Author: author}
}

func (p *orchestratorEventProvenance) export() map[string]cluster.EventProvenanceEntry {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make(map[string]cluster.EventProvenanceEntry, len(p.prov))
	for k, v := range p.prov {
		out[k] = v
	}
	return out
}

// importEntries seeds the table from the persisted state; an entry in memory is newer and stays.
func (p *orchestratorEventProvenance) importEntries(m map[string]cluster.EventProvenanceEntry) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.prov == nil {
		p.prov = map[string]cluster.EventProvenanceEntry{}
	}
	for k, v := range m {
		if _, ok := p.prov[k]; !ok {
			p.prov[k] = v
		}
	}
}

// orchestratorBlockValues: the "orchestrator.<name>.<key>" values of a saved global file.
func orchestratorBlockValues(data []byte) (map[string]string, error) {
	flat, err := cluster.FlattenTomlValues(data)
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	for k, v := range flat {
		if strings.HasPrefix(k, config.OrchestratorConfigTable+".") {
			out[k] = v
		}
	}
	return out, nil
}

// splitOrchestratorEventKey: "orchestrator.<name>.<key>" into the block name and the key (a
// block name and a key hold no dot).
func splitOrchestratorEventKey(k string) (string, string, bool) {
	rest, ok := strings.CutPrefix(k, config.OrchestratorConfigTable+".")
	if !ok {
		return "", "", false
	}
	name, key, ok := strings.Cut(rest, ".")
	return name, key, ok && name != "" && key != ""
}

// orchestratorBlockEvents is the diff of the blocks between two saves of the global file, as
// events of author at ts: per block, its type first when it is set (a peer creates the block
// before its keys), last when it is unset (a peer removes the block after its keys). A secret
// re-encrypted with the same value is no change; a value replayed from a peer is subtracted.
func (repman *ReplicationManager) orchestratorBlockEvents(oldData, newData []byte, author int, ts time.Time) ([]cluster.ConfigChangeEvent, error) {
	o, err := orchestratorBlockValues(oldData)
	if err != nil {
		return nil, err
	}
	n, err := orchestratorBlockValues(newData)
	if err != nil {
		return nil, err
	}
	keys := map[string]bool{}
	for k := range o {
		keys[k] = true
	}
	for k := range n {
		keys[k] = true
	}
	sorted := make([]string, 0, len(keys))
	for k := range keys {
		sorted = append(sorted, k)
	}
	sort.SliceStable(sorted, func(i, j int) bool {
		ni, ki, _ := splitOrchestratorEventKey(sorted[i])
		nj, kj, _ := splitOrchestratorEventKey(sorted[j])
		if ni != nj {
			return ni < nj
		}
		if (ki == "type") != (kj == "type") {
			// the type first for a set, last for an unset
			_, setI := n[sorted[i]]
			if ki == "type" {
				return setI
			}
			_, setJ := n[sorted[j]]
			return !setJ
		}
		return ki < kj
	})
	var events []cluster.ConfigChangeEvent
	for _, k := range sorted {
		_, key, ok := splitOrchestratorEventKey(k)
		if !ok {
			continue
		}
		ov, ook := o[k]
		nv, nok := n[k]
		if ook && nok && ov == nv {
			continue
		}
		if config.IsOrchestratorBlockSecret(key) && ook && nok && strings.Contains(ov, "hash_") && strings.Contains(nv, "hash_") &&
			repman.Conf.DecryptSecretValue(key, ov) == repman.Conf.DecryptSecretValue(key, nv) {
			continue
		}
		action, val := "set", nv
		if !nok {
			action, val = "unset", ""
		}
		if p, ok := repman.orchestratorEvents.get(k); ok && p.Author != author && p.Value == val {
			continue // the echo of a replay
		}
		events = append(events, cluster.ConfigChangeEvent{Ts: ts, Cluster: orchestratorEventCluster, Author: author, Action: action, Key: k, Value: val})
	}
	return events, nil
}

// emitOrchestratorBlockEvents appends the blocks' changes between two saves of the global file
// to this instance's event log. Called by the global save only (T25).
func (repman *ReplicationManager) emitOrchestratorBlockEvents(oldData, newData []byte) {
	p := &repman.orchestratorEvents
	p.emitMu.Lock()
	defer p.emitMu.Unlock()
	p.mu.Lock()
	if p.base != nil {
		oldData = p.base
	}
	p.mu.Unlock()
	if bytes.Equal(oldData, newData) {
		return
	}
	self := repman.Conf.ArbitrationSasUniqueId
	now := time.Now()
	events, err := repman.orchestratorBlockEvents(oldData, newData, self, now)
	if err != nil {
		repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModConfigLoad, config.LvlWarn, "Event log: cannot diff the orchestrator blocks: %s", err)
		return
	}
	if len(events) > 0 {
		if err := cluster.AppendConfigChangeEvents(repman.Conf.WorkingDir, self, events); err != nil {
			// the base stays where it was (the file before this save): the next save emits this
			// change again
			p.mu.Lock()
			if p.base == nil {
				p.base = append([]byte(nil), oldData...)
			}
			p.mu.Unlock()
			repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModConfigLoad, config.LvlErr, "Event log: %s (retried at the next save)", err)
			return
		}
	}
	p.mu.Lock()
	p.base = append([]byte(nil), newData...)
	p.mu.Unlock()
	if len(events) == 0 {
		return
	}
	for _, ev := range events {
		repman.orchestratorEvents.record(ev.Key, ev.Value, ev.Ts, ev.Author)
	}
	repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModConfigLoad, config.LvlInfo, "Event log: %d orchestrator block change event(s) recorded", len(events))
}

// isOrchestratorEvent: ev is a block's event (the instance's, no cluster).
func isOrchestratorEvent(ev cluster.ConfigChangeEvent) bool {
	_, _, ok := splitOrchestratorEventKey(ev.Key)
	return ok && ev.Cluster == orchestratorEventCluster
}

// sameOrchestratorChange: a and b come from the same save of the same block (one author, one
// time, one block): the peer applies them together, as the API made them.
func sameOrchestratorChange(a, b cluster.ConfigChangeEvent) bool {
	na, _, _ := splitOrchestratorEventKey(a.Key)
	nb, _, _ := splitOrchestratorEventKey(b.Key)
	return na == nb && a.Author == b.Author && a.Ts.Equal(b.Ts)
}

// removesOrchestrator: the change removes its block (its type unset).
func removesOrchestrator(evs []cluster.ConfigChangeEvent) bool {
	for _, ev := range evs {
		if _, key, _ := splitOrchestratorEventKey(ev.Key); key == "type" && ev.Action == "unset" {
			return true
		}
	}
	return false
}

// applyPeerOrchestratorEvents applies a peer's change of one block (the events of one save,
// sameOrchestratorChange) through the API's code, each key under per-key LWW: a set of the type
// creates the block or changes its type, a set of a key changes it, an unset puts a key back to
// its default, an unset of the type removes the block. Applied as one change, so a block is
// checked whole (a script block with its executable). A block of this instance's configuration
// files is never changed (refused as through the API). Returns the number of events applied.
func (repman *ReplicationManager) applyPeerOrchestratorEvents(evs []cluster.ConfigChangeEvent) int {
	var name string
	spec := OrchestratorSpec{Keys: map[string]string{}}
	remove := false
	var applied []cluster.ConfigChangeEvent
	for _, ev := range evs {
		n, key, ok := splitOrchestratorEventKey(ev.Key)
		if !ok {
			continue
		}
		if p, ok := repman.orchestratorEvents.get(ev.Key); ok {
			if p.Ts.After(ev.Ts) || (p.Ts.Equal(ev.Ts) && p.Author >= ev.Author) {
				continue // LWW: a newer value is held
			}
		}
		name = n
		applied = append(applied, ev)
		switch {
		case key == "type" && ev.Action == "unset":
			remove = true
		case key == "type":
			spec.Type = ev.Value
		case ev.Action == "unset":
			spec.Unset = append(spec.Unset, key)
		default:
			spec.Keys[key] = ev.Value
		}
	}
	if len(applied) == 0 {
		return 0
	}
	// consumed whatever the outcome: LWW ordering holds and the next save does not re-emit it
	defer func() {
		for _, ev := range applied {
			repman.orchestratorEvents.record(ev.Key, ev.Value, ev.Ts, ev.Author)
		}
	}()
	_, exists := repman.Conf.OrchestratorBlocks()[name]
	var err error
	switch {
	case remove:
		if !exists {
			return 0
		}
		err = repman.deleteOrchestrator(name)
	case !exists && spec.Type == "":
		// keys of a block this instance does not hold (its creation was refused here)
		return 0
	default:
		_, err = repman.putOrchestrator(name, spec)
	}
	if err != nil {
		repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModConfigLoad, config.LvlWarn, "Event log: cannot apply the peer's change of orchestrator %s: %s", name, err)
		return 0
	}
	return len(applied)
}
