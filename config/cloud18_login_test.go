// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package config

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// #2182 review (F4): the logins kept for their realm token are bounded: past the cap the least
// recently used goes, an ended login is dropped, a known login is the same entry.
func TestCloud18LoginTokensBounded(t *testing.T) {
	cloud18LoginTokens.Lock()
	cloud18LoginTokens.m = map[string]*cloud18LoginEntry{}
	cloud18LoginTokens.Unlock()
	now := time.Now()
	first := cloud18LoginEntryFor("rt-first", now)
	for i := 0; i < cloud18LoginTokensMax+10; i++ {
		cloud18LoginEntryFor(fmt.Sprintf("rt-%d", i), now.Add(time.Duration(i+1)*time.Millisecond))
	}
	cloud18LoginTokens.Lock()
	n := len(cloud18LoginTokens.m)
	cloud18LoginTokens.Unlock()
	if n != cloud18LoginTokensMax {
		t.Fatalf("cap %d, got %d entries", cloud18LoginTokensMax, n)
	}
	if again := cloud18LoginEntryFor("rt-first", now); again == first {
		t.Error("the least recently used login must have gone")
	}
	last := fmt.Sprintf("rt-%d", cloud18LoginTokensMax+9)
	if cloud18LoginEntryFor(last, now) != cloud18LoginEntryFor(last, now) {
		t.Error("a known login is the same entry")
	}
	ended := cloud18LoginEntryFor("rt-ended", now)
	ended.refreshEnd = now.Add(-time.Second)
	cloud18LoginEntryFor("rt-new", now)
	cloud18LoginTokens.Lock()
	defer cloud18LoginTokens.Unlock()
	for _, e := range cloud18LoginTokens.m {
		if e == ended {
			t.Error("an ended login is dropped")
		}
	}
}

// #2182 review 3: a refresh token the realm refused (invalid_grant) is not sent again before
// cloud18LoginRefusedWait, then it is (never blocked for good); another 400 is not cached.
func TestCloud18LoginRefusedWait(t *testing.T) {
	var tries atomic.Int32
	var mu sync.Mutex
	answer := `{"error":"invalid_grant","error_description":"Token is not active"}`
	realm := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tries.Add(1)
		mu.Lock()
		a := answer
		mu.Unlock()
		http.Error(w, a, http.StatusBadRequest)
	}))
	defer realm.Close()
	old := cloud18LoginRefusedWait
	cloud18LoginRefusedWait = time.Second
	defer func() { cloud18LoginRefusedWait = old }()
	conf := &Config{Cloud18IdentityURL: realm.URL + "/realms/cloud18"}

	for i := 0; i < 3; i++ {
		if _, err := conf.Cloud18LoginAccess("rt-dead-wait"); err == nil {
			t.Fatal("a refused refresh token gives no token")
		}
	}
	if n := tries.Load(); n != 1 {
		t.Fatalf("within the wait the realm is asked once, got %d", n)
	}
	time.Sleep(1200 * time.Millisecond)
	conf.Cloud18LoginAccess("rt-dead-wait")
	if n := tries.Load(); n != 2 {
		t.Fatalf("after the wait the realm is asked again, got %d", n)
	}

	mu.Lock()
	answer = `{"error":"invalid_request"}`
	mu.Unlock()
	conf.Cloud18LoginAccess("rt-other-400")
	conf.Cloud18LoginAccess("rt-other-400")
	if n := tries.Load(); n != 4 {
		t.Fatalf("a 400 that is not invalid_grant is not cached, got %d", n)
	}
}

// #2182 review 6: the realm's key ids. A failed fetch keeps the known keys and is not a refusal
// (ErrCloud18KeysUnavailable, retried soon); a new key id after a rotation is learnt once the
// refetch interval passed; within it an unknown key id costs no request.
func TestCloud18KeyKnown(t *testing.T) {
	var mu sync.Mutex
	kids, fail, fetches := []string{"k1"}, false, 0
	realm := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		fetches++
		if fail {
			http.Error(w, "down", http.StatusBadGateway)
			return
		}
		keys := []string{}
		for _, k := range kids {
			keys = append(keys, fmt.Sprintf(`{"kid":%q}`, k))
		}
		fmt.Fprintf(w, `{"keys":[%s]}`, strings.Join(keys, ","))
	}))
	defer realm.Close()
	oldRefetch, oldRetry := cloud18KeysRefetch, cloud18KeysRetry
	cloud18KeysRefetch, cloud18KeysRetry = 300*time.Millisecond, 100*time.Millisecond
	defer func() { cloud18KeysRefetch, cloud18KeysRetry = oldRefetch, oldRetry }()
	cloud18Keys.Lock()
	cloud18Keys.issuer, cloud18Keys.kids, cloud18Keys.failed, cloud18Keys.fetching = "", nil, false, false
	cloud18Keys.Unlock()
	conf := &Config{}
	issuer := realm.URL + "/realms/cloud18"
	set := func(k []string, f bool) { mu.Lock(); kids, fail = k, f; mu.Unlock() }
	count := func() int { mu.Lock(); defer mu.Unlock(); return fetches }

	if ok, err := conf.cloud18KeyKnown(issuer, "k1"); !ok || err != nil {
		t.Fatalf("k1 published: %v %v", ok, err)
	}
	if ok, err := conf.cloud18KeyKnown(issuer, "forged"); ok || err != nil || count() != 1 {
		t.Fatalf("an unknown key id within the interval: no request, a refusal (%v %v, %d fetches)", ok, err, count())
	}

	time.Sleep(350 * time.Millisecond)
	set([]string{"k1"}, true)
	if _, err := conf.cloud18KeyKnown(issuer, "k2"); !errors.Is(err, ErrCloud18KeysUnavailable) {
		t.Fatalf("a failed fetch is not a refusal: %v", err)
	}
	if ok, err := conf.cloud18KeyKnown(issuer, "k1"); !ok || err != nil {
		t.Fatalf("a failed fetch keeps the known keys: %v %v", ok, err)
	}

	time.Sleep(150 * time.Millisecond)
	set([]string{"k1", "k2"}, false)
	if ok, err := conf.cloud18KeyKnown(issuer, "k2"); !ok || err != nil {
		t.Fatalf("after the retry delay, the rotated key is learnt: %v %v", ok, err)
	}
}

// #2292: the logout ends the realm session with the newest refresh token kept for the login; the
// kept realm token goes only once the session is gone (ended, or the realm no longer knows the
// refresh token), never after a network error or a 5xx (the next try still has the newest one).
func TestCloud18LoginEnd(t *testing.T) {
	var mu sync.Mutex
	status, answer, sent := http.StatusServiceUnavailable, "", ""
	realm := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.ParseForm()
		mu.Lock()
		defer mu.Unlock()
		if r.URL.Path != "/realms/cloud18/protocol/openid-connect/logout" || r.Method != http.MethodPost || r.Form.Get("client_id") != ConstCloud18LoginClientID {
			http.Error(w, "unexpected", http.StatusNotFound)
			return
		}
		sent = r.Form.Get("refresh_token")
		w.WriteHeader(status)
		fmt.Fprint(w, answer)
	}))
	defer realm.Close()
	conf := &Config{Cloud18IdentityURL: realm.URL + "/realms/cloud18"}
	kept := func(refresh string) bool {
		cloud18LoginTokens.Lock()
		defer cloud18LoginTokens.Unlock()
		_, ok := cloud18LoginTokens.m[cloud18LoginKey(refresh)]
		return ok
	}
	set := func(s int, a string) { mu.Lock(); status, answer = s, a; mu.Unlock() }
	got := func() string { mu.Lock(); defer mu.Unlock(); return sent }

	if err := conf.Cloud18LoginEnd(""); err == nil {
		t.Fatal("no refresh token: an error")
	}
	if err := (&Config{}).Cloud18LoginEnd("rt-x"); err == nil {
		t.Fatal("no realm: an error")
	}

	e := cloud18LoginEntryFor("rt-first", time.Now())
	e.mu.Lock()
	e.refresh = "rt-rotated" // the realm rotated it at a refresh
	e.mu.Unlock()
	if err := conf.Cloud18LoginEnd("rt-first"); err == nil || got() != "rt-rotated" {
		t.Fatalf("a 5xx is an error, the newest refresh token is sent: %v %q", err, got())
	}
	if !kept("rt-first") {
		t.Fatal("after a 5xx the login is kept, with its newest refresh token")
	}
	set(http.StatusNoContent, "")
	if err := conf.Cloud18LoginEnd("rt-first"); err != nil || got() != "rt-rotated" || kept("rt-first") {
		t.Fatalf("ended: no error, the kept token dropped: %v %q %v", err, got(), kept("rt-first"))
	}

	cloud18LoginEntryFor("rt-gone", time.Now())
	set(http.StatusBadRequest, `{"error":"invalid_grant","error_description":"Session not active"}`)
	if err := conf.Cloud18LoginEnd("rt-gone"); err == nil || kept("rt-gone") {
		t.Fatalf("a session the realm no longer has: an error, the kept token dropped: %v %v", err, kept("rt-gone"))
	}
	set(http.StatusNoContent, "")
	if err := conf.Cloud18LoginEnd("rt-never-kept"); err != nil || got() != "rt-never-kept" {
		t.Fatalf("a login not kept (another instance, a restart): its own refresh token: %v %q", err, got())
	}
}

// #2327 review: the instance's login is not asked again within its wait, then it is: the realm out
// of reach waits cloud18InstanceLoginUnreachableWait, a refusal the longer
// cloud18InstanceLoginRefusedWait; a refusal is told apart from an outage (IsCloud18LoginRefusal).
// Within a wait the cached error comes back (no new login); after it, a new login gives a new error.
func TestCloud18InstanceLoginWaits(t *testing.T) {
	down := httptest.NewServer(http.NotFoundHandler())
	down.Close() // connection refused: the realm out of reach
	oldU, oldR := cloud18InstanceLoginUnreachableWait, cloud18InstanceLoginRefusedWait
	cloud18InstanceLoginUnreachableWait, cloud18InstanceLoginRefusedWait = 400*time.Millisecond, time.Hour
	defer func() { cloud18InstanceLoginUnreachableWait, cloud18InstanceLoginRefusedWait = oldU, oldR }()
	ForgetCloud18InstanceLogin()
	defer ForgetCloud18InstanceLogin()

	conf := &Config{Cloud18: true, Cloud18GitUser: "sysops@acme.example", Cloud18GitPassword: "pw",
		Cloud18IdentityURL: down.URL + "/realms/cloud18", OAuthProvider: down.URL}
	_, first := conf.Cloud18InstanceLoginToken()
	if first == nil || IsCloud18LoginRefusal(first) {
		t.Fatalf("a realm out of reach is not a refusal: %v", first)
	}
	if _, again := conf.Cloud18InstanceLoginToken(); again != first {
		t.Fatalf("within the wait the cached error comes back, no new login: %v", again)
	}
	time.Sleep(1200 * time.Millisecond) // three times the outage's wait: no flake on a loaded runner
	if _, later := conf.Cloud18InstanceLoginToken(); later == nil || later == first {
		t.Fatalf("after the wait the login is tried again: %v", later)
	}

	// a refusal waits the refusal's wait (an hour here), not the outage's
	ForgetCloud18InstanceLogin()
	cloud18InstanceLogin.Lock()
	cloud18InstanceLogin.account = cloud18AccountFingerprint("sysops@acme.example", "pw")
	cloud18InstanceLogin.refused, cloud18InstanceLogin.refusedErr = time.Now().Add(cloud18InstanceLoginRefusedWait), ErrCloud18BadCredentials
	cloud18InstanceLogin.Unlock()
	time.Sleep(1200 * time.Millisecond) // three times the outage's wait: no flake on a loaded runner
	if _, err := conf.Cloud18InstanceLoginToken(); err != ErrCloud18BadCredentials || !IsCloud18LoginRefusal(err) {
		t.Fatalf("a refusal is kept past the outage's wait, no new login: %v", err)
	}
}

// TestCloud18Credit: the credit claim of a realm token, a decimal as a string or a number; anything
// else is no credit known.
func TestCloud18Credit(t *testing.T) {
	for _, c := range []struct {
		v    any
		want *float64
	}{
		{"1000.00", ptrFloat(1000)}, {" 12.5 ", ptrFloat(12.5)}, {float64(3), ptrFloat(3)}, {"0", ptrFloat(0)},
		{nil, nil}, {"", nil}, {"ten", nil}, {true, nil}, {"NaN", nil}, {"+Inf", nil},
	} {
		got := cloud18Credit(c.v)
		if (got == nil) != (c.want == nil) || got != nil && *got != *c.want {
			t.Errorf("%#v: %v, want %v", c.v, got, c.want)
		}
	}
}

func ptrFloat(f float64) *float64 { return &f }

// TestCloud18Account: the account claims of a realm token, as the CRM writes them (amounts as strings
// with two decimals), each read as absent when malformed; debit allowed by "true" only.
func TestCloud18Account(t *testing.T) {
	var u Cloud18User
	cloud18AccountClaims{Plan: "pro", Credit: "42.50", CreditAt: "2026-12-18T10:00:00Z", DebitAllowed: "true", DebitLimit: "500.00"}.fill(&u)
	if u.Plan != "pro" || u.Credit == nil || *u.Credit != 42.5 || !u.CreditAt.Equal(time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC)) ||
		!u.DebitAllowed || u.DebitLimit == nil || *u.DebitLimit != 500 {
		t.Fatalf("%+v", u)
	}
	u = Cloud18User{}
	cloud18AccountClaims{Credit: 7.0, DebitAllowed: true}.fill(&u)
	if u.Credit == nil || *u.Credit != 7 || !u.DebitAllowed || u.DebitLimit != nil {
		t.Fatalf("numbers and a JSON true: %+v", u)
	}
	u = Cloud18User{}
	cloud18AccountClaims{}.fill(&u)
	if u.Plan != "" || u.Credit != nil || !u.CreditAt.IsZero() || u.DebitAllowed || u.DebitLimit != nil {
		t.Fatalf("absent: %+v", u)
	}
	u = Cloud18User{}
	cloud18AccountClaims{Plan: strings.Repeat("x", 65), Credit: "lots", CreditAt: "yesterday", DebitAllowed: "yes", DebitLimit: "NaN"}.fill(&u)
	if u.Plan != "" || u.Credit != nil || !u.CreditAt.IsZero() || u.DebitAllowed || u.DebitLimit != nil {
		t.Fatalf("malformed: %+v", u)
	}
}
