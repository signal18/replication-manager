// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"fmt"
	"sort"
	"strings"

	"github.com/signal18/replication-manager/cluster/configurator"
	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/state"
)

// Release-series option lists (#2696, configurator/db_variables.go): what the cluster gives the
// rendering of a server's configuration, and the config states of what it left out.

// dbConfigFacts is what the rendering of the server's configuration decides on: the options its
// config check found unknown (unknownConfigVariables), the options it reports, its preserved
// values (server-specific and cluster-level).
func (server *ServerMonitor) dbConfigFacts() *configurator.DBConfigFacts {
	facts := &configurator.DBConfigFacts{
		Unknown:   server.unknownConfigVariables(),
		Runtime:   map[string]bool{},
		Preserved: map[string]configurator.PreservedValue{},
	}
	if server.VariablesMap == nil {
		return facts
	}
	server.VariablesMap.Callback(func(key string, v *config.VariableState) bool {
		if v == nil {
			return true
		}
		name := config.NormalizeConfigVarName(strings.ToLower(key))
		if v.Runtime != nil {
			facts.Runtime[name] = true
		}
		if v.Preserved != nil && v.PreservedSource != "unknown-variable" && (v.PreservedPriority == 1 || v.PreservedPriority == 2) {
			facts.Preserved[name] = configurator.PreservedValue{Value: v.Preserved.String(), Source: v.PreservedSource, Priority: v.PreservedPriority}
		}
		return true
	})
	return facts
}

// assertConfigSeriesStates asserts, each tick (the config state machine is cleared every tick),
// while prov-db-config-series-filter is on, the config states of the last rendering of each server's configuration:
//   - CINF0045: its release series has no option list, the configuration is rendered unfiltered;
//   - WARN0394: a preserved value left out, the series does not know the option;
//   - WARN0395: options its own config check found unknown that the series' list names (the list
//     missed them: the check's marks still keep them out of the single file).
func (cluster *Cluster) assertConfigSeriesStates() {
	if cluster.ConfigStateMachine == nil || !cluster.Conf.ProvDBConfig || !cluster.Conf.ProvDBConfigSeriesFilter {
		return
	}
	for _, srv := range cluster.Servers {
		if srv == nil || srv.IsIgnored() {
			continue
		}
		r := srv.dbConfigResult.Load()
		if r == nil {
			continue
		}
		if r.NoList {
			cluster.ConfigStateMachine.AddState(state.BuildStateKey("CINF0045", srv.URL), state.State{ErrType: "INFO", ErrKey: "CINF0045", ErrFrom: "CONF", ServerUrl: srv.URL,
				ErrDesc: fmt.Sprintf(clusterError["CINF0045"], srv.URL, r.Series)})
		}
		names := make([]string, 0, len(r.PreservedLeftOut))
		for n := range r.PreservedLeftOut {
			names = append(names, n)
		}
		sort.Strings(names)
		for _, n := range names {
			cluster.ConfigStateMachine.AddState(state.BuildStateKey("WARN0394", srv.URL+"/"+n), state.State{ErrType: "WARNING", ErrKey: "WARN0394", ErrFrom: "CONF", ServerUrl: srv.URL,
				ErrDesc: fmt.Sprintf(clusterError["WARN0394"], srv.URL, n, r.PreservedLeftOut[n].Source, r.Series)})
		}
		if missed := srv.seriesListMissed(r.Series); len(missed) > 0 {
			cluster.ConfigStateMachine.AddState(state.BuildStateKey("WARN0395", srv.URL), state.State{ErrType: "WARNING", ErrKey: "WARN0395", ErrFrom: "CONF", ServerUrl: srv.URL,
				ErrDesc: fmt.Sprintf(clusterError["WARN0395"], srv.URL, r.Series, strings.Join(missed, ", "))})
		}
	}
}

// seriesListMissed: the options the server's config check marked unknown that its series' list
// names (sorted); none when the series has no list.
func (server *ServerMonitor) seriesListMissed(series string) []string {
	if series == "" {
		return nil
	}
	list, ok := configurator.SeriesVariables(server.configVersion())
	if !ok {
		return nil
	}
	var out []string
	for n := range server.unknownConfigVariables() {
		if list.Knows(n) {
			out = append(out, n)
		}
	}
	sort.Strings(out)
	return out
}
