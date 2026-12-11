// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package server

import (
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/signal18/replication-manager/cluster"
	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/state"
)

// The regtest results report is the one call repman makes to the CRM (everything else goes
// through the git push). It authenticates with a GitLab token of the account the instance is
// registered with. An instance registered with project tokens sends its kept Cloud18 password to
// the Cloud18 realm only (Cloud18PasswordRealmOnly): its token comes from the realm login the
// registration uses (Cloud18GitLabLogin), never from GitLab's password grant. An instance
// registered with its GitLab password keeps the password grant (gitlabTokenFromConfig).

// regtestReportStateKey is the server state open while the last report failed: one state, closed
// by the next report the CRM accepts, instead of one warning per run.
const regtestReportStateKey = "GWARN030"

// regtestRealmTokenLifetime is how long a token from the realm login is reused: GitLab gives it
// for 2 h, it is asked again 15 minutes before.
const regtestRealmTokenLifetime = 2*time.Hour - 15*time.Minute

// errRegtestReportUnauthorized: the CRM refused the token (401); the cached one is dropped.
var errRegtestReportUnauthorized = errors.New("the CRM refused the GitLab token")

// regtestRealmLogin and regtestPasswordGrant are the two ways to the token (variables for the tests).
var (
	regtestRealmLogin = func(conf *config.Config, email, password string) (string, error) {
		return conf.Cloud18GitLabLogin(email, password)
	}
	regtestPasswordGrant = func(repman *ReplicationManager) (string, error) {
		return repman.gitlabTokenFromConfig()
	}
)

// regtestReportAuth holds the realm token of the report until shortly before it expires, and why
// the last report failed ("" after a report the CRM accepted).
type regtestReportAuth struct {
	mu      sync.Mutex
	token   string
	expires time.Time
	failure string
}

func (a *regtestReportAuth) cached(now time.Time) string {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.token != "" && now.Before(a.expires) {
		return a.token
	}
	return ""
}

func (a *regtestReportAuth) keep(token string, expires time.Time) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.token, a.expires = token, expires
}

// forget drops token when it is still the cached one (the CRM refused it).
func (a *regtestReportAuth) forget(token string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.token == token {
		a.token, a.expires = "", time.Time{}
	}
}

// failed records why the report failed; true when the reason is new (logged once).
func (a *regtestReportAuth) failed(why string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	news := a.failure != why
	a.failure = why
	return news
}

func (a *regtestReportAuth) succeeded() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.failure = ""
}

func (a *regtestReportAuth) lastFailure() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.failure
}

// regtestReportToken is the GitLab token the regtest report authenticates with. The errors say
// what a person must do; they never carry the password or the token.
func (repman *ReplicationManager) regtestReportToken() (string, error) {
	conf := repman.Conf
	if !conf.Cloud18PasswordRealmOnly() {
		return regtestPasswordGrant(repman)
	}
	if tok := repman.regtestReportAuth.cached(time.Now()); tok != "" {
		return tok, nil
	}
	email := conf.Cloud18GitUser
	password := conf.GetDecryptedValue("cloud18-gitlab-password")
	if email == "" || password == "" {
		return "", errors.New("this instance keeps no Cloud18 account and password: register it again through Cloud18 (Cloud18 settings, Register)")
	}
	// no lock across the login (network): two reports at once may both log in, harmless
	tok, err := regtestRealmLogin(conf, email, password)
	switch {
	case errors.Is(err, config.ErrCloud18BadCredentials):
		return "", fmt.Errorf("Cloud18 refused the password kept for %s at registration (changed or account disabled): register this instance again through Cloud18", email)
	case errors.Is(err, config.ErrCloud18SecondFactor):
		return "", fmt.Errorf("the Cloud18 login of %s needs a second factor, which an unattended report cannot give: register with an account without a second factor to report", email)
	case errors.Is(err, config.ErrCloud18AccountNotReady):
		return "", fmt.Errorf("Cloud18 login of %s: %w", email, err)
	case err != nil:
		return "", fmt.Errorf("Cloud18 login of %s failed: %w", email, err)
	case tok == "":
		return "", fmt.Errorf("Cloud18 login of %s gave no GitLab token", email)
	}
	repman.regtestReportAuth.keep(tok, time.Now().Add(regtestRealmTokenLifetime))
	return tok, nil
}

// regtestReportFailed opens the report state (GWARN030) and logs the reason once, when it changes.
func (repman *ReplicationManager) regtestReportFailed(cl *cluster.Cluster, err error) {
	if repman.regtestReportAuth.failed(err.Error()) {
		cl.LogModulePrintf(cl.Conf.Verbose, config.ConstLogModGeneral, config.LvlWarn, "TEST : regtest results not reported: %s", err)
	}
}

// produceRegtestReportState keeps GWARN030 open while the last report failed.
func (repman *ReplicationManager) produceRegtestReportState() {
	why := repman.regtestReportAuth.lastFailure()
	if why == "" {
		return
	}
	repman.SetState(regtestReportStateKey, state.State{
		ErrType: "WARNING",
		ErrKey:  regtestReportStateKey,
		ErrDesc: fmt.Sprintf(config.GlobalError[regtestReportStateKey], why),
		ErrFrom: "REPMAN",
	})
}
