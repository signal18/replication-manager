// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package server

import (
	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/config/credstore"
)

// The git tokens of an instance registered through Cloud18 (#2159) have one owner
// (CLOUD18_REGISTRATION.md "One owner of the git tokens"): keepCloud18GitTokens. It writes
// git-acces-token and git-pull-access-token through the server's credential chain, so the version
// store, which the chain reads first, holds them as its newest versions: no later rebuild of the
// secrets (a start, a change of another server secret, the adoption of a cluster's file) can give
// an older token back. A token GitLab refuses makes the instance register again through the
// Cloud18 realm (cloud18Reregister, server_cloud18_reregister.go): new project tokens, written here.

// gitTokenKeys are the keys owned by keepCloud18GitTokens.
var gitTokenKeys = map[string]bool{"git-acces-token": true, "git-pull-access-token": true}

// keepCloud18GitTokens is the one writer of an instance's Cloud18 project tokens (registration,
// reconnect, automatic re-registration, renewal): in conf, through the server's credential chain when conf is the
// running config (at start conf is the config being built: the chain does not read it yet), then
// the registration given to every cluster.
func (repman *ReplicationManager) keepCloud18GitTokens(conf *config.Config, main, pull, expires string) {
	inForce := conf == repman.Conf && repman.gitTokensInForce(main, pull)
	conf.SetCloud18GitTokens(main, pull, expires)
	if conf == repman.Conf && !inForce {
		repman.writeGitTokensToChain(main, pull)
	}
	repman.shareCloud18Registration(conf)
}

// writeGitTokensToChain writes the git tokens through the server's credential chain: the version
// store, which the chain reads first, holds them as its newest versions, so no later rebuild of the
// secrets (a start, a change of another server secret) gives an older token back. Every writer of
// a git token uses it, the project tokens (keepCloud18GitTokens) and the personal token
// (keepGitAccessToken) alike.
func (repman *ReplicationManager) writeGitTokensToChain(main, pull string) {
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
// path that changes it: register, reconnect, automatic re-registration, renewal, unregister. The registration checks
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
