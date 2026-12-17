// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/signal18/replication-manager/config"
	"github.com/spf13/viper"
)

// startLocation is where /api/auth/cloud18/start sends the browser for the query q.
func startLocation(t *testing.T, repman *ReplicationManager, q string) *url.URL {
	t.Helper()
	w := httptest.NewRecorder()
	repman.handlerMuxCloud18SSOStart(w, httptest.NewRequest(http.MethodGet, "/api/auth/cloud18/start"+q, nil))
	if w.Code != http.StatusFound {
		t.Fatalf("start%s: %d", q, w.Code)
	}
	u, err := url.Parse(w.Header().Get("Location"))
	if err != nil {
		t.Fatalf("start%s: %v", q, err)
	}
	return u
}

// The partner's identity provider (cloud18-login-idp): the button's flow (idp=1) carries
// kc_idp_hint with the instance's alias; Sign in, the silent check and Sign up never do; without an
// alias, idp=1 is the realm's own sign-in.
func TestCloud18SSOStartIdpHint(t *testing.T) {
	_, issuer := newRegisterFakes(t)
	repman := ssoRepman(t, issuer)

	if u := startLocation(t, repman, "?idp=1"); u.Query().Has("kc_idp_hint") || !strings.HasPrefix(u.String(), issuer+"/protocol/openid-connect/auth?") {
		t.Fatalf("no alias: the realm's own sign-in, got %s", u)
	}

	repman.Conf.Cloud18LoginIdp = "partner-oidc"
	u := startLocation(t, repman, "?idp=1")
	if got := u.Query().Get("kc_idp_hint"); got != "partner-oidc" || !strings.HasPrefix(u.String(), issuer+"/protocol/openid-connect/auth?") || u.Query().Has("prompt") {
		t.Fatalf("idp=1: kc_idp_hint %q in %s", got, u)
	}
	for _, q := range []string{"", "?login_hint=a%40b.example", "?silent=1", "?signup=1", "?idp=1&silent=1", "?idp=1&signup=1", "?idp=0"} {
		if u := startLocation(t, repman, q); u.Query().Has("kc_idp_hint") {
			t.Errorf("start%s must not carry kc_idp_hint: %s", q, u)
		}
	}

	// the alias is the instance's, never one from the address
	if got := startLocation(t, repman, "?idp=1&kc_idp_hint=evil").Query()["kc_idp_hint"]; len(got) != 1 || got[0] != "partner-oidc" {
		t.Fatalf("kc_idp_hint from the address: %v", got)
	}

	// an alias that did not come through the API (the pull) and is not one: the realm's sign-in
	repman.Conf.Cloud18LoginIdp = "bad alias&x=1"
	if u := startLocation(t, repman, "?idp=1"); u.Query().Has("kc_idp_hint") || u.Query().Has("x") {
		t.Fatalf("an invalid alias must not reach the address: %s", u)
	}
}

func TestValidCloud18LoginIdp(t *testing.T) {
	for _, ok := range []string{"", "partner", "partner-oidc", "Partner_SAML.2", strings.Repeat("a", 255)} {
		if err := config.ValidCloud18LoginIdp(ok); err != nil {
			t.Errorf("%q: %v", ok, err)
		}
	}
	for _, bad := range []string{"a b", "a&b", "a/b", "a?b", "a#b", "a%20", "é", "a\nb", strings.Repeat("a", 256)} {
		if err := config.ValidCloud18LoginIdp(bad); err == nil {
			t.Errorf("%q must be refused", bad)
		}
	}
	// the authorize URL refuses one too (a caller that did not check)
	conf := &config.Config{}
	conf.Cloud18IdentityURL = "https://id.example/realms/cloud18"
	if _, err := conf.Cloud18SSOAuthorizeURL("https://p.example", "s", "c", config.Cloud18SSOMode{IdP: "a&b"}); err == nil {
		t.Errorf("Cloud18SSOAuthorizeURL must refuse an invalid alias")
	}
}

// The login page learns the button from /api/auth/cloud18: idpLabel only with a valid alias and
// Sign in with Cloud18 offered.
func TestCloud18SSOStatusIdpLabel(t *testing.T) {
	_, issuer := newRegisterFakes(t)
	repman := ssoRepman(t, issuer)
	status := func() map[string]interface{} {
		w := httptest.NewRecorder()
		repman.handlerMuxCloud18SSO(w, httptest.NewRequest(http.MethodGet, "/api/auth/cloud18", nil))
		out := map[string]interface{}{}
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
			t.Fatalf("status: %v %s", err, w.Body.String())
		}
		return out
	}
	if _, ok := status()["idpLabel"]; ok {
		t.Fatalf("no alias: no button")
	}
	repman.Conf.Cloud18LoginIdp = "partner-oidc"
	if got := status()["idpLabel"]; got != "Sign in with your organization account" {
		t.Fatalf("no label: the generic text, got %v", got)
	}
	repman.Conf.Cloud18LoginIdpLabel = "  Sign up with Partner  "
	if got := status()["idpLabel"]; got != "Sign up with Partner" {
		t.Fatalf("label: %v", got)
	}
	repman.Conf.Cloud18LoginIdp = "not valid!"
	if _, ok := status()["idpLabel"]; ok {
		t.Fatalf("an invalid alias: no button")
	}
	repman.Conf.Cloud18LoginIdp = "partner-oidc"
	repman.Conf.Cloud18SSOLogin = false
	if out := status(); out["idpLabel"] != nil || out["enabled"] != false {
		t.Fatalf("Sign in with Cloud18 off: no button, got %v", out)
	}
}

// The global settings API: a valid alias is kept, an invalid one refused and the value unchanged.
func TestSetRepmanSettingCloud18LoginIdp(t *testing.T) {
	repman := &ReplicationManager{
		Conf:          &config.Config{Secrets: config.NewSecrets(nil)},
		ConfigManager: newConfigManagerForTest(),
	}
	if err := repman.setRepmanSetting("cloud18-login-idp", " partner-oidc "); err != nil || repman.Conf.Cloud18LoginIdp != "partner-oidc" {
		t.Fatalf("set: %v %q", err, repman.Conf.Cloud18LoginIdp)
	}
	if err := repman.setRepmanSetting("cloud18-login-idp", "a b"); err == nil || repman.Conf.Cloud18LoginIdp != "partner-oidc" {
		t.Fatalf("invalid alias: %v %q", err, repman.Conf.Cloud18LoginIdp)
	}
	if err := repman.setRepmanSetting("cloud18-login-idp-label", "Sign up with Partner"); err != nil || repman.Conf.Cloud18LoginIdpLabel != "Sign up with Partner" {
		t.Fatalf("label: %v %q", err, repman.Conf.Cloud18LoginIdpLabel)
	}
	if err := repman.setRepmanSetting("cloud18-login-idp", ""); err != nil || repman.Conf.Cloud18LoginIdp != "" {
		t.Fatalf("clear: %v %q", err, repman.Conf.Cloud18LoginIdp)
	}
}

// The back office delivers the two keys in the pull repository's cloud18.toml: the instance reads
// them as any key of that file (ReadCloud18Config).
func TestCloud18LoginIdpFromPullConfig(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "cloud18.toml")
	content := "cloud18-subscription-plan-active = \"partner\"\ncloud18-login-idp = \"partner-oidc\"\ncloud18-login-idp-label = \"Sign up with Partner\"\n"
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	conf := &config.Config{}
	conf.ReadCloud18Config(viper.New(), path)
	if conf.Cloud18LoginIdp != "partner-oidc" || conf.Cloud18LoginIdpLabel != "Sign up with Partner" {
		t.Fatalf("from cloud18.toml: %q %q", conf.Cloud18LoginIdp, conf.Cloud18LoginIdpLabel)
	}
}
