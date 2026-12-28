// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package server

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	log "github.com/sirupsen/logrus"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/config/manager"
	"github.com/signal18/replication-manager/utils/githelper"
)

const reregPassword = "s3cr3t-cloud18"

// noROPC fails the test on any use of GitLab's own password: its password grant (ROPC,
// githelper.GetGitLabTokenBasicAuth, POST /oauth/token grant_type=password) or its password
// sign-in (POST /users/sign_in). The request is refused, never sent: GetGitLabTokenBasicAuth
// names the real GitLab.
type noROPC struct {
	base http.RoundTripper
	mu   sync.Mutex
	hits []string
}

func (g *noROPC) RoundTrip(r *http.Request) (*http.Response, error) {
	hit := ""
	if r.URL.Path == "/oauth/token" && r.Body != nil {
		b, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(b))
		if strings.Contains(string(b), "grant_type=password") {
			hit = "password grant on " + r.URL.Host
		}
	}
	if r.Method == http.MethodPost && r.URL.Path == "/users/sign_in" {
		hit = "password sign-in on " + r.URL.Host
	}
	if hit != "" {
		g.mu.Lock()
		g.hits = append(g.hits, hit)
		g.mu.Unlock()
		return nil, errors.New("test: GitLab's own password is never used")
	}
	return g.base.RoundTrip(r)
}

func guardNoROPC(t *testing.T) *noROPC {
	t.Helper()
	g := &noROPC{base: http.DefaultTransport}
	http.DefaultTransport = g
	t.Cleanup(func() {
		http.DefaultTransport = g.base
		g.mu.Lock()
		defer g.mu.Unlock()
		if len(g.hits) > 0 {
			t.Errorf("GitLab's own password used: %v", g.hits)
		}
	})
	return g
}

// reregRepman is an instance registered through Cloud18 (Register: project tokens, the account
// kept), its config project holding an encrypted value of its key (a reconnect is recognized).
func reregRepman(t *testing.T, f *registerFakes, issuer string) *ReplicationManager {
	t.Helper()
	rm := registerRepman(t, issuer, []byte("0123456789abcdef"))
	rm.Conf.Cloud18AutoReregister = true
	rm.InitAlertStateMachine()
	rm.cloud18Register("acme", "ovh", "fr-1", "", "admin@acme.example", reregPassword, nil)
	if state, msg, _ := regResult(t, rm); state != RegStateOK {
		t.Fatalf("setup: %s %q", state, msg)
	}
	f.mu.Lock()
	f.files[rm.Conf.Cloud18GitProjectID] = "git-acces-token = \"" + rm.Conf.GetEncryptedString("glpat-saved") + "\"\n"
	f.mu.Unlock()
	return rm
}

func gwarn022(rm *ReplicationManager) string {
	rm.ProduceClusterAggregateStates()
	rm.StateMachine.ClearState()
	if !rm.StateMachine.IsInState("GWARN022") {
		return ""
	}
	return "GWARN022: " + rm.cloud18Rereg.personNeeded()
}

// Register keeps the account's password, encrypted with the instance key: in force for the
// realm, never in cleartext in the config, an API JSON, a file of the working directory (saved
// config, versions, event log) or a log. Unregister erases the user and the password.
func TestCloud18RegisterKeepsThePasswordEncrypted(t *testing.T) {
	var logs bytes.Buffer
	std := log.StandardLogger()
	out := std.Out
	std.SetOutput(&logs)
	t.Cleanup(func() { std.SetOutput(out) })
	guardNoROPC(t)
	f, issuer := newRegisterFakes(t)
	rm := registerRepman(t, issuer, []byte("0123456789abcdef"))
	rm.Logrus.SetOutput(&logs)
	rm.Conf.Verbose, rm.Conf.LogLevel, rm.Conf.LogGit, rm.Conf.LogGitLevel = true, 7, true, 7
	rm.Conf.MonitoringSecretVersioning = true
	rm.cloud18Register("acme", "ovh", "fr-1", "", "admin@acme.example", reregPassword, nil)
	if state, msg, _ := regResult(t, rm); state != RegStateOK {
		t.Fatalf("register: %s %q", state, msg)
	}
	c := rm.Conf
	if c.Cloud18GitUser != "admin@acme.example" || c.GetDecryptedValue("cloud18-gitlab-password") != reregPassword {
		t.Fatalf("the account is not kept: user %q", c.Cloud18GitUser)
	}
	if user, pw, ok := c.Cloud18RegisteredAccount(); !ok || user != "admin@acme.example" || pw != reregPassword {
		t.Fatal("the account is not the one the realm login uses")
	}
	raw, ok := rm.CredentialChain().Raw("cloud18-gitlab-password")
	if !ok || strings.Contains(raw, reregPassword) || c.DecryptSecretValue("cloud18-gitlab-password", raw) != reregPassword {
		t.Fatalf("the stored value is not the encrypted password (%v)", ok)
	}
	rm.SaveGlobalConfigs()
	b, _ := json.Marshal(c)
	_, _, status := rm.RegStatus.snapshot()
	for what, s := range map[string]string{"config JSON": string(b), "registration status": string(status), "logs": logs.String()} {
		if strings.Contains(s, reregPassword) {
			t.Fatalf("the password appears in the %s", what)
		}
	}
	filepath.Walk(c.WorkingDir, func(p string, info os.FileInfo, err error) error {
		if err == nil && !info.IsDir() {
			if data, _ := os.ReadFile(p); bytes.Contains(data, []byte(reregPassword)) {
				t.Errorf("the password in cleartext in %s", p)
			}
		}
		return nil
	})
	if f.passwordGrants != 1 {
		t.Fatalf("the registration's Cloud18 login: %d", f.passwordGrants)
	}

	rm.eraseCloud18Account(c)
	if c.Cloud18GitUser != "" || c.GetDecryptedValue("cloud18-gitlab-password") != "" || c.Cloud18GitPassword != "" {
		t.Fatal("unregister does not erase the kept user and password")
	}
	if _, _, ok := c.Cloud18RegisteredAccount(); ok {
		t.Fatal("an account is still kept after unregister")
	}
	for _, v := range rm.serverVersionStore().Versions("cloud18-gitlab-password") {
		if c.DecryptSecretValue("cloud18-gitlab-password", v.HashValue) == reregPassword {
			t.Fatal("an older version still holds the password after unregister")
		}
	}
}

// GitLab refuses the project token (a refused push asks the renewal, which GitLab refuses): the
// instance registers again through the realm with the kept account (Register's path: the realm
// login, the GitLab token it brokers, the reconnect to the same projects, new project tokens), and
// the next use of the new tokens is accepted by GitLab. Never GitLab's own password.
func TestCloud18RefusedTokenRegistersAgainThroughTheRealm(t *testing.T) {
	guardNoROPC(t)
	f, issuer := newRegisterFakes(t)
	rm := reregRepman(t, f, issuer)
	c := rm.Conf
	mainID, pullID := c.Cloud18GitProjectID, c.Cloud18GitPullProjectID
	refused := c.GetDecryptedValue("git-acces-token")
	logins := f.logins

	if err := rm.rotateCloud18GitTokens(c, true); err != nil {
		t.Fatalf("a refused token: %v", err)
	}
	if f.logins != logins+1 {
		t.Fatalf("no realm login: %d -> %d", logins, f.logins)
	}
	state, msg, res := regResult(t, rm)
	if state != RegStateOK || !res.Reattach {
		t.Fatalf("not reconnected: %s %q", state, msg)
	}
	main := c.GetDecryptedValue("git-acces-token")
	if main == refused || !strings.HasPrefix(main, "glpat-") || c.Cloud18GitProjectID != mainID || c.Cloud18GitPullProjectID != pullID {
		t.Fatalf("new tokens on the same projects: main changed %v, projects %d/%d", main != refused, c.Cloud18GitProjectID, c.Cloud18GitPullProjectID)
	}
	if c.Cloud18GitTokenLost() || gwarn022(rm) != "" {
		t.Fatal("a person is asked although the instance registered again")
	}
	for _, cl := range rm.Clusters {
		if cl.Conf.GetDecryptedValue("git-acces-token") != main {
			t.Fatalf("%s did not get the new token", cl.Name)
		}
	}
	// the retry: GitLab accepts the token now in force
	f.mu.Lock()
	f.acceptProjectTokens = true
	f.mu.Unlock()
	logins = f.logins
	if err := rm.rotateCloud18GitTokens(c, true); err != nil {
		t.Fatalf("the retry with the new token: %v", err)
	}
	if c.GetDecryptedValue("git-acces-token") == main || f.logins != logins {
		t.Fatal("the new token was not accepted by GitLab (or the instance registered again)")
	}
}

// Cloud18 refuses the kept password (changed, account disabled): GWARN022 with that reason, and no
// new attempt before 24 hours, whatever the refused pushes; after 24 hours, one attempt again.
func TestCloud18RefusedPasswordAsksAPersonFor24Hours(t *testing.T) {
	guardNoROPC(t)
	f, issuer := newRegisterFakes(t)
	rm := reregRepman(t, f, issuer)
	c := rm.Conf
	f.mu.Lock()
	f.accounts["admin@acme.example"] = "changed-by-the-person"
	posts := f.authPosts
	f.mu.Unlock()

	if err := rm.rotateCloud18GitTokens(c, true); !errors.Is(err, config.ErrCloud18GitTokenLost) {
		t.Fatalf("want the token lost, got %v", err)
	}
	if f.authPosts != posts+1 {
		t.Fatalf("one realm login with the kept password: %d", f.authPosts-posts)
	}
	why := gwarn022(rm)
	if why == "" || !strings.Contains(rm.cloud18Rereg.personNeeded(), "refused the password") {
		t.Fatalf("no GWARN022 with the reason: %q / %q", why, rm.cloud18Rereg.personNeeded())
	}
	// refused pushes within 24 hours, past the 5 minutes of an outage: no new attempt
	for i := 0; i < 3; i++ {
		rm.cloud18Rereg.mu.Lock()
		rm.cloud18Rereg.lastTry = rm.cloud18Rereg.lastTry.Add(-time.Hour)
		rm.cloud18Rereg.refusedAt = rm.cloud18Rereg.refusedAt.Add(-time.Hour)
		rm.cloud18Rereg.mu.Unlock()
		rm.rotateCloud18GitTokens(c, true)
	}
	if f.authPosts != posts+1 {
		t.Fatalf("the refused password was tried again within 24 hours: %d posts", f.authPosts-posts)
	}
	rm.cloud18Rereg.mu.Lock()
	rm.cloud18Rereg.refusedAt = time.Now().Add(-cloud18ReregisterRefusedWait - time.Minute)
	rm.cloud18Rereg.mu.Unlock()
	rm.rotateCloud18GitTokens(c, true)
	if f.authPosts != posts+2 {
		t.Fatalf("after 24 hours one attempt again: %d posts", f.authPosts-posts)
	}
	// the person registers again with the new password: kept, the request ends
	rm.cloud18Register("acme", "ovh", "fr-1", "", "admin@acme.example", "changed-by-the-person", nil)
	if state, msg, _ := regResult(t, rm); state != RegStateOK || gwarn022(rm) != "" || c.GetDecryptedValue("cloud18-gitlab-password") != "changed-by-the-person" {
		t.Fatalf("a person's register: %s %q", state, msg)
	}
}

// No password kept (registered before Register kept it): GWARN022 says so, nothing is tried.
func TestCloud18NoPasswordKeptAsksAPerson(t *testing.T) {
	guardNoROPC(t)
	f, issuer := newRegisterFakes(t)
	rm := reregRepman(t, f, issuer)
	rm.Conf.Cloud18GitPassword = ""
	rm.Conf.Secrets.Set("cloud18-gitlab-password", config.Secret{})
	posts := f.authPosts
	rm.rotateCloud18GitTokens(rm.Conf, true)
	if f.authPosts != posts || !strings.Contains(gwarn022(rm), "no Cloud18 password is kept") {
		t.Fatalf("no password kept: %d posts, %q", f.authPosts-posts, rm.cloud18Rereg.personNeeded())
	}
}

// An attempt without an answer (the realm or GitLab out of reach) is tried again at the next
// refused push, at most every 5 minutes; one attempt at a time.
func TestCloud18ReregisterRetryBounds(t *testing.T) {
	var r cloud18Rereg
	now := time.Now()
	if !r.mayTry(now) || r.mayTry(now.Add(cloud18ReregisterRetry-time.Second)) || !r.mayTry(now.Add(cloud18ReregisterRetry)) {
		t.Fatal("an outage is tried again at most every 5 minutes")
	}
	r.askPerson("refused", true)
	if r.mayTry(time.Now().Add(23*time.Hour)) || !r.mayTry(time.Now().Add(cloud18ReregisterRefusedWait)) {
		t.Fatal("a refusal is not tried again before 24 hours")
	}
	rm := &ReplicationManager{Conf: &config.Config{Cloud18: true, Cloud18AutoReregister: true, Cloud18GitUser: "a@b", Cloud18GitPassword: "p",
		Cloud18Domain: "acme", Cloud18SubDomain: "ovh", Cloud18SubDomainZone: "fr-1"}}
	rm.Conf.Secrets = config.NewSecrets(nil)
	rm.cloud18Rereg.running.Store(true)
	if rm.cloud18Reregister(rm.Conf, errors.New("401")) || !rm.cloud18Rereg.lastTry.IsZero() {
		t.Fatal("a second attempt started while one runs")
	}
}

// An instance registered the old way (user and password in the config, a personal token, no
// project ids): GitLab refusing its token makes it register again through the realm, which
// reconnects it to its repositories with project tokens; never GitLab's password grant, at a
// renewal or at a refused push.
func TestCloud18OldInstanceRegistersAgainThroughTheRealm(t *testing.T) {
	guardNoROPC(t)
	f, issuer := newRegisterFakes(t)
	key := []byte("0123456789abcdef")
	// the repositories the old registration made (same instance key)
	first := registerRepman(t, issuer, key)
	first.cloud18Register("acme", "ovh", "fr-1", "", "admin@acme.example", reregPassword, nil)
	mainID, pullID := first.Conf.Cloud18GitProjectID, first.Conf.Cloud18GitPullProjectID
	f.mu.Lock()
	f.files[mainID] = "git-acces-token = \"" + first.Conf.GetEncryptedString("glpat-saved") + "\"\n"
	f.mu.Unlock()

	old := registerRepman(t, issuer, key)
	old.InitAlertStateMachine()
	c := old.Conf
	c.Cloud18, c.Cloud18AutoReregister = true, true
	c.Cloud18Domain, c.Cloud18SubDomain, c.Cloud18SubDomainZone = "acme", "ovh", "fr-1"
	c.Cloud18GitUser, c.Cloud18GitPassword = "admin@acme.example", reregPassword
	c.Secrets.Set("cloud18-gitlab-password", config.Secret{Value: reregPassword})
	c.Secrets.Set("git-acces-token", config.Secret{Value: "glpat-old-personal-token"})
	c.GitAccesToken = "glpat-old-personal-token"

	// a refused push of the old instance asks the server, never the password grant
	asked := make(chan struct{}, 1)
	cm := manager.NewConfigManager(config.NewLogrusWrapper(c, old.Logrus))
	cm.OnCloud18GitTokenRefused = func(*config.Config) { asked <- struct{}{} }
	if err := cm.RotateGitAccessToken(c); err != nil {
		t.Fatalf("a refused push: %v", err)
	}
	select {
	case <-asked:
	case <-time.After(5 * time.Second):
		t.Fatal("a refused push of an old instance did not ask the server")
	}

	logins := f.logins
	if err := old.rotateCloud18GitTokens(c, true); err != nil {
		t.Fatalf("a refused personal token: %v", err)
	}
	if f.logins != logins+1 || f.signIns != 0 {
		t.Fatalf("realm logins %d, GitLab password sign-ins %d", f.logins-logins, f.signIns)
	}
	if !c.Cloud18GitProjects() || c.Cloud18GitProjectID != mainID || c.Cloud18GitPullProjectID != pullID {
		t.Fatalf("not converted to project tokens on its repositories: %d/%d", c.Cloud18GitProjectID, c.Cloud18GitPullProjectID)
	}
	if tok := c.GetDecryptedValue("git-acces-token"); tok == "glpat-old-personal-token" || !strings.HasPrefix(tok, "glpat-") {
		t.Fatal("the personal token is still in force")
	}
	if gwarn022(old) != "" {
		t.Fatal("a person is asked although the instance registered again")
	}
}

// The guard of these tests sees GitLab's password grant: an assertion that cannot miss it.
func TestNoROPCGuardSeesThePasswordGrant(t *testing.T) {
	g := &noROPC{base: http.DefaultTransport}
	http.DefaultTransport = g
	defer func() { http.DefaultTransport = g.base }()
	if _, err := githelper.GetGitLabTokenBasicAuth("a@b", "p", false); err == nil {
		t.Fatal("the password grant went through")
	}
	if len(g.hits) != 1 {
		t.Fatalf("the guard did not see the password grant: %v", g.hits)
	}
}

// An old instance whose account is only Developer of its domain (as an older registration made the
// accounts): the reconnect cannot make project tokens, GWARN022 says why after one realm login,
// and nothing is tried again for 24 hours. Never GitLab's password grant.
func TestCloud18OldInstanceNotMaintainerAsksAPerson(t *testing.T) {
	guardNoROPC(t)
	f, issuer := newRegisterFakes(t)
	key := []byte("0123456789abcdef")
	first := registerRepman(t, issuer, key)
	first.cloud18Register("acme", "ovh", "fr-1", "", "admin@acme.example", reregPassword, nil)
	f.mu.Lock()
	f.domainRole = 30 // Developer
	f.mu.Unlock()

	old := registerRepman(t, issuer, key)
	old.InitAlertStateMachine()
	c := old.Conf
	c.Cloud18, c.Cloud18AutoReregister = true, true
	c.Cloud18Domain, c.Cloud18SubDomain, c.Cloud18SubDomainZone = "acme", "ovh", "fr-1"
	c.Cloud18GitUser, c.Cloud18GitPassword = "admin@acme.example", reregPassword
	c.Secrets.Set("cloud18-gitlab-password", config.Secret{Value: reregPassword})
	c.Secrets.Set("git-acces-token", config.Secret{Value: "glpat-old-personal-token"})

	posts := f.authPosts
	old.rotateCloud18GitTokens(c, true)
	old.rotateCloud18GitTokens(c, true)
	if f.authPosts != posts+1 || c.Cloud18GitProjects() {
		t.Fatalf("realm logins %d, converted %v", f.authPosts-posts, c.Cloud18GitProjects())
	}
	if why := gwarn022(old); !strings.Contains(why, "not Maintainer") {
		t.Fatalf("GWARN022 does not say why: %q", why)
	}
}

// A standby whose personal token GitLab refuses (its daily token check) registers again through the
// realm like the active, and gets its own project tokens; it never pushes the config (a standby
// never overwrites the config repository): only the active's registration pushes.
func TestCloud18StandbyRegistersAgainWithoutPushing(t *testing.T) {
	guardNoROPC(t)
	f, issuer := newRegisterFakes(t)
	rm := reregRepman(t, f, issuer)
	c := rm.Conf
	rm.Status = ConstMonitorStandby
	refused := c.GetDecryptedValue("git-acces-token")
	logins := f.logins
	if err := rm.rotateCloud18GitTokens(c, true); err != nil {
		t.Fatalf("a refused token on a standby: %v", err)
	}
	if f.logins != logins+1 {
		t.Fatal("the standby did not register again through the realm")
	}
	if state, msg, _ := regResult(t, rm); state != RegStateOK {
		t.Fatalf("the standby not registered again: %s %q", state, msg)
	}
	if c.GetDecryptedValue("git-acces-token") == refused || gwarn022(rm) != "" {
		t.Fatal("the standby keeps the refused token, or asks a person")
	}
	rm.ConfigManager = manager.NewConfigManager(config.NewLogrusWrapper(c, rm.Logrus))
	if rm.registerPushesConfig(c) {
		t.Fatal("a standby's registration pushes the config")
	}
	rm.Status = ConstMonitorActif
	if !rm.registerPushesConfig(c) {
		t.Fatal("the active's registration does not push the config")
	}
	if rm.registerPushesConfig(&config.Config{}) {
		t.Fatal("a registration of another config pushes the running one")
	}
}
