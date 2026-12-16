// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/BurntSushi/toml"
	"github.com/signal18/replication-manager/cluster/logplugin"
	"github.com/signal18/replication-manager/cluster/replplugin/wire"
	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/misc"
	"github.com/signal18/replication-manager/utils/state"
)

// Replication plugins (#2015): a long-running process per enabled TOML of the cluster's
// replication-plugins directory, supervised here on the active replication-manager only (a
// standby running it too would apply every change twice). Its binary is replplugin-<plugin>,
// signed like the log plugins; its passwords go in its environment, never in its TOML. Each
// status line it prints is kept and raised every tick: CINF0017 while it runs, WARN0242 while
// it is stopped, with the reason and the next restart. A crash, a hang or a fatal error stays
// in its process: it is restarted with a backoff.

const (
	replPluginDirName   = "replication-plugins"
	replPluginBackoffMn = 5 * time.Second
	replPluginBackoffMx = 5 * time.Minute
	replPluginStopGrace = 30 * time.Second
	replPluginStderrMax = 4096
)

type replPluginRunner struct {
	path    string // its TOML
	modTime time.Time
	cfg     wire.Config
	cancel  context.CancelFunc
	done    chan struct{}

	status  atomic.Pointer[wire.Status]
	stopped atomic.Pointer[replPluginStop] // nil while the process runs
	// build: the binary the running process was started from; a newer build installed in its
	// place restarts the plugin on it (replPluginNewBuild)
	build atomic.Pointer[replPluginBuild]
	// buildPending: the newer build installed while the process runs, with its checksum (computed
	// once per build); its restart waiting is said once (buildWaitLogged)
	buildPending    atomic.Pointer[replPluginBuild]
	buildWaitLogged atomic.Bool
	probing         atomic.Bool // a -wire check of a new build is running (one at a time)

	inMu  sync.Mutex     // one frame at a time on stdin
	stdin io.WriteCloser // the running process's, nil when none
	gen   int64          // the process started, counted
	// capSent, capGen: the stream cap last sent to a publisher, and to which process
	capSent wire.StreamCap
	capGen  int64

	stmtMu      sync.Mutex
	loggedStmts int64 // the statements of a capture source on its source logged, counted (F11)
	loggedGen   int64 // the process they were counted in
	// the statements the apply ran on its target that remove data (a partition purge), logged
	targetLog stmtLog
	// stall: the watch of a feed that has work and does not get through it (WARN0372)
	stall replStall
}

// stmtLog counts the statements of a plugin process logged so far.
type stmtLog struct {
	n, gen int64
}

// replFeed is a restore feeding a plugin's stdin (#2015): the process it started with, so a
// plugin restarted during the restore, which lost the rows of its period, fails the restore.
type replFeed struct {
	path string
	mu   sync.Mutex
	gen  int64 // 0 until the first frame
}

// replPluginFeedWait: how long a frame waits for the plugin's process (the next tick starts it)
const replPluginFeedWait = 2 * time.Minute

// send writes a frame to the plugin of the feed, waiting for its process to run.
func (cluster *Cluster) sendReplPluginInput(f *replFeed, in wire.Input, payload []byte) error {
	deadline := time.Now().Add(replPluginFeedWait)
	for {
		cluster.replPluginsMu.Lock()
		r := cluster.replPlugins[f.path]
		cluster.replPluginsMu.Unlock()
		if r != nil {
			r.inMu.Lock()
			if r.stdin != nil {
				f.mu.Lock()
				if f.gen == 0 {
					f.gen = r.gen
				}
				gen := f.gen
				f.mu.Unlock()
				if gen != r.gen {
					r.inMu.Unlock()
					return fmt.Errorf("replication plugin %s restarted during the restore", filepath.Base(f.path))
				}
				err := wire.WriteInput(r.stdin, in, payload)
				r.inMu.Unlock()
				if err != nil {
					return fmt.Errorf("replication plugin %s: %w", filepath.Base(f.path), err)
				}
				return nil
			}
			r.inMu.Unlock()
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("replication plugin %s is not running", filepath.Base(f.path))
		}
		time.Sleep(time.Second)
	}
}

// replPluginClaims: the TOMLs a runner of this process holds, whatever the cluster object
// (preprod: two runners of one TOML connected twice with the same server_id).
var replPluginClaims sync.Map

type replPluginStop struct {
	Reason  string
	Restart time.Time
}

// replPluginDir is <WorkingDir>/<cluster>/replication-plugins.
func (cluster *Cluster) replPluginDir() string {
	return filepath.Join(cluster.Conf.WorkingDir, cluster.Name, replPluginDirName)
}

// readReplPluginConfigs reads the cluster's plugin TOMLs, by path; a file that does not parse
// is returned with its error, so it is said, never started.
func (cluster *Cluster) readReplPluginConfigs() (map[string]wire.Config, map[string]time.Time, map[string]error) {
	cfgs, mods, errs := map[string]wire.Config{}, map[string]time.Time{}, map[string]error{}
	entries, err := os.ReadDir(cluster.replPluginDir())
	if err != nil {
		return cfgs, mods, errs
	}
	for _, e := range entries {
		if e.IsDir() || filepath.Ext(e.Name()) != ".toml" {
			continue
		}
		path := filepath.Join(cluster.replPluginDir(), e.Name())
		info, err := e.Info()
		if err != nil {
			continue
		}
		var c wire.Config
		if _, err := toml.DecodeFile(path, &c); err != nil {
			errs[path] = err
			continue
		}
		cfgs[path], mods[path] = c, info.ModTime()
	}
	return cfgs, mods, errs
}

// CheckReplicationPlugins reconciles the running plugins with the TOMLs, every tick: a
// runner per enabled TOML on the active replication-manager, restarted when its TOML
// changes; none on a standby or on a stopping cluster. Then the states.
func (cluster *Cluster) CheckReplicationPlugins() {
	active := cluster.IsActive() && !cluster.exit.Load()
	// the decrypted split dumps of the index inits: removed once filled, or past their age bound,
	// whatever the plugins' state (outside the gates below)
	if time.Since(cluster.replPluginInitCopiesCheckedAt) > time.Minute {
		cluster.replPluginInitCopiesCheckedAt = time.Now()
		cluster.cleanReplPluginInitCopies()
	}
	if active {
		cluster.syncReplicationFeed()    // the CDC feed's TOML from its settings (cluster_replplugin_feed.go)
		cluster.syncReplicationPublish() // the S3 stream's capture end (cluster_replplugin_s3.go)
		cluster.syncSharedFronts()       // the fronts of the tables several indexes fill (cluster_replplugin_front.go)
		cluster.dispatchAriaPacks()      // the packs packed Aria indexes wait for (cluster_replplugin_pack.go)
		cluster.writeTargetSpace()       // the datadir's free space for the plugins' version builds (cluster_replplugin_pack.go)
		cluster.keepSpiderFrontGlobals() // the Spider fronts' globals, set again after a restart (cluster_replplugin_pack.go)
		cluster.syncParallelViews()      // the indexes' generated parallel views (cluster_replplugin_views.go)
		// once per start: the child's main TOML and its indexes' TOMLs rendered from the settings
		// in force (applyReplPluginSettings), so a field a new release adds, or a setting changed
		// while repman was down, reaches the plugins without waiting for an index put or a tag
		// change; a TOML that does not change is left as it is (its plugin keeps running)
		if !cluster.replPluginTomlsRendered.Load() {
			if err := cluster.writeReplPluginIndexes(); err != nil {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Analytic child %s: its plugin TOMLs not rendered from the settings: %s", cluster.Name, err)
			} else {
				cluster.replPluginTomlsRendered.Store(true)
			}
		}
	}
	cfgs, mods, errs := cluster.readReplPluginConfigs()
	if active {
		// the source the plugin reads (cluster_repl_source.go): followed after a switchover,
		// a plugin without a valid source does not run
		for path, c := range cfgs {
			if !c.Enabled {
				continue
			}
			// a feed whose source lost its position waits for a new initial load (ERR00140)
			why, wait, serr := replFeedNeedsInit(path)
			if serr != nil {
				cluster.SetState("ERR00132", state.State{ErrType: config.LvlErr, ErrDesc: fmt.Sprintf(clusterError["ERR00132"], c.Plugin, cluster.Name, "its State file can not be read: "+serr.Error()), ErrFrom: "REPL"})
				c.Enabled = false
				cfgs[path] = c
				continue
			}
			if wait {
				cluster.SetState("ERR00140", state.State{ErrType: config.LvlErr, ErrDesc: fmt.Sprintf(clusterError["ERR00140"], c.Plugin, cluster.Name, why), ErrFrom: "REPL"})
				c.Enabled = false
				cfgs[path] = c
				continue
			}
			// a plugin missing, or that the licence does not let start, never runs (ERR00132); a
			// commercial plugin running when the licence stops letting it (a test licence that
			// ended) is stopped below at this tick, its link, state and position kept (T27, T34),
			// and started again by itself once a licence lets it
			err := cluster.replPluginAllowed(c.Plugin)
			if err != nil {
				reason := err.Error()
				if errors.Is(err, config.ErrNoCommercialLicence) {
					cluster.replPluginsMu.Lock()
					_, running := cluster.replPlugins[path]
					cluster.replPluginsMu.Unlock()
					reason = "stopped by the licence: " + reason + "; its link, its state and its position are kept, it starts again by itself with a licence of this instance"
					if running {
						cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlWarn, "Replication plugin %s of %s (%s): stopping, %s", c.Plugin, cluster.Name, path, reason)
					}
				}
				cluster.SetState("ERR00132", state.State{ErrType: config.LvlErr, ErrDesc: fmt.Sprintf(clusterError["ERR00132"], c.Plugin, cluster.Name, reason), ErrFrom: "REPL"})
			}
			if err != nil || !cluster.followReplPluginSource(path, &c) {
				c.Enabled = false
				cfgs[path] = c
			}
		}
	}
	cluster.replPluginsMu.Lock()
	if cluster.replPlugins == nil {
		cluster.replPlugins = map[string]*replPluginRunner{}
	}
	var buildWaits []string
	for path, r := range cluster.replPlugins {
		c, ok := cfgs[path]
		if !active || !ok || !c.Enabled || !mods[path].Equal(r.modTime) {
			cluster.stopReplPluginLocked(path, r)
		} else if from, to, why, ok := cluster.replPluginNewBuild(r, path, c); ok {
			if why == "" {
				// a new build of its binary delivered (the pull sync): stopped cleanly at its
				// checkpoint like a TOML change, started again on the new build at the next tick
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModPlugin, config.LvlInfo, "Replication plugin %s of %s: upgrading from build %s to build %s, restarting on it (%s)", c.Plugin, cluster.Name, from, to, path)
				cluster.stopReplPluginLocked(path, r)
			} else {
				if !r.buildWaitLogged.Swap(true) {
					cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModPlugin, config.LvlInfo, "Replication plugin %s of %s: build %s installed, still running build %s; it moves to the new build after %s (%s)", c.Plugin, cluster.Name, to, from, why, path)
				}
				buildWaits = append(buildWaits, fmt.Sprintf("%s (%s): build %s waits for %s", c.Plugin, filepath.Base(path), to, why))
			}
		}
	}
	if active {
		for path, c := range cfgs {
			// a rebuild or a removal holds it (holdReplPluginAt): its files are changing
			if _, running := cluster.replPlugins[path]; running || !c.Enabled || cluster.replPluginsHeld[path] {
				continue
			}
			cluster.startReplPluginLocked(path, c, mods[path])
		}
	}
	if len(buildWaits) > 0 {
		sort.Strings(buildWaits)
		cluster.SetState("CINF0044", state.State{ErrType: config.LvlInfo, ErrDesc: fmt.Sprintf(clusterError["CINF0044"], cluster.Name, strings.Join(buildWaits, "; ")), ErrFrom: "REPL"})
	}
	runners := make([]*replPluginRunner, 0, len(cluster.replPlugins))
	for _, r := range cluster.replPlugins {
		runners = append(runners, r)
	}
	cluster.replPluginsMu.Unlock()
	cluster.checkReplPluginStates(runners, errs)
	cluster.ReplicationStreamsStatus = cluster.ReplicationStreams()
}

// replPluginRunsHere: a replication plugin binary runs only on the active replication-manager,
// never on a standby (two monitors would both capture or apply the same feed). The supervisor
// (CheckReplicationPlugins) checks it each tick; every other path that runs the binary (an
// adapter action, -create, -drop) checks it here.
func (cluster *Cluster) replPluginRunsHere() error {
	if !cluster.IsActive() {
		return fmt.Errorf("replication plugins run only on the active replication-manager; this one is %s", cluster.Status)
	}
	if cluster.exit.Load() {
		return fmt.Errorf("replication plugins do not start on a cluster that is stopping")
	}
	return nil
}

func (cluster *Cluster) startReplPluginLocked(path string, c wire.Config, mod time.Time) {
	if _, held := replPluginClaims.LoadOrStore(path, cluster); held {
		return // another runner of this process holds it: never two
	}
	ctx, cancel := context.WithCancel(context.Background())
	r := &replPluginRunner{path: path, modTime: mod, cfg: c, cancel: cancel, done: make(chan struct{})}
	cluster.replPlugins[path] = r
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Replication plugin %s of %s: starting (%s)", c.Plugin, cluster.Name, path)
	// the plugin applies its checkpoints itself (the CDC core, wire 2)
	go func() { cluster.superviseReplPlugin(ctx, r); replPluginClaims.Delete(path); close(r.done) }()
}

func (cluster *Cluster) stopReplPluginLocked(path string, r *replPluginRunner) {
	r.cancel()
	delete(cluster.replPlugins, path)
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Replication plugin %s of %s: stopping (%s)", r.cfg.Plugin, cluster.Name, path)
}

// StopReplicationPlugins stops every plugin of the cluster and waits for them (a SIGTERM,
// then the grace period): at the cluster's stop.
func (cluster *Cluster) StopReplicationPlugins() {
	cluster.replPluginsMu.Lock()
	var waits []chan struct{}
	for path, r := range cluster.replPlugins {
		waits = append(waits, r.done)
		cluster.stopReplPluginLocked(path, r)
	}
	cluster.replPluginsMu.Unlock()
	for _, w := range waits {
		<-w
	}
}

// superviseReplPlugin runs a plugin until its context ends, restarting it with a backoff
// (back to the minimum after a run of 10 minutes).
func (cluster *Cluster) superviseReplPlugin(ctx context.Context, r *replPluginRunner) {
	defer func() {
		if p := recover(); p != nil {
			r.stopped.Store(&replPluginStop{Reason: fmt.Sprintf("panic in its supervisor: %v", p)})
		}
	}()
	backoff := replPluginBackoffMn
	for ctx.Err() == nil {
		started := time.Now()
		err := cluster.execReplPlugin(ctx, r)
		if ctx.Err() != nil {
			return
		}
		if time.Since(started) > 10*time.Minute {
			backoff = replPluginBackoffMn
		}
		reason := "exited"
		if err != nil {
			reason = err.Error()
		}
		r.stopped.Store(&replPluginStop{Reason: reason, Restart: time.Now().Add(backoff)})
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlWarn, "Replication plugin %s of %s stopped: %s; restart in %s", r.cfg.Plugin, cluster.Name, reason, backoff)
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		if backoff *= 2; backoff > replPluginBackoffMx {
			backoff = replPluginBackoffMx
		}
	}
}

// replPluginBinary finds the plugin's binary under one of its names (replPluginBinaryNames:
// repl-<source>-<target>-cdc, then replplugin-<short>): the delivered plugins
// (<WorkingDir>/plugins), else the ones built next to this binary (a source build:
// build/binaries/.. -> build/plugins).
func (cluster *Cluster) replPluginBinary(plugin string) (string, error) {
	if strings.ContainsAny(plugin, `/\`) || plugin == "" {
		return "", fmt.Errorf("invalid plugin name %q", plugin)
	}
	dirs := cluster.replPluginDirs()
	names := replPluginBinaryNames(plugin)
	for _, name := range names {
		for _, d := range dirs {
			p := filepath.Join(d, name)
			if info, err := os.Stat(p); err == nil && !info.IsDir() && info.Mode()&0o111 != 0 {
				return p, nil
			}
		}
	}
	return "", fmt.Errorf("binary %s not found in %s", strings.Join(names, " or "), strings.Join(dirs, ", "))
}

// replPluginDirs are where the plugins' binaries are looked for, in order: the delivered ones
// (<WorkingDir>/plugins), then the ones built next to this binary (build/binaries/.. -> build/plugins).
func (cluster *Cluster) replPluginDirs() []string {
	dirs := []string{filepath.Join(cluster.Conf.WorkingDir, logplugin.PluginDirName)}
	if exe, err := os.Executable(); err == nil {
		if real, err := filepath.EvalSymlinks(exe); err == nil {
			exe = real
		}
		dirs = append(dirs, filepath.Join(filepath.Dir(exe), "..", "plugins"))
	}
	return dirs
}

// replPluginSourcePass is the password of the cluster that monitors the plugin's source
// server (a child's source is its parent: preprod, the child's own password was refused by
// belair), the cluster's own when none does.
func (cluster *Cluster) replPluginSourcePass(c wire.Config) string {
	url := fmt.Sprintf("%s:%d", c.Source.Host, c.Source.Port)
	if cluster.GetServerFromURL(url) == nil {
		for _, cl := range cluster.clusterList {
			if cl != nil && cl != cluster && cl.GetServerFromURL(url) != nil {
				return cl.GetDbPass()
			}
		}
	}
	return cluster.GetDbPass()
}

// replPluginTargetPass is the password of a plugin's target: an app's product password (its
// VALKEY_PASSWORD secret...) when the target is a product app of the cluster (an index's
// target-app), else the cluster's database password. An engine app is a database server of the
// cluster (a PostgreSQL child's server deployed from its template): its password is the
// cluster's database credential, never its template's generated secret (with it, the PostgreSQL
// CDC apply was refused at every retry after a restart).
func (cluster *Cluster) replPluginTargetPass(c wire.Config) string {
	for _, a := range cluster.GetAppsCopy() {
		if a != nil && a.AppConfig != nil && cluster.engineServerOfApp(a) == nil && strings.EqualFold(a.productHost(), c.Target.Host) &&
			// the endpoint a CDC index writes into (cdcEndpoint: RabbitMQ's AMQP port is not the app's)
			(atoiPort(a.GetPort()) == c.Target.Port || a.cdcEndpoint("rabbitmq").Port == c.Target.Port) {
			return a.appProductPassword()
		}
	}
	return cluster.GetDbPass()
}

// replPluginStatePass is the password of a plugin's state target (the child's database, a
// stream's mirror): the cluster's database password; "" without one.
func (cluster *Cluster) replPluginStatePass(c wire.Config) string {
	if c.StateTarget == nil || c.StateTarget.Host == "" {
		return ""
	}
	return cluster.GetDbPass()
}

// verifiedReplPlugin is the plugin's binary, its signature checked like the log plugins'
// (when the key is there, a valid signature).
func (cluster *Cluster) verifiedReplPlugin(plugin string) (string, error) {
	bin, err := cluster.replPluginBinary(plugin)
	if err != nil {
		return "", err
	}
	if err := cluster.verifyPluginBinary(bin); err != nil {
		return "", err
	}
	return bin, nil
}

// verifyPluginBinary checks a delivered binary's signature like the log plugins' (when the key
// is there, a valid signature): the replication plugins, the delivered orchestrators.
func (cluster *Cluster) verifyPluginBinary(bin string) error {
	if key := cluster.Conf.PluginSigningPublicKey; key != "" {
		if _, serr := os.Stat(key); serr == nil {
			err := logplugin.VerifyPluginSignature(bin, filepath.Join(cluster.Conf.ShareDir, "plugins"), key)
			notePluginVerification(bin, err)
			if err != nil {
				return fmt.Errorf("signature: %w", err)
			}
		}
	}
	return nil
}

// replPluginEnv is a plugin's minimal environment: the passwords, the wire version, the plan,
// the settings its manifest declares (REPMAN_REPL_SETTING_*, REPMAN_REPL_SECRET_*: the
// cluster's [[repl-plugin]] entry under any of the plugin's names, else the manifest's
// default), nothing of this process's.
func (cluster *Cluster) replPluginEnv(c wire.Config) []string {
	env := []string{
		"PATH=/usr/local/bin:/usr/bin:/bin",
		wire.EnvWireVersion + "=" + strconv.Itoa(wire.WireVersion),
		wire.EnvSourcePassword + "=" + cluster.replPluginSourcePass(c),
		wire.EnvTargetPassword + "=" + cluster.replPluginTargetPass(c),
		wire.EnvStatePassword + "=" + cluster.replPluginStatePass(c),
	}
	if cluster.Conf.CommercialPluginsAllowed() {
		env = append(env, wire.EnvEnterprisePlan+"=1")
	}
	if m := cluster.cdcManifestOf(c.Plugin); len(m.Settings) > 0 {
		env = append(env, cluster.Conf.ReplPluginEnv(m.Settings, replPluginNames(c.Plugin)...)...)
	}
	if CanonicalReplicationPluginName(c.Plugin) == ReplicationPluginMariaDBS3FilesCDC {
		env = append(env, cluster.replS3FilesEnv(env)...)
	}
	return env
}

// replPluginManifest is the manifest shipped next to the plugin's binary
// (<binary>.manifest.json); a plugin without one is of every plan, with no tag or image.
func (cluster *Cluster) replPluginManifest(plugin string) (wire.PluginManifest, error) {
	m, _, err := cluster.replPluginManifests(plugin)
	return m, err
}

// replPluginManifests is the manifest file next to the plugin's binary read twice: what the
// supervisor and the child's creation read (wire.PluginManifest), and its replication fields
// (ReplicationManifest, cdcManifestOf). Read again only when the file changed: the supervisor
// and every Refresh ask.
func (cluster *Cluster) replPluginManifests(plugin string) (wire.PluginManifest, ReplicationManifest, error) {
	m := wire.PluginManifest{Name: plugin}
	bin, err := cluster.replPluginBinary(plugin)
	if err != nil {
		return m, ReplicationManifest{}, err
	}
	mpath := bin + ".manifest.json"
	info, err := os.Stat(mpath)
	if os.IsNotExist(err) {
		return m, ReplicationManifest{}, nil
	}
	if err != nil {
		return m, ReplicationManifest{}, err
	}
	if c, ok := cluster.replManifests.Load(mpath); ok {
		if cm := c.(replManifestCache); cm.mod.Equal(info.ModTime()) {
			return cm.m, cm.r, nil
		}
	}
	b, err := os.ReadFile(mpath)
	if err != nil {
		return m, ReplicationManifest{}, err
	}
	if err := json.Unmarshal(b, &m); err != nil {
		return m, ReplicationManifest{}, fmt.Errorf("%s.manifest.json: %w", filepath.Base(bin), err)
	}
	var r ReplicationManifest
	if err := json.Unmarshal(b, &r); err != nil {
		return m, ReplicationManifest{}, fmt.Errorf("%s.manifest.json: %w", filepath.Base(bin), err)
	}
	cluster.replManifests.Store(mpath, replManifestCache{m: m, r: r, mod: info.ModTime()})
	return m, r, nil
}

type replManifestCache struct {
	m   wire.PluginManifest
	r   ReplicationManifest
	mod time.Time
}

// ReplicationPluginStatuses are the last status lines of the cluster's running plugins, by
// plugin name.
func (cluster *Cluster) ReplicationPluginStatuses() map[string]wire.Status {
	out := map[string]wire.Status{}
	cluster.replPluginsMu.Lock()
	defer cluster.replPluginsMu.Unlock()
	for _, r := range cluster.replPlugins {
		if st := r.status.Load(); st != nil {
			out[r.cfg.Plugin] = *st
		}
	}
	return out
}

// ReplicationPluginSourceHost is the source host of the cluster's running plugin, "" none.
func (cluster *Cluster) ReplicationPluginSourceHost(plugin string) string {
	cluster.replPluginsMu.Lock()
	defer cluster.replPluginsMu.Unlock()
	for _, r := range cluster.replPlugins {
		if r.cfg.Plugin == plugin {
			return r.cfg.Source.Host
		}
	}
	return ""
}

// ReplicationPluginManifest is the manifest of an installed replication plugin.
func (cluster *Cluster) ReplicationPluginManifest(plugin string) (wire.PluginManifest, error) {
	return cluster.replPluginManifest(plugin)
}

// ReplicationPluginAllowed is nil when the plugin is installed and the seat's plan grants it.
func (cluster *Cluster) ReplicationPluginAllowed(plugin string) error {
	return cluster.replPluginAllowed(plugin)
}

// replPluginAllowed is nil when the plugin is installed and may start: an enterprise-tier
// (commercial) plugin needs a licence of the instance (config.CommercialPluginsLicensed, T34), the
// archive plugins' gate.
func (cluster *Cluster) replPluginAllowed(plugin string) error {
	known := defaultCDCManifest(plugin).Tier == config.ConstArchiveTierEnterprise
	m, err := cluster.replPluginManifest(plugin)
	if err != nil {
		if known {
			// a public build: the enterprise plugin set is not installed
			return fmt.Errorf("plugin %s is a commercial plugin, not installed on this replication-manager: the back office delivers it with a Cloud18 licence of this instance (%v)", plugin, err)
		}
		return err
	}
	if known || m.Tier == config.ConstArchiveTierEnterprise {
		if err := config.CommercialPluginsLicensed(time.Now()); err != nil {
			return fmt.Errorf("commercial plugin %s not started: %w", plugin, err)
		}
	}
	return nil
}

// execReplPlugin runs the plugin once, until it exits or the context ends.
func (cluster *Cluster) execReplPlugin(ctx context.Context, r *replPluginRunner) error {
	bin, err := cluster.verifiedReplPlugin(r.cfg.Plugin)
	if err != nil {
		return err
	}
	build := "unknown"
	if b, ok := replPluginBuildOf(bin); ok {
		if p := r.buildPending.Load(); p != nil && p.same(b) {
			b.Sum = p.Sum
		} else {
			b.Sum = replPluginBuildSum(bin)
		}
		r.build.Store(&b)
		build = b.String()
	}
	r.buildPending.Store(nil)
	r.buildWaitLogged.Store(false)
	// never two processes of one TOML: one a previous repman left running is ended first (F2)
	if replPluginProcRoot != "" {
		if pids := reapReplPluginProcs(replPluginProcRoot, r.path, signalPid, pidAlive); len(pids) > 0 {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlWarn, "Replication plugin %s of %s: process(es) %v of %s left running (by a previous replication-manager) ended before it starts", r.cfg.Plugin, cluster.Name, pids, r.path)
		}
	}
	cmd := exec.CommandContext(ctx, bin, "-config", r.path)
	cmd.SysProcAttr = replPluginSysProcAttr()
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = replPluginStopGrace
	cmd.Env = cluster.replPluginEnv(r.cfg)
	streamEnv, streamKeys, err := cluster.replStreamEnv(r.path, r.cfg)
	if err != nil {
		return err
	}
	cmd.Env = append(cmd.Env, streamEnv...)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	var stderr capBuffer
	cmd.Stderr = &stderr
	// its stderr kept whole too, in a bounded file: a goroutine dump (SIGQUIT) and a death's last
	// words, where capBuffer keeps the last line's few KB
	logPath := replPluginStderrLogPath(r.path)
	if slog, err := openBoundedLog(logPath, replPluginStderrLogMax); err == nil {
		fmt.Fprintf(slog, "\n=== %s: started (%s, build %s)\n", time.Now().UTC().Format(time.RFC3339), bin, build)
		cmd.Stderr = io.MultiWriter(&stderr, slog)
		defer slog.Close()
	} else {
		logPath = ""
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	r.stopped.Store(nil)
	r.inMu.Lock()
	r.stdin = stdin
	r.gen++
	r.inMu.Unlock()
	defer func() {
		r.inMu.Lock()
		r.stdin = nil
		r.inMu.Unlock()
	}()
	if streamKeys != nil {
		done := make(chan struct{})
		defer close(done)
		lock := func() func() { r.inMu.Lock(); return r.inMu.Unlock }
		go renewReplStreamKeys(stdin, lock, streamKeys, done, func(err error) {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlWarn, "Replication plugin %s of %s: the S3 keys not renewed, tried again: %s", r.cfg.Plugin, cluster.Name, err)
		})
	}
	// ReadLines reads the plugin's stdout to its end: a status line over the limit is skipped,
	// never a reader that stops and leaves the plugin blocked on a full pipe (#2537).
	misc.ReadLines(stdout, 1024*1024, func(line string, truncated bool) {
		var st wire.Status
		if !truncated && json.Unmarshal([]byte(line), &st) == nil {
			r.status.Store(&st)
		}
	})
	werr := cmd.Wait()
	if ctx.Err() != nil {
		return nil
	}
	if st := r.status.Load(); st != nil && st.State == wire.StateError && st.Error != "" {
		return fmt.Errorf("%s", st.Error)
	}
	if werr != nil {
		where := ""
		if logPath != "" {
			where = " (its stderr in " + logPath + ")"
		}
		if s := strings.TrimSpace(stderr.String()); s != "" {
			return fmt.Errorf("%v: %s%s", werr, lastLine(s), where)
		}
		return fmt.Errorf("%v%s", werr, where)
	}
	return nil
}

// replPluginTargetURL is the URL of the server of the cluster a plugin writes to, "" when it is not
// one of the cluster's servers.
func (cluster *Cluster) replPluginTargetURL(cfg wire.Config) string {
	if srv := cluster.GetServerFromURL(net.JoinHostPort(cfg.Target.Host, strconv.Itoa(cfg.Target.Port))); srv != nil {
		return srv.URL
	}
	return ""
}

// replPluginLostReloadEvery is the least time between two reloads of one index its store lost:
// a store that keeps losing it (restarted in a loop) is not reloaded at every tick.
const replPluginLostReloadEvery = 10 * time.Minute

// reloadLostStoreIndex reloads index (reloadReplicationPluginIndex, the reason LinkByStoreLost on
// its link) out of the monitor tick (F2: the reload holds the index's process), at most once per
// replPluginLostReloadEvery.
func (cluster *Cluster) reloadLostStoreIndex(index string) {
	cluster.replPluginsMu.Lock()
	if cluster.replPluginLostReload == nil {
		cluster.replPluginLostReload = map[string]time.Time{}
	}
	if last, ok := cluster.replPluginLostReload[index]; ok && time.Since(last) < replPluginLostReloadEvery {
		cluster.replPluginsMu.Unlock()
		return
	}
	cluster.replPluginLostReload[index] = time.Now()
	cluster.replPluginsMu.Unlock()
	go func() {
		if err := cluster.reloadReplicationPluginIndex(index, LinkByStoreLost); err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Index %s of %s: its store lost it, the reload failed: %s", index, cluster.Name, err)
		}
	}()
}

// checkReplPluginStates raises the states of the plugins.
func (cluster *Cluster) checkReplPluginStates(runners []*replPluginRunner, errs map[string]error) {
	sort.Slice(runners, func(i, j int) bool { return runners[i].path < runners[j].path })
	for _, r := range runners {
		name := r.cfg.Plugin
		if stop := r.stopped.Load(); stop != nil {
			in := time.Until(stop.Restart).Round(time.Second)
			if in < 0 {
				in = 0
			}
			cluster.SetState("WARN0242", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(clusterError["WARN0242"], name, cluster.Name, stop.Reason, in), ErrFrom: "REPL"})
			continue
		}
		st := r.status.Load()
		if st == nil {
			continue
		}
		cluster.checkReplPluginSourceStates(r, st)
		cluster.checkReplPluginStall(r, st)
		cluster.checkCpimportRequests(r, st)
		if st.ApplyError != "" {
			// on the target server: the apply fails there (T3, server level); the index's own
			// process names its index in the error, and the index list shows it failing
			cluster.SetState("WARN0243", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(clusterError["WARN0243"], name, cluster.Name, st.ApplyError), ErrFrom: "REPL", ServerUrl: cluster.replPluginTargetURL(r.cfg)})
		}
		detail := ""
		if st.Description != "" {
			detail = "; " + st.Description
		}
		if st.PartitionsDropped > 0 || st.PurgedRowsSkipped > 0 {
			detail += fmt.Sprintf("; partition purge: %d partitions dropped, %d rows older than its horizon not written", st.PartitionsDropped, st.PurgedRowsSkipped)
		}
		r.logTargetStatements(st.TargetStatements, st.TargetStatementsTotal, func(q string) {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Replication plugin %s of %s ran on its target %s:%d: %s", name, cluster.Name, r.cfg.Target.Host, r.cfg.Target.Port, q)
		})
		cluster.SetState("CINF0017", state.State{ErrType: config.LvlInfo, ErrDesc: fmt.Sprintf(clusterError["CINF0017"], name, cluster.Name, st.State, st.GTID, st.AppliedSeq, st.AppliedGTID, st.PendingMB, st.LagSeconds, st.Inserts, st.Updates, st.Deletes, st.Skipped, detail), ErrFrom: "REPL"})
		if len(st.DocIDCollisions) > 0 {
			// two keys of an index under one document id: a state, never silent (CDC_CORE.md)
			cluster.SetState("WARN0376", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(clusterError["WARN0376"], name, cluster.Name, strings.Join(st.DocIDCollisions, "; ")), ErrFrom: "REPL", ServerUrl: cluster.replPluginTargetURL(r.cfg)})
		}
		// an index its store lost and its reader cannot repair (a store flushed or restarted empty,
		// a Memcached schema key evicted with no copy of it): loaded again by repman, a state while
		// the store says so (workload domain, on the target server); never left failed
		for _, index := range slices.Sorted(maps.Keys(st.StoreLost)) {
			cluster.WorkloadStateMachine.AddState("WARN0387@"+name+"@"+index, state.State{ErrType: "WARNING", ErrKey: "WARN0387", ErrDesc: fmt.Sprintf(clusterError["WARN0387"], name, cluster.Name, index, st.StoreLost[index]), ErrFrom: "REPL", ServerUrl: cluster.replPluginTargetURL(r.cfg)})
			cluster.reloadLostStoreIndex(index)
		}
		// a gap of an index's live stream (a checkpoint gone) replaced by the version its reload
		// loads beside: waiting for the switch, then replaced by reload (an hour), on the target
		for _, index := range slices.Sorted(maps.Keys(st.StreamGaps)) {
			cluster.WorkloadStateMachine.AddState("WARN0388@"+name+"@"+index, state.State{ErrType: "WARNING", ErrKey: "WARN0388", ErrDesc: fmt.Sprintf(clusterError["WARN0388"], name, cluster.Name, index, st.StreamGaps[index]), ErrFrom: "REPL", ServerUrl: cluster.replPluginTargetURL(r.cfg)})
		}
		if st.LastDDL != "" {
			// the destination keeps the old structure: a state, not a log line (F7)
			cluster.SetState("WARN0341", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(clusterError["WARN0341"], name, cluster.Name, st.LastDDL, r.cfg.Target.Host), ErrFrom: "REPL"})
		}
		if r.cfg.MergeIntervalMs > 0 && st.NextMergeAt != "" {
			next := time.Duration(0)
			if t, err := time.Parse(time.RFC3339, st.NextMergeAt); err == nil && time.Until(t) > 0 {
				next = time.Until(t).Round(time.Second)
			}
			at := st.MergedAt
			if at == "" {
				at = "never"
			}
			cluster.SetState("CINF0030", state.State{ErrType: config.LvlInfo, ErrDesc: fmt.Sprintf(clusterError["CINF0030"], name, cluster.Name, st.MergedSeq, st.MergedGTID, at, st.MergeTookMs, st.AppliedSeq-st.MergedSeq, next), ErrFrom: "REPL"})
			// the merge is a throughput fact of the child, not its HA: the workload domain (T3);
			// late against the period the plugin waits (self-tuned: MergePeriodMs)
			period := time.Duration(r.cfg.MergeIntervalMs) * time.Millisecond
			if st.MergePeriodMs > 0 {
				period = time.Duration(st.MergePeriodMs) * time.Millisecond
			}
			if late := cdcMergeLate(st.NextMergeAt, period, time.Now()); late > 0 {
				cluster.WorkloadStateMachine.AddState("WARN0353@"+name, state.State{ErrType: "WARNING", ErrKey: "WARN0353", ErrDesc: fmt.Sprintf(clusterError["WARN0353"], name, cluster.Name, late, period, at), ErrFrom: "REPL"})
			}
			// the merges cannot keep up at the maximum: on the target server, where the staging
			// grows (T3: server level, workload domain); the plugin computes it from its moving
			// average, so it does not flap with one slow merge
			// a version's build waits for free space on its target (a second copy): on that server
			if st.VersionWaiting != "" {
				cluster.WorkloadStateMachine.AddState("WARN0378@"+name, state.State{ErrType: "WARNING", ErrKey: "WARN0378", ErrDesc: fmt.Sprintf(clusterError["WARN0378"], name, cluster.Name, st.VersionWaiting), ErrFrom: "REPL", ServerUrl: cluster.replPluginTargetURL(r.cfg)})
			}
			// a version's parts not sorted whole by the index's sort key (its column store's
			// dictionary and extents less compact): the workload domain, on the target server
			sortKeyIndexes := make([]string, 0, len(st.SortKeyNotes))
			for index := range st.SortKeyNotes {
				sortKeyIndexes = append(sortKeyIndexes, index)
			}
			sort.Strings(sortKeyIndexes)
			for _, index := range sortKeyIndexes {
				cluster.WorkloadStateMachine.AddState("WARN0385@"+name+"@"+index, state.State{ErrType: "WARNING", ErrKey: "WARN0385", ErrDesc: fmt.Sprintf(clusterError["WARN0385"], name, cluster.Name, index, st.SortKeyNotes[index]), ErrFrom: "REPL", ServerUrl: cluster.replPluginTargetURL(r.cfg)})
			}
			// a store destination that repaired itself (Memcached: its schema key evicted, written
			// again from the reader's copy): the store is short of memory, on the target server
			for _, table := range slices.Sorted(maps.Keys(st.StoreNotes)) {
				cluster.WorkloadStateMachine.AddState("WARN0386@"+name+"@"+table, state.State{ErrType: "WARNING", ErrKey: "WARN0386", ErrDesc: fmt.Sprintf(clusterError["WARN0386"], name, cluster.Name, table, st.StoreNotes[table]), ErrFrom: "REPL", ServerUrl: cluster.replPluginTargetURL(r.cfg)})
			}
			if st.MergeBehind {
				cluster.WorkloadStateMachine.AddState("WARN0375@"+name, state.State{ErrType: "WARNING", ErrKey: "WARN0375", ErrDesc: fmt.Sprintf(clusterError["WARN0375"], name, cluster.Name, replPluginIndexNames(r.cfg, name), wire.MergeSelfTuneFactor,
					time.Duration(st.MergeAvgMs)*time.Millisecond, time.Duration(st.MergeIntervalMaxMs)*time.Millisecond, period), ErrFrom: "REPL", ServerUrl: cluster.replPluginTargetURL(r.cfg)})
			}
		}
	}
	cluster.checkAnalyticChildStates()
	cluster.raiseCpimportPreflight()
	for path, err := range errs {
		cluster.SetState("WARN0242", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(clusterError["WARN0242"], filepath.Base(path), cluster.Name, "its TOML does not parse: "+err.Error(), time.Duration(0)), ErrFrom: "REPL"})
	}
}

// replPluginIndexNames names the indexes of plugin cfg, comma separated: an index's own process
// holds one; the child's own plugin (no index) is named by def.
func replPluginIndexNames(cfg wire.Config, def string) string {
	var names []string
	for _, i := range cfg.Indexes {
		names = append(names, i.Name)
	}
	if len(names) == 0 {
		return def
	}
	return strings.Join(names, ", ")
}

// cdcMergeLate is how late the merge due at next (RFC 3339) is at now, once it is due since more
// than one merge interval more; 0 while it is not.
func cdcMergeLate(next string, interval time.Duration, now time.Time) time.Duration {
	t, err := time.Parse(time.RFC3339, next)
	if err != nil || interval <= 0 {
		return 0
	}
	if late := now.Sub(t); late > interval {
		return late.Round(time.Second)
	}
	return 0
}

// capBuffer keeps the last max bytes written to it (replPluginStderrMax when 0).
type capBuffer struct {
	mu  sync.Mutex
	buf []byte
	max int
}

func (b *capBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.buf = append(b.buf, p...)
	limit := b.max
	if limit <= 0 {
		limit = replPluginStderrMax
	}
	if over := len(b.buf) - limit; over > 0 {
		b.buf = b.buf[over:]
	}
	return len(p), nil
}

func (b *capBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return string(b.buf)
}

func lastLine(s string) string {
	if i := strings.LastIndex(s, "\n"); i >= 0 {
		return s[i+1:]
	}
	return s
}

// replPluginBuild identifies a plugin binary on disk: its path, size and modification time,
// which change when the pull sync installs a delivered build (a new file renamed over the old
// one), and its checksum (computed once per build) for the logs.
type replPluginBuild struct {
	Path string
	Size int64
	Mod  time.Time
	Sum  string // sha256, its first 12 hex digits; "" not computed
	// Wire: the wire version the build says it speaks (-wire), 0 unknown (a build without the
	// flag, or its check failed: WireErr); Probed once the check is over
	Wire    int
	WireErr string
	Probed  bool
}

func (b replPluginBuild) same(o replPluginBuild) bool {
	return b.Path == o.Path && b.Size == o.Size && b.Mod.Equal(o.Mod)
}

// String: "sha256 1a2b3c4d5e6f, 48.2 MB, 2026-12-14 18:39:24 UTC"
func (b replPluginBuild) String() string {
	sum := b.Sum
	if sum == "" {
		sum = "?"
	}
	return fmt.Sprintf("sha256 %s, %.1f MB, %s", sum, float64(b.Size)/(1<<20), b.Mod.UTC().Format("2006-01-02 15:04:05 MST"))
}

func replPluginBuildOf(path string) (replPluginBuild, bool) {
	info, err := os.Stat(path)
	if err != nil || info.IsDir() {
		return replPluginBuild{}, false
	}
	return replPluginBuild{Path: path, Size: info.Size(), Mod: info.ModTime()}, true
}

// replPluginBuildSum is the first 12 hex digits of the file's sha256, "" when it can not be read.
func replPluginBuildSum(path string) string {
	f, err := os.Open(path) // #nosec G304 — a plugin binary of the plugins folder
	if err != nil {
		return ""
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return ""
	}
	return hex.EncodeToString(h.Sum(nil))[:12]
}

// replPluginNewBuild: whether the plugin's binary is no longer the build its running process
// started from (ok), the two builds, and what the restart waits for ("" restart now). A plugin is
// restarted on a new build only while it runs steadily: never while a restore feeds it (the
// restore would fail, sendReplPluginInput), nor while an index is loaded or rebuilt (the load
// would start over); it then waits (CINF0044) and restarts at the first tick it is steady. A
// plugin stopped (a crash, its backoff) needs nothing: its next start runs the new build. Called
// under replPluginsMu; the new build's checksum is computed once.
func (cluster *Cluster) replPluginNewBuild(r *replPluginRunner, path string, c wire.Config) (from, to replPluginBuild, why string, ok bool) {
	ran := r.build.Load()
	if ran == nil || r.stopped.Load() != nil {
		return
	}
	bin, err := cluster.replPluginBinary(c.Plugin)
	if err != nil {
		return // no binary to restart on: the running process is kept
	}
	cur, found := replPluginBuildOf(bin)
	if !found || cur.same(*ran) {
		return
	}
	auto := cluster.Conf.PluginUpgradeMode() == config.PluginUpgradeAuto
	if p := r.buildPending.Load(); p != nil && p.same(cur) {
		cur = *p // its own copy: the check stores a new value, never writes this one
	} else {
		// a new file: its checksum, computed once per file
		cur.Sum = replPluginBuildSum(bin)
		if ran.Sum != "" && cur.Sum == ran.Sum {
			// the same content written again (a new date only): the same build, nothing to do
			same := *ran
			same.Mod, same.Size = cur.Mod, cur.Size
			r.build.Store(&same)
			r.buildPending.Store(nil)
			return
		}
		pending := cur
		r.buildPending.Store(&pending)
		r.buildWaitLogged.Store(false)
	}
	if !auto {
		// plugin-upgrade restart (or request): the running process keeps its build and its next
		// start runs the new one; its wire is never asked, nothing is restarted on it
		return *ran, cur, "its next restart (plugin-upgrade = " + cluster.Conf.PluginUpgradeMode() + ")", true
	}
	if !cur.Probed && r.probing.CompareAndSwap(false, true) {
		// its wire version, asked off the supervisor's lock (the check runs the binary), one
		// check at a time per plugin: a file rewritten during a check is checked at the next tick
		go func(b replPluginBuild) {
			defer r.probing.Store(false)
			cluster.probeReplPluginWire(r, b, c.Plugin)
		}(cur)
	}
	why = cluster.replPluginBusy(path, r)
	switch {
	case !cur.Probed:
		why = "the check of its wire version"
	case cur.Wire == 0:
		// a build that does not say its wire (built before -wire): never restarted by itself
		why = "a restart by hand (stop and start the link): it does not say its wire version (" + cur.WireErr + ")"
	case cur.Wire != wire.WireVersion:
		why = fmt.Sprintf("a replication-manager of its wire: it speaks wire %d, this replication-manager wire %d", cur.Wire, wire.WireVersion)
	}
	return *ran, cur, why, true
}

// replPluginWireTimeout bounds the run of a build's -wire.
const replPluginWireTimeout = 10 * time.Second

// probeReplPluginWire runs the build's -wire (its signature checked first, as at every start)
// and records the answer on the pending build when it is still the one installed.
func (cluster *Cluster) probeReplPluginWire(r *replPluginRunner, b replPluginBuild, plugin string) {
	res := b
	res.Probed = true
	bin, err := cluster.verifiedReplPlugin(plugin)
	if err == nil && bin != b.Path {
		err = fmt.Errorf("its binary moved to %s", bin)
	}
	if err == nil {
		ctx, cancel := context.WithTimeout(context.Background(), replPluginWireTimeout)
		cmd := exec.CommandContext(ctx, bin, "-wire")
		cmd.Env = []string{"PATH=/usr/local/bin:/usr/bin:/bin"}
		out, rerr := cmd.Output()
		cancel()
		if rerr != nil {
			err = fmt.Errorf("-wire: %v", rerr)
		} else if v, perr := strconv.Atoi(strings.TrimSpace(string(out))); perr != nil || v <= 0 {
			err = fmt.Errorf("-wire answered %q", strings.TrimSpace(string(out)))
		} else {
			res.Wire = v
		}
	}
	if err != nil {
		res.WireErr = err.Error()
	}
	if p := r.buildPending.Load(); p != nil && p.same(b) {
		r.buildPending.Store(&res)
	}
}

// replPluginBusy says what a restart of the plugin would break now, "" when nothing.
func (cluster *Cluster) replPluginBusy(path string, r *replPluginRunner) string {
	if f := cluster.columnstoreFeed.Load(); f != nil && f.path == path {
		return "the restore feeding it"
	}
	st := r.status.Load()
	if st == nil || st.State != wire.StateRunning {
		return "its start"
	}
	for _, in := range st.Inits {
		if in.DoneAt == "" {
			return "the initial load of index " + in.Index
		}
	}
	if len(st.Builds) > 0 {
		return "the rebuild of its index"
	}
	return ""
}
