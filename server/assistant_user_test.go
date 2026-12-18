// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package server

import (
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/signal18/replication-manager/cluster"
	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/state"
)

func namedClusters(names ...string) []*cluster.Cluster {
	var out []*cluster.Cluster
	for _, n := range names {
		out = append(out, &cluster.Cluster{Name: n})
	}
	return out
}

// TestAssistantResolveCluster: a question names one of the user's clusters (its name, or the
// start of one name only), means one without naming it (my cluster), or is the user's.
func TestAssistantResolveCluster(t *testing.T) {
	visible := namedClusters("dev3", "dev4", "dev4-dwh", "prod")
	cases := []struct {
		q          string
		target     string
		candidates []string
	}{
		{"Why is dev3 red?", "dev3", nil},
		{"why is dev4 red", "dev4", nil}, // the exact name, not the clusters it starts
		{"Pourquoi dev4-dwh est en erreur ?", "dev4-dwh", nil},
		{"Why is dev red?", "", []string{"dev3", "dev4", "dev4-dwh"}},
		{"What about pro?", "prod", nil},
		{"Compare dev3 and dev4", "", nil}, // several named: the user's context answers
		{"How do I set failover-limit?", "", nil},
		{"Is my cluster healthy?", "", []string{"dev3", "dev4", "dev4-dwh", "prod"}},
		{"Comment va mon cluster ?", "", []string{"dev3", "dev4", "dev4-dwh", "prod"}},
		{"How do I add a replica to the cluster?", "", nil}, // a how-to, not one cluster
		{"Why are all the servers red?", "", nil},           // "all", "red": words of the question
	}
	for _, c := range cases {
		target, candidates := assistantResolveCluster(c.q, visible)
		got := ""
		if target != nil {
			got = target.Name
		}
		if got != c.target || !slices.Equal(candidates, c.candidates) {
			t.Errorf("%q: %q %v, want %q %v", c.q, got, candidates, c.target, c.candidates)
		}
	}
	if target, _ := assistantResolveCluster("Is my cluster healthy?", namedClusters("only")); target == nil || target.Name != "only" {
		t.Errorf("the only cluster: %v", target)
	}
	if target, candidates := assistantResolveCluster("Is my cluster healthy?", nil); target != nil || candidates != nil {
		t.Error("no cluster: the user's context")
	}
	if a := assistantWhichCluster([]string{"dev3", "dev4"}); !strings.Contains(a.Text, "dev3, dev4?") {
		t.Errorf("%q", a.Text)
	}
}

// sessionRequest is a request of a signed-in session: a local account (its password as the session
// carries it) or a Cloud18 one (no password, a profile), with the credit claim when given.
func sessionRequest(t *testing.T, repman *ReplicationManager, user, password string, sso bool, credit *float64) *http.Request {
	t.Helper()
	info := map[string]any{"Name": user, "Role": "Member", "Password": password}
	if sso {
		// a Cloud18 member's session: it carries its realm token (isCloud18LoginSession)
		info["email"], info["profile"], info["Password"] = user, repman.Conf.OAuthProvider, ""
		info["cloud18_token"] = repman.Conf.GetEncryptedString("a-realm-token")
		if credit != nil {
			info[config.Cloud18CreditClaim] = *credit
			info[config.Cloud18PlanClaim] = "member"
			info[config.Cloud18CreditAtClaim] = "2026-12-18T10:00:00Z"
		}
	}
	tok, err := repman.issueJWT(info, "")
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest(http.MethodPost, "/api/assistant/actions/ask", nil)
	r.Header.Set("Authorization", "Bearer "+tok)
	r.RemoteAddr = "10.0.0.9:1234"
	return r
}

// TestAssistantUserContext: the clusters a user sees, as the cluster list shows them, with the
// rights there; the credit of the session; the offer to create a cluster, by the rule of the cluster
// creation (free for the admin and the registered owner, paid on the self-service path, then only
// with credit, and said so without).
func TestAssistantUserContext(t *testing.T) {
	repman, cl := newTokenTestManager(t)
	repman.Conf.TokenTimeout = 1
	repman.Conf.OAuthProvider = "https://gitlab.signal18.io"
	repman.initKeys()
	other := &cluster.Cluster{Name: "c2", Conf: &config.Config{Secrets: config.NewSecrets(map[string]config.Secret{})}, APIUsers: map[string]cluster.APIUser{},
		Grants: config.GetGrantType(), Roles: config.GetRoleType(), SecurityLogrus: cl.SecurityLogrus}
	repman.Clusters[other.Name] = other

	alice := sessionRequest(t, repman, "alice", "x", false, nil)
	visible := repman.assistantVisibleClusters(alice)
	if len(visible) != 1 || visible[0].Name != "c1" {
		t.Fatalf("alice sees c1 only: %v", clusterNames(visible))
	}
	u := repman.assistantUserContext(alice, visible)
	if len(u.clusters) != 1 || !slices.Contains(u.clusters[0].rights, "switchover") || u.create || u.account.Cloud18Credit != nil {
		t.Fatalf("alice: %+v", u)
	}
	bob := sessionRequest(t, repman, "bob", "y", false, nil)
	if u := repman.assistantUserContext(bob, repman.assistantVisibleClusters(bob)); len(u.clusters) != 1 || len(u.clusters[0].rights) != 0 {
		t.Fatalf("bob reads c1 only: %+v", u.clusters)
	}
	if s := repman.assistantUser(u); s == nil || len(s.Clusters) != 1 || s.Clusters[0].Name != "c1" {
		t.Fatalf("summaries: %+v", s)
	}

	// an SSO user without any cluster here, self-service off: nothing offered, nothing said
	carol := sessionRequest(t, repman, "carol@example.com", "", true, nil)
	if v := repman.assistantVisibleClusters(carol); len(v) != 0 {
		t.Fatalf("carol sees nothing: %v", clusterNames(v))
	}
	if u := repman.assistantUserContext(carol, nil); u.create || len(u.notes) != 1 || u.notes[0] != assistantNoClusterNote+"." {
		t.Fatalf("carol, self-service off: %+v", u)
	}
	// self-service on: the creation is paid; without a credit claim nothing is offered or said
	repman.Conf.Cloud18 = true
	repman.Conf.Cloud18SelfServiceClusters = true
	repman.Conf.Cloud18SelfServiceMaxClustersPerUser = 2
	repman.Conf.ProvOrchestrator = config.ConstOrchestratorOpenSVC
	if u := repman.assistantUserContext(carol, nil); u.create || len(u.notes) != 1 {
		t.Fatalf("carol, no credit claim: nothing about credit: %+v", u)
	}
	credit := 25.0
	if u := repman.assistantUserContext(sessionRequest(t, repman, "carol@example.com", "", true, &credit), nil); !u.create || u.account.Cloud18Credit == nil ||
		*u.account.Cloud18Credit != 25 || u.account.Cloud18Plan != "member" || u.account.Cloud18CreditAt != "2026-12-18T10:00:00Z" || len(u.notes) != 1 ||
		!strings.Contains(u.notes[0], "Create a cluster") {
		t.Fatalf("carol with credit (the session's plan, credit and its date): %+v", u)
	}
	none := 0.0
	u = repman.assistantUserContext(sessionRequest(t, repman, "carol@example.com", "", true, &none), nil)
	if u.create || len(u.notes) != 2 || !strings.Contains(u.notes[1], assistantCreditPage) ||
		!strings.Contains(u.notes[1], "no Cloud18 credit left (as of 2026-12-18T10:00:00Z)") || !strings.Contains(u.notes[1], "next sign-in") {
		t.Fatalf("carol without credit (its date, when a new balance is read): %+v", u)
	}
	owed := -5.0
	if u := repman.assistantUserContext(accountRequest(t, repman, "carol@example.com", config.Cloud18User{Credit: &owed}), nil); u.create ||
		len(u.notes) != 2 || !strings.Contains(u.notes[1], "Your Cloud18 balance is -5.00 credits") {
		t.Fatalf("carol in debit without a contract allowing it: the balance said: %+v", u)
	}
	// a contract that allows going into debit: offered without credit, nothing said about the balance
	if u := repman.assistantUserContext(accountRequest(t, repman, "carol@example.com", config.Cloud18User{Credit: &none, DebitAllowed: true}), nil); !u.create || len(u.notes) != 1 {
		t.Fatalf("carol, no credit but debit allowed: %+v", u)
	}
	if u := repman.assistantUserContext(accountRequest(t, repman, "carol@example.com", config.Cloud18User{DebitAllowed: true}), nil); !u.create {
		t.Fatalf("carol, debit allowed and no credit claim: %+v", u)
	}
	if u := repman.assistantUserContext(accountRequest(t, repman, "carol@example.com", config.Cloud18User{Credit: &none}), nil); u.create || len(u.notes) != 2 {
		t.Fatalf("carol, no credit and no debit: not offered, said: %+v", u)
	}
	// the person who registered the instance creates for free, whatever the credit
	repman.Conf.Cloud18GitUser = "owner@example.com"
	if u := repman.assistantUserContext(sessionRequest(t, repman, "owner@example.com", "", true, &none), nil); !u.create || len(u.notes) != 1 {
		t.Fatalf("the registered owner: %+v", u)
	}
}

// TestClusterCreatePathFree: the instance's admin and the registered owner create for free, also
// where they hold no grant (an instance with no cluster yet); an API token never takes that path.
func TestClusterCreatePathFree(t *testing.T) {
	repman, _ := newTokenTestManager(t)
	repman.Conf.TokenTimeout = 1
	repman.Conf.OAuthProvider = "https://gitlab.signal18.io"
	repman.initKeys()
	repman.Conf.Cloud18GitUser = "owner@example.com"
	owner := accountRequest(t, repman, "owner@example.com", config.Cloud18User{})
	if _, _, path, status, _ := repman.clusterCreatePathOf(owner); path != clusterCreateFree || status != 0 {
		t.Errorf("the registered owner, in a Cloud18 session: path %d status %d", path, status)
	}
	if _, _, self, status, _ := repman.clusterAddAuthorize(owner); self || status != 0 {
		t.Errorf("the registered owner creates outside self-service: self %v status %d", self, status)
	}
	// the same email in a session of the OAuth provider (no realm token or login): its email may
	// not be verified, so not the registered person's free path
	if _, _, path, _, _ := repman.clusterCreatePathOf(ssoRequest(t, repman, "owner@example.com")); path != clusterCreateSelfService {
		t.Errorf("the registered owner's email in an OAuth session takes the self-service path: %d", path)
	}
	if _, _, path, _, _ := repman.clusterCreatePathOf(ssoRequest(t, repman, "someone@example.com")); path != clusterCreateSelfService {
		t.Errorf("another SSO identity takes the self-service path: %d", path)
	}
	// a local account named as the registered person: never that person's free path
	if _, _, path, _, _ := repman.clusterCreatePathOf(localRequest(t, repman, "owner@example.com")); path == clusterCreateFree {
		t.Error("a local account of the registered person's name must not create for free")
	}
	// an API token of the registered person: its narrowed grants decide alone
	repman.Conf.Cloud18GitUser = "alice"
	if _, _, path, _, _ := repman.clusterCreatePathOf(localRequest(t, repman, "alice")); path == clusterCreateFree {
		t.Error("alice is a local account: not the registered person's path")
	}
	tok, err := repman.createAPIToken("alice", APITokenForm{Label: "ci", Grants: "db-show"}, "10.0.0.1:1")
	if err != nil {
		t.Fatal(err)
	}
	r := bearerRequest(tok.Token, "/api/clusters/actions/add/x")
	if repman.isFreeClusterCreator(r, "alice", true) {
		t.Error("an API token never takes the free path")
	}
	repman.Conf.Cloud18GitUser = "owner@example.com"
	// the admin login on an instance with no cluster yet
	repman.Clusters = map[string]*cluster.Cluster{}
	if _, _, path, _, _ := repman.clusterCreatePathOf(localRequest(t, repman, "admin")); path != clusterCreateFree {
		t.Errorf("the admin on an empty instance: %d", path)
	}
	if _, _, path, _, _ := repman.clusterCreatePathOf(localRequest(t, repman, "bob")); path != clusterCreateRefused {
		t.Errorf("a local account without grant: %d", path)
	}
}

// TestAssistantClustersStateQuestion: the questions about the live state of the user's clusters,
// English and French, go to the program's facts; a how-to or a documentation question does not.
func TestAssistantClustersStateQuestion(t *testing.T) {
	for _, q := range []string{"Which of my clusters has errors?", "Lesquels de mes clusters sont en erreur ?", "état de mes clusters",
		"Are my clusters healthy?", "Quels clusters ont des alertes ?", "Which cluster is red?"} {
		if !assistantIsClustersState(q, false) {
			t.Errorf("%q is a question about the state of the clusters", q)
		}
	}
	if !assistantIsClustersState("What's wrong?", true) || assistantIsClustersState("What's wrong?", false) {
		t.Error("what's wrong: the clusters' state only without a cluster")
	}
	for _, q := range []string{"How do I set the backup retention?", "How do I create a cluster?", "How do I fix errors on my clusters?",
		"What does failover-limit do?", "Comment changer la rétention des sauvegardes ?",
		"Which of the servers in this cluster have errors?", "What do the cluster states mean?"} {
		if assistantIsClustersState(q, true) {
			t.Errorf("%q is not a question about the state of the clusters", q)
		}
	}
}

// stateCluster is a cluster with these open states (code -> ERROR or WARNING).
func stateCluster(t *testing.T, name string, states map[string]string) *cluster.Cluster {
	t.Helper()
	sm := new(state.StateMachine)
	sm.Init()
	for code, sev := range states {
		sm.AddState(code, state.State{ErrType: sev, ErrDesc: "message of " + code, ErrFrom: "TOPO"})
	}
	return &cluster.Cluster{Name: name, StateMachine: sm}
}

// TestAssistantClustersStateAnswer: the facts answer quotes each open error of each cluster with
// its message, counts the warnings, and sums up the clusters with warnings only or nothing open.
func TestAssistantClustersStateAnswer(t *testing.T) {
	visible := []*cluster.Cluster{
		stateCluster(t, "dev3", map[string]string{"ERR00010": "ERROR", "ERR00012": "ERROR", "WARN0084": "WARNING"}),
		stateCluster(t, "dev4", map[string]string{"WARN0139": "WARNING", "WARN0070": "WARNING"}),
		stateCluster(t, "prod", nil),
	}
	got := assistantClustersStateAnswer(visible)
	want := "1 of your 3 clusters has open errors:\n" +
		"- dev3: 2 open errors: ERR00010 \"message of ERR00010\"; ERR00012 \"message of ERR00012\"; 1 warning.\n" +
		"Warnings only: dev4 (2 warnings).\n" +
		"Nothing open: prod."
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
	if got := assistantClustersStateAnswer(visible[2:]); got != "None of your 1 cluster has an open error.\nNothing open: prod." {
		t.Fatalf("%q", got)
	}
	if got := assistantClustersStateAnswer(nil); got != assistantNoClusterNote+"." {
		t.Fatalf("%q", got)
	}
}

// TestAssistantResolveFalsePositives: words of a question that start cluster names.
func TestAssistantResolveFalsePositives(t *testing.T) {
	visible := namedClusters("production", "prod-eu", "all-in-one", "redis-cache", "howto")
	cases := []struct {
		q          string
		target     string
		candidates []string
	}{
		{"Is production down?", "production", nil},
		{"What about prod?", "", []string{"production", "prod-eu"}}, // several start with it: which
		{"Why are all servers red?", "", nil},                       // "all", "red" are the question's words
		{"How do I set the backup retention?", "", nil},             // "how" is a question word
		{"Is the redis cache full?", "", nil},                       // "redis" is a word of three letters or more...
	}
	for _, c := range cases {
		target, candidates := assistantResolveCluster(c.q, visible)
		got := ""
		if target != nil {
			got = target.Name
		}
		if c.q == "Is the redis cache full?" {
			// ...that starts one name only: resolved, the known limit of the prefix rule
			if got != "redis-cache" {
				t.Errorf("%q: %q", c.q, got)
			}
			continue
		}
		if got != c.target || !slices.Equal(candidates, c.candidates) {
			t.Errorf("%q: %q %v, want %q %v", c.q, got, candidates, c.target, c.candidates)
		}
	}
}

// TestAssistantUserHandlers: the questions without a cluster need a session and the plugin.
func TestAssistantUserHandlers(t *testing.T) {
	repman, _ := newTokenTestManager(t)
	repman.Conf.TokenTimeout = 1
	repman.initKeys()
	repman.Conf.AssistantEnabled = true
	repman.Conf.ShareDir = t.TempDir()
	defer repman.assistant().Close()
	rec := httptest.NewRecorder()
	repman.handlerMuxAssistantUserAsk(rec, httptest.NewRequest(http.MethodPost, "/api/assistant/actions/ask", strings.NewReader(`{"question":"x"}`)))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("without a session: %d", rec.Code)
	}
	r := sessionRequest(t, repman, "alice", "x", false, nil)
	r.Body = io.NopCloser(strings.NewReader(`{"question":"Which of my clusters has errors?"}`))
	rec = httptest.NewRecorder()
	repman.handlerMuxAssistantUserAsk(rec, r)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("without the plugin: %d %s", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	r = sessionRequest(t, repman, "alice", "x", false, nil)
	r = setMuxVars(r, map[string]string{"requestId": "nope"})
	repman.handlerMuxAssistantUserCancel(rec, r)
	if rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), "no such request") {
		t.Fatalf("cancel of another's or no request: %d %s", rec.Code, rec.Body.String())
	}
}

// TestAssistantSessionAccount: the Cloud18 account of a sign-in (the realm token's plan, credit, debit
// and its date) goes through the session the sign-in issues (cloud18SSOSessionInfo, as at a
// Sign in with Cloud18 and at a resume) to what Vigie reads; absent claims stay absent.
func TestAssistantSessionAccount(t *testing.T) {
	repman, _ := newTokenTestManager(t)
	repman.Conf.TokenTimeout = 1
	repman.Conf.OAuthProvider = "https://gitlab.signal18.io"
	repman.initKeys()
	request := func(u config.Cloud18User) *http.Request {
		tok, err := repman.issueJWT(repman.cloud18SSOSessionInfo(u, "", ""), "")
		if err != nil {
			t.Fatal(err)
		}
		r := httptest.NewRequest(http.MethodPost, "/api/assistant/actions/ask", nil)
		r.Header.Set("Authorization", "Bearer "+tok)
		return r
	}
	credit := 12.5
	at := time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC)
	limit := 500.0
	a := repman.assistantSessionAccount(request(config.Cloud18User{Email: "carol@example.com", Plan: "pro", Credit: &credit, CreditAt: at,
		DebitAllowed: true, DebitLimit: &limit}))
	if a.Cloud18Plan != "pro" || a.Cloud18Credit == nil || *a.Cloud18Credit != 12.5 || a.Cloud18CreditAt != "2026-12-18T10:00:00Z" ||
		!a.Cloud18DebitAllowed || a.Cloud18DebitLimit == nil || *a.Cloud18DebitLimit != 500 {
		t.Fatalf("the sign-in's account: %+v", a)
	}
	if a := repman.assistantSessionAccount(request(config.Cloud18User{Email: "carol@example.com"})); a != (cloud18Account{}) {
		t.Fatalf("no claims, nothing read: %+v", a)
	}
}

// TestAssistantVisibleClustersToken: Vigie's clusters are the cluster list's, for an API token too:
// the session of the token's owner sees all of the owner's clusters; a token narrowed to some
// clusters never sees another, and lists none, as GET /api/clusters lists none for it (the list's
// URL is outside a cluster's scope, tokenURLInScope): it asks about its clusters by name.
func TestAssistantVisibleClustersToken(t *testing.T) {
	repman, cl := newTokenTestManager(t)
	repman.Conf.TokenTimeout = 1
	repman.initKeys()
	c2 := &cluster.Cluster{Name: "c2", Conf: &config.Config{Secrets: config.NewSecrets(map[string]config.Secret{})}, APIUsers: map[string]cluster.APIUser{},
		Grants: config.GetGrantType(), Roles: config.GetRoleType(), SecurityLogrus: cl.SecurityLogrus}
	alice := cluster.APIUser{User: "alice", Password: "x", Roles: map[string]bool{}}
	c2.SetUserGrants(&alice, "db-show cluster-switchover grant-show token")
	c2.APIUsers["alice"] = alice
	repman.Clusters[c2.Name] = c2
	repman.ClusterList = append(repman.ClusterList, c2.Name)
	if got := clusterNames(repman.assistantVisibleClusters(sessionRequest(t, repman, "alice", "x", false, nil))); !slices.Equal(got, []string{"c1", "c2"}) {
		t.Fatalf("alice's session sees both: %v", got)
	}
	tok, err := repman.createAPIToken("alice", APITokenForm{Label: "ci", Grants: "db-show", Clusters: []string{"c1"}}, "10.0.0.1:1")
	if err != nil {
		t.Fatal(err)
	}
	if got := clusterNames(repman.assistantVisibleClusters(bearerRequest(tok.Token, "/api/assistant/actions/ask"))); len(got) != 0 {
		t.Fatalf("a token narrowed to c1 lists what the cluster list gives it, none: %v", got)
	}
}

// TestAssistantSessionAccountRefreshed: a session with a Cloud18 login reads the plan and credit of
// the realm's current token, so a balance the CRM wrote after the sign-in reaches Vigie without a
// new sign-in; a login the realm refuses falls back to the claims the session was issued with.
func TestAssistantSessionAccountRefreshed(t *testing.T) {
	f, repman := resumeRepman(t)
	// as the CRM writes them: amounts as strings with two decimals, debit as "true"
	f.account = map[string]jwt.MapClaims{resumePerson: {config.Cloud18PlanClaim: "pro", config.Cloud18CreditClaim: "40.00",
		config.Cloud18CreditAtClaim: "2026-12-18T12:00:00Z", config.Cloud18DebitAllowedClaim: "true", config.Cloud18DebitLimitClaim: "500.00"}}
	refresh := "rt-" + resumePerson
	stale := 0.0
	raw, err := repman.issueCloud18Session(repman.cloud18SSOSessionInfo(config.Cloud18User{Email: resumePerson, Plan: "free", Credit: &stale},
		repman.Conf.GetEncryptedString(refresh), "a"), "", refresh)
	if err != nil {
		t.Fatal(err)
	}
	ask := func() *http.Request {
		r := httptest.NewRequest(http.MethodPost, "/api/assistant/actions/ask", nil)
		r.Header.Set("Authorization", "Bearer "+raw)
		return r
	}
	a := repman.assistantSessionAccount(ask())
	if a.Cloud18Plan != "pro" || a.Cloud18Credit == nil || *a.Cloud18Credit != 40 || a.Cloud18CreditAt != "2026-12-18T12:00:00Z" ||
		!a.Cloud18DebitAllowed || a.Cloud18DebitLimit == nil || *a.Cloud18DebitLimit != 500 {
		t.Fatalf("the realm's current token: %+v", a)
	}
	// the login ended at the realm (a logout elsewhere): the session's own claims
	t.Cleanup(func() { cloud18AccountReads.Delete(refresh) }) // the failed read is kept a while
	config.ForgetCloud18Logins()
	f.ended = map[string]bool{refresh: true}
	a = repman.assistantSessionAccount(ask())
	if a.Cloud18Plan != "free" || a.Cloud18Credit == nil || *a.Cloud18Credit != 0 || a.Cloud18DebitAllowed {
		t.Fatalf("a refused login reads the session's claims: %+v", a)
	}
}

// accountRequest is a request of a Cloud18 member's session as a Sign in with Cloud18 issues it
// (cloud18SSOSessionInfo: its realm token kept), with the account u's claims carry.
func accountRequest(t *testing.T, repman *ReplicationManager, email string, u config.Cloud18User) *http.Request {
	t.Helper()
	u.Email = email
	tok, err := repman.issueJWT(repman.cloud18SSOSessionInfo(u, "", "a-realm-token"), "")
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest(http.MethodPost, "/api/assistant/actions/ask", nil)
	r.Header.Set("Authorization", "Bearer "+tok)
	r.RemoteAddr = "10.0.0.9:1234"
	return r
}

// TestCloud18CurrentAccountShared: a question asked while a read of the same login runs waits for
// that read and gets its account (no second call to the realm); another person's session never
// gets it; a read that does not end within the wait answers false.
func TestCloud18CurrentAccountShared(t *testing.T) {
	_, repman := resumeRepman(t)
	refresh := "rt-" + resumePerson
	login := repman.Conf.GetEncryptedString(refresh)
	read := &cloud18AccountRead{done: make(chan struct{})}
	cloud18AccountReads.Store(refresh, read)
	t.Cleanup(func() { cloud18AccountReads.Delete(refresh) })
	type got struct {
		a  cloud18Account
		ok bool
	}
	mine, other := make(chan got, 1), make(chan got, 1)
	go func() { a, ok := repman.cloud18CurrentAccount(login, resumePerson, 5*time.Second); mine <- got{a, ok} }()
	go func() { a, ok := repman.cloud18CurrentAccount(login, resumeOther, 5*time.Second); other <- got{a, ok} }()
	time.Sleep(50 * time.Millisecond) // both wait on the read
	credit := 3.0
	read.a, read.email, read.ok = cloud18Account{Cloud18Credit: &credit}, resumePerson, true
	close(read.done)
	if g := <-mine; !g.ok || g.a.Cloud18Credit == nil || *g.a.Cloud18Credit != 3 {
		t.Fatalf("the waiting question gets the running read's account: %+v", g)
	}
	if g := <-other; g.ok {
		t.Fatalf("another person's session never gets it: %+v", g)
	}
	stuck := &cloud18AccountRead{done: make(chan struct{})}
	cloud18AccountReads.Store(refresh, stuck)
	if _, ok := repman.cloud18CurrentAccount(login, resumePerson, 30*time.Millisecond); ok {
		t.Fatal("a read that does not end within the wait answers false")
	}
	// a failed read is kept a while: a question meanwhile answers false at once, without waiting
	failed := &cloud18AccountRead{done: make(chan struct{})}
	close(failed.done)
	cloud18AccountReads.Store(refresh, failed)
	start := time.Now()
	if _, ok := repman.cloud18CurrentAccount(login, resumePerson, 5*time.Second); ok || time.Since(start) > time.Second {
		t.Fatalf("a failed read kept: false at once, got %v after %v", ok, time.Since(start))
	}
}
