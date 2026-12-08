// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/BurntSushi/toml"
	"github.com/signal18/replication-manager/cluster/replplugin/wire"
	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/state"
)

// The S3 CDC stream between replication-manager instances (CDC_CORE.md "The S3 stream", #2473).
// The source cluster publishes the tables of replication-plugin-publish-tables into a bucket
// prefix (publish.toml: the plugin repl-mariadb-mariadb-cdc in its capture role, the cluster's
// master as its source); the destination cluster applies them to its master (feed.toml: the
// same plugin in its apply role). The bucket and its storage are the link's settings on each
// side: an S3 provider of the cluster, a bucket (empty: the provider's own), a prefix. An empty
// provider is the off switch. A provider reached with the Cloud18 SSO gives keys of an hour:
// the source gets them for its Cloud18 account (replication-plugin-publish-cloud18-user,
// empty: the account this instance is registered with; another account it holds no login for
// is refused), the destination signs in with the account and password of its link
// (replication-plugin-feed-cloud18-user and -password, in the credential store); both reach
// that account's folder (the token's sub). The keys go to the plugin in its environment and
// are renewed on its stdin (wire.InputS3Credentials), never written to a file or a log.

const (
	publishTOMLName = "publish.toml"
	// replStreamPlugin: the plugin of both ends, MariaDB to MariaDB (InnoDB)
	replStreamPlugin = "innodb"
)

// replStreamKeysRenew: the keys pushed again to a running plugin this often (they live an hour)
var replStreamKeysRenew = 20 * time.Minute

var replStreamNameRe = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)

// ReplicationStreamRoot is the top segment of every stream's path in a bucket:
// publishers/<replication plugin>/<source instance uri>/<source cluster>
const ReplicationStreamRoot = "publishers"

// CheckReplicationStreamName refuses a part of the stream's path that is not a plain name.
func CheckReplicationStreamName(v string) error {
	if v == "" || replStreamNameRe.MatchString(v) && v != "." && v != ".." {
		return nil
	}
	return fmt.Errorf("%q: letters, digits, '.', '_' and '-'", v)
}

// ReplicationStreamPath is the path of one index stream in the bucket (Stéphane's layout, #2473,
// CDC_S3_STREAM.md): publishers/<replication plugin>/<source instance uri>/<source
// cluster>/<index>, every part a plain name, the index all for the whole published pattern;
// under the Cloud18 account's folder with the Cloud18 SSO.
func ReplicationStreamPath(uri, cluster, plugin, index string) (string, error) {
	parts := []string{plugin, uri, cluster, index}
	names := []string{"the replication plugin", "the source instance URI", "the source cluster", "the index"}
	for i, p := range parts {
		if p == "" {
			return "", fmt.Errorf("the stream's path needs %s", names[i])
		}
		if err := CheckReplicationStreamName(p); err != nil {
			return "", fmt.Errorf("%s %w", names[i], err)
		}
	}
	return ReplicationStreamRoot + "/" + strings.Join(parts, "/"), nil
}

// CheckReplicationTablePatterns refuses a list that is not schema.table or schema.*, comma separated.
func CheckReplicationTablePatterns(v string) error {
	for _, p := range strings.Split(v, ",") {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		s, t, ok := strings.Cut(p, ".")
		if !ok || s == "" || t == "" || strings.ContainsAny(s, "*`") || (t != "*" && strings.ContainsAny(t, ".*`")) {
			return fmt.Errorf("%q: schema.table or schema.*", p)
		}
	}
	return nil
}

// SetReplicationStreamS3Provider sets the provider of the publish or the S3 feed: one of the
// cluster's providers, or empty (the off switch).
func (cluster *Cluster) SetReplicationStreamS3Provider(setting, value string) error {
	v := strings.TrimSpace(value)
	if v != "" {
		if _, ok := cluster.s3ProviderNamed(v); !ok {
			return fmt.Errorf("invalid value for %s: %q is not an S3 provider of the cluster", setting, v)
		}
	}
	if setting == "replication-plugin-publish-s3-provider" {
		cluster.Conf.ReplicationPluginPublishS3Provider = v
	} else {
		cluster.Conf.ReplicationPluginFeedS3Provider = v
	}
	return nil
}

func (cluster *Cluster) s3ProviderNamed(name string) (config.S3Provider, bool) {
	for _, p := range cluster.GetS3ProvidersSnapshot() {
		if p.Name == name {
			return p, true
		}
	}
	return config.S3Provider{}, false
}

func (cluster *Cluster) replPublishPath() string {
	return filepath.Join(cluster.replPluginDir(), publishTOMLName)
}

// replStreamTOML is the TOML of one end (publish or feed) of index stream index: publish.toml or
// feed.toml for all, publish-<index>.toml or feed-<index>.toml for a named index.
func (cluster *Cluster) replStreamTOML(side, index string) string {
	if index == "" || index == config.ReplicationStreamAll {
		if side == "publish" {
			return cluster.replPublishPath()
		}
		return cluster.replFeedPath()
	}
	return filepath.Join(cluster.replPluginDir(), side+"-"+index+".toml")
}

// replStreamTOMLs are the TOMLs of one side there are, by index stream (all included).
func (cluster *Cluster) replStreamTOMLs(side string) map[string]string {
	out := map[string]string{}
	if p := cluster.replStreamTOML(side, config.ReplicationStreamAll); fileExists(p) {
		out[config.ReplicationStreamAll] = p
	}
	paths, _ := filepath.Glob(filepath.Join(cluster.replPluginDir(), side+"-*.toml"))
	for _, p := range paths {
		out[strings.TrimSuffix(strings.TrimPrefix(filepath.Base(p), side+"-"), ".toml")] = p
	}
	return out
}

// replFeedIndexes are the index streams the S3 feed reads: the cluster's table-mode indexes, by
// name, or the publish's all when it names none (CDC_S3_STREAM.md: the destination names the
// indexes it reads). nil def for all.
func (cluster *Cluster) replFeedIndexes() ([]string, map[string]*wire.Index) {
	defs := map[string]*wire.Index{}
	var names []string
	for _, e := range cluster.Conf.ReplicationPluginIndexList() {
		names = append(names, e.Name)
		d := &wire.Index{Name: e.Name, Mode: "table", Schema: e.SlaveSchema, Table: e.SlaveTable, Tables: e.Tables, Init: "select",
			PartitionColumn: e.PartitionColumn, PartitionPeriod: e.PartitionPeriod, PartitionsAhead: e.PartitionsAhead, TargetEngine: e.TargetEngine}
		if !e.TableMode() {
			// an index of a query: its publisher unpacks it at each cut (rows and changed source
			// keys), the reader needs no source (CDC_S3_STREAM.md, decided 1)
			d.Mode, d.SQL, d.Tables, d.DocID, d.Generation = "", e.SQL, nil, e.DocID, e.Generation
		}
		defs[e.Name] = d
	}
	if len(names) == 0 {
		return []string{config.ReplicationStreamAll}, defs
	}
	sort.Strings(names)
	return names, defs
}

// replPublishIndexes are the index streams the publish captures: all when
// replication-plugin-publish-tables names tables, and each table-mode index a subscriber declares
// (its definition the first subscriber's).
func (cluster *Cluster) replPublishIndexes(subs []wire.S3Subscriber) ([]string, map[string]*wire.Index) {
	defs := map[string]*wire.Index{}
	var names []string
	if strings.TrimSpace(cluster.Conf.ReplicationPluginPublishTables) != "" {
		names = append(names, config.ReplicationStreamAll)
	}
	for _, s := range subs {
		if s.Index == nil || s.Stream == "" || s.Stream == config.ReplicationStreamAll || defs[s.Stream] != nil {
			continue
		}
		if CheckReplicationStreamName(s.Stream) != nil || (s.Index.TableMode() && len(s.Index.Tables) == 0) || (!s.Index.TableMode() && strings.TrimSpace(s.Index.SQL) == "") {
			continue
		}
		d := *s.Index
		d.Name, d.Init = s.Stream, "select"
		defs[s.Stream] = &d
		names = append(names, s.Stream)
	}
	sort.Strings(names)
	return names, defs
}

// replStreamIdentity is the Cloud18 identity of a stream's SSO keys, nil for the account this
// instance is registered with (its own login, cluster_s3_sso.go). The account is the one the
// link runs as, recorded when a Cloud18 user started it (replication-plugin-publish-cloud18-user
// on the source, replication-plugin-feed-cloud18-user on the destination: the source's account,
// the same folder): the registered account needs no password; another one signs in with the
// password of the link, kept in the credential store. None recorded: refused, never another folder.
func (cluster *Cluster) replStreamIdentity(publish bool) (func() (string, string, error), error) {
	user, passKey, userKey := cluster.Conf.ReplicationPluginFeedCloud18User, "replication-plugin-feed-cloud18-password", "replication-plugin-feed-cloud18-user"
	if publish {
		user, passKey, userKey = cluster.Conf.ReplicationPluginPublishCloud18User, "replication-plugin-publish-cloud18-password", "replication-plugin-publish-cloud18-user"
	}
	user = strings.TrimSpace(user)
	if user == "" {
		return nil, fmt.Errorf("no Cloud18 account recorded for the link (%s): a Cloud18 user starts it (sets its provider or switches it on), the link then runs as that account", userKey)
	}
	if strings.EqualFold(user, cluster.Conf.Cloud18RegisteredUser()) {
		if err := cluster.Cloud18SSOReady(); err != nil {
			return nil, err
		}
		return nil, nil
	}
	pass := cluster.Conf.GetDecryptedValue(passKey)
	if pass == "" {
		return nil, fmt.Errorf("the link runs as the Cloud18 account %s, not the one this replication-manager is registered with: set %s, that account's password", user, passKey)
	}
	return func() (string, string, error) { return cluster.Conf.Cloud18AccountToken(user, pass) }, nil
}

// replStreamKeys gives the keys of a stream's storage now, renewed by each call.
type replStreamKeys func() (wire.S3Credentials, error)

// replStream resolves the bucket, prefix and keys of the publish (publish) or the S3 feed.
func (cluster *Cluster) replStream(publish bool, index string) (wire.S3Stream, replStreamKeys, error) {
	providerName, bucket := cluster.Conf.ReplicationPluginFeedS3Provider, cluster.Conf.ReplicationPluginFeedS3Bucket
	var prefix string
	var err error
	if publish {
		providerName, bucket = cluster.Conf.ReplicationPluginPublishS3Provider, cluster.Conf.ReplicationPluginPublishS3Bucket
		uri := cluster.Conf.Cloud18InstanceURI()
		if uri == "" {
			return wire.S3Stream{}, nil, errors.New("this replication-manager has no instance URI (cloud18-domain, cloud18-sub-domain, cloud18-sub-domain-zone): the stream's path starts with it")
		}
		prefix, err = ReplicationStreamPath(uri, cluster.Name, CanonicalReplicationPluginName(replStreamPlugin), index)
	} else {
		plugin := cluster.Conf.ReplicationPluginFeedS3Plugin
		if plugin == "" {
			plugin = CanonicalReplicationPluginName(replStreamPlugin)
		}
		prefix, err = ReplicationStreamPath(cluster.Conf.ReplicationPluginFeedS3SourceUri, cluster.Conf.ReplicationPluginFeedS3SourceCluster, plugin, index)
	}
	if err != nil {
		return wire.S3Stream{}, nil, err
	}
	p, ok := cluster.s3ProviderNamed(strings.TrimSpace(providerName))
	if !ok {
		return wire.S3Stream{}, nil, fmt.Errorf("S3 provider %q is not a provider of the cluster", providerName)
	}
	endpoint, region, accessKey, secretKey := cluster.resolveProviderEffectiveValues(&p)
	if bucket == "" {
		bucket = strings.Trim(p.Bucket, "/")
	}
	if bucket == "" && p.Name == ConstCloud18Provider {
		bucket = cluster.Conf.BackupStreamingBucket
	}
	if bucket == "" {
		return wire.S3Stream{}, nil, fmt.Errorf("no bucket: set the link's bucket, provider %s has none of its own", p.Name)
	}
	st := wire.S3Stream{Endpoint: endpoint, Region: region, Bucket: bucket, Prefix: prefix}
	if !p.Cloud18SSO {
		// a provider with its own keys: the bucket is made when missing; the keys do not change
		st.EnsureBucket = true
		return st, func() (wire.S3Credentials, error) {
			return wire.S3Credentials{AccessKey: accessKey, SecretKey: secretKey}, nil
		}, nil
	}
	// the Cloud18 SSO: the storage delivers its bucket, the account's folder is the token's sub
	identity, err := cluster.replStreamIdentity(publish)
	if err != nil {
		return wire.S3Stream{}, nil, err
	}
	creds, src, err := cluster.newCloud18SSOCredentialsFor(endpoint, region, p.RoleArn, identity)
	if err != nil {
		return wire.S3Stream{}, nil, err
	}
	sub := src.User()
	if sub == "" {
		return wire.S3Stream{}, nil, errors.New("Cloud18 SSO: the identity has no sub, no folder to use")
	}
	if prefix != sub && !strings.HasPrefix(prefix, sub+"/") {
		st.Prefix = sub + "/" + prefix
	}
	return st, func() (wire.S3Credentials, error) {
		v, err := creds.Get()
		if err != nil {
			return wire.S3Credentials{}, err
		}
		if u := src.User(); u != sub {
			return wire.S3Credentials{}, fmt.Errorf("Cloud18 SSO: the keys are now of another folder (%s, the stream is in %s's): refused", u, sub)
		}
		return wire.S3Credentials{AccessKey: v.AccessKeyID, SecretKey: v.SecretAccessKey, SessionToken: v.SessionToken}, nil
	}, nil
}

// replStreamTables expands schema.* on the master's table dictionary: one table-mode index
// per table (a table added later is one more index and its own init, the others keep theirs),
// slave_schema its own schema: on the other instance it keeps its name.
func replStreamIndexes(patterns string, tables []string) []wire.Index {
	known := map[string]bool{}
	var out []wire.Index
	add := func(schema, table string) {
		k := strings.ToLower(schema + "." + table)
		if known[k] {
			return
		}
		known[k] = true
		out = append(out, wire.Index{Name: schema + "." + table, Mode: "table", Schema: schema, Tables: []string{schema + "." + table}, Init: "select"})
	}
	for _, p := range strings.Split(patterns, ",") {
		s, t, ok := strings.Cut(strings.TrimSpace(p), ".")
		if !ok || s == "" || t == "" {
			continue
		}
		if t != "*" {
			add(s, t)
			continue
		}
		var names []string
		for _, full := range tables {
			if ts, tt, ok := strings.Cut(full, "."); ok && ts == s { // a schema name is case-sensitive on the server
				names = append(names, tt)
			}
		}
		sort.Strings(names)
		for _, n := range names {
			add(s, n)
		}
	}
	return out
}

// replPublishConfig is the publish TOML from the settings; ok false when there is none or it
// can not run now (the state says why).
func (cluster *Cluster) replPublishConfig(index string, def *wire.Index) (wire.Config, replStreamKeys, bool) {
	if strings.TrimSpace(cluster.Conf.ReplicationPluginPublishS3Provider) == "" {
		return wire.Config{}, nil, false
	}
	refuse := func(why string) (wire.Config, replStreamKeys, bool) {
		cluster.SetState("ERR00132", state.State{ErrType: config.LvlErr, ErrDesc: fmt.Sprintf(clusterError["ERR00132"], "publish", cluster.Name, why), ErrFrom: "REPL"})
		return wire.Config{}, nil, false
	}
	if cluster.isPostgresCluster() {
		return refuse("the S3 stream publishes a MariaDB binlog")
	}
	m := cluster.GetMaster()
	if m == nil {
		return wire.Config{}, nil, false
	}
	var tables []string
	for _, t := range m.GetDictTables() {
		if t != nil {
			tables = append(tables, t.TableSchema+"."+t.TableName)
		}
	}
	var idx []wire.Index
	if def != nil {
		idx = []wire.Index{*def} // a subscriber's index: its tables only (the filtered capture)
	} else {
		idx = replStreamIndexes(cluster.Conf.ReplicationPluginPublishTables, tables)
	}
	if len(idx) == 0 {
		return refuse("replication-plugin-publish-tables gives no table (a schema.* is read from the master's tables: wait for the schema monitor, or name the tables)")
	}
	st, keys, err := cluster.replStream(true, index)
	if err != nil {
		return refuse(err.Error())
	}
	return wire.Config{
		Plugin:              replStreamPlugin,
		Enabled:             true,
		Role:                wire.RoleCapture,
		Transport:           wire.TransportS3,
		S3:                  st,
		SourceCluster:       "", // the master as the tick reads it: rewritten when it changes
		Source:              wire.Endpoint{Host: m.Host, Port: atoiPort(m.Port), User: cluster.GetDbUser()},
		ServerID:            columnstorePluginServerID(cluster.Name + "/publish/" + index),
		BatchTimeoutMs:      cluster.replPluginCheckpointMs(),
		Threads:             cluster.Conf.ReplicationPluginThreads,
		ThreadsMax:          cluster.Conf.ReplicationPluginThreadsMax,
		RebuildThreads:      cluster.Conf.ReplicationPluginRebuildThreads,
		DDLTimeoutMs:        cluster.Conf.ReplicationPluginDdlTimeout * 1000,
		SwitchTimeoutMs:     cluster.Conf.ReplicationPluginSwitchTimeout * 1000,
		PackThreads:         cluster.Conf.ReplicationPluginPackThreads,
		RestoreBatchMB:      cluster.Conf.ReplicationPluginRestoreBatchMB(),
		SpoolMaxMB:          cluster.Conf.ReplicationPluginSpoolMaxMB(),
		NoShadow:            !cluster.Conf.ReplicationPluginReloadShadow,
		NoPkOnly:            !cluster.Conf.ReplicationPluginIndexPkOnly,
		ColumnstoreVersions: cluster.Conf.ReplicationPluginColumnstoreVersions,
		ColumnstoreCpimport: cluster.Conf.ReplicationPluginColumnstoreCpimport,
		CpimportBind:        cluster.Conf.BindAddr,
		CpimportPorts:       cluster.Conf.SchedulerSenderPorts,
		S3Compression:       cluster.Conf.ReplicationPluginS3Compression,
		Indexes:             idx,
	}, keys, true
}

// replFeedS3Config is the S3 feed's TOML: the apply end on this cluster's master.
func (cluster *Cluster) replFeedS3Config(index string) (wire.Config, replStreamKeys, bool) {
	refuse := func(why string) (wire.Config, replStreamKeys, bool) {
		cluster.SetState("ERR00132", state.State{ErrType: config.LvlErr, ErrDesc: fmt.Sprintf(clusterError["ERR00132"], "feed", cluster.Name, why), ErrFrom: "REPL"})
		return wire.Config{}, nil, false
	}
	if strings.TrimSpace(cluster.Conf.ReplicationPluginFeedSourceCluster) != "" {
		return refuse("replication-plugin-feed-source-cluster and replication-plugin-feed-s3-provider are both set: one feed source")
	}
	tm := cluster.GetMaster()
	if tm == nil {
		return wire.Config{}, nil, false
	}
	st, keys, err := cluster.replStream(false, index)
	if err != nil {
		return refuse(err.Error())
	}
	schemaMap, err := wire.ParseSchemaMap(cluster.Conf.ReplicationPluginFeedSchemaMap)
	if err != nil {
		return refuse("replication-plugin-feed-schema-map: " + err.Error())
	}
	return wire.Config{
		SchemaMap:           schemaMap,
		Plugin:              replStreamPlugin,
		Enabled:             true,
		Role:                wire.RoleApply,
		Transport:           wire.TransportS3,
		S3:                  st,
		Target:              cluster.replPluginTargetEndpoint(tm),
		BatchTimeoutMs:      cluster.replPluginCheckpointMs(),
		MergeIntervalMs:     cluster.Conf.ReplicationPluginMergeInterval * 1000,
		MergeIntervalMaxMs:  cluster.Conf.ReplicationPluginMergeIntervalMax * 1000,
		Threads:             cluster.Conf.ReplicationPluginThreads,
		ThreadsMax:          cluster.Conf.ReplicationPluginThreadsMax,
		RebuildThreads:      cluster.Conf.ReplicationPluginRebuildThreads,
		DDLTimeoutMs:        cluster.Conf.ReplicationPluginDdlTimeout * 1000,
		SwitchTimeoutMs:     cluster.Conf.ReplicationPluginSwitchTimeout * 1000,
		PackThreads:         cluster.Conf.ReplicationPluginPackThreads,
		RestoreBatchMB:      cluster.Conf.ReplicationPluginRestoreBatchMB(),
		SpoolMaxMB:          cluster.Conf.ReplicationPluginSpoolMaxMB(),
		NoShadow:            !cluster.Conf.ReplicationPluginReloadShadow,
		NoPkOrder:           !cluster.Conf.ReplicationPluginLoadPkOrder,
		NoLanes:             !cluster.Conf.ReplicationPluginInitLanes,
		PkRebuild:           cluster.Conf.ReplicationPluginLoadPkRebuild,
		NoPkOnly:            !cluster.Conf.ReplicationPluginIndexPkOnly,
		ColumnstoreVersions: cluster.Conf.ReplicationPluginColumnstoreVersions,
		ColumnstoreCpimport: cluster.Conf.ReplicationPluginColumnstoreCpimport,
		CpimportBind:        cluster.Conf.BindAddr,
		CpimportPorts:       cluster.Conf.SchedulerSenderPorts,
		S3Compression:       cluster.Conf.ReplicationPluginS3Compression,
	}, keys, true
}

// syncReplicationPublish keeps publish.toml on the settings, every tick, as syncReplicationFeed
// the feed's: rewritten when a setting, the master or a table changed, disabled when stopped
// (replication-plugin-publish-enabled off) or without a provider (its State and the bucket stay:
// started again it resumes). The only writer of the TOML's enabled.
func (cluster *Cluster) syncReplicationPublish() {
	off := strings.TrimSpace(cluster.Conf.ReplicationPluginPublishS3Provider) == "" || !cluster.Conf.ReplicationPluginPublishEnabled
	// a link running as the registered account whose kept credential is revoked stays stopped (WARN0370)
	off = cluster.replStreamAccountState("publish", !off) || off
	if !off {
		// the bucket's root of the cluster's streams, its keys: the subscribers are listed there
		if st, keys, err := cluster.replStream(true, config.ReplicationStreamAll); err == nil {
			cluster.replPublishRoot.Store(&st)
			cluster.replStreamKeys.Store(replPublishRootKey, keys)
		}
	}
	subs := cluster.GetRemoteChildClusters()
	if !off {
		cluster.handleReplStreamResets(subs)
	}
	names, defs := cluster.replPublishIndexes(subs)
	wanted := map[string]bool{}
	for _, index := range names {
		path := cluster.replStreamTOML("publish", index)
		wanted[path] = true
		want, keys, ok := wire.Config{}, replStreamKeys(nil), false
		if !off {
			want, keys, ok = cluster.replPublishConfig(index, defs[index])
		}
		cluster.syncReplStreamTOML(path, want, keys, ok, off, "publish", "# replication-manager: the S3 index stream "+index+" published by the replication-plugin-publish-* settings (#2473), rewritten from them\n")
		if ok && !off {
			cluster.pushReplStreamCap(path, replStreamCapOf(cluster.GetMaster()))
		}
	}
	// a stream no longer published (no table, no subscriber declaring it): stopped, its position kept
	for _, path := range cluster.replStreamTOMLs("publish") {
		if !wanted[path] {
			cluster.syncReplStreamTOML(path, wire.Config{}, nil, false, true, "publish", "")
		}
	}
}

// replPublishRootKey is the key of the publish root's keys in replStreamKeys.
const replPublishRootKey = "publish-root"

// replStreamCapOf is a published stream's cap from the source's binary log purge settings
// (CDC_S3_STREAM.md, the bounded stream): its size the master's binlog budget
// (force-binlog-purge-total-size, or the budget it follows when 0), its age the master's own
// binlog expiry; no new setting.
func replStreamCapOf(m *ServerMonitor) wire.StreamCap {
	if m == nil {
		return wire.StreamCap{}
	}
	return wire.StreamCap{MaxBytes: m.BinlogBudget().Bytes, MaxAgeSeconds: int64(binlogRetention(m) / time.Second)}
}

// pushReplStreamCap sends the cap to the running publisher of path when it changed or the
// process restarted, on its stdin (wire.InputStreamCap): never restarted for it, and never
// blocking the tick (a frame already being written waits for the next tick).
func (cluster *Cluster) pushReplStreamCap(path string, c wire.StreamCap) {
	cluster.replPluginsMu.Lock()
	r := cluster.replPlugins[path]
	cluster.replPluginsMu.Unlock()
	if r == nil || !r.inMu.TryLock() {
		return
	}
	defer r.inMu.Unlock()
	if r.stdin == nil || (r.capGen == r.gen && r.capSent == c) {
		return
	}
	b, _ := json.Marshal(c)
	if err := wire.WriteInput(r.stdin, wire.Input{Type: wire.InputStreamCap}, b); err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlDbg, "S3 CDC publish of %s: stream cap not sent: %s", cluster.Name, err)
		return
	}
	r.capSent, r.capGen = c, r.gen
}

// syncReplStreamTOML writes the TOML of one end of a stream (the publish, or the S3 feed) and
// keeps its keys for the supervisor; a first start gets a State whose restore is done (the
// stream's init is the plugin's own, by select).
func (cluster *Cluster) syncReplStreamTOML(path string, want wire.Config, keys replStreamKeys, ok, off bool, what, header string) {
	var cur wire.Config
	_, statErr := os.Stat(path)
	exists := statErr == nil
	if exists {
		if _, err := toml.DecodeFile(path, &cur); err != nil {
			return // the supervisor says it (WARN0242)
		}
	}
	if keys != nil {
		cluster.replStreamKeys.Store(path, keys)
	}
	if !ok || off {
		if exists && cur.Enabled && off {
			cur.Enabled = false
			if err := writeReplPluginTOML(path, cur, header); err == nil {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "S3 CDC %s of %s stopped: the plugin stops, its position and the bucket are kept", what, cluster.Name)
			}
		}
		return
	}
	if !exists {
		sp := wire.StatePath(path)
		if _, err := os.Stat(sp); os.IsNotExist(err) {
			if err := os.MkdirAll(filepath.Dir(sp), 0755); err == nil {
				wire.WriteState(sp, wire.State{RestoreDone: true})
			}
		}
	}
	if exists && sameReplPluginConfig(cur, want) {
		return
	}
	if err := writeReplPluginTOML(path, want, header); err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "S3 CDC %s of %s: %s not written: %s", what, cluster.Name, path, err)
		return
	}
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "S3 CDC %s of %s: bucket %s, prefix %s, written to %s", what, cluster.Name, want.S3.Bucket, want.S3.Prefix, path)
}

// replStreamEnv is the environment's keys of a stream plugin; an error stops it with the reason.
func (cluster *Cluster) replStreamEnv(path string, c wire.Config) ([]string, replStreamKeys, error) {
	if c.Transport != wire.TransportS3 {
		return nil, nil, nil
	}
	v, ok := cluster.replStreamKeys.Load(path)
	if !ok {
		return nil, nil, errors.New("the S3 stream's keys are not resolved yet")
	}
	keys := v.(replStreamKeys)
	k, err := keys()
	if err != nil {
		return nil, nil, err
	}
	return []string{wire.EnvS3AccessKey + "=" + k.AccessKey, wire.EnvS3SecretKey + "=" + k.SecretKey, wire.EnvS3SessionToken + "=" + k.SessionToken}, keys, nil
}

// renewReplStreamKeys writes the stream's keys to the plugin's stdin every replStreamKeysRenew
// until done: the SSO keys live an hour, the plugin is never restarted for them.
func renewReplStreamKeys(stdin io.Writer, lock func() func(), keys replStreamKeys, done <-chan struct{}, logErr func(error)) {
	t := time.NewTicker(replStreamKeysRenew)
	defer t.Stop()
	for {
		select {
		case <-done:
			return
		case <-t.C:
			k, err := keys()
			if err != nil {
				logErr(err)
				continue
			}
			b, _ := json.Marshal(k)
			unlock := lock()
			err = wire.WriteInput(stdin, wire.Input{Type: wire.InputS3Credentials}, b)
			unlock()
			if err != nil {
				logErr(err)
			}
		}
	}
}

// S3ProviderNamed is the cluster's S3 provider of that name.
func (cluster *Cluster) S3ProviderNamed(name string) (config.S3Provider, bool) {
	return cluster.s3ProviderNamed(strings.TrimSpace(name))
}

// ReplicationStreamStatus is the read-only status of one end of an S3 CDC stream: what the API
// (replication-plugin-stream), MCP (get-cluster-replication-plugin-status) and the GUI show.
// Read from the settings, the plugin's TOML, its last status line and its State: never a
// database, never the bucket (cheap, callable from any goroutine).
type ReplicationStreamStatus struct {
	Side string `json:"side"` // publish (the source) or feed (the destination)
	// Stream: the index stream (all, or an index's name)
	Stream string `json:"stream"`
	Name   string `json:"name"` // the link: cdc:publish, cdc:feed
	// the link's plugin as the GUI shows every replication (its manifest's label and icon), and
	// its transport: s3
	Plugin      string `json:"plugin"`
	PluginLabel string `json:"pluginLabel"`
	PluginIcon  string `json:"pluginIcon,omitempty"`
	Transport   string `json:"transport"`
	Enabled     bool   `json:"enabled"`
	Running     bool   `json:"running"`
	State       string `json:"state"` // the plugin's last state (starting, running, error...), "" none yet
	Cloud18User string `json:"cloud18User,omitempty"`
	Bucket      string `json:"bucket,omitempty"`
	Prefix      string `json:"prefix,omitempty"`
	// Source: the source master read (publish) or the stream's origin, <uri>/<cluster> (feed)
	Source string `json:"source,omitempty"`
	// Target: the master written (feed)
	Target         string `json:"target,omitempty"`
	PublishedSeq   int64  `json:"publishedSeq"`
	AppliedSeq     int64  `json:"appliedSeq"`
	StreamBytes    int64  `json:"streamBytes"` // written into the bucket (publish) or read from it (feed), since the plugin started
	PendingMB      int64  `json:"pendingMb"`
	InitStartedAt  string `json:"initStartedAt,omitempty"`
	InitDoneAt     string `json:"initDoneAt,omitempty"`
	GTIDRead       string `json:"gtidRead,omitempty"`    // publish: the source position captured
	GTIDApplied    string `json:"gtidApplied,omitempty"` // feed: the position applied
	LagSeconds     int64  `json:"lagSeconds"`
	LagCheckpoints int64  `json:"lagCheckpoints"`
	// StreamPurged: publish, the checkpoints deleted past the stream's cap before the reader
	// applied them, since the plugin started (the reader then needs a reseed)
	StreamPurged int64  `json:"streamPurged,omitempty"`
	LastError    string `json:"lastError,omitempty"`
	StatusTime   string `json:"statusTime,omitempty"`
	// LastCheckpointBytes, PublishedBytes: publish, the size of its last checkpoint and of every
	// checkpoint published, across its restarts (its State)
	LastCheckpointBytes int64 `json:"lastCheckpointBytes,omitempty"`
	PublishedBytes      int64 `json:"publishedBytes,omitempty"`
	// Usage: the stream in the bucket as replication-manager counts it with the keys it holds
	// (replStreamUsageOf), and its cap (publish: the source's binary log purge settings)
	Usage *ReplicationStreamUsage `json:"usage,omitempty"`
}

// ReplicationStreams are the S3 stream ends of the cluster: its publish and its S3 feed, each
// when its provider is set (none: an empty list).
func (cluster *Cluster) ReplicationStreams() []ReplicationStreamStatus {
	var out []ReplicationStreamStatus
	for _, side := range []string{"publish", "feed"} {
		provider, enabled, user := cluster.Conf.ReplicationPluginPublishS3Provider, cluster.Conf.ReplicationPluginPublishEnabled, cluster.Conf.ReplicationPluginPublishCloud18User
		if side == "feed" {
			provider, enabled, user = cluster.Conf.ReplicationPluginFeedS3Provider, cluster.Conf.ReplicationPluginFeedEnabled, cluster.Conf.ReplicationPluginFeedCloud18User
		}
		if strings.TrimSpace(provider) == "" {
			continue
		}
		paths := cluster.replStreamTOMLs(side)
		if len(paths) == 0 {
			paths[config.ReplicationStreamAll] = cluster.replStreamTOML(side, config.ReplicationStreamAll)
		}
		var names []string
		for index := range paths {
			names = append(names, index)
		}
		sort.Strings(names)
		for _, index := range names {
			s := cluster.replStreamStatus(side, paths[index], enabled, user)
			s.Stream = index
			if index != config.ReplicationStreamAll {
				s.Name = cdcLinkPrefix + side + "-" + index
			}
			out = append(out, s)
		}
	}
	if out == nil {
		out = []ReplicationStreamStatus{}
	}
	return out
}

func (cluster *Cluster) replStreamStatus(side, path string, enabled bool, user string) ReplicationStreamStatus {
	m := cluster.cdcManifestOf(replStreamPlugin)
	s := ReplicationStreamStatus{Side: side, Name: cdcLinkPrefix + side, Enabled: enabled, Cloud18User: user, Plugin: m.Name, PluginLabel: m.Label, PluginIcon: m.Icon, Transport: wire.TransportS3}
	var cfg wire.Config
	if _, err := toml.DecodeFile(path, &cfg); err == nil {
		s.Bucket, s.Prefix = cfg.S3.Bucket, cfg.S3.Prefix
		if side == "publish" {
			s.Source = fmt.Sprintf("%s:%d", cfg.Source.Host, cfg.Source.Port)
		} else {
			s.Source, s.Target = streamOrigin(cfg.S3.Prefix), fmt.Sprintf("%s:%d", cfg.Target.Host, cfg.Target.Port)
		}
	}
	if st, err := wire.ReadState(wire.StatePath(path)); err == nil {
		s.InitStartedAt, s.InitDoneAt = st.InitStartedAt, st.InitDoneAt
		if side == "publish" {
			s.PublishedSeq, s.GTIDRead = st.Seq, st.GTID
		}
	}
	if a, err := readReplPluginApplied(path); err == nil && side == "feed" {
		s.AppliedSeq, s.GTIDApplied = a.Seq, a.GTID
	}
	status, stop, running := cluster.replPluginRuntime(path)
	s.Running = running && stop == nil
	if status != nil {
		s.State, s.StatusTime, s.StreamBytes, s.PendingMB, s.LagSeconds = status.State, status.Time, status.StreamBytes, status.PendingMB, status.LagSeconds
		if status.InitStartedAt != "" {
			s.InitStartedAt, s.InitDoneAt = status.InitStartedAt, status.InitDoneAt
		}
		if status.PublishedSeq > s.PublishedSeq {
			s.PublishedSeq = status.PublishedSeq
		}
		if side == "publish" {
			if status.GTID != "" {
				s.GTIDRead = status.GTID
			}
			s.StreamPurged = status.StreamPurged
		} else {
			s.LagCheckpoints = status.LagCheckpoints
			if status.AppliedSeq > s.AppliedSeq {
				s.AppliedSeq, s.GTIDApplied = status.AppliedSeq, status.AppliedGTID
			}
		}
		s.LastError = status.Error
		if status.ApplyError != "" {
			s.LastError = status.ApplyError
		}
	}
	if stop != nil && stop.Reason != "" {
		s.LastError = stop.Reason
	}
	if st, err := wire.ReadState(wire.StatePath(path)); err == nil && side == "publish" {
		s.LastCheckpointBytes, s.PublishedBytes = st.LastCheckpointBytes, st.PublishedBytes
	}
	if status != nil && status.PublishedBytes > s.PublishedBytes {
		s.LastCheckpointBytes, s.PublishedBytes = status.LastCheckpointBytes, status.PublishedBytes
	}
	s.Usage = cluster.replStreamUsageOf(side, path)
	return s
}
