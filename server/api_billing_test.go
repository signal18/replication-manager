package server

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	jwt "github.com/golang-jwt/jwt/v5"
	"github.com/signal18/replication-manager/config"
)

func makeJWTWithGitLabToken(t *testing.T, gitlabToken string) string {
	t.Helper()

	repman := &ReplicationManager{}
	repman.initKeys()

	signer := jwt.New(jwt.SigningMethodRS256)
	claims := signer.Claims.(jwt.MapClaims)
	claims["iss"] = "https://api.replication-manager.signal18.io"
	claims["iat"] = time.Now().Unix()
	claims["exp"] = time.Now().Add(time.Hour).Unix()
	claims["jti"] = "1"
	claims["token"] = gitlabToken
	claims["CustomUserInfo"] = map[string]interface{}{
		"Name":     "sso-user@example.com",
		"Password": "encrypted",
		"Role":     "Member",
		"email":    "sso-user@example.com",
		"profile":  "https://gitlab.signal18.io/sso-user",
	}

	sk, err := jwt.ParseRSAPrivateKeyFromPEM(signingKey)
	if err != nil {
		t.Fatalf("makeJWTWithGitLabToken: parse private key: %v", err)
	}

	tokenStr, err := signer.SignedString(sk)
	if err != nil {
		t.Fatalf("makeJWTWithGitLabToken: sign token: %v", err)
	}

	return tokenStr
}

// TestHandlerBillingPersonal_FromSessionClaims: the personal credit is the session's Cloud18
// account, read from the realm token's claims (assistantSessionAccount); the CRM is never called,
// whatever its URL. A session without claims answers an empty object.
func TestHandlerBillingPersonal_FromSessionClaims(t *testing.T) {
	crm := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("the CRM was called: %s %s", r.Method, r.URL.Path)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer crm.Close()

	repman, _ := newTokenTestManager(t)
	repman.Conf.TokenTimeout = 1
	repman.Conf.OAuthProvider = "https://gitlab.signal18.io"
	repman.Conf.Cloud18CrmApiUrl = crm.URL
	repman.initKeys()
	get := func(u config.Cloud18User) *httptest.ResponseRecorder {
		tok, err := repman.issueJWT(repman.cloud18SSOSessionInfo(u, "", ""), "")
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(http.MethodGet, "/api/billing/personal", nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		w := httptest.NewRecorder()
		repman.handlerBillingPersonal(w, req)
		return w
	}

	credit, limit := 42.5, 500.0
	w := get(config.Cloud18User{Email: "carol@example.com", Plan: "pro", Credit: &credit,
		CreditAt: time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC), DebitAllowed: true, DebitLimit: &limit})
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d body=%q", w.Code, w.Body.String())
	}
	var got map[string]interface{}
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatalf("not JSON: %q", w.Body.String())
	}
	if got["cloud18_plan"] != "pro" || got["cloud18_credit"] != 42.5 || got["cloud18_credit_at"] != "2026-12-18T10:00:00Z" ||
		got["cloud18_debit_allowed"] != true || got["cloud18_debit_limit"] != 500.0 {
		t.Fatalf("the session's account: %v", got)
	}

	if w := get(config.Cloud18User{Email: "carol@example.com"}); w.Code != http.StatusOK || strings.TrimSpace(w.Body.String()) != "{}" {
		t.Fatalf("no claims: expected 200 {}, got %d %q", w.Code, w.Body.String())
	}

	req := httptest.NewRequest(http.MethodPost, "/api/billing/personal", nil)
	w = httptest.NewRecorder()
	repman.handlerBillingPersonal(w, req)
	if w.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST: expected 405, got %d", w.Code)
	}
}

func TestHandlerBillingSubscription_ProxiesCRM(t *testing.T) {
	crm := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/users/dbaas/subscription" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if got := r.Header.Get("Authorization"); got != "Bearer user-token" {
			t.Fatalf("unexpected authorization header: %q", got)
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"plan":"starter","status":"active"}`))
	}))
	defer crm.Close()

	repman := &ReplicationManager{Conf: &config.Config{Cloud18CrmApiUrl: crm.URL}}
	tok := makeJWTWithGitLabToken(t, "user-token")

	req := httptest.NewRequest(http.MethodGet, "/api/billing/subscription", nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	w := httptest.NewRecorder()

	repman.handlerBillingSubscription(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected status 200, got %d body=%q", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "starter") {
		t.Fatalf("expected subscription payload, got %q", w.Body.String())
	}
}

func TestHandlerBillingSubscriptionPlans_ProxiesCRM(t *testing.T) {
	crm := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/subscriptions/plans/dbaas" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if r.Method != http.MethodGet {
			t.Fatalf("unexpected method: %s", r.Method)
		}
		if got := r.Header.Get("Authorization"); got != "" {
			t.Fatalf("unexpected authorization header forwarded to CRM: %q", got)
		}
		if got := r.Header.Get("Accept"); got != "application/json" {
			t.Fatalf("unexpected accept header: %q", got)
		}
		w.WriteHeader(http.StatusAccepted)
		_, _ = w.Write([]byte(`{"plans":[{"code":"starter","label":"Starter"}]}`))
	}))
	defer crm.Close()

	repman := &ReplicationManager{Conf: &config.Config{Cloud18CrmApiUrl: crm.URL}}
	tok := makeJWTWithGitLabToken(t, "user-token")

	req := httptest.NewRequest(http.MethodGet, "/api/billing/subscription/plans", nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	w := httptest.NewRecorder()

	repman.handlerBillingSubscriptionPlans(w, req)

	if w.Code != http.StatusAccepted {
		t.Fatalf("expected status 202, got %d body=%q", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "starter") {
		t.Fatalf("expected plans payload passthrough, got %q", w.Body.String())
	}
}

func TestHandlerBillingSubscriptionChange_ProxiesCRM(t *testing.T) {
	crm := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/users/dbaas/subscription" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if r.Method != http.MethodPut {
			t.Fatalf("unexpected method: %s", r.Method)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer user-token" {
			t.Fatalf("unexpected authorization header: %q", got)
		}
		if got := r.Header.Get("Content-Type"); !strings.Contains(got, "application/json") {
			t.Fatalf("unexpected content-type header: %q", got)
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatalf("read body: %v", err)
		}
		if !strings.Contains(string(body), `"subscription":"bronze"`) {
			t.Fatalf("unexpected body: %q", string(body))
		}

		w.WriteHeader(http.StatusAccepted)
		_, _ = w.Write([]byte(`{"ok":true,"subscription":"bronze"}`))
	}))
	defer crm.Close()

	repman := &ReplicationManager{Conf: &config.Config{Cloud18CrmApiUrl: crm.URL}}
	tok := makeJWTWithGitLabToken(t, "user-token")

	req := httptest.NewRequest(http.MethodPost, "/api/billing/subscription/change", strings.NewReader(`{"subscription":"Bronze"}`))
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()

	repman.handlerBillingSubscriptionChange(w, req)

	if w.Code != http.StatusAccepted {
		t.Fatalf("expected status 202, got %d body=%q", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "subscription") {
		t.Fatalf("expected passthrough response body, got %q", w.Body.String())
	}
}

func TestHandlerBillingSubscriptionChange_RequiresSubscription(t *testing.T) {
	repman := &ReplicationManager{Conf: &config.Config{Cloud18CrmApiUrl: "http://127.0.0.1:1"}}
	tok := makeJWTWithGitLabToken(t, "user-token")

	req := httptest.NewRequest(http.MethodPost, "/api/billing/subscription/change", strings.NewReader(`{}`))
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()

	repman.handlerBillingSubscriptionChange(w, req)

	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected status 400, got %d body=%q", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "subscription is required") {
		t.Fatalf("expected subscription required error, got %q", w.Body.String())
	}
}

func TestHandlerBillingSubscriptionChange_CRMUnavailable(t *testing.T) {
	repman := &ReplicationManager{Conf: &config.Config{Cloud18CrmApiUrl: "http://127.0.0.1:1"}}
	tok := makeJWTWithGitLabToken(t, "user-token")

	req := httptest.NewRequest(http.MethodPost, "/api/billing/subscription/change", strings.NewReader(`{"subscription":"developer"}`))
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()

	repman.handlerBillingSubscriptionChange(w, req)

	if w.Code != http.StatusBadGateway {
		t.Fatalf("expected status 502, got %d body=%q", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "CRM API unreachable") {
		t.Fatalf("expected crm unavailable error, got %q", w.Body.String())
	}
}

func TestHandlerBillingSubscriptionChange_BootstrapAndRetry(t *testing.T) {
	var changeCalls int
	var bootstrapCalls int

	crm := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer user-token" {
			t.Fatalf("unexpected authorization header: %q", got)
		}

		switch r.URL.Path {
		case "/api/users/dbaas/subscription":
			if r.Method != http.MethodPut {
				t.Fatalf("unexpected method: %s", r.Method)
			}
			changeCalls++
			if changeCalls == 1 {
				w.WriteHeader(http.StatusPreconditionRequired)
				_, _ = w.Write([]byte(`{"error":"session_bootstrap_required"}`))
				return
			}
			w.WriteHeader(http.StatusAccepted)
			_, _ = w.Write([]byte(`{"ok":true}`))
		case "/api/session/bootstrap":
			if r.Method != http.MethodPost {
				t.Fatalf("unexpected bootstrap method: %s", r.Method)
			}
			bootstrapCalls++
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"ok":true}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer crm.Close()

	repman := &ReplicationManager{Conf: &config.Config{Cloud18CrmApiUrl: crm.URL}}
	tok := makeJWTWithGitLabToken(t, "user-token")

	req := httptest.NewRequest(http.MethodPost, "/api/billing/subscription/change", strings.NewReader(`{"subscription":"bronze"}`))
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()

	repman.handlerBillingSubscriptionChange(w, req)

	if w.Code != http.StatusAccepted {
		t.Fatalf("expected status 202, got %d body=%q", w.Code, w.Body.String())
	}
	if changeCalls != 2 {
		t.Fatalf("expected 2 change calls, got %d", changeCalls)
	}
	if bootstrapCalls != 1 {
		t.Fatalf("expected 1 bootstrap call, got %d", bootstrapCalls)
	}
}

func TestHandlerBillingTransactions_ValidatesQueryParams(t *testing.T) {
	repman := &ReplicationManager{Conf: &config.Config{Cloud18CrmApiUrl: "http://127.0.0.1:1"}}
	tok := makeJWTWithGitLabToken(t, "user-token")

	req := httptest.NewRequest(http.MethodGet, "/api/billing/transactions?direction=sideways", nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	w := httptest.NewRecorder()

	repman.handlerBillingTransactions(w, req)

	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected status 400, got %d body=%q", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "invalid direction") {
		t.Fatalf("expected invalid direction error, got %q", w.Body.String())
	}
}

func TestHandlerBillingTransactions_BootstrapAndRetry(t *testing.T) {
	var txCalls int
	var bootstrapCalls int

	crm := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer user-token" {
			t.Fatalf("unexpected authorization header: %q", got)
		}

		switch r.URL.Path {
		case "/api/users/transactions":
			txCalls++
			if got := r.URL.Query().Get("direction"); got != "desc" {
				t.Fatalf("expected direction=desc, got %q", got)
			}
			if got := r.URL.Query().Get("limit"); got != "20" {
				t.Fatalf("expected limit=20, got %q", got)
			}
			if txCalls == 1 {
				w.WriteHeader(http.StatusPreconditionRequired)
				_, _ = w.Write([]byte(`{"error":"session_bootstrap_required"}`))
				return
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"transactions":[{"id":"tx-1","amount":10}]}`))
		case "/api/session/bootstrap":
			bootstrapCalls++
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"ok":true}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer crm.Close()

	repman := &ReplicationManager{Conf: &config.Config{Cloud18CrmApiUrl: crm.URL}}
	tok := makeJWTWithGitLabToken(t, "user-token")

	req := httptest.NewRequest(http.MethodGet, "/api/billing/transactions?limit=20&offset=0&direction=desc", nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	w := httptest.NewRecorder()

	repman.handlerBillingTransactions(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected status 200, got %d body=%q", w.Code, w.Body.String())
	}
	if txCalls != 2 {
		t.Fatalf("expected 2 transaction calls, got %d", txCalls)
	}
	if bootstrapCalls != 1 {
		t.Fatalf("expected 1 bootstrap call, got %d", bootstrapCalls)
	}
}

func TestHandlerBillingTransactions_DefaultLimit(t *testing.T) {
	crm := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer user-token" {
			t.Fatalf("unexpected authorization header: %q", got)
		}

		if r.URL.Path != "/api/users/transactions" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if got := r.URL.Query().Get("limit"); got != "25" {
			t.Fatalf("expected default limit=25, got %q", got)
		}
		if got := r.URL.Query().Get("direction"); got != "desc" {
			t.Fatalf("expected default direction=desc, got %q", got)
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"transactions":[]}`))
	}))
	defer crm.Close()

	repman := &ReplicationManager{Conf: &config.Config{Cloud18CrmApiUrl: crm.URL}}
	tok := makeJWTWithGitLabToken(t, "user-token")

	req := httptest.NewRequest(http.MethodGet, "/api/billing/transactions", nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	w := httptest.NewRecorder()

	repman.handlerBillingTransactions(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected status 200, got %d body=%q", w.Code, w.Body.String())
	}
}

func TestHandlerBillingTransactions_RejectsLimitAboveMax(t *testing.T) {
	repman := &ReplicationManager{Conf: &config.Config{Cloud18CrmApiUrl: "http://127.0.0.1:1"}}
	tok := makeJWTWithGitLabToken(t, "user-token")

	req := httptest.NewRequest(http.MethodGet, "/api/billing/transactions?limit=101", nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	w := httptest.NewRecorder()

	repman.handlerBillingTransactions(w, req)

	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected status 400, got %d body=%q", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "invalid limit") {
		t.Fatalf("expected invalid limit error, got %q", w.Body.String())
	}
}
