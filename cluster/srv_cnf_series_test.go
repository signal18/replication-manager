// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"strings"
	"testing"

	"github.com/signal18/replication-manager/cluster/configurator"
	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/plugins/monitors/rdbms"
	"github.com/signal18/replication-manager/utils/state"
	"github.com/signal18/replication-manager/utils/version"
)

// openStates: the key and text of every open state, one per line.
func openStates(sm *state.StateMachine) string {
	var b strings.Builder
	for _, st := range sm.GetOpenStates() {
		b.WriteString(st.ErrKey + " " + st.ErrDesc + "\n")
	}
	return b.String()
}

// The facts given to the render: the live check's marks, the options the server reports, the
// client's preserved values (not the unknown-variable markers); and the config states of a
// render's result: no list (CINF0045), a preserved value left out (WARN0394), a mark the list
// names (WARN0395).
func TestConfigSeriesFactsAndStates(t *testing.T) {
	cl := &Cluster{Conf: &config.Config{ProvDBConfig: true, ProvDBConfigSeriesFilter: true}, Name: "c1", ConfigStateMachine: new(state.StateMachine)}
	cl.ConfigStateMachine.Init()
	v, _ := version.NewVersionFromString("MariaDB", "11.4.5")
	s := &ServerMonitor{URL: "db1:3306", Id: "db1", ClusterGroup: cl, VariablesMap: config.NewVariablesMap(), Observation: rdbms.Observation{DBVersion: v}}
	set := func(name string, f func(*config.VariableState)) {
		vs := config.NewVariableState(name)
		f(vs)
		s.VariablesMap.Set(name, vs)
	}
	set("innodb_flush_log_at_trx_commit", func(vs *config.VariableState) { vs.SetRuntimeValue("1") })
	set("max_connections", func(vs *config.VariableState) {
		vs.SetRuntimeValue("200")
		vs.SetPreservedValue("300")
		vs.PreservedSource, vs.PreservedPriority = "server-specific", 1
	})
	set("innodb_log_files_in_group", func(vs *config.VariableState) {
		vs.SetPreservedValue("2")
		vs.PreservedSource, vs.PreservedPriority = "cluster-level", 2
	})
	// marked unknown by the check, but the list names it: the list missed it
	set("innodb_buffer_pool_size", func(vs *config.VariableState) {
		vs.SetConfigValue("1G")
		vs.SetPreservedValue("1G")
		vs.PreservedSource = "unknown-variable"
	})
	cl.Servers = []*ServerMonitor{s}

	facts := s.dbConfigFacts()
	if !facts.Unknown["innodb_buffer_pool_size"] || !facts.Runtime["max_connections"] || facts.Runtime["innodb_log_files_in_group"] {
		t.Fatalf("facts %+v", facts)
	}
	if len(facts.Preserved) != 2 || facts.Preserved["max_connections"].Value != "300" || facts.Preserved["innodb_log_files_in_group"].Source != "cluster-level" {
		t.Fatalf("preserved %+v", facts.Preserved)
	}

	s.dbConfigResult.Store(&configurator.DBConfigResult{Series: "MariaDB 11.4",
		PreservedLeftOut: map[string]configurator.PreservedValue{"innodb_log_files_in_group": facts.Preserved["innodb_log_files_in_group"]}})
	cl.assertConfigSeriesStates()
	states := openStates(cl.ConfigStateMachine)
	for _, want := range []string{"WARN0394", "innodb_log_files_in_group (cluster-level)", "WARN0395", "MariaDB 11.4 names: innodb_buffer_pool_size"} {
		if !strings.Contains(states, want) {
			t.Errorf("missing %q in\n%s", want, states)
		}
	}
	if strings.Contains(states, "CINF0045") {
		t.Errorf("a series with a list: no CINF0045\n%s", states)
	}

	cl.ConfigStateMachine.Init()
	s.dbConfigResult.Store(&configurator.DBConfigResult{Series: "Percona 8.0", NoList: true})
	cl.assertConfigSeriesStates()
	if states := openStates(cl.ConfigStateMachine); !strings.Contains(states, "CINF0045") || !strings.Contains(states, "no option list for Percona 8.0") {
		t.Errorf("no list: CINF0045 expected\n%s", states)
	}

	// prov-db-config-series-filter off: no series state
	cl.Conf.ProvDBConfigSeriesFilter = false
	cl.ConfigStateMachine.Init()
	cl.assertConfigSeriesStates()
	if states := openStates(cl.ConfigStateMachine); states != "" {
		t.Errorf("filter off: no series state expected\n%s", states)
	}
}

// A plugin's option the server's check marked unknown (server_audit_file_path) is not a miss of
// the list when the server reports none of the plugin's options (the plugin is not loaded: the
// capture loaded it, the server does not): no WARN0395; with the plugin loaded, it is one.
func TestConfigSeriesListMissedPluginOptions(t *testing.T) {
	cl := &Cluster{Conf: &config.Config{ProvDBConfig: true, ProvDBConfigSeriesFilter: true}, Name: "c1", ConfigStateMachine: new(state.StateMachine)}
	v, _ := version.NewVersionFromString("MariaDB", "11.8.2")
	s := &ServerMonitor{URL: "db1:3306", Id: "db1", ClusterGroup: cl, VariablesMap: config.NewVariablesMap(), Observation: rdbms.Observation{DBVersion: v}}
	set := func(name string, f func(*config.VariableState)) {
		vs := config.NewVariableState(name)
		f(vs)
		s.VariablesMap.Set(name, vs)
	}
	unknown := func(vs *config.VariableState) {
		vs.SetConfigValue("x")
		vs.SetPreservedValue("x")
		vs.PreservedSource = "unknown-variable"
	}
	set("server_id", func(vs *config.VariableState) { vs.SetRuntimeValue("1") })
	set("innodb_flush_log_at_trx_commit", func(vs *config.VariableState) { vs.SetRuntimeValue("1") })
	set("server_audit_file_path", unknown)
	set("innodb_buffer_pool_size", unknown)
	if got := strings.Join(s.seriesListMissed("MariaDB 11.8"), ","); got != "innodb_buffer_pool_size" {
		t.Fatalf("audit plugin not loaded: missed %q, want only innodb_buffer_pool_size", got)
	}
	set("server_audit_logging", func(vs *config.VariableState) { vs.SetRuntimeValue("OFF") })
	if got := strings.Join(s.seriesListMissed("MariaDB 11.8"), ","); got != "innodb_buffer_pool_size,server_audit_file_path" {
		t.Fatalf("audit plugin loaded: missed %q", got)
	}
}

// A server that never answered, deployed from an image whose tag names no version (latest): the
// series filter does not judge by the guessed version (no CINF0045 for "MariaDB 99.0"), and the
// configuration is rendered again once, when the monitor reads the version.
func TestConfigSeriesVersionGuessed(t *testing.T) {
	cl := &Cluster{Conf: &config.Config{ProvDBConfig: true, ProvDBConfigSeriesFilter: true}, Name: "c1", ConfigStateMachine: new(state.StateMachine)}
	cl.ConfigStateMachine.Init()
	placeholder, _ := version.NewMySQLVersion(serverVersionPlaceholder, "")
	s := &ServerMonitor{URL: "db1:3306", Id: "db1", ClusterGroup: cl, VariablesMap: config.NewVariablesMap(), DeployImageOverride: "mariadb:latest", Observation: rdbms.Observation{DBVersion: placeholder}}
	cl.Servers = []*ServerMonitor{s}
	if !s.dbConfigFacts().VersionGuessed {
		t.Fatal("mariadb:latest, never answered: the version is a guess")
	}
	s.DeployImageOverride = "mariadb:11.8.2"
	if s.dbConfigFacts().VersionGuessed {
		t.Fatal("mariadb:11.8.2: the version is the tag's, not a guess")
	}
	s.DeployImageOverride = "mariadb:latest"

	// the rendering of a guessed version: no version, no list asked for (configurator test)
	s.dbConfigResult.Store(&configurator.DBConfigResult{VersionUnknown: true})
	cl.assertConfigSeriesStates()
	if states := openStates(cl.ConfigStateMachine); strings.Contains(states, "CINF0045") {
		t.Fatalf("a guessed version: no CINF0045\n%s", states)
	}
	if s.claimRenderOnceVersionKnown() {
		t.Fatal("version still unknown: nothing to render again")
	}
	v, _ := version.NewVersionFromString("MariaDB", "11.8.2")
	s.DBVersion = v
	if s.dbConfigFacts().VersionGuessed {
		t.Fatal("version monitored: not a guess")
	}
	if !s.claimRenderOnceVersionKnown() {
		t.Fatal("version now known: the configuration is rendered again")
	}
	if s.claimRenderOnceVersionKnown() {
		t.Fatal("rendered again once only")
	}
	cl.Conf.ProvDBConfigSeriesFilter = false
	s.dbConfigResult.Store(&configurator.DBConfigResult{VersionUnknown: true})
	if s.claimRenderOnceVersionKnown() {
		t.Fatal("series filter off: no rendering again")
	}
}
