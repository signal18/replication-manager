// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package server

import (
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing/object"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/config/credstore"
	"github.com/signal18/replication-manager/utils/githelper"
)

// The git tokens of an instance registered through Cloud18 (#2159) have one owner
// (CLOUD18_REGISTRATION.md "One owner of the git tokens"): keepCloud18GitTokens. It writes
// git-acces-token and git-pull-access-token through the server's credential chain, so the version
// store, which the chain reads first, holds them as its newest versions: no later rebuild of the
// secrets (a start, a change of another server secret, the adoption of a cluster's file) can give
// an older token back. A token GitLab refuses is recovered from the copies the instance holds
// (healCloud18GitTokens) before the operator is asked to register again (GWARN022).

// gitTokenKeys are the keys owned by keepCloud18GitTokens.
var gitTokenKeys = map[string]bool{"git-acces-token": true, "git-pull-access-token": true}

// cloud18GitHealHistory bounds the commits of the config repository read for older copies of the
// tokens (F4).
const cloud18GitHealHistory = 2000

// cloud18GitHealedShown: how long the INFO state of a recovery (GINF006) stays.
const cloud18GitHealedShown = 24 * time.Hour

// keepCloud18GitTokens is the one writer of an instance's Cloud18 project tokens (registration,
// reconnect, renewal, recovery): in conf, through the server's credential chain when conf is the
// running config (at start conf is the config being built: the chain does not read it yet), then
// the registration given to every cluster.
func (repman *ReplicationManager) keepCloud18GitTokens(conf *config.Config, main, pull, expires string) {
	inForce := conf == repman.Conf && repman.gitTokensInForce(main, pull)
	conf.SetCloud18GitTokens(main, pull, expires)
	if conf == repman.Conf && !inForce {
		changes := []credstore.Change{{Key: "git-acces-token", Value: main}}
		if pull != "" {
			changes = append(changes, credstore.Change{Key: "git-pull-access-token", Value: pull})
		}
		repman.serverSecrets.setMu.Lock()
		err := repman.CredentialChain().SetAll(changes...)
		if err == nil {
			repman.applyServerSecrets()
			err = repman.writeServerSecretFile()
		}
		repman.serverSecrets.setMu.Unlock()
		if err != nil {
			// in force in memory and in the dynamic config (saved), not in the versions
			repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModGit, config.LvlErr, "Cloud18 git tokens not written to the credential stores: %s", err)
		}
	}
	repman.shareCloud18Registration(conf)
}

// gitTokensInForce: main and pull are already the current values of the running config and of
// the server's chain (no new version for an unchanged token).
func (repman *ReplicationManager) gitTokensInForce(main, pull string) bool {
	conf := repman.Conf
	if conf.GetDecryptedValue("git-acces-token") != main || (pull != "" && conf.GetDecryptedValue("git-pull-access-token") != pull) {
		return false
	}
	chain := repman.CredentialChain()
	for key, want := range map[string]string{"git-acces-token": main, "git-pull-access-token": pull} {
		if want == "" {
			continue
		}
		raw, ok := chain.Raw(key)
		if !ok || conf.DecryptSecretValue(key, raw) != want {
			return false
		}
	}
	return true
}

// shareCloud18Registration gives every cluster the server's registration: the git tokens and the
// settings a cluster reads (Cloud18, the account, the URI, the projects, the plan). Called by every
// path that changes it: register, reconnect, renewal, recovery, unregister. The registration checks
// of a cluster read the server's rule (ServerGlobals.Cloud18Registered) anyway.
func (repman *ReplicationManager) shareCloud18Registration(conf *config.Config) {
	for _, cl := range repman.clustersSnapshot() {
		for key := range gitTokenKeys {
			cl.Conf.Secrets.Set(key, conf.Secrets.Get(key))
		}
		cl.Conf.GitAccesToken, cl.Conf.GitPullAccesToken = conf.GitAccesToken, conf.GitPullAccesToken
		cl.Conf.Cloud18, cl.Conf.Cloud18Unregister = conf.Cloud18, conf.Cloud18Unregister
		cl.Conf.Cloud18GitUser = conf.Cloud18GitUser
		cl.Conf.Cloud18Domain, cl.Conf.Cloud18SubDomain, cl.Conf.Cloud18SubDomainZone = conf.Cloud18Domain, conf.Cloud18SubDomain, conf.Cloud18SubDomainZone
		cl.Conf.Cloud18GitProjectID, cl.Conf.Cloud18GitPullProjectID = conf.Cloud18GitProjectID, conf.Cloud18GitPullProjectID
		cl.Conf.Cloud18GitTokenExpires = conf.Cloud18GitTokenExpires
		cl.Conf.Cloud18SubscriptionPlan = conf.Cloud18SubscriptionPlan
	}
}

// cloud18Registered is the server's registration rule (config.Cloud18RegistrationActive on the
// running config): GINF004 and every cluster's checks.
func (repman *ReplicationManager) cloud18Registered() bool {
	return repman.Conf.Cloud18RegistrationActive()
}

var encryptedGitTokenRe = map[string]*regexp.Regexp{
	"git-acces-token":       regexp.MustCompile(`(?m)^\s*git-acces-token\s*=\s*"(hash_[0-9a-fA-F]{34,})"`),
	"git-pull-access-token": regexp.MustCompile(`(?m)^\s*git-pull-access-token\s*=\s*"(hash_[0-9a-fA-F]{34,})"`),
}

// cloud18GitTokenCandidates are the values of key the instance holds, the current one first,
// each once: its previous value, the server's versions (newest first), the clusters' copies, the
// recover dir's default.toml, then default.toml in the config repository's history (bounded).
func (repman *ReplicationManager) cloud18GitTokenCandidates(conf *config.Config, key string) []string {
	var out []string
	seen := map[string]bool{}
	add := func(v string) {
		if v != "" && !seen[v] && !strings.HasPrefix(v, "hash_") {
			seen[v] = true
			out = append(out, v)
		}
	}
	addEncrypted := func(raw string) {
		if raw != "" {
			add(conf.DecryptSecretValue(key, raw))
		}
	}
	s := conf.Secrets.Get(key)
	add(s.Value)
	add(s.OldValue)
	if conf == repman.Conf && conf.IsMonitoringSecretVersioningEnabled() {
		vs := repman.serverVersionStore().Versions(key)
		for i := len(vs) - 1; i >= 0; i-- {
			addEncrypted(vs[i].HashValue)
		}
	}
	for _, cl := range repman.clustersSnapshot() {
		c := cl.Conf.Secrets.Get(key)
		add(c.Value)
		add(c.OldValue)
	}
	re := encryptedGitTokenRe[key]
	if conf.ConfDirBackup != "" {
		if b, err := os.ReadFile(filepath.Join(conf.ConfDirBackup, "default.toml")); err == nil {
			for _, m := range re.FindAllStringSubmatch(string(b), -1) {
				addEncrypted(m[1])
			}
		}
	}
	for _, raw := range gitFileHistory(conf.WorkingDir, "default.toml", cloud18GitHealHistory) {
		for _, m := range re.FindAllStringSubmatch(raw, -1) {
			addEncrypted(m[1])
		}
	}
	return out
}

// gitFileHistory is the distinct contents of file in the last max commits of the git repository
// dir, newest first (bounded: max commits read, F4); nothing when dir is not a repository.
func gitFileHistory(dir, file string, max int) []string {
	r, err := git.PlainOpen(dir)
	if err != nil {
		return nil
	}
	head, err := r.Head()
	if err != nil {
		return nil
	}
	iter, err := r.Log(&git.LogOptions{From: head.Hash()})
	if err != nil {
		return nil
	}
	defer iter.Close()
	var out []string
	seen := map[string]bool{}
	read := 0
	errStop := errors.New("stop")
	iter.ForEach(func(c *object.Commit) error {
		if read++; read > max {
			return errStop
		}
		f, err := c.File(file)
		if err != nil || seen[f.Hash.String()] {
			return nil
		}
		seen[f.Hash.String()] = true
		if content, err := f.Contents(); err == nil {
			out = append(out, content)
		}
		return nil
	})
	return out
}

// errCloud18GitHealUnchecked: GitLab did not answer the checks (network, 5xx): nothing is known
// about the held tokens, the request to register again is not raised for it.
var errCloud18GitHealUnchecked = errors.New("GitLab did not answer the checks of the held tokens")

// firstWorkingToken is the first candidate GitLab accepts on projectID.
func firstWorkingToken(candidates []string, projectID int) (string, error) {
	var unchecked error
	for _, t := range candidates {
		ok, err := githelper.GitLabProjectTokenWorks(t, projectID)
		if ok {
			return t, nil
		}
		if err != nil {
			unchecked = err
		}
	}
	if unchecked != nil {
		return "", errCloud18GitHealUnchecked
	}
	return "", nil
}

// healCloud18GitTokens recovers the project tokens GitLab refused: every value the instance
// holds is checked against its project, the first one GitLab accepts is kept (only a token
// accepted by GitLab replaces the current one) and renewed at once. True when both tokens work
// again. GWARN026 is open while it runs, GINF006 for a day after a recovery; GWARN022 stays only
// when no held token works.
func (repman *ReplicationManager) healCloud18GitTokens(conf *config.Config) bool {
	if !conf.Cloud18GitProjects() {
		return false
	}
	repman.cloud18GitHealing.Store(true)
	defer repman.cloud18GitHealing.Store(false)
	main, err := firstWorkingToken(repman.cloud18GitTokenCandidates(conf, "git-acces-token"), conf.Cloud18GitProjectID)
	if err != nil || main == "" {
		repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModGit, config.LvlErr, "Cloud18 git token of the config repository not recovered: no token this instance holds is accepted by GitLab (%v)", err)
		return false
	}
	pull := conf.GetDecryptedValue("git-pull-access-token")
	if conf.Cloud18GitPullProjectID > 0 {
		pull, err = firstWorkingToken(repman.cloud18GitTokenCandidates(conf, "git-pull-access-token"), conf.Cloud18GitPullProjectID)
		if err != nil || pull == "" {
			repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModGit, config.LvlErr, "Cloud18 git token of the pull repository not recovered (%v)", err)
			// the main one is kept: it works
			repman.keepCloud18GitTokens(conf, main, conf.GetDecryptedValue("git-pull-access-token"), conf.Cloud18GitTokenExpires)
			return false
		}
	}
	repman.keepCloud18GitTokens(conf, main, pull, conf.Cloud18GitTokenExpires)
	conf.ClearCloud18GitTokenLost()
	repman.cloud18GitHealedAt.Store(time.Now().Unix())
	repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModGit, config.LvlWarn, "Cloud18 git tokens recovered from a copy this instance held; renewed now")
	// renewed at once: the recovered token may be close to its end, and a fresh one has a year
	if err := conf.RotateCloud18GitTokens(time.Now()); err != nil {
		repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModGit, config.LvlWarn, "Cloud18 git tokens recovered but not renewed yet: %s", err)
		repman.keepCloud18GitTokens(conf, conf.GetDecryptedValue("git-acces-token"), conf.GetDecryptedValue("git-pull-access-token"), conf.Cloud18GitTokenExpires)
		return !errors.Is(err, config.ErrCloud18GitTokenLost)
	}
	repman.keepCloud18GitTokens(conf, conf.GetDecryptedValue("git-acces-token"), conf.GetDecryptedValue("git-pull-access-token"), conf.Cloud18GitTokenExpires)
	return true
}

// cloud18GitHealedRecently: a recovery of the git tokens ran within cloud18GitHealedShown (GINF006).
func (repman *ReplicationManager) cloud18GitHealedRecently() bool {
	at := repman.cloud18GitHealedAt.Load()
	return at > 0 && time.Since(time.Unix(at, 0)) < cloud18GitHealedShown
}
