// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"testing"

	"github.com/signal18/replication-manager/cluster/configurator"
	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/state"
)

// The tags of an app type through the cluster: written to prov-<type>-tags, a conflicting tag held
// by an index refused with WARN0382 (config domain) until the refusal is lifted, a claimed tag not
// dropped by the user.
func TestClusterTypeTags(t *testing.T) {
	cl := &Cluster{Conf: &config.Config{}}
	cl.ConfigStateMachine = new(state.StateMachine)
	cl.ConfigStateMachine.Init()
	if err := cl.AddTypeTag("nosuch", "x", configurator.ClaimUser); err == nil {
		t.Fatal("an unknown type is refused")
	}
	if err := cl.AddTypeTag(configurator.TypeManticore, "columnar", "index:sales"); err != nil || cl.Conf.ProvManticoreTags != "columnar" {
		t.Fatalf("%v %q", err, cl.Conf.ProvManticoreTags)
	}
	if err := cl.AddTypeTag(configurator.TypeManticore, "rowwise", configurator.ClaimUser); err == nil || cl.Conf.ProvManticoreTags != "columnar" {
		t.Fatalf("a conflict is refused: %v %q", err, cl.Conf.ProvManticoreTags)
	}
	cl.checkTagRefusals()
	if !cl.ConfigStateMachine.CurState.Search(ErrTagClaimConflict) {
		t.Fatal("the refusal is a config state")
	}
	if err := cl.DropTypeTag(configurator.TypeManticore, "columnar", configurator.ClaimUser); err == nil {
		t.Fatal("a tag an index claims is not dropped by the user")
	}
	cl.ReleaseTypeTag(configurator.TypeManticore, "columnar", "index:sales")
	cl.ReleaseTypeTag(configurator.TypeManticore, "rowwise", configurator.ClaimUser)
	if err := cl.DropTypeTag(configurator.TypeManticore, "columnar", configurator.ClaimUser); err != nil || cl.Conf.ProvManticoreTags != "" {
		t.Fatalf("dropped once released: %v %q", err, cl.Conf.ProvManticoreTags)
	}
	cl.checkTagRefusals()
	if cl.ConfigStateMachine.CurState.Search(ErrTagClaimConflict) {
		t.Fatal("no refusal left, no state")
	}
}

// The first analytic index into a Manticore app gives the type its analytic DDL tags as the user's
// (CONFIGURATOR_TYPES.md step 4); an exclusive one already in force is kept.
func TestIndexTargetDefaultTags(t *testing.T) {
	cl := &Cluster{Conf: &config.Config{}}
	cl.Apps = []*App{{Id: "ap1", Name: "manticore1", AppConfig: &config.AppConfig{AppMonitorMode: "manticore"}}}
	cl.Configurator.SetTags(configurator.TypeManticore, []string{"rowwise"})
	cl.indexTargetDefaultTags(config.ReplicationPluginIndex{Name: "sales", TargetApp: "manticore1"})
	if cl.Conf.ProvManticoreTags != "rowwise,notextsearch,nofastfetch,compression" {
		t.Fatalf("%q", cl.Conf.ProvManticoreTags)
	}
	if err := cl.DropTypeTag(configurator.TypeManticore, "notextsearch", configurator.ClaimUser); err != nil {
		t.Fatalf("a default is the user's: %v", err)
	}
}
