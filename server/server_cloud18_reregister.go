// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package server

import (
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/config/credstore"
)

// The automatic re-registration (CLOUD18_REGISTRATION.md "Register again by itself"). A successful
// Register keeps the account's user (cloud18-gitlab-user) and password (cloud18-gitlab-password,
// a server secret: encrypted with the instance key, F9; json:"-", never logged, F10). When GitLab
// refuses the instance's git token (401/403, at a push or a renewal), the instance runs the Register
// button's path with them under its own URI (cloud18Register: the realm's login, the GitLab token
// the realm brokers for that person, the reconnect, the new project tokens through
// keepCloud18GitTokens), then the push is tried again. Never GitLab's own password grant. An
// instance registered the old way (its password in the config, a personal token) goes the same
// way: the reconnect converts it to project tokens. Only a refused password (changed, account
// disabled), or no password kept, asks a person (GWARN022).

const (
	// cloud18ReregisterRefusedWait: after a refusal (the realm refused the password, or the
	// reconnect needs a person) no new attempt before this: no loop that could lock the account.
	cloud18ReregisterRefusedWait = 24 * time.Hour
	// cloud18ReregisterRetry: after an attempt without an answer (the realm or GitLab out of
	// reach) the next refused push tries again, at most this often.
	cloud18ReregisterRetry = 5 * time.Minute
)

// cloud18Rereg is the state of the automatic re-registration.
type cloud18Rereg struct {
	running   atomic.Bool // one attempt at a time
	mu        sync.Mutex
	lastTry   time.Time // the last attempt
	refusedAt time.Time // the last refusal: no attempt before cloud18ReregisterRefusedWait
	person    string    // why a person must register again (GWARN022), "" when none is needed
}

// personNeeded is GWARN022's reason, "" when no person is asked.
func (r *cloud18Rereg) personNeeded() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.person
}

func (r *cloud18Rereg) askPerson(why string, refused bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.person = why
	if refused {
		r.refusedAt = time.Now()
	}
}

// reset: a registration succeeded (by a person or by itself) or the instance unregistered.
func (r *cloud18Rereg) reset() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.person, r.refusedAt, r.lastTry = "", time.Time{}, time.Time{}
}

// mayTry says whether an attempt may start now (no refusal within 24 h, no attempt within 5
// minutes) and records it.
func (r *cloud18Rereg) mayTry(now time.Time) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.refusedAt.IsZero() && now.Sub(r.refusedAt) < cloud18ReregisterRefusedWait {
		return false
	}
	if !r.lastTry.IsZero() && now.Sub(r.lastTry) < cloud18ReregisterRetry {
		return false
	}
	r.lastTry = now
	return true
}

// keepCloud18Account keeps the password of a successful register or reconnect in the config
// (cloud18-gitlab-password), the user being kept by the registration (cloud18-gitlab-user): the
// same write as a password set in the global settings (the server's credential chain, then every
// cluster), encrypted with the instance key wherever it is saved. A new password ends a refusal of
// the previous one.
func (repman *ReplicationManager) keepCloud18Account(conf *config.Config, password string) error {
	repman.cloud18Rereg.reset()
	if password == "" {
		return nil
	}
	if conf != repman.Conf {
		conf.Cloud18GitPassword = password
		conf.Secrets.Set("cloud18-gitlab-password", config.Secret{Value: password})
		return nil
	}
	err := repman.SetServerSecret("cloud18-gitlab-password", password)
	if err != nil && !errors.Is(err, errServerSecretNotPersisted) {
		return err
	}
	conf.Cloud18GitPassword = password
	// held in the running config's secrets as well, whatever the credential chain did with it (on a
	// standby the save that follows found none and wrote none)
	conf.Secrets.Set("cloud18-gitlab-password", config.Secret{Value: password})
	// a dynamic secret, written encrypted in default.toml by every save (keepGitAccessToken's
	// pattern): found by the lab gate, a standby restarted after its registration read no password
	// (GWARN022, registered without its Cloud18 login) although the server's versioned file held it
	// (a password set by a file under /etc stays that file's: SaveDynamic skips immutable keys)
	conf.SetDynamicFlag("cloud18-gitlab-password", conf.EncryptSecretValue(password))
	if err != nil {
		repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModGeneral, config.LvlWarn, "Cloud18: the account's password is kept but %s", err)
	}
	return nil
}

// eraseCloud18Account erases the user and password the registration kept (unregister): the
// password's current value becomes empty and its older versions are dropped from the server's
// file.
func (repman *ReplicationManager) eraseCloud18Account(conf *config.Config) {
	repman.cloud18Rereg.reset()
	if conf == repman.Conf {
		repman.serverSecrets.setMu.Lock()
		err := repman.setServerSecretLocked("cloud18-gitlab-password", "")
		if err == nil || errors.Is(err, errServerSecretNotPersisted) {
			if _, after := repman.serverVersionStore().Prune("cloud18-gitlab-password", false, func(versions []credstore.FileVersion) []credstore.FileVersion {
				return versions[len(versions)-1:]
			}); after > 0 {
				err = repman.writeServerSecretFile()
			}
		}
		repman.serverSecrets.setMu.Unlock()
		if err != nil {
			repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModGeneral, config.LvlWarn, "Cloud18: the account's password not erased from the credential stores: %s", err)
		}
	}
	conf.Cloud18GitPassword = ""
	conf.Secrets.Set("cloud18-gitlab-password", config.Secret{})
	// the dynamic secret keepCloud18Account marked: never written back by the next save
	conf.DeleteDynamicFlag("cloud18-gitlab-password")
	conf.Cloud18GitUser = ""
}

// cloud18Reregister registers the instance again through the Cloud18 realm after GitLab refused its
// git token (cause): Register's path (cloud18Register) with the kept user and password under the
// instance's own URI, plan unchanged, no sign-up. True when registered again (the new project
// tokens are in force and the push was tried again). One attempt at a time; none within 24 hours
// of a refusal; after an attempt without an answer, the next refused push tries again at most every
// 5 minutes. GWARN022 when a person is needed: no password kept, the realm refused it, the
// reconnect refused (URI or domain), or the switch off.
func (repman *ReplicationManager) cloud18Reregister(conf *config.Config, cause error) bool {
	r := &repman.cloud18Rereg
	if conf != repman.Conf || !conf.Cloud18 {
		return false
	}
	const lost = "GitLab refuses its git token"
	if !conf.Cloud18AutoReregister {
		r.askPerson(lost+" (automatic re-registration off: cloud18-auto-reregister)", false)
		return false
	}
	user, password, ok := conf.Cloud18RegisteredAccount()
	if !ok {
		r.askPerson(lost+" and no Cloud18 password is kept (registered before Register kept it): register again once under the same URI, it is kept from then on", false)
		return false
	}
	uri := repman.registeredInstanceURI()
	if uri == "" {
		r.askPerson(lost+" and its Cloud18 URI is incomplete", false)
		return false
	}
	if !r.running.CompareAndSwap(false, true) {
		return false
	}
	defer r.running.Store(false)
	if state, _, _ := repman.RegStatus.snapshot(); state == RegStatePending {
		return false // a person's registration runs: one at a time
	}
	if !r.mayTry(time.Now()) {
		return false
	}
	repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModGeneral, config.LvlWarn, "Cloud18: %s (%s): registering %s again through Cloud18 as %s", lost, cause, uri, user)
	repman.RegStatus.set(RegStatePending, "automatic re-registration of "+uri+": "+lost, nil)
	state, loginErr := repman.cloud18Register(conf.Cloud18Domain, conf.Cloud18SubDomain, conf.Cloud18SubDomainZone, "", user, password, nil)
	_, msg, _ := repman.RegStatus.snapshot()
	switch {
	case state == RegStateOK:
		repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModGeneral, config.LvlWarn, "Cloud18: registered again by itself: %s", msg)
		return true
	case cloud18LoginRefused(loginErr):
		r.askPerson("Cloud18 refused the password kept for "+user+" (changed, or the account disabled): "+msg, true)
	case loginErr == nil && (state == RegStateTaken || state == RegStateCredentials || state == RegStateVerify):
		r.askPerson("the automatic re-registration was refused: "+msg, true)
	}
	repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModGeneral, config.LvlWarn, "Cloud18: not registered again by itself (%s): %s", state, msg)
	return false
}

// cloud18LoginRefused: the realm refused the account's login (a definitive answer), not an outage.
func cloud18LoginRefused(err error) bool {
	return errors.Is(err, config.ErrCloud18BadCredentials) || errors.Is(err, config.ErrCloud18AccountNotReady) ||
		errors.Is(err, config.ErrCloud18SecondFactor) || errors.Is(err, config.ErrCloud18Refused)
}
