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
		// a version guessed from a tag without one (latest) is not judged by: rendered as with no
		// version, again once the server answers (renderOnceVersionKnown)
		VersionGuessed: server.configVersionGuessed(),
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

// renderOnceVersionKnown renders the server's configuration again, once, when its last rendering
// had no version to judge by (a first render before the server answered: a replication-manager
// start, a first provision) and the monitor now has the server's version: the release-series
// filter applies from then on, with no wait for another trigger. Called by the refresh after the
// version is read; the rendering runs aside, the monitor tick never waits for it (F2).
func (server *ServerMonitor) renderOnceVersionKnown() {
	if !server.claimRenderOnceVersionKnown() {
		return
	}
	cluster := server.ClusterGroup
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Config of %s rendered before its version was known: rendered again for %s (#2696)", server.URL, configurator.SeriesName(server.DBVersion))
	go func() {
		defer cluster.LogPanicToFile("render-once-version-known")
		server.GetDatabaseConfig()
	}()
}

// claimRenderOnceVersionKnown says whether the configuration must be rendered again now that the
// version is known (renderOnceVersionKnown), and claims that rendering: the result is swapped for
// one that asks no more, so one refresh only renders it.
func (server *ServerMonitor) claimRenderOnceVersionKnown() bool {
	r := server.dbConfigResult.Load()
	if r == nil || !r.VersionUnknown || !server.hasMonitoredVersion() || server.IsIgnored() {
		return false
	}
	cluster := server.ClusterGroup
	if cluster == nil || cluster.Conf == nil || !cluster.Conf.ProvDBConfig || !cluster.Conf.ProvDBConfigSeriesFilter {
		return false
	}
	done := *r
	done.VersionUnknown = false
	return server.dbConfigResult.CompareAndSwap(r, &done)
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
// names (sorted); none when the series has no list. An option of a plugin the server does not
// load is not a miss of the list: the capture loads every plugin of the image, the server only
// its own. Such an option is one whose owner option (dbvariables.List.OwnerOption: server_audit
// of server_audit_file_path) the server reports none of the options of (no server_audit_*
// variable: the plugin is not loaded).
func (server *ServerMonitor) seriesListMissed(series string) []string {
	if series == "" {
		return nil
	}
	list, ok := configurator.SeriesVariables(server.configVersion())
	if !ok {
		return nil
	}
	var runtime []string
	if server.VariablesMap != nil {
		server.VariablesMap.Callback(func(key string, v *config.VariableState) bool {
			if v != nil && v.Runtime != nil {
				runtime = append(runtime, config.NormalizeConfigVarName(strings.ToLower(key)))
			}
			return true
		})
	}
	reportsOptionsOf := func(owner string) bool {
		for _, r := range runtime {
			if strings.HasPrefix(r, owner+"_") {
				return true
			}
		}
		return false
	}
	var out []string
	for n := range server.unknownConfigVariables() {
		if !list.Knows(n) {
			continue
		}
		if owner := list.OwnerOption(n); owner != "" && !reportsOptionsOf(owner) {
			continue // a plugin the server does not load
		}
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}
