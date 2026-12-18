// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package config

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
)

// Cloud18 login (#2182): a person logs in to replication-manager with the Cloud18 account, never
// with GitLab's password grant (GitLab ends it). The walk of the registration (cloud18GitLabWalk)
// gives the GitLab token; with the realm session it leaves, the realm then gives a token of the
// login client (authorization code, PKCE, no second password post). That realm token, not a
// password, is what goes to the other Cloud18 instances: each one verifies it by itself
// (VerifyCloud18Token: the realm's keys, issuer, expiry, the replication-manager API audience).

const (
	// ConstCloud18LoginClientID is the realm's public client of a person's login to
	// replication-manager (standard flow, PKCE, the loopback redirect never opened).
	ConstCloud18LoginClientID = "replication-manager-login"
	// ConstCloud18APIAudience is the audience every replication-manager accepts: a realm token
	// without it (minted for the S3 storage, GitLab, an instance's own identity…) is refused.
	ConstCloud18APIAudience = "replication-manager-api"
	// cloud18LoginRedirect is never opened: the realm gives the code in it, repman reads it.
	cloud18LoginRedirect = "http://127.0.0.1/cloud18-login"
	// a realm token is refreshed this long before its end
	cloud18LoginRenewBefore = 30 * time.Second
)

// ErrCloud18TokenRefused: the bearer is a token of the realm this instance trusts, but it is not
// valid here (signature, expiry, audience, unverified email).
var ErrCloud18TokenRefused = errors.New("Cloud18 token refused")

// Cloud18LoginACRValues are the authentication levels (acr) a Cloud18 login must reach on this
// repman (cloud18-login-acr), none when any level will do.
func (conf *Config) Cloud18LoginACRValues() []string {
	return strings.FieldsFunc(conf.Cloud18LoginACR, func(r rune) bool { return r == ',' || r == ' ' })
}

// setCloud18ACRValues asks the realm, in an authorization, for the levels cloud18-login-acr names:
// the realm then asks the person for what the level needs (a one-time code). The request alone
// proves nothing, VerifyCloud18Token checks the level the token carries.
func (conf *Config) setCloud18ACRValues(q url.Values) {
	if want := conf.Cloud18LoginACRValues(); len(want) > 0 {
		q.Set("acr_values", strings.Join(want, " "))
	}
}

// Cloud18Login is a person's login with the Cloud18 account.
type Cloud18Login struct {
	GitLabToken string       // GitLab (scope api), for the person's GitLab calls
	Access      string       // realm token of the login client, "" when the realm gave none
	Refresh     string       // its refresh token
	Web         *http.Client // the walk, logged in to GitLab: other GitLab sign-ins (meet) reuse it
}

// Cloud18Login logs the person in with the Cloud18 email and password: the GitLab token, then the
// realm token. A realm that gives no token of the login client (client not set up) leaves a login
// with the GitLab token only: the person is logged in, the other instances get the password as
// before (the rollout of #2182).
func (conf *Config) Cloud18Login(email, password string) (*Cloud18Login, error) {
	token, w, err := conf.cloud18GitLabWalk(email, password)
	if err != nil {
		return nil, err
	}
	l := &Cloud18Login{GitLabToken: token, Web: w.client}
	if a, err := conf.cloud18LoginToken(w); err != nil {
		if len(conf.Cloud18LoginACRValues()) > 0 {
			// fails closed (never the password fallback below), with the real cause: an outage or a
			// missing client is not a second-factor problem
			conf.cloud18Log(LvlWarn, "Cloud18 login of %q refused: no realm token at the level cloud18-login-acr asks: %s", email, err)
			if errors.Is(err, ErrCloud18SecondFactor) {
				return nil, ErrCloud18SecondFactor
			}
			return nil, fmt.Errorf("Cloud18 login: no realm token (cloud18-login-acr is set, the password alone is not enough): %w", err)
		}
		conf.cloud18Log(LvlWarn, "Cloud18 gave no realm token for the login of %q (the other instances get the password): %s", email, err)
	} else {
		l.Access, l.Refresh = a.AccessToken, a.RefreshToken
	}
	if len(conf.Cloud18LoginACRValues()) > 0 {
		if _, err := conf.VerifyCloud18Token(l.Access); err != nil {
			conf.cloud18Log(LvlWarn, "Cloud18 login of %q refused: %s", email, err)
			return nil, ErrCloud18SecondFactor
		}
	}
	return l, nil
}

// cloud18LoginToken asks the realm, with the session the walk opened, for a token of the login
// client: the realm answers the authorization at once (the person just logged in) with a code.
func (conf *Config) cloud18LoginToken(w *cloud18Web) (cloud18TokenAnswer, error) {
	var a cloud18TokenAnswer
	issuer, err := conf.cloud18Issuer()
	if err != nil {
		return a, err
	}
	verifier, challenge, err := pkcePair()
	if err != nil {
		return a, err
	}
	w.code, w.state = "", ""
	q := url.Values{"client_id": {ConstCloud18LoginClientID}, "redirect_uri": {cloud18LoginRedirect}, "response_type": {"code"},
		"scope": {"openid email profile"}, "state": {"repman-login"}, "code_challenge": {challenge}, "code_challenge_method": {"S256"}}
	conf.setCloud18ACRValues(q)
	page, _, err := w.do(http.MethodGet, issuer+"/protocol/openid-connect/auth?"+q.Encode(), nil)
	if err != nil {
		return a, fmt.Errorf("Cloud18: %w", err)
	}
	if w.code == "" && kcOTPFormRe.MatchString(page) {
		return a, ErrCloud18SecondFactor
	}
	if w.code == "" {
		return a, fmt.Errorf("the realm gave no code to client %s", ConstCloud18LoginClientID)
	}
	if w.state != "repman-login" {
		return a, errors.New("the realm answered an authorization that is not this one (state)")
	}
	code, body, err := postCloud18Realm(issuer+"/protocol/openid-connect/token", url.Values{"grant_type": {"authorization_code"},
		"code": {w.code}, "redirect_uri": {cloud18LoginRedirect}, "client_id": {ConstCloud18LoginClientID}, "code_verifier": {verifier}})
	if err != nil {
		return a, err
	}
	if code != http.StatusOK {
		return a, cloud18Status("the realm", code, ": "+cloud18RealmError(body))
	}
	if err := json.Unmarshal(body, &a); err != nil || a.AccessToken == "" {
		return a, errors.New("the realm gave no token")
	}
	return a, nil
}

// Cloud18User is the person a verified realm token stands for.
type Cloud18User struct {
	Email   string
	Name    string
	Expires time.Time
	// The person's Cloud18 account as the realm's token carries it (the CRM keeps it and writes it
	// to the realm, a mapper puts it in the token; replication-manager never asks the CRM, it reads
	// the claims of the realm's tokens): the plan; the credit balance in credits, 1 credit = 1 EUR
	// (nil when the token has no such claim), and when that balance was written (zero when
	// unknown); whether the person's contract allows going into debit, and its limit in EUR (nil
	// when not given).
	Plan         string
	Credit       *float64
	CreditAt     time.Time
	DebitAllowed bool
	DebitLimit   *float64
}

// The claims of a realm token that carry the person's Cloud18 account (ASSISTANT_PLUGIN.md).
const (
	// Cloud18PlanClaim: the person's Cloud18 plan, a string.
	Cloud18PlanClaim = "cloud18_plan"
	// Cloud18CreditClaim: the credit balance in credits (1 credit = 1 EUR), a string with two
	// decimals ("1000.00"); a number is read too.
	Cloud18CreditClaim = "cloud18_credit"
	// Cloud18CreditAtClaim: when the balance was written, RFC 3339.
	Cloud18CreditAtClaim = "cloud18_credit_at"
	// Cloud18DebitAllowedClaim: "true" when the person's contract allows going into debit, "false"
	// otherwise.
	Cloud18DebitAllowedClaim = "cloud18_debit_allowed"
	// Cloud18DebitLimitClaim: the debit limit in EUR, optional, written as the credit is.
	Cloud18DebitLimitClaim = "cloud18_debit_limit"
)

// cloud18AccountClaims are the account claims of a realm token as it carries them.
type cloud18AccountClaims struct {
	Plan         any `json:"cloud18_plan"`
	Credit       any `json:"cloud18_credit"`
	CreditAt     any `json:"cloud18_credit_at"`
	DebitAllowed any `json:"cloud18_debit_allowed"`
	DebitLimit   any `json:"cloud18_debit_limit"`
}

// fill reads the account claims into u: a plan that is not a short string, an amount that is not
// a finite number and a date that is not RFC 3339 are read as absent; debit is allowed by "true"
// (or the JSON true) only.
func (c cloud18AccountClaims) fill(u *Cloud18User) {
	if p, _ := c.Plan.(string); len(strings.TrimSpace(p)) <= 64 {
		u.Plan = strings.TrimSpace(p)
	}
	u.Credit = cloud18Credit(c.Credit)
	if s, ok := c.CreditAt.(string); ok {
		if t, err := time.Parse(time.RFC3339, strings.TrimSpace(s)); err == nil {
			u.CreditAt = t
		}
	}
	switch v := c.DebitAllowed.(type) {
	case bool:
		u.DebitAllowed = v
	case string:
		u.DebitAllowed = strings.EqualFold(strings.TrimSpace(v), "true")
	}
	u.DebitLimit = cloud18Credit(c.DebitLimit)
}

// cloud18Credit reads an amount claim (the credit, the debit limit): nil when absent or not a
// finite number.
func cloud18Credit(v any) *float64 {
	var f float64
	switch x := v.(type) {
	case float64:
		f = x
	case string:
		p, err := strconv.ParseFloat(strings.TrimSpace(x), 64)
		if err != nil {
			return nil
		}
		f = p
	default:
		return nil
	}
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return nil
	}
	return &f
}

var cloud18Verifiers = struct {
	sync.Mutex
	m map[string]*oidc.IDTokenVerifier
}{m: map[string]*oidc.IDTokenVerifier{}}

// cloud18Verifier verifies tokens of the realm cloud18-identity-url against its published keys
// (fetched once, again when a token names a key it does not know).
func (conf *Config) cloud18Verifier() (*oidc.IDTokenVerifier, error) {
	issuer, err := conf.cloud18Issuer()
	if err != nil {
		return nil, err
	}
	cloud18Verifiers.Lock()
	defer cloud18Verifiers.Unlock()
	if v, ok := cloud18Verifiers.m[issuer]; ok {
		return v, nil
	}
	keys := oidc.NewRemoteKeySet(context.Background(), issuer+"/protocol/openid-connect/certs")
	v := oidc.NewVerifier(issuer, keys, &oidc.Config{ClientID: ConstCloud18APIAudience})
	cloud18Verifiers.m[issuer] = v
	return v, nil
}

// IsCloud18Token says whether a bearer claims to come from the realm this instance trusts (its
// issuer, unverified): only such a bearer is verified as a realm token.
func (conf *Config) IsCloud18Token(raw string) bool {
	issuer, err := conf.cloud18Issuer()
	if err != nil || strings.Count(raw, ".") != 2 {
		return false
	}
	return strings.TrimRight(tokenClaim(raw, "iss"), "/") == issuer
}

// cloud18Keys are the key ids the realm publishes, fetched at most once per cloud18KeysRefetch:
// a token naming another key is refused without asking the realm again (forged tokens with random
// key ids would otherwise make every request fetch the realm's keys). The set is replaced only by a
// successful fetch; a failed one keeps it and is retried after cloud18KeysRetry. The lock is never
// held during the fetch (one fetch at a time). Keys come from the realm's certs URL, the one the
// signature check (cloud18Verifier) uses too.
var cloud18Keys = struct {
	sync.Mutex
	issuer   string
	kids     map[string]bool
	fetched  time.Time
	failed   bool
	fetching bool
}{}

// cloud18KeysRefetch is how often an unknown key id may refetch the realm's keys, cloud18KeysRetry
// how soon after a failed fetch (variables: tests lower them).
var (
	cloud18KeysRefetch = time.Minute
	cloud18KeysRetry   = 10 * time.Second
)

// ErrCloud18KeysUnavailable: the realm's keys could not be read (realm out of reach): the token
// is not judged, so its refusal is not remembered.
var ErrCloud18KeysUnavailable = errors.New("the Cloud18 realm's keys are out of reach")

func (conf *Config) cloud18KeyKnown(issuer, kid string) (bool, error) {
	cloud18Keys.Lock()
	same := cloud18Keys.issuer == issuer
	if same && cloud18Keys.kids[kid] {
		cloud18Keys.Unlock()
		return true, nil
	}
	wait := cloud18KeysRefetch
	if cloud18Keys.failed {
		wait = cloud18KeysRetry
	}
	if cloud18Keys.fetching || (same && time.Since(cloud18Keys.fetched) < wait) {
		failed := cloud18Keys.fetching || (same && cloud18Keys.failed)
		cloud18Keys.Unlock()
		if failed {
			return false, ErrCloud18KeysUnavailable
		}
		return false, nil
	}
	cloud18Keys.fetching, cloud18Keys.fetched = true, time.Now()
	cloud18Keys.Unlock()

	kids, err := fetchCloud18Kids(issuer)

	cloud18Keys.Lock()
	defer cloud18Keys.Unlock()
	cloud18Keys.fetching = false
	if err != nil {
		if !same {
			cloud18Keys.issuer, cloud18Keys.kids = issuer, map[string]bool{}
		}
		cloud18Keys.failed = true
		return false, ErrCloud18KeysUnavailable
	}
	cloud18Keys.issuer, cloud18Keys.kids, cloud18Keys.failed = issuer, kids, false
	return kids[kid], nil
}

func fetchCloud18Kids(issuer string) (map[string]bool, error) {
	resp, err := (&http.Client{Timeout: cloud18IdentityHTTPTimeout}).Get(issuer + "/protocol/openid-connect/certs")
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	var set struct {
		Keys []struct {
			Kid string `json:"kid"`
		} `json:"keys"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&set); err != nil {
		return nil, err
	}
	kids := map[string]bool{}
	for _, k := range set.Keys {
		kids[k.Kid] = true
	}
	if len(kids) == 0 {
		return nil, errors.New("no keys")
	}
	return kids, nil
}

// tokenHeader reads a field of a JWT's header, unverified ("" when absent).
func tokenHeader(token, field string) string {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return ""
	}
	b, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return ""
	}
	var h map[string]interface{}
	if json.Unmarshal(b, &h) != nil {
		return ""
	}
	v, _ := h[field].(string)
	return v
}

// VerifyCloud18Token verifies a realm token (signature against the realm's keys, issuer, expiry,
// the replication-manager API audience) and returns its person, who must have a verified email.
// An expired token, or one naming a key the realm does not publish, is refused before any request
// to the realm.
func (conf *Config) VerifyCloud18Token(raw string) (Cloud18User, error) {
	var u Cloud18User
	issuer, err := conf.cloud18Issuer()
	if err != nil {
		return u, err
	}
	var claims struct {
		Exp float64 `json:"exp"`
	}
	if parts := strings.Split(raw, "."); len(parts) == 3 {
		if b, err := base64.RawURLEncoding.DecodeString(parts[1]); err == nil {
			json.Unmarshal(b, &claims)
		}
	}
	if claims.Exp == 0 || time.Unix(int64(claims.Exp), 0).Before(time.Now()) {
		return u, fmt.Errorf("%w: expired or without end", ErrCloud18TokenRefused)
	}
	kid := tokenHeader(raw, "kid")
	if kid == "" {
		return u, fmt.Errorf("%w: no signing key id", ErrCloud18TokenRefused)
	}
	known, err := conf.cloud18KeyKnown(issuer, kid)
	if err != nil {
		return u, err // not judged: not remembered as refused
	}
	if !known {
		return u, fmt.Errorf("%w: unknown signing key", ErrCloud18TokenRefused)
	}
	v, err := conf.cloud18Verifier()
	if err != nil {
		return u, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), cloud18IdentityHTTPTimeout)
	defer cancel()
	t, err := v.Verify(ctx, raw)
	if err != nil {
		return u, fmt.Errorf("%w: %s", ErrCloud18TokenRefused, err)
	}
	var c struct {
		Email         string `json:"email"`
		EmailVerified bool   `json:"email_verified"`
		Name          string `json:"name"`
		ACR           string `json:"acr"`
		cloud18AccountClaims
	}
	if err := t.Claims(&c); err != nil {
		return u, fmt.Errorf("%w: %s", ErrCloud18TokenRefused, err)
	}
	if c.Email == "" || !c.EmailVerified {
		return u, fmt.Errorf("%w: no verified email", ErrCloud18TokenRefused)
	}
	if want := conf.Cloud18LoginACRValues(); len(want) > 0 && !slices.Contains(want, c.ACR) {
		return u, fmt.Errorf("%w: authentication level %q, cloud18-login-acr asks %s", ErrCloud18TokenRefused, c.ACR, strings.Join(want, " or "))
	}
	u = Cloud18User{Email: strings.ToLower(c.Email), Name: c.Name, Expires: t.Expiry}
	c.cloud18AccountClaims.fill(&u)
	return u, nil
}

// cloud18LoginEntry is the realm token of one login (by its first refresh token), the newest
// refresh token the realm gave (a realm rotating them refuses the first one once used) and how
// long that refresh token lives. mu serializes the refreshes of one login.
type cloud18LoginEntry struct {
	mu         sync.Mutex
	token      string
	expires    time.Time
	refresh    string
	refreshEnd time.Time
	seen       time.Time
	refused    time.Time // the realm refused the refresh token: not asked again before this
	refusedErr error
	// the latest end of a session this instance issued for this login (#2341), guarded by
	// cloud18LoginTokens' lock: a resume after a restart ends no later, whatever the old session says
	sessionEnd time.Time
}

// cloud18LoginRefusedWait is how long a refresh token the realm refused (revoked, its session
// ended) is not sent again: every request to another instance would otherwise wait on the realm
// (a variable: tests lower it).
var cloud18LoginRefusedWait = time.Minute

// cloud18LoginTokensMax bounds the logins kept (F4): past it, the least recently used one goes.
const cloud18LoginTokensMax = 4096

// cloud18LoginTokens caches the realm token of each login until it nears its end: one refresh
// per login and token lifetime, not one per request to another instance. An entry lives as long
// as its refresh token, so a rotated refresh token is not lost when the access token ends.
// The session keeps the first refresh token: the realm must let a refresh token be used again
// (Keycloak's "Revoke Refresh Token" off, its default). With a realm rotating them, an entry
// rebuilt (restart, eviction) holds a revoked token: the session goes on with the password, as
// before #2182, until the person logs in again.
var cloud18LoginTokens = struct {
	sync.Mutex
	m map[string]*cloud18LoginEntry
}{m: map[string]*cloud18LoginEntry{}}

// cloud18LoginEntryFor returns the entry of a login, created when new; the cache is pruned of
// ended logins and bounded.
func cloud18LoginEntryFor(refresh string, now time.Time) *cloud18LoginEntry {
	key := cloud18LoginKey(refresh)
	cloud18LoginTokens.Lock()
	defer cloud18LoginTokens.Unlock()
	if e, ok := cloud18LoginTokens.m[key]; ok {
		e.seen = now
		return e
	}
	for k, e := range cloud18LoginTokens.m {
		if !e.refreshEnd.IsZero() && !now.Before(e.refreshEnd) {
			delete(cloud18LoginTokens.m, k)
		}
	}
	if len(cloud18LoginTokens.m) >= cloud18LoginTokensMax {
		oldest := ""
		for k, e := range cloud18LoginTokens.m {
			if oldest == "" || e.seen.Before(cloud18LoginTokens.m[oldest].seen) {
				oldest = k
			}
		}
		delete(cloud18LoginTokens.m, oldest)
	}
	e := &cloud18LoginEntry{refresh: refresh, seen: now, refreshEnd: now.Add(cloud18IdentityMaxLifetime)}
	cloud18LoginTokens.m[key] = e
	cloud18LoginsChanged() // a new login, and the ones pruned above: kept for the next start (#2341)
	return e
}

// cloud18LoginKey is the cache key of a login: the hash of its first refresh token.
func cloud18LoginKey(refresh string) string {
	sum := sha256.Sum256([]byte(refresh))
	return hex.EncodeToString(sum[:])
}

// ForgetCloud18Logins drops the kept logins, as an instance restart does (tests).
func ForgetCloud18Logins() {
	cloud18LoginTokens.Lock()
	cloud18LoginTokens.m = map[string]*cloud18LoginEntry{}
	cloud18LoginTokens.Unlock()
}

// Cloud18LoginAccess returns a valid realm token of a login from its refresh token.
func (conf *Config) Cloud18LoginAccess(refresh string) (string, error) {
	if refresh == "" {
		return "", errors.New("no Cloud18 login")
	}
	now := time.Now()
	e := cloud18LoginEntryFor(refresh, now)
	rotated := false
	defer func() {
		if rotated {
			cloud18LoginRotated() // after the unlock below: the writer reads the new refresh token
		}
	}()
	e.mu.Lock()
	defer e.mu.Unlock()
	now = time.Now() // after waiting on a concurrent refresh
	if e.token != "" && e.expires.Sub(now) > cloud18LoginRenewBefore {
		return e.token, nil // also the token a concurrent caller just got
	}
	if now.Before(e.refused) {
		return "", e.refusedErr
	}
	issuer, err := conf.cloud18Issuer()
	if err != nil {
		return "", err
	}
	code, body, err := postCloud18Realm(issuer+"/protocol/openid-connect/token", url.Values{"grant_type": {"refresh_token"},
		"client_id": {ConstCloud18LoginClientID}, "refresh_token": {e.refresh}})
	if err != nil {
		return "", err
	}
	if code != http.StatusOK {
		err := cloud18Status("the realm", code, ": "+cloud18RealmError(body))
		if code == http.StatusUnauthorized || (code == http.StatusBadRequest && strings.Contains(string(body), "invalid_grant")) {
			// the refresh token is refused (invalid_grant): not again for a while; a network
			// error or a 5xx is tried again at the next call
			e.token, e.refused, e.refusedErr = "", now.Add(cloud18LoginRefusedWait), err
			cloud18LoginsChanged() // a refused login is not kept for the next start
		}
		return "", err
	}
	var a cloud18TokenAnswer
	if err := json.Unmarshal(body, &a); err != nil {
		return "", errors.New("the realm gave no token")
	}
	lifetime, err := a.lifetime()
	if err != nil {
		return "", err
	}
	e.refused, e.refusedErr = time.Time{}, nil
	e.token, e.expires = a.AccessToken, now.Add(lifetime)
	changed := false
	if a.RefreshToken != "" && a.RefreshToken != e.refresh {
		e.refresh, changed, rotated = a.RefreshToken, true, true // a realm rotating refresh tokens
	}
	if end := a.sessionEnd(now); !end.IsZero() && !end.Equal(e.refreshEnd) {
		e.refreshEnd, changed = end, true
	}
	if changed && !rotated {
		cloud18LoginsChanged() // its end, for the next start (a rotation is written at once, above)
	}
	return e.token, nil
}

// cloud18InstanceLogin is the login, on the login client, of the account the instance is
// registered with (#2327): one per instance, kept for the life of the process.
var cloud18InstanceLogin struct {
	sync.Mutex
	account    string // cloud18AccountFingerprint of the account the refresh token belongs to
	refresh    string
	refused    time.Time // the login failed: not tried again before this
	refusedErr error
}

// cloud18InstanceLoginRefusedWait is how long a failed login of the registered account is not
// tried again: each try walks the whole Cloud18 login, and a wrong password tried at every
// request to another instance would lock the account (a variable: tests lower it).
var cloud18InstanceLoginRefusedWait = 10 * time.Minute

// cloud18InstanceLoginUnreachableWait is how long a realm out of reach is not asked again: every
// peer poll would otherwise wait on it in turn (the login holds one lock).
var cloud18InstanceLoginUnreachableWait = time.Minute

// ConstCloud18TokenRefused is the text of a replication-manager refusing a realm token at login
// (401): an instance that knows realm tokens and refused this one, unlike an older release,
// whose 401 is a password refusal. The instance's password never goes after it (#2327).
const ConstCloud18TokenRefused = "Cloud18 token refused"

// IsCloud18LoginRefusal says whether a login error is the realm refusing the account (wrong or
// stale password, ended session, second factor), not the realm out of reach: the account's
// password must then not be sent to another instance either, which would refuse it and lock the
// account there (#2327).
func IsCloud18LoginRefusal(err error) bool {
	return errors.Is(err, ErrCloud18Refused) || errors.Is(err, ErrCloud18BadCredentials) || errors.Is(err, ErrCloud18SecondFactor)
}

// Cloud18InstanceLoginToken returns a realm token of the account the instance is registered with
// (cloud18-gitlab-user), for the other Cloud18 instances (#2327): the instance acting as itself
// (a local admin entering a peer, the MCP tools as the instance) sends this token, not the
// account's password, so a peer verifies it by itself (VerifyCloud18Token), whether or not it
// knows the account's password. The account logs in once (Cloud18Login, as a person does); its
// refresh token then gives the next tokens (Cloud18LoginAccess, one per token lifetime). A login
// that fails is not tried again for cloud18InstanceLoginRefusedWait; a changed account or
// password starts a new login. "" and the error when there is no token: the caller then sends
// the password, as before.
func (conf *Config) Cloud18InstanceLoginToken() (string, error) {
	user, password, ok := conf.cloud18Registered()
	if !ok {
		return "", errors.New("this instance is not registered to Cloud18")
	}
	account := cloud18AccountFingerprint(user, password)
	cloud18InstanceLogin.Lock()
	defer cloud18InstanceLogin.Unlock()
	if cloud18InstanceLogin.account != account {
		cloud18InstanceLogin.account, cloud18InstanceLogin.refresh = account, ""
		cloud18InstanceLogin.refused, cloud18InstanceLogin.refusedErr = time.Time{}, nil
	}
	if now := time.Now(); now.Before(cloud18InstanceLogin.refused) {
		return "", cloud18InstanceLogin.refusedErr
	}
	if refresh := cloud18InstanceLogin.refresh; refresh != "" {
		t, err := conf.Cloud18LoginAccess(refresh)
		if err == nil {
			return t, nil
		}
		if !errors.Is(err, ErrCloud18Refused) {
			// the realm out of reach: the login lives on, not asked again for a while
			err = fmt.Errorf("Cloud18 login of %s not refreshed: %w", user, err)
			cloud18InstanceLogin.refused, cloud18InstanceLogin.refusedErr = time.Now().Add(cloud18InstanceLoginUnreachableWait), err
			return "", err
		}
		cloud18InstanceLogin.refresh = "" // the realm ended the login: log in again
	}
	l, err := conf.Cloud18Login(user, password)
	if err == nil && (l.Access == "" || l.Refresh == "") {
		err = errors.New("the realm gave no token of the login client")
	}
	if err != nil {
		err = fmt.Errorf("Cloud18 login of %s: %w", user, err)
		wait := cloud18InstanceLoginRefusedWait
		if !IsCloud18LoginRefusal(err) {
			wait = cloud18InstanceLoginUnreachableWait
		} else {
			// once per refusal window: the other instances get no login of this one until fixed
			conf.cloud18Log(LvlWarn, "Cloud18 refused the account this instance is registered with: no login on the other Cloud18 instances until its password (cloud18-gitlab-password) is fixed, tried again in %s: %s", wait, err)
		}
		cloud18InstanceLogin.refused, cloud18InstanceLogin.refusedErr = time.Now().Add(wait), err
		return "", err
	}
	cloud18InstanceLogin.refresh = l.Refresh
	return l.Access, nil
}

// ForgetCloud18InstanceLogin drops the instance's login, as a restart does (tests).
func ForgetCloud18InstanceLogin() {
	cloud18InstanceLogin.Lock()
	cloud18InstanceLogin.account, cloud18InstanceLogin.refresh = "", ""
	cloud18InstanceLogin.refused, cloud18InstanceLogin.refusedErr = time.Time{}, nil
	cloud18InstanceLogin.Unlock()
}

// Cloud18LoginEnd ends the realm session of a login at logout (#2292), server to server with its
// refresh token (the newest one kept for it, a realm rotating them refuses the first), then drops the
// kept realm token: the realm's logout page then has no session to ask about, and no instance gets a
// token of that login any more. The kept token is dropped only once the session is gone (ended now,
// or the realm says the refresh token is no longer valid): after a network error or a 5xx, the realm
// session lives on, and so does the entry with its newest refresh token, for the next try. An error
// leaves the realm session as it was (the realm's logout page then asks the person, as before).
func (conf *Config) Cloud18LoginEnd(refresh string) error {
	if refresh == "" {
		return errors.New("no Cloud18 login")
	}
	issuer, err := conf.cloud18Issuer()
	if err != nil {
		return err
	}
	key := cloud18LoginKey(refresh)
	cloud18LoginTokens.Lock()
	e := cloud18LoginTokens.m[key]
	cloud18LoginTokens.Unlock()
	if e != nil {
		e.mu.Lock() // after a refresh in progress, which may have rotated the refresh token
		refresh = e.refresh
		e.mu.Unlock()
	}
	code, body, err := postCloud18Realm(issuer+"/protocol/openid-connect/logout", url.Values{
		"client_id": {ConstCloud18LoginClientID}, "refresh_token": {refresh}})
	if err != nil {
		return err
	}
	ended := code == http.StatusNoContent || code == http.StatusOK
	gone := code == http.StatusBadRequest && strings.Contains(string(body), "invalid_grant")
	if ended || gone {
		cloud18LoginTokens.Lock()
		delete(cloud18LoginTokens.m, key)
		cloud18LoginTokens.Unlock()
		cloud18LoginsChanged() // a logged-out login never comes back at the next start
	}
	if !ended {
		return cloud18Status("the realm", code, ": "+cloud18RealmError(body))
	}
	return nil
}

// Sign in with Cloud18 (#2185): on a registered repman with a public https address, the browser
// signs in at the realm itself (authorization code, PKCE) and comes back to the repman's callback;
// the realm's session then signs the person in on every other such repman without a password. No
// repman talks to another. The other repmans keep the Sign in form only (Cloud18Login).

// Cloud18SSOCallbackPath is the callback route of the browser sign-in, under api-public-url (the
// realm's client lists it for each such repman).
const Cloud18SSOCallbackPath = "/api/auth/cloud18/callback"

// Cloud18SSO says whether this repman offers Sign in with Cloud18, and if not why: registered to
// Cloud18 (whatever its plan), a public https address (api-public-url, not the loopback default nor
// a private address), a realm, and cloud18-sso-login on. It returns the public address.
func (conf *Config) Cloud18SSO() (string, error) {
	switch {
	case !conf.Cloud18SSOLogin:
		return "", errors.New("off (cloud18-sso-login)")
	case !conf.Cloud18 || conf.Cloud18GitUser == "":
		return "", errors.New("not registered to Cloud18")
	}
	if _, err := conf.cloud18Issuer(); err != nil {
		return "", err
	}
	public := strings.TrimRight(strings.TrimSpace(conf.APIPublicURL), "/")
	u, err := url.Parse(public)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" {
		return "", errors.New("no public https address (api-public-url)")
	}
	if ip := net.ParseIP(u.Hostname()); u.Hostname() == "localhost" || (ip != nil && (ip.IsLoopback() || ip.IsPrivate() || ip.IsUnspecified())) {
		return "", errors.New("api-public-url is not a public address")
	}
	return public, nil
}

// Cloud18SSOMode is how the browser goes to the realm: to sign in (the email prefilled when the
// person typed it), silently (prompt=none: signed in only if the person already has a realm session,
// the realm answers login_required otherwise, nothing shown), or to sign up (the realm's own form).
type Cloud18SSOMode struct {
	Hint   string // login_hint: the email typed on repman's login page, never a password
	Silent bool
	SignUp bool
	// IdP: the realm's identity provider the browser goes straight to (kc_idp_hint), the partner's
	// own one (cloud18-login-idp): the person signs in with the account they already have there and
	// the realm creates the Cloud18 account at the first login. Ignored by a silent check and a sign-up.
	IdP string
}

// cloud18LoginIdpAlias is the charset of a realm identity provider alias the instance accepts: the
// one an alias needs to travel in an address untouched (letters, digits, dot, underscore, hyphen).
var cloud18LoginIdpAlias = regexp.MustCompile(`^[A-Za-z0-9._-]{1,255}$`)

// ValidCloud18LoginIdp says whether alias can be the realm identity provider of the partner's
// sign-in button (cloud18-login-idp); empty is valid (no button).
func ValidCloud18LoginIdp(alias string) error {
	if alias == "" || cloud18LoginIdpAlias.MatchString(alias) {
		return nil
	}
	return errors.New("cloud18-login-idp: an identity provider alias of the realm: letters, digits, dot, underscore and hyphen only, at most 255")
}

// Cloud18LoginIdpAlias is the realm identity provider of the partner's sign-in button: the
// cloud18-login-idp alias, empty when unset or not a valid alias (a value that did not come through
// the global settings API, the back office's pull for one, is checked here, at each use).
func (conf *Config) Cloud18LoginIdpAlias() string {
	alias := strings.TrimSpace(conf.Cloud18LoginIdp)
	if alias == "" || ValidCloud18LoginIdp(alias) != nil {
		return ""
	}
	return alias
}

// Cloud18LoginIdpButton is the text of the partner's sign-in button (cloud18-login-idp-label, at
// most 64 characters), a generic one when unset; empty when there is no button (no valid alias).
func (conf *Config) Cloud18LoginIdpButton() string {
	if conf.Cloud18LoginIdpAlias() == "" {
		return ""
	}
	label := strings.TrimSpace(conf.Cloud18LoginIdpLabel)
	if label == "" {
		return "Sign in with your organization account"
	}
	if r := []rune(label); len(r) > 64 {
		label = string(r[:64])
	}
	return label
}

// Cloud18SSOAuthorizeURL is where the browser goes: the realm's authorization (or sign-up) for the
// login client, back to this repman's callback.
func (conf *Config) Cloud18SSOAuthorizeURL(public, state, challenge string, mode Cloud18SSOMode) (string, error) {
	issuer, err := conf.cloud18Issuer()
	if err != nil {
		return "", err
	}
	q := url.Values{"client_id": {ConstCloud18LoginClientID}, "redirect_uri": {public + Cloud18SSOCallbackPath}, "response_type": {"code"},
		"scope": {"openid email profile"}, "state": {state}, "code_challenge": {challenge}, "code_challenge_method": {"S256"}}
	if mode.Hint != "" {
		q.Set("login_hint", mode.Hint)
	}
	conf.setCloud18ACRValues(q)
	endpoint := "/protocol/openid-connect/auth?"
	switch {
	case mode.SignUp:
		endpoint = "/protocol/openid-connect/registrations?"
	case mode.Silent:
		q.Set("prompt", "none")
	case mode.IdP != "":
		// straight to the partner's identity provider: the realm shows no page of its own
		if err := ValidCloud18LoginIdp(mode.IdP); err != nil {
			return "", err
		}
		q.Set("kc_idp_hint", mode.IdP)
	}
	return issuer + endpoint + q.Encode(), nil
}

// Cloud18SSOExchange trades the code of the browser sign-in for the realm tokens.
func (conf *Config) Cloud18SSOExchange(public, code, verifier string) (*Cloud18Login, error) {
	issuer, err := conf.cloud18Issuer()
	if err != nil {
		return nil, err
	}
	status, body, err := postCloud18Realm(issuer+"/protocol/openid-connect/token", url.Values{"grant_type": {"authorization_code"},
		"code": {code}, "redirect_uri": {public + Cloud18SSOCallbackPath}, "client_id": {ConstCloud18LoginClientID}, "code_verifier": {verifier}})
	if err != nil {
		return nil, err
	}
	if status != http.StatusOK {
		return nil, cloud18Status("the realm", status, ": "+cloud18RealmError(body))
	}
	var a cloud18TokenAnswer
	if err := json.Unmarshal(body, &a); err != nil || a.AccessToken == "" {
		return nil, errors.New("the realm gave no token")
	}
	return &Cloud18Login{Access: a.AccessToken, Refresh: a.RefreshToken}, nil
}

// Cloud18SSOLogoutURL ends the person's realm session (every such repman asks again) and comes back to
// this repman's login page.
func (conf *Config) Cloud18SSOLogoutURL(public string) (string, error) {
	issuer, err := conf.cloud18Issuer()
	if err != nil {
		return "", err
	}
	q := url.Values{"client_id": {ConstCloud18LoginClientID}, "post_logout_redirect_uri": {public + "/login"}}
	return issuer + "/protocol/openid-connect/logout?" + q.Encode(), nil
}

// Cloud18PKCE is a PKCE verifier and its S256 challenge, for the browser sign-in.
func Cloud18PKCE() (string, string, error) {
	return pkcePair()
}
