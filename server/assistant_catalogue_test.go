// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package server

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/signal18/replication-manager/cluster"
	assistantwire "github.com/signal18/replication-manager/cluster/assistantplugin/wire"
	"github.com/signal18/replication-manager/config"
)

// TestAssistantActionOf: what a question asks to do, English and French, a misspelt object one
// edit away included; questions that only use the words are not requests.
func TestAssistantActionOf(t *testing.T) {
	cases := map[string]string{
		// the live failure: a typo, French words, an action
		"tu m'aider a creer une nouvelle appllication": assistantwire.FlowCreateApp,
		"Je veux créer une application":                assistantwire.FlowCreateApp,
		"create a new app":                             assistantwire.FlowCreateApp,
		"How do I create an app?":                      assistantwire.FlowCreateApp,
		"Peux-tu m'aider à déployer une appli ?":       assistantwire.FlowCreateApp,
		"Peux-tu ajouter un serveur à dev4 ?":          assistantwire.FlowAddServer,
		"add a replica":                                assistantwire.FlowAddServer,
		"Comment ajouter un nouveau proxy ?":           assistantwire.FlowAddServer,
		"créer un nouveau cluster":                     assistantwire.FlowCreateCluster,
		"How do I create a cluster?":                   assistantwire.FlowCreateCluster,
		"Lance une sauvegarde de dev4":                 assistantwire.FlowOpenCluster,
		"Do a switchover on dev4":                      assistantwire.FlowOpenCluster,
		"basculer le maître de dev4":                   assistantwire.FlowOpenCluster,
		// not requests to create
		"What are the new features of the app plugin?": "",
		"What does the cluster-create grant allow?":    "",
		"Create a replication link to the parent":      "", // replication is two edits from application
		"Why is my replica in error?":                  "",
		"make sure the cluster is up":                  "",
		"tu as quoi comme applications au catalogue":   "",
		"add monitoring to dev4":                       "", // monitoring is three edits from monitor
		// a how-to about creating is answered with the window that creates (a request to do it)
		"How do I add a replica?": assistantwire.FlowAddServer,
		// an action on a cluster named in a question about it: only the cluster's page is offered
		"why did the restart fail?": assistantwire.FlowOpenCluster,
		// an action on a cluster between the verb and an object: not a creation
		"create a backup of the replica": assistantwire.FlowOpenCluster,
		"create backup replica":          assistantwire.FlowOpenCluster,
	}
	for q, want := range cases {
		if got := assistantActionOf(q); got != want {
			t.Errorf("%q: %q, want %q", q, got, want)
		}
	}
}

// TestAssistantIsCatalogue: the questions about the app catalogue, English and French; a how-to
// about templates and a question about the state of apps are not.
func TestAssistantIsCatalogue(t *testing.T) {
	for _, q := range []string{"tu as quoi comme applications au catalogue", "Quelles applications sont disponibles ?",
		"What apps can I deploy?", "List the app templates", "Which templates are in the catalogue?", "Quels modèles d'application as-tu ?"} {
		if !assistantIsCatalogue(q) {
			t.Errorf("%q is about the catalogue", q)
		}
	}
	for _, q := range []string{"How do I write an app template?", "Which apps are down?", "Why is dev4 red?",
		"How do I set the backup retention?", "Comment changer la rétention des sauvegardes ?"} {
		if assistantIsCatalogue(q) {
			t.Errorf("%q is not about the catalogue", q)
		}
	}
	if !assistantProgramQuestion("tu m'aider a creer une nouvelle appllication") || !assistantProgramQuestion("tu as quoi comme applications au catalogue") ||
		assistantProgramQuestion("Lance une sauvegarde de dev4") || assistantProgramQuestion("Why is dev4 red?") {
		t.Error("the program answers the requests to create and the catalogue, not the other actions nor the rest")
	}
}

// catalogueCluster is a cluster of an instance whose local templates are these (name: content).
func catalogueCluster(t *testing.T, repman *ReplicationManager, templates map[string]string) *cluster.Cluster {
	t.Helper()
	dir := t.TempDir()
	repman.Conf.WorkingDir = dir
	for name, content := range templates {
		path := filepath.Join(cluster.GlobalTemplatesRoot(dir), name+".toml")
		if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o640); err != nil {
			t.Fatal(err)
		}
	}
	return &cluster.Cluster{Name: "c1", Conf: &config.Config{WorkingDir: dir, Secrets: config.NewSecrets(map[string]config.Secret{})}}
}

// TestAssistantCatalogue: the catalogue answer lists the templates of the GUI's list, grouped by the
// kind their fields say, each with its image and port; nothing is written.
func TestAssistantCatalogue(t *testing.T) {
	repman, _ := newTokenTestManager(t)
	templates := map[string]string{
		"wordpress/wordpress": "app-config-version = 2\napp-db-auto-create = true\napp-port = \"80\"\nprov-app-docker-img = \"wordpress:apache\"\n",
		"valkey/valkey":       "app-config-version = 2\napp-monitor-mode = \"redis\"\napp-port = \"6379\"\napp-stateful = true\nprov-app-docker-img = \"valkey/valkey:8\"\n",
		"nginx/nginx":         "app-config-version = 2\napp-port = \"80\"\nprov-app-docker-img = \"nginx:1\"\n",
	}
	cl := catalogueCluster(t, repman, templates)
	got := repman.assistantCatalogue(cl)
	for _, want := range []string{
		"The app catalogue of c1 offers 4 templates.", // the three and the shared dummy, as the GUI lists them
		"\nApplications on the cluster's database (1): wordpress/wordpress (wordpress:apache, port 80).",
		"\nData services (1): valkey/valkey (valkey/valkey:8, port 6379, monitored as redis).",
		"\nWeb servers, runtimes and tools (1): nginx/nginx (nginx:1, port 80).",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("missing %q in\n%s", want, got)
		}
	}
	// read-only: the local copies are as they were
	for name, content := range templates {
		b, err := os.ReadFile(filepath.Join(cluster.GlobalTemplatesRoot(cl.Conf.WorkingDir), name+".toml"))
		if err != nil || string(b) != content {
			t.Fatalf("%s changed: %q", name, b)
		}
	}
}

// TestAssistantCatalogueNeverClones: a template repository configured but never read is not cloned
// by a question: the local templates are listed and read, the repository is said not read yet, and
// its cache stays absent.
func TestAssistantCatalogueNeverClones(t *testing.T) {
	repman, _ := newTokenTestManager(t)
	cl := catalogueCluster(t, repman, map[string]string{
		"nginx/nginx": "app-config-version = 2\napp-port = \"80\"\nprov-app-docker-img = \"nginx:1\"\n",
	})
	cl.Conf.ProvAppTemplateRepo = "https://templates.example.invalid/apps.git"
	if !cl.Conf.AppTemplateRepoNeedsClone() {
		t.Fatal("a configured repository never read needs a clone")
	}
	got := repman.assistantCatalogue(cl)
	if !strings.Contains(got, "nginx/nginx (nginx:1, port 80)") || !strings.Contains(got, "has not been read on this instance yet") {
		t.Fatalf("%s", got)
	}
	cache, _ := cl.Conf.ResolveAppTemplateRepoCacheDir()
	if _, err := os.Stat(cache); !os.IsNotExist(err) {
		t.Fatalf("the repository cache was created: %v", err)
	}
}

// TestAssistantDialogAction: the flows name the window and the cluster they open.
func TestAssistantDialogAction(t *testing.T) {
	a := assistantDialogAction(assistantwire.FlowCreateApp, "dev4")
	if a.Kind != assistantwire.ActionFlow || a.Name != assistantwire.FlowCreateApp || a.Target != "dev4" || a.Label != "Create an app in dev4" {
		t.Fatalf("%+v", a)
	}
	if a := assistantDialogAction(assistantwire.FlowAddServer, "dev4"); a.Label != "Add a server to dev4" {
		t.Fatalf("%+v", a)
	}
	if a := assistantDialogAction(assistantwire.FlowOpenCluster, "dev4"); a.Label != "Open dev4" {
		t.Fatalf("%+v", a)
	}
}

// TestAssistantMayAddServer: the right of the New server window's own call: a user with
// cluster-create-monitor may, a user with read grants only may not.
func TestAssistantMayAddServer(t *testing.T) {
	repman, cl := newTokenTestManager(t)
	repman.Conf.TokenTimeout = 1
	repman.initKeys()
	carl := cluster.APIUser{User: "carl", Password: "z", Roles: map[string]bool{}}
	cl.SetUserGrants(&carl, "db-show cluster-create-monitor")
	cl.APIUsers["carl"] = carl
	if !repman.assistantMayAddServer(sessionRequest(t, repman, "carl", "z", false, nil), cl) {
		t.Error("carl holds cluster-create-monitor")
	}
	if repman.assistantMayAddServer(sessionRequest(t, repman, "alice", "x", false, nil), cl) {
		t.Error("alice holds neither cluster-create-monitor nor app-deployment")
	}
}
