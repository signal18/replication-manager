// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package server

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	log "github.com/sirupsen/logrus"

	"github.com/signal18/replication-manager/cluster"
	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/config/credstore"
	"github.com/signal18/replication-manager/utils/githelper"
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
	local := credstore.LocalFile{DataDir: dir}
	for _, name := range []string{"c1", "c2"} {
		if err := os.MkdirAll(filepath.Join(dir, name), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := local.Write(credstore.ClusterScope(name), map[string][]credstore.FileVersion{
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

// fakeProjectGitLab accepts on each project the tokens listed for it and renews one with itself.
type fakeProjectGitLab struct {
	mu       sync.Mutex
	accepted map[int]map[string]bool
	next     int
}

func newFakeProjectGitLab(t *testing.T, accepted map[int][]string) *fakeProjectGitLab {
	f := &fakeProjectGitLab{accepted: map[int]map[string]bool{}}
	for id, toks := range accepted {
		f.accepted[id] = map[string]bool{}
		for _, tk := range toks {
			f.accepted[id][tk] = true
		}
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		var id int
		rest := ""
		fmt.Sscanf(strings.TrimPrefix(r.URL.Path, "/api/v4/projects/"), "%d", &id)
		if i := strings.Index(r.URL.Path, fmt.Sprintf("/projects/%d", id)); i >= 0 {
			rest = r.URL.Path[i+len(fmt.Sprintf("/projects/%d", id)):]
		}
		tok := r.Header.Get("PRIVATE-TOKEN")
		if !f.accepted[id][tok] {
			w.WriteHeader(http.StatusUnauthorized)
			fmt.Fprint(w, `{"message":"401 Unauthorized"}`)
			return
		}
		switch {
		case rest == "" && r.Method == http.MethodGet:
			fmt.Fprintf(w, `{"id":%d}`, id)
		case rest == "/access_tokens/self/rotate" && r.Method == http.MethodPost:
			f.next++
			renewed := fmt.Sprintf("glpat-renewed-%d-%d", id, f.next)
			delete(f.accepted[id], tok)
			f.accepted[id][renewed] = true
			fmt.Fprintf(w, `{"id":%d,"token":%q,"expires_at":%q}`, 1000+f.next, renewed, r.URL.Query().Get("expires_at"))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	old := githelper.GitLabURL
	githelper.GitLabURL = srv.URL
	t.Cleanup(func() { githelper.GitLabURL = old; srv.Close() })
	return f
}

func (f *fakeProjectGitLab) accepts(id int, tok string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.accepted[id][tok]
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

// GitLab refuses the current main token: the working one the instance still holds (a version of
// the server's store) is found, kept and renewed; no request to register again.
func TestCloud18GitTokenHealsFromAHeldCopy(t *testing.T) {
	f := newFakeProjectGitLab(t, map[int][]string{111: {projectMainToken}, 112: {projectPullToken}})
	repman := registeredRepman(t, projectMainToken, projectPullToken, oldPersonalToken)
	conf := repman.Conf
	if err := repman.rotateCloud18GitTokens(conf, true); err != nil {
		t.Fatalf("not healed: %v", err)
	}
	main, pull := conf.GetDecryptedValue("git-acces-token"), conf.GetDecryptedValue("git-pull-access-token")
	if !f.accepts(111, main) || !f.accepts(112, pull) {
		t.Fatal("the tokens in force are not the ones GitLab accepts")
	}
	if main == projectMainToken {
		t.Fatal("the recovered token was not renewed")
	}
	if conf.Cloud18GitTokenLost() {
		t.Fatal("GWARN022 raised although a held token worked")
	}
	if !repman.cloud18GitHealedRecently() {
		t.Fatal("no GINF006 after the recovery")
	}
	repman.CredentialChain().Refresh()
	if conf.GetDecryptedValue("git-acces-token") != main {
		t.Fatal("the renewed token did not survive a refresh")
	}
	for _, cl := range repman.Clusters {
		if cl.Conf.GetDecryptedValue("git-acces-token") != main || !cl.Conf.Cloud18 || cl.Conf.Cloud18GitProjectID != 111 {
			t.Fatalf("%s did not get the registration", cl.Name)
		}
	}
}

// No token the instance holds works any more: GWARN022 (register again) stays.
func TestCloud18GitTokenNoCopyLeftAsksToRegisterAgain(t *testing.T) {
	newFakeProjectGitLab(t, map[int][]string{111: {"glpat-someone-else"}, 112: {projectPullToken}})
	repman := registeredRepman(t, "glpat-expired-main", projectPullToken, oldPersonalToken)
	repman.InitAlertStateMachine()
	if err := repman.rotateCloud18GitTokens(repman.Conf, true); !errors.Is(err, config.ErrCloud18GitTokenLost) {
		t.Fatalf("want the token lost, got %v", err)
	}
	if !repman.Conf.Cloud18GitTokenLost() {
		t.Fatal("no request to register again")
	}
	repman.ProduceClusterAggregateStates()
	repman.StateMachine.ClearState()
	if !repman.StateMachine.IsInState("GWARN022") {
		t.Fatal("GWARN022 not raised")
	}
}

// The guard: an instance registered with project tokens never takes a personal token.
func TestCloud18PersonalTokenRefusedOnProjects(t *testing.T) {
	repman := registeredRepman(t, projectMainToken, projectPullToken, "")
	keepGitAccessToken(repman.Conf, oldPersonalToken)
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
