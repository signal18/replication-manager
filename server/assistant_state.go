// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package server

import (
	"fmt"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/signal18/replication-manager/cluster"
	assistantwire "github.com/signal18/replication-manager/cluster/assistantplugin/wire"
	"github.com/signal18/replication-manager/utils/dbhelper"
	"github.com/signal18/replication-manager/utils/textdist"
)

// The state of one cluster, asked in any words ("quel est le status de dev4", "how is dev4?",
// "what's wrong with my cluster?"): a question for information, answered by the program from the
// facts the cluster's page shows (ASSISTANT_PLUGIN.md § The state of a cluster), never by the
// documentation nor the model; an action is only suggested under the answer.

// assistantStateKeywords are the words of a question about a cluster's state (folded); a word one
// edit away (two from eight letters) is read as one of them ("statsu", "helth").
var assistantStateKeywords = []string{"status", "statut", "state", "states", "etat", "etats", "health", "healthy", "sante", "situation"}

var (
	// assistantHowIsRe: "how is dev4?", "how's my cluster doing", "comment va dev4 ?" (folded): the
	// phrase, then the cluster and nothing else.
	assistantHowIsRe = regexp.MustCompile(`^\s*(how(\s+is|'s|s|\s+are)|comment\s+(va|vont|se\s+porte|se\s+portent))\s+` +
		`((the|my|this|our|le|mon|ce|notre)\s+)?(cluster\s+)?\S+(\s+(doing|going|today|now|looking|aujourd'hui|maintenant))?\s*[?!.]*\s*$`)
	// assistantWrongRe: what is wrong with a cluster, whether it is fine (folded).
	assistantWrongRe = regexp.MustCompile(`\bwhat'?s\s+(wrong|up)\s+with\b|\bwhat\s+is\s+wrong\b|\bqu'?est[- ]ce\s+qui\s+(ne\s+)?va\s+pas\b|` +
		`\bqu'?est[- ]ce\s+qui\s+cloche\b|\bca\s+va\b|\bva\s+bien\b|\bis\s+\S+\s+(ok|okay|fine|healthy)\b`)
	// assistantWhyDownRe: why a cluster is failed, down, stopped, red (folded): "pourquoi dev3 est en
	// échec ?", "why is dev3 down?". A question that holds an error number ("why is my replica in
	// error 1236?") stays the documentation's (assistantErrnoRe).
	assistantWhyDownRe = regexp.MustCompile(`\b(why|pourquoi)\b.*\b(echec|echoue|echouee|failed|failing|fails|down|panne|rouge|red|broken|` +
		`casse|ko|hs|stopped|arrete|arretes|errors?|erreurs?|crashed|crash|plante)\b`)
	assistantErrnoRe = regexp.MustCompile(`\b\d{3,5}\b`)
	// assistantMeaningRe: a question about what a word or a code means is the documentation's.
	assistantMeaningRe = regexp.MustCompile(`\bmeans?\b|\bmeaning\b|\bsignifie\b|\bveut\s+dire\b|\bdefinition\b|` +
		`\bc'?est\s+quoi\s+(un|une)\b|\bwhat\s+(is|are)\s+(a|an)\b|\b(err|warn)\d{3,5}\b`)
)

// The bounds of a question about a cluster's state and of its answer (the servers and the states
// have theirs: assistantMaxServers, assistantMaxStates).
const (
	assistantStateMaxWords    = 12
	assistantStateMaxProxies  = 20
	assistantStateMaxApps     = 20
	assistantStateMaxChildren = 10
	assistantStateMaxIndexes  = 10
)

// assistantStateKeyword: the word is a state keyword, or one misspelt.
func assistantStateKeyword(w string) bool {
	for _, k := range assistantStateKeywords {
		if w == k || len(w) >= 5 && textdist.Within(w, k, textdist.Tolerance(w)) {
			return true
		}
	}
	return false
}

// assistantIsClusterState: the question asks how one cluster is (its status, its state, its
// health, what is wrong with it), in at most assistantStateMaxWords words: information, never a
// how-to nor what a word or a code means.
func assistantIsClusterState(question string) bool {
	q := assistantFold.Replace(strings.ToLower(question))
	if assistantMeaningRe.MatchString(q) {
		return false
	}
	if assistantHowIsRe.MatchString(q) {
		return true
	}
	if assistantHowToRe.MatchString(q) {
		return false
	}
	words := assistantWordRe.FindAllString(q, -1)
	if len(words) > assistantStateMaxWords {
		return false
	}
	if assistantWrongRe.MatchString(q) || assistantWhyDownRe.MatchString(q) && !assistantErrnoRe.MatchString(q) {
		return true
	}
	for _, w := range words {
		if assistantStateKeyword(strings.Trim(w, "._-")) {
			return true
		}
	}
	return false
}

// assistantClusterStateAnswer is the program's answer to a question about one cluster's state,
// from the facts its page shows: its topology; its database servers, each with its role and state
// and every replication into it (the native channels, the CDC feeds), running or not, its delay
// and its errors; its child clusters with the links into them and their indexes; its own indexes;
// its proxies and apps; its open states, errors then warnings, each code with its message
// verbatim; its last failover or switchover. An action is only a suggestion under it: the
// cluster's page.
func assistantClusterStateAnswer(cl *cluster.Cluster) assistantwire.Answer {
	all := assistantAllStates(cl)
	return assistantClusterStateText(cl, assistantReadFacts(cl, all), all)
}

// assistantClusterState is the state answer for this user: when the diagnosis says services are
// stopped, the card that starts them (the MCP tool cluster-start, launched on the user's click) in
// place of their page, when the user may launch it.
func (repman *ReplicationManager) assistantClusterState(r *http.Request, cl *cluster.Cluster) assistantwire.Answer {
	all := assistantAllStates(cl)
	f := assistantReadFacts(cl, all)
	a := assistantClusterStateText(cl, f, all)
	if !assistantStartable(f) {
		return a
	}
	card := repman.assistantRunAction(r, cl, "cluster-start", map[string]string{"cluster_name": cl.Name}, "Start the services of "+cl.Name)
	for i := range a.Actions {
		if card != nil && a.Actions[i].Label == assistantStartPageLabel(cl.Name) {
			a.Actions[i] = *card
		}
	}
	return a
}

// assistantClusterStateText writes the state answer from the facts read: the diagnosis first (the
// rules that fired, the most severe first), then the facts, each unit with what the orchestrator
// observes of its service.
func assistantClusterStateText(cl *cluster.Cluster, f assistantFacts, all []assistantwire.State) assistantwire.Answer {
	var b strings.Builder
	topology := cl.GetTopology()
	if topology == "" {
		topology = "topology not known yet"
	}
	fmt.Fprintf(&b, "%s: %s.", cl.Name, topology)
	if diag := assistantDiagnose(f); len(diag) > 0 {
		b.WriteString("\nDiagnosis:")
		for _, d := range diag {
			b.WriteString("\n- " + d.text)
		}
	}
	observed := map[string]string{} // what the orchestrator observes, by unit
	for _, list := range [][]assistantUnit{f.databases, f.proxies, f.apps} {
		for _, u := range list {
			if t := u.serviceText(); t != "" {
				observed[u.name] = t
			}
		}
	}
	servers := cl.GetServers()
	if len(servers) == 0 {
		b.WriteString("\nNo database server is monitored.")
	} else {
		b.WriteString("\nDatabase servers:")
		for i, s := range servers {
			if i >= assistantMaxServers {
				fmt.Fprintf(&b, "\n- and %d more", len(servers)-i)
				break
			}
			if s == nil {
				continue
			}
			line := "\n- " + s.URL + ": " + s.State
			// the monitor's failed checks, whatever the state reads (a stopped master can read
			// Master while its replicas are down): said, and its links are as last seen
			down := cl.DatabaseDown(s)
			if down && !s.IsDown() {
				line += fmt.Sprintf(" (down: its last %d checks failed)", s.FailCount)
			}
			if s.IsMaintenance && !strings.Contains(strings.ToLower(s.State), "maint") {
				line += " (maintenance)"
			}
			if t := observed[s.URL]; t != "" {
				line += "; " + t
			}
			reps := s.Replications // read once: the monitor replaces the list whole
			for j, rep := range reps {
				if j >= assistantMaxChannels {
					line += fmt.Sprintf("; and %d more replications", len(reps)-j)
					break
				}
				if rep != nil && down {
					line += "; as last seen: " + assistantLinkText(rep)
				} else if rep != nil {
					line += "; " + assistantLinkText(rep)
				}
			}
			b.WriteString(line)
		}
	}
	assistantChildrenText(&b, cl)
	if idx := assistantIndexesText(cl); idx != "" {
		b.WriteString("\nIndexes: " + idx + ".")
	}
	if prxs := cl.GetProxies(); len(prxs) > 0 {
		b.WriteString("\nProxies:")
		for i, p := range prxs {
			if i >= assistantStateMaxProxies {
				fmt.Fprintf(&b, "\n- and %d more", len(prxs)-i)
				break
			}
			if p != nil {
				fmt.Fprintf(&b, "\n- %s (%s): %s", p.GetURL(), p.GetType(), assistantOr(p.GetState(), "state not known"))
				if t := observed[p.GetURL()]; t != "" {
					b.WriteString("; " + t)
				}
			}
		}
	}
	if apps := cl.GetAppsCopy(); len(apps) > 0 {
		b.WriteString("\nApps:")
		for i, app := range apps {
			if i >= assistantStateMaxApps {
				fmt.Fprintf(&b, "\n- and %d more", len(apps)-i)
				break
			}
			if app != nil {
				fmt.Fprintf(&b, "\n- %s (%s:%s): %s", app.Name, app.Host, app.Port, assistantOr(app.State, "state not known"))
				if t := observed[app.Name]; t != "" {
					b.WriteString("; " + t)
				}
			}
		}
	}
	if len(all) == 0 {
		b.WriteString("\nNo open error or warning.")
	} else {
		errs := 0
		for _, st := range all {
			if st.Severity == "ERROR" {
				errs++
			}
		}
		fmt.Fprintf(&b, "\nOpen states (%s, %s):", plural(errs, "error"), plural(len(all)-errs, "warning"))
		for i, st := range all {
			if i >= assistantMaxStates {
				fmt.Fprintf(&b, "\n- and %d more", len(all)-i)
				break
			}
			code, on, _ := strings.Cut(st.Code, "@")
			if on != "" {
				on = " on " + on
			}
			fmt.Fprintf(&b, "\n- %s %s%s: %s", st.Severity, code, on, assistantStateMessage(st.Message))
		}
	}
	if c := cl.LatestCrash(); c != nil {
		what := "failover"
		if c.Switchover {
			what = "switchover"
		}
		fmt.Fprintf(&b, "\nLast %s: %s, from %s", what, time.Unix(c.UnixTimestamp, 0).UTC().Format("2006-01-02 15:04 UTC"), c.URL)
		if c.ElectedMasterURL != "" {
			b.WriteString(" to " + c.ElectedMasterURL)
		}
		b.WriteString(".")
	}
	// the actions are suggestions under the facts: the page where the services are started or
	// thawed when the diagnosis says so, else the cluster's page
	actions := assistantDiagnosisActions(f)
	if len(actions) == 0 {
		actions = []assistantwire.Action{assistantDialogAction(assistantwire.FlowOpenCluster, cl.Name)}
	}
	return assistantwire.Answer{Text: b.String(), Actions: actions}
}

// assistantStateMessage is a state's message as the answer quotes it: verbatim, its first line only
// when it holds a table (WARN0084: the variables that differ), the rest on the cluster's page.
func assistantStateMessage(m string) string {
	first, rest, multi := strings.Cut(strings.TrimRight(m, "\n "), "\n")
	first = assistantCut(strings.TrimSpace(first))
	if !multi {
		return first
	}
	return fmt.Sprintf("%s (%d more lines on the cluster's page)", first, strings.Count(rest, "\n")+1)
}

// assistantOr is s, else what to say when it is empty.
func assistantOr(s, empty string) string {
	if s == "" {
		return empty
	}
	return s
}

// assistantLinkText writes a replication into a server in one line: its kind and its source, then
// running and its delay, or its threads and its errors quoted.
func assistantLinkText(rep cluster.Replication) string {
	what := "replication"
	if m := rep.Plugin(); cluster.ReplicationKind(m.Type) != cluster.ReplicationKindNative {
		what = assistantOr(m.Label, m.Name)
	}
	if name := rep.Name(); name != "" {
		what += " " + name
	}
	from := strings.TrimSuffix(rep.SourceServer().URL(), ":") // an end without a port: a peer's cluster
	if src := rep.SourceCluster(); src != nil && from != "" {
		from = src.Name + " " + from
	} else if src != nil {
		from = src.Name
	}
	if from != "" {
		what += " from " + from
	}
	r, _ := assistantReplication(rep.Row())
	return what + ": " + assistantReplicationText(r)
}

// assistantChildrenText writes the cluster's child clusters, each with the links from this
// cluster into its servers and its indexes.
func assistantChildrenText(b *strings.Builder, cl *cluster.Cluster) {
	children := cl.GetChildClusters()
	if len(children) == 0 {
		return
	}
	names := make([]string, 0, len(children))
	for name := range children {
		names = append(names, name)
	}
	sort.Strings(names)
	b.WriteString("\nChild clusters:")
	sources := map[string]bool{}
	for _, s := range cl.GetServers() {
		if s != nil {
			sources[s.URL] = true
		}
	}
	for i, name := range names {
		if i >= assistantStateMaxChildren {
			fmt.Fprintf(b, "\n- and %d more", len(names)-i)
			break
		}
		child := children[name]
		var links []string
		for _, s := range child.GetServers() {
			if s == nil {
				continue
			}
			reps := s.Replications // read once: the monitor replaces the list whole
			for _, rep := range reps {
				if rep == nil || len(links) >= assistantMaxChannels {
					continue
				}
				src := rep.SourceCluster()
				if src != nil && src.Name == cl.Name || src == nil && sources[rep.SourceServer().URL()] {
					r, _ := assistantReplication(rep.Row())
					kind := "replication"
					if m := rep.Plugin(); cluster.ReplicationKind(m.Type) != cluster.ReplicationKindNative {
						kind = assistantOr(m.Label, m.Name)
					}
					links = append(links, kind+" into "+s.URL+": "+assistantReplicationText(r))
				}
			}
		}
		line := "\n- " + name
		if len(links) > 0 {
			line += ": " + strings.Join(links, "; ")
		}
		if idx := assistantIndexesText(child); idx != "" {
			line += "; indexes: " + idx
		}
		b.WriteString(line)
	}
}

// assistantIndexesText is the cluster's CDC indexes, each with its state (and its error, and what
// its process has not applied yet), "" when it has none.
func assistantIndexesText(cl *cluster.Cluster) string {
	var parts []string
	list := cl.ReplicationPluginIndexStatus()
	for i, idx := range list {
		if i >= assistantStateMaxIndexes {
			parts = append(parts, fmt.Sprintf("and %d more", len(list)-i))
			break
		}
		p := idx.Name + " " + assistantOr(idx.State, "state not known")
		if idx.Error != "" {
			p += fmt.Sprintf(" %q", assistantCut(idx.Error))
		}
		if idx.WaitingMB > 0 {
			p += fmt.Sprintf(" (%d MB waiting)", idx.WaitingMB)
		}
		parts = append(parts, p)
	}
	return strings.Join(parts, ", ")
}

// assistantReplication reads a replication's row as SHOW SLAVE STATUS names its fields: its
// threads, its delay, its errors (cut); healthy: both threads running, no error, no delay.
func assistantReplication(ss dbhelper.SlaveStatus) (assistantwire.Replication, bool) {
	errno := ss.LastIOErrno.String
	if errno == "0" || errno == "" {
		errno = ss.LastSQLErrno.String
	}
	healthy := ss.SlaveIORunning.String == "Yes" && ss.SlaveSQLRunning.String == "Yes" && (errno == "" || errno == "0") &&
		(!ss.SecondsBehindMaster.Valid || ss.SecondsBehindMaster.Int64 == 0)
	r := assistantwire.Replication{ConnectionName: ss.ConnectionName.String, SlaveIORunning: ss.SlaveIORunning.String,
		SlaveSQLRunning: ss.SlaveSQLRunning.String, GtidIOPos: ss.GtidIOPos.String}
	if ss.SecondsBehindMaster.Valid {
		d := ss.SecondsBehindMaster.Int64
		r.SecondsBehindMaster = &d
	}
	if ss.LastIOErrno.String != "" && ss.LastIOErrno.String != "0" {
		r.LastIOErrno, r.LastIOError = ss.LastIOErrno.String, assistantCut(ss.LastIOError.String)
	}
	if ss.LastSQLErrno.String != "" && ss.LastSQLErrno.String != "0" {
		r.LastSQLErrno, r.LastSQLError = ss.LastSQLErrno.String, assistantCut(ss.LastSQLError.String)
	}
	return r, healthy
}

// assistantReplicationText writes a replication's row: running and its delay, or its threads and
// its errors quoted.
func assistantReplicationText(r assistantwire.Replication) string {
	delay := ""
	if r.SecondsBehindMaster != nil {
		delay = fmt.Sprintf(", %d s behind", *r.SecondsBehindMaster)
	}
	if r.SlaveIORunning == "Yes" && r.SlaveSQLRunning == "Yes" && r.LastIOErrno == "" && r.LastSQLErrno == "" {
		return "running" + delay
	}
	text := fmt.Sprintf("IO thread %s, SQL thread %s%s", assistantOr(r.SlaveIORunning, "not known"), assistantOr(r.SlaveSQLRunning, "not known"), delay)
	if r.LastIOErrno != "" {
		text += fmt.Sprintf(", IO error %s %q", r.LastIOErrno, r.LastIOError)
	}
	if r.LastSQLErrno != "" {
		text += fmt.Sprintf(", SQL error %s %q", r.LastSQLErrno, r.LastSQLError)
	}
	return text
}
