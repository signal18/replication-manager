package cluster

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/state"
)

// clusterstate.json's isProvisioned is the cluster's provisioned flag, not IsAllDbUp, which
// nothing sets true: every cluster was harvested and published in peer.json as not
// provisioned (#2200).
func TestStateToSaveIsProvisioned(t *testing.T) {
	cl := &Cluster{Name: "c1", Conf: &config.Config{}, StateMachine: new(state.StateMachine)}
	cl.IsProvision = true
	cl.IsAllDbUp = false
	if s := cl.stateToSave(); !s.IsProvisioned {
		t.Fatalf("a provisioned cluster must save isProvisioned true, got %+v", s)
	}
	cl.IsProvision = false
	cl.IsAllDbUp = true
	if s := cl.stateToSave(); s.IsProvisioned {
		t.Fatalf("a cluster not provisioned must save isProvisioned false, got %+v", s)
	}
}

// clusterstate.json carries the build's release line, which the BO matches first to pick the
// plugin set (a 4.0 build before its first tag describes itself as v3.1.52-N).
func TestStateToSaveReleaseLine(t *testing.T) {
	cl := &Cluster{Name: "c1", Conf: &config.Config{}, StateMachine: new(state.StateMachine)}
	cl.RepMgrReleaseLine = "4.0"
	s := cl.stateToSave()
	if s.RepmgrReleaseLine != "4.0" {
		t.Fatalf("release line not saved: %+v", s)
	}
	b, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), `"repmgrReleaseLine":"4.0"`) {
		t.Fatalf("clusterstate.json must carry repmgrReleaseLine, got %s", b)
	}
}
