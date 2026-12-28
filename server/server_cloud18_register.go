// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package server

import (
	"encoding/json"
	"errors"
	"regexp"
	"strings"
	"time"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/githelper"
)

// Registration through Cloud18 (#2159), declarative, the same logic the GitLab registration had,
// against Cloud18: the admin's Cloud18 email and password give, through GitLab's own Cloud18 login
// (config.Cloud18GitLabLogin), the person's GitLab token; with it only, repman declares the
// instance in GitLab: the domain group (created, or the person must be a member), the config and
// pull projects (GitLab refusing an existing path is the URI's uniqueness), one project token per
// project. No account yet: the realm's sign-up (config.Cloud18SignUp), the person confirms the
// email (and chooses the password there) and registers again. That GitLab token is never stored;
// the account's user and password of a successful registration are kept in the config, encrypted
// with the instance key (keepCloud18Account), so the instance registers again by itself when GitLab
// refuses its git token (server_cloud18_reregister.go). The business side (subscription, billing,
// chat user) is the BO's, from GitLab. No CRM call, no browser.

const (
	// RegStateVerify: the Cloud18 account waits for its email confirmation (sign-up done)
	RegStateVerify = "verify"
	// RegStateCredentials: Cloud18 refused the email and password
	RegStateCredentials = "credentials"
	// RegStateTaken: the URI belongs to another instance
	RegStateTaken = "taken"
)

// cloud18RegisterResult is the status result of a registration through Cloud18.
type cloud18RegisterResult struct {
	URI      string `json:"uri,omitempty"`
	User     string `json:"user,omitempty"`
	Reattach bool   `json:"reconnect,omitempty"`
}

func (repman *ReplicationManager) setRegStatus(state, message string, r cloud18RegisterResult) {
	b, _ := json.Marshal(r)
	repman.RegStatus.set(state, message, b)
	repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Cloud18 registration: %s", message)
}

// errURITaken: the URI's project exists with a configuration this instance cannot read.
var errURITaken = errors.New("taken")

// encryptedValueRe finds an encrypted value of a saved config.
var encryptedValueRe = regexp.MustCompile(`hash_[0-9a-fA-F]{34,}`)

// cloud18ProjectOwnedHere says whether an existing config project is this instance's (or a
// peer's): its saved config holds no encrypted value yet (a registration that did not finish),
// or this instance's encryption key decrypts them (config.OwnsEncryptedValues).
func (repman *ReplicationManager) cloud18ProjectOwnedHere(conf *config.Config, glToken string, projectID int) (bool, error) {
	data, err := githelper.GitLabProjectFile(glToken, true, projectID, "default.toml")
	if err != nil {
		return false, err
	}
	values := encryptedValueRe.FindAllString(string(data), 20)
	if len(values) == 0 {
		return true, nil
	}
	return conf.OwnsEncryptedValues(values), nil
}

// cloud18Register runs a registration through Cloud18 for the URI domain.subdomain.zone with the
// admin's Cloud18 email and password, reporting each step in RegStatus. signUp, when given, creates
// the Cloud18 account if the realm does not know the email. It returns the final registration state
// and the error of the Cloud18 login when the login itself failed (nil once the realm accepted
// the email and password): the automatic re-registration tells a refused password from an outage.
func (repman *ReplicationManager) cloud18Register(domain, subdomain, zone, plan, email, password string, signUp *config.Cloud18SignUpForm) (string, error) {
	uri := domain + "." + subdomain + "." + zone
	res := cloud18RegisterResult{URI: uri, User: email}
	conf := repman.Conf

	// a registered instance registers again only under its own URI (a reconnect): another URI
	// would switch its settings and tokens but not its config repository's clone (git refused,
	// the config no longer leaves the instance)
	if current := repman.registeredInstanceURI(); conf.Cloud18 && current != "" && current != uri {
		repman.setRegStatus(RegStateError, "this replication-manager is registered as "+current+": unregister it first to register it as "+uri, res)
		return RegStateError, nil
	}

	// 1. the GitLab token of the Cloud18 account, GitLab logging the person in with Cloud18
	glToken, err := conf.Cloud18GitLabLogin(email, password)
	switch {
	case errors.Is(err, config.ErrCloud18AccountNotReady):
		repman.setRegStatus(RegStateVerify, err.Error()+", then register again with that password", res)
		return RegStateVerify, err
	case errors.Is(err, config.ErrCloud18BadCredentials) && signUp != nil:
		signUp.Email = email
		err = conf.Cloud18SignUp(*signUp)
		if errors.Is(err, config.ErrCloud18AccountExists) {
			repman.setRegStatus(RegStateCredentials, "a Cloud18 account exists for "+email+": the password is wrong (reset it on the Cloud18 login page)", res)
			return RegStateCredentials, config.ErrCloud18BadCredentials
		}
		if err != nil {
			repman.setRegStatus(RegStateError, err.Error(), res)
			return RegStateError, err
		}
		repman.setRegStatus(RegStateVerify, "Cloud18 account created for "+email+": confirm the email Cloud18 sent (its link lets you choose your password), then register again with that password", res)
		return RegStateVerify, config.ErrCloud18AccountNotReady
	case errors.Is(err, config.ErrCloud18BadCredentials):
		repman.setRegStatus(RegStateCredentials, "Cloud18 refused the email and password of "+email+" (no account yet: register with the account details to create it)", res)
		return RegStateCredentials, err
	case err != nil:
		repman.setRegStatus(RegStateError, "Cloud18 login: "+err.Error(), res)
		return RegStateError, err
	}
	if repman.cloud18Declare(conf, glToken, domain, subdomain, zone, plan, res) != RegStateOK {
		return repman.regState(), nil
	}
	var notes []string
	// the account's user and password, encrypted with the instance key, through the same save
	// path as when they are written in the config: the instance registers again by itself with
	// them when GitLab refuses its git token (cloud18Reregister)
	if err := repman.keepCloud18Account(conf, password); err != nil {
		notes = append(notes, "the Cloud18 password was not kept ("+err.Error()+"): this instance cannot register again by itself")
	}
	// saved at once, before the login below (its retries take up to a minute and a half): a
	// restart in between kept no password on a standby (#2528)
	repman.saveCloud18Registration(conf)
	// the Cloud18 login, with the password just given: the S3 SSO storages and the Cloud18 vault
	// use it from now on. A realm out of reach is asked again a few times, and a login not made is
	// said in the registration's result, not only in the log
	if err := repman.keepCloud18LoginAtRegistration(conf, email, password); err != nil {
		notes = append(notes, "the Cloud18 login was not made ("+err.Error()+"): register again under the same URI to make it")
	}
	if len(notes) > 0 {
		_, msg, _ := repman.RegStatus.snapshot()
		repman.setRegStatus(RegStateOK, msg+"; "+strings.Join(notes, "; "), res)
	}
	return RegStateOK, nil
}

// cloud18RegistrationLoginWaits are the waits before asking the realm again for the login a
// registration makes, when it did not answer (out of reach, 5xx); tests shorten them.
var cloud18RegistrationLoginWaits = []time.Duration{5 * time.Second, 20 * time.Second, time.Minute}

// keepCloud18LoginAtRegistration makes the Cloud18 login with the registration's email and
// password (config.KeepCloud18Login), asking the realm again after each wait while it does not
// answer; a refusal is final at once.
func (repman *ReplicationManager) keepCloud18LoginAtRegistration(conf *config.Config, email, password string) error {
	err := conf.KeepCloud18Login(email, password)
	for _, wait := range cloud18RegistrationLoginWaits {
		if err == nil || errors.Is(err, config.ErrCloud18Refused) {
			break
		}
		repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModGeneral, config.LvlWarn, "register: the Cloud18 login not made yet, asked again in %s: %s", wait, err)
		time.Sleep(wait)
		err = conf.KeepCloud18Login(email, password)
	}
	return err
}

// regState is the current registration state.
func (repman *ReplicationManager) regState() string {
	state, _, _ := repman.RegStatus.snapshot()
	return state
}

// cloud18Declare declares the instance in GitLab with the person's GitLab token (used for these
// calls only, never kept): the domain group, the config and pull projects (an existing one must be
// this instance's: a reconnect), one project token per project, then the settings. It returns the
// final registration state. conf is the config being built: at start InitGitConfig runs on the
// config that replaces repman.Conf afterwards, so nothing may be written to repman.Conf here.
func (repman *ReplicationManager) cloud18Declare(conf *config.Config, glToken, domain, subdomain, zone, plan string, res cloud18RegisterResult) string {
	uri := domain + "." + subdomain + "." + zone
	user, err := githelper.GitLabTokenUser(glToken)
	if err != nil {
		repman.setRegStatus(RegStateError, "GitLab user: "+err.Error(), res)
		return repman.regState()
	}
	res.User = user.Email

	// 3. the domain, then the two projects: an existing one must be this instance's (reconnect)
	groupID, err := githelper.GitLabEnsureDomainGroup(glToken, domain, user.ID)
	if err != nil {
		state := RegStateError
		if errors.Is(err, githelper.ErrNotDomainMember) {
			state = RegStateTaken
		}
		if errors.Is(err, githelper.ErrNotDomainMaintainer) {
			state = RegStateCredentials
		}
		repman.setRegStatus(state, "domain "+domain+": "+err.Error(), res)
		return repman.regState()
	}
	name := subdomain + "-" + zone
	mainID, mainTaken, err := githelper.GitLabCreateProjectIn(glToken, groupID, domain, name)
	if err != nil {
		repman.setRegStatus(RegStateError, err.Error(), res)
		return repman.regState()
	}
	if mainTaken {
		owned, err := repman.cloud18ProjectOwnedHere(conf, glToken, mainID)
		if err != nil {
			repman.setRegStatus(RegStateError, "the existing repository of "+uri+" cannot be read: "+err.Error(), res)
			return repman.regState()
		}
		if !owned {
			repman.setRegStatus(RegStateTaken, uri+" is already registered by another replication-manager (its configuration is not encrypted with this instance's key): choose another URI", res)
			return repman.regState()
		}
		res.Reattach = true
	}
	pullID, _, err := githelper.GitLabCreateProjectIn(glToken, groupID, domain, name+"-pull")
	if err != nil {
		repman.setRegStatus(RegStateError, err.Error(), res)
		return repman.regState()
	}

	// 4. the instance's own project tokens: the only GitLab credentials it keeps
	// one name per instance, as GetInstancePATName (its arbitration unique id): peers of an HA pair
	// share the URI and must never revoke each other's tokens
	tokenName := "replication-manager " + config.InstancePATName(domain, subdomain, zone, conf.ArbitrationSasUniqueId)
	expires := time.Now().Add(config.Cloud18GitTokenLifetime)
	mainTok, err := githelper.GitLabCreateProjectToken(glToken, mainID, tokenName, expires)
	if err != nil {
		repman.setRegStatus(RegStateError, "project token: "+err.Error(), res)
		return repman.regState()
	}
	pullTok, err := githelper.GitLabCreateProjectToken(glToken, pullID, tokenName, expires)
	if err != nil {
		repman.setRegStatus(RegStateError, "pull project token: "+err.Error(), res)
		return repman.regState()
	}
	// a reconnect or a migration replaces the instance's previous tokens, once the new ones exist:
	// never a pile of them, never none
	githelper.GitLabRevokeProjectTokens(glToken, mainID, tokenName, mainTok.ID)
	githelper.GitLabRevokeProjectTokens(glToken, pullID, tokenName, pullTok.ID)
	glToken = ""

	conf.Cloud18Domain, conf.Cloud18SubDomain, conf.Cloud18SubDomainZone = domain, subdomain, zone
	conf.Cloud18GitUser = user.Email
	if conf.Cloud18GitUser == "" {
		conf.Cloud18GitUser = user.Username
	}
	if plan != "" {
		conf.Cloud18SubscriptionPlan = plan
	}
	conf.Cloud18GitProjectID, conf.Cloud18GitPullProjectID = mainID, pullID
	conf.SetDynamicFlag("cloud18-git-project-id", mainID)
	conf.SetDynamicFlag("cloud18-git-pull-project-id", pullID)
	end := mainTok.ExpiresAt
	if end == "" {
		end = expires.Format("2006-01-02")
	}
	conf.Cloud18, conf.Cloud18Unregister = true, false
	conf.SetDynamicFlag("cloud18-unregister", false)
	repman.keepCloud18GitTokens(conf, mainTok.Token, pullTok.Token, end)
	conf.ClearCloud18GitTokenLost()
	if err := repman.InitGitConfig(conf); err != nil {
		repman.setRegStatus(RegStateError, "registered, the config repository not reached: "+err.Error(), res)
		return repman.regState()
	}
	repman.cloud18PasswordRefused.Store(false)
	// saved at once on both instances of a pair: the standby never runs the config save gate, a
	// registration only marked for save was lost at its next restart (#2528)
	repman.saveCloud18Registration(conf)
	if repman.registerPushesConfig(conf) {
		// the reset cloud18-unregister reaches GitLab now, not at the next periodic push
		repman.ConfigManager.GitPush(conf, repman.ClusterList, false)
	}
	msg := "registered " + uri + " as " + conf.Cloud18GitUser
	if res.Reattach {
		msg = "reconnected to " + uri + " as " + conf.Cloud18GitUser
	}
	repman.setRegStatus(RegStateOK, msg, res)
	return RegStateOK
}

// registerPushesConfig: a registration pushes the config at once on the active repman only. A
// standby never pushes and never overwrites the config repository, also when it registers again by
// itself after GitLab refused its token (its daily token check): it keeps its new tokens and pulls
// the active's config with them; the active pushes. Same rule as the periodic and the final push.
func (repman *ReplicationManager) registerPushesConfig(conf *config.Config) bool {
	return repman.ConfigManager != nil && conf == repman.Conf && repman.Status == ConstMonitorActif
}

// rotateCloud18GitTokens renews the project tokens of an instance registered through Cloud18 when
// they end soon (or force). A token GitLab refuses makes the instance register again through the
// Cloud18 realm (cloud18Reregister); GWARN022 only when a person is needed.
func (repman *ReplicationManager) rotateCloud18GitTokens(conf *config.Config, force bool) error {
	if conf.Cloud18 && !conf.Cloud18GitProjects() {
		return repman.rotateCloud18PersonalToken(conf)
	}
	if !conf.Cloud18GitProjects() || (!force && !conf.Cloud18GitTokensDue(time.Now())) {
		return nil
	}
	if !repman.cloud18GitRotating.CompareAndSwap(false, true) {
		return nil
	}
	defer repman.cloud18GitRotating.Store(false)
	err := conf.RotateCloud18GitTokens(time.Now())
	// what GitLab gave (both, or a new main token with the old pull one) through the one writer
	repman.keepCloud18GitTokens(conf, conf.GetDecryptedValue("git-acces-token"), conf.GetDecryptedValue("git-pull-access-token"), conf.Cloud18GitTokenExpires)
	if errors.Is(err, config.ErrCloud18GitTokenLost) && repman.cloud18Reregister(conf, err) {
		return nil
	}
	if err != nil {
		repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModGit, config.LvlErr, "Cloud18 git tokens not renewed: %s", err)
		repman.saveCloud18Registration(conf)
		return err
	}
	repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModGit, config.LvlInfo, "Cloud18 git tokens renewed until %s", conf.Cloud18GitTokenExpires)
	repman.saveCloud18Registration(conf)
	return nil
}

// rotateCloud18PersonalToken renews the personal token of an instance registered with the GitLab
// password, with itself (#2159): its git never depends on the password grant GitLab ends. A
// refused token makes the instance register again through the Cloud18 realm with its user and
// password (cloud18Reregister: the reconnect gives it project tokens), never through the password
// grant.
func (repman *ReplicationManager) rotateCloud18PersonalToken(conf *config.Config) error {
	// one renewal at a time, personal or project tokens: the flag is shared on purpose
	if !repman.cloud18GitRotating.CompareAndSwap(false, true) {
		return nil
	}
	defer repman.cloud18GitRotating.Store(false)
	rotated, err := conf.RotateCloud18PersonalToken(time.Now())
	if err != nil {
		repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModGit, config.LvlWarn, "Cloud18 personal git token not renewed: %s", err)
		if errors.Is(err, config.ErrCloud18GitTokenLost) && repman.cloud18Reregister(conf, err) {
			return nil
		}
		return err
	}
	if rotated {
		repman.keepGitAccessToken(conf, conf.GetDecryptedValue("git-acces-token"))
		repman.shareCloud18Registration(conf)
		repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModGit, config.LvlInfo, "Cloud18 personal git token renewed by itself until %s", conf.Cloud18GitTokenExpires)
		repman.saveCloud18Registration(conf)
	}
	return nil
}

// saveCloud18Registration saves at once a registration or a token GitLab just renewed: the old
// token is already revoked, a crash before the save would leave the instance with a dead token.
// Synchronous on the running config, on the active and on the standby alike: the config save
// gate runs on the active only, so a standby whose registration were only marked for save would
// lose it at its next restart (#2528).
// The save is also marked (repman.Save): on the active the gate saves again, a retry of a failed
// or skipped (stopping) synchronous save.
func (repman *ReplicationManager) saveCloud18Registration(conf *config.Config) {
	if conf == repman.Conf && repman.ConfigManager != nil {
		repman.ConfigManager.SaveConfig(repman, true)
	}
	repman.Save()
}

// cloud18TokenRenewalDelay: the first renewal check after start, once the config is the running one.
var cloud18TokenRenewalDelay = 2 * time.Minute

// cloud18TokenRenewals renews the instance's Cloud18 git tokens (personal or project ones) shortly
// after start and then daily, on the running config, each renewal saved at once (#2159). Not at
// start inside InitGitConfig, which works on the config being built.
func (repman *ReplicationManager) cloud18TokenRenewals() {
	time.Sleep(cloud18TokenRenewalDelay)
	for {
		if repman.exit.Load() {
			return
		}
		if repman.Conf.Cloud18 {
			repman.rotateCloud18GitTokens(repman.Conf, false)
		}
		for i := 0; i < 24*60 && !repman.exit.Load(); i++ {
			time.Sleep(time.Minute)
		}
	}
}
