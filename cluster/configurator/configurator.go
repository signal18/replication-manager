// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017 Signal 18 Cloud SAS
// Authors: Guillaume Lefranc <guillaume@signal18.io>
//          Stephane Varoqui  <stephane@signal18.io>
// This source code is licensed under the GNU General Public License, version 3.

package configurator

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/share"
	"github.com/signal18/replication-manager/utils/crypto"
	"github.com/signal18/replication-manager/utils/dbhelper"
	"github.com/signal18/replication-manager/utils/misc"
	"github.com/sirupsen/logrus"
)

type Configurator struct {
	ClusterConfig         config.Config  `json:"-"`
	ClusterConfigDiscover config.Config  `json:"-"`
	Logger                *logrus.Logger `json:"-"`
	// Modules: the configurator part of each app type the cluster has (module.go): db and proxy
	// from the start, the others created by the first app of their type
	Modules           map[string]*Module   `json:"modules"`
	WorkingDir        string               `json:"-"` // working dir is the place to generate the all cluster config
	DocHelp           *DocHelp             `json:"-"` // variable documentation lookup (singleton, lazy-loaded)
	DBDistribution    *config.Distribution `json:"-"` // MariaDB's install/upgrade distribution (repos.json), selected by tag
	PluginDataDir     string               `json:"-"` // path to plugins/data/ for reloads
	ariaFloorLogged   atomic.Int64         // the last Aria page cache floor logged (ariaPagecacheMB), 0 none
	engineFloorLogged sync.Map             // engine -> the last index engine floor logged (indexEngineFloor), int64
	complianceMu      sync.Mutex           // protects the modulesets and their CRCs during compliance check/accept
}

func (configurator *Configurator) Init(conf config.Config, logger *logrus.Logger) error {
	configurator.SetLogger(logger)
	configurator.SetConfig(conf)
	for _, t := range []string{TypeDB, TypeProxy} {
		if err := configurator.loadModule(t); err != nil {
			return err
		}
	}
	configurator.DocHelp = NewDocHelp(conf.ShareDir + "/plugins/data")
	configurator.PluginDataDir = conf.ShareDir + "/plugins/data"
	if err := configurator.loadDBDistribution(); err != nil {
		configurator.Logger.Warnf("Failed to load the MariaDB distribution of the image catalogue: %s (upgrade scripts will use auto-detection)", err)
	}
	if conf.ProvAutoUpdateCompliance {
		// Trust mode (default): always use the current module (embedded or BO-pushed).
		// Save it to disk so it becomes the baseline for future comparisons.
		for _, m := range configurator.Modules {
			m.ActiveCRC = complianceCRC(m.Compliance)
		}
		configurator.saveAcceptedCompliance()
	} else {
		// Approval mode: load the previously accepted compliance from disk.
		// If found, use it instead of the embedded module — this preserves the
		// accepted version across binary upgrades until the user explicitly
		// approves the new version via the API.
		configurator.loadAcceptedCompliance()
		for _, m := range configurator.Modules {
			m.ActiveCRC = complianceCRC(m.Compliance)
		}
	}
	if conf.PRXServersReadOnMaster && !configurator.IsFilterInTags(TypeProxy, "readonmaster") {
		configurator.AddTag(TypeProxy, "readonmaster")
	} else {
		configurator.DropTag(TypeProxy, "readonmaster")
	}
	return nil
}

// ReloadComplianceFromDataDir checks for updated compliance files in the
// plugin data directory (pushed by the back office via git pull) and reloads
// the module of every type the cluster has whose file exists and parses.
// Returns true if any module was reloaded.
func (configurator *Configurator) ReloadComplianceFromDataDir(pluginDataDir string) (bool, error) {
	reloaded := false
	for _, t := range configurator.sortedModuleTypes() {
		if configurator.reloadModuleFromDataDir(t, pluginDataDir) {
			reloaded = true
		}
	}
	return reloaded, nil
}

// CheckComplianceUpdate checks, for every type the cluster has, whether the moduleset it would take
// (candidateModule: the back office's pull copy, else the one the binary carries, so a binary upgrade
// is a pending change too) differs from the last accepted CRC; sets its PendingCRC when a change is
// pending.
func (configurator *Configurator) CheckComplianceUpdate(pluginDataDir string) bool {
	configurator.complianceMu.Lock()
	defer configurator.complianceMu.Unlock()
	pending := false
	for _, t := range configurator.sortedModuleTypes() {
		m := configurator.Modules[t]
		if len(m.Compliance.Rulesets) == 0 {
			continue // a part holding tags only: its moduleset loads with its first app
		}
		// Always use complianceCRC (json.Marshal) for consistent comparison: a BO file is
		// unmarshalled first, then its CRC computed from the re-marshalled output.
		crc := uint32(0)
		if module, ok := configurator.candidateModule(t, pluginDataDir); ok {
			crc = complianceCRC(module)
		}
		if crc != 0 && crc != m.ActiveCRC {
			m.PendingCRC = crc
			pending = true
		} else {
			m.PendingCRC = 0
		}
	}
	return pending
}

// HasPendingComplianceUpdate returns true when new compliance files are
// available but not yet accepted by the user.
func (configurator *Configurator) HasPendingComplianceUpdate() bool {
	configurator.complianceMu.Lock()
	defer configurator.complianceMu.Unlock()
	for _, m := range configurator.Modules {
		if m.PendingCRC != 0 {
			return true
		}
	}
	return false
}

// ComplianceCRCSummary lists each type's active CRC and, with pending, its pending one
// ("db 1a2b3c4d -> 5e6f7a8b, proxy 0a0b0c0d"): WARN0168 and the accept log.
func (configurator *Configurator) ComplianceCRCSummary(pending bool) string {
	var parts []string
	for _, t := range configurator.sortedModuleTypes() {
		m := configurator.Modules[t]
		if pending && m.PendingCRC == 0 {
			continue
		}
		s := fmt.Sprintf("%s %08x", t, m.ActiveCRC)
		if pending {
			s += fmt.Sprintf(" -> %08x", m.PendingCRC)
		}
		parts = append(parts, s)
	}
	return strings.Join(parts, ", ")
}

// AcceptComplianceUpdate loads the pending compliance of the types given, every type when none (from PluginDataDir or the
// new embedded modules after a binary upgrade), persists the accepted modules to disk, and clears
// the pending state. On next restart the accepted version is loaded from disk.
func (configurator *Configurator) AcceptComplianceUpdate(pluginDataDir string, types ...string) error {
	configurator.complianceMu.Lock()
	defer configurator.complianceMu.Unlock()
	for _, t := range types {
		if configurator.Modules[t] == nil {
			return fmt.Errorf("configurator type %q: the cluster has none", t)
		}
	}
	for _, t := range configurator.sortedModuleTypes() {
		if len(configurator.Modules[t].Compliance.Rulesets) == 0 {
			continue // a part holding tags only: its moduleset loads with its first app
		}
		if len(types) > 0 && !slices.Contains(types, t) {
			continue // the accept of other types
		}
		// the BO's push first; without it the change is an embedded module upgrade
		if !configurator.reloadModuleFromDataDir(t, pluginDataDir) {
			if err := configurator.loadModule(t); err != nil {
				return err
			}
		}
		m := configurator.Modules[t]
		m.ActiveCRC, m.PendingCRC = complianceCRC(m.Compliance), 0
		configurator.saveAcceptedModule(t)
	}
	return nil
}

// dbDistributionProduct is the catalogue entry whose distribution the on-premise database scripts
// receive (GetSshEnv): MariaDB, whatever the flavor, as db_distributions.json did.
const dbDistributionProduct = "mariadb"

// ReloadDBDistribution reloads the MariaDB distribution from PluginDataDir (repos.json, else a
// pushed db_distributions.json, else the embedded catalogue: config.LoadDistribution).
// Called after syncPluginDataFromPull copies new files from the pull repo.
func (configurator *Configurator) ReloadDBDistribution() {
	if configurator.PluginDataDir == "" {
		return
	}
	configurator.loadDBDistribution()
}

// loadDBDistribution sets DBDistribution from PluginDataDir and keeps the one it had when no
// source has it. A pushed file that does not parse is passed over and logged.
func (configurator *Configurator) loadDBDistribution() error {
	dist, source, skipped, err := config.LoadDistribution(configurator.PluginDataDir, dbDistributionProduct)
	if configurator.Logger != nil {
		for _, e := range skipped {
			configurator.Logger.Warnf("MariaDB distribution: pushed file passed over, it does not parse: %s", e)
		}
	}
	if err != nil {
		return err
	}
	if configurator.Logger != nil && source != "repos.json" {
		configurator.Logger.Debugf("MariaDB distribution read from %s", source)
	}
	configurator.DBDistribution = dist
	return nil
}

// acceptedFile is the accepted copy of type t's moduleset in the working directory (the names of
// the db and proxy copies are those written before types: accepted_compliance_db.json,
// accepted_compliance_proxy.json); the previous one is kept as .old for the diff.
func acceptedFile(t string) string { return "accepted_compliance_" + t + ".json" }

// saveAcceptedCompliance writes the in-memory module of every type to disk so it survives binary
// upgrades. The previous accepted version is renamed to .old so operators can diff what changed.
func (configurator *Configurator) saveAcceptedCompliance() {
	for _, t := range configurator.sortedModuleTypes() {
		configurator.saveAcceptedModule(t)
	}
}

// saveAcceptedModule writes the accepted copy of type t's moduleset (saveAcceptedCompliance).
func (configurator *Configurator) saveAcceptedModule(t string) {
	if configurator.WorkingDir == "" {
		return
	}
	m := configurator.Modules[t]
	if m == nil || len(m.Compliance.Rulesets) == 0 {
		return // a part holding tags only: no moduleset to accept yet
	}
	path := filepath.Join(configurator.WorkingDir, acceptedFile(t))
	// Write to temp file first, then rename atomically.
	// Only rotate current→.old after the new file is safely written.
	data, err := json.Marshal(m.Compliance)
	if err != nil {
		if configurator.Logger != nil {
			configurator.Logger.Errorf("Failed to marshal compliance for %s: %s", path, err)
		}
		return
	}
	tmpPath := path + ".tmp"
	if err := os.WriteFile(tmpPath, data, 0644); err != nil {
		if configurator.Logger != nil {
			configurator.Logger.Errorf("Failed to write temp compliance file %s: %s", tmpPath, err)
		}
		return
	}
	if _, err := os.Stat(path); err == nil {
		os.Rename(path, path+".old")
	}
	if err := os.Rename(tmpPath, path); err != nil {
		if configurator.Logger != nil {
			configurator.Logger.Errorf("Failed to rename %s to %s: %s", tmpPath, path, err)
		}
	}
}

// loadAcceptedCompliance reads the accepted moduleset of every type the cluster has from disk and
// replaces the in-memory module. Returns true if at least one module was loaded from disk.
func (configurator *Configurator) loadAcceptedCompliance() bool {
	if configurator.WorkingDir == "" {
		return false
	}
	loaded := false
	for _, t := range configurator.sortedModuleTypes() {
		if module := configurator.loadComplianceFile(filepath.Join(configurator.WorkingDir, acceptedFile(t))); module != nil {
			m := configurator.Modules[t]
			m.Compliance, m.Source = *module, "accepted"
			m.Catalogue = catalogueOf(*module)
			loaded = true
		}
	}
	return loaded
}

// ComplianceTagChange describes one tag that was added, removed, or modified.
type ComplianceTagChange struct {
	Tag      string `json:"tag"`
	Category string `json:"category"`
	Action   string `json:"action"` // "added", "removed", "modified"
	OldCnf   string `json:"old_cnf,omitempty"`
	NewCnf   string `json:"new_cnf,omitempty"`
}

// ComplianceTypeDiff is the diff of one type's previous (.old) and current accepted moduleset.
type ComplianceTypeDiff struct {
	Type    string                `json:"type"`
	HasOld  bool                  `json:"has_old"`
	HasNew  bool                  `json:"has_new"`
	OldCRC  uint32                `json:"old_crc"`
	NewCRC  uint32                `json:"new_crc"`
	Changes []ComplianceTagChange `json:"changes"`
}

// ComplianceDiffResult is the structured diff between old and new compliance, per type.
type ComplianceDiffResult struct {
	HasOld bool                 `json:"has_old"`
	HasNew bool                 `json:"has_new"`
	Types  []ComplianceTypeDiff `json:"types"`
}

// ComplianceDiff compares, for every type, the previous (.old) and current accepted moduleset and
// returns the tag-level changes.
func (configurator *Configurator) ComplianceDiff() ComplianceDiffResult {
	result := ComplianceDiffResult{Types: []ComplianceTypeDiff{}}
	if configurator.WorkingDir == "" {
		return result
	}
	for _, t := range configurator.sortedModuleTypes() {
		path := filepath.Join(configurator.WorkingDir, acceptedFile(t))
		oldM, newM := configurator.loadComplianceFile(path+".old"), configurator.loadComplianceFile(path)
		d := ComplianceTypeDiff{Type: t, HasOld: oldM != nil, HasNew: newM != nil, Changes: []ComplianceTagChange{}}
		if oldM != nil {
			d.OldCRC = complianceCRC(*oldM)
		}
		if newM != nil {
			d.NewCRC = complianceCRC(*newM)
		}
		if oldM != nil && newM != nil {
			d.Changes = configurator.diffModuleTags(oldM, newM)
		}
		result.HasOld = result.HasOld || d.HasOld
		result.HasNew = result.HasNew || d.HasNew
		result.Types = append(result.Types, d)
	}
	return result
}

func (configurator *Configurator) loadComplianceFile(path string) *config.Compliance {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var module config.Compliance
	if err := json.Unmarshal(data, &module); err != nil || len(module.Rulesets) == 0 {
		return nil
	}
	return &module
}

// diffModuleTags compares two compliance modules at the tag level.
// For each tag it extracts the cnf content and reports added/removed/modified.
func (configurator *Configurator) diffModuleTags(oldMod, newMod *config.Compliance) []ComplianceTagChange {
	oldTags := extractTagCnfMap(oldMod)
	newTags := extractTagCnfMap(newMod)

	var changes []ComplianceTagChange

	// Removed or modified
	for tag, oldCnf := range oldTags {
		newCnf, exists := newTags[tag]
		if !exists {
			changes = append(changes, ComplianceTagChange{
				Tag:    tag,
				Action: "removed",
				OldCnf: oldCnf,
			})
		} else if oldCnf != newCnf {
			changes = append(changes, ComplianceTagChange{
				Tag:    tag,
				Action: "modified",
				OldCnf: oldCnf,
				NewCnf: newCnf,
			})
		}
	}

	// Added
	for tag, newCnf := range newTags {
		if _, exists := oldTags[tag]; !exists {
			changes = append(changes, ComplianceTagChange{
				Tag:    tag,
				Action: "added",
				NewCnf: newCnf,
			})
		}
	}

	// Sort for deterministic output
	sort.Slice(changes, func(i, j int) bool {
		return changes[i].Tag < changes[j].Tag
	})

	return changes
}

// extractTagCnfMap builds a map of tag_name→cnf_content from a compliance module
// by iterating rulesets and extracting file variables.
func extractTagCnfMap(mod *config.Compliance) map[string]string {
	type fileVar struct {
		Path string `json:"path"`
		Fmt  string `json:"fmt"`
	}
	tags := make(map[string]string)
	for _, rule := range mod.Rulesets {
		for _, variable := range rule.Variables {
			if variable.Class != "file" {
				continue
			}
			var fv fileVar
			if err := json.Unmarshal([]byte(variable.Value), &fv); err != nil {
				continue
			}
			if !strings.HasSuffix(fv.Path, ".cnf") {
				continue
			}
			// Use var_name as the tag key (normalised)
			key := strings.ToLower(variable.Name)
			tags[key] = fv.Fmt
		}
	}
	return tags
}

func (configurator *Configurator) ConfigDiscovery(Variables *config.StringsMap, Plugins *dbhelper.PluginsMap) error {
	pmap := Plugins.ToNewMap()
	vmap := Variables.ToNewMap()
	innodbmem, err := strconv.ParseUint(Variables.Get("INNODB_BUFFER_POOL_SIZE"), 10, 64)
	if err != nil {
		return err
	}
	totalmem := innodbmem
	myisammem, err := strconv.ParseUint(Variables.Get("KEY_BUFFER_SIZE"), 10, 64)
	if err != nil {
		return err
	}
	totalmem += myisammem
	qcmem, err := strconv.ParseUint(Variables.Get("QUERY_CACHE_SIZE"), 10, 64)
	if err != nil {
		return err
	}
	if qcmem == 0 {
		configurator.AddTag(TypeDB, "noquerycache")
	}
	totalmem += qcmem
	ariamem := uint64(0)
	if _, ok := Variables.CheckAndGet("ARIA_PAGECACHE_BUFFER_SIZE"); ok {
		ariamem, err = strconv.ParseUint(Variables.Get("ARIA_PAGECACHE_BUFFER_SIZE"), 10, 64)
		if err != nil {
			return err
		}
		totalmem += ariamem
	}
	tokumem := uint64(0)
	if _, ok := Variables.CheckAndGet("TOKUDB_CACHE_SIZE"); ok {
		configurator.AddTag(TypeDB, "tokudb")
		tokumem, err = strconv.ParseUint(Variables.Get("TOKUDB_CACHE_SIZE"), 10, 64)
		if err != nil {
			return err
		}
		totalmem += tokumem
	}
	s3mem := uint64(0)
	if _, ok := Variables.CheckAndGet("S3_PAGECACHE_BUFFER_SIZE"); ok {
		configurator.AddTag(TypeDB, "s3")
		s3mem, err = strconv.ParseUint(Variables.Get("S3_PAGECACHE_BUFFER_SIZE"), 10, 64)
		if err != nil {
			return err
		}
		totalmem += s3mem
	}

	rocksmem := uint64(0)
	if _, ok := Variables.CheckAndGet("ROCKSDB_BLOCK_CACHE_SIZE"); ok {
		configurator.AddTag(TypeDB, "myrocks")
		rocksmem, err = strconv.ParseUint(Variables.Get("ROCKSDB_BLOCK_CACHE_SIZE"), 10, 64)
		if err != nil {
			return err
		}
		totalmem += rocksmem
	}

	sharedmempcts, _ := configurator.memoryPctShared()
	totalmem = totalmem + totalmem*uint64(sharedmempcts["threads"])/100
	configurator.SetDBMemory(strconv.FormatUint((totalmem / 1024 / 1024), 10))
	configurator.SetDBCores(Variables.Get("THREAD_POOL_SIZE"))

	if Variables.Get("INNODB_DOUBLEWRITE") == "OFF" {
		configurator.AddTag(TypeDB, "nodoublewrite")
	}
	if Variables.Get("INNODB_FLUSH_LOG_AT_TRX_COMMIT") != "1" && Variables.Get("SYNC_BINLOG") != "1" {
		configurator.AddTag(TypeDB, "nodurable")
	}
	if Variables.Get("INNODB_FLUSH_METHOD") != "O_DIRECT" {
		configurator.AddTag(TypeDB, "noodirect")
	}
	if Variables.Get("LOG_BIN_COMPRESS") == "ON" {
		configurator.AddTag(TypeDB, "compressbinlog")
	}
	if Variables.Get("INNODB_DEFRAGMENT") == "ON" {
		configurator.AddTag(TypeDB, "autodefrag")
	}
	if Variables.Get("INNODB_COMPRESSION_DEFAULT") == "ON" {
		configurator.AddTag(TypeDB, "compresstable")
	}

	if configurator.HasInstallPlugin(pmap, "BLACKHOLE") {
		configurator.AddTag(TypeDB, "blackhole")
	}
	if configurator.HasInstallPlugin(pmap, "QUERY_RESPONSE_TIME") {
		configurator.AddTag(TypeDB, "userstats")
	}
	if configurator.HasInstallPlugin(pmap, "SQL_ERROR_LOG") {
		configurator.AddTag(TypeDB, "sqlerror")
	}
	if configurator.HasInstallPlugin(pmap, "METADATA_LOCK_INFO") {
		configurator.AddTag(TypeDB, "metadatalocks")
	}
	if configurator.HasInstallPlugin(pmap, "SERVER_AUDIT") {
		configurator.AddTag(TypeDB, "audit")
	}
	if Variables.Get("SLOW_QUERY_LOG") == "ON" {
		configurator.AddTag(TypeDB, "slow")
	}
	if Variables.Get("GENERAL_LOG") == "ON" {
		configurator.AddTag(TypeDB, "general")
	}
	if Variables.Get("PERFORMANCE_SCHEMA") == "ON" {
		configurator.AddTag(TypeDB, "pfs")
	}
	if Variables.Get("LOG_OUTPUT") == "TABLE" {
		configurator.AddTag(TypeDB, "logtotable")
	}

	if configurator.HasInstallPlugin(pmap, "CONNECT") {
		configurator.AddTag(TypeDB, "connect")
	}
	if configurator.HasInstallPlugin(pmap, "SPIDER") {
		configurator.AddTag(TypeDB, "spider")
	}
	if configurator.HasInstallPlugin(pmap, "SPHINX") {
		configurator.AddTag(TypeDB, "sphinx")
	}
	if configurator.HasInstallPlugin(pmap, "MROONGA") {
		configurator.AddTag(TypeDB, "mroonga")
	}
	if configurator.HasWsrep(vmap) {
		configurator.AddTag(TypeDB, "wsrep")
	}
	//missing in compliance
	if configurator.HasInstallPlugin(pmap, "ARCHIVE") {
		configurator.AddTag(TypeDB, "archive")
	}

	if configurator.HasInstallPlugin(pmap, "CRACKLIB_PASSWORD_CHECK") {
		configurator.AddTag(TypeDB, "pwdcheckcracklib")
	}
	if configurator.HasInstallPlugin(pmap, "SIMPLE_PASSWORD_CHECK") {
		configurator.AddTag(TypeDB, "pwdchecksimple")
	}

	if Variables.Get("LOCAL_INFILE") == "ON" {
		configurator.AddTag(TypeDB, "localinfile")
	}
	if Variables.Get("SKIP_NAME_RESOLVE") == "OFF" {
		configurator.AddTag(TypeDB, "resolvdns")
	}
	if Variables.Get("READ_ONLY") == "ON" {
		configurator.AddTag(TypeDB, "readonly")
	}
	if Variables.Get("HAVE_SSL") == "YES" {
		configurator.AddTag(TypeDB, "ssl")
	}

	if Variables.Get("BINLOG_FORMAT") == "STATEMENT" {
		configurator.AddTag(TypeDB, "statement")
	}
	if Variables.Get("BINLOG_FORMAT") == "ROW" {
		configurator.AddTag(TypeDB, "row")
	}
	if Variables.Get("LOG_BIN") == "OFF" {
		configurator.AddTag(TypeDB, "nobinlog")
	}
	if Variables.Get("LOG_BIN") == "OFF" {
		configurator.AddTag(TypeDB, "nobinlog")
	}
	if Variables.Get("LOG_SLAVE_UPDATES") == "OFF" {
		configurator.AddTag(TypeDB, "nologslaveupdates")
	}
	if Variables.Get("RPL_SEMI_SYNC_MASTER_ENABLED") == "ON" {
		configurator.AddTag(TypeDB, "semisync")
	}
	if Variables.Get("GTID_STRICT_MODE") == "ON" {
		configurator.AddTag(TypeDB, "gtidstrict")
	}
	if strings.Contains(Variables.Get("SLAVE_TYPE_COVERSIONS"), "ALL_NON_LOSSY") || strings.Contains(Variables.Get("SLAVE_TYPE_COVERSIONS"), "ALL_LOSSY") {
		configurator.AddTag(TypeDB, "lossyconv")
	}
	if Variables.Get("SLAVE_EXEC_MODE") == "IDEMPOTENT" {
		configurator.AddTag(TypeDB, "idempotent")
	}

	//missing in compliance
	if strings.Contains(Variables.Get("OPTIMIZER_SWITCH"), "SUBQUERY_CACHE=ON") {
		configurator.AddTag(TypeDB, "subquerycache")
	}
	if strings.Contains(Variables.Get("OPTIMIZER_SWITCH"), "SEMIJOIN_WITH_CACHE=ON") {
		configurator.AddTag(TypeDB, "semijoincache")
	}
	if strings.Contains(Variables.Get("OPTIMIZER_SWITCH"), "FIRSTMATCH=ON") {
		configurator.AddTag(TypeDB, "firstmatch")
	}
	if strings.Contains(Variables.Get("OPTIMIZER_SWITCH"), "EXTENDED_KEYS=ON") {
		configurator.AddTag(TypeDB, "extendedkeys")
	}
	if strings.Contains(Variables.Get("OPTIMIZER_SWITCH"), "LOOSESCAN=ON") {
		configurator.AddTag(TypeDB, "loosescan")
	}
	if strings.Contains(Variables.Get("OPTIMIZER_SWITCH"), "INDEX_CONDITION_PUSHDOWN=OFF") {
		configurator.AddTag(TypeDB, "noicp")
	}
	if strings.Contains(Variables.Get("OPTIMIZER_SWITCH"), "IN_TO_EXISTS=OFF") {
		configurator.AddTag(TypeDB, "nointoexists")
	}
	if strings.Contains(Variables.Get("OPTIMIZER_SWITCH"), "DERIVED_MERGE=OFF") {
		configurator.AddTag(TypeDB, "noderivedmerge")
	}
	if strings.Contains(Variables.Get("OPTIMIZER_SWITCH"), "DERIVED_WITH_KEYS=OFF") {
		configurator.AddTag(TypeDB, "noderivedwithkeys")
	}
	if strings.Contains(Variables.Get("OPTIMIZER_SWITCH"), "MRR=OFF") {
		configurator.AddTag(TypeDB, "nomrr")
	}
	if strings.Contains(Variables.Get("OPTIMIZER_SWITCH"), "OUTER_JOIN_WITH_CACHE=OFF") {
		configurator.AddTag(TypeDB, "noouterjoincache")
	}
	if strings.Contains(Variables.Get("OPTIMIZER_SWITCH"), "SEMI_JOIN_WITH_CACHE=OFF") {
		configurator.AddTag(TypeDB, "nosemijoincache")
	}
	if strings.Contains(Variables.Get("OPTIMIZER_SWITCH"), "TABLE_ELIMINATION=OFF") {
		configurator.AddTag(TypeDB, "notableelimination")
	}
	if strings.Contains(Variables.Get("SQL_MODE"), "ORACLE") {
		configurator.AddTag(TypeDB, "sqlmodeoracle")
	}
	if Variables.Get("SQL_MODE") == "" {
		configurator.AddTag(TypeDB, "sqlmodeunstrict")
	}
	//index_merge=on
	//index_merge_union=on,
	//index_merge_sort_union=on
	//index_merge_intersection=on
	//index_merge_sort_intersection=off
	//engine_condition_pushdown=on
	//materialization=on
	//semijoin=on
	//partial_match_rowid_merge=on
	//partial_match_table_scan=on,
	//mrr_cost_based=off
	//mrr_sort_keys=on,
	//join_cache_incremental=on,
	//join_cache_hashed=on,
	//join_cache_bka=on,
	//optimize_join_buffer_size=on,
	//orderby_uses_equalities=on
	//condition_pushdown_for_derived=on
	//split_materialized=on//
	//condition_pushdown_for_subquery=on,
	//rowid_filter=on
	//condition_pushdown_from_having=on

	if Variables.Get("TX_ISOLATION") == "READ-COMMITTED" {
		configurator.AddTag(TypeDB, "readcommitted")
	}
	//missing
	if Variables.Get("TX_ISOLATION") == "READ-UNCOMMITTED" {
		configurator.AddTag(TypeDB, "readuncommitted")
	}
	if Variables.Get("TX_ISOLATION") == "REPEATABLE-READ" {
		configurator.AddTag(TypeDB, "reapeatableread")
	}
	if Variables.Get("TX_ISOLATION") == "SERIALIZED" {
		configurator.AddTag(TypeDB, "serialized")
	}

	if Variables.Get("JOIN_CACHE_LEVEL") == "8" {
		configurator.AddTag(TypeDB, "hashjoin")
	}
	if Variables.Get("JOIN_CACHE_LEVEL") == "6" {
		configurator.AddTag(TypeDB, "mrrjoin")
	}
	if Variables.Get("JOIN_CACHE_LEVEL") == "2" {
		configurator.AddTag(TypeDB, "nestedjoin")
	}
	if Variables.Get("LOWER_CASE_TABLE_NAMES") == "1" {
		configurator.AddTag(TypeDB, "lowercasetable")
	}
	if Variables.Get("USER_STAT_TABLES") == "PREFERABLY_FOR_QUERIES" {
		configurator.AddTag(TypeDB, "eits")
	}

	if Variables.Get("CHARACTER_SET_SERVER") == "UTF8MB4" {
		if strings.Contains(Variables.Get("COLLATION_SERVER"), "_ci") {
			configurator.AddTag(TypeDB, "bm4ci")
		} else {
			configurator.AddTag(TypeDB, "bm4cs")
		}
	}
	if Variables.Get("CHARACTER_SET_SERVER") == "UTF8" {
		if strings.Contains(Variables.Get("COLLATION_SERVER"), "_ci") {
			configurator.AddTag(TypeDB, "utf8ci")
		} else {
			configurator.AddTag(TypeDB, "utf8cs")
		}
	}

	//slave_parallel_mode = optimistic
	/*

		tmpmem, err := strconv.ParseUint(Variables.Get("TMP_TABLE_SIZE"), 10, 64)
		if err != nil {
			return err
		}
			qttmp, err := strconv.ParseUint(Variables.Get("MAX_TMP_TABLES"), 10, 64)
			if err != nil {
				return err
			}
			tmpmem = tmpmem * qttmp
			totalmem += tmpmem

			cores, err := strconv.ParseUint(Variables["THREAD_POOL_SIZE"], 10, 64)
			if err != nil {
				return err
			}

			joinmem, err := strconv.ParseUint(Variables["JOIN_BUFFER_SPACE_LIMIT"], 10, 64)
			joinmem = joinmem * cores

			sortmem, err := strconv.ParseUint(Variables["SORT_BUFFER_SIZE"], 10, 64)
	*/
	//
	//	containermem = containermem * int64(sharedmempcts["innodb"]) / 100

	return nil
}

func (configurator *Configurator) GenerateProxyConfig(Datadir string, ClusterDir string, TemplateEnv map[string]string, RepMgrVersion string) error {

	os.RemoveAll(Datadir + "/init")
	// Extract files
	for _, rule := range configurator.Rulesets(TypeProxy) {

		if strings.Contains(rule.Name, "mariadb.svc.mrm.proxy.cnf") {

			for _, variable := range rule.Variables {
				if variable.Class == "file" || variable.Class == "fileprop" {
					err := configurator.WriteProxyConfigFile(Datadir, TemplateEnv, RepMgrVersion, &rule, &variable)
					if err != nil {
						return err
					}
				}
			}
		}
	}
	// processing symlink
	type Link struct {
		Symlink string `json:"symlink"`
		Target  string `json:"target"`
	}
	for _, rule := range configurator.Rulesets(TypeProxy) {
		if strings.Contains(rule.Name, "mariadb.svc.mrm.proxy.cnf") {
			for _, variable := range rule.Variables {
				if variable.Class == "symlink" {
					if configurator.IsFilterInTags(TypeProxy, rule.Filter) || rule.Name == "mariadb.svc.mrm.proxy.cnf" {
						var f Link
						json.Unmarshal([]byte(variable.Value), &f)
						fpath := strings.ReplaceAll(f.Symlink, "%%ENV:SVC_CONF_ENV_BASE_DIR%%/%%ENV:POD%%", Datadir+"/init")
						if configurator.ClusterConfig.IsEligibleForPrinting(config.ConstLogModConfigLoad, config.LvlDbg) || configurator.ClusterConfig.Verbose {
							configurator.Logger.Debugf("Config symlink %s", fpath)
						}
						os.Symlink(f.Target, fpath)

					}
				}
			}
		}
	}
	misc.CopyFile(ClusterDir+"/ca-cert.pem", Datadir+"/init/etc/proxysql/ssl/ca-cert.pem")
	misc.CopyFile(ClusterDir+"/server-cert.pem", Datadir+"/init/etc/proxysql/ssl/server-cert.pem")
	misc.CopyFile(ClusterDir+"/server-key.pem", Datadir+"/init/etc/proxysql/ssl/server-key.pem")
	misc.CopyFile(ClusterDir+"/client-cert.pem", Datadir+"/init/etc/proxysql/ssl/client-cert.pem")
	misc.CopyFile(ClusterDir+"/client-key.pem", Datadir+"/init/etc/proxysql/ssl/client-key.pem")
	misc.CopyFile(ClusterDir+"/ca-cert.pem", Datadir+"/init/data/proxysql-ca.pem")
	misc.CopyFile(ClusterDir+"/server-cert.pem", Datadir+"/init/data/proxysql-cert.pem")
	misc.CopyFile(ClusterDir+"/server-key.pem", Datadir+"/init/data/proxysql-key.pem")
	misc.CopyFile(ClusterDir+"/ca-cert.pem", Datadir+"/init/etc/maxscale/ssl/ca-cert.pem")
	misc.CopyFile(ClusterDir+"/server-cert.pem", Datadir+"/init/etc/maxscale/ssl/server-cert.pem")
	misc.CopyFile(ClusterDir+"/server-key.pem", Datadir+"/init/etc/maxscale/ssl/server-key.pem")
	misc.CopyFile(ClusterDir+"/client-cert.pem", Datadir+"/init/etc/maxscale/ssl/client-cert.pem")
	misc.CopyFile(ClusterDir+"/client-key.pem", Datadir+"/init/etc/maxscale/ssl/client-key.pem")
	misc.CopyFile(ClusterDir+"/ca-cert.pem", Datadir+"/init/etc/haproxy/ssl/ca-cert.pem")
	misc.CopyFile(ClusterDir+"/server-cert.pem", Datadir+"/init/etc/haproxy/ssl/server-cert.pem")
	misc.CopyFile(ClusterDir+"/server-key.pem", Datadir+"/init/etc/haproxy/ssl/server-key.pem")
	misc.CopyFile(ClusterDir+"/client-cert.pem", Datadir+"/init/etc/haproxy/ssl/client-cert.pem")
	misc.CopyFile(ClusterDir+"/client-key.pem", Datadir+"/init/etc/haproxy/ssl/client-key.pem")

	/*if configurator.HaveTag(TypeProxy, "docker") {
		err := misc.ChownR(Datadir+"/init/data", 999, 999)
		if err != nil {
			return fmt.Errorf("Chown failed %q: %s", Datadir+"/init/data", err)
		}
	}*/

	// Stage the APU (Compute) sensor script into the proxy config tarball, mirroring
	// how GenerateDatabaseConfig stages dbjobs_new. The init container extracts the
	// tarball into the shared service FS, and the sensor sidecar -- which shares that
	// FS like the DB jobs container does -- runs init/app_job. No image baking, no
	// moduleset edit: the script ships embedded in the binary via go:embed.
	if scriptBytes, err := share.EmbededDbModuleFS.ReadFile("scripts/app_job.sh"); err == nil {
		appjobPath := filepath.Join(Datadir, "init", "init", "app_job")
		os.MkdirAll(filepath.Dir(appjobPath), 0775)
		content := misc.ExtractKey(string(scriptBytes), TemplateEnv)
		if err := os.WriteFile(appjobPath, []byte(content), 0755); err != nil {
			configurator.Logger.Errorf("Failed to write embedded app_job: %s", err)
		}
	}

	configurator.TarGz(Datadir+"/config.tar.gz", Datadir+"/init")

	return nil
}

// unknown: the options the server's own config check found unknown (normalized names), left out of
// the one file of the single-file mode (#1495); ignored in fragment mode, where loose_ keeps them.
func (configurator *Configurator) GenerateDatabaseConfig(Datadir string, ClusterDir string, RemoteBasedir string, TemplateEnv map[string]string, RepMgrVersion string, preserve bool, unknown map[string]bool) error {

	type File struct {
		Path    string `json:"path"`
		Content string `json:"fmt"`
	}

	// Extract files
	if configurator.ClusterConfig.ProvBinaryInTarball {
		url, err := configurator.ClusterConfig.GetTarballUrl(configurator.ClusterConfig.ProvBinaryTarballName)
		if err != nil {
			return fmt.Errorf("Compliance get binary %s directory  %s", url, err)
		}
		err = misc.DownloadFileTimeout(url, Datadir+"/"+configurator.ClusterConfig.ProvBinaryTarballName, 1200)
		if err != nil {
			return fmt.Errorf("Compliance dowload binary %s directory  %s", url, err)
		}
		misc.Untargz(Datadir+"/init", Datadir+"/"+configurator.ClusterConfig.ProvBinaryTarballName)
	}

	if configurator.ClusterConfig.ProvOrchestrator == config.ConstOrchestratorLocalhost {
		os.RemoveAll(Datadir + "/init/etc")
	} else {
		os.RemoveAll(Datadir + "/init")
	}

	for _, rule := range configurator.Rulesets(TypeDB) {
		if strings.Contains(rule.Name, "mariadb.svc.mrm.db.cnf") {

			for _, variable := range rule.Variables {
				if variable.Class == "file" || variable.Class == "fileprop" {
					err := configurator.WriteDatabaseConfigFile(Datadir, RemoteBasedir, TemplateEnv, RepMgrVersion, &rule, &variable)
					if err != nil {
						return err
					}
				}
			}
		}
	}
	// Galera: the SST must keep the .system mount points (galera_sst_cpat.go)
	if configurator.galeraSplitPathSST() {
		if err := configurator.writeGaleraSSTCpat(Datadir); err != nil {
			return err
		}
	}
	// a ColumnStore child's channel ignores the plugin's tables (columnstore_replication.go)
	if line := TemplateEnv[ColumnstoreReplicateIgnoreEnv]; line != "" {
		if err := configurator.writeColumnstoreReplicateIgnore(Datadir, line); err != nil {
			return err
		}
	}
	// Galera on MariaDB: the SST account is created at datadir init (init/ is the image's
	// /docker-entrypoint-initdb.d), so the bootstrap node holds it before any node joins
	if configurator.galeraSocketSST() {
		sql, err := dbhelper.GaleraSSTAccountInitSQL(config.ConstGaleraSSTSocketUser)
		if err != nil {
			return err
		}
		if err := os.MkdirAll(Datadir+"/init/init", os.FileMode(0775)); err != nil {
			return fmt.Errorf("Compliance create directory %q: %s", Datadir+"/init/init", err)
		}
		if err := os.WriteFile(Datadir+"/init/init/"+galeraSSTAccountInitFile, []byte(sql), 0644); err != nil {
			return fmt.Errorf("Galera SST account init file: %s", err)
		}
	}
	// processing symlink
	type Link struct {
		Symlink string `json:"symlink"`
		Target  string `json:"target"`
	}
	for _, rule := range configurator.Rulesets(TypeDB) {
		if strings.Contains(rule.Name, "mariadb.svc.mrm.db.cnf.generic") {
			for _, variable := range rule.Variables {
				if variable.Class == "symlink" {
					if configurator.IsFilterInTags(TypeDB, rule.Filter) || rule.Name == "mariadb.svc.mrm.db.cnf.generic" {
						var f Link
						json.Unmarshal([]byte(variable.Value), &f)
						fpath := strings.ReplaceAll(f.Symlink, "%%ENV:SVC_CONF_ENV_BASE_DIR%%/%%ENV:POD%%", Datadir+"/init")
						if configurator.ClusterConfig.IsEligibleForPrinting(config.ConstLogModConfigLoad, config.LvlDbg) || configurator.ClusterConfig.Verbose {
							configurator.Logger.Debugf("Config symlink %s", fpath)
						}
						os.Symlink(f.Target, fpath)
						//	keys := strings.Split(variable.Value, " ")
					}
				}
			}
		}
	}

	// single-file mode (#1495): conf.d holds one replication-manager.cnf, the tags' settings merged
	// in the order the server read the fragments, the server's unknown options left out
	if configurator.SingleFile(TypeDB) {
		dropped, err := consolidateConfD(Datadir+"/init/etc/mysql/conf.d", unknown)
		if err != nil {
			return fmt.Errorf("single-file configuration: %w", err)
		}
		for _, d := range dropped {
			configurator.Logger.Infof("Single-file configuration of %s: %s left out, unknown to the server", Datadir, d)
		}
	}

	/*	if configurator.HaveTag(TypeDB, "docker") {
			err := misc.ChownR(Datadir+"/init/data", 999, 999)
			if err != nil {
				return fmt.Errorf("Chown failed %q: %s", Datadir+"/init/data", err)
			}
			err = misc.ChmodR(Datadir+"/init/init", 0755)
			if err != nil {
				return fmt.Errorf("Chown failed %q: %s", Datadir+"/init/init", err)
			}
		}
	*/
	misc.CopyFile(ClusterDir+"/ca-cert.pem", Datadir+"/init/etc/mysql/ssl/ca-cert.pem")
	misc.CopyFile(ClusterDir+"/server-cert.pem", Datadir+"/init/etc/mysql/ssl/server-cert.pem")
	misc.CopyFile(ClusterDir+"/server-key.pem", Datadir+"/init/etc/mysql/ssl/server-key.pem")
	misc.CopyFile(ClusterDir+"/client-cert.pem", Datadir+"/init/etc/mysql/ssl/client-cert.pem")
	misc.CopyFile(ClusterDir+"/client-key.pem", Datadir+"/init/etc/mysql/ssl/client-key.pem")

	rootchk, err := crypto.ChecksumDirectory(Datadir+"/init", false)
	if err == nil {
		os.WriteFile(Datadir+"/init/root-checksum.txt", []byte(rootchk), 0644)
	}

	if preserve && configurator.ClusterConfig.ProvDBConfig {
		// Deploy config override files to the DB:
		// - preserved.cnf: user-set overrides (keep DB runtime values)
		// - delta.cnf: runtime diffs not yet decided (protect current state)
		difflist := []string{"01_preserved.cnf", "02_delta.cnf"}

		// Deploy an empty agreed.cnf to wipe stale entries from previous deployments.
		// The real agreed.cnf stays in repman's datadir for acceptance tracking.
		emptyAgreed := filepath.Join(Datadir, "init/etc/mysql/custom.d/", "03_agreed.cnf")
		if err := os.MkdirAll(filepath.Dir(emptyAgreed), 0755); err != nil {
			configurator.Logger.Errorf("Failed to create custom.d directory: %s", err)
		}
		if err := os.WriteFile(emptyAgreed, []byte("[mysqld]\n"), 0644); err != nil {
			configurator.Logger.Errorf("Failed to write empty agreed.cnf: %s", err)
		}

		for _, fname := range difflist {
			srcpath := filepath.Join(Datadir, fname)
			destpath := filepath.Join(Datadir, "init/etc/mysql/custom.d/", fname)

			// Check if the source file exists before copying. The per-start Galera variables
			// are stripped: a delta written before #2350 (a bootstrap node's gcomm://) must not
			// reach the node, which is often down when its config is deployed again.
			if data, err := os.ReadFile(srcpath); err == nil {
				if err := os.WriteFile(destpath, []byte(config.StripGaleraPerStartVariables(string(data))), 0644); err != nil {
					configurator.Logger.Errorf("Failed to deploy %s: %s", fname, err)
				}
			}
		}
	}

	// Override the dbjobs_new script from the embedded full version.
	// The compliance moduleset variable is truncated at 65535 bytes (MySQL TEXT
	// column limit in the OpenSVC collector), so we replace it with the complete
	// script embedded in the binary via go:embed share/scripts/dbjobs_new.sh.
	if scriptBytes, err := share.EmbededDbModuleFS.ReadFile("scripts/dbjobs_new.sh"); err == nil {
		dbjobsPath := filepath.Join(Datadir, "init", "init", "dbjobs_new")
		os.MkdirAll(filepath.Dir(dbjobsPath), 0775)
		content := misc.ExtractKey(string(scriptBytes), TemplateEnv)
		if err := os.WriteFile(dbjobsPath, []byte(content), 0755); err != nil {
			configurator.Logger.Errorf("Failed to write embedded dbjobs_new: %s", err)
		}
	}

	// The ColumnStore entrypoint (share/scripts/columnstore_entrypoint.sh) with the mcs tag: on
	// the official image the engines bundle brings ColumnStore and the database container runs
	// this script, /docker-entrypoint-initdb.d/columnstore_entrypoint (prov_engines_bundle.go). No
	// extension: the official entrypoint runs *.sh files of that directory at the first start.
	if configurator.HaveTag(TypeDB, "mcs") {
		writeColumnstoreEntrypoint(filepath.Join(Datadir, "init", "init"), configurator.Logger)
		configurator.writeColumnstoreThreads(filepath.Join(Datadir, "init", "init"))
	}

	// Ensure preserved file-path variables have their referenced files in the tarball.
	// When a tag is removed but its variables are preserved, the config fragment stays
	// but the files it references (e.g. encryption key files) are no longer deployed.
	preservedPath := filepath.Join(Datadir, "01_preserved.cnf")
	if preservedData, err := os.ReadFile(preservedPath); err == nil {
		for _, line := range strings.Split(string(preservedData), "\n") {
			line = strings.TrimSpace(line)
			if strings.HasPrefix(line, "#") || line == "" || line == "[mysqld]" {
				continue
			}
			parts := strings.SplitN(line, "=", 2)
			if len(parts) != 2 {
				continue
			}
			value := strings.TrimSpace(parts[1])
			if strings.HasPrefix(value, "/") || strings.HasPrefix(value, "//") {
				cleanPath := filepath.Clean(strings.TrimPrefix(value, "/"))
				srcFile := filepath.Join(Datadir, cleanPath)
				dstFile := filepath.Join(Datadir, "init", cleanPath)
				if _, err := os.Stat(srcFile); err == nil {
					if _, err := os.Stat(dstFile); os.IsNotExist(err) {
						os.MkdirAll(filepath.Dir(dstFile), 0755)
						misc.CopyFile(srcFile, dstFile)
						configurator.Logger.Infof("Preserved file dependency: copied %s to config tarball", cleanPath)
					}
				}
			}
		}
	}

	configurator.TarGz(Datadir+"/config.tar.gz", Datadir+"/init")

	return nil
}

func (configurator *Configurator) GetDatabaseDynamicConfig(filter string, cmd string, Datadir string) (string, error) {
	mydynamicconf := ""
	// processing symlink
	type Link struct {
		Symlink string `json:"symlink"`
		Target  string `json:"target"`
	}
	for _, rule := range configurator.Rulesets(TypeDB) {
		if strings.Contains(rule.Name, "mariadb.svc.mrm.db.cnf.generic") {
			for _, variable := range rule.Variables {
				if variable.Class == "symlink" {
					if configurator.IsFilterInTags(TypeDB, rule.Filter) || rule.Name == "mariadb.svc.mrm.db.cnf.generic" {
						if configurator.ClusterConfig.IsEligibleForPrinting(config.ConstLogModConfigLoad, config.LvlDbg) || configurator.ClusterConfig.Verbose {
							configurator.Logger.Debugf("content %s %s", filter, rule.Filter)
						}
						if filter == "" || filterMatchesTag(rule.Filter, filter) {
							var f Link
							json.Unmarshal([]byte(variable.Value), &f)
							fpath := Datadir + "/init/etc/mysql/conf.d/"
							if configurator.ClusterConfig.IsEligibleForPrinting(config.ConstLogModConfigLoad, config.LvlDbg) || configurator.ClusterConfig.Verbose {
								configurator.Logger.Debugf("Config symlink %s , %s", fpath, f.Target)
							}

							file, err := os.Open(fpath + f.Target)
							if err == nil {
								// a command is a comment line "# <cmd>: <statements>" (also "# # <cmd>:", as
								// the spider, memory and optimizer templates write theirs, taken as before);
								// any other line that mentions cmd (a comment about it: the S3 engine's
								// "(no mariadb_command)") is skipped and said once per file, never the end of
								// the other tags'
								commandLine := regexp.MustCompile(`^[\s#]*` + regexp.QuoteMeta(cmd) + `\s*:`)
								mentioned := false
								scanner := bufio.NewScanner(file)
								for scanner.Scan() {
									if configurator.ClusterConfig.IsEligibleForPrinting(config.ConstLogModConfigLoad, config.LvlDbg) || configurator.ClusterConfig.Verbose {
										configurator.Logger.Debugf("content: %s", scanner.Text())
									}
									line := scanner.Text()
									if !strings.Contains(line, cmd) {
										continue
									}
									if !commandLine.MatchString(line) {
										if !mentioned {
											mentioned = true
											configurator.Logger.Warnf("Dynamic config of %s: a line mentions %s without being a command (# %s: <statements>), skipped: %s", f.Target, cmd, cmd, strings.TrimSpace(line))
										}
										continue
									}
									// the statements: up to the next ':' as before (a ':' inside them cut them
									// there before this change too)
									mydynamicconf = mydynamicconf + strings.Split(line, ":")[1]
								}
								file.Close()

							} else {
								return mydynamicconf, fmt.Errorf("Error in dynamic config: %s", err)
							}
						}
					}
				}
			}
		}
	}
	return mydynamicconf, nil
}

// GetTagSQL extracts the SQL for a compliance module tag directly from the in-memory
// module — no deployed files required.
//
// tagName is matched against each ruleset's fset_name (e.g. "with_sec_localinfile",
// "default_security").  cmdPrefix is one of "mariadb_command", "mysql_command",
// "mariadb_default", or "mysql_default".
//
// Returns the raw SQL string after the colon (may contain multiple semicolon-separated
// statements) or "" when the tag or prefix is not found.
func (configurator *Configurator) GetTagSQL(tagName, cmdPrefix string) string {
	type fileVar struct {
		Fmt string `json:"fmt"`
	}
	commentPrefix := "# " + cmdPrefix + ":"
	var result strings.Builder
	for _, rule := range configurator.Rulesets(TypeDB) {
		if !filterMatchesTag(rule.Filter, tagName) {
			continue
		}
		for _, variable := range rule.Variables {
			if variable.Class != "file" {
				continue
			}
			var fv fileVar
			if err := json.Unmarshal([]byte(variable.Value), &fv); err != nil {
				continue
			}
			for _, line := range strings.Split(fv.Fmt, "\n") {
				trimmed := strings.TrimSpace(line)
				if strings.HasPrefix(trimmed, commentPrefix) {
					sql := strings.TrimSpace(strings.TrimPrefix(trimmed, commentPrefix))
					result.WriteString(sql)
				}
			}
		}
	}
	return result.String()
}

// GetTagMyCnf returns the my.cnf snippet from a compliance module tag's cnf fmt content.
// It extracts the non-comment, non-empty lines starting from the first [section] header.
// tagName is matched against each ruleset's fset_name.
func (configurator *Configurator) GetTagMyCnf(tagName string) string {
	type fileVar struct {
		Path string `json:"path"`
		Fmt  string `json:"fmt"`
	}
	type symlinkVar struct {
		Target string `json:"target"`
	}
	// Flatten: remove underscores for comparison so tag "nodoublewrite" matches
	// var_name "db_cnf_disk_no_doublewrite" (which flattens to "dbcnfdisknodoublewrite").
	tagFlat := strings.ReplaceAll(strings.ToLower(tagName), "_", "")

	// Pass 1: direct match by filter (fset_name) or flattened var_name.
	for _, rule := range configurator.Rulesets(TypeDB) {
		if !strings.Contains(rule.Name, "mariadb.svc.mrm.db.cnf") {
			continue
		}
		filterMatch := rule.Filter != "" && filterMatchesTag(rule.Filter, tagName)
		for _, variable := range rule.Variables {
			if variable.Class != "file" {
				continue
			}
			varFlat := strings.ReplaceAll(strings.ToLower(variable.Name), "_", "")
			if !filterMatch && !strings.Contains(varFlat, tagFlat) {
				continue
			}
			var fv fileVar
			if err := json.Unmarshal([]byte(variable.Value), &fv); err != nil {
				continue
			}
			if !strings.HasSuffix(fv.Path, ".cnf") {
				continue
			}
			return configurator.extractCnfContent(fv.Fmt)
		}
		// Pass 2: if filter matched but no file variable found (only symlink),
		// resolve the symlink target filename and find it in the generic ruleset.
		if filterMatch {
			for _, variable := range rule.Variables {
				if variable.Class != "symlink" {
					continue
				}
				var sv symlinkVar
				if err := json.Unmarshal([]byte(variable.Value), &sv); err != nil {
					continue
				}
				targetFile := filepath.Base(sv.Target)
				if !strings.HasSuffix(targetFile, ".cnf") {
					continue
				}
				// Search the generic ruleset for a file with this path basename.
				return configurator.getFileContentByBasename(targetFile)
			}
		}
	}
	return ""
}

// extractCnfContent returns all non-empty lines from a cnf fmt field.
func (configurator *Configurator) extractCnfContent(fmt string) string {
	var result strings.Builder
	for _, line := range strings.Split(fmt, "\n") {
		if strings.TrimSpace(line) != "" {
			result.WriteString(line + "\n")
		}
	}
	return strings.TrimSpace(result.String())
}

// getFileContentByBasename finds a file variable by its path basename across
// all rulesets and returns its content. Used to resolve symlink targets.
func (configurator *Configurator) getFileContentByBasename(basename string) string {
	type fileVar struct {
		Path string `json:"path"`
		Fmt  string `json:"fmt"`
	}
	for _, rule := range configurator.Rulesets(TypeDB) {
		if !strings.Contains(rule.Name, "mariadb.svc.mrm.db.cnf") {
			continue
		}
		for _, variable := range rule.Variables {
			if variable.Class != "file" {
				continue
			}
			var fv fileVar
			if err := json.Unmarshal([]byte(variable.Value), &fv); err != nil {
				continue
			}
			if filepath.Base(fv.Path) == basename {
				return configurator.extractCnfContent(fv.Fmt)
			}
		}
	}
	return ""
}

// ParseVariableNamesFromCnf extracts MySQL/MariaDB variable names from cnf
// file content. Parses lines like "innodb_buffer_pool_size=128M" and returns
// a deduplicated list of normalised variable names (lowercase, hyphens→underscores).
// This is a standalone function — it works on any cnf string, not on a tag.
func ParseVariableNamesFromCnf(cnf string) []string {
	if cnf == "" {
		return nil
	}
	seen := make(map[string]bool)
	var names []string
	for _, line := range strings.Split(cnf, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "[") || strings.HasPrefix(line, "#") || strings.HasPrefix(line, "!") {
			continue
		}
		// Skip lines that look like shell commands or template macros
		if strings.HasPrefix(line, "@") || strings.HasPrefix(line, "if ") ||
			strings.HasPrefix(line, "mariadb_") || strings.HasPrefix(line, "mysql_") ||
			strings.Contains(line, "$(") || strings.Contains(line, "${") ||
			strings.Contains(line, "%%ENV:") {
			continue
		}
		parts := strings.SplitN(line, "=", 2)
		varName := NormaliseVariableName(parts[0])
		if varName != "" && !seen[varName] {
			seen[varName] = true
			names = append(names, varName)
		}
	}
	return names
}

func (configurator *Configurator) WriteDatabaseConfigFile(Datadir string, RemoteBasedir string, TemplateEnv map[string]string, RepMgrVersion string, rule *config.ComplianceRuleset, variable *config.ComplianceVariable) error {

	type File struct {
		Path    string `json:"path"`
		Content string `json:"fmt"`
	}

	var f File
	json.Unmarshal([]byte(variable.Value), &f)
	fpath := strings.ReplaceAll(f.Path, "%%ENV:SVC_CONF_ENV_BASE_DIR%%/%%ENV:POD%%", Datadir+"/init")
	dir := filepath.Dir(fpath)
	if configurator.ClusterConfig.IsEligibleForPrinting(config.ConstLogModConfigLoad, config.LvlDbg) || configurator.ClusterConfig.Verbose {
		configurator.Logger.Debugf("Config create %s", fpath)
	}

	// create directory
	if _, err := os.Stat(dir); os.IsNotExist(err) {
		err := os.MkdirAll(dir, os.FileMode(0775))
		if err != nil {
			return fmt.Errorf("Compliance create directory %q: %s", dir, err)
		}
	}

	if len(fpath) > 0 && fpath[len(fpath)-1:] != "/" && (configurator.IsFilterInTags(TypeDB, rule.Filter) || rule.Name == "mariadb.svc.mrm.db.cnf.generic") {
		content := misc.ExtractKey(f.Content, TemplateEnv)

		if configurator.IsFilterInTags(TypeDB, "docker") && configurator.ClusterConfig.ProvOrchestrator != config.ConstOrchestratorLocalhost {
			// Absolute .system paths, Galera included. Galera used to drop every file holding
			// ./.system unless it also said "exclude" or "ignore": default_path.cnf says
			// ignore_db_dir, so it kept its RELATIVE paths and mariadb-backup --move-back
			// built /var/lib/mysql./.system/aria (no separator) on the joiner. With absolute
			// paths and the [sst] cpat keeping the .system mount points (galera_sst_cpat.go),
			// the split path layout joins (dev3 galera-sst 2026-10-10).
			content = strings.ReplaceAll(content, "./.system", "/var/lib/mysql/.system")
		}

		if configurator.ClusterConfig.ProvOrchestrator == config.ConstOrchestratorLocalhost {
			content = strings.ReplaceAll(content, "includedir ..", "includedir "+RemoteBasedir+"/init")
			content = strings.ReplaceAll(content, "../etc/mysql", RemoteBasedir+"/init/etc/mysql")

		} else if configurator.ClusterConfig.ProvOrchestrator == config.ConstOrchestratorSlapOS {
			content = strings.ReplaceAll(content, "includedir ..", "includedir "+RemoteBasedir+"/")
			content = strings.ReplaceAll(content, "../etc/mysql", RemoteBasedir+"/etc/mysql")
			content = strings.ReplaceAll(content, "./.system", RemoteBasedir+"/var/lib/mysql/.system")
		}

		if configurator.IsFilterInTags(TypeDB, "wsrep") {
			content = galeraISTRecvBind(content) // IST listener without resolving its own name
		}
		var stripped []string
		content, stripped = FilterRootPassword(fpath, content, TemplateEnv["%%ENV:SVC_CONF_ENV_MYSQL_ROOT_PASSWORD%%"], configurator.SSTAuthFor(TemplateEnv["%%ENV:SVC_CONF_ENV_SST_METHOD%%"]))
		if len(stripped) > 0 {
			if pw := TemplateEnv["%%ENV:SVC_CONF_ENV_MYSQL_ROOT_PASSWORD%%"]; len(pw) < shortRootPasswordLen {
				// a short password matches more values by chance: say what was removed, loudly
				configurator.Logger.Warnf("Config %s: root password shorter than %d characters, %d line(s) commented out (%s): check that none was a value equal to it by chance (#1960)", fpath, shortRootPasswordLen, len(stripped), strings.Join(stripped, ", "))
			}
			configurator.Logger.Infof("Config %s: root password removed from %s (#1960)", fpath, strings.Join(stripped, ", "))
		}
		var refused []string
		if content, refused = FilterOptimizerSwitch(content, dbVersionOf(TemplateEnv)); len(refused) > 0 {
			configurator.Logger.Infof("Config %s: optimizer_switch flags %s left out, %s refuses them", fpath, strings.Join(refused, ", "), TemplateEnv[DBVersionEnv])
		}

		outFile, err := os.Create(fpath)
		if err != nil {
			return fmt.Errorf("Compliance create file failed %q: %s", fpath, err)
		} else {
			if !strings.Contains(content, "# Generated by Signal18 replication-manager") {
				_, err = fmt.Fprintf(outFile, "# %s", TemplateEnv["%%ENV:GENLINE%%"])
				if err != nil {
					outFile.Close()
					return fmt.Errorf("Compliance writing header file failed %q: %s", fpath, err)
				}
			}

			_, err = outFile.WriteString(content)
			if err != nil {
				outFile.Close()
				return fmt.Errorf("Compliance writing file failed %q: %s", fpath, err)
			}
			if configurator.ClusterConfig.IsEligibleForPrinting(config.ConstLogModConfigLoad, config.LvlDbg) || configurator.ClusterConfig.Verbose {
				configurator.Logger.Debugf("Variable name %s", variable.Name)
			}
		}

	}
	return nil
}

func (configurator *Configurator) WriteProxyConfigFile(Datadir string, TemplateEnv map[string]string, RepMgrVersion string, rule *config.ComplianceRuleset, variable *config.ComplianceVariable) error {

	type File struct {
		Path    string `json:"path"`
		Content string `json:"fmt"`
	}

	var f File
	json.Unmarshal([]byte(variable.Value), &f)
	fpath := strings.ReplaceAll(f.Path, "%%ENV:SVC_CONF_ENV_BASE_DIR%%/%%ENV:POD%%", Datadir+"/init")
	dir := filepath.Dir(fpath)
	if configurator.ClusterConfig.IsEligibleForPrinting(config.ConstLogModConfigLoad, config.LvlDbg) || configurator.ClusterConfig.Verbose {
		configurator.Logger.Debugf("Config create %s", fpath)
	}

	// create directory
	if _, err := os.Stat(dir); os.IsNotExist(err) {
		err := os.MkdirAll(dir, os.FileMode(0775))
		if err != nil {
			return fmt.Errorf("Compliance create directory %q: %s", dir, err)
		}
	}

	if configurator.ClusterConfig.IsEligibleForPrinting(config.ConstLogModConfigLoad, config.LvlDbg) || configurator.ClusterConfig.Verbose {
		configurator.Logger.Debugf("rule %s filter %s %t", rule.Name, rule.Filter, configurator.IsFilterInTags(TypeProxy, rule.Filter))
	}

	if fpath[len(fpath)-1:] != "/" && (configurator.IsFilterInTags(TypeProxy, rule.Filter) || rule.Filter == "") {
		content := misc.ExtractKey(f.Content, TemplateEnv)
		outFile, err := os.Create(fpath)
		if err != nil {
			return fmt.Errorf("Compliance create file failed %q: %s", fpath, err)
		} else {
			// Check if we have # %%ENV:GENLINE%% in content to place the header on the next line
			if !strings.Contains(content, "# Generated by Signal18 replication-manager") {
				_, err = fmt.Fprintf(outFile, "# %s", TemplateEnv["%%ENV:GENLINE%%"])
				if err != nil {
					outFile.Close()
					return fmt.Errorf("Compliance writing header file failed %q: %s", fpath, err)
				}
			}
			_, err = outFile.WriteString(content)
			if err != nil {
				outFile.Close()
				return fmt.Errorf("Compliance writing file failed %q: %s", fpath, err)
			}

			if configurator.ClusterConfig.IsEligibleForPrinting(config.ConstLogModConfigLoad, config.LvlDbg) || configurator.ClusterConfig.Verbose {
				configurator.Logger.Debugf("Variable name %s", variable.Name)
			}
		}
	}

	return nil
}
