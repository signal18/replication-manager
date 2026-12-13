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
	"sort"
	"strings"
	"time"

	log "github.com/sirupsen/logrus"
	"slices"

	"github.com/signal18/replication-manager/cluster/logplugin"
	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/graphite"
	"github.com/signal18/replication-manager/utils/s18log"
	"github.com/signal18/replication-manager/utils/state"
	"github.com/signal18/replication-manager/utils/version"
)

// graphiteHostname returns the metric-safe hostname for the server: the <host> of its
// mysql.<host>.* graphite series (srv_snd.go), published to the dashboard as
// graphiteHost (#2063). The only place it is computed.
func (server *ServerMonitor) graphiteHostname() string {
	if server.Variables == nil {
		return ""
	}
	replacer := strings.NewReplacer(
		"`", "", "?", "", " ", "_", ".", "-",
		"(", "-", ")", "-", "/", "_", "<", "-", "'", "-", `"`, "-",
	)
	return replacer.Replace(server.Variables.Get("HOSTNAME"))
}

// graphiteAPIURL returns the base URL of the carbon API, or "" when disabled.
func (cluster *Cluster) graphiteAPIURL() string {
	if !cluster.Conf.GraphiteMetrics {
		return ""
	}
	host := cluster.Conf.GraphiteCarbonHost
	if cluster.Conf.GraphiteEmbedded {
		host = "127.0.0.1"
	}
	return fmt.Sprintf("http://%s:%d", host, cluster.Conf.GraphiteCarbonApiPort)
}

// spikeCacheKey returns the map key for the per-plugin-per-server spike cache.
func spikeCacheKey(serverURL, pluginName string) string {
	return serverURL + ":" + pluginName
}

// RunLogPlugins evaluates every enabled plugin, injects Findings into the
// state machine, and queues synthetic graphite metrics for plugins that lack
// a native MySQL status metric for their dimension.
//
// Spike detection results are cached for SpikeCheckInterval (~60s) so graphite
// is not queried on every 5-second monitoring tick, preventing state machine
// churn from slightly varying sigma values.
//
// Logging is suppressed for findings already open in the previous tick so the
// log is not flooded — only state transitions (new / resolved) produce a WARN.
func (server *ServerMonitor) RunLogPlugins(spikeCache map[string]*logplugin.SpikeCache, score *SecurityScore) {
	cluster := server.ClusterGroup
	apiURL := cluster.graphiteAPIURL()
	hostname := server.graphiteHostname()

	// Lazy init in case cluster was loaded from saved state without init
	if cluster.pluginRegistry == nil {
		cluster.pluginRegistry = logplugin.NewRegistry()
	}

	// monitoringFlags is a snapshot of monitoring-* config keys for this server,
	// passed to the prerequisite checker so plugins can declare their dependencies
	// without importing the cluster config package.
	monitoringFlags := buildMonitoringFlags(cluster, server)

	commercialAllowed := cluster.Conf.CommercialPluginsAllowed()
	for _, p := range cluster.pluginRegistry.All() {
		// the built-in enterprise-* plugins and the external ones of enterprise tier are commercial:
		// run only with a licence of the instance (T34); not run otherwise, GWARN031 says why
		mp, hasManifest := p.(logplugin.LogPluginWithManifest)
		if (logplugin.IsCommercialBuiltin(p.Name()) || hasManifest && logplugin.IsCommercialExternal(p.Name(), mp.Manifest())) && !commercialAllowed {
			continue
		}
		cacheKey := spikeCacheKey(server.URL, p.Name())
		// Allocate a cache entry on first use so DetectSpike can write back into it.
		if spikeCache[cacheKey] == nil {
			spikeCache[cacheKey] = &logplugin.SpikeCache{}
		}
		src := logplugin.LogSource{
			ServerURL:        server.URL,
			ErrorLog:         snapshotHttpLog(&server.ErrorLog),
			SqlErrorLog:      snapshotHttpLog(&server.SqlErrorLog),
			SlowLog:          snapshotSlowLog(&server.SlowLog),
			AuditLog:         snapshotHttpLog(&server.AuditLog),
			Config:           resolvePluginConfig(cluster, p.Name()),
			GraphiteAPIURL:   apiURL,
			GraphiteHostname: hostname,
			SpikeCache:       spikeCache[cacheKey],
			PFSQueries:       snapshotPFSQueries(server),
			PFSLastTruncate:  server.PFSLastSnapshot,
			PFSExplainCount:  snapshotPFSExplainCount(server),
			PFSExplainPlans:  snapshotPFSExplainPlans(server),
			ProcessList:      snapshotProcessList(server),
			MetaDataLocks:    snapshotMetaDataLocks(server),
			BinlogEvents:     snapshotBinlogEvents(server),
			Jobs:             snapshotJobs(server),
			ServerVersion:    snapshotServerVersion(server),
			ServerVariables:  snapshotServerVariables(server),
			ServerStatus:     snapshotServerStatus(server),
			DatabaseUsers:    snapshotDatabaseUsers(server),
			ClusterContext:   buildClusterContext(cluster, server),
			PluginDataDir:    cluster.Conf.ShareDir + "/plugins/data",
		}
		// Schema dictionary snapshot rides only on the master request to keep
		// per-tick payloads flat across replicas.
		if m := cluster.GetMaster(); m != nil && server.URL == m.URL {
			src.Tables = cluster.getSchemaWireTables()
		}
		if !src.IsEnabled() {
			// Plugin type is not known yet (Evaluate hasn't run), so we cannot
			// route this to the correct dedicated log. Drop silently — a disabled
			// plugin fires every tick for every server and must not flood the HA
			// cluster log. Diagnose disabled plugins via the plugin config, not logs.
			continue
		}

		// Check prerequisites: if the plugin declares required monitoring feeds
		// and any are disabled, raise WARN0312 and skip Evaluate so findings are
		// not silently absent.
		if pp, ok := p.(logplugin.LogPluginWithPrerequisites); ok {
			missingFeed := false
			for _, prereq := range pp.Prerequisites() {
				if enabled, known := monitoringFlags[prereq.ConfigKey]; known && !enabled {
					compositeKey := fmt.Sprintf("%s@%s", logplugin.ErrKeyMissingMonitoringFeed, server.URL)
					if !cluster.SecurityStateMachine.IsInState(compositeKey) {
						cluster.LogModulePrintf(
							cluster.Conf.Verbose,
							config.ConstLogModPlugin,
							config.LvlWarn,
							"[logplugin:%s] %s on server %s: plugin enabled but monitoring feed disabled — %s (set %s=true)",
							p.Name(), logplugin.ErrKeyMissingMonitoringFeed, server.URL,
							prereq.Description, prereq.ConfigKey,
						)
					}
					// Route WARN0312 to SecurityStateMachine — it originates from a security/binlog
					// plugin, not from HA topology monitoring, so it must not pollute HA state.
					cluster.SecurityStateMachine.AddState(compositeKey, state.State{
						ErrType:   "WARNING",
						ErrKey:    logplugin.ErrKeyMissingMonitoringFeed,
						ErrDesc:   fmt.Sprintf("plugin %s is enabled but required monitoring feed is disabled: %s (set %s=true)", p.Name(), prereq.Description, prereq.ConfigKey),
						ErrFrom:   "PLUGIN",
						ServerUrl: server.URL,
					})
					missingFeed = true
				}
			}
			if missingFeed {
				continue
			}
		}

		result := p.Evaluate(src)

		// Cloud18 enterprise licence (#2309): the signed plugin-licence is the sole authority on
		// expiry — its date is baked in at build and the ed25519 signature covers the binary, so it
		// is unforgeable (neither the client config nor a hex-edit of the date can move it). Drive
		// the cluster's expired flag from its ERR00122 finding, re-evaluated each time it runs. The
		// flag gates the passive node's tick (cluster.Run) and the active's arbitration
		// (isActiveArbitration). A paused passive stops re-evaluating; renewal lifts it via the
		// license-pull path (clearLicenseExpiredOnPull), not the tick.
		if p.Name() == "plugin-licence" {
			expired := false
			for _, f := range result.Findings {
				if f.ErrKey == "ERR00122" {
					expired = true
					break
				}
			}
			cluster.SetLicenseExpired(expired)
		}

		// Determine result type for log routing.
		// isSecurityPlugin covers score plugins AND pure-security plugins
		// (hardening, local-infile, no-password-user, weak-auth) that emit
		// SeveritySecurity findings but carry no ScoreChecks.
		isSecurityPlugin := len(result.ScoreChecks) > 0
		isWorkloadPlugin := false
		isSchemaPlugin := false
		for _, f := range result.Findings {
			switch f.Severity {
			case logplugin.SeveritySecurity:
				isSecurityPlugin = true
			case logplugin.SeverityWorkload:
				isWorkloadPlugin = true
			case logplugin.SeveritySchema:
				isSchemaPlugin = true
			}
		}
		// When the plugin is compliant (zero findings, no ScoreChecks), fall back
		// to its declared default severity so debug messages still route to the
		// correct dedicated log rather than the main cluster log.
		if !isSecurityPlugin && !isWorkloadPlugin && !isSchemaPlugin {
			if ps, ok := p.(logplugin.LogPluginWithDefaultSeverity); ok {
				switch ps.DefaultSeverity() {
				case logplugin.SeveritySecurity:
					isSecurityPlugin = true
				case logplugin.SeverityWorkload:
					isWorkloadPlugin = true
				case logplugin.SeveritySchema:
					isSchemaPlugin = true
				}
			}
		}

		// DBVersion debug: routed to the dedicated security/workload/schema log
		// only. Never falls back to the main cluster log — debug plugin
		// diagnostics must not mix with HA operational logs.
		sv := src.ServerVersion
		dbvMsg := fmt.Sprintf("[logplugin:%s] server=%s DBVersion flavor=%q major=%d minor=%d release=%d variables=%d",
			p.Name(), server.URL, sv.Flavor, sv.Major, sv.Minor, sv.Release, len(src.ServerVariables))
		if isSecurityPlugin {
			cluster.logPluginDebugSec(p.Name(), dbvMsg)
		} else if isWorkloadPlugin {
			cluster.logPluginDebugWork(p.Name(), dbvMsg)
		} else if isSchemaPlugin {
			cluster.logPluginDebugSchema(p.Name(), dbvMsg)
		}

		// Send synthetic graphite metric if the plugin produced one.
		// This ensures history accumulates even before any spike is detected.
		if result.MetricName != "" && cluster.CanSendGraphiteMetrics() && cluster.ClusterGraphite != nil {
			m := graphite.NewMetric(
				result.MetricName,
				fmt.Sprintf("%d", result.CurrentCount),
				time.Now().Unix(),
			)
			cluster.ClusterGraphite.AddMetrics([]graphite.Metric{m})
			gMsg := fmt.Sprintf("[logplugin:%s] queued graphite metric %s=%d",
				p.Name(), result.MetricName, result.CurrentCount)
			if isSecurityPlugin {
				cluster.logPluginDebugSec(p.Name(), gMsg)
			} else if isWorkloadPlugin {
				cluster.logPluginDebugWork(p.Name(), gMsg)
			} else if isSchemaPlugin {
				cluster.logPluginDebugSchema(p.Name(), gMsg)
			}
			// HA/operational plugins with graphite metrics keep their debug in the main log.
		}

		for _, f := range result.Findings {
			st := f.ToState("PLUGIN")
			st.ServerUrl = server.URL
			compositeKey := fmt.Sprintf("%s@%s", f.ErrKey, server.URL)

			if f.Severity == logplugin.SeverityWorkload && f.Count > 0 && strings.HasPrefix(f.ErrKey, "WTAG") {
				prev := cluster.wtagCounters[f.ErrKey]
				prev[0] += f.Count
				prev[1] += f.Total
				cluster.wtagCounters[f.ErrKey] = prev
			}

			// the domain, when the finding names one, decides the state machine (#2022)
			isConfig := f.Domain == logplugin.DomainConfig
			isSecurity := !isConfig && f.Severity == logplugin.SeveritySecurity
			isWorkload := !isConfig && f.Severity == logplugin.SeverityWorkload
			isSchema := !isConfig && f.Severity == logplugin.SeveritySchema

			var sm *state.StateMachine
			switch {
			case isConfig:
				sm = cluster.ConfigStateMachine
			case isSecurity:
				sm = cluster.SecurityStateMachine
			case isWorkload:
				sm = cluster.WorkloadStateMachine
			case isSchema:
				sm = cluster.SchemaStateMachine
			default:
				sm = cluster.StateMachine
			}

			if !sm.IsInState(compositeKey) {
				fields := log.Fields{
					"plugin": p.Name(),
					"server": server.URL,
					"errkey": f.ErrKey,
				}
				switch {
				case isConfig:
					// Config findings: the config pill (ConfigStateMachine); no dedicated
					// config log yet, the plugin module of the cluster log carries the line.
					cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModPlugin,
						config.LvlWarn, "[config:%s] %s on server %s: %s",
						p.Name(), f.ErrKey, server.URL, f.Description)
				case isSecurity:
					// Security findings go exclusively to security.log + LogSecurity HTTP buffer.
					// Fall back to main log only when the dedicated logger is not configured.
					cluster.LogSecurity.Add(s18log.HttpMessage{
						Group:     cluster.Name,
						Level:     "WARN",
						Timestamp: time.Now().Format("2006/01/02 15:04:05"),
						Text:      fmt.Sprintf("[%s] %s %s: %s", p.Name(), f.ErrKey, server.URL, f.Description),
						Module:    config.ConstLogModPlugin,
					})
					if cluster.SecurityLogrus != nil {
						cluster.SecurityLogrus.WithFields(fields).Warn(f.Description)
					} else {
						cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModPlugin,
							config.LvlInfo, "[security:%s] %s on server %s: %s",
							p.Name(), f.ErrKey, server.URL, f.Description)
					}
				case isWorkload:
					// Workload findings go exclusively to workload.log + LogWorkload HTTP buffer.
					// Fall back to main log only when the dedicated logger is not configured.
					cluster.LogWorkload.Add(s18log.HttpMessage{
						Group:     cluster.Name,
						Level:     "WARN",
						Timestamp: time.Now().Format("2006/01/02 15:04:05"),
						Text:      fmt.Sprintf("[%s] %s %s: %s", p.Name(), f.ErrKey, server.URL, f.Description),
						Module:    config.ConstLogModPlugin,
					})
					if cluster.WorkloadLogrus != nil {
						cluster.WorkloadLogrus.WithFields(fields).Warn(f.Description)
					} else {
						cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModPlugin,
							config.LvlWarn, "[workload:%s] %s on server %s: %s",
							p.Name(), f.ErrKey, server.URL, f.Description)
					}
				case isSchema:
					// Schema advisory findings go exclusively to schema.log + LogSchema HTTP buffer.
					cluster.LogSchema.Add(s18log.HttpMessage{
						Group:     cluster.Name,
						Level:     "WARN",
						Timestamp: time.Now().Format("2006/01/02 15:04:05"),
						Text:      fmt.Sprintf("[%s] %s %s: %s", p.Name(), f.ErrKey, server.URL, f.Description),
						Module:    config.ConstLogModPlugin,
					})
					if cluster.SchemaLogrus != nil {
						cluster.SchemaLogrus.WithFields(fields).Warn(f.Description)
					} else {
						cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModPlugin,
							config.LvlInfo, "[schema:%s] %s on server %s: %s",
							p.Name(), f.ErrKey, server.URL, f.Description)
					}
				default:
					// HA/operational findings stay in the main log.
					cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModPlugin,
						config.LvlWarn, "[logplugin:%s] %s on server %s: %s",
						p.Name(), f.ErrKey, server.URL, f.Description)
				}
			} else {
				stillMsg := fmt.Sprintf("[logplugin:%s] %s still open on server %s", p.Name(), f.ErrKey, server.URL)
				if isSecurity {
					cluster.logPluginDebugSec(p.Name(), stillMsg)
				} else if isWorkload {
					cluster.logPluginDebugWork(p.Name(), stillMsg)
				} else if isSchema {
					cluster.logPluginDebugSchema(p.Name(), stillMsg)
				} else {
					cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModPlugin, config.LvlDbg, "%s", stillMsg)
				}
			}
			sm.AddState(compositeKey, st)
			if !isConfig && !isSecurity && !isWorkload && !isSchema {
				cluster.SetState(f.ErrKey, st)
			}
		}

		// Apply compliance score checks from score plugins.
		// Score checks are always security-related → route debug to security.log only.
		for _, sc := range result.ScoreChecks {
			cluster.logPluginDebugSec(p.Name(), fmt.Sprintf(
				"[logplugin:%s] server=%s score_check tag=%s pass=%v detail=%q",
				p.Name(), server.URL, sc.Tag, sc.Pass, sc.Detail))
			score.ApplyCheck(sc.Tag, sc.Pass)
		}

		cache := spikeCache[cacheKey]
		if cache != nil && cache.IsHeld() {
			hasSpikeInFindings := false
			for _, f := range result.Findings {
				if f.ErrKey == "WARN0205" {
					hasSpikeInFindings = true
					break
				}
			}
			if !hasSpikeInFindings {
				cluster.WorkloadStateMachine.PreserveState("WARN0205")
				cluster.logPluginDebugWork(p.Name(), fmt.Sprintf(
					"[logplugin:%s] WARN0205 held for server %s (%.0fs remaining)",
					p.Name(), server.URL,
					logplugin.SpikeHoldDuration.Seconds()-time.Since(cache.OpenedAt).Seconds()))
			}
		}

		// No findings is the normal state — nothing to log
	}
}

func resolvePluginConfig(cluster *Cluster, pluginName string) map[string]string {
	var out map[string]string
	if cluster.Conf.PluginConfig != nil {
		if src, ok := cluster.Conf.PluginConfig[pluginName]; ok && len(src) > 0 {
			out = make(map[string]string, len(src)+1)
			for k, v := range src {
				out[k] = v
			}
		}
	}
	// Inject cluster-level config keys that plugins may need without
	// duplicating them into a separate struct field.
	if cluster.Conf.Cloud18SubscriptionPlan != "" {
		if out == nil {
			out = make(map[string]string, 1)
		}
		out["cloud18-subscription-plan"] = cluster.Conf.Cloud18SubscriptionPlan
	}
	return out
}

func snapshotHttpLog(log *s18log.HttpLog) []s18log.HttpMessage {
	log.L.Lock()
	defer log.L.Unlock()
	out := make([]s18log.HttpMessage, 0, len(log.Buffer))
	for _, m := range log.Buffer {
		if m.Text != "" {
			out = append(out, m)
		}
	}
	return out
}

func snapshotSlowLog(sl *s18log.SlowLog) []logplugin.StdioSlowMsg {
	sl.L.Lock()
	defer sl.L.Unlock()
	out := make([]logplugin.StdioSlowMsg, 0, len(sl.Buffer))
	for _, m := range sl.Buffer {
		if m.Query == "" {
			continue
		}
		out = append(out, logplugin.StdioSlowMsg{
			Timestamp:     m.Timestamp,
			Query:         m.Query,
			User:          m.User,
			Host:          m.Host,
			Db:            m.Db,
			TimeMetrics:   m.TimeMetrics,
			NumberMetrics: m.NumberMetrics,
		})
	}
	return out
}

// RefreshSchemaWireTables rebuilds the wire v3/v4 Tables snapshot handed to
// schema plugins. Called when the schema monitor refreshes the master table
// dictionary (daily cron by default, plus boot and on-demand runs).
func (cluster *Cluster) RefreshSchemaWireTables() {
	master := cluster.GetMaster()
	if master == nil || master.DictTables == nil {
		return
	}
	dict := master.DictTables.ToNewMap()
	tables := make([]logplugin.StdioTable, 0, len(dict))
	for _, t := range dict {
		wt := logplugin.StdioTable{
			Schema:        t.TableSchema,
			Name:          t.TableName,
			Engine:        t.Engine,
			RowFormat:     t.RowFormat,
			Rows:          t.TableRows,
			DataLength:    t.DataLength,
			AvgRowLength:  t.AvgRowLength,
			IndexLength:   t.IndexLength,
			AutoIncrement: t.AutoIncrement,
		}
		// Wire v4: indexes (information_schema.STATISTICS, needs monitoring-schema-indexes)
		// for plugin-schema-duplicate-index, in SEQ_IN_INDEX order as dbhelper loads them.
		for _, ix := range t.TableIndexes {
			wi := logplugin.StdioTableIndex{
				Name:    ix.Name,
				Unique:  ix.Unique,
				Primary: ix.Name == "PRIMARY",
				Type:    ix.Type,
			}
			for _, ic := range ix.Columns {
				c := logplugin.StdioIndexColumn{Name: ic.Name}
				if ic.Prefix != nil {
					c.SubPart = int(*ic.Prefix)
				}
				wi.Columns = append(wi.Columns, c)
			}
			wt.Indexes = append(wt.Indexes, wi)
		}
		for _, c := range t.TableColumns {
			col := logplugin.StdioTableColumn{
				Name:          c.Name,
				Type:          c.Type,
				Nullable:      c.Nullable,
				Compressed:    c.Compressed,
				AvgByteLength: c.AvgByteLength,
				Extra:         c.Extra,
			}
			if c.Charset != nil {
				col.Charset = *c.Charset
			}
			if c.Collation != nil {
				col.Collation = *c.Collation
			}
			wt.Columns = append(wt.Columns, col)
		}
		tables = append(tables, wt)
	}
	cluster.schemaWireLock.Lock()
	cluster.schemaWireTables = tables
	cluster.schemaWireLock.Unlock()
}

func (cluster *Cluster) getSchemaWireTables() []logplugin.StdioTable {
	cluster.schemaWireLock.RLock()
	defer cluster.schemaWireLock.RUnlock()
	return cluster.schemaWireTables
}

// assertDomainObservabilityStates keeps every domain state machine
// self-documenting: when a domain cannot fully report, a standing INFO
// explains why — not registered on Cloud18 (CINF0001), no plugin of the type
// loaded (CINF0002), or a gating variable turned off (CINF0003). Asserted on
// every tick so the states resolve as soon as the capability appears; an
// empty badge then always means "monitored and healthy", never "blind".
func (cluster *Cluster) assertDomainObservabilityStates() {
	registered := cluster.cloud18Registered()

	countPluginsOfType := func(domain string) int {
		if cluster.pluginRegistry == nil {
			return 0
		}
		n := 0
		for _, p := range cluster.pluginRegistry.All() {
			if strings.Contains(p.Name(), domain) {
				n++
			}
		}
		return n
	}

	domains := []struct {
		name string
		sm   *state.StateMachine
		gate string // gating variable currently off; empty when enabled
	}{
		{"security", cluster.SecurityStateMachine, map[bool]string{true: "", false: "log-plugin"}[cluster.Conf.LogPlugin]},
		{"workload", cluster.WorkloadStateMachine, map[bool]string{true: "", false: "log-plugin"}[cluster.Conf.LogPlugin]},
		{"schema", cluster.SchemaStateMachine, map[bool]string{true: "", false: "log-plugin"}[cluster.Conf.LogPlugin]},
		{"config", cluster.ConfigStateMachine, map[bool]string{true: "", false: "log-plugin"}[cluster.Conf.LogPlugin]},
	}
	for _, d := range domains {
		if d.sm == nil {
			continue
		}
		if !registered {
			d.sm.AddState("CINF0001@"+d.name, state.State{ErrType: "INFO", ErrKey: "CINF0001", ErrDesc: fmt.Sprintf(clusterError["CINF0001"], d.name), ErrFrom: "PLUGIN"})
		}
		if n := countPluginsOfType(d.name); n == 0 {
			d.sm.AddState("CINF0002@"+d.name, state.State{ErrType: "INFO", ErrKey: "CINF0002", ErrDesc: fmt.Sprintf(clusterError["CINF0002"], d.name), ErrFrom: "PLUGIN"})
		} else {
			d.sm.AddState("CINF0004@"+d.name, state.State{ErrType: "INFO", ErrKey: "CINF0004", ErrDesc: fmt.Sprintf(clusterError["CINF0004"], n, d.name), ErrFrom: "PLUGIN"})
		}
		if d.gate != "" {
			d.sm.AddState("CINF0003@"+d.name, state.State{ErrType: "INFO", ErrKey: "CINF0003", ErrDesc: fmt.Sprintf(clusterError["CINF0003"], d.name, d.gate), ErrFrom: "PLUGIN"})
		}
	}
	// Configurator disabled: config tracking/deployment to databases is off.
	if !cluster.Conf.ProvDBConfig && cluster.ConfigStateMachine != nil {
		cluster.ConfigStateMachine.AddState("CINF0003@config-configurator", state.State{ErrType: "INFO", ErrKey: "CINF0003", ErrDesc: fmt.Sprintf(clusterError["CINF0003"], "configurator", "prov-db-config"), ErrFrom: "CONFIG"})
	}
	// Configurator vs production drift. Per variable, the configurator output
	// (dummy.cnf) is compared to the config running in production (current.cnf,
	// shipped back from the node by dbjobs). Two distinct situations:
	// WARN0180 — the node never reported a deployed config (dbjobs never ran
	// or config was never applied); WARN0179 — a deployed config exists but
	// differs (dbjobs has not applied the latest output, or out-of-band edit).
	// States carry server names only — the full variable diff is rendered in
	// the database configurator view and must never bloat a state description.
	// The flags live on the ServerMonitor object, which is recreated on config
	// reload / plan change and only meaningful after its first Refresh —
	// preserve both states until every server has been monitored at least
	// once so reloads (frequent on git-sync standbys) do not flap them.
	if cluster.ConfigStateMachine != nil && cluster.Conf.ProvDBConfig {
		ready := true
		for _, srv := range cluster.Servers {
			if srv != nil && srv.MonitorTime == 0 {
				ready = false
				break
			}
		}
		if !ready {
			cluster.ConfigStateMachine.PreserveState("WARN0179", "WARN0180")
		} else {
			var drift, undeployed []string
			for _, srv := range cluster.Servers {
				if srv == nil || srv.VariablesMap == nil || !srv.VariablesMap.HasConfigValues() {
					continue
				}
				if !srv.VariablesMap.HasDeployedValues() {
					undeployed = append(undeployed, srv.URL)
				} else if srv.HasConfigDiff {
					drift = append(drift, srv.URL)
				}
			}
			if len(undeployed) > 0 {
				cluster.ConfigStateMachine.AddState("WARN0180", state.State{ErrType: "WARNING", ErrKey: "WARN0180", ErrDesc: fmt.Sprintf(clusterError["WARN0180"], len(undeployed), strings.Join(undeployed, ", ")), ErrFrom: "CONFIG"})
			}
			if len(drift) > 0 {
				cluster.ConfigStateMachine.AddState("WARN0179", state.State{ErrType: "WARNING", ErrKey: "WARN0179", ErrDesc: fmt.Sprintf(clusterError["WARN0179"], len(drift), strings.Join(drift, ", ")), ErrFrom: "CONFIG"})
			}
		}
	}
	// Config domain: databases with pending configuration changes (config
	// cookie waiting to be applied, or restart required to activate it).
	if cluster.ConfigStateMachine != nil {
		var pending []string
		for _, srv := range cluster.Servers {
			if srv == nil {
				continue
			}
			if srv.HasConfigCookie() || srv.HasRestartCookie() {
				pending = append(pending, srv.URL)
			}
		}
		if len(pending) > 0 {
			sort.Strings(pending)
			cluster.ConfigStateMachine.AddState("WARN0177", state.State{ErrType: "WARNING", ErrKey: "WARN0177", ErrDesc: fmt.Sprintf(clusterError["WARN0177"], len(pending), strings.Join(pending, ", ")), ErrFrom: "CONFIG"})
		}
	}
	// Config domain: servers whose last logical backup failed (the scheduler showed the
	// job in error and nothing else said so), ERR00118, and servers whose last backup run,
	// physical or logical, ended without a valid artifact and is not reported by ERR00118
	// already, WARN0366 (#2557). Asserted every tick, so a later backup ended OK closes them.
	if cluster.ConfigStateMachine != nil {
		for _, srv := range cluster.Servers {
			if srv == nil {
				continue
			}
			if t := srv.LastFailedLogicalBackup(); t != nil {
				// the head says what failed, the tail carries the tool's last words
				reason := boundedBackupReason(t.Result)
				cluster.ConfigStateMachine.AddState(state.BuildStateKey("ERR00118", srv.URL), state.State{ErrType: "ERROR", ErrKey: "ERR00118",
					ErrDesc: fmt.Sprintf(clusterError["ERR00118"], srv.URL, t.Task, time.Unix(t.End, 0).UTC().Format("2006-01-02 15:04:05"), reason), ErrFrom: "CONFIG", ServerUrl: srv.URL})
			}
			if t := srv.LastFailedBackup(); t != nil {
				cluster.ConfigStateMachine.AddState(state.BuildStateKey("WARN0366", srv.URL), state.State{ErrType: "WARNING", ErrKey: "WARN0366",
					ErrDesc: failedBackupText(srv, t), ErrFrom: "CONFIG", ServerUrl: srv.URL})
			}
		}
	}
	// Schema monitor lifecycle tags: next scheduled run and in-progress runs.
	if cluster.SchemaStateMachine != nil {
		if cluster.StateMachine != nil && cluster.StateMachine.IsInSchemaMonitor() {
			cluster.SchemaStateMachine.AddState("CINF0006@schema", state.State{ErrType: "INFO", ErrKey: "CINF0006", ErrDesc: clusterError["CINF0006"], ErrFrom: "PLUGIN"})
		}
		if cluster.Conf.MonitorSchemaChange && cluster.Conf.MonitorSchemaScheduler {
			if e := cluster.GetSchedule("monitorschema"); e != nil && e.Schedule != nil {
				next := e.Schedule.Next(time.Now()).Format("2006-01-02 15:04:05")
				cluster.SchemaStateMachine.AddState("CINF0005@schema", state.State{ErrType: "INFO", ErrKey: "CINF0005", ErrDesc: fmt.Sprintf(clusterError["CINF0005"], next), ErrFrom: "PLUGIN"})
			}
		}
	}
	// Schema plugins additionally need the schema monitor to feed the
	// table dictionary snapshot.
	if cluster.Conf.LogPlugin && !cluster.Conf.MonitorSchemaChange && cluster.SchemaStateMachine != nil {
		cluster.SchemaStateMachine.AddState("CINF0003@schema-dictionary", state.State{ErrType: "INFO", ErrKey: "CINF0003", ErrDesc: fmt.Sprintf(clusterError["CINF0003"], "schema dictionary", "monitoring-schema-change"), ErrFrom: "PLUGIN"})
	}
	// Workload spike detection additionally needs graphite metrics.
	if cluster.Conf.LogPlugin && !cluster.Conf.GraphiteMetrics && cluster.WorkloadStateMachine != nil {
		cluster.WorkloadStateMachine.AddState("CINF0003@workload-spikes", state.State{ErrType: "INFO", ErrKey: "CINF0003", ErrDesc: fmt.Sprintf(clusterError["CINF0003"], "workload spike", "graphite-metrics"), ErrFrom: "PLUGIN"})
	}
}

// checkResourceScaleWorkloadStates surfaces the per-server resource scale DECISIONS
// (CanScaleConfigInPlan / CanScalePlan) as workload states, so they appear in the Workload pill
// and modal -- no new GUI. It rides the monitor-loop state lifecycle (the WorkloadStateMachine is
// cleared each cycle and re-populated here + by the plugin states). INFO for routine in-plan
// resource scaling and the cap-down opportunity; WARNING for a plan cap-UP (commercial -- the
// client is at the plan cap and should raise it). Purely state -- it triggers no resize.
func (cluster *Cluster) checkResourceScaleWorkloadStates() {
	sm := cluster.WorkloadStateMachine
	if sm == nil || cluster.Conf.ProvDBResourceAlign == config.ConstResourceAlignOff {
		return
	}
	// window = the sustain-duration parameter that gates this decision -- named in the message
	// (with its value) so the operator sees exactly what triggered the state and what to tune.
	add := func(code, errType, url string, axes []string, window string) {
		if len(axes) == 0 {
			return
		}
		sm.AddState(code+"@"+url, state.State{
			ErrType:   errType,
			ErrKey:    code,
			ErrDesc:   fmt.Sprintf(clusterError[code], url, strings.Join(axes, ","), window),
			ErrFrom:   "WORKLOAD",
			ServerUrl: url,
		})
	}
	// A refused over-plan step is an ERROR: the client's resources cannot follow the load and
	// nothing will change until the budget, the pool or the plan does. Cluster-wide (the step
	// is symmetric), keyed on the cluster so it stands as one state, not one per server.
	if r := cluster.ResourceGrowRefused; r != nil {
		sm.AddState("ERR00112@"+cluster.Name, state.State{
			ErrType: "ERROR",
			ErrKey:  "ERR00112",
			ErrDesc: fmt.Sprintf(clusterError["ERR00112"], cluster.Name, r.Axis, r.From, r.To, r.TargetDbu, r.Reason),
			ErrFrom: "WORKLOAD",
		})
	}
	for _, srv := range cluster.Servers {
		if srv == nil || srv.IsDown() {
			continue
		}
		if q := srv.DiskQuotaAbove; q != nil {
			sm.AddState("WARN0221@"+srv.URL, state.State{
				ErrType:   "WARNING",
				ErrKey:    "WARN0221",
				ErrDesc:   fmt.Sprintf(clusterError["WARN0221"], srv.URL, humanBytes(q.VolumeBytes), q.DeclaredGB),
				ErrFrom:   "WORKLOAD",
				ServerUrl: srv.URL,
			})
		}
		if r := srv.DiskResizeRefused; r != nil {
			sm.AddState("WARN0226@"+srv.URL, state.State{
				ErrType:   "WARNING",
				ErrKey:    "WARN0226",
				ErrDesc:   fmt.Sprintf(clusterError["WARN0226"], srv.URL, r.From, r.To, r.Reason),
				ErrFrom:   "WORKLOAD",
				ServerUrl: srv.URL,
			})
		}
		add("CINF0007", "INFO", srv.URL, srv.CanScaleConfigInPlan(true), cluster.Conf.ScaleUpConfigInPlanSpeed)
		add("CINF0008", "INFO", srv.URL, srv.CanScaleConfigInPlan(false), cluster.Conf.ScaleDownConfigInPlanSpeed)
		add("WARN0213", "WARNING", srv.URL, srv.CanScalePlan(true), cluster.Conf.ScaleUpPlanSpeed)
		add("CINF0009", "INFO", srv.URL, srv.CanScalePlan(false), cluster.Conf.ScaleDownPlanSpeed)
	}
}

func (cluster *Cluster) CheckLogPlugins() {
	cluster.assertDomainObservabilityStates()
	cluster.checkResourceScaleWorkloadStates() // surface resource scale decisions in the Workload pill
	if !cluster.Conf.LogPlugin {
		// WARN0314 — plugins are present on disk but log-plugin is disabled.
		// Raise an advisory with a direct API link so the operator can enable
		// evaluation with one click from the dashboard.
		pluginDir := logplugin.PluginDir(cluster.WorkingDir)
		if hasExecutables(pluginDir) {
			apiLink := "/api/clusters/" + cluster.Name + "/settings/actions/switch/log-plugin"
			msg := fmt.Sprintf(
				"Plugin binaries are installed in %s but log-plugin is disabled. "+
					"Enable log-plugin to activate security and workload analysis. "+
					"API: %s",
				pluginDir, apiLink,
			)
			disabledState := state.State{
				ErrType:   "WARNING",
				ErrKey:    logplugin.ErrKeyLogPluginDisabled,
				ErrDesc:   msg,
				ErrFrom:   "PLUGIN",
				ServerUrl: "",
			}
			cluster.SecurityStateMachine.AddState(logplugin.ErrKeyLogPluginDisabled, disabledState)
			cluster.WorkloadStateMachine.AddState(logplugin.ErrKeyLogPluginDisabled, disabledState)
		}
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModPlugin, config.LvlDbg,
			"[logplugin] log-plugin=false — plugin evaluation disabled; set log-plugin=true to enable")
		// Flush state machines into the exported slices so the dashboard shows WARN0314.
		cluster.SecurityStates = cluster.SecurityStateMachine.GetOpenStates()
		cluster.SecurityRemediations = cluster.GetRemediationPlan()
		cluster.WorkloadStates = cluster.WorkloadStateMachine.GetOpenStates()
		cluster.WorkloadRemediations = cluster.GetWorkloadRemediationPlan()
		cluster.SchemaStates = cluster.SchemaStateMachine.GetOpenStates()
		cluster.assertToolsVersionsConfigState()
		cluster.checkReprovDynamicResource()
		cluster.checkAPITokenIssuers()
		cluster.ConfigStates = cluster.ConfigStateMachine.GetOpenStates()
		cluster.ConfigRemediations = cluster.GetConfigRemediationPlan()
		return
	}
	// Clear WARN0314 if log-plugin was just enabled.
	cluster.SecurityStateMachine.DeleteState(logplugin.ErrKeyLogPluginDisabled)
	cluster.WorkloadStateMachine.DeleteState(logplugin.ErrKeyLogPluginDisabled)
	// Accumulate the new security score into a local variable so the cluster-level
	// SecurityScore is never partially updated. The single assignment below is the
	// only moment readers can see the score change — no intermediate all-false flash.
	var newScore SecurityScore

	// Lazy init in case cluster was loaded from saved state without init
	if cluster.pluginSpikeCache == nil {
		cluster.pluginSpikeCache = make(map[string]*logplugin.SpikeCache)
	}
	cluster.wtagCounters = make(map[string][2]int64)
	if cluster.pluginRegistry == nil {
		cluster.pluginRegistry = logplugin.NewRegistry()
	}
	for _, server := range cluster.Servers {
		if server == nil || server.IsDown() || server.IsIgnored() {
			continue
		}
		// Refresh binlog QUERY events before running plugins that inspect them.
		// Only scan the master: replicas receive the same events via replication,
		// so scanning them would produce duplicate findings and waste connections.
		// Only the ACTIVE monitor scans (#1886): a standby never opens a replica
		// stream on the client's primary -- it watches, it does not consume.
		if m := cluster.GetMaster(); cluster.Conf.MonitorBinlogEvents && server.HaveBinlog && m != nil && server.URL == m.URL && cluster.IsActive() {
			server.ScanBinlogQueryEvents()
		} else {
			server.CloseBinlogEventSyncer()
		}
		server.RunLogPlugins(cluster.pluginSpikeCache, &newScore)
	}
	// Compute final score from all servers' aggregated checks, then publish atomically.
	newScore.Compute()
	cluster.SecurityScore = newScore

	if cluster.pluginRegistry.ExternalCount() == 0 {
		// WARN0313 — security machine: no external security plugins installed.
		// This is a genuine gap: built-in plugins do not cover security analysis.
		const secMsg = "No external security plugins are installed for this cluster. " +
			"Sign up at https://gitlab.signal18.io to access security and binlog analysis plugins. " +
			"Once registered, download plugins to the cluster plugin directory and reload."
		secState := state.State{
			ErrType:   "WARNING",
			ErrKey:    logplugin.ErrKeyNoExternalPlugins,
			ErrDesc:   secMsg,
			ErrFrom:   "PLUGIN",
			ServerUrl: "",
		}
		if !cluster.SecurityStateMachine.IsInState(logplugin.ErrKeyNoExternalPlugins) {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModPlugin, config.LvlWarn,
				"[logplugin] WARN0313: no external security plugins installed — register at https://gitlab.signal18.io")
		}
		cluster.SecurityStateMachine.AddState(logplugin.ErrKeyNoExternalPlugins, secState)

		// INFO0315 — workload machine: built-in workload plugins are already running
		// (error-log 24h, slow-query 24h, etc.).  External plugins add deeper spike
		// detection and regression analysis.  This is informational, not a warning.
		const wrkMsg = "Built-in workload analysis is active. " +
			"Additional workload plugins (spike detection, query regression, lock contention) " +
			"are available after signing up at https://gitlab.signal18.io."
		cluster.WorkloadStateMachine.AddState(logplugin.ErrKeyMoreWorkloadPlugins, state.State{
			ErrType:   "INFO",
			ErrKey:    logplugin.ErrKeyMoreWorkloadPlugins,
			ErrDesc:   wrkMsg,
			ErrFrom:   "PLUGIN",
			ServerUrl: "",
		})
	} else {
		// External plugins loaded — clear both advisory states.
		cluster.SecurityStateMachine.DeleteState(logplugin.ErrKeyNoExternalPlugins)
		cluster.WorkloadStateMachine.DeleteState(logplugin.ErrKeyMoreWorkloadPlugins)
	}

	// Snapshot states for the dashboard. CurState holds this tick's complete
	// set of findings from all servers. ClearState is intentionally NOT called
	// here — it is called in the main monitor loop after LogPrintAllWorkloadStates
	// / LogPrintAllSecurityStates so that OPENED/RESOLV diffs are computed
	// correctly before OldState is overwritten.
	cluster.SecurityStates = cluster.SecurityStateMachine.GetOpenStates()
	slices.SortStableFunc(cluster.SecurityStates, func(a, b state.State) int {
		ak, bk := a.ErrKey+"\x00"+a.ServerUrl, b.ErrKey+"\x00"+b.ServerUrl
		if ak < bk {
			return -1
		} else if ak > bk {
			return 1
		}
		return 0
	})
	// Keep the remediation plan in sync with SecurityStates so the dashboard can
	// render Fix buttons and option menus without a separate API call or any
	// duplicated auto-fixable / risk logic on the frontend.
	cluster.SecurityRemediations = cluster.GetRemediationPlan()
	cluster.WorkloadRemediations = cluster.GetWorkloadRemediationPlan()
	allWorkload := cluster.WorkloadStateMachine.GetOpenStates()
	seenTags := make(map[string]bool)
	workload := make([]state.State, 0, len(allWorkload))
	for _, s := range allWorkload {
		if strings.HasPrefix(s.ErrKey, "WTAG") {
			tagKey := s.ErrKey
			if i := strings.IndexByte(tagKey, '@'); i >= 0 {
				tagKey = tagKey[:i]
			}
			if seenTags[tagKey] {
				continue
			}
			seenTags[tagKey] = true
			s.ErrKey = tagKey
			s.ServerUrl = ""
			if ct, ok := cluster.wtagCounters[tagKey]; ok && ct[1] > 0 {
				s.ErrDesc += logplugin.FmtPct(ct[0], ct[1])
			}
		}
		workload = append(workload, s)
	}
	cluster.assertToolsVersionsConfigState()
	cluster.checkReprovDynamicResource()
	cluster.checkAPITokenIssuers()
	cluster.ConfigStates = cluster.ConfigStateMachine.GetOpenStates()
	slices.SortStableFunc(cluster.ConfigStates, func(a, b state.State) int {
		ak, bk := a.ErrKey+"\x00"+a.ServerUrl, b.ErrKey+"\x00"+b.ServerUrl
		if ak < bk {
			return -1
		} else if ak > bk {
			return 1
		}
		return 0
	})
	cluster.ConfigRemediations = cluster.GetConfigRemediationPlan()
	cluster.SchemaStates = cluster.SchemaStateMachine.GetOpenStates()
	slices.SortStableFunc(cluster.SchemaStates, func(a, b state.State) int {
		ak, bk := a.ErrKey+"\x00"+a.ServerUrl, b.ErrKey+"\x00"+b.ServerUrl
		if ak < bk {
			return -1
		} else if ak > bk {
			return 1
		}
		return 0
	})
	cluster.WorkloadStates = workload
	slices.SortStableFunc(cluster.WorkloadStates, func(a, b state.State) int {
		ak, bk := a.ErrKey+"\x00"+a.ServerUrl, b.ErrKey+"\x00"+b.ServerUrl
		if ak < bk {
			return -1
		} else if ak > bk {
			return 1
		}
		return 0
	})
}

func (cluster *Cluster) GetLogPluginStates(serverURL string) []state.State {
	SM := cluster.GetStateMachine()
	opened := SM.GetLastOpenedStates()
	keys := map[string]bool{
		logplugin.ErrKeyDBError24h:            true,
		logplugin.ErrKeySQLError24h:           true,
		logplugin.ErrKeySlowLog24h:            true,
		logplugin.ErrKeyAuditDrift:            true,
		"WARN0205":                            true,
		logplugin.ErrKeyMissingMonitoringFeed: true,
	}
	var out []state.State
	for _, st := range opened {
		if keys[st.ErrKey] && (serverURL == "" || st.ServerUrl == serverURL) {
			out = append(out, st)
		}
	}
	return out
}

func (cluster *Cluster) ReloadLogPlugins() {
	dir := logplugin.PluginDir(cluster.WorkingDir)

	// Self-heal the per-cluster plugins symlink (<cluster>/plugins → ../plugins).
	// It is normally created at startup or by the git pull sync, but the cluster
	// working dir may not exist yet at that point, or may have been wiped by a
	// config restore — in which case plugins silently stay unloaded (or worse,
	// stale registry entries fork/exec dangling paths). Recreate it here so
	// loading never depends on startup ordering.
	if _, err := os.Lstat(dir); os.IsNotExist(err) {
		sharedDir := filepath.Join(cluster.Conf.WorkingDir, logplugin.PluginDirName)
		if fi, serr := os.Stat(sharedDir); serr == nil && fi.IsDir() {
			rel, rerr := filepath.Rel(filepath.Dir(dir), sharedDir)
			if rerr != nil {
				rel = sharedDir
			}
			if merr := os.MkdirAll(filepath.Dir(dir), 0755); merr == nil {
				if lerr := os.Symlink(rel, dir); lerr == nil {
					cluster.LogModulePrintf(
						cluster.Conf.Verbose,
						config.ConstLogModPlugin,
						config.LvlInfo,
						"[logplugin] created missing plugin symlink %s → %s",
						dir, rel,
					)
				}
			}
		}
	}

	opts := logplugin.LoadOptions{
		PubKeyPath: cluster.Conf.PluginSigningPublicKey,
		SigDir:     cluster.Conf.ShareDir + "/plugins",
		// a commercial (enterprise tier) plugin is loaded only with a licence (T34)
		CommercialAllowed: cluster.Conf.CommercialPluginsAllowed(),
	}
	// Reset to a fresh registry seeded with built-in plugins so that removed
	// external binaries do not persist across hot-reloads.
	cluster.pluginRegistry = logplugin.NewRegistry()
	n, rejections, err := logplugin.LoadPluginsFromDir(dir, cluster.pluginRegistry, opts)
	if err != nil {
		cluster.LogModulePrintf(
			cluster.Conf.Verbose,
			config.ConstLogModPlugin,
			config.LvlWarn,
			"[logplugin] error scanning plugin dir %s: %s",
			dir, err,
		)
		return
	}
	// Store rejections for the state machine instead of re-logging them on
	// every reload: CheckPluginRejectionStates asserts one WARN0206 state per
	// plugin type each monitoring tick, so complaints surface once (OPENED)
	// and resolve when the plugin loads cleanly.
	rejected := make(map[string]string)
	pubKeyMissing := ""
	for _, msg := range rejections {
		if strings.HasPrefix(msg, "pubKeyMissing:") {
			pubKeyMissing = strings.TrimPrefix(msg, "pubKeyMissing: ")
		} else if name, reason, ok := strings.Cut(msg, ": "); ok {
			rejected[name] = reason
		} else {
			rejected[msg] = "rejected"
		}
	}
	cluster.pluginStateLock.Lock()
	cluster.pluginRejections = rejected
	cluster.pluginPubKeyMissing = pubKeyMissing
	cluster.pluginStateLock.Unlock()
	for _, p := range cluster.pluginRegistry.All() {
		cluster.LogModulePrintf(
			cluster.Conf.Verbose,
			config.ConstLogModGeneral,
			config.LvlInfo,
			"[logplugin] plugin loaded: %s",
			p.Name(),
		)
	}
	if n > 0 {
		cluster.LogModulePrintf(
			cluster.Conf.Verbose,
			config.ConstLogModPlugin,
			config.LvlInfo,
			"[logplugin] loaded %d external plugin(s) from %s",
			n, dir,
		)
	} else if len(rejections) == 0 {
		cluster.LogModulePrintf(
			cluster.Conf.Verbose,
			config.ConstLogModPlugin,
			config.LvlDbg,
			"[logplugin] no external plugins found in %s",
			dir,
		)
	}
}

// CheckPluginRejectionStates asserts one state per rejected external plugin on
// every monitoring tick: the log plugins of this cluster's last reload, and the
// plugins of any family the pull or a loader refused (plugin_refusals.go).
// Signature problems appear once in the state machine (OPENED
// WARN0206@<plugin-type>) and resolve when the plugin loads cleanly.
// These are HA warnings: monitoring is degraded but failover is not blocked.
func (cluster *Cluster) CheckPluginRejectionStates() {
	cluster.pluginStateLock.Lock()
	defer cluster.pluginStateLock.Unlock()
	if cluster.pluginPubKeyMissing != "" {
		cluster.SetState("WARN0207", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(clusterError["WARN0207"], cluster.pluginPubKeyMissing), ErrFrom: "PLUGIN"})
	}
	rejections := pluginRefusalsCopy()
	for name, reason := range cluster.pluginRejections {
		rejections[name] = reason
	}
	for name, reason := range rejections {
		pluginType := strings.TrimPrefix(name, "plugin-")
		cluster.SetState("WARN0206@"+pluginType, state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(clusterError["WARN0206"], name, reason), ErrFrom: "PLUGIN"})
	}
}

// snapshotPFSQueries returns a wire-format snapshot of the PFS digest table.
func snapshotPFSQueries(server *ServerMonitor) []logplugin.StdioPFSQuery {
	if server.PFSQueries == nil {
		return nil
	}
	m := server.PFSQueries.ToNewMap()
	out := make([]logplugin.StdioPFSQuery, 0, len(m))
	for _, q := range m {
		if q == nil {
			continue
		}
		var maxMs, avgMs float64
		if q.Exec_time_max.Valid {
			maxMs = q.Exec_time_max.Float64
		}
		if q.Exec_time_avg_ms.Valid {
			avgMs = q.Exec_time_avg_ms.Float64
		}
		out = append(out, logplugin.StdioPFSQuery{
			Digest:        q.Digest,
			DigestText:    q.Digest_text,
			Schema:        q.Schema_name,
			ExecCount:     q.Exec_count,
			ErrCount:      q.Err_count,
			WarnCount:     q.Warn_count,
			ExecTimeTotal: q.Exec_time_total,
			ExecTimeMaxMs: maxMs,
			ExecTimeAvgMs: avgMs,
			RowsSent:      q.Rows_sent,
			RowsSentAvg:   q.Rows_sent_avg,
			RowsScanned:   q.Rows_scanned,
			SortRows:      q.Sort_rows,
			PlanFullScan:  q.Plan_full_scan,
			PlanTmpDisk:   q.Plan_tmp_disk,
			PlanTmpMem:    q.Plan_tmp_mem,
			LastSeen:      q.Last_seen,
		})
	}
	return out
}

func snapshotPFSExplainCount(server *ServerMonitor) int {
	server.PFSExplainCacheMu.Lock()
	n := len(server.PFSExplainCache)
	server.PFSExplainCacheMu.Unlock()
	if server.PFSQueries != nil {
		total := len(server.PFSQueries.ToNewMap())
		if n > total {
			n = total
		}
	}
	return n
}

func snapshotPFSExplainPlans(server *ServerMonitor) []logplugin.StdioPFSExplain {
	server.PFSExplainCacheMu.Lock()
	defer server.PFSExplainCacheMu.Unlock()
	if len(server.PFSExplainCache) == 0 {
		return nil
	}
	pfsMap := make(map[string]int64)
	if server.PFSQueries != nil {
		for _, q := range server.PFSQueries.ToNewMap() {
			if q != nil {
				pfsMap[q.Digest] = q.Exec_count
			}
		}
	}
	out := make([]logplugin.StdioPFSExplain, 0, len(server.PFSExplainCache))
	for _, rec := range server.PFSExplainCache {
		rows := make([]logplugin.StdioExplainRow, 0, len(rec.Plan))
		for _, r := range rec.Plan {
			rows = append(rows, logplugin.StdioExplainRow{
				Table: r.Table.String,
				Type:  r.Type.String,
				Key:   r.Key.String,
				Rows:  r.Rows.String,
				Extra: r.Extra.String,
			})
		}
		out = append(out, logplugin.StdioPFSExplain{
			Digest:     rec.Digest,
			DigestText: rec.DigestText,
			ExecCount:  pfsMap[rec.Digest],
			Plan:       rows,
		})
	}
	return out
}

// snapshotProcessList returns a wire-format snapshot of the processlist.
func snapshotProcessList(server *ServerMonitor) []logplugin.StdioProcess {
	if server.FullProcessList == nil {
		return nil
	}
	out := make([]logplugin.StdioProcess, 0, len(server.FullProcessList))
	for _, p := range server.FullProcessList {
		var t float64
		if p.Time.Valid {
			t = p.Time.Float64
		}
		var state, info, db string
		if p.State.Valid {
			state = p.State.String
		}
		if p.Info.Valid {
			info = p.Info.String
		}
		if p.Db.Valid {
			db = p.Db.String
		}
		out = append(out, logplugin.StdioProcess{
			Id:            p.Id,
			User:          p.User,
			Host:          p.Host,
			Db:            db,
			Command:       p.Command,
			TimeSeconds:   t,
			State:         state,
			Info:          info,
			RowsSent:      p.RowsSent,
			RowsExamined:  p.RowsExamined,
			TrxTime:       p.TrxTime,
			TrxRowsLocked: p.TrxRowsLocked,
		})
	}
	return out
}

// snapshotBinlogEvents returns a copy of the binlog event ring buffer.
// Uses RLock so concurrent plugin snapshots and ScanBinlogQueryEvents do not serialise.
func snapshotBinlogEvents(server *ServerMonitor) []logplugin.StdioBinlogEvent {
	server.BinlogEventLog.L.RLock()
	defer server.BinlogEventLog.L.RUnlock()
	out := make([]logplugin.StdioBinlogEvent, 0, len(server.BinlogEventLog.Buffer))
	for _, e := range server.BinlogEventLog.Buffer {
		if e.Query == "" {
			continue
		}
		out = append(out, logplugin.StdioBinlogEvent{
			Timestamp: e.Timestamp,
			Schema:    e.Schema,
			Query:     e.Query,
			ServerID:  e.ServerID,
		})
	}
	return out
}

// snapshotMetaDataLocks returns a wire-format snapshot of MDL waits.
func snapshotMetaDataLocks(server *ServerMonitor) []logplugin.StdioMDL {
	if server.MetaDataLocks == nil {
		return nil
	}
	out := make([]logplugin.StdioMDL, 0, len(server.MetaDataLocks))
	for _, m := range server.MetaDataLocks {
		var mode, dur, lockType, schema, table string
		var lockMs int64
		if m.Lock_mode.Valid {
			mode = m.Lock_mode.String
		}
		if m.Lock_duration.Valid {
			dur = m.Lock_duration.String
		}
		if m.Lock_type.Valid {
			lockType = m.Lock_type.String
		}
		if m.Lock_schema.Valid {
			schema = m.Lock_schema.String
		}
		if m.Lock_name.Valid {
			table = m.Lock_name.String
		}
		if m.Lock_time_ms.Valid {
			lockMs = m.Lock_time_ms.Int64
		}
		out = append(out, logplugin.StdioMDL{
			ThreadID:     m.Thread_id,
			LockMode:     mode,
			LockDuration: dur,
			LockTimeMs:   lockMs,
			LockType:     lockType,
			Schema:       schema,
			Table:        table,
		})
	}
	return out
}

// buildMonitoringFlags returns a map of monitoring-* key → enabled status for
// a specific server, used by the prerequisite checker in RunLogPlugins.
//
// Some entries reflect cluster-wide config flags; others (marked "auto-detected")
// reflect per-server capability detection (e.g. whether a MySQL plugin is
// installed).  Add new entries here whenever a new monitoring feed is introduced.
func buildMonitoringFlags(cluster *Cluster, server *ServerMonitor) map[string]bool {
	return map[string]bool{
		// User-configurable cluster flags
		"monitoring-binlog-events":              cluster.Conf.MonitorBinlogEvents,
		"monitoring-performance-schema":         cluster.Conf.MonitorPFS,
		"monitoring-performance-schema-queries": cluster.Conf.MonitorPFSQueries,
		"monitoring-processlist":                cluster.Conf.MonitorProcessList,
		"monitoring-schema-columns":             cluster.Conf.MonitorSchemaColumns,
		"monitoring-schema-indexes":             cluster.Conf.MonitorSchemaIndexes,

		// Auto-detected per-server capability: true only when the MySQL
		// METADATA_LOCK_INFO plugin is installed and active on this server.
		"monitoring-metadata-lock-info": server.HaveMetaDataLocksLog,
	}
}

// snapshotServerVersion returns the pre-parsed database version from
// server.DBVersion (populated via GetDBVersion from the live connection).
// This has correct Flavor casing ("MariaDB" not "MARIADB") and avoids
// any re-parsing of the raw version string from ServerVariables.
func snapshotServerVersion(server *ServerMonitor) logplugin.StdioServerVersion {
	if server.DBVersion == nil {
		return logplugin.StdioServerVersion{}
	}
	return logplugin.StdioServerVersion{
		Flavor:  server.DBVersion.Flavor,
		Major:   server.DBVersion.Major,
		Minor:   server.DBVersion.Minor,
		Release: server.DBVersion.Release,
	}
}

// snapshotServerVariables returns a copy of the server's global variable map
// for consumption by plugins.  Keys are lowercased to match the MySQL/MariaDB
// convention used by all plugins (have_ssl, tls_version, …).
// GetVariables stores keys as UPPER(Variable_name), so normalisation is required.
func snapshotServerVariables(server *ServerMonitor) map[string]string {
	if server.Variables == nil {
		return nil
	}
	raw := server.Variables.ToNewMap()
	if len(raw) == 0 {
		return nil
	}
	out := make(map[string]string, len(raw))
	for k, v := range raw {
		out[strings.ToLower(k)] = v
	}
	return out
}

// snapshotServerStatus returns a copy of the server's global status map
// for consumption by plugins. Keys are lowercased.
func snapshotServerStatus(server *ServerMonitor) map[string]string {
	if server.Status == nil {
		return nil
	}
	raw := server.Status.ToNewMap()
	if len(raw) == 0 {
		return nil
	}
	out := make(map[string]string, len(raw))
	for k, v := range raw {
		out[strings.ToLower(k)] = v
	}
	return out
}

// snapshotDatabaseUsers returns a wire-safe view of mysql.user rows —
// credential hashes are stripped; only user, host, plugin, and password_empty
// are exposed to plugins.
func snapshotDatabaseUsers(server *ServerMonitor) []logplugin.StdioDBUser {
	if server.Users == nil {
		return nil
	}
	users := server.Users.ToNewMap()
	out := make([]logplugin.StdioDBUser, 0, len(users))
	for _, g := range users {
		out = append(out, logplugin.StdioDBUser{
			User:          g.User,
			Host:          g.Host,
			Plugin:        g.Plugin,
			PasswordEmpty: g.Password == "",
			AccountLocked: g.AccountLocked,
		})
	}
	return out
}

// buildClusterContext assembles the cluster-level facts passed to every plugin.
//
// ConfigClearPwd and HistoryClearPwd are populated by dbjob SSH scripts that
// scan my.cnf/.my.cnf and .bash_history/.mysql_history on DB servers.
// The scripts write their findings back via cluster.SecurityClearPwdConfig /
// cluster.SecurityClearPwdHistory flags (set when the dbjob completes).
// logPluginDebugSec writes a debug message to security.log only.
// When SecurityLogrus is nil (no dedicated security log file configured)
// the message is silently dropped — plugin debug must not appear in the
// main cluster log.
func (cluster *Cluster) logPluginDebugSec(pluginName, msg string) {
	if cluster.SecurityLogrus != nil {
		cluster.SecurityLogrus.WithField("plugin", pluginName).Debug(msg)
	}
}

// logPluginDebugWork writes a debug message to workload.log only.
func (cluster *Cluster) logPluginDebugWork(pluginName, msg string) {
	if cluster.WorkloadLogrus != nil {
		cluster.WorkloadLogrus.WithField("plugin", pluginName).Debug(msg)
	}
}

func (cluster *Cluster) logPluginDebugSchema(pluginName, msg string) {
	if cluster.SchemaLogrus != nil {
		cluster.SchemaLogrus.WithField("plugin", pluginName).Debug(msg)
	}
}

func buildClusterContext(cluster *Cluster, server *ServerMonitor) logplugin.ClusterContext {
	// Build ToolVersions from cluster.VersionsMap (client, mydumper, restic, …)
	// plus "repman" for the replication-manager version itself, proxy versions,
	// and the database server version.
	toolVersions := make(map[string]string)
	if cluster.VersionsMap != nil {
		cluster.VersionsMap.Callback(func(key string, v *version.Version) bool {
			if v != nil {
				toolVersions[key] = v.ToString()
			}
			return true
		})
	}
	if cluster.Conf.FullVersion != "" {
		toolVersions["repman"] = cluster.Conf.FullVersion
	}
	// Add proxy versions: key is the proxy type (proxysql, maxscale, haproxy, …)
	for _, pr := range cluster.Proxies {
		if p, ok := pr.(*Proxy); ok && p.Version != "" {
			toolVersions[pr.GetType()] = p.Version
		}
	}
	// Add the database server version keyed by its flavor (mariadb, mysql, …)
	if server != nil && server.DBVersion != nil {
		flavorKey := strings.ToLower(server.DBVersion.Flavor)
		if flavorKey != "" {
			toolVersions[flavorKey] = fmt.Sprintf("%d.%d.%d", server.DBVersion.Major, server.DBVersion.Minor, server.DBVersion.Release)
		}
	}

	return logplugin.ClusterContext{
		HasProxies:       len(cluster.Proxies) > 0,
		BackupEncrypted:  cluster.Conf.BackupRestic && cluster.Conf.BackupResticPassword != "",
		ConfigClearPwd:   cluster.SecurityClearPwdConfig,
		HistoryClearPwd:  cluster.SecurityClearPwdHistory,
		DockerDeployment: cluster.Configurator.IsFilterInDBTags("docker"),
		ToolVersions:     toolVersions,
	}
}

// hasExecutables returns true when dir contains at least one executable file
// named plugin-*.  Used to distinguish "no plugins installed" (WARN0313) from
// "plugins present but log-plugin disabled" (WARN0314).
func hasExecutables(dir string) bool {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasPrefix(e.Name(), "plugin-") {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		if info.Mode()&0111 != 0 {
			return true
		}
	}
	return false
}

// snapshotJobs: the last job of each task on the server, from its jobs cache, and the
// last jobs of the other servers that dumped it: a reseed is recorded on the replica it
// rebuilds while the dump ran against its source (#2044)
func snapshotJobs(server *ServerMonitor) []logplugin.StdioJob {
	var out []logplugin.StdioJob
	if server.JobResults != nil {
		server.JobResults.Callback(func(_ string, t *config.Task) bool {
			if t != nil {
				out = append(out, logplugin.StdioJob{Task: t.Task, Done: t.Done, State: t.State, Result: t.Result, Start: t.Start, End: t.End})
			}
			return true
		})
	}
	if server.ClusterGroup == nil {
		return out
	}
	for _, other := range server.ClusterGroup.Servers {
		if other == nil || other == server || other.JobResults == nil {
			continue
		}
		other.JobResults.Callback(func(_ string, t *config.Task) bool {
			if t != nil && logplugin.DumpSourceOf(t.Result) == server.URL {
				out = append(out, logplugin.StdioJob{Task: t.Task, Done: t.Done, State: t.State, Result: t.Result, Start: t.Start, End: t.End, Source: server.URL})
			}
			return true
		})
	}
	return out
}
