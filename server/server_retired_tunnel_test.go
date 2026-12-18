// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package server

import (
	"strings"
	"testing"

	"github.com/signal18/replication-manager/cluster"
	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/state"
	"github.com/spf13/viper"
)

// A config written for the retired SSH tunnel still loads (T16): the monitoring-tunnel-* keys
// are read, nothing uses them, and the instance shows GWARN036 naming where they are set.
func TestRetiredTunnelKeysLoadAndRaiseState(t *testing.T) {
	repman := newServerLevelTestManager(t, "admin:first")
	v := viper.New()
	v.SetConfigType("toml")
	if err := v.ReadConfig(strings.NewReader("[c9]\ntitle = \"c9\"\ndb-servers-hosts = \"db1:3306\"\n" +
		"monitoring-tunnel-host = \"bastion:22\"\nmonitoring-tunnel-credential = \"tunnel:secret\"\nmonitoring-tunnel-key-path = \"/root/.ssh/id_rsa\"\n")); err != nil {
		t.Fatal(err)
	}
	if repman.ImmuableFlagMaps == nil {
		repman.ImmuableFlagMaps = map[string]map[string]interface{}{}
	}
	if repman.DynamicFlagMaps == nil {
		repman.DynamicFlagMaps = map[string]map[string]interface{}{}
	}
	if repman.VersionConfs == nil {
		repman.VersionConfs = map[string]*config.ConfVersion{}
	}
	got := repman.GetClusterConfig(v, map[string]interface{}{}, map[string]interface{}{}, "c9", *repman.Conf)
	if got.TunnelHost != "bastion:22" || got.TunnelKeyPath != "/root/.ssh/id_rsa" || got.TunnelCredential == "" {
		t.Fatalf("the retired keys are not read: host %q key %q", got.TunnelHost, got.TunnelKeyPath)
	}
	if got.DbServersHosts != "db1:3306" {
		t.Fatalf("the rest of the section did not load: %q", got.DbServersHosts)
	}

	repman.StateMachine = new(state.StateMachine)
	repman.StateMachine.Init()
	repman.ProduceRetiredSettingStates()
	if repman.StateMachine.CurState.Search(retiredTunnelStateKey) {
		t.Fatal("GWARN036 open while no cluster sets a monitoring-tunnel-* key")
	}

	repman.Clusters["c9"] = &cluster.Cluster{Name: "c9", Conf: &got}
	repman.ProduceRetiredSettingStates()
	if !repman.StateMachine.CurState.Search(retiredTunnelStateKey) {
		t.Fatal("no GWARN036 while cluster c9 sets monitoring-tunnel-host")
	}
	s := (*repman.StateMachine.CurState)[retiredTunnelStateKey]
	if s.ErrType != "WARNING" || s.ErrKey != "GWARN036" || s.ErrFrom != "CONF" || !strings.Contains(s.ErrDesc, "cluster c9") {
		t.Fatalf("GWARN036 = %+v", s)
	}
}
