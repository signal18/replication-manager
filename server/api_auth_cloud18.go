// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package server

import (
	"crypto/subtle"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	jwt "github.com/golang-jwt/jwt/v5"
	"github.com/golang-jwt/jwt/v5/request"
	"github.com/gorilla/mux"
	"github.com/signal18/replication-manager/config"
)

// Sign in with Cloud18 (#2185): on a partner repman with a public address (config.Cloud18SSO), the
// browser signs in at the Cloud18 realm and comes back here; the realm's session signs the person in
// on every other partner. Only the browser, this repman and the realm: no repman calls another.
// No token ever travels in an address: the dashboard gets a one-time code and trades it for the
// session. See doc/implementation/cluster/CLOUD18_SSO.md.

const (
	cloud18SSOPendingTTL = 5 * time.Minute  // a sign-in started and not finished
	cloud18SSOCodeTTL    = 60 * time.Second // the one-time code the dashboard trades for the session
	cloud18SSOMax        = 1024             // per store (F4): new sign-ins refused / oldest code out at it
	// cloud18SSOCookie ties a sign-in to the browser that started it (login CSRF: a callback URL
	// of someone else's sign-in, opened in a victim's browser, finds no matching cookie)
	cloud18SSOCookie = "repman_cloud18_sso"
)

// cloud18SSOReasons are the only reasons the login page shows (never free text from the address).
const (
	cloud18SSOExpired = "expired" // the sign-in expired, or was not started in this browser
	cloud18SSORefused = "refused" // the realm did not sign the person in
	cloud18SSOToken   = "token"   // the realm token was refused
	cloud18SSOBusy    = "busy"    // too many sign-ins in progress
	cloud18SSOFailed  = "failed"  // no session could be opened
)

type cloud18SSOPending struct {
	verifier string
	nonce    string // the value of the browser's cloud18SSOCookie
	silent   bool   // a silent check (prompt=none): no realm session is not a failure
	expires  time.Time
}

type cloud18SSOCode struct {
	jwt, user string
	expires   time.Time
}

var cloud18SSO = struct {
	sync.Mutex
	pending map[string]cloud18SSOPending // state -> PKCE verifier
	codes   map[string]cloud18SSOCode    // one-time code -> session
}{pending: map[string]cloud18SSOPending{}, codes: map[string]cloud18SSOCode{}}

// pruneCloud18SSOLocked drops the ended entries (cloud18SSO held). Sign-ins in progress are never
// dropped before their end: at the bound, a new start is refused instead (cloud18SSOBusy), and the
// oldest one-time code makes room for a new one.
func pruneCloud18SSOLocked(now time.Time) {
	for k, p := range cloud18SSO.pending {
		if !now.Before(p.expires) {
			delete(cloud18SSO.pending, k)
		}
	}
	for k, c := range cloud18SSO.codes {
		if !now.Before(c.expires) {
			delete(cloud18SSO.codes, k)
		}
	}
	if len(cloud18SSO.codes) >= cloud18SSOMax {
		oldest := ""
		for k, c := range cloud18SSO.codes {
			if oldest == "" || c.expires.Before(cloud18SSO.codes[oldest].expires) {
				oldest = k
			}
		}
		delete(cloud18SSO.codes, oldest)
	}
}

// cloud18SSOFail sends the browser back to the login page with one of the fixed reasons (the detail
// goes to the security log only).
func (repman *ReplicationManager) cloud18SSOFail(w http.ResponseWriter, r *http.Request, public, reason, detail string) {
	repman.logCloud18Refusal("api_auth_failure", "cloud18-sso", r.RemoteAddr, "Sign in with Cloud18: "+reason+": "+detail)
	clearCloud18SSOCookie(w)
	http.Redirect(w, r, public+"/login?cloud18_error="+url.QueryEscape(reason), http.StatusFound)
}

func clearCloud18SSOCookie(w http.ResponseWriter) {
	http.SetCookie(w, &http.Cookie{Name: cloud18SSOCookie, Value: "", Path: "/api/auth/cloud18", MaxAge: -1, HttpOnly: true, Secure: true, SameSite: http.SameSiteLaxMode})
}

// handlerMuxCloud18SSO says whether the login page offers Sign in with Cloud18.
// @Summary Sign in with Cloud18: offered or not
// @Description On a partner repman with a public address (cloud18 on, plan partner, a public https api-public-url, cloud18-sso-login on), the login page offers Sign in with Cloud18 (#2185). Public.
// @Tags Auth
// @Produce json
// @Success 200 {object} map[string]interface{} "enabled, cloud18Only (the user and password form only in the admin zone), idpLabel (the text of the partner's identity provider button, cloud18-login-idp, when set), and the reason when it is not enabled"
// @Router /api/auth/cloud18 [get]
func (repman *ReplicationManager) handlerMuxCloud18SSO(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	_, err := repman.Conf.Cloud18SSO()
	// cloud18Only: the user and password form is the admin zone's only (Cloud18LoginRequired, #2262)
	out := map[string]interface{}{"enabled": err == nil, "cloud18Only": repman.Conf.Cloud18LoginRequired()}
	if err != nil {
		out["reason"] = err.Error()
	} else if label := repman.Conf.Cloud18LoginIdpButton(); label != "" {
		// the partner's identity provider (cloud18-login-idp): one more button, start?idp=1
		out["idpLabel"] = label
	}
	repman.jsonResponse(out, w)
}

// handlerMuxCloud18SSOStart starts the browser sign-in: a state and a PKCE verifier kept here, the
// browser sent to the realm: to sign in (login_hint: the email already typed on the login page),
// silently (silent=1: the login page's check on opening, no page shown), to sign up (signup=1), or
// straight to the partner's identity provider (idp=1, cloud18-login-idp: kc_idp_hint).
// @Summary Sign in with Cloud18: start
// @Description Redirects the browser to the Cloud18 realm's sign-in (login_hint), silent check (silent=1), sign-up (signup=1) or straight to the partner's identity provider (idp=1: kc_idp_hint, the cloud18-login-idp alias; the realm's own sign-in when the instance has none), back to /api/auth/cloud18/callback (#2185). Public.
// @Tags Auth
// @Param login_hint query string false "the email typed on the login page, prefilled on the realm's page"
// @Param silent query string false "1: sign in only if the person has a realm session, nothing shown"
// @Param signup query string false "1: the realm's sign-up form"
// @Param idp query string false "1: straight to the partner's identity provider of this instance (cloud18-login-idp)"
// @Success 302 {string} string "to the realm, or back to /login?cloud18_error= when it cannot start"
// @Router /api/auth/cloud18/start [get]
func (repman *ReplicationManager) handlerMuxCloud18SSOStart(w http.ResponseWriter, r *http.Request) {
	// every failure goes back to the login page with its reason, never a bare error page: on a
	// Cloud18-only instance the login page comes here first, and its admin zone link must stay (#2262)
	public, err := repman.Conf.Cloud18SSO()
	if err != nil {
		repman.cloud18SSOFail(w, r, "", cloud18SSOFailed, "not offered here: "+err.Error())
		return
	}
	state, err := newUpgradeID()
	if err != nil {
		repman.cloud18SSOFail(w, r, public, cloud18SSOFailed, "no random state")
		return
	}
	nonce, err := newUpgradeID()
	if err != nil {
		repman.cloud18SSOFail(w, r, public, cloud18SSOFailed, "no random state")
		return
	}
	verifier, challenge, err := config.Cloud18PKCE()
	if err != nil {
		repman.cloud18SSOFail(w, r, public, cloud18SSOFailed, "no PKCE verifier")
		return
	}
	q := r.URL.Query()
	mode := config.Cloud18SSOMode{Hint: q.Get("login_hint"), Silent: q.Get("silent") == "1", SignUp: q.Get("signup") == "1"}
	if len(mode.Hint) > 254 || !strings.Contains(mode.Hint, "@") {
		mode.Hint = "" // an email only: an internal name means nothing to the realm
	}
	if q.Get("idp") == "1" && !mode.Silent && !mode.SignUp {
		// the alias is the instance's own, never one from the address; none: the realm's sign-in
		mode.IdP = repman.Conf.Cloud18LoginIdpAlias()
	}
	target, err := repman.Conf.Cloud18SSOAuthorizeURL(public, state, challenge, mode)
	if err != nil {
		repman.cloud18SSOFail(w, r, public, cloud18SSOFailed, err.Error())
		return
	}
	now := time.Now()
	cloud18SSO.Lock()
	pruneCloud18SSOLocked(now)
	if len(cloud18SSO.pending) >= cloud18SSOMax {
		cloud18SSO.Unlock()
		repman.cloud18SSOFail(w, r, public, cloud18SSOBusy, "too many sign-ins in progress")
		return
	}
	cloud18SSO.pending[state] = cloud18SSOPending{verifier: verifier, nonce: nonce, silent: mode.Silent && !mode.SignUp, expires: now.Add(cloud18SSOPendingTTL)}
	cloud18SSO.Unlock()
	// Lax: the realm's redirect back is a top-level GET, which carries it
	http.SetCookie(w, &http.Cookie{Name: cloud18SSOCookie, Value: nonce, Path: "/api/auth/cloud18", MaxAge: int(cloud18SSOPendingTTL.Seconds()),
		HttpOnly: true, Secure: true, SameSite: http.SameSiteLaxMode})
	http.Redirect(w, r, target, http.StatusFound)
}

// handlerMuxCloud18SSOCallback finishes the browser sign-in: the state must be one this repman
// started (once), the code is traded with its verifier, the realm token verified as any realm token
// (#2182), and the SSO session opened. The dashboard gets a one-time code, never the session.
// @Summary Sign in with Cloud18: the realm's answer
// @Description The realm sends the browser back here with a code; the session is opened and the browser sent to /login with a one-time code (#2185). Public.
// @Tags Auth
// @Param code query string true "authorization code"
// @Param state query string true "the state of /api/auth/cloud18/start"
// @Success 302 {string} string "to /login?cloud18=<one-time code>"
// @Router /api/auth/cloud18/callback [get]
func (repman *ReplicationManager) handlerMuxCloud18SSOCallback(w http.ResponseWriter, r *http.Request) {
	public, err := repman.Conf.Cloud18SSO()
	if err != nil {
		http.Error(w, "Sign in with Cloud18 is not offered here: "+err.Error(), http.StatusNotFound)
		return
	}
	q := r.URL.Query()
	now := time.Now()
	cloud18SSO.Lock()
	p, ok := cloud18SSO.pending[q.Get("state")]
	delete(cloud18SSO.pending, q.Get("state"))
	cloud18SSO.Unlock()
	if !ok || !now.Before(p.expires) {
		repman.cloud18SSOFail(w, r, public, cloud18SSOExpired, "unknown state")
		return
	}
	if c, err := r.Cookie(cloud18SSOCookie); err != nil || subtle.ConstantTimeCompare([]byte(c.Value), []byte(p.nonce)) != 1 {
		repman.cloud18SSOFail(w, r, public, cloud18SSOExpired, "the sign-in was not started in this browser")
		return
	}
	if e := q.Get("error"); e != "" {
		if p.silent && (e == "login_required" || e == "interaction_required" || e == "consent_required" || e == "account_selection_required") {
			// the silent check found no realm session: the login page shows its form, no failure
			clearCloud18SSOCookie(w)
			http.Redirect(w, r, public+"/login?cloud18_silent=none", http.StatusFound)
			return
		}
		repman.cloud18SSOFail(w, r, public, cloud18SSORefused, e)
		return
	}
	l, err := repman.Conf.Cloud18SSOExchange(public, q.Get("code"), p.verifier)
	if err != nil {
		repman.cloud18SSOFail(w, r, public, cloud18SSORefused, err.Error())
		return
	}
	u, err := repman.Conf.VerifyCloud18Token(l.Access)
	if err != nil {
		repman.cloud18SSOFail(w, r, public, cloud18SSOToken, err.Error())
		return
	}
	jwt, err := repman.issueCloud18Session(repman.cloud18SSOSessionInfo(u, ssoLogin{cloud18: l}.cloud18Claim(repman.Conf), l.Access), "", l.Refresh)
	if err != nil {
		repman.cloud18SSOFail(w, r, public, cloud18SSOFailed, err.Error())
		return
	}
	code, err := newUpgradeID()
	if err != nil {
		repman.cloud18SSOFail(w, r, public, cloud18SSOFailed, err.Error())
		return
	}
	cloud18SSO.Lock()
	pruneCloud18SSOLocked(now)
	cloud18SSO.codes[code] = cloud18SSOCode{jwt: jwt, user: u.Email, expires: now.Add(cloud18SSOCodeTTL)}
	cloud18SSO.Unlock()
	clearCloud18SSOCookie(w)
	http.Redirect(w, r, public+"/login?cloud18="+code, http.StatusFound)
}

// handlerMuxCloud18SSOSession trades the one-time code of a browser sign-in for the session, once.
// @Summary Sign in with Cloud18: the session
// @Description Trades the one-time code the callback gave the dashboard for the session token, once, within 60 s (#2185). Public.
// @Tags Auth
// @Accept json
// @Produce json
// @Param body body object true "{\"code\": \"<one-time code>\"}"
// @Success 200 {object} map[string]interface{} "token, username, loginMethod cloud18"
// @Failure 401 {string} string "unknown, used or expired code"
// @Router /api/auth/cloud18/session [post]
func (repman *ReplicationManager) handlerMuxCloud18SSOSession(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	var body struct {
		Code string `json:"code"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&body); err != nil || body.Code == "" {
		http.Error(w, "no code", http.StatusBadRequest)
		return
	}
	now := time.Now()
	cloud18SSO.Lock()
	c, ok := cloud18SSO.codes[body.Code]
	delete(cloud18SSO.codes, body.Code)
	cloud18SSO.Unlock()
	if !ok || !now.Before(c.expires) {
		repman.logCloud18Refusal("api_auth_failure", "cloud18-sso", r.RemoteAddr, "Sign in with Cloud18: unknown, used or expired code")
		http.Error(w, "Sign in with Cloud18: the code is unknown, used or expired, sign in again", http.StatusUnauthorized)
		return
	}
	if repman.Conf.MonitoringLogAPILogin && !repman.isAPILoginSilenced(c.user) {
		repman.logSecurityEvent("api_login_success", c.user, r.RemoteAddr, "API login successful (Sign in with Cloud18)")
	}
	repman.jsonResponse(map[string]string{"token": c.jwt, "username": c.user, "loginMethod": "cloud18"}, w)
}

// cloud18SSOLogoutTarget is where the browser goes at logout: the realm's logout, back to this
// repman's login page (that page alone when Sign in with Cloud18 is off).
func (repman *ReplicationManager) cloud18SSOLogoutTarget() string {
	public, err := repman.Conf.Cloud18SSO()
	if err != nil {
		return "/login"
	}
	target, err := repman.Conf.Cloud18SSOLogoutURL(public)
	if err != nil {
		return public + "/login"
	}
	return target
}

// handlerMuxCloud18SSOLogout ends the person's Cloud18 session at the realm (every partner asks
// again) and comes back to this repman's login page. The dashboard dropped its sessions before.
// The dashboard calls the POST first (#2292); this is its fallback: the realm asks the person to
// confirm when its session is still open.
// @Summary Sign in with Cloud18: logout
// @Description Redirects the browser to the realm's logout, back to /login (#2185). Public.
// @Tags Auth
// @Success 302 {string} string "to the realm's logout"
// @Router /api/auth/cloud18/logout [get]
func (repman *ReplicationManager) handlerMuxCloud18SSOLogout(w http.ResponseWriter, r *http.Request) {
	http.Redirect(w, r, repman.cloud18SSOLogoutTarget(), http.StatusFound)
}

// handlerMuxCloud18SSOLogoutEnd ends the realm session of the request's Cloud18 session, server to
// server with its refresh token (#2292): without it, the realm's logout (no id token hint) stops on
// a confirmation page, and a person who leaves it stays signed in at the realm, so signed in again
// at the next visit. It never fails the logout: without a bearer, a session with no Cloud18 login,
// or a realm refusal, it answers the same address and the realm asks, as before.
// @Summary Sign in with Cloud18: end the realm session at logout
// @Description With the bearer of a Cloud18 session, ends its realm session (its refresh token) so the realm's logout asks nothing, and answers the realm's logout address for the browser (#2292). Without a bearer or a Cloud18 login, or when the realm refuses, the same address (the realm then asks the person to confirm). Public.
// @Tags Auth
// @Produce json
// @Param Authorization header string false "the session's bearer (Bearer <token>)"
// @Success 200 {object} map[string]interface{} "url: where the browser goes, ended: the realm session was ended"
// @Router /api/auth/cloud18/logout [post]
func (repman *ReplicationManager) handlerMuxCloud18SSOLogoutEnd(w http.ResponseWriter, r *http.Request) {
	ended := false
	if info, err := repman.cloud18LogoutSession(r); err == nil && info["Cloud18Login"] != "" {
		if err := repman.Conf.Cloud18LoginEnd(repman.Conf.GetDecryptedPassword("cloud18-login", info["Cloud18Login"])); err != nil {
			repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModGeneral, config.LvlWarn,
				"Cloud18 logout of %s: the realm session was not ended, the realm asks the person: %s", info["User"], err)
		} else {
			ended = true
		}
	}
	repman.jsonResponse(map[string]interface{}{"url": repman.cloud18SSOLogoutTarget(), "ended": ended}, w)
}

// cloud18SSOSessionInfo is the session of a Sign in with Cloud18 login: the person the realm token
// names (u), a Member, its Cloud18 login (the encrypted refresh token, loginClaim) and the realm
// token, encrypted. The callback and the resume after a restart (#2341) build it the same way.
func (repman *ReplicationManager) cloud18SSOSessionInfo(u config.Cloud18User, loginClaim, access string) interface{} {
	return struct {
		Name         string
		DisplayName  string `json:"display_name"`
		Role         string
		Password     string
		Email        string `json:"email"`
		Profile      string `json:"profile"`
		MeetUserID   string `json:"meet_user_id"`
		Chat         string `json:"chat"`
		Cloud18      string `json:"cloud18,omitempty"`
		Cloud18Token string `json:"cloud18_token"`
		cloud18Account
	}{u.Email, u.Name, "Member", "", u.Email, repman.Conf.OAuthProvider, "", chatNeedsPassword,
		loginClaim, repman.Conf.GetEncryptedString(access), cloud18AccountOf(u)}
}

// cloud18Account is the Cloud18 account a session carries from the realm token it was opened or
// resumed with (the plan, the credit balance in credits, 1 credit = 1 EUR, and its date, whether
// the person may go into debit and its limit in EUR): Vigie reads it. Absent claims are left out,
// and so is a debit the contract does not allow: in a session, "debit not allowed" and "the realm
// says nothing about debit" read the same, both "not allowed" (a rule that needs them apart reads
// the realm's current token, cloud18CurrentAccount, or keeps the flag as a string).
type cloud18Account struct {
	Cloud18Plan         string   `json:"cloud18_plan,omitempty"`
	Cloud18Credit       *float64 `json:"cloud18_credit,omitempty"`
	Cloud18CreditAt     string   `json:"cloud18_credit_at,omitempty"`
	Cloud18DebitAllowed bool     `json:"cloud18_debit_allowed,omitempty"`
	Cloud18DebitLimit   *float64 `json:"cloud18_debit_limit,omitempty"`
}

// cloud18AccountOf is the account of a verified realm token's person.
func cloud18AccountOf(u config.Cloud18User) cloud18Account {
	a := cloud18Account{Cloud18Plan: u.Plan, Cloud18Credit: u.Credit, Cloud18DebitAllowed: u.DebitAllowed, Cloud18DebitLimit: u.DebitLimit}
	if !u.CreditAt.IsZero() {
		a.Cloud18CreditAt = u.CreditAt.UTC().Format(time.RFC3339)
	}
	return a
}

// cloud18AccountRead is one read of a login's current account: done is closed once a and ok
// (and the person's email) are set.
type cloud18AccountRead struct {
	done  chan struct{}
	a     cloud18Account
	email string
	ok    bool
}

// cloud18AccountReads are the reads of the Cloud18 logins' current accounts, by login: a question
// asked while one runs waits for its result rather than starting another (two questions around a
// refresh read the same account), and a realm slow or out of reach never piles them up. A read
// that succeeded is forgotten at once (the next question reads the token Cloud18LoginAccess keeps);
// a read that failed is kept cloud18AccountRetryWait, so the questions meanwhile read the session's
// own claims at once rather than waiting on a realm out of reach each time. An entry lives that long
// at most: the map holds one per login asked in the last cloud18AccountRetryWait.
var cloud18AccountReads sync.Map

// cloud18AccountRetryWait is how long a failed read of a login's account is kept before the realm
// is asked again.
const cloud18AccountRetryWait = 30 * time.Second

// cloud18CurrentAccount is the Cloud18 account of a session's Cloud18 login (the encrypted refresh
// token of its "cloud18" claim) as the realm's current token carries it, verified and of the
// session's person (email): the plan and credit the CRM wrote since the sign-in, once the token is
// refreshed. The realm is asked through Cloud18LoginAccess, which keeps the token until it ends:
// one call to the realm per token lifetime. wait bounds the wait: a realm slow or out of reach, a
// refused login answer false (the caller reads the session's own claims); a question asked while a
// read of the same login runs waits for that read's result (one call to the realm), and a read
// still running after the wait goes on alone, its token kept for the next question.
func (repman *ReplicationManager) cloud18CurrentAccount(loginClaim, email string, wait time.Duration) (cloud18Account, bool) {
	refresh, err := repman.Conf.DecryptCloud18LoginClaim(loginClaim)
	if err != nil || email == "" {
		return cloud18Account{}, false
	}
	read := &cloud18AccountRead{done: make(chan struct{})}
	if running, loaded := cloud18AccountReads.LoadOrStore(refresh, read); loaded {
		read = running.(*cloud18AccountRead)
	} else {
		go repman.cloud18ReadAccount(refresh, read)
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-read.done:
		if !read.ok || !strings.EqualFold(read.email, email) {
			return cloud18Account{}, false
		}
		return read.a, true
	case <-timer.C:
		return cloud18Account{}, false
	}
}

// cloud18ReadAccount is the read itself: the realm's current token of the login, verified; the read
// is set, then done closed; then a read that succeeded is forgotten, and one that failed is kept
// cloud18AccountRetryWait (cloud18AccountReads).
func (repman *ReplicationManager) cloud18ReadAccount(refresh string, read *cloud18AccountRead) {
	if access, err := repman.Conf.Cloud18LoginAccess(refresh); err == nil {
		if u, err := repman.Conf.VerifyCloud18Token(access); err == nil {
			read.a, read.email, read.ok = cloud18AccountOf(u), u.Email, true
		}
	}
	close(read.done)
	if read.ok {
		cloud18AccountReads.CompareAndDelete(refresh, read)
		return
	}
	time.AfterFunc(cloud18AccountRetryWait, func() { cloud18AccountReads.CompareAndDelete(refresh, read) })
}

// cloud18LogoutSession is the session of a logout's bearer, an expired one included: a tab left open
// past the session's end still ends its realm session at Logout. The signature is checked as for any
// session (repman's key, RS256); only the expiry is not, and the session opens nothing here, it can
// only end its own realm session. A token repman signed in another shape (a service token, no
// session claims) is an error, never a panic: the logout never fails.
func (repman *ReplicationManager) cloud18LogoutSession(r *http.Request) (info map[string]string, err error) {
	defer func() {
		if recover() != nil {
			info, err = nil, errors.New("not a session token")
		}
	}()
	token, err := request.ParseFromRequest(r, request.AuthorizationHeaderExtractor, func(token *jwt.Token) (interface{}, error) {
		return jwt.ParseRSAPublicKeyFromPEM(verificationKey)
	}, request.WithParser(jwt.NewParser(jwt.WithoutClaimsValidation(), jwt.WithValidMethods([]string{jwt.SigningMethodRS256.Alg()}))))
	if err != nil {
		return nil, err
	}
	return repman.GetUserInfoMap(token)
}

// registerCloud18SSORoutes adds the Sign in with Cloud18 routes (public, both routers).
func (repman *ReplicationManager) registerCloud18SSORoutes(router *mux.Router) {
	router.HandleFunc("/api/auth/cloud18", repman.handlerMuxCloud18SSO).Methods(http.MethodGet)
	router.HandleFunc("/api/auth/cloud18/start", repman.handlerMuxCloud18SSOStart).Methods(http.MethodGet)
	router.HandleFunc(config.Cloud18SSOCallbackPath, repman.handlerMuxCloud18SSOCallback).Methods(http.MethodGet)
	router.HandleFunc("/api/auth/cloud18/session", repman.handlerMuxCloud18SSOSession).Methods(http.MethodPost)
	router.HandleFunc("/api/auth/cloud18/logout", repman.handlerMuxCloud18SSOLogout).Methods(http.MethodGet)
	router.HandleFunc("/api/auth/cloud18/logout", repman.handlerMuxCloud18SSOLogoutEnd).Methods(http.MethodPost)
	router.HandleFunc(cloud18ResumePath, repman.handlerMuxCloud18SessionResume).Methods(http.MethodPost)
}
