// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package server

// Vigie without a selected cluster (ASSISTANT_PLUGIN.md § The user's context, decided 2026-12-18):
// a question is answered from the asking user's context, gathered here by the program, never chosen
// by the model: the clusters the user sees (as the cluster list shows them), each summarized (its
// topology, its servers by state, its open states counted and its errors named) with the user's
// rights there, and the Cloud18 credit the user's session carries. A question that names one of the
// user's clusters is about it; one that means a single cluster among several is answered by asking
// which. A user who sees no cluster and may create one is offered the New cluster window: for free
// (the instance's admin, the person who registered it, a holder of cluster-create), or paid on the
// self-service path, then only with credit, the rule of the cluster creation itself
// (clusterCreatePathOf).

import (
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/signal18/replication-manager/cluster"
	assistantwire "github.com/signal18/replication-manager/cluster/assistantplugin/wire"
	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/state"
	"github.com/signal18/replication-manager/utils/textdist"
)

// The bounds of a user's context (F4).
const (
	assistantMaxUserClusters = 50
	assistantMaxCritical     = 5
)

// assistantCreditPage is where a Cloud18 member sees and adds credit: the member zone of the website.
const assistantCreditPage = "https://www.signal18.io/members"

// assistantUserAsk is what the API decided for a question of the user's context, read again by
// Prepare when the worker reaches it: the clusters the user sees (by name) with their rights, the
// Cloud18 account of the session, and whether to offer the creation of a cluster.
type assistantUserAsk struct {
	name     string
	clusters []assistantUserCluster
	more     int
	account  cloud18Account
	create   bool
	notes    []string
}

type assistantUserCluster struct {
	name   string
	rights []string
}

// assistantVisibleClusters are the clusters the request's user sees, as the cluster list shows them
// (handlerMuxClusters: the ACL of GET /api/clusters on each), in name order.
func (repman *ReplicationManager) assistantVisibleClusters(r *http.Request) []*cluster.Cluster {
	r2 := r.Clone(r.Context())
	r2.Method = http.MethodGet
	r2.URL.Path = "/api/clusters"
	r2.URL.RawPath = ""
	var out []*cluster.Cluster
	for _, cl := range repman.clustersSnapshot() {
		if ok, _ := repman.IsValidClusterACL(r2, cl); ok {
			out = append(out, cl)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// assistantRightWords name, in the order a person reads them, the grants that let a user do more
// than read a cluster.
var assistantRightWords = []struct{ grant, word string }{
	{config.GrantClusterSettings, "change its settings"},
	{config.GrantClusterSwitchover, "switchover"},
	{config.GrantClusterFailover, "failover"},
	{config.GrantDBBackup, "back up"},
	{config.GrantDBRestore, "restore"},
	{config.GrantProvClusterProvision, "provision"},
	{config.GrantClusterGrant, "manage its accounts"},
	{config.GrantClusterDelete, "delete it"},
}

// assistantRights is what the request's user may do on the cluster beyond reading it (an API
// token's narrowed grants included), with the user's roles there.
func (repman *ReplicationManager) assistantRights(r *http.Request, cl *cluster.Cluster) []string {
	u, ok := repman.requestACLUser(r, cl)
	if !ok {
		return nil
	}
	var out []string
	var roles []string
	for role, on := range u.Roles {
		if on {
			roles = append(roles, role)
		}
	}
	sort.Strings(roles)
	for _, role := range roles {
		out = append(out, "role "+role)
	}
	for _, rw := range assistantRightWords {
		if u.Grants[rw.grant] {
			out = append(out, rw.word)
		}
	}
	return out
}

// assistantRealmWait bounds the wait for the realm's current token at a question: a realm slow or
// out of reach never holds the answer, the session's own claims are read then.
const assistantRealmWait = 2 * time.Second

// assistantSessionAccount is the Cloud18 account of the request's person (the claims
// config.Cloud18PlanClaim, Cloud18CreditClaim in credits, Cloud18CreditAtClaim,
// Cloud18DebitAllowedClaim, Cloud18DebitLimitClaim; absent ones left empty). A session with a
// Cloud18 login reads them from the realm's current token (cloud18CurrentAccount: a balance the CRM
// wrote after the sign-in is read once the token is refreshed, one token lifetime at most). The
// realm's current token is the truth: a claim it no longer carries is absent, even if the sign-in's
// token carried it (the mappers put the claims in every token of the client scope, refreshed ones
// included). A session without a login, or when the realm does not answer within
// assistantRealmWait, reads the claims it was issued with at its sign-in or resume.
func (repman *ReplicationManager) assistantSessionAccount(r *http.Request) cloud18Account {
	info, ok := jwtUserInfo(r)
	if !ok {
		return cloud18Account{}
	}
	if login, _ := info["cloud18"].(string); login != "" {
		email, _ := info["email"].(string)
		if a, ok := repman.cloud18CurrentAccount(login, email, assistantRealmWait); ok {
			return a
		}
	}
	var a cloud18Account
	a.Cloud18Plan, _ = info[config.Cloud18PlanClaim].(string)
	if v, ok := info[config.Cloud18CreditClaim].(float64); ok {
		a.Cloud18Credit = &v
	}
	a.Cloud18CreditAt, _ = info[config.Cloud18CreditAtClaim].(string)
	a.Cloud18DebitAllowed, _ = info[config.Cloud18DebitAllowedClaim].(bool)
	if v, ok := info[config.Cloud18DebitLimitClaim].(float64); ok {
		a.Cloud18DebitLimit = &v
	}
	return a
}

// assistantCreateOffer decides, for a user who sees no cluster, whether Vigie offers the New
// cluster window, with the rule of the cluster creation itself (clusterCreatePathOf, the rule of
// POST /api/clusters/actions/add): offered for free to whoever creates for free; on the
// self-service path, where the creator pays the default unit plan, only when the instance takes
// self-service clusters and the session's account pays: a positive credit, or a contract that
// allows going into debit, with or without a credit claim (decided 2026-12-18; the debit limit is
// not read for the offer). Without a credit claim and without debit, nothing is offered or said. A
// note about a balance says its date (when the CRM wrote it) and when a new one is read: at the
// next renewal of the Cloud18 sign-in (assistantSessionAccount), or at a new sign-in.
func (repman *ReplicationManager) assistantCreateOffer(r *http.Request, a cloud18Account) (offer bool, note string) {
	identity, _, path, _, _ := repman.clusterCreatePathOf(r)
	switch path {
	case clusterCreateFree:
		return true, ""
	case clusterCreateSelfService:
		if st := repman.selfServiceStatusFor(identity); !st.Enabled {
			return false, ""
		}
		switch {
		case a.Cloud18DebitAllowed || a.Cloud18Credit != nil && *a.Cloud18Credit > 0:
			return true, ""
		case a.Cloud18Credit == nil:
			return false, ""
		default:
			asOf := ""
			if a.Cloud18CreditAt != "" {
				asOf = " (as of " + a.Cloud18CreditAt + ")"
			}
			left := "You have no Cloud18 credit left" + asOf
			if *a.Cloud18Credit < 0 {
				left = "Your Cloud18 balance is " + strconv.FormatFloat(*a.Cloud18Credit, 'f', 2, 64) + " credits" + asOf
			}
			return false, left + ", and a cluster here is paid: credit is added on " + assistantCreditPage +
				". Vigie reads the new balance when your Cloud18 sign-in renews, or at your next sign-in."
		}
	}
	return false, ""
}

// assistantUserContext gathers the user's context at ask time: the clusters the user sees with the
// rights there, the credit, the offer to create a cluster.
func (repman *ReplicationManager) assistantUserContext(r *http.Request, visible []*cluster.Cluster) *assistantUserAsk {
	u := &assistantUserAsk{name: repman.GetUserFromRequest(r), account: repman.assistantSessionAccount(r)}
	// the rights are read as for the cluster list, a GET of /api/clusters (assistantRights checks
	// each grant on the cluster for this user; the method is set so that no check reads the POST)
	r2 := r.Clone(r.Context())
	r2.Method = http.MethodGet
	r2.URL.Path = "/api/clusters"
	r2.URL.RawPath = ""
	for i, cl := range visible {
		if i >= assistantMaxUserClusters {
			u.more = len(visible) - assistantMaxUserClusters
			break
		}
		u.clusters = append(u.clusters, assistantUserCluster{name: cl.Name, rights: repman.assistantRights(r2, cl)})
	}
	if len(visible) == 0 {
		// the program says what the user sees, whatever the model writes, and what it offers
		var note string
		u.create, note = repman.assistantCreateOffer(r, u.account)
		if u.create {
			u.notes = append(u.notes, assistantNoClusterNote+" yet: Create a cluster opens the New cluster window.")
		} else {
			u.notes = append(u.notes, assistantNoClusterNote+".")
		}
		if note != "" {
			u.notes = append(u.notes, note)
		}
	}
	return u
}

// assistantNoClusterNote begins the note of a user who sees no cluster.
const assistantNoClusterNote = "You see no cluster on this instance"

// assistantUser is the user's context as the plugin reads it, its clusters read now.
func (repman *ReplicationManager) assistantUser(a *assistantUserAsk) *assistantwire.User {
	if a == nil {
		return nil
	}
	out := &assistantwire.User{Name: a.name, More: a.more, Plan: a.account.Cloud18Plan, Credit: a.account.Cloud18Credit,
		CreditAt: a.account.Cloud18CreditAt, DebitAllowed: a.account.Cloud18DebitAllowed, DebitLimit: a.account.Cloud18DebitLimit, Notes: a.notes}
	for _, c := range a.clusters {
		cl := repman.getClusterByName(c.name)
		if cl == nil {
			continue
		}
		out.Clusters = append(out.Clusters, assistantClusterSummary(cl, c.rights))
	}
	return out
}

// assistantClusterSummary summarizes a cluster: its topology, its database servers by state, its
// open states counted and its errors named (at most assistantMaxCritical).
func assistantClusterSummary(cl *cluster.Cluster, rights []string) assistantwire.ClusterSummary {
	s := assistantwire.ClusterSummary{Name: cl.Name, Topology: cl.GetTopology(), Rights: rights}
	count := map[string]int{}
	for _, srv := range cl.GetServers() {
		if srv != nil {
			count[srv.State]++
		}
	}
	keys := make([]string, 0, len(count))
	for k := range count {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var parts []string
	for _, k := range keys {
		parts = append(parts, fmt.Sprintf("%d %s", count[k], k))
	}
	s.Servers = strings.Join(parts, ", ")
	for _, sm := range []*state.StateMachine{cl.GetStateMachine(), cl.WorkloadStateMachine, cl.SecurityStateMachine, cl.SchemaStateMachine} {
		if sm == nil {
			continue
		}
		errs := sm.GetOpenErrors()
		s.OpenStates += len(errs) + len(sm.GetOpenWarnings())
		for _, e := range errs {
			if len(s.Critical) < assistantMaxCritical {
				s.Critical = append(s.Critical, assistantwire.State{Code: e.ErrNumber, Severity: "ERROR", From: e.ErrFrom, Message: assistantCut(e.ErrDesc)})
			}
		}
	}
	sort.SliceStable(s.Critical, func(i, j int) bool { return s.Critical[i].Code < s.Critical[j].Code })
	return s
}

// assistantWordRe splits a question into the words a cluster's name can be.
var assistantWordRe = regexp.MustCompile(`[\p{L}\p{N}_.-]+`)

// assistantOneClusterRe: the question means one cluster without naming it.
var assistantOneClusterRe = regexp.MustCompile(`(?i)\b(my|this|our)\s+cluster\b|\b(mon|ce|notre)\s+cluster\b`)

// assistantNotNames are words a cluster's name may start with that a question uses for themselves.
var assistantNotNames = map[string]bool{"the": true, "and": true, "how": true, "why": true, "what": true, "can": true, "for": true,
	"with": true, "all": true, "are": true, "not": true, "red": true, "les": true, "des": true, "pour": true, "pourquoi": true,
	"comment": true, "quel": true, "quelle": true, "est": true, "une": true, "cluster": true, "clusters": true}

// assistantResolveCluster finds the cluster a question is about, among the clusters the user sees:
// one it names (a word of the question is the cluster's name, else a word of three letters or more
// starts the name of one and only one, else a word of four letters or more is one edit away from
// one and only one name, two from eight letters: "dve4"), or the only one when the question means
// one cluster ("my cluster"). Several matching a question about one cluster: which is asked (the
// candidates). No match: the question is the user's, answered from their context.
func assistantResolveCluster(question string, visible []*cluster.Cluster) (target *cluster.Cluster, candidates []string) {
	words := assistantWordRe.FindAllString(strings.ToLower(question), -1)
	for i, w := range words {
		words[i] = strings.Trim(w, ".-_")
	}
	var exact, prefix []*cluster.Cluster
	for _, cl := range visible {
		name := strings.ToLower(cl.Name)
		if slices.Contains(words, name) {
			exact = append(exact, cl)
			continue
		}
		for _, w := range words {
			if len(w) >= 3 && len(name) > len(w) && strings.HasPrefix(name, w) && !assistantNotNames[w] {
				prefix = append(prefix, cl)
				break
			}
		}
	}
	switch {
	case len(exact) == 1:
		return exact[0], nil
	case len(exact) > 1:
		return nil, nil // several named: a question about them, answered from the user's context
	case len(prefix) == 1:
		return prefix[0], nil
	case len(prefix) > 1:
		return nil, clusterNames(prefix)
	}
	var near []*cluster.Cluster
	for _, cl := range visible {
		name := strings.ToLower(cl.Name)
		for _, w := range words {
			if len(w) >= 4 && !assistantNotNames[w] && !assistantStateKeyword(w) && assistantSameDigits(w, name) &&
				textdist.Within(w, name, max(1, textdist.Tolerance(w))) {
				near = append(near, cl)
				break
			}
		}
	}
	if len(near) == 1 { // one typo away from one name only; several: none (a word, not a name)
		return near[0], nil
	}
	if assistantOneClusterRe.MatchString(question) {
		switch len(visible) {
		case 1:
			return visible[0], nil
		case 0:
			return nil, nil
		default:
			return nil, clusterNames(visible)
		}
	}
	return nil, nil
}

// assistantSameDigits: two words hold the same digits in the same order. A typo is in the letters:
// dev3 is another cluster than dev4, never dev4 misspelt (a live confusion, 2026-12-18).
func assistantSameDigits(a, b string) bool {
	digits := func(s string) string {
		return strings.Map(func(r rune) rune {
			if r >= '0' && r <= '9' {
				return r
			}
			return -1
		}, s)
	}
	return digits(a) == digits(b)
}

func clusterNames(cls []*cluster.Cluster) []string {
	out := make([]string, 0, len(cls))
	for _, cl := range cls {
		out = append(out, cl.Name)
	}
	return out
}

// assistantWhichCluster is the program's answer to a question about one cluster that matches
// several: which one.
func assistantWhichCluster(candidates []string) assistantwire.Answer {
	shown := candidates
	if len(shown) > 12 {
		shown = shown[:12]
	}
	text := "Which cluster do you mean: " + strings.Join(shown, ", ")
	if len(candidates) > len(shown) {
		text += fmt.Sprintf(" (and %d more)", len(candidates)-len(shown))
	}
	return assistantwire.Answer{Text: text + "? Open it, or name it in your question."}
}

// assistantFold lowers a question and folds its French accents, for the patterns below.
var assistantFold = strings.NewReplacer("é", "e", "è", "e", "ê", "e", "ë", "e", "à", "a", "â", "a", "ô", "o", "î", "i", "ï", "i",
	"û", "u", "ù", "u", "ç", "c", "’", "'")

// The words of a question about the live state of clusters (English and French, folded).
const assistantStateWords = `(errors?|erreurs?|wrong|red|rouges?|down|failed|failing|failures?|issues?|problems?|problemes?|states?|etats?|status|statut|health|healthy|unhealthy|sante|alerts?|alertes?|warnings?|panne|broken)`

var (
	// assistantClustersStateRe: a question about the state of the user's clusters ("Which of my
	// clusters has errors?", "Lesquels de mes clusters sont en erreur ?", "état de mes clusters",
	// "Which cluster is red?"); "which of the servers in this cluster" is about one cluster.
	assistantClustersStateRe = regexp.MustCompile(`\bclusters\b.*\b` + assistantStateWords + `\b|\b` + assistantStateWords + `\b.*\bclusters\b|` +
		`\b(which|lesquels|lequel|quels|quel|quelles?)\s+((of|de)\s+(my|our|the|mes|nos|les)\s+)?clusters?\b.*\b` + assistantStateWords + `\b`)
	// assistantWhatsWrongRe: what is wrong, said without a subject.
	assistantWhatsWrongRe = regexp.MustCompile(`\bwhat'?s wrong\b|\bwhat is wrong\b|\bqu'?est[- ]ce qui ne va pas\b|\bqu'?est[- ]ce qui va pas\b`)
	// assistantHowToRe: a how-to is a documentation question, whatever words it holds.
	assistantHowToRe = regexp.MustCompile(`^\s*(how (do|to|can|should|would)|comment)\b`)
)

// assistantIsClustersState: the question asks the live state of the user's clusters, answered from
// the program's facts, never from the documentation. whatsWrong also counts it when the question
// names no cluster ("what's wrong?" with none selected).
func assistantIsClustersState(question string, whatsWrong bool) bool {
	q := assistantFold.Replace(strings.ToLower(question))
	if assistantHowToRe.MatchString(q) {
		return false
	}
	return assistantClustersStateRe.MatchString(q) || whatsWrong && assistantWhatsWrongRe.MatchString(q)
}

// The bounds of the facts answer: the clusters listed, the errors quoted for each.
const (
	assistantStateMaxClusters = 50
	assistantStateMaxErrors   = 5
)

// assistantClustersStateAnswer is the program's answer to a question about the live state of the
// user's clusters, from the facts only: each cluster the user sees that has open errors, with each
// error's code and message quoted verbatim and its count of warnings, then in one line each the
// clusters with warnings only and those with nothing open.
func assistantClustersStateAnswer(visible []*cluster.Cluster) string {
	if len(visible) == 0 {
		return assistantNoClusterNote + "."
	}
	var withErrors, warningsOnly, nothing []string
	for i, cl := range visible {
		if i >= assistantStateMaxClusters {
			nothing = append(nothing, fmt.Sprintf("(and %d more clusters not read)", len(visible)-assistantStateMaxClusters))
			break
		}
		errs, warnings := assistantOpenStates(cl)
		switch {
		case len(errs) > 0:
			var quoted []string
			for j, e := range errs {
				if j >= assistantStateMaxErrors {
					quoted = append(quoted, fmt.Sprintf("and %d more", len(errs)-assistantStateMaxErrors))
					break
				}
				code, on, _ := strings.Cut(e.ErrNumber, "@")
				where := ""
				if on != "" {
					where = " on " + on
				}
				quoted = append(quoted, fmt.Sprintf("%s%s \"%s\"", code, where, assistantCut(e.ErrDesc)))
			}
			line := fmt.Sprintf("- %s: %s", cl.Name, plural(len(errs), "open error"))
			line += ": " + strings.Join(quoted, "; ")
			if warnings > 0 {
				line += "; " + plural(warnings, "warning")
			}
			withErrors = append(withErrors, line+".")
		case warnings > 0:
			warningsOnly = append(warningsOnly, fmt.Sprintf("%s (%s)", cl.Name, plural(warnings, "warning")))
		default:
			nothing = append(nothing, cl.Name)
		}
	}
	var b strings.Builder
	if len(withErrors) > 0 {
		fmt.Fprintf(&b, "%d of your %s %s open errors:\n%s", len(withErrors), plural(len(visible), "cluster"),
			map[bool]string{true: "has", false: "have"}[len(withErrors) == 1], strings.Join(withErrors, "\n"))
	} else {
		fmt.Fprintf(&b, "None of your %s has an open error.", plural(len(visible), "cluster"))
	}
	if len(warningsOnly) > 0 {
		b.WriteString("\nWarnings only: " + strings.Join(warningsOnly, ", ") + ".")
	}
	if len(nothing) > 0 {
		b.WriteString("\nNothing open: " + strings.Join(nothing, ", ") + ".")
	}
	return b.String()
}

// assistantOpenStates are a cluster's open errors of every domain, by code, and its count of open
// warnings: what the state answers and the next step read.
func assistantOpenStates(cl *cluster.Cluster) (errs []state.StateHttp, warnings int) {
	for _, sm := range []*state.StateMachine{cl.GetStateMachine(), cl.WorkloadStateMachine, cl.SecurityStateMachine, cl.SchemaStateMachine} {
		if sm == nil {
			continue
		}
		errs = append(errs, sm.GetOpenErrors()...)
		warnings += len(sm.GetOpenWarnings())
	}
	sort.Slice(errs, func(a, b int) bool { return errs[a].ErrNumber < errs[b].ErrNumber })
	return errs, warnings
}

// plural writes a count and its noun.
func plural(n int, noun string) string {
	if n == 1 {
		return "1 " + noun
	}
	return fmt.Sprintf("%d %ss", n, noun)
}

// assistantClustersStateAnswerFor answers a question about the live state of the user's clusters at
// once, from the program's facts: no model, no queue. The answer offers what the user's context
// offers (Create a cluster for a user who sees none) with its notes.
func (repman *ReplicationManager) assistantClustersStateAnswerFor(r *http.Request, visible []*cluster.Cluster) assistantwire.Answer {
	a := assistantwire.Answer{Text: assistantClustersStateAnswer(visible)}
	if len(visible) == 0 {
		u := repman.assistantUserContext(r, visible)
		for _, n := range u.notes {
			if !strings.HasPrefix(n, assistantNoClusterNote) { // the answer says it
				a.Notes = append(a.Notes, n)
			}
		}
		if u.create {
			a.Text = assistantNoClusterNote + " yet."
			a.Actions = append(a.Actions, assistantCreateAction)
		}
	}
	return a
}

// assistantCreateAction is the Create a cluster flow.
var assistantCreateAction = assistantwire.Action{Kind: assistantwire.ActionFlow, Name: assistantwire.FlowCreateCluster, Label: "Create a cluster"}
