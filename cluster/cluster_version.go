package cluster

import (
	"fmt"
	"os/exec"
	"sort"
	"strings"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/state"
	"github.com/signal18/replication-manager/utils/version"
)

func (cluster *Cluster) RefreshToolVersions() {
	cluster.refreshDBClientVersions()

	if err := cluster.RefreshMyDumperVersion(); err != nil {
		cluster.SetState("WARN0120", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(clusterError["WARN0120"], err), ErrFrom: "CLUSTER"})
	}

	if cluster.shouldRefreshSysbenchVersionPeriodically() {
		if err := cluster.RefreshSysbenchVersion(); err != nil {
			cluster.SetState("WARN0167", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(clusterError["WARN0167"], err), ErrFrom: "CLUSTER"})
		}
	}

	if cluster.Conf.BackupRestic {
		if err := cluster.RefreshResticVersion(); err != nil {
			cluster.SetState("WARN0121", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(clusterError["WARN0121"], err), ErrFrom: "CLUSTER"})
		}
	}
	cluster.ToolsVersions = cluster.GetToolsVersions()
}

// RefreshDBClientVersions reads again the versions of the dump, restore and binlog clients
// only, after one of their paths changed: the other tools are not probed.
func (cluster *Cluster) RefreshDBClientVersions() {
	cluster.refreshDBClientVersions()
	cluster.ToolsVersions = cluster.GetToolsVersions()
}

func (cluster *Cluster) refreshDBClientVersions() {
	if err := cluster.RefreshDBClientVersion(); err != nil {
		cluster.SetState("WARN0117", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(clusterError["WARN0117"], err), ErrFrom: "CLUSTER"})
	}

	if err := cluster.RefreshDBClientDumpVersion(); err != nil {
		cluster.SetState("WARN0118", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(clusterError["WARN0118"], err), ErrFrom: "CLUSTER"})
	}

	if err := cluster.RefreshDBClientBinlogVersion(); err != nil {
		cluster.SetState("WARN0119", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(clusterError["WARN0119"], err), ErrFrom: "CLUSTER"})
	}
}

// assertToolsVersionsConfigState is the local tools line of the Config pill (CINF0012,
// INFO), not a block of the cluster dashboard (Stéphane, 2026-10-07): one line, tool by
// tool, sorted. Asserted where the config states are flushed each tick, the config state
// machine being cleared every tick.
func (cluster *Cluster) assertToolsVersionsConfigState() {
	if len(cluster.ToolsVersions) > 0 {
		names := make([]string, 0, len(cluster.ToolsVersions))
		for n := range cluster.ToolsVersions {
			names = append(names, n)
		}
		sort.Strings(names)
		parts := make([]string, 0, len(names))
		for _, n := range names {
			parts = append(parts, n+" "+cluster.ToolsVersions[n])
		}
		cluster.ConfigStateMachine.AddState("CINF0012", state.State{ErrType: "INFO", ErrFrom: "CONF",
			ErrDesc: fmt.Sprintf(clusterError["CINF0012"], strings.Join(parts, ", "))})
	}
}

// GetToolsVersions returns the local tools found on this replication-manager, tool name
// to version (client, client-dump, client-binlog, mydumper, sysbench, restic), for the API
// and the dashboard. A tool that was not found is absent.
func (cluster *Cluster) GetToolsVersions() map[string]string {
	out := map[string]string{}
	if cluster.VersionsMap == nil {
		return out
	}
	cluster.VersionsMap.Callback(func(tool string, v *version.Version) bool {
		if v != nil {
			out[tool] = strings.TrimSpace(v.Flavor + " " + v.ToString())
		}
		return true
	})
	return out
}

// CheckComplianceUpdate checks if new compliance files are available in
// PluginDataDir or if the embedded module changed (binary upgrade).
// Always raises WARN0168 when a change is detected so it's visible in logs.
// When prov-trust-compliance-changes is true (default), auto-accepts
// immediately after, which clears the warning.
func (cluster *Cluster) CheckComplianceUpdate() {
	pluginDataDir := cluster.Conf.ShareDir + "/plugins/data"
	pending := cluster.Configurator.CheckComplianceUpdate(pluginDataDir)
	if !pending {
		cluster.ConfigStateMachine.DeleteState("WARN0168")
		return
	}

	// Always raise the warning so the change is visible in cluster alerts/logs.
	desc := fmt.Sprintf(clusterError["WARN0168"], cluster.Configurator.ComplianceCRCSummary(true))
	cluster.ConfigStateMachine.AddState("WARN0168", state.State{
		ErrType: "WARNING",
		ErrKey:  "WARN0168",
		ErrDesc: desc,
		ErrFrom: "CLUSTER",
	})

	if cluster.Conf.ProvAutoUpdateCompliance {
		// Auto-accept — clears WARN0168 immediately.
		if err := cluster.AcceptComplianceUpdate(); err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlWarn,
				"Auto-accept compliance update failed: %s", err)
		}
	}
}

// AcceptComplianceUpdate loads the pending compliance of the types given (every type when none) from
// PluginDataDir or the binary, replaces their active modules and clears their pending state;
// WARN0168 is cleared when no type is left pending, else it lists the others.
func (cluster *Cluster) AcceptComplianceUpdate(types ...string) error {
	pluginDataDir := cluster.Conf.ShareDir + "/plugins/data"
	if err := cluster.Configurator.AcceptComplianceUpdate(pluginDataDir, types...); err != nil {
		return err
	}
	if cluster.Configurator.HasPendingComplianceUpdate() {
		cluster.ConfigStateMachine.AddState("WARN0168", state.State{ErrType: "WARNING", ErrKey: "WARN0168", ErrDesc: fmt.Sprintf(clusterError["WARN0168"], cluster.Configurator.ComplianceCRCSummary(true)), ErrFrom: "CLUSTER"})
	} else {
		cluster.ConfigStateMachine.DeleteState("WARN0168")
	}
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo,
		"Compliance update accepted — configurator reloaded with new modules (%s)", cluster.Configurator.ComplianceCRCSummary(false))

	cluster.SetConfigRefreshCookie() // Flag for config refresh
	return nil
}

// ReloadDockerRepos checks if a BO-pushed repos.json exists in PluginDataDir
// and reloads the docker image tag list. Called periodically from the monitoring loop.
// ReloadDockerRepos checks if a BO-pushed repos.json exists in PluginDataDir
// and updates the cluster's DockerRepos list. The server-level ServiceRepos
// is updated by the caller if needed.
func (cluster *Cluster) ReloadDockerRepos() {
	repos, err := cluster.Conf.GetDockerRepos("", false)
	if err != nil {
		return
	}
	if len(repos) > 0 && len(repos) != len(cluster.DockerRepos) {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo,
			"Docker image repos updated: %d repos loaded from back office plugins/data/repos.json", len(repos))
	}
	if len(repos) > 0 {
		cluster.DockerRepos = repos
	}
}

func (cluster *Cluster) SetDBClientVersion(v *version.Version) error {
	if v == nil {
		return fmt.Errorf("nil version provided")
	}

	cluster.VersionsMap.Set("client", v)
	// Remove state if already get correct version
	cluster.GetStateMachine().DeleteState("WARN0117")

	return nil
}

func (cluster *Cluster) RefreshDBClientVersion() error {
	cstring := "changed"
	oldV, _ := cluster.GetToolsVersion("client")
	if oldV == nil {
		cstring = "discovered"
	}

	// Return if mysql client not found
	out, err := exec.Command(cluster.GetMysqlclientPath(), "--version").Output()
	if err != nil {
		return err
	}

	// Clean up the output to remove paths and extract version info
	rawOutput := string(out)
	vstring := version.ExtractVersionFromOutput(rawOutput)

	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlDbg, "DB client raw output: %s", rawOutput)
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlDbg, "DB client cleaned version string: %s", vstring)

	v, _, _ := version.NewFullVersionFromString(version.ParseDBFlavor(vstring), vstring)
	if v == nil {
		return fmt.Errorf("unable to parse database client version from string: %s (raw: %s)", vstring, rawOutput)
	}

	hasChanged, err := version.HasVersionChanged(oldV, v)
	if err != nil {
		return err
	}

	if hasChanged {
		err := cluster.SetDBClientVersion(v)
		if err != nil {
			return err
		}
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "DB client version %s: %s", cstring, v.ToFullString())
		return nil
	}

	return nil
}

func (cluster *Cluster) SetDBClientDumpVersion(v *version.Version) error {
	if v == nil {
		return fmt.Errorf("nil version provided")
	}

	cluster.VersionsMap.Set("client-dump", v)
	// Remove state if already get correct version
	cluster.GetStateMachine().DeleteState("WARN0118")

	return nil
}

func (cluster *Cluster) RefreshDBClientDumpVersion() error {
	cstring := "changed"
	oldV, _ := cluster.GetToolsVersion("client-dump")
	if oldV == nil {
		cstring = "discovered"
	}

	// Return if mysqldump not found
	out, err := exec.Command(cluster.GetMysqlDumpPath(), "--version").Output()
	if err != nil {
		return err
	}

	// Clean up the output to remove paths and extract version info
	rawOutput := string(out)
	vstring := version.ExtractVersionFromOutput(rawOutput)

	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlDbg, "Dump client raw output: %s", rawOutput)
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlDbg, "Dump client cleaned version string: %s", vstring)

	flavor := version.ParseDBFlavor(vstring)

	// Mysqldump should be consistent with client since it's distributed together
	v, _, _ := version.NewFullVersionFromString(flavor, vstring)

	hasChanged, err := version.HasVersionChanged(oldV, v)
	if err != nil {
		return err
	}

	if hasChanged {
		err := cluster.SetDBClientDumpVersion(v)
		if err != nil {
			return err
		}
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Dump client version %s: %s", cstring, v.ToFullString())
		return nil
	}

	return nil
}

func (cluster *Cluster) SetDBClientBinlogVersion(v *version.Version) error {
	if v == nil {
		return fmt.Errorf("nil version provided")
	}

	cluster.VersionsMap.Set("client-binlog", v)
	// Remove state if already get correct version
	cluster.GetStateMachine().DeleteState("WARN0119")

	return nil
}

func (cluster *Cluster) RefreshDBClientBinlogVersion() error {
	cstring := "changed"
	oldV, _ := cluster.GetToolsVersion("client-binlog")
	if oldV == nil {
		cstring = "discovered"
	}
	// Return if mysqlbinlog not found
	out, err := exec.Command(cluster.GetMysqlBinlogPath(), "--version").Output()
	if err != nil {
		return err
	}

	// Clean up the output to remove paths and extract version info
	rawOutput := string(out)
	vstring := version.ExtractVersionFromOutput(rawOutput)

	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlDbg, "Binlog client raw output: %s", rawOutput)
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlDbg, "Binlog client cleaned version string: %s", vstring)

	flavor := version.ParseDBFlavor(vstring)

	// Mysqlbinlog should be consistent with client since it's distributed together
	v, _, _ := version.NewFullVersionFromString(flavor, vstring)

	hasChanged, err := version.HasVersionChanged(oldV, v)
	if err != nil {
		return err
	}

	if hasChanged {
		err := cluster.SetDBClientBinlogVersion(v)
		if err != nil {
			return err
		}
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Binlog client version %s: %s", cstring, v.ToFullString())
		return nil
	}

	return nil
}

func (cluster *Cluster) SetMyDumperVersion(v *version.Version) error {
	if v == nil {
		return fmt.Errorf("nil version provided")
	}

	cluster.VersionsMap.Set("mydumper", v)
	// Remove state if already get correct version
	cluster.GetStateMachine().DeleteState("WARN0120")

	return nil
}

func (cluster *Cluster) RefreshMyDumperVersion() error {
	cstring := "changed"
	oldV, _ := cluster.GetToolsVersion("mydumper")
	if oldV == nil {
		cstring = "discovered"
	}
	// Return if mydumper not found
	out, err := exec.Command(cluster.GetMyDumperPath(), "--version").Output()
	if err != nil {
		return err
	}

	// Clean up the output to remove paths and extract version info
	rawOutput := string(out)
	vstring := version.ExtractVersionFromOutput(rawOutput)

	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlDbg, "MyDumper raw output: %s", rawOutput)
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlDbg, "MyDumper cleaned version string: %s", vstring)

	v, _ := version.NewVersionFromString("mydumper", vstring)

	hasChanged, err := version.HasVersionChanged(oldV, v)
	if err != nil {
		return err
	}

	if hasChanged {
		err := cluster.SetMyDumperVersion(v)
		if err != nil {
			return err
		}
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "MyDumper version %s: %s", cstring, v.ToFullString())
	}

	return nil
}

func (cluster *Cluster) SetSysbenchVersion(v *version.Version) error {
	if v == nil {
		return fmt.Errorf("nil version provided")
	}
	cluster.VersionsMap.Set("sysbench", v)
	cluster.GetStateMachine().DeleteState("WARN0167")

	return nil
}

func (cluster *Cluster) shouldRefreshSysbenchVersionPeriodically() bool {
	path := strings.TrimSpace(cluster.Conf.SysbenchBinaryPath)

	if path != "" && path != "/usr/bin/sysbench" {
		return true
	}

	if cluster.Conf.Test || cluster.Conf.TestInjectTraffic || cluster.Conf.TestInjectTrafficStaging {
		return true
	}

	return false
}

func (cluster *Cluster) RefreshSysbenchVersion() error {
	cstring := "changed"
	oldV, _ := cluster.GetToolsVersion("sysbench")
	if oldV == nil {
		cstring = "discovered"
	}

	out, err := exec.Command(cluster.Conf.SysbenchBinaryPath, "--version").CombinedOutput()
	if err != nil {
		return err
	}

	rawOutput := string(out)
	vstring := version.ExtractVersionFromOutput(rawOutput)

	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlDbg, "Sysbench raw output: %s", rawOutput)
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlDbg, "Sysbench cleaned version string: %s", vstring)

	v, tokens := version.NewVersionFromString("sysbench", vstring)
	if tokens == 0 {
		return fmt.Errorf("unable to parse sysbench version from string: %s (raw: %s)", vstring, rawOutput)
	}

	hasChanged, err := version.HasVersionChanged(oldV, v)
	if err != nil {
		return err
	}

	if hasChanged {
		if err := cluster.SetSysbenchVersion(v); err != nil {
			return err
		}
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Sysbench version %s: %s", cstring, v.ToFullString())
	}

	return nil
}

func (cluster *Cluster) SetResticVersion(v *version.Version) error {
	if v == nil {
		return fmt.Errorf("nil version provided")
	}
	cluster.VersionsMap.Set("restic", v)
	// Remove state if already get correct version
	cluster.GetStateMachine().DeleteState("WARN0121")

	return nil
}

func (cluster *Cluster) RefreshResticVersion() error {
	cstring := "changed"
	oldV, _ := cluster.GetToolsVersion("restic")
	if oldV == nil {
		cstring = "discovered"
	}
	// Return if restic not found
	out, err := exec.Command(cluster.Conf.BackupResticBinaryPath, "version").Output()
	if err != nil {
		return err
	}

	// Clean up the output to remove paths and extract version info
	rawOutput := string(out)
	vstring := version.ExtractVersionFromOutput(rawOutput)

	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlDbg, "Restic raw output: %s", rawOutput)
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlDbg, "Restic cleaned version string: %s", vstring)

	v, _ := version.NewVersionFromString("restic", vstring)

	hasChanged, err := version.HasVersionChanged(oldV, v)
	if err != nil {
		return err
	}

	if hasChanged {
		err := cluster.SetResticVersion(v)
		if err != nil {
			return err
		}
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Restic version %s: %s", cstring, v.ToFullString())
	}

	return nil
}
