// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package server

import (
	"testing"

	"github.com/signal18/replication-manager/cluster"
)

const renewedPersonalToken = "glpat-renewed-personal-token"

// renewPersonalToken is what the personal path does once GitLab gave a new token: exactly
// config.RotateCloud18PersonalToken after the rotate, then rotateCloud18PersonalToken.
func renewPersonalToken(repman *ReplicationManager, token string) {
	conf := repman.Conf
	conf.GitAccesToken = token
	sec := conf.Secrets.Get("git-acces-token")
	sec.OldValue, sec.Value = sec.Value, token
	conf.Secrets.Set("git-acces-token", sec)
	conf.DeleteImmuableFlag("git-acces-token")
	conf.SetDynamicFlag("git-acces-token", conf.EncryptSecretValue(token))
	repman.keepGitAccessToken(conf, conf.GetDecryptedValue("git-acces-token"))
	repman.shareCloud18Registration(conf)
}

// An instance registered with a personal token, its token already a version of the server's
// store, renews it: the renewed token stays in force after a rebuild of the secrets and after a
// restart. Before, it was written beside the store and the revoked token came back (a standby,
// 2026-12: renewed on 28/10, restarted on 31/10, every pull refused since).
func TestCloud18PersonalTokenRenewalSurvivesARestart(t *testing.T) {
	repman := newServerLevelTestManager(t, "admin:first")
	if err := repman.SetServerSecret("git-acces-token", oldPersonalToken); err != nil {
		t.Fatal(err)
	}
	conf := repman.Conf
	conf.Cloud18 = true
	renewPersonalToken(repman, renewedPersonalToken)
	if conf.GitPullToken() != renewedPersonalToken {
		t.Fatal("right after the renewal the instance does not use the renewed token")
	}
	repman.CredentialChain().Refresh()
	repman.applyServerSecrets()
	if conf.GitPullToken() != renewedPersonalToken {
		t.Fatalf("after a rebuild of the secrets the instance uses the revoked token (%v)", conf.GitPullToken() == oldPersonalToken)
	}
	if err := repman.writeServerSecretFile(); err != nil {
		t.Fatal(err)
	}
	restarted := &ReplicationManager{Conf: serverLevelConf(conf.WorkingDir, "admin:first"), Logrus: repman.Logrus, Status: ConstMonitorActif, Clusters: map[string]*cluster.Cluster{}}
	restarted.Conf.DynamicFlagMap["git-acces-token"] = conf.DynamicFlagMap["git-acces-token"]
	restarted.takeServerConfigFileCredentials()
	if restarted.Conf.GitPullToken() != renewedPersonalToken {
		t.Fatalf("after a restart the instance uses the revoked token (%v)", restarted.Conf.GitPullToken() == oldPersonalToken)
	}
}

// An on-premise instance with its git token in the config file under /etc: the start makes it a
// version of the store; a renewal afterwards stays in force after a rebuild of the secrets.
func TestCloud18PersonalTokenRenewalOverConfigFileToken(t *testing.T) {
	repman := newServerLevelTestManager(t, "admin:first")
	conf := repman.Conf
	conf.Cloud18 = true
	conf.ImmuableFlagMap["git-acces-token"] = oldPersonalToken
	repman.takeServerConfigFileCredentials()
	renewPersonalToken(repman, renewedPersonalToken)
	repman.CredentialChain().Refresh()
	repman.applyServerSecrets()
	if conf.GitPullToken() != renewedPersonalToken {
		t.Fatalf("after a rebuild of the secrets the instance uses the token of the config file (%v)", conf.GitPullToken() == oldPersonalToken)
	}
}

// An instance upgraded from a release without versioned git tokens (the token in the config only)
// renews it: the renewed token stays in force.
func TestCloud18PersonalTokenRenewalWithoutStoreVersion(t *testing.T) {
	repman := newServerLevelTestManager(t, "admin:first")
	conf := repman.Conf
	conf.Cloud18 = true
	conf.DynamicFlagMap["git-acces-token"] = conf.GetEncryptedString(oldPersonalToken)
	repman.CredentialChain().Refresh()
	renewPersonalToken(repman, renewedPersonalToken)
	repman.CredentialChain().Refresh()
	repman.applyServerSecrets()
	if conf.GitPullToken() != renewedPersonalToken {
		t.Fatalf("after a rebuild of the secrets the instance uses the old token (%v)", conf.GitPullToken() == oldPersonalToken)
	}
}
