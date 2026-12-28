package server

import (
	"bufio"
	"bytes"
	"context"
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"github.com/go-git/go-git/v5"
	gitconfig "github.com/go-git/go-git/v5/config"
	git_obj "github.com/go-git/go-git/v5/plumbing/object"
	"github.com/go-git/go-git/v5/plumbing/transport"
	git_https "github.com/go-git/go-git/v5/plumbing/transport/http"
	"github.com/signal18/replication-manager/cluster"
	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/config/manager"
	"github.com/signal18/replication-manager/peer"
	"github.com/signal18/replication-manager/plugins/kvstore/vault"
	"github.com/signal18/replication-manager/plugins/logs"
	"github.com/signal18/replication-manager/plugins/signature"
	"github.com/signal18/replication-manager/utils/githelper"
	"github.com/signal18/replication-manager/utils/meethelper"
	"github.com/signal18/replication-manager/utils/misc"
	log "github.com/sirupsen/logrus"
	"github.com/spf13/viper"
)

// gitImportNetworkTimeout bounds the staging clone the same way
// config.gitNetworkTimeout bounds every other go-git network operation in
// this codebase: without it a hung remote holds runtimeClusterStartMu forever.
const gitImportNetworkTimeout = 120 * time.Second

// DynamicClusterImportResult is the structured, always-200 result of
// FetchDynamicClustersFromGit: some clusters may import while others fail
// or are skipped, and the caller reports all of it in one payload.
type DynamicClusterImportResult struct {
	Imported        []string          `json:"imported"`
	SkippedExisting []string          `json:"skipped_existing"`
	Invalid         []string          `json:"invalid"`
	Errors          map[string]string `json:"errors"`
}

// nonDynamicClusterDirs lists staged main-config-repo root directories that
// are never dynamic cluster directories, even though they live at repo root
// alongside real cluster directories.
var nonDynamicClusterDirs = map[string]bool{
	".git":     true,
	".pull":    true,
	".tmp":     true,
	"plugins":  true,
	"graphite": true,
	"backups":  true,
}

// FetchDynamicClustersFromGit clones the main config git repo
// (repman.Conf.GitUrl) into a temporary staging directory and imports, live
// and without a restart, any dynamic cluster directory found there that is
// not already known to this instance. Manual, admin-triggered, missing-only,
// never overwrites an existing local cluster. See
// doc/implementation/server/DYNAMIC_CLUSTER_GIT_IMPORT_PLAN.md.
func (repman *ReplicationManager) FetchDynamicClustersFromGit() (*DynamicClusterImportResult, error) {
	if repman.Conf.GitUrl == "" {
		return nil, fmt.Errorf("git URL is not configured")
	}
	tok := repman.Conf.GetDecryptedValue("git-acces-token")
	if tok == "" {
		return nil, fmt.Errorf("git access token is not configured")
	}

	repman.runtimeClusterStartMu.Lock()
	defer repman.runtimeClusterStartMu.Unlock()

	stagedDir, err := repman.stageMainConfigRepoForImport(tok)
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(stagedDir)

	return repman.importStagedDynamicClusters(stagedDir)
}

// importStagedDynamicClusters discovers and imports dynamic clusters from an
// already-staged main config repo checkout. Split out from
// FetchDynamicClustersFromGit purely so the import/rollback loop can be
// exercised in tests against a plain local directory fixture, without a real
// git remote. Callers must already hold runtimeClusterStartMu.
func (repman *ReplicationManager) importStagedDynamicClusters(stagedDir string) (*DynamicClusterImportResult, error) {
	importable, invalid, err := repman.discoverImportableDynamicClusterDirs(stagedDir)
	if err != nil {
		return nil, err
	}

	result := &DynamicClusterImportResult{
		Imported:        []string{},
		SkippedExisting: []string{},
		Invalid:         invalid,
		Errors:          map[string]string{},
	}

	for _, name := range importable {
		if repman.hasLocalCluster(name) {
			result.SkippedExisting = append(result.SkippedExisting, name)
			continue
		}

		if err := repman.importDynamicClusterDir(stagedDir, name); err != nil {
			result.Errors[name] = err.Error()
			continue
		}

		if err := repman.loadAndStartImportedCluster(stagedDir, name); err != nil {
			if rbErr := repman.rollbackFailedImport(name); rbErr != nil {
				result.Errors[name] = fmt.Sprintf("%v; %v", err, rbErr)
			} else {
				result.Errors[name] = err.Error()
			}
			continue
		}

		result.Imported = append(result.Imported, name)
	}

	return result, nil
}

// rollbackFailedImport undoes a partially-completed import so a retry is not
// permanently blocked. Without this, a failure inside
// loadAndStartImportedCluster (e.g. a malformed staged TOML file) would leave
// the copied directory on disk; the next call's hasLocalCluster would
// then see that directory and report the cluster as skipped_existing forever,
// even though it never actually started. Only called after
// importDynamicClusterDir has already copied files into the live working
// directory.
//
// Returns an error if removing the directory itself fails (e.g. a
// permission problem) — that case is still best-effort (nothing can force a
// filesystem to allow deletion), but the caller must surface it rather than
// silently swallow it: a leftover directory after a failed RemoveAll would
// otherwise poison retries exactly the way this function exists to prevent,
// except now with no error ever reported to the operator.
func (repman *ReplicationManager) rollbackFailedImport(name string) error {
	repman.Lock()
	delete(repman.Clusters, name)
	delete(repman.Confs, name)
	delete(repman.VersionConfs, name)
	delete(repman.ImmuableFlagMaps, name)
	delete(repman.DynamicFlagMaps, name)
	for i, n := range repman.ClusterList {
		if n == name {
			repman.ClusterList = append(repman.ClusterList[:i], repman.ClusterList[i+1:]...)
			break
		}
	}
	repman.Unlock()

	dst := filepath.Join(repman.Conf.WorkingDir, name)
	if err := os.RemoveAll(dst); err != nil {
		return fmt.Errorf("in-memory registration rolled back, but cleanup of %s failed: %w — manual removal required before retry", dst, err)
	}
	return nil
}

// hasLocalCluster reports whether name is already running or already
// has a persisted directory in the live working directory — either makes it
// ineligible for import (see Skip policy in the import plan).
func (repman *ReplicationManager) hasLocalCluster(name string) bool {
	repman.Lock()
	_, running := repman.Clusters[name]
	repman.Unlock()
	if running {
		return true
	}
	// a cluster on disk is its configuration, <working-dir>/<name>/<name>.toml (the file the
	// startup discovery loads): a directory without it (a deleted cluster's leftover logs) is not
	// a cluster and never blocks the name
	_, err := os.Stat(filepath.Join(repman.Conf.WorkingDir, name, name+".toml"))
	return err == nil
}

// stageMainConfigRepoForImport clones the main config repo into a fresh temp
// directory under working-dir/.tmp so it can be inspected without touching
// the live working directory. The caller must remove the returned directory.
func (repman *ReplicationManager) stageMainConfigRepoForImport(tok string) (string, error) {
	tmpRoot := filepath.Join(repman.Conf.WorkingDir, ".tmp")
	if err := os.MkdirAll(tmpRoot, 0755); err != nil {
		return "", fmt.Errorf("cannot create staging root %s: %w", tmpRoot, err)
	}

	stagedDir, err := os.MkdirTemp(tmpRoot, "git-import-*")
	if err != nil {
		return "", fmt.Errorf("cannot create staging directory: %w", err)
	}

	cloneopt := &git.CloneOptions{
		URL:               repman.Conf.GitUrl,
		RecurseSubmodules: git.DefaultSubmoduleRecursionDepth,
		Auth: &git_https.BasicAuth{
			Username: repman.Conf.GitUsername,
			Password: tok,
		},
		Depth: 1,
	}

	// Stage from the branch this instance actually tracks, not necessarily
	// the remote's default branch, so an instance running on a non-default
	// branch imports from the same source it pushes to. Mirrors
	// ConfigManager.RefreshGitMetadata's branch resolution (same fallback
	// chain: current local branch -> master -> remote default on retry).
	if refName, ok := manager.ResolveCurrentLocalBranch(repman.Conf.WorkingDir); ok {
		cloneopt.ReferenceName = refName
		cloneopt.SingleBranch = true
		repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModGit, config.LvlInfo, "Staging dynamic cluster import using current local branch reference %s", refName)
	} else {
		repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModGit, config.LvlWarn, "Could not determine current local branch for dynamic cluster import; falling back to remote default branch")
	}

	ctx, cancel := context.WithTimeout(context.Background(), gitImportNetworkTimeout)
	defer cancel()

	if _, cloneErr := git.PlainCloneContext(ctx, stagedDir, false, cloneopt); cloneErr != nil {
		if cloneopt.ReferenceName != "" && manager.IsReferenceNotFoundError(cloneErr) {
			repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModGit, config.LvlWarn, "Staging clone with reference %s failed (%v); retrying with remote default branch", cloneopt.ReferenceName, cloneErr)
			if err := os.RemoveAll(stagedDir); err != nil {
				return "", fmt.Errorf("cannot reset staging directory before retry: %w", err)
			}
			if err := os.MkdirAll(stagedDir, 0755); err != nil {
				return "", fmt.Errorf("cannot recreate staging directory before retry: %w", err)
			}
			cloneopt.ReferenceName = ""
			cloneopt.SingleBranch = false
			if _, retryErr := git.PlainCloneContext(ctx, stagedDir, false, cloneopt); retryErr != nil {
				os.RemoveAll(stagedDir)
				return "", fmt.Errorf("cannot stage main config repo: %w", retryErr)
			}
		} else {
			os.RemoveAll(stagedDir)
			return "", fmt.Errorf("cannot stage main config repo: %w", cloneErr)
		}
	}

	return stagedDir, nil
}

// discoverImportableDynamicClusterDirs inspects the staged repo root and
// classifies each directory as importable (contains <name>/<name>.toml) or
// invalid (anything else that is not a known non-cluster directory).
func (repman *ReplicationManager) discoverImportableDynamicClusterDirs(stagedDir string) (importable []string, invalid []string, err error) {
	entries, err := os.ReadDir(stagedDir)
	if err != nil {
		return nil, nil, fmt.Errorf("cannot read staged repo %s: %w", stagedDir, err)
	}

	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		name := e.Name()
		if nonDynamicClusterDirs[name] {
			continue
		}

		tomlPath := filepath.Join(stagedDir, name, name+".toml")
		if _, statErr := os.Stat(tomlPath); statErr == nil {
			importable = append(importable, name)
		} else {
			invalid = append(invalid, name)
		}
	}

	return importable, invalid, nil
}

// importDynamicClusterDir copies a staged cluster directory into the live
// working directory. Callers must have already confirmed via
// hasLocalCluster that the destination does not exist — this feature
// never overwrites an existing local cluster.
//
// The existence check is repeated here (rather than trusting the caller)
// because it draws the line that makes cleanup on failure safe: CopyDir only
// starts writing into dst after confirming dst does not exist, so once that
// is true here too, any later CopyDir failure necessarily means a partial
// copy that this call itself created — never a pre-existing directory — and
// is therefore always safe to remove. Without this, a failure partway
// through the copy (disk full, permission error on one file) would leave a
// half-written directory behind, and the next retry's hasLocalCluster
// check would see it and skip the cluster as "existing" forever.
func (repman *ReplicationManager) importDynamicClusterDir(stagedDir, name string) error {
	src := filepath.Join(stagedDir, name)
	dst := filepath.Join(repman.Conf.WorkingDir, name)

	if _, err := os.Stat(dst); err == nil {
		// a directory without the cluster's configuration is a deleted cluster's leftover (its
		// logs), not a cluster (hasLocalCluster): removed, the import goes on
		if repman.hasLocalCluster(name) {
			return fmt.Errorf("destination already exists: %s", dst)
		}
		if rmErr := os.RemoveAll(dst); rmErr != nil {
			return fmt.Errorf("cannot remove the leftover directory %s: %w", dst, rmErr)
		}
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("cannot stat destination %s: %w", dst, err)
	}

	if err := misc.CopyDir(src, dst); err != nil {
		// CopyDir only starts writing into dst after confirming it does not
		// exist (checked above), so dst here is necessarily a partial copy
		// this call itself created and it is always safe to remove.
		// RemoveAll itself failing (e.g. a permission problem) is best-effort
		// — nothing can force a filesystem to allow deletion — but that
		// failure must be surfaced rather than swallowed, or a leftover
		// partial directory would poison hasLocalCluster on every retry with
		// no error ever visible to the operator.
		if rmErr := os.RemoveAll(dst); rmErr != nil {
			return fmt.Errorf("copy failed (%v) and cleanup of partial directory also failed: %w — manual removal of %s required before retry", err, rmErr, dst)
		}
		return err
	}

	return nil
}

// reconstructImportedClusterConfig builds the config.Config for a newly
// imported cluster from its now-live <name>/<name>.toml, using an isolated
// Viper reader — never the shared repman.ViperConfig.
//
// Saved cluster files are delta overlays, not standalone configs, so the
// staged repo's own default.toml (not this instance's) provides the
// reconstruction context: that is the default baseline the exporting
// instance computed its per-cluster delta against. Locally immutable keys
// (CLI flags, /etc config, env) are still protected from being overwritten,
// mirroring InitConfig's saved-default merge, so this instance's own
// server-scoped settings remain authoritative.
//
// Split out from loadAndStartImportedCluster (pure, no repman mutation other
// than the brief lock to read the default flag maps) so the reconstruction
// logic itself — the part unique to this feature — can be tested directly
// against a local directory fixture without going through StartCluster()'s
// much heavier cluster.Init() machinery.
func (repman *ReplicationManager) reconstructImportedClusterConfig(stagedDir, name string) (config.Config, error) {
	isolated := viper.New()
	isolated.SetConfigType("toml")

	stagedDefaultToml := filepath.Join(stagedDir, "default.toml")
	if _, err := os.Stat(stagedDefaultToml); err == nil {
		isolated.SetConfigFile(stagedDefaultToml)
		if err := isolated.MergeInConfig(); err != nil {
			return config.Config{}, fmt.Errorf("cannot parse staged default.toml: %w", err)
		}
	}

	clusterTomlPath := filepath.Join(repman.Conf.WorkingDir, name, name+".toml")
	isolated.SetConfigName(name)
	isolated.SetConfigFile(clusterTomlPath)
	if err := isolated.MergeInConfig(); err != nil {
		return config.Config{}, fmt.Errorf("cannot parse %s: %w", clusterTomlPath, err)
	}

	baseConf := *repman.Conf
	if cf3 := isolated.Sub("saved-default"); cf3 != nil {
		for _, f := range cf3.AllKeys() {
			if v, ok := repman.Conf.GetImmuableFlag(f); ok {
				cf3.Set(f, v)
			}
		}
		repman.initAlias(cf3)
		cf3.Unmarshal(&baseConf)
	}

	repman.Lock()
	defaultImmuable := repman.ImmuableFlagMaps["default"]
	defaultDynamic := repman.DynamicFlagMaps["default"]
	repman.Unlock()

	return repman.GetClusterConfig(isolated, defaultImmuable, defaultDynamic, name, baseConf), nil
}

// registerImportedCluster makes clusterConf visible to the rest of the
// server — ClusterList, Confs, VersionConfs — the same bookkeeping every
// StartCluster() caller performs beforehand (see AddCluster,
// PullCloud18Configs). Split out so tests can verify this "runtime
// visibility" step directly, independent of StartCluster()'s own
// cluster.Init() machinery.
func (repman *ReplicationManager) registerImportedCluster(name string, clusterConf config.Config) {
	repman.Lock()
	repman.ClusterList = append(repman.ClusterList, name)
	repman.Confs[name] = clusterConf
	repman.VersionConfs[name] = new(config.ConfVersion)
	repman.VersionConfs[name].ConfInit = clusterConf
	repman.Unlock()
}

// loadAndStartImportedCluster reconstructs the imported cluster's config,
// registers it, and starts it.
func (repman *ReplicationManager) loadAndStartImportedCluster(stagedDir, name string) error {
	clusterConf, err := repman.reconstructImportedClusterConfig(stagedDir, name)
	if err != nil {
		return err
	}

	repman.registerImportedCluster(name, clusterConf)

	if _, err := repman.StartCluster(name); err != nil {
		return err
	}

	repman.refreshAllPeers()
	return nil
}

func (repman *ReplicationManager) GetIsGitPush() bool {
	repman.GitPushLock.Lock()
	defer repman.GitPushLock.Unlock()
	return repman.IsGitPush
}

func (repman *ReplicationManager) SetIsGitPush(val bool) {
	repman.GitPushLock.Lock()
	defer repman.GitPushLock.Unlock()
	repman.IsGitPush = val
	for _, cl := range repman.Clusters {
		cl.IsGitPush = val
	}

	repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModGit, config.LvlDbg, "Git push changed: %t", val)
}

func (repman *ReplicationManager) SetIsGitPull(val bool) {
	repman.IsGitPull = val
	for _, cl := range repman.Clusters {
		cl.IsGitPull = val
	}

	repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModGit, config.LvlDbg, "Git pull changed: %t", val)
}

func (repman *ReplicationManager) InitGitConfig(conf *config.Config) error {
	if repman.GetIsGitPush() {
		return nil
	}

	repman.SetIsGitPush(true)
	defer repman.SetIsGitPush(false)

	if conf.GitUrl != "" && conf.GitAccesToken != "" && !conf.Cloud18 {
		var tok string

		if conf.IsVaultUsed() && conf.IsPath(conf.GitAccesToken) {
			// the server's own Vault, through the one Vault code (#2227)
			vkv := vault.NewVaultKV(vault.VaultSettingsFromConfig(conf), nil)
			ctx := context.Background()
			conn, err := vkv.Connect(ctx)
			if err != nil {
				repman.Logrus.Printf("Error vault connection %v", err)
			} else {
				tok, err = vkv.Read(ctx, conn, conf.GitAccesToken, "git-acces-token")
			}
			if err != nil {
				repman.Logrus.Printf("Error get vault git-acces-token value %v", err)
				tok = conf.GetDecryptedValue("git-acces-token")
			} else {
				var Secrets config.Secret
				Secrets.Value = tok
				conf.Secrets.Set("git-acces-token", Secrets)
			}

		} else {
			tok = conf.GetDecryptedValue("git-acces-token")
		}

		conf.CloneConfigFromGit(conf.GitUrl, conf.GitUsername, tok, conf.WorkingDir)
	}

	if conf.Cloud18 && conf.Cloud18GitProjects() {
		// Registered through Cloud18 (#2159): the instance's own project tokens, one per
		// repository, renewed by themselves before they end. No GitLab login, no password.
		if conf.Cloud18Domain == "" || conf.Cloud18SubDomain == "" || conf.Cloud18SubDomainZone == "" {
			return fmt.Errorf("Cloud18 URI is incomplete")
		}
		repman.SetCloudPartner()
		name := conf.Cloud18SubDomain + "-" + conf.Cloud18SubDomainZone
		conf.GitUrl = conf.OAuthProvider + "/" + conf.Cloud18Domain + "/" + name + ".git"
		conf.GitUrlPull = conf.OAuthProvider + "/" + conf.Cloud18Domain + "/" + name + "-pull.git"
		conf.GitUsername = "replication-manager" // GitLab takes any user name with a token
		conf.SetImmuableFlag("git-url", conf.GitUrl)
		conf.SetImmuableFlag("git-url-pull", conf.GitUrlPull)
		conf.SetImmuableFlag("git-username", conf.GitUsername)
		// no renewal here: at start conf is the config being built (it replaces repman.Conf
		// afterwards), a renewed token could not be saved at once; cloud18TokenRenewals does it
		if conf.ConfRestoreOnStart {
			conf.ConfRestoreOnStart = false
			conf.SetImmuableFlag("monitoring-restore-config-on-start", false)
			// the Cloud18 login is the instance's own, never in git: kept across the restore
			keepLogin := conf.KeepCloud18LoginFile()
			os.RemoveAll(conf.WorkingDir)
			conf.CloneConfigFromGit(conf.GitUrl, conf.GitUsername, conf.GetDecryptedValue("git-acces-token"), conf.WorkingDir)
			conf.CloneConfigFromGit(conf.GitUrlPull, conf.GitUsername, conf.GitPullToken(), conf.WorkingDir+"/.pull")
			if keepLogin != nil {
				keepLogin()
			}
		}
		return nil
	}

	if conf.Cloud18GitUser != "" && conf.Cloud18GitPassword != "" && conf.Cloud18 {
		gituser := conf.Cloud18GitUser
		gitpassword := conf.GetDecryptedValue("cloud18-gitlab-password")
		// The instance's own token first (#2159): renewed by itself (cloud18TokenRenewals), it needs
		// no password grant, which GitLab ends; the grant is only used when that token no longer works.
		var acces_tok string
		var err error
		if saved := conf.GetDecryptedValue("git-acces-token"); saved != "" {
			if valid, _ := githelper.PATValid(saved); valid {
				acces_tok = saved
			}
		}
		if acces_tok == "" {
			acces_tok, err = githelper.GetGitLabTokenBasicAuth(gituser, gitpassword, conf.IsEligibleForPrinting(config.ConstLogModGit, config.LvlDbg))
		}
		if err != nil {
			if conf.Verbose || conf.IsEligibleForPrinting(config.ConstLogModGit, config.LvlErr) {
				// the user, never the password
				repman.Logrus.Errorf("GitLab login of %s failed: %s", conf.Cloud18GitUser, err)
			}
			// GitLab stops the password grant (#2159): register again through Cloud18 (GWARN022)
			repman.cloud18PasswordRefused.Store(true)
			conf.Cloud18 = false
			return err
		}

		//to get meet token and create a client while login
		// GitLab holds this account (GWARN028): not asked again before meetAuthRetryInterval
		if repman.meetAuthRequired.heldRecently(gituser) {
			// keep the chat client as it is
		} else if userID, err := meethelper.CreateMeetUserClient(gituser, gitpassword, repman.Conf.IsEligibleForPrinting(config.ConstLogModSupport, "ERROR")); err != nil {
			if repman.meetAuthRequired.track(gituser, err) && repman.Conf.LogSupport {
				repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModSupport, config.LvlWarn, "Error retrieving meet token: %s", err)
			}
		} else {
			repman.meetAuthRequired.track(gituser, nil)
			repman.MeetUserID = userID
			for _, cluster := range repman.Clusters {
				cluster.MeetUserID = userID
			}
			repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModSupport, config.LvlInfo, "Meet token is retrieved")
		}

		if conf.Cloud18Domain == "" {
			return fmt.Errorf("Cloud18Domain is empty")
		}

		if conf.Cloud18SubDomain == "" {
			return fmt.Errorf("Cloud18SubDomain is empty")
		}

		if conf.Cloud18SubDomainZone == "" {
			return fmt.Errorf("Cloud18SubDomainZone is empty")
		}

		repman.SetCloudPartner()

		uid, err := githelper.GetGitLabUserId(acces_tok, conf.IsEligibleForPrinting(config.ConstLogModGit, config.LvlDbg))
		if err != nil {
			if conf.Verbose || conf.IsEligibleForPrinting(config.ConstLogModGit, config.LvlErr) {
				repman.Logrus.Errorf("%s\n", err.Error())
			}
			conf.Cloud18 = false
			return err
		} else if uid == 0 {
			if conf.Verbose || conf.IsEligibleForPrinting(config.ConstLogModGit, config.LvlErr) {
				repman.Logrus.Errorf("Invalid user Id \n")
			}
			conf.Cloud18 = false
			return fmt.Errorf("Invalid user Id")
		}

		_, err = githelper.InitGroupAccessLevel(acces_tok, conf.Cloud18Domain, uid, conf.IsEligibleForPrinting(config.ConstLogModGit, config.LvlDbg))
		if err != nil {
			if conf.Verbose || conf.IsEligibleForPrinting(config.ConstLogModGit, config.LvlErr) {
				repman.Logrus.Errorf("%s\n", err.Error())
			}
			conf.Cloud18 = false
			return err
		}

		tokenName := conf.GetInstancePATName()
		// The saved token (git-acces-token, encrypted in the config) when GitLab still accepts it:
		// a rotation at every start or settings change left a revoked token behind each time
		// (100,000+ in GitLab). The daily rotation renews it.
		personal_access_token := conf.GetDecryptedValue("git-acces-token")
		minted := false
		valid, err := githelper.PATValid(personal_access_token)
		if valid && err != nil {
			repman.Logrus.Warnf("GitLab token not checked, keeping the saved one: %v", err)
		}
		if !valid {
			minted = true
			personal_access_token, _ = githelper.GetGitLabTokenOAuth(acces_tok, tokenName, conf.IsEligibleForPrinting(config.ConstLogModGit, config.LvlDbg))
		}
		if personal_access_token == "" {
			personal_access_token, err = githelper.CreatePersonalAccessTokenCSRF(conf.Cloud18GitUser, conf.GetDecryptedValue("cloud18-gitlab-password"), tokenName)
			if err != nil && (conf.Verbose || conf.IsEligibleForPrinting(config.ConstLogModGit, config.LvlErr)) {
				repman.Logrus.Errorf("%v", err.Error())
			}
		}

		if guard := conf.PersonalGitTokenRefused(); guard != nil && personal_access_token != "" {
			// never reached (the project-token branch returned above): the guard of the one owner
			repman.Logrus.Errorf("%v", guard)
			return guard
		}
		if personal_access_token != "" {
			var Secrets config.Secret
			Secrets.Value = personal_access_token
			conf.Secrets.Set("git-acces-token", Secrets)
			path := conf.Cloud18Domain + "/" + conf.Cloud18SubDomain + "-" + conf.Cloud18SubDomainZone
			name := conf.Cloud18SubDomain + "-" + conf.Cloud18SubDomainZone
			githelper.GitLabCreateProject(personal_access_token, name, path, conf.Cloud18Domain, uid, conf.IsEligibleForPrinting(config.ConstLogModGit, config.LvlDbg))
			githelper.GitLabCreatePullProject(personal_access_token, name, path, conf.Cloud18Domain, uid, conf.IsEligibleForPrinting(config.ConstLogModGit, config.LvlDbg))

			conf.GitUrl = conf.OAuthProvider + "/" + conf.Cloud18Domain + "/" + conf.Cloud18SubDomain + "-" + conf.Cloud18SubDomainZone + ".git"
			conf.GitUrlPull = conf.OAuthProvider + "/" + conf.Cloud18Domain + "/" + conf.Cloud18SubDomain + "-" + conf.Cloud18SubDomainZone + "-pull.git"
			conf.GitUsername = conf.Cloud18GitUser
			conf.SetImmuableFlag("git-url", conf.GitUrl)
			conf.SetImmuableFlag("git-url-pull", conf.GitUrlPull)
			conf.SetImmuableFlag("git-username", conf.GitUsername)
			repman.keepGitAccessToken(conf, personal_access_token)
			if minted {
				repman.Save()
			}

			if conf.ConfRestoreOnStart {
				conf.ConfRestoreOnStart = false
				conf.SetImmuableFlag("monitoring-restore-config-on-start", false)
				keepLogin := conf.KeepCloud18LoginFile()
				os.RemoveAll(conf.WorkingDir)
				conf.CloneConfigFromGit(conf.GitUrl, conf.GitUsername, conf.GitAccesToken, conf.WorkingDir)
				conf.CloneConfigFromGit(conf.GitUrlPull, conf.GitUsername, conf.GitAccesToken, conf.WorkingDir+"/.pull")
				if keepLogin != nil {
					keepLogin()
				}
			}

		} else if conf.IsEligibleForPrinting(config.ConstLogModGit, config.LvlInfo) {
			err := fmt.Errorf("Could not get personal access token from gitlab")
			repman.Logrus.WithField("group", repman.ClusterList[cfgGroupIndex]).Infof("%s", err.Error())
			return err
		}

	}

	return nil
}

// DEAD CODE — no callers. Superseded by ConfigManager.PushAllConfigsToGit
// (config/manager/manager.go), the only live push path. Kept for reference only;
// safe to delete. Do not wire back in: it calls the dead repman.PushConfigToGit
// below, which stages agents.json unthrottled and bypasses the ConfigManager queue.
func (repman *ReplicationManager) PushAllConfigsToGit() error {
	defer func() {
		if r := recover(); r != nil {
			repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModGit, config.LvlErr, "Error pushing to git: %v", r)
		}
	}()

	if repman.Conf.GitUrl == "" {
		repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModGit, config.LvlInfo, "No Git URL provided, skipping push")
		return nil
	}

	repman.IsGitPush = true
	defer func() {
		repman.IsGitPush = false
	}()

	repman.AddPullToGitignore()
	repman.AddTempDirToGitignore()
	repman.AddPluginDirToGitignore()
	repman.AddDictTablesToGitignore()
	addLineToGitignore(repman.Conf.WorkingDir+"/.gitignore", "*/variable-diff.json")
	// Event log instance-local state and crash-safe temp files never travel.
	addLineToGitignore(repman.Conf.WorkingDir+"/.gitignore", "event-log-state.json")
	// User-issued API tokens store (encrypted, instance-local; never in config git).
	addLineToGitignore(repman.Conf.WorkingDir+"/.gitignore", "api-tokens.json")
	addLineToGitignore(repman.Conf.WorkingDir+"/.gitignore", "api-tokens.json.tmp")
	addLineToGitignore(repman.Conf.WorkingDir+"/.gitignore", "*.new")
	// The .config isolated clone is replaced by the config event log
	// (doc/implementation/config/CONFIG_EVENT_LOG.md); drop leftovers.
	os.RemoveAll(filepath.Join(repman.Conf.WorkingDir, ".config"))

	repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModGit, config.LvlInfo, "Pushing All Configs To Git")

	err := repman.PushConfigToGit()
	if err != nil && err == transport.ErrRepositoryNotFound {
		os.RemoveAll(repman.Conf.WorkingDir + "/.git")
		err := repman.PushConfigToGit()
		if err != nil {
			repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModGit, config.LvlErr, "Error pushing to git: %v", err)
			return err
		}
	}

	// Count the commits
	commits, err := repman.CountAllCommits()
	if err != nil {
		repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModGit, config.LvlWarn, "Error counting commits: %v", err)
		return err
	}

	if commits >= 10 {
		os.RemoveAll(repman.Conf.WorkingDir + "/.git")
		err := repman.ShallowClone()
		if err != nil {
			repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModGit, config.LvlErr, "Error shallow cloning: %v", err)
			return err
		}
	}

	return nil
}

func (repman *ReplicationManager) PullCloud18Configs() {
	// runs last (deferred first): the hidden partners follow the catalogue and the plan just read
	defer repman.reconcileHiddenPartners()
	defer repman.readCloud18PullState() // the back office's answer to the instance's requests (#2159)
	gm := repman.ConfigManager.GetGitManager()
	if gm == nil {
		repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModGit, config.LvlErr, "Git manager not initialized")
		return
	}
	repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModGeneral, config.LvlDbg, "Queue Pulling Cloud18 Configs")
	repman.ConfigManager.GitPullDir() // Queue the pull
	repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModGeneral, config.LvlDbg, "Waiting for Pulling Cloud18 Configs")

	// Wait for start pull signal
	<-gm.PullCh
	repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModGeneral, config.LvlDbg, "Pulling Cloud18 Configs")

	var pullErr error

	defer func() {
		// Inform the GitManager that the pull is done
		gm.SetPullResult(pullErr)
		gm.DonePullCh <- struct{}{}
	}()

	pullDir := repman.Conf.WorkingDir + "/.pull"

	if repman.Conf.GitUrlPull != "" {
		// Self-heal a pre-symlink upgrade: a legacy real .pull/<cluster>/plugins
		// directory blocks the checkout of the ../plugins symlink the -pull repo now
		// ships, which aborts the whole pull. Normalize it up front.
		repman.normalizePullPluginSymlinks(pullDir)
		err := repman.Conf.CloneConfigFromGit(repman.Conf.GitUrlPull, repman.Conf.GitUsername, repman.Conf.GitPullToken(), pullDir)
		if err != nil {
			os.RemoveAll(pullDir + "/.git")
			repman.normalizePullPluginSymlinks(pullDir) // clear any remaining conflict before the retry
			err = repman.Conf.CloneConfigFromGit(repman.Conf.GitUrlPull, repman.Conf.GitUsername, repman.Conf.GitPullToken(), pullDir)
			if err != nil {
				pullErr = err
				repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModGit, config.LvlErr, "Error pulling cloud18 git config: %v", err)
				return
			}
		}

		repman.applyPullDir(pullDir, false)
		// the plugin data its submodules link, apart: never in this pull's time (server_pull_data.go)
		repman.startPullDataSync(pullDir)
	}

	// A standby also imports the clusters created on the active since it
	// started (#1946); background, throttled, missing-only.
	repman.maybeImportClustersOnStandby(time.Now())

	if repman.Conf.Cloud18 {
		//then to check new file pulled in working dir
		files, err := os.ReadDir(repman.Conf.WorkingDir)
		if err != nil {
			repman.Logrus.Infof("No working directory %s ", repman.Conf.WorkingDir)
		}
		//check all dir of the datadir to check if a new cluster has been pull by git
		for _, f := range files {
			new_cluster_discover := true
			if f.IsDir() && f.Name() != "graphite" && f.Name() != "backups" && f.Name() != ".git" && f.Name() != "cloud18.toml" && !strings.Contains(f.Name(), ".json") && !strings.Contains(f.Name(), ".csv") && f.Name() != ".pull" && f.Name() != "plugins" {
				repman.Lock()
				_, alreadyKnown := repman.Clusters[f.Name()]
				repman.Unlock()
				if alreadyKnown {
					new_cluster_discover = false
				}
			} else {
				new_cluster_discover = false
			}
			//find a dir that is not in the cluster list (and diff from backups and graphite)
			//so add the to new cluster to the repman
			if new_cluster_discover {
				//check if this there is a config file in the dir
				if _, err := os.Stat(repman.Conf.WorkingDir + "/" + f.Name() + "/" + f.Name() + ".toml"); !os.IsNotExist(err) {
					//init config, start the cluster and add it to the cluster list

					// Same runtime cluster-start lock as AddCluster() and
					// FetchDynamicClustersFromGit(): this auto-discovery path is a
					// third live StartCluster() entrypoint and must not race the
					// other two over the same cluster name. See
					// doc/implementation/server/DYNAMIC_CLUSTER_GIT_IMPORT_PLAN.md.
					//
					// new_cluster_discover above was only a fast, lock-protected
					// pre-filter — re-check membership now that the lock is held,
					// since another entrypoint may have registered this exact
					// cluster name while this goroutine was waiting for the lock.
					repman.runtimeClusterStartMu.Lock()
					repman.Lock()
					_, alreadyKnown := repman.Clusters[f.Name()]
					repman.Unlock()
					if alreadyKnown {
						repman.runtimeClusterStartMu.Unlock()
						continue
					}

					repman.ViperConfig.SetConfigName(f.Name())
					repman.ViperConfig.SetConfigFile(repman.Conf.WorkingDir + "/" + f.Name() + "/" + f.Name() + ".toml")
					err := repman.ViperConfig.MergeInConfig()
					if err != nil {
						repman.Logrus.Errorf("Config error in %s: %s", repman.Conf.WorkingDir+"/"+f.Name()+"/"+f.Name()+".toml", err.Error())
					}
					repman.Confs[f.Name()] = repman.GetClusterConfig(repman.ViperConfig, repman.Conf.ImmuableFlagMap, repman.Conf.DynamicFlagMap, f.Name(), *repman.Conf)
					repman.StartCluster(f.Name())
					repman.Lock()
					if c, ok := repman.Clusters[f.Name()]; ok {
						c.IsGitPull = true
					}
					repman.ClusterList = append(repman.ClusterList, f.Name())
					repman.Unlock()
					repman.runtimeClusterStartMu.Unlock()
					repman.refreshAllPeers()
				}
			}
		}
	}
}

// pulledPluginIsBuiltin: the pulled file is the binary of a log plugin that runs built in
// (logplugin.GlobalRegistry), the duplicate LoadPluginsFromDir skips.
func pulledPluginIsBuiltin(file string) bool {
	if filepath.Ext(file) != "" || !strings.HasPrefix(file, "plugin-") {
		return false
	}
	return logplugin.GlobalRegistry.Has(strings.TrimPrefix(file, "plugin-"))
}

// pulledPluginFamilyUnknown says whether a pulled binary belongs to a plugin family this
// replication-manager does not know (pluginsig.FamilyOf): a family added after this build, that
// the back office delivers to every instance of a plan. This binary has no loader for it, so the
// file is skipped quietly: one INFO line the first time per plugin name in this process, never a
// WARN at each pull, never a WARN0206 on every cluster (it is no HA problem, the plugin is only
// newer than this binary): one instance-level INFO state, GINF009, names them all.
func (repman *ReplicationManager) pulledPluginFamilyUnknown(file string) bool {
	if filepath.Ext(file) != "" {
		return false
	}
	if _, _, err := pluginsig.FamilyOf(file); !errors.Is(err, pluginsig.ErrUnknownFamily) {
		return false
	}
	if !repman.pullPluginUnknownFamilyLogged[file] {
		if repman.pullPluginUnknownFamilyLogged == nil {
			repman.pullPluginUnknownFamilyLogged = make(map[string]bool)
		}
		repman.pullPluginUnknownFamilyLogged[file] = true
		repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModPlugin, config.LvlInfo,
			"[logplugin] pull plugin %s skipped: its plugin family is newer than this replication-manager", file)
	}
	return true
}

// applyPullDir runs what follows a pull of the -pull repo into pullDir: cloud18.toml, the
// peer, partner and marketplace files, the plugins and their data. The git pull and
// license-pull (#2309) share it. withCloud18Config applies cloud18.toml even when cloud18 is
// off, as it is on an air-gapped instance; the git pull applies it only when cloud18 is on.
func (repman *ReplicationManager) applyPullDir(pullDir string, withCloud18Config bool) {
	if repman.Conf.Cloud18 || withCloud18Config {
		repman.CheckCloud18Config(pullDir + "/cloud18.toml")
	}
	if repman.Conf.Cloud18 {
		repman.LoadPeerJson()
		repman.UpdateLocalPeer()
		repman.LoadPartnersJson()
		repman.LoadMarketplaceCatalogue()
	}

	// Copy plugin binaries from pull repo into each cluster's working dir
	// so ReloadLogPlugins can find them.
	repman.syncPluginsFromPull(pullDir)
	// the licences the pull delivered (license.json, plugin-licence): read at each pull (T34)
	repman.readInstanceLicence()

	// Copy global plugin data files (e.g. enterprise-security-issues.json)
	// from pull repo root plugins/data/ → ShareDir/plugins/data/.
	repman.syncPluginDataFromPull(pullDir)

	// the News panel the back office delivers to this instance (server_news.go)
	repman.loadNewsFromPull()
}

// syncPluginsFromPull copies plugin binaries from the pull repo root
// (pullDir/plugins/) into a shared directory (WorkingDir/plugins/) and
// ensures each cluster's plugins/ is a symlink to that shared dir.
//
// On upgrade from per-cluster copies, existing real plugin directories are
// migrated: contents are moved to the shared dir and replaced by a symlink.
//
// Each binary is copied only when its signature passes (logplugin.VerifyPluginSignature):
// the signature embedded in the binary, or, for a binary built before it, the detached .sig
// its release shipped in ShareDir/plugins. A refused one whose installed copy verifies (a stale
// pulled file: the plugin keeps running from the installed copy) is one instance-level GWARN033
// naming the pulled file; one with no valid installed copy (the plugin is missing) is a WARN0206
// state on every cluster, with the reason. Both last while the pull holds the refused file.
//
// A pulled log plugin that a built-in plugin replaces (plugin-enterprise-security, -replication,
// -workload: external binaries of the older sets, built in since) is skipped, as the loader skips
// it: it never runs, so it is neither verified, copied nor refused. The back office never removes a
// delivered file, so a pull keeps such a file for good, unsigned: refusing it opened three WARN0206
// on every cluster for a plugin that runs built in.
func (repman *ReplicationManager) syncPluginsFromPull(pullDir string) {
	sharedDir := filepath.Join(repman.Conf.WorkingDir, logplugin.PluginDirName)
	if err := os.MkdirAll(sharedDir, 0755); err != nil {
		repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModPlugin, config.LvlErr,
			"[logplugin] cannot create shared plugin dir %s: %v", sharedDir, err)
		return
	}

	srcDir := filepath.Join(pullDir, logplugin.PluginDirName)
	changed := 0
	refused := map[string]string{}
	// kept: the refused pulled files whose installed copy verifies (the plugin is loaded from it)
	kept := map[string]pullPluginKeptFile{}
	// unknownFamily: the pulled plugins of a family this binary does not know (GINF009)
	var unknownFamily []string
	defer func() {
		repman.pullPluginRefusedReason = refused
		missing := make(map[string]string, len(refused))
		for name, reason := range refused {
			if _, ok := kept[name]; !ok {
				missing[name] = reason
			}
		}
		// kept first: a tick between the two never shows a refused plugin as neither state
		repman.pullPluginStateMu.Lock()
		repman.pullPluginKept = kept                   // replaced whole, never mutated after: the tick reads a copy
		repman.pullPluginUnknownFamily = unknownFamily // replaced whole, like kept
		repman.pullPluginStateMu.Unlock()
		cluster.SetPluginRefusals(cluster.PluginRefusalPull, missing)
	}()
	if info, err := os.Stat(srcDir); err == nil && info.IsDir() {
		entries, err := os.ReadDir(srcDir)
		if err != nil {
			repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModPlugin, config.LvlWarn,
				"[logplugin] cannot read pull plugin dir %s: %v", srcDir, err)
		} else {
			for _, e := range entries {
				if e.IsDir() {
					continue
				}
				if pulledPluginIsBuiltin(e.Name()) {
					// never loaded (LoadPluginsFromDir skips it): not verified, copied or refused
					delete(repman.pullPluginRefused, e.Name())
					continue
				}
				if repman.pulledPluginFamilyUnknown(e.Name()) {
					// newer than this binary: never loaded, so neither verified, copied nor refused
					// (no WARN0206); one instance-level GINF009 names them
					delete(repman.pullPluginRefused, e.Name())
					unknownFamily = append(unknownFamily, e.Name())
					continue
				}
				src := filepath.Join(srcDir, e.Name())
				dst := filepath.Join(sharedDir, e.Name())

				// Hash before the signature: a binary already installed was
				// verified when it was copied, and one already refused is the
				// same refusal, so neither is verified nor logged again (#2233).
				if gitPluginFilesEqual(src, dst) {
					delete(repman.pullPluginRefused, e.Name())
					continue
				}

				if filepath.Ext(e.Name()) == "" {
					if repman.Conf.PluginSigningPublicKey != "" {
						sigDir := filepath.Join(repman.Conf.ShareDir, "plugins")
						refusalKey, keyErr := pullPluginRefusalKey(src, filepath.Join(sigDir, e.Name()+".sig"), repman.Conf.PluginSigningPublicKey)
						if keyErr == nil && repman.pullPluginRefused[e.Name()] == refusalKey {
							// the pulled file is the same refusal: not verified again (#2233); the
							// installed copy is, when it changed (installedPluginValid's cache)
							refused[e.Name()] = repman.pullPluginRefusedReason[e.Name()]
							if repman.installedPluginValid(e.Name(), sharedDir, sigDir) {
								kept[e.Name()] = pullPluginKeptFile{File: src, Reason: refused[e.Name()]}
							}
							continue
						}
						if err := logplugin.VerifyPluginSignature(src, sigDir, repman.Conf.PluginSigningPublicKey); err != nil {
							if repman.installedPluginValid(e.Name(), sharedDir, sigDir) {
								kept[e.Name()] = pullPluginKeptFile{File: src, Reason: err.Error()}
								repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModPlugin, config.LvlWarn,
									"[logplugin] pulled plugin file %s refused, the installed copy is kept: %v", src, err)
							} else {
								repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModPlugin, config.LvlWarn,
									"[logplugin] skipping pull plugin %s: %v", e.Name(), err)
							}
							refused[e.Name()] = err.Error()
							if keyErr == nil {
								if repman.pullPluginRefused == nil {
									repman.pullPluginRefused = make(map[string]string)
								}
								repman.pullPluginRefused[e.Name()] = refusalKey
							}
							continue
						}
						delete(repman.pullPluginRefused, e.Name())
					} else {
						repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModPlugin, config.LvlWarn,
							"[logplugin] copying unsigned pull plugin %s (no public key configured)", e.Name())
					}
				}

				if err := gitPluginCopyFile(src, dst); err != nil {
					repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModPlugin, config.LvlWarn,
						"[logplugin] failed to copy plugin file %s: %v", e.Name(), err)
					continue
				}
				if filepath.Ext(e.Name()) == "" {
					os.Chmod(dst, 0755) // #nosec G302 — plugin binaries must be executable
				}
				changed++
			}
		}
	}

	reload := changed > 0
	for _, cluster := range repman.Clusters {
		clusterPluginDir := logplugin.PluginDir(cluster.WorkingDir)
		if repman.ensurePluginSymlink(clusterPluginDir, sharedDir) {
			reload = true
		}
	}

	if reload {
		repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModPlugin, config.LvlInfo,
			"[logplugin] synced %d changed plugin file(s) to shared dir %s", changed, sharedDir)
		for _, cluster := range repman.Clusters {
			cluster.ReloadLogPlugins()
		}
	}
}

// ensurePluginSymlink makes sure clusterPluginDir is a symlink to sharedDir.
// If it is a real directory (pre-upgrade), its contents are moved to sharedDir
// and the directory is replaced with a symlink. Returns true if a migration
// or symlink creation happened.
func (repman *ReplicationManager) ensurePluginSymlink(clusterPluginDir, sharedDir string) bool {
	rel, err := filepath.Rel(filepath.Dir(clusterPluginDir), sharedDir)
	if err != nil {
		rel = sharedDir
	}

	fi, err := os.Lstat(clusterPluginDir)
	if err == nil && fi.Mode()&os.ModeSymlink != 0 {
		target, rerr := os.Readlink(clusterPluginDir)
		if rerr == nil && target == rel {
			return false
		}
		os.Remove(clusterPluginDir)
		repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModPlugin, config.LvlInfo,
			"[logplugin] replacing stale symlink %s (was %s, want %s)", clusterPluginDir, target, rel)
	}

	if err == nil && fi.IsDir() {
		entries, readErr := os.ReadDir(clusterPluginDir)
		if readErr != nil {
			repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModPlugin, config.LvlWarn,
				"[logplugin] cannot read plugin dir for migration %s: %v", clusterPluginDir, readErr)
		} else {
			for _, e := range entries {
				if e.IsDir() {
					continue
				}
				src := filepath.Join(clusterPluginDir, e.Name())
				dst := filepath.Join(sharedDir, e.Name())
				if _, serr := os.Stat(dst); os.IsNotExist(serr) {
					if cerr := gitPluginCopyFile(src, dst); cerr != nil {
						repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModPlugin, config.LvlWarn,
							"[logplugin] migration copy failed %s: %v", e.Name(), cerr)
					} else if filepath.Ext(e.Name()) == "" {
						os.Chmod(dst, 0755)
					}
				}
			}
		}
		if rerr := os.RemoveAll(clusterPluginDir); rerr != nil {
			repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModPlugin, config.LvlErr,
				"[logplugin] cannot remove old plugin dir %s: %v — skipping symlink", clusterPluginDir, rerr)
			return false
		}
		repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModPlugin, config.LvlInfo,
			"[logplugin] migrated %s to symlink → %s", clusterPluginDir, rel)
	}

	if err := os.Symlink(rel, clusterPluginDir); err != nil {
		repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModPlugin, config.LvlErr,
			"[logplugin] cannot create symlink %s → %s: %v", clusterPluginDir, rel, err)
		return false
	}
	return true
}

// normalizePullPluginSymlinks converts any legacy real .pull/<cluster>/plugins
// directory into the ../plugins symlink the -pull repo ships, BEFORE the git
// checkout runs. go-git cannot lay a tracked symlink over a real directory
// ("symlink ../plugins ...: file exists"), which aborts the whole cloud18 pull and
// never recovers (the retry only wipes .git, not the working tree). Instances
// upgraded from the pre-symlink layout still carry those real dirs, so this lets
// them self-heal on the next pull. .pull is fully git-authoritative, so removing a
// stale dir loses nothing — the shared plugins/ and the symlink are restored by the
// pull. No-op when .pull is absent (first clone) or the entry is already a symlink.
func (repman *ReplicationManager) normalizePullPluginSymlinks(pullDir string) {
	entries, err := os.ReadDir(pullDir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if !e.IsDir() || e.Name() == ".git" || e.Name() == logplugin.PluginDirName {
			continue
		}
		clusterPluginDir := filepath.Join(pullDir, e.Name(), logplugin.PluginDirName)
		fi, lerr := os.Lstat(clusterPluginDir)
		if lerr != nil || fi.Mode()&os.ModeSymlink != 0 {
			continue // absent, or already the symlink we want — leave it
		}
		if rerr := os.RemoveAll(clusterPluginDir); rerr != nil {
			repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModGit, config.LvlWarn,
				"[git] cannot normalize legacy plugin dir %s: %v", clusterPluginDir, rerr)
			continue
		}
		rel, rerr := filepath.Rel(filepath.Dir(clusterPluginDir), filepath.Join(pullDir, logplugin.PluginDirName))
		if rerr != nil {
			rel = filepath.Join("..", logplugin.PluginDirName)
		}
		// Best-effort: the checkout will also (re)create it from the repo.
		os.Symlink(rel, clusterPluginDir)
		repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModGit, config.LvlInfo,
			"[git] normalized legacy real plugin dir %s -> %s (pre-symlink upgrade self-heal)", clusterPluginDir, rel)
	}
}

// ensurePluginSymlinksAtStartup creates the shared plugin dir and migrates
// existing per-cluster real plugin dirs to symlinks. Called once at startup
// so that locally built plugins are available before the first pull sync.
func (repman *ReplicationManager) ensurePluginSymlinksAtStartup() {
	sharedDir := filepath.Join(repman.Conf.WorkingDir, logplugin.PluginDirName)
	fi, err := os.Lstat(sharedDir)
	if err != nil {
		if err := os.MkdirAll(sharedDir, 0755); err != nil {
			return
		}
	} else if fi.Mode()&os.ModeSymlink != 0 {
		// run.sh may have already created a symlink to build/plugins/
	} else if !fi.IsDir() {
		return
	}
	migrated := false
	for _, cluster := range repman.Clusters {
		clusterPluginDir := logplugin.PluginDir(cluster.WorkingDir)
		if repman.ensurePluginSymlink(clusterPluginDir, sharedDir) {
			migrated = true
		}
	}
	if migrated {
		for _, cluster := range repman.Clusters {
			cluster.ReloadLogPlugins()
		}
	}
}

// syncPluginDataFromPull copies global plugin data files from the pull repo
// root (pullDir/plugins/data/) into ShareDir/plugins/data/.  These files are
// instance-wide (not per-cluster) — e.g. the enterprise-security-issues.json
// pushed by the back office.  Only files that actually changed (MD5 comparison)
// are overwritten.
func (repman *ReplicationManager) syncPluginDataFromPull(pullDir string) {
	srcDir := filepath.Join(pullDir, "plugins", "data")
	if _, err := os.Stat(srcDir); os.IsNotExist(err) {
		return
	}
	dstDir := filepath.Join(repman.Conf.ShareDir, "plugins", "data")
	if err := os.MkdirAll(dstDir, 0755); err != nil {
		repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModPlugin, config.LvlErr,
			"[logplugin] cannot create plugin data dir %s: %v", dstDir, err)
		return
	}
	entries, err := os.ReadDir(srcDir)
	if err != nil {
		repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModPlugin, config.LvlWarn,
			"[logplugin] cannot read pull plugin data dir %s: %v", srcDir, err)
		return
	}
	changed := 0
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		src := filepath.Join(srcDir, e.Name())
		dst := filepath.Join(dstDir, e.Name())
		if gitPluginFilesEqual(src, dst) {
			continue
		}
		if err := gitPluginCopyFile(src, dst); err != nil {
			repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModPlugin, config.LvlWarn,
				"[logplugin] failed to copy plugin data file %s: %v", e.Name(), err)
			continue
		}
		changed++
	}
	if changed > 0 {
		repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModPlugin, config.LvlInfo,
			"Synced %d global plugin data file(s) from pull repo", changed)

		for _, cluster := range repman.Clusters {
			// Reload DocHelp database (safe to auto-refresh)
			if cluster.Configurator.DocHelp != nil {
				cluster.Configurator.DocHelp.Reload()
			}
			// Reload the MariaDB distribution (repos.json, else db_distributions.json; safe to auto-refresh)
			cluster.Configurator.ReloadDBDistribution()
			// Reload repos.json (docker image tags) into the per-cluster list.
			cluster.ReloadDockerRepos()
		}
		// Also refresh the server-level ServiceRepos -- what the GUI reads -- from the
		// same BO-pushed repos.json. ReloadDockerRepos only updates the per-cluster
		// DockerRepos (json:"-", not serialized), so without this the GUI version
		// dropdown stays frozen on the tag list captured at startup (issue #1702).
		repman.ReloadServiceRepos()

		// Compliance modules are NOT auto-reloaded — the enterprise-compliance
		// plugin detects the change and raises a state; the user must explicitly
		// accept the new compliance via the API before it takes effect.
	}
}

// gitPluginFilesEqual returns true when dst exists and has the same MD5 as src.
func gitPluginFilesEqual(src, dst string) bool {
	srcHash, err := gitPluginFileHash(src)
	if err != nil {
		return false
	}
	dstHash, err := gitPluginFileHash(dst)
	if err != nil {
		return false
	}
	return bytes.Equal(srcHash, dstHash)
}

// pullPluginRefusalKey identifies one signature check of a pulled plugin: the
// hashes of the binary, of its embedded .sig and of the public key. A refused
// binary is checked again when any of the three changes, e.g. a package upgraded
// in place without a restart. A missing .sig or key hashes as empty, so its
// later arrival changes the key too.
func pullPluginRefusalKey(binPath, sigPath, pubKeyPath string) (string, error) {
	binHash, err := gitPluginFileHash(binPath)
	if err != nil {
		return "", err
	}
	key := hex.EncodeToString(binHash)
	for _, path := range []string{sigPath, pubKeyPath} {
		h, _ := gitPluginFileHash(path)
		key += ":" + hex.EncodeToString(h)
	}
	return key, nil
}

func gitPluginFileHash(path string) ([]byte, error) {
	f, err := os.Open(path) // #nosec G304 — path is constructed from trusted dirs
	if err != nil {
		return nil, err
	}
	defer f.Close()
	h := md5.New()
	if _, err := io.Copy(h, f); err != nil {
		return nil, err
	}
	return h.Sum(nil), nil
}

// gitPluginCopyFile copies a single file from src to dst, replacing dst if it exists. It writes a
// temporary file in dst's folder and renames it over dst: a plugin binary that a running process
// executes cannot be rewritten in place (Linux refuses it, "text file busy"), so an in-place copy
// left every running plugin on its old build while a newer one was delivered; and no loader ever
// reads a half-written file. A process already running keeps the old file, the next start takes
// the new one.
func gitPluginCopyFile(src, dst string) error {
	in, err := os.Open(src) // #nosec G304 — src is constructed from a trusted pull dir
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.CreateTemp(filepath.Dir(dst), "."+filepath.Base(dst)+".tmp-*")
	if err != nil {
		return err
	}
	tmp := out.Name()
	defer os.Remove(tmp) // a no-op once renamed
	if _, err = io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	if err = out.Sync(); err != nil {
		out.Close()
		return err
	}
	if err = out.Close(); err != nil {
		return err
	}
	// the installed file's mode, so a plugin replaced is never one instant not executable; 0644
	// for a new file, as os.Create gave (callers make a new binary executable after the copy)
	mode := os.FileMode(0644)
	if st, serr := os.Stat(dst); serr == nil {
		mode = st.Mode().Perm()
	}
	if err = os.Chmod(tmp, mode); err != nil { // #nosec G302
		return err
	}
	return os.Rename(tmp, dst)
}

func (repman *ReplicationManager) ReadCloud18Config() {
	filePath := conf.WorkingDir + "/.pull/cloud18.toml"
	if _, err := os.Stat(filePath); os.IsNotExist(err) {
		return
	}
	if repman.ViperConfig == nil {
		return
	}
	repman.Conf.ReadCloud18Config(repman.ViperConfig, filePath)
}

func (repman *ReplicationManager) ComputeFileChecksum(filePath string) (hash.Hash, error) {
	file, err := os.Open(filePath)
	if err != nil {
		return nil, err
	}
	defer file.Close()

	hasher := md5.New()
	if _, err := io.Copy(hasher, file); err != nil {
		return nil, fmt.Errorf("error computing file hash: %v", err)
	}
	return hasher, nil
}

func (repman *ReplicationManager) CheckCloud18Config(filePath string) {
	// Define the file path for cloud18.toml

	currentChecksum, err := repman.ComputeFileChecksum(filePath)
	if err != nil {
		if !os.IsNotExist(err) {
			repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModConfigLoad, config.LvlErr, "Error checking file %s: %v", filePath, err)
		}
		return
	}

	// First-time initialization
	if repman.cloud18CheckSum == nil {
		repman.ReadCloud18Config()
		repman.cloud18CheckSum = currentChecksum
		repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModConfigLoad, config.LvlInfo, "Initialized cloud18.toml checksum")
	} else if !bytes.Equal(repman.cloud18CheckSum.Sum(nil), currentChecksum.Sum(nil)) {
		// File has changed, reload configuration
		repman.ReadCloud18Config()
		repman.cloud18CheckSum = currentChecksum
		repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModConfigLoad, config.LvlInfo, "cloud18.toml has been updated")
	}
}

func (repman *ReplicationManager) LoadPeerJson() error {
	filePath := filepath.Join(repman.Conf.WorkingDir, ".pull", "peer.json")

	fstat, err := os.Stat(filePath)
	if err != nil {
		if !os.IsNotExist(err) {
			repman.Logrus.Errorf("failed reading peer file: %v", err)
		}
		return err
	}

	modTime := fstat.ModTime()

	// Record every successful lookup of the remote peer catalog (surfaced in the peer
	// view), whether or not the content changed since last time.
	repman.LastPeerLookup = time.Now()

	if oldModTime, ok := repman.ModTimes["peer"]; ok && oldModTime.Equal(modTime) {
		repman.dispatchPeerHealthPoll()
		return nil // No changes in the file modification time
	}

	repman.ModTimes["peer"] = modTime

	content, err := os.ReadFile(filePath)
	if err != nil {
		if !os.IsNotExist(err) {
			repman.Logrus.Errorf("failed reading peer file: %v", err)
		}
		return err
	}

	// Calculate the checksum
	newHash := md5.New()
	newHash.Write(content)

	// Compare with the existing checksum
	if oldHash, ok := repman.CheckSumConfig["peer"]; ok && bytes.Equal(oldHash.Sum(nil), newHash.Sum(nil)) {
		repman.dispatchPeerHealthPoll()
		return nil // No changes in the file content
	}

	// Decode JSON
	// Entry by entry: one unreadable cluster entry is skipped, never the whole list.
	PeerList, skipped, err := peer.DecodePeerList(content)
	if err != nil {
		repman.Logrus.Errorf("failed to decode peer JSON: %v", err)
		return err
	}
	for _, s := range skipped {
		repman.Logrus.Warnf("peer JSON entry skipped: %s", s)
	}

	if len(PeerList) > 0 {
		// A file with a skipped entry removes nothing: the clusters known from the
		// previous file stay until a fully readable one arrives (#1948 review).
		repman.PeerManager.BatchUpdateClusters(PeerList, len(skipped) == 0)
	}

	// peer.json content changed: refresh health immediately, but through the
	// server-driven, session-scoped dispatch (same call the two unchanged
	// branches above make). This keeps instant-on-pull refresh while ensuring
	// only PeerUserClusters for connected users are polled — never the for-sale
	// catalog. See doc/implementation/peer/MARKETPLACE.md §6.
	repman.dispatchPeerHealthPoll()

	// Update state
	repman.CheckSumConfig["peer"] = newHash

	return nil

}

// pullJSONMaxBytes bounds a JSON file the back-office pushes into .pull (partners, the
// marketplace catalogue): kilobytes in practice, never read whole beyond this (F2).
const pullJSONMaxBytes = 8 << 20

// readPullJSON reads .pull/<name> when it changed since its last read: by modification time,
// then by content checksum, both kept under key. It answers nil content when nothing changed;
// the caller stores the returned checksum in CheckSumConfig[key] once it accepts the content.
// The modification time is recorded before, so a version that is refused (too large, does not
// decode) is logged once and read again only when the back-office pushes another one. An absent
// file answers an error for which os.IsNotExist holds.
func (repman *ReplicationManager) readPullJSON(name, key string) ([]byte, hash.Hash, error) {
	return repman.readPullJSONMax(name, key, pullJSONMaxBytes)
}

// readPullJSONMax is readPullJSON for a file with its own bound, maxBytes (news.json: 2 MB).
func (repman *ReplicationManager) readPullJSONMax(name, key string, maxBytes int64) ([]byte, hash.Hash, error) {
	filePath := filepath.Join(repman.Conf.WorkingDir, ".pull", name)
	fstat, err := os.Stat(filePath)
	if err != nil {
		return nil, nil, err
	}
	modTime := fstat.ModTime()
	if oldModTime, ok := repman.ModTimes[key]; ok && oldModTime.Equal(modTime) {
		return nil, nil, nil // No changes in the file modification time
	}
	repman.ModTimes[key] = modTime
	if fstat.Size() > maxBytes {
		return nil, nil, fmt.Errorf("%s is %d bytes, more than %d", name, fstat.Size(), maxBytes)
	}
	content, err := os.ReadFile(filePath)
	if err != nil {
		return nil, nil, err
	}
	newHash := md5.New()
	newHash.Write(content)
	if oldHash, ok := repman.CheckSumConfig[key]; ok && bytes.Equal(oldHash.Sum(nil), newHash.Sum(nil)) {
		return nil, nil, nil // No changes in the file content
	}
	return content, newHash, nil
}

func (repman *ReplicationManager) LoadPartnersJson() error {
	content, newHash, err := repman.readPullJSON("partners.json", "partners")
	if err != nil {
		repman.Partners = make([]config.Partner, 0)
		if !os.IsNotExist(err) {
			repman.Logrus.Errorf("failed reading partners file: %v", err)
		}
		return err
	}
	if content == nil {
		return nil
	}

	// Decode JSON
	var PartnerList []config.Partner
	if err := json.Unmarshal(content, &PartnerList); err != nil {
		repman.Logrus.Errorf("failed to decode partners JSON: %v", err)
		return err
	}

	// Update state
	repman.Partners = PartnerList
	repman.CheckSumConfig["partners"] = newHash
	repman.SetCloudPartner()
	return nil

}

// LoadMarketplaceCatalogue reads the marketplace catalogue the back-office pushes to every
// instance, next to partners.json: the partners' S3 storages (.pull/marketplace-s3.json) and
// archive offers (.pull/marketplace-archive.json). Each file is read again when it changes; an
// absent file is an empty list (a back-office that does not push it yet), a file that does not
// decode keeps the list read before.
func (repman *ReplicationManager) LoadMarketplaceCatalogue() {
	cur := repman.MarketplaceCatalogue()
	next := cur
	changed := false
	var s3 []config.MarketplaceS3
	if read, gone := repman.loadPullList("marketplace-s3.json", "marketplace-s3", &s3); read {
		next.S3, changed = s3, true
	} else if gone && cur.S3 != nil {
		next.S3, changed = nil, true
	}
	var archives []config.MarketplaceArchiveOffer
	if read, gone := repman.loadPullList("marketplace-archive.json", "marketplace-archive", &archives); read {
		next.Archives, changed = archives, true
	} else if gone && cur.Archives != nil {
		next.Archives, changed = nil, true
	}
	var vaults []config.MarketplaceVaultOffer
	vaultsRead := false
	if read, gone := repman.loadPullList("marketplace-vault.json", "marketplace-vault", &vaults); read {
		next.Vaults, changed, vaultsRead = vaults, true, true
	} else if gone && cur.Vaults != nil {
		next.Vaults, changed = nil, true
	}
	if changed {
		repman.marketplaceCatalogue.Store(&next)
	}
	if vaultsRead {
		// the vault offers become entries of the registered clusters, on when alone (#2227)
		for _, cl := range repman.Clusters {
			if cl != nil {
				cl.EnsureMarketplaceVaults(next.Vaults)
			}
		}
	}
	if repman.resourceManager != nil { // billing prices an archive at its offer's BAU price
		repman.resourceManager.SetMarketplaceCatalogue(next)
	}
}

// loadPullList decodes a new version of .pull/<name> into list: read when it did, gone when the
// file is absent (its change detection is reset, so a file pushed again is read).
func (repman *ReplicationManager) loadPullList(name, key string, list any) (read bool, gone bool) {
	content, newHash, err := repman.readPullJSON(name, key)
	if os.IsNotExist(err) {
		delete(repman.ModTimes, key)
		delete(repman.CheckSumConfig, key)
		return false, true
	}
	if err != nil {
		repman.Logrus.Errorf("failed reading %s: %v", name, err)
		return false, false
	}
	if content == nil {
		return false, false
	}
	if err := json.Unmarshal(content, list); err != nil {
		repman.Logrus.Errorf("failed to decode %s: %v", name, err)
		return false, false
	}
	repman.CheckSumConfig[key] = newHash
	return true, false
}

// marketplaceCatalogueRef holds the catalogue last read: the MCP reads it while a pull replaces it.
type marketplaceCatalogueRef = atomic.Pointer[config.MarketplaceCatalogue]

// MarketplaceCatalogue is the catalogue last read (LoadMarketplaceCatalogue). Its lists are
// replaced whole at each read, never changed in place, so a caller may keep them.
func (repman *ReplicationManager) MarketplaceCatalogue() config.MarketplaceCatalogue {
	if c := repman.marketplaceCatalogue.Load(); c != nil {
		return *c
	}
	return config.MarketplaceCatalogue{}
}

// AddPullToGitignore ensures ".pull/" is in .gitignore.
func (repman *ReplicationManager) AddPullToGitignore() {
	gitignoreFile := repman.Conf.WorkingDir + "/.gitignore"
	lineToAdd := ".pull/"

	// Check if .gitignore exists
	if _, err := os.Stat(gitignoreFile); os.IsNotExist(err) {
		// If .gitignore doesn't exist, create it and write the line
		err := os.WriteFile(gitignoreFile, []byte(lineToAdd+"\n"), 0644)
		if err != nil {
			fmt.Println("Error creating .gitignore:", err)
		}
		return
	}

	// Open .gitignore for reading and appending
	file, err := os.OpenFile(gitignoreFile, os.O_RDWR|os.O_APPEND, 0644)
	if err != nil {
		fmt.Println("Error opening .gitignore:", err)
		return
	}
	defer file.Close()

	// Check if the line already exists
	scanner := bufio.NewScanner(file)
	lineExists := false
	for scanner.Scan() {
		if strings.TrimSpace(scanner.Text()) == lineToAdd {
			lineExists = true
			break
		}
	}

	if scanner.Err() != nil {
		fmt.Println("Error reading .gitignore:", scanner.Err())
		return
	}

	// Append the line if it doesn't already exist
	if !lineExists {
		_, err := file.WriteString(lineToAdd + "\n")
		if err != nil {
			fmt.Println("Error appending to .gitignore:", err)
		}
	}
}

// Ensures ".tmp/" is in .gitignore.
func (repman *ReplicationManager) AddTempDirToGitignore() {
	gitignoreFile := repman.Conf.WorkingDir + "/.gitignore"
	lineToAdd := ".tmp/"

	// Check if .gitignore exists
	if _, err := os.Stat(gitignoreFile); os.IsNotExist(err) {
		// If .gitignore doesn't exist, create it and write the line
		err := os.WriteFile(gitignoreFile, []byte(lineToAdd+"\n"), 0644)
		if err != nil {
			fmt.Println("Error creating .gitignore:", err)
		}
		return
	}

	// Open .gitignore for reading and appending
	file, err := os.OpenFile(gitignoreFile, os.O_RDWR|os.O_APPEND, 0644)
	if err != nil {
		fmt.Println("Error opening .gitignore:", err)
		return
	}
	defer file.Close()

	// Check if the line already exists
	scanner := bufio.NewScanner(file)
	lineExists := false
	for scanner.Scan() {
		if strings.TrimSpace(scanner.Text()) == lineToAdd {
			lineExists = true
			break
		}
	}

	if scanner.Err() != nil {
		fmt.Println("Error reading .gitignore:", scanner.Err())
		return
	}

	// Append the line if it doesn't already exist
	if !lineExists {
		_, err := file.WriteString(lineToAdd + "\n")
		if err != nil {
			fmt.Println("Error appending to .gitignore:", err)
		}
	}
}

// AddDictTablesToGitignore ensures "dicttables.json" and "eventschema.json"
// are in .gitignore so table size changes and schema scans do not generate
// git diffs.
func (repman *ReplicationManager) AddDictTablesToGitignore() {
	addLineToGitignore(repman.Conf.WorkingDir+"/.gitignore", "dicttables.json")
	addLineToGitignore(repman.Conf.WorkingDir+"/.gitignore", "eventschema.json")
}

// addLineToGitignore ensures a given line is present in the .gitignore file
// at gitignoreFile, creating the file if it does not exist.
func addLineToGitignore(gitignoreFile, lineToAdd string) {
	if _, err := os.Stat(gitignoreFile); os.IsNotExist(err) {
		os.WriteFile(gitignoreFile, []byte(lineToAdd+"\n"), 0644)
		return
	}
	file, err := os.OpenFile(gitignoreFile, os.O_RDWR|os.O_APPEND, 0644)
	if err != nil {
		return
	}
	defer file.Close()
	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		if strings.TrimSpace(scanner.Text()) == lineToAdd {
			return
		}
	}
	file.WriteString(lineToAdd + "\n")
}

// AddPluginDirToGitignore ensures "<clusterName>/plugins/" patterns are in
// .gitignore so that subscription-delivered plugin binaries are never
// accidentally committed back to the config repository.
func (repman *ReplicationManager) AddPluginDirToGitignore() {
	gitignoreFile := repman.Conf.WorkingDir + "/.gitignore"
	// Ignore all plugins/ subdirs regardless of cluster name.
	addLineToGitignore(gitignoreFile, "*/plugins/")
}

func (repman *ReplicationManager) MoveConfigsToTmpDir(path string) error {
	// Create the .tmp directory
	tmpDir := filepath.Join(path, ".tmp")
	err := os.MkdirAll(tmpDir, 0755)
	if err != nil {
		repman.Logrus.Errorf("Error creating .tmp directory: %s", err)
		return err
	}

	err = filepath.Walk(path, func(filePath string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}

		// Skip the .tmp directory itself
		if info.IsDir() && filePath == tmpDir {
			return filepath.SkipDir
		}

		// Process only .toml and .json files
		if !info.IsDir() && (strings.HasSuffix(info.Name(), ".toml") || strings.HasSuffix(info.Name(), ".json")) {
			// Calculate relative path and target path in .tmp
			relPath, err := filepath.Rel(path, filePath)
			if err != nil {
				repman.Logrus.Errorf("Error calculating relative path for %s: %s", filePath, err)
				return err
			}
			newPath := filepath.Join(tmpDir, relPath)

			// Create directories in .tmp as needed
			err = os.MkdirAll(filepath.Dir(newPath), 0755)
			if err != nil {
				repman.Logrus.Errorf("Error creating directories for %s: %s", newPath, err)
				return err
			}

			// Move the file
			err = os.Rename(filePath, newPath)
			if err != nil {
				repman.Logrus.Errorf("Error moving file %s to %s: %s", filePath, newPath, err)
				return err
			}
		}
		return nil
	})

	if err != nil {
		repman.Logrus.Errorf("Error moving files to .tmp directory: %s", err)
		return err
	}

	return nil
}

func (repman *ReplicationManager) RestoreConfigsFromTmpDir(path string) error {
	// Define the .tmp directory
	tmpDir := filepath.Join(path, ".tmp")

	// Check if the .tmp directory exists
	if _, err := os.Stat(tmpDir); os.IsNotExist(err) {
		log.Printf(".tmp directory does not exist in %s\n", path)
		return nil
	}

	err := filepath.Walk(tmpDir, func(filePath string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}

		// Only process files
		if !info.IsDir() {
			// Calculate the original path of the file
			relPath, err := filepath.Rel(tmpDir, filePath)
			if err != nil {
				log.Printf("Error calculating relative path for %s: %s\n", filePath, err)
				return err
			}

			originalPath := filepath.Join(path, relPath)

			// Ensure the parent directory exists
			err = os.MkdirAll(filepath.Dir(originalPath), 0755)
			if err != nil {
				log.Printf("Error creating directories for %s: %s\n", originalPath, err)
				return err
			}

			// Move the file back to its original location
			err = os.Rename(filePath, originalPath)
			if err != nil {
				log.Printf("Error moving file %s back to %s: %s\n", filePath, originalPath, err)
				return err
			}
		}

		return nil
	})

	if err != nil {
		log.Printf("Error restoring files from .tmp directory: %s\n", err)
		return err
	}

	// Remove the .tmp directory after restoration
	err = os.RemoveAll(tmpDir)
	if err != nil {
		log.Printf("Error removing .tmp directory: %s\n", err)
		return err
	}

	log.Println("Restoration completed successfully.")
	return nil
}

// DEAD CODE — only caller is the dead repman.PushAllConfigsToGit above.
// Superseded by ConfigManager.PushConfigToGit (config/manager/manager.go), the
// only live push path (with the shouldStageAgents throttle). This copy stages
// agents.json unthrottled; kept for reference only, safe to delete.
func (repman *ReplicationManager) PushConfigToGit() error {
	url := repman.Conf.GitUrl
	tok := repman.Conf.GetDecryptedValue("git-acces-token")
	user := repman.Conf.GitUsername
	path := repman.Conf.WorkingDir
	clusterList := repman.ClusterList

	// Log basic information
	repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModGit, config.LvlDbg,
		"Push to git: user=%s, dir=%s, clusters=%v", user, path, clusterList)

	auth := &git_https.BasicAuth{
		Username: user, // Can be any non-empty string
		Password: tok,
	}

	var r *git.Repository
	start := time.Now()

	// Check if .git directory exists
	if _, err := os.Stat(filepath.Join(path, ".git")); os.IsNotExist(err) {
		cloneopt := &git.CloneOptions{
			URL:               url,
			RecurseSubmodules: git.DefaultSubmoduleRecursionDepth,
			Auth:              auth,
			Depth:             1, // Shallow clone
		}

		if !repman.Conf.ConfRestoreOnStart {
			cloneopt.NoCheckout = true
		}

		// Perform shallow clone for better performance
		r, err = git.PlainClone(path, false, cloneopt)

		repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModGit, config.LvlDbg,
			"Clone took: %s", time.Since(start))

		// Handle repository not found
		if err != nil {
			if err == transport.ErrRepositoryNotFound {
				repman.Conf.CreateGitlabProjects()
				r, err = git.PlainClone(path, false, &git.CloneOptions{
					URL:               url,
					RecurseSubmodules: git.DefaultSubmoduleRecursionDepth,
					Auth:              auth,
					Depth:             1,
				})
			}
			if err != nil {
				repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModGit, config.LvlErr,
					"Git error: cannot clone %s: %s", url, err)
				return err
			}
		}
	} else {
		// Open existing repository
		r, err = git.PlainOpen(path)
		if err != nil {
			repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModGit, config.LvlErr,
				"Git error: cannot open repo: %s", err)
			return err
		}
	}

	// Open the worktree
	w, err := r.Worktree()
	if err != nil {
		repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModGit, config.LvlErr,
			"Git error: cannot get worktree: %s", err)
		return err
	}

	var changedFiles []string

	// Add specific files without using AddGlob
	for _, name := range clusterList {
		dirPath := filepath.Join(path, name)
		files, err := os.ReadDir(dirPath)
		if err != nil {
			repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModGit, config.LvlErr,
				"Error reading directory %s: %s", dirPath, err)
			continue
		}

		// Add .toml files
		for _, file := range files {
			if filepath.Ext(file.Name()) == ".toml" {
				filePath := filepath.Join(name, file.Name())
				if _, err := w.Add(filePath); err == nil {
					changedFiles = append(changedFiles, filePath)
				} else {
					repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModGit, config.LvlErr,
						"Git error: cannot add %s: %s", filePath, err)
				}
			}
		}

		// Add agents.json and queryrules.json if they exist
		for _, jsonFile := range []string{"agents.json", "queryrules.json"} {
			jsonPath := filepath.Join(name, jsonFile)
			if _, err := os.Stat(filepath.Join(path, jsonPath)); !os.IsNotExist(err) {
				if _, err := w.Add(jsonPath); err == nil {
					changedFiles = append(changedFiles, jsonPath)
				} else {
					repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModGit, config.LvlErr,
						"Git error: cannot add %s: %s", jsonPath, err)
				}
			}
		}
	}

	// Add default.toml if it exists
	defaultToml := "default.toml"
	if _, err := os.Stat(filepath.Join(path, defaultToml)); !os.IsNotExist(err) {
		if _, err := w.Add(defaultToml); err == nil {
			changedFiles = append(changedFiles, defaultToml)
		} else {
			repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModGit, config.LvlErr,
				"Git error: cannot add %s: %s", defaultToml, err)
		}
	}

	// Add the server secrets' versioned file (encrypted, F9): the standby merges it (rule 11)
	if _, err := os.Stat(filepath.Join(path, "secret_store.json")); err == nil {
		if _, err := w.Add("secret_store.json"); err == nil {
			changedFiles = append(changedFiles, "secret_store.json")
		} else {
			repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModGit, config.LvlErr,
				"Git error: cannot add %s: %s", "secret_store.json", err)
		}
	}

	// Add this instance's config event log: peers replicate config changes
	// by replaying it (doc/implementation/config/CONFIG_EVENT_LOG.md) — an
	// unstaged log means events never leave this node.
	if entries, err := os.ReadDir(path); err == nil {
		for _, e := range entries {
			if e.IsDir() || !strings.HasPrefix(e.Name(), "event-changed.") || !strings.HasSuffix(e.Name(), ".log") {
				continue
			}
			if _, err := w.Add(e.Name()); err == nil {
				changedFiles = append(changedFiles, e.Name())
			} else {
				repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModGit, config.LvlErr,
					"Git error: cannot add %s: %s", e.Name(), err)
			}
		}
	}

	// Skip commit if no files were changed
	if len(changedFiles) == 0 {
		repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModGit, config.LvlDbg,
			"No changes detected, skipping commit.")
		return nil
	}

	repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModGit, config.LvlDbg,
		"Files changed: %v", changedFiles)

	// Commit the changes
	commitStart := time.Now()
	_, err = w.Commit("Update configuration", &git.CommitOptions{
		Author: &git_obj.Signature{
			Name: "Replication Manager",
			When: time.Now(),
		},
	})
	repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModGit, config.LvlDbg,
		"Commit took: %s", time.Since(commitStart))

	if err != nil {
		repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModGit, config.LvlErr,
			"Git error: cannot commit: %s", err)
		return err
	}

	// Push changes
	pushStart := time.Now()
	err = r.Push(&git.PushOptions{Auth: auth})
	repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModGit, config.LvlDbg,
		"Push took: %s", time.Since(pushStart))

	if err != nil {
		repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModGit, config.LvlErr,
			"Git error: cannot push: %s", err)
	}
	// NOTE: do NOT stamp LastConfigGitPush here — this function is dead in the live loop
	// (see the "do not wire back in" note above). The real push runs in the ConfigManager
	// worker, which stamps it via SetSyncStampHook. Stamping here only produced a value on
	// a path that never runs, so the indicator showed "—" despite pushes succeeding.

	return err
}

func (repman *ReplicationManager) CountAllCommits() (int, error) {
	mainPath := repman.Conf.WorkingDir

	// Open the repository
	r, err := git.PlainOpen(mainPath)
	if err != nil {
		return 0, fmt.Errorf("failed to open repository at %s: %w", mainPath, err)
	}

	r.Fetch(&git.FetchOptions{Force: true, Auth: &git_https.BasicAuth{Username: repman.Conf.GitUsername, Password: repman.Conf.GetDecryptedValue("git-acces-token")}})

	commitIter, err := r.Log(&git.LogOptions{All: true})
	if err != nil {
		return 0, fmt.Errorf("failed to get commit iterator: %w", err)
	}

	commitCount := 0
	// Count commits for this branch/tag
	_ = commitIter.ForEach(func(c *git_obj.Commit) error {
		commitCount++
		return nil
	})

	return commitCount, nil
}

func (repman *ReplicationManager) ShallowClone() error {
	url := repman.Conf.GitUrl
	tok := repman.Conf.GetDecryptedValue("git-acces-token")
	user := repman.Conf.GitUsername
	path := repman.Conf.WorkingDir

	auth := &git_https.BasicAuth{
		Username: user, // Can be any non-empty string
		Password: tok,
	}

	// Perform shallow clone for better performance
	_, err := git.PlainClone(path, false, &git.CloneOptions{
		URL:               url,
		RecurseSubmodules: git.DefaultSubmoduleRecursionDepth,
		Auth:              auth,
		Depth:             1, // Shallow clone
		NoCheckout:        true,
	})

	return err
}

// PushUnitsLogToGit commits and pushes the closed month's Units.log to the git sync
// repository, once, at the month rollover (the periodic sync never stages it: the file
// is rewritten every minute and *.log is ignored; an explicit Add bypasses the ignore
// like the event-changed logs above), with its usage_<MM>.log copy. No git configured:
// nothing to do.
func (repman *ReplicationManager) PushUnitsLogToGit(ctx context.Context, path, month string) error {
	if repman.Conf.GitUrl == "" {
		return nil // no git sync configured: the month stays local in its usage_<MM>.log
	}
	dir := repman.Conf.WorkingDir
	if _, err := os.Stat(filepath.Join(dir, ".git")); err != nil {
		return fmt.Errorf("no git repository in %s", dir)
	}
	r, err := git.PlainOpen(dir)
	if err != nil {
		return err
	}
	w, err := r.Worktree()
	if err != nil {
		return err
	}
	rel, err := filepath.Rel(dir, path)
	if err != nil {
		return err
	}
	if _, err := w.Add(rel); err != nil {
		return fmt.Errorf("cannot add %s: %w", rel, err)
	}
	if usage, uerr := cluster.UsageLogName(month); uerr == nil {
		if _, err := w.Add(usage); err != nil {
			return fmt.Errorf("cannot add %s: %w", usage, err)
		}
	}
	_, err = w.Commit("Units statement "+month+" final", &git.CommitOptions{
		Author: &git_obj.Signature{Name: "Replication Manager", When: time.Now()},
	})
	if err != nil && err != git.ErrEmptyCommit {
		return fmt.Errorf("cannot commit %s: %w", rel, err)
	}
	head, err := r.Head()
	if err != nil {
		return err
	}
	auth := &git_https.BasicAuth{Username: repman.Conf.GitUsername, Password: repman.Conf.GetDecryptedValue("git-acces-token")}
	err = r.PushContext(ctx, &git.PushOptions{
		RemoteName: "origin", Auth: auth,
		RefSpecs: []gitconfig.RefSpec{gitconfig.RefSpec(head.Name().String() + ":" + head.Name().String())},
	})
	if err != nil && err != git.NoErrAlreadyUpToDate {
		return fmt.Errorf("cannot push %s: %w", rel, err)
	}
	repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModGit, config.LvlInfo, "%s of %s pushed to git", rel, month)
	return nil
}

// keepGitAccessToken makes the instance's GitLab token survive a restart (#2153). SaveDynamic
// drops the immutable keys from default.toml and writes the dynamic secrets there encrypted, so
// the token is held as a dynamic secret. An immutable mark left by an older version, which made
// every start mint a new token, is removed here.
//
// A personal or OAuth token only: an instance registered with project tokens refuses it
// (config.PersonalGitTokenRefused), its tokens are written by keepCloud18GitTokens alone.
func (repman *ReplicationManager) keepGitAccessToken(conf *config.Config, token string) {
	if conf.PersonalGitTokenRefused() != nil {
		return
	}
	inForce := conf == repman.Conf && repman.gitTokensInForce(token, "")
	conf.GitAccesToken = token
	conf.DeleteImmuableFlag("git-acces-token")
	conf.SetDynamicFlag("git-acces-token", conf.EncryptSecretValue(token))
	// a new personal token (renewed, or minted by the password path) is a new version: written
	// beside the store only, the older version the chain reads first came back at the next
	// rebuild of the secrets (a restart), a token GitLab had already revoked
	if conf == repman.Conf && !inForce {
		repman.writeGitTokensToChain(token, "")
	}
}
