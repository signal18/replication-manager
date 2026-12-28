// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package server

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	log "github.com/sirupsen/logrus"

	"github.com/signal18/replication-manager/cluster"
	"github.com/signal18/replication-manager/plugins/kvstore"
	"github.com/signal18/replication-manager/plugins/kvstore/localfile"
)

const (
	oldPersonalToken = "glpat-old-personal-token-of-the-password-path"
	projectMainToken = "glpat-project-main"
	projectPullToken = "glpat-project-pull"
)

// The instance had a personal token before its Cloud18 registration: the server's version store
// holds it (a version recorded at the server level, or taken from a cluster's file at the
// upgrade). The registration's project tokens must stay the current ones whatever rebuilds the
// secrets from the stores afterwards (a start, a change of any server secret): before the fix the
// registration wrote them beside the chain, and the next Refresh gave the old token back.
func TestCloud18ProjectTokensSurviveARefresh(t *testing.T) {
	repman := newServerLevelTestManager(t, "admin:first")
	if err := repman.SetServerSecret("git-acces-token", oldPersonalToken); err != nil {
		t.Fatal(err)
	}
	conf := repman.Conf
	conf.Cloud18 = true
	conf.Cloud18GitProjectID, conf.Cloud18GitPullProjectID = 111, 112
	repman.keepCloud18GitTokens(conf, projectMainToken, projectPullToken, "2027-10-24")

	repman.CredentialChain().Refresh()
	repman.applyServerSecrets()
	if got := conf.GetDecryptedValue("git-acces-token"); got != projectMainToken {
		t.Fatalf("after a refresh git-acces-token is the old personal token (%v)", got == oldPersonalToken)
	}
	if got := conf.GetDecryptedValue("git-pull-access-token"); got != projectPullToken {
		t.Fatal("after a refresh git-pull-access-token is not the project token")
	}
	for _, cl := range repman.Clusters {
		if got := cl.Conf.GetDecryptedValue("git-acces-token"); got != projectMainToken {
			t.Fatalf("%s: the cluster reads another git-acces-token", cl.Name)
		}
	}
	// and a restart on the same data directory keeps it
	restarted := &ReplicationManager{Conf: serverLevelConf(conf.WorkingDir, "admin:first"), Logrus: log.New(), Status: ConstMonitorActif, Clusters: map[string]*cluster.Cluster{}}
	if err := repman.writeServerSecretFile(); err != nil {
		t.Fatal(err)
	}
	restarted.takeServerConfigFileCredentials()
	if got := restarted.Conf.GetDecryptedValue("git-acces-token"); got != projectMainToken {
		t.Fatal("after a restart git-acces-token is not the project token")
	}
}

// The upgrade that moved the server secrets to the server level: an older release recorded the
// personal token of the password path in each cluster's versioned file (it tracked every secret).
// Those copies were never written by a git token's owner: they must not become the current
// git-acces-token of an instance registered with project tokens (dev instance, 2026-11-11).
func TestCloud18ClusterCopiesOfGitTokensNotAdopted(t *testing.T) {
	dir := t.TempDir()
	conf := serverLevelConf(dir, "admin:first")
	conf.Cloud18 = true
	conf.Cloud18GitProjectID, conf.Cloud18GitPullProjectID = 111, 112
	conf.DynamicFlagMap["git-acces-token"] = conf.GetEncryptedString(projectMainToken)
	before := time.Now().Add(-time.Hour).UTC().Format(time.RFC3339Nano)
	local := localfile.LocalFile{DataDir: dir}
	for _, name := range []string{"c1", "c2"} {
		if err := os.MkdirAll(filepath.Join(dir, name), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := local.Write(kvstore.ClusterScope(name), map[string][]kvstore.FileVersion{
			"git-acces-token": {{Version: 1, HashValue: conf.GetEncryptedString(oldPersonalToken), RotatedAt: before}},
		}); err != nil {
			t.Fatal(err)
		}
	}
	repman := &ReplicationManager{Conf: conf, Logrus: log.New(), Status: ConstMonitorActif, Clusters: map[string]*cluster.Cluster{}, ClusterList: []string{"c1", "c2"}}
	repman.takeServerConfigFileCredentials()
	if got := repman.Conf.GetDecryptedValue("git-acces-token"); got != projectMainToken {
		t.Fatalf("after the upgrade git-acces-token is the old personal token (%v)", got == oldPersonalToken)
	}
}

// registeredRepman is a server registered with project tokens 111 and 112 whose git tokens went
// through the one writer once (the working ones), then main was overwritten by an expired one.
func registeredRepman(t *testing.T, goodMain, goodPull, current string) *ReplicationManager {
	t.Helper()
	repman := newServerLevelTestManager(t, "admin:first")
	conf := repman.Conf
	conf.Cloud18, conf.Cloud18GitUser = true, "admin@acme.example"
	conf.Cloud18GitProjectID, conf.Cloud18GitPullProjectID = 111, 112
	repman.keepCloud18GitTokens(conf, goodMain, goodPull, "2027-10-24")
	if current != "" {
		// the overwrite (an older release's path): a value beside the one writer
		if err := repman.SetServerSecret("git-acces-token", current); err != nil {
			t.Fatal(err)
		}
	}
	conf.ClearCloud18GitTokenLost()
	return repman
}

// The guard: an instance registered with project tokens never takes a personal token.
func TestCloud18PersonalTokenRefusedOnProjects(t *testing.T) {
	repman := registeredRepman(t, projectMainToken, projectPullToken, "")
	repman.keepGitAccessToken(repman.Conf, oldPersonalToken)
	if repman.Conf.GetDecryptedValue("git-acces-token") != projectMainToken {
		t.Fatal("a personal token was written into git-acces-token of a project-token instance")
	}
	if _, err := repman.Conf.RotateCloud18PersonalToken(time.Now()); err != nil {
		t.Fatal(err)
	}
	if repman.Conf.GetDecryptedValue("git-acces-token") != projectMainToken {
		t.Fatal("the personal renewal ran on a project-token instance")
	}
}
