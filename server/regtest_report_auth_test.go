// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package server

import (
	"strings"
	"testing"

	"github.com/signal18/replication-manager/config"
)

// regtestAuthFakes replaces the two ways to the token and counts the calls.
func regtestAuthFakes(t *testing.T, realmErr error) (realm, grant *int) {
	realm, grant = new(int), new(int)
	oldRealm, oldGrant := regtestRealmLogin, regtestPasswordGrant
	t.Cleanup(func() { regtestRealmLogin, regtestPasswordGrant = oldRealm, oldGrant })
	regtestRealmLogin = func(conf *config.Config, email, password string) (string, error) {
		*realm++
		if email != "ops@example.com" || password != "kept-pass" {
			t.Errorf("realm asked with %q and another password than the kept one", email)
		}
		if realmErr != nil {
			return "", realmErr
		}
		return "realm-token", nil
	}
	regtestPasswordGrant = func(*ReplicationManager) (string, error) {
		*grant++
		return "grant-token", nil
	}
	return realm, grant
}

func regtestProjectsRepman() *ReplicationManager {
	conf := &config.Config{Cloud18GitUser: "ops@example.com", Cloud18GitProjectID: 42}
	conf.Secrets = config.NewSecrets(map[string]config.Secret{"cloud18-gitlab-password": {Value: "kept-pass"}})
	return &ReplicationManager{Conf: conf}
}

// On an instance registered with project tokens the report asks the Cloud18 realm, never GitLab's
// password grant, and reuses the token until shortly before it expires.
func TestRegtestReportTokenProjectsUsesRealm(t *testing.T) {
	realm, grant := regtestAuthFakes(t, nil)
	repman := regtestProjectsRepman()
	for i := 0; i < 2; i++ {
		tok, err := repman.regtestReportToken()
		if err != nil || tok != "realm-token" {
			t.Fatalf("token %q, err %v", tok, err)
		}
	}
	if *grant != 0 {
		t.Fatalf("the password grant was asked %d times on a project-token instance", *grant)
	}
	if *realm != 1 {
		t.Fatalf("realm asked %d times, want 1 (cached)", *realm)
	}
	// the CRM refused it: asked again
	repman.regtestReportAuth.forget("realm-token")
	if _, err := repman.regtestReportToken(); err != nil || *realm != 2 {
		t.Fatalf("after forget: realm %d, err %v", *realm, err)
	}
}

// An instance registered with its GitLab password keeps the password grant.
func TestRegtestReportTokenPasswordInstanceUsesGrant(t *testing.T) {
	realm, grant := regtestAuthFakes(t, nil)
	repman := regtestProjectsRepman()
	repman.Conf.Cloud18GitProjectID = 0
	if tok, err := repman.regtestReportToken(); err != nil || tok != "grant-token" || *realm != 0 || *grant != 1 {
		t.Fatalf("token %q err %v realm %d grant %d", tok, err, *realm, *grant)
	}
}

// The errors say what to do, never "credentials not configured", never the password.
func TestRegtestReportTokenErrors(t *testing.T) {
	cases := []struct {
		realmErr error
		noPass   bool
		want     string
	}{
		{noPass: true, want: "keeps no Cloud18 account and password"},
		{realmErr: config.ErrCloud18BadCredentials, want: "Cloud18 refused the password"},
		{realmErr: config.ErrCloud18SecondFactor, want: "needs a second factor"},
	}
	for _, c := range cases {
		realm, grant := regtestAuthFakes(t, c.realmErr)
		repman := regtestProjectsRepman()
		if c.noPass {
			repman.Conf.Secrets = config.NewSecrets(nil)
		}
		_, err := repman.regtestReportToken()
		if err == nil || !strings.Contains(err.Error(), c.want) || strings.Contains(err.Error(), "kept-pass") {
			t.Fatalf("err %v, want %q", err, c.want)
		}
		if *grant != 0 || (c.noPass && *realm != 0) {
			t.Fatalf("realm %d grant %d", *realm, *grant)
		}
	}
}

// One state while the report fails, logged once per reason, closed by a report the CRM accepts.
func TestRegtestReportState(t *testing.T) {
	repman := &ReplicationManager{}
	repman.InitAlertStateMachine()
	if !repman.regtestReportAuth.failed("Cloud18 refused") || repman.regtestReportAuth.failed("Cloud18 refused") {
		t.Fatal("a reason is news once")
	}
	repman.produceRegtestReportState()
	st, ok := repman.StateMachine.GetLastOpenedStates()[regtestReportStateKey]
	if !ok || st.ErrDesc != "Regtest results not reported to Cloud18: Cloud18 refused" {
		t.Fatalf("GWARN030 while the report fails: %v %+v", ok, st)
	}
	repman.regtestReportAuth.succeeded()
	if repman.regtestReportAuth.lastFailure() != "" {
		t.Fatal("success does not close the failure")
	}
}
