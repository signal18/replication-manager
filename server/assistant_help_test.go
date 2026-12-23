// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package server

import (
	"strings"
	"testing"
	"time"

	"github.com/signal18/replication-manager/cluster"
	"github.com/signal18/replication-manager/cluster/assistantplugin"
	assistantwire "github.com/signal18/replication-manager/cluster/assistantplugin/wire"
)

// TestAssistantRouteText: a routing word misspelt by one edit is read as it, two edits never, a
// short word never.
func TestAssistantRouteText(t *testing.T) {
	for in, want := range map[string]string{
		"Quel calalogue produit tu peux deployer": "quel catalogue produit tu peux deployer",
		"liste des templtes":                      "liste des templates",
		"Which aplications can I deploy?":         "which applications can i deploy",
		"Create a replication link":               "create a replication link", // two edits from application
		"What models does Vigie use?":             "what models does vigie use",
		"comment j'avance ?":                      "comment j avance",
	} {
		if got := assistantRouteText(in); got != want {
			t.Errorf("%q: %q, want %q", in, got, want)
		}
	}
}

// TestAssistantIsCapability: what Vigie can do, English and French, typos, greetings; a
// documentation question that only uses the words is not.
func TestAssistantIsCapability(t *testing.T) {
	for _, q := range []string{"que peux tu faire ?", "Que peux-tu faire", "que peut tu faire", "qu'est-ce que tu sais faire ?",
		"tu peux faire quoi ?", "what can you do", "What can you do for me?", "aide", "help", "Help!", "aide-moi", "tu sers à quoi",
		"À quoi tu sers ?", "comment tu peux m'aider", "comment tu peux m'aidr ?", "comment peux-tu m'aider ?",
		"how can you help me?", "who are you?", "bonjour", "Hello Vigie", "what are your capabilities?", "c'est quoi Vigie ?"} {
		if !assistantIsCapability(q) {
			t.Errorf("%q asks what Vigie can do", q)
		}
	}
	for _, q := range []string{"How do I configure the failover limit?", "What can a switchover do to my replicas?",
		"Can you help me configure the backups?", "What is the capital of France?", "help me set failover-limit",
		"What are the new features of the app plugin?", "What does failover-limit do?"} {
		if assistantIsCapability(q) {
			t.Errorf("%q is not about Vigie", q)
		}
	}
}

// TestAssistantIsNextStep: what to do next, the whole message, English and French; a how-to that
// starts the same way is not.
func TestAssistantIsNextStep(t *testing.T) {
	for _, q := range []string{"Comment j'avance", "comment j'avance ?", "comment j avance", "comment jâvance", "what next?", "whats next",
		"What's next?", "now what?", "je fais quoi maintenant", "Je fais quoi ?", "par où commencer", "par ou comencer", "where do I start?",
		"what should I do?", "what should I do next?", "que dois-je faire ?", "que faire maintenant ?", "comment je commence",
		"Getting started", "how do I get started?", "next steps", "quelle est la prochaine étape ?", "je suis perdu", "et maintenant ?"} {
		if !assistantIsNextStep(q) {
			t.Errorf("%q asks what to do next", q)
		}
	}
	for _, q := range []string{"How do I start the replication?", "comment démarrer un serveur ?", "what should I do about WARN0084?",
		"what next after a failover?", "Comment avancer la position GTID ?", "What is the capital of France?"} {
		if assistantIsNextStep(q) {
			t.Errorf("%q is a question of its own", q)
		}
	}
}

// TestAssistantCreateClusterPhrasings: the live failure and the other ways to ask for a cluster go
// to the create-cluster flow; the questions that only hold the words do not.
func TestAssistantCreateClusterPhrasings(t *testing.T) {
	for _, q := range []string{"peux tu me proposer un cluster de base de donnée", "Peux-tu me proposer un cluster ?",
		"propose-moi un cluster MariaDB", "je veux un cluster", "Je voudrais un nouveau cluster", "il me faut un cluster",
		"j'ai besoin d'un cluster de base de données", "monte-moi un cluster", "peux tu monter un cluster ?",
		"I need a new cluster", "I want a cluster", "can you set up a cluster for me?", "spin up a database cluster",
		"give me a cluster", "could you propose a cluster?", "mettre en place un cluster", "peux tu me proposr un cluster"} {
		if got := assistantActionOf(q); got != assistantwire.FlowCreateCluster {
			t.Errorf("%q: %q, want create-cluster", q, got)
		}
	}
	for q, want := range map[string]string{
		"je veux savoir pourquoi mon cluster est rouge": "",
		"I want my cluster to failover":                 assistantwire.FlowOpenCluster, // an action on it, never a creation
		"do I need a proxy?":                            "",
		"Do I need a cluster for this?":                 "",
		"monter la version du cluster":                  "",
		"give me the status of my cluster":              "",
		"What does a cluster look like?":                "",
	} {
		if got := assistantActionOf(q); got != want {
			t.Errorf("%q: %q, want %q", q, got, want)
		}
	}
}

// TestAssistantCatalogueTypos: the live failure and the misspelt or product forms of a catalogue
// question are catalogue questions; the program answers them.
func TestAssistantCatalogueTypos(t *testing.T) {
	for _, q := range []string{"Quel calalogue produit tu peux deployer", "quel catalogue tu peux déployer ?", "Quels produits peux-tu installer ?",
		"which prodcts can you deploy?", "liste des templtes", "Which aplications can I deploy", "montre moi le catalog", "what's in the catalogue?"} {
		if !assistantIsCatalogue(q) || !assistantProgramQuestion(q) {
			t.Errorf("%q is about the catalogue", q)
		}
	}
	for _, q := range []string{"What models does Vigie use?", "Create a replication link to the parent", "Quel est le meilleur produit pour la HA ?"} {
		if assistantIsCatalogue(q) {
			t.Errorf("%q is not about the catalogue", q)
		}
	}
}

// TestAssistantHelpAnswers: the capability and next-step answers are built from the user's rights:
// a user with no cluster and no grant is told plainly what is possible here and whom to ask, never
// offered a creation the rule refuses; a member of a cluster in error is pointed to it with its
// diagnosis; the admin is offered the creation. Never the documentation's "I don't know".
func TestAssistantHelpAnswers(t *testing.T) {
	repman, cl := newTokenTestManager(t)
	repman.Conf.TokenTimeout = 1
	repman.Conf.OAuthProvider = "https://gitlab.signal18.io"
	repman.initKeys()
	labels := func(a assistantwire.Answer) string {
		var l []string
		for _, x := range a.Actions {
			l = append(l, x.Label)
		}
		return strings.Join(l, "|")
	}

	// nobody: an SSO identity with no cluster and no grant on this instance
	nobody := sessionRequest(t, repman, "nobody@example.com", "", true, nil)
	for _, a := range []assistantwire.Answer{repman.assistantCapabilityAnswer(nobody, nil), repman.assistantNextStepAnswer(nobody, nil)} {
		if strings.HasPrefix(a.Text, "I don't know") || !strings.Contains(a.Text, "Answer your questions about replication-manager") ||
			!strings.Contains(a.Text, "no cluster") || !strings.Contains(a.Text, assistantNoAccessText) ||
			strings.Contains(labels(a), "Create a cluster") {
			t.Fatalf("nobody: %s\n%s", a.Text, labels(a))
		}
	}
	// the catalogue for nobody: the instance's, the engines and the proxies, and whom to ask
	a := repman.assistantCatalogueAnswer(nobody, nil, nil)
	if !strings.Contains(a.Text, "Database engines a cluster runs: mariadb, mysql, percona, postgres") ||
		!strings.Contains(a.Text, "haproxy (default), proxysql") || !strings.Contains(a.Text, assistantNoAccessText) || len(a.Actions) != 0 {
		t.Fatalf("nobody's catalogue: %s %+v", a.Text, a.Actions)
	}
	// create-cluster for nobody: refused with the reason, no form started
	if a := repman.assistantFormStart(nobody, "nobody@example.com", assistantwire.FlowCreateCluster, nil, nil, time.Now()); !strings.Contains(a.Text, "cluster-create grant") ||
		len(a.Actions) != 0 {
		t.Fatalf("nobody, create: %s", a.Text)
	}

	// alice reads c1 and may switch over there; c1 has no open error
	alice := sessionRequest(t, repman, "alice", "x", false, nil)
	visible := repman.assistantVisibleClusters(alice)
	a = repman.assistantNextStepAnswer(alice, visible)
	if !strings.Contains(a.Text, "None of your 1 cluster has an open error") || strings.Contains(labels(a), "Create a cluster") {
		t.Fatalf("alice, next: %s\n%s", a.Text, labels(a))
	}
	a = repman.assistantCapabilityAnswer(alice, visible)
	if strings.Contains(a.Text, "Change a setting of c1") || len(a.Actions) != 3 {
		t.Fatalf("alice may not change c1's settings: %s\n%s", a.Text, labels(a))
	}

	// the admin of an instance with no cluster: the creation is free and offered
	repman.Clusters, repman.ClusterList = map[string]*cluster.Cluster{}, nil
	admin := localRequest(t, repman, "admin")
	a = repman.assistantNextStepAnswer(admin, nil)
	if !strings.Contains(a.Text, "The next step: create one") || !strings.Contains(labels(a), "Create a cluster") {
		t.Fatalf("admin, next: %s\n%s", a.Text, labels(a))
	}
	if a := repman.assistantCapabilityAnswer(admin, nil); len(a.Actions) != assistantplugin.MaxActions || a.Actions[0].Label != "Create a cluster" {
		t.Fatalf("admin, capability: the creation and three examples: %s", labels(a))
	}
	_ = cl
}

// TestAssistantPrecise: a precise question keeps the documentation's refusal (a code, a number, an
// identifier, a name); a question in common lower-case words gets what Vigie can do instead.
func TestAssistantPrecise(t *testing.T) {
	for _, q := range []string{"How do I switch the WAF to blocking mode?", "What is the capital of France?", "How do I shard a MongoDB collection?",
		"Why is my replica in error 1236?", "what does backup-keep-daily do?", "Comment installer Python sur Windows ?", "WARN0084 ?"} {
		if !assistantPrecise(q) {
			t.Errorf("%q is precise", q)
		}
	}
	for _, q := range []string{"je suis bloqué", "ça marche pas", "tu es là ?", "Comment j'avance", "Est-ce que tu peux m'expliquer ?", "what now then"} {
		if assistantPrecise(q) {
			t.Errorf("%q is not precise", q)
		}
	}
	repman, _ := newTokenTestManager(t)
	repman.Conf.TokenTimeout = 1
	repman.initKeys()
	r := sessionRequest(t, repman, "alice", "x", false, nil)
	if repman.assistantFallbackFor(r, "What is the capital of France?", nil) != nil {
		t.Error("a precise question keeps its refusal")
	}
	f := repman.assistantFallbackFor(r, "je suis bloqué", nil)
	if f == nil {
		t.Fatal("not precise: a fallback")
	}
	// built later, by the runtime, from the request detached from its context
	if a := f(); a == nil || !strings.HasPrefix(a.Text, "I don't know this from replication-manager's documentation. What I can do for you here:") ||
		len(a.Actions) > assistantplugin.MaxActions {
		t.Fatalf("%+v", a)
	}
	if assistantPrecise("Salut Vigie, tu es là ?") {
		t.Error("Vigie is not a name of the question")
	}
}

// TestAssistantRouteFalsePositives: ordinary sentences whose words are one edit from a routing word
// are routed as before: never the catalogue, what Vigie can do or the next step.
func TestAssistantRouteFalsePositives(t *testing.T) {
	for _, q := range []string{"what are the available features of the proxy?", "how do I install the plugin on a replica?",
		"There is a problem on db1", "is the first replica late?", "Where is the backup stored?", "which setting provides a cluster name?",
		"provide a cluster-name when you add one", "fist of all, the proxies", "il faut une paire de serveurs", "c'est fait",
		"What should the failover-limit be?"} {
		if assistantIsCatalogue(q) || assistantIsCapability(q) || assistantIsNextStep(q) {
			t.Errorf("%q: catalogue %v, capability %v, next step %v", q, assistantIsCatalogue(q), assistantIsCapability(q), assistantIsNextStep(q))
		}
	}
	for _, q := range []string{"which setting provides a cluster name?", "How do I provide a cluster name?"} {
		if got := assistantActionOf(q); got == assistantwire.FlowCreateCluster {
			t.Errorf("%q is no request for a cluster", q)
		}
	}
}
