// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package server

// Vigie's answers about the app catalogue and about the requests to do something
// (doc/implementation/cluster/ASSISTANT_PLUGIN.md, § The catalogue and the requests to do
// something). Both are live data, never documentation: the program answers them from facts, the
// model never sees them. A request to create a cluster, create an app or add a server is answered
// with the GUI's own window for it (an ACTION flow, opened after a confirmation, the creation
// itself checked by its own API call as the user); a request to act on a cluster (a backup, a
// switchover...) is answered from the documentation by the model, never gated, with the cluster's
// page to open.

import (
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"

	"github.com/pelletier/go-toml"
	"github.com/signal18/replication-manager/cluster"
	assistantwire "github.com/signal18/replication-manager/cluster/assistantplugin/wire"
	"github.com/signal18/replication-manager/utils/textdist"
)

// The kinds the catalogue answer groups templates by, read from each template's own fields: an
// application that creates its database on the cluster (app-db-auto-create), a data service (it
// keeps data, app-stateful, or has a monitor, app-monitor-mode), else a web server, runtime or tool.
const (
	assistantKindDatabaseApp = "Applications on the cluster's database"
	assistantKindDataService = "Data services"
	assistantKindOther       = "Web servers, runtimes and tools"
)

// assistantMaxTemplates bounds the templates a catalogue answer reads (F4); assistantMaxDialogs
// the clusters a request is offered a window in.
const (
	assistantMaxTemplates = 100
	assistantMaxDialogs   = 3
)

// assistantTemplate is a template as the catalogue answer gives it: its name, its kind and a short
// description written from its fields.
type assistantTemplate struct {
	name, kind, desc string
}

// assistantTemplateOf reads a template of the cluster's catalogue (ReadTemplateContent: the GUI's
// reader, which never rewrites a local copy) for its fields: the image (prov-app-docker-img), the
// port (app-port), the monitor (app-monitor-mode), whether it creates its database on the cluster
// (app-db-auto-create) and whether it keeps data (app-stateful).
func assistantTemplateOf(cl *cluster.Cluster, name string) (assistantTemplate, bool) {
	content, err := cl.ReadTemplateContent(name)
	if err != nil {
		return assistantTemplate{name: name}, false
	}
	t, err := toml.LoadBytes(content)
	if err != nil {
		return assistantTemplate{name: name}, false
	}
	text := func(k string) string {
		if v := t.Get(k); v != nil {
			return strings.TrimSpace(fmt.Sprint(v))
		}
		return ""
	}
	flag := func(k string) bool { v, _ := t.Get(k).(bool); return v }
	out := assistantTemplate{name: name, kind: assistantKindOther}
	switch monitor := text("app-monitor-mode"); {
	case flag("app-db-auto-create"):
		out.kind = assistantKindDatabaseApp
	case flag("app-stateful") || monitor != "":
		out.kind = assistantKindDataService
	}
	var desc []string
	if img := text("prov-app-docker-img"); img != "" {
		desc = append(desc, img)
	}
	if port := text("app-port"); port != "" {
		desc = append(desc, "port "+port)
	}
	if monitor := text("app-monitor-mode"); monitor != "" {
		desc = append(desc, "monitored as "+monitor)
	}
	out.desc = strings.Join(desc, ", ")
	return out, true
}

// assistantCatalogue is the program's answer about the app catalogue a cluster offers: the
// templates of the GUI's New server window (appTemplateCatalogue, the same list), grouped by kind,
// each with its short description; the templates it could not read are named. A question never
// clones nor syncs the template repository: one never read yet is left out of the list (the New
// server window reads it), and each template is read with ReadTemplateContent, which reads the
// repository's cache only.
func (repman *ReplicationManager) assistantCatalogue(cl *cluster.Cluster) string {
	list, err := repman.appTemplateCatalogue(cl, false, true)
	groups := map[string][]string{}
	var unread []string
	more := 0
	for i, s := range list {
		if i >= assistantMaxTemplates {
			more = len(list) - i
			break
		}
		t, ok := assistantTemplateOf(cl, s.Name)
		if !ok {
			unread = append(unread, s.Name)
			continue
		}
		item := t.name
		if t.desc != "" {
			item += " (" + t.desc + ")"
		}
		groups[t.kind] = append(groups[t.kind], item)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "The app catalogue of %s offers %s.", cl.Name, plural(len(list), "template"))
	for _, k := range []string{assistantKindDatabaseApp, assistantKindDataService, assistantKindOther} {
		if g := groups[k]; len(g) > 0 {
			fmt.Fprintf(&b, "\n%s (%d): %s.", k, len(g), strings.Join(g, "; "))
		}
	}
	if len(unread) > 0 {
		fmt.Fprintf(&b, "\nNot readable now: %s.", strings.Join(unread, ", "))
	}
	if more > 0 {
		fmt.Fprintf(&b, "\nAnd %d more, not read.", more)
	}
	switch {
	case errors.Is(err, errAppTemplateRepoNotRead):
		b.WriteString("\nThe template repository has not been read on this instance yet: the New server window of a cluster reads it.")
	case err != nil:
		b.WriteString("\nThe template repository could not be read just now: this is the list the instance already holds.")
	}
	return b.String()
}

var (
	// assistantCatalogueRe: a question about the app catalogue (English and French, folded):
	// "tu as quoi comme applications au catalogue", "which apps can I deploy?", "list the templates".
	assistantCatalogueRe = regexp.MustCompile(`\b(catalog|catalogs|catalogue|catalogues|templates?|modeles?)\b|` +
		`\b(which|what|quel|quels|quelle|quelles|quoi)\b.*\b(apps?|applications?|applis?)\b|` +
		`\b(apps?|applications?|applis?)\b.*\b(available|offered|offers?|list|disponibles?|proposees?|proposes?|propose|liste)\b|` +
		`\blist\b.*\b(apps?|applications?)\b|` +
		// the products the instance deploys: "quels produits peux-tu déployer", "which products can I deploy"
		`\b(products?|produits?)\b.*\b(deploy|deployer|deployable|install|installer|available|disponibles?|proposes?|proposer|offers?|offered|list|liste)\b|` +
		`\b(deploy|deployer|install|installer|proposes?)\b.*\b(products?|produits?)\b`)
	// assistantStateWordRe: the words of a live state, which make a question about apps one of state.
	assistantStateWordRe = regexp.MustCompile(`\b` + assistantStateWords + `\b`)
)

// assistantIsCatalogue: the question asks what the app catalogue offers, or which products the
// instance deploys, a word misspelt by one edit included ("Quel calalogue produit tu peux
// deployer"). A how-to (how to write a template) is documentation, a question with the words of a
// state (which apps are down) is not about the catalogue.
func assistantIsCatalogue(question string) bool {
	q := assistantFold.Replace(strings.ToLower(question))
	if assistantHowToRe.MatchString(q) || assistantStateWordRe.MatchString(q) {
		return false
	}
	// the words read through the routing's typo tolerance too ("calalogue", "aplications")
	return assistantCatalogueRe.MatchString(q) || assistantCatalogueRe.MatchString(assistantRouteText(question))
}

// The verbs of a request to do something (folded): a creation verb is followed by its object within
// three words ("créer une nouvelle application"), "new" by its object at once ("a new cluster").
// Verbs that also mean something else around a cluster (make sure, launch the backup, monter en
// version, provision the services) are not creation verbs.
var (
	assistantCreateVerbs = map[string]bool{"create": true, "creating": true, "creates": true, "add": true, "adding": true,
		"deploy": true, "deploying": true, "install": true, "installing": true, "creer": true, "creez": true, "cree": true,
		"crees": true, "creons": true, "creation": true, "ajouter": true, "ajoutez": true, "ajoute": true, "ajoutes": true,
		"ajout": true, "deployer": true, "deploie": true, "deployez": true, "installer": true, "installe": true,
		"installez": true,
		// a cluster asked for by another verb (decided after "peux tu me proposer un cluster de base de
		// donnée" got "I don't know"): proposer, monter, build, set up, spin up, mettre en place; these
		// verbs ask for a cluster only (assistantClusterVerbs), never for an app or a server ("set up a
		// Minecraft server" is not a request to this instance)
		"proposer": true, "propose": true, "proposes": true, "proposez": true, "propose-moi": true, "suggest": true,
		"suggerer": true, "monter": true, "monte": true, "montes": true, "montez": true, "build": true, "building": true,
		"set_up": true, "spin_up": true, "mettre_en_place": true, "provide": true, "fournir": true, "fournis": true}
	assistantClusterVerbs = map[string]bool{"proposer": true, "propose": true, "proposes": true, "proposez": true, "suggest": true,
		"suggerer": true, "monter": true, "monte": true, "montes": true, "montez": true, "build": true, "building": true, "set_up": true,
		"spin_up": true, "mettre_en_place": true, "provide": true, "fournir": true, "fournis": true}
	// assistantWantWords ask for an object without a verb of creation ("je veux un cluster", "il me
	// faut un cluster", "I need a new cluster"): their object follows at once, or after an article or
	// a word of assistantNewWords only, never after a possessive ("I want my cluster to fail over").
	assistantWantWords = map[string]bool{"veux": true, "voudrais": true, "voudrions": true, "voulons": true, "souhaite": true,
		"souhaiterais": true, "faut": true, "faudrait": true, "besoin": true, "want": true, "wants": true, "need": true,
		"needs": true, "like": true, "give": true, "donne": true, "donnez": true, "get": true}
	assistantWantFillers = map[string]bool{"a": true, "an": true, "one": true, "un": true, "une": true, "d": true, "de": true,
		"des": true, "du": true, "me": true, "moi": true, "to": true, "have": true, "avoir": true, "small": true, "petit": true}
	assistantNewWords = map[string]bool{"new": true, "another": true, "nouvel": true, "nouvelle": true, "nouveau": true,
		"nouveaux": true, "nouvelles": true, "autre": true}
	// the objects, by the window that creates them; a word one edit away from one of them is read as
	// it ("appllication"), never two (replication is two edits from application)
	assistantObjects = []struct {
		flow  string
		words []string
	}{
		{assistantwire.FlowCreateApp, []string{"app", "apps", "application", "applications", "appli", "applis"}},
		{assistantwire.FlowAddServer, []string{"server", "servers", "serveur", "serveurs", "replica", "replicas", "replique",
			"repliques", "node", "nodes", "noeud", "noeuds", "proxy", "proxies", "monitor", "moniteur"}},
		// a child cluster named as one word ("un sous-cluster"): created from its parent's page
		{"cluster-create-child", []string{"sous-cluster", "sous-clusters", "souscluster", "sub-cluster", "sub-clusters", "subcluster"}},
		{assistantwire.FlowCreateCluster, []string{"cluster", "clusters"}},
	}
	// assistantChildWords qualify a cluster to create (folded): a child or a staging cluster of
	// another is created from its parent's page, in the window of the MCP tool cluster-create-child
	// or cluster-create-staging, never in the New cluster window
	assistantChildWords = map[string]string{"child": "cluster-create-child", "children": "cluster-create-child",
		"enfant": "cluster-create-child", "enfants": "cluster-create-child", "fille": "cluster-create-child",
		"filles": "cluster-create-child", "staging": "cluster-create-staging"}
	// assistantClusterActionRe: an action on a cluster done from its page (folded).
	assistantClusterActionRe = regexp.MustCompile(`\b(backup|back up|restore|switchover|switch over|failover|fail over|` +
		`rejoin|reseed|restart|reboot|upgrade|provision|unprovision|sauvegarder?|sauvegardez|restaurer?|restauration|` +
		`basculer?|basculement|redemarrer?|redemarrage|mettre a jour|mise a jour|provisionner)\b`)
)

// assistantAskingRe: a question about a need, never a request for the object ("do I need a proxy?",
// "pourquoi faut-il un cluster ?"): its first word (folded).
var assistantAskingRe = regexp.MustCompile(`^\s*(do|does|did|should|why|how|is|are|est-ce|pourquoi|comment|faut-il|quand|when)\b`)

// assistantPhrasalRe are the verbs of several words read as one (folded).
var assistantPhrasalRe = regexp.MustCompile(`\b(set\s+up|spin\s+up|mettre\s+en\s+place)\b`)

// assistantObjectOf is the window an object word asks for, "" when it is none of them.
func assistantObjectOf(w string) string {
	for _, o := range assistantObjects {
		for _, word := range o.words {
			if w == word || len(w) >= 5 && textdist.Within(w, word, min(textdist.Tolerance(w), 1)) {
				return o.flow
			}
		}
	}
	return ""
}

// assistantActionOf is what a question asks to do: create a cluster, create an app or add a server
// (a creation verb then its object, the first one after it), act on a cluster from its page
// (FlowOpenCluster: a backup, a switchover...), or "" when it asks to do nothing.
func assistantActionOf(question string) string {
	// the words as the cluster names are read (assistantWordRe: cluster-create stays one word, never
	// the verb create), their trailing punctuation dropped
	var words []string
	// a verb of two or three words is one ("set up", "spin up", "mettre en place")
	q := assistantPhrasalRe.ReplaceAllStringFunc(assistantFold.Replace(strings.ToLower(question)), func(m string) string {
		return strings.Join(strings.Fields(m), "_")
	})
	for _, w := range assistantWordRe.FindAllString(q, -1) {
		if w = strings.Trim(w, "._-"); w != "" {
			// "monte-moi", "propose-nous": the verb; a verb misspelt by one edit ("proposr") is read as it
			for _, p := range []string{"-moi", "-nous", "-toi"} {
				w = strings.TrimSuffix(w, p)
			}
			if rw := assistantRouteWord(w); !assistantCreateVerbs[w] && assistantCreateVerbs[rw] {
				w = rw
			}
			words = append(words, w)
		}
	}
	for i, w := range words {
		reach := 0
		want, clusterOnly := false, assistantClusterVerbs[w]
		switch {
		case assistantCreateVerbs[w]:
			reach = 3
		case assistantNewWords[w]:
			reach = 1
		case assistantWantWords[w] && !assistantAskingRe.MatchString(q):
			reach, want = 4, true
		default:
			continue
		}
		for j := i + 1; j < len(words) && j <= i+reach; j++ {
			if assistantClusterActionRe.MatchString(words[j]) || words[j] == "version" || words[j] == "versions" {
				break // "create a backup of the replica", "monter la version du cluster": an action on a cluster, not a creation
			}
			if want && assistantObjectOf(words[j]) == "" && !assistantWantFillers[words[j]] && !assistantNewWords[words[j]] {
				break // "je veux savoir pourquoi mon cluster...": the object must follow the want at once
			}
			if flow := assistantObjectOf(words[j]); flow != "" && !(want && flow == assistantwire.FlowAddServer) &&
				!(clusterOnly && flow != assistantwire.FlowCreateCluster) {
				if flow == assistantwire.FlowCreateCluster {
					for _, w := range words {
						if tool := assistantChildWords[w]; tool != "" {
							return tool // "create a child cluster", "créer un cluster enfant"
						}
					}
				}
				return flow
			}
		}
	}
	if assistantClusterActionRe.MatchString(strings.Join(words, " ")) {
		return assistantwire.FlowOpenCluster
	}
	return ""
}

// assistantDialogAction is the flow that opens a window of the GUI in a cluster.
func assistantDialogAction(flow, clusterName string) assistantwire.Action {
	label := "Add a server to " + clusterName
	switch flow {
	case assistantwire.FlowCreateApp:
		label = "Create an app in " + clusterName
	case assistantwire.FlowOpenCluster:
		label = "Open " + clusterName
	}
	return assistantwire.Action{Kind: assistantwire.ActionFlow, Name: flow, Label: label, Target: clusterName}
}

// assistantNavRe: a request to open a cluster's page (folded): the verb, then what to open.
var assistantNavRe = regexp.MustCompile(`^\s*((please|stp|svp)\s+)?(enter|open|go\s+to|goto|go\s+on|show(\s+me)?|display|switch\s+to|view|` +
	`navigate\s+to|jump\s+to|ouvre(-moi|\s+moi)?|ouvrir|ouvrez|(va|vas|aller|allez)\s+(sur|a|dans|voir)|affiche(-moi|\s+moi)?|afficher|` +
	`affichez|montre(-moi|\s+moi)?|montrer|montrez|(entre|entrer|entrez)\s+dans)\s+(.+?)\s*[.!?]*\s*$`)

// assistantNavFillers are the words around the cluster a request to open it names.
var assistantNavFillers = map[string]bool{"the": true, "my": true, "cluster": true, "page": true, "dashboard": true, "of": true,
	"le": true, "la": true, "l'": true, "mon": true, "ma": true, "du": true, "de": true, "tableau": true, "bord": true, "please": true,
	"stp": true, "svp": true}

// assistantNavigationOf reads a request to open a cluster ("enter dev4", "ouvre le cluster dev4",
// "va sur dev4"): the verb, then one word that names one of the clusters the user sees (its name,
// the start of one name only, or one typo away). ok: the message is such a request; several
// clusters matching are the candidates.
func assistantNavigationOf(question string, visible []*cluster.Cluster) (target *cluster.Cluster, candidates []string, ok bool) {
	m := assistantNavRe.FindStringSubmatch(assistantFold.Replace(strings.ToLower(question)))
	if m == nil {
		return nil, nil, false
	}
	var rest []string
	for _, w := range strings.Fields(m[len(m)-1]) {
		if w = strings.Trim(w, ".,;:!?"); w != "" && !assistantNavFillers[w] {
			rest = append(rest, w)
		}
	}
	if len(rest) != 1 {
		return nil, nil, false
	}
	target, candidates = assistantResolveCluster(rest[0], visible)
	return target, candidates, target != nil || len(candidates) > 0
}

// assistantNavigationAnswer opens the cluster's page at once (Auto: opening a page changes
// nothing), or asks which cluster with a button each.
func assistantNavigationAnswer(target *cluster.Cluster, candidates []string) assistantwire.Answer {
	if target != nil {
		act := assistantDialogAction(assistantwire.FlowOpenCluster, target.Name)
		act.Auto = true
		return assistantwire.Answer{Text: "Opening " + target.Name + ".", Actions: []assistantwire.Action{act}}
	}
	a := assistantwire.Answer{Text: "Which cluster?"}
	for i, name := range candidates {
		if i >= assistantMaxChoices {
			break
		}
		a.Actions = append(a.Actions, assistantDialogAction(assistantwire.FlowOpenCluster, name))
	}
	return a
}

// assistantMayAddServer: the user may add a server or an app to the cluster: the right of the New
// server window's own call (POST /api/clusters/{name}/actions/addserver: cluster-create-monitor or
// app-deployment).
func (repman *ReplicationManager) assistantMayAddServer(r *http.Request, cl *cluster.Cluster) bool {
	return repman.assistantCan(r, cl, http.MethodPost, "/api/clusters/"+cl.Name+"/actions/addserver")
}

// assistantMayReadCatalogue: the user may read the cluster's app catalogue, as the GUI lists it
// (GET /api/clusters/{name}/templates/apps).
func (repman *ReplicationManager) assistantMayReadCatalogue(r *http.Request, cl *cluster.Cluster) bool {
	return repman.assistantCan(r, cl, http.MethodGet, "/api/clusters/"+cl.Name+"/templates/apps")
}

// assistantCatalogueAnswer answers a question about the app catalogue: the catalogue of the
// cluster asked about (target), else of the first cluster the user sees whose catalogue they may
// read, with Create an app when the user may add one there (the window's questions follow).
func (repman *ReplicationManager) assistantCatalogueAnswer(r *http.Request, target *cluster.Cluster, visible []*cluster.Cluster) assistantwire.Answer {
	candidates := visible
	if target != nil {
		candidates = []*cluster.Cluster{target}
	}
	for _, cl := range candidates {
		if !repman.assistantMayReadCatalogue(r, cl) {
			continue
		}
		a := assistantwire.Answer{Text: repman.assistantCatalogue(cl) + "\n" + repman.assistantEnginesText()}
		if repman.assistantMayAddServer(r, cl) {
			a.Text += "\nAn app is created in a cluster's New server window, type app, from one of these templates: ask me to create one."
			a.Actions = append(a.Actions, assistantwire.Action{Kind: assistantwire.ActionReply, Name: "reply", Label: "Create an app in " + cl.Name,
				Target: "create an app in " + cl.Name})
		}
		return a
	}
	// no cluster whose catalogue the user may read: the instance's own catalogue, its template names
	// (the list the self-service status gives every identity), the engines and the proxies, and what
	// the user may do to deploy one
	a := assistantwire.Answer{Text: repman.assistantInstanceCatalogue() + "\n" + repman.assistantEnginesText()}
	switch {
	case len(candidates) > 0:
		a.Text += "\nYou may not read the catalogue of " + assistantNames(candidates) + " nor add an app there: that needs a member grant on the cluster."
	default:
		offer, note := repman.assistantCreateOffer(r, repman.assistantSessionAccount(r))
		switch {
		case offer:
			a.Text += "\nApps are deployed in a cluster, and you see none yet: Create a cluster opens the New cluster window."
			a.Actions = append(a.Actions, assistantCreateAction)
		case note != "":
			a.Text += "\nApps are deployed in a cluster, and you see none on this instance."
			a.Notes = append(a.Notes, note)
		default:
			a.Text += "\nApps are deployed in a cluster, and you see none on this instance. " + assistantNoAccessText
		}
	}
	return a
}

// assistantInstanceCatalogue is the instance's app catalogue by name, for a user who reads no
// cluster's: the templates of the repository's cache (never cloned nor fetched by a question) and
// the shared ones (ListAppTemplates without a cluster), bounded.
func (repman *ReplicationManager) assistantInstanceCatalogue() string {
	if repman.Conf.AppTemplateRepoNeedsClone() {
		return "The app catalogue of this instance has not been read yet: the New server window of a cluster reads it."
	}
	list := repman.ListAppTemplates(nil)
	shown := list
	if len(shown) > assistantMaxTemplates {
		shown = shown[:assistantMaxTemplates]
	}
	text := fmt.Sprintf("The app catalogue of this instance offers %s: %s.", plural(len(list), "template"), strings.Join(shown, ", "))
	if len(list) > len(shown) {
		text += fmt.Sprintf(" And %d more.", len(list)-len(shown))
	}
	return text
}

// assistantEnginesText is what a new cluster runs: the database engines and the proxies, as the MCP
// tool list-cloud18-cluster-options lists them (Cloud18ClusterOptions, the same lists).
func (repman *ReplicationManager) assistantEnginesText() string {
	var engines, proxies []string
	if out, err := repman.Cloud18ClusterOptions(nil, "db_flavor", "", ""); err == nil {
		list, _ := out["db_flavor"].([]map[string]any)
		for _, f := range list {
			if name, _ := f["db_flavor"].(string); name != "" {
				engines = append(engines, name)
			}
		}
	}
	if out, err := repman.Cloud18ClusterOptions(nil, "proxy", "", ""); err == nil {
		list, _ := out["proxy"].([]map[string]any)
		for _, p := range list {
			name, _ := p["proxy"].(string)
			if name == "" || name == "none" {
				continue
			}
			if d, _ := p["default"].(bool); d {
				name += " (default)"
			}
			proxies = append(proxies, name)
		}
	}
	return fmt.Sprintf("Database engines a cluster runs: %s. Proxies in front of them: %s.", strings.Join(engines, ", "), strings.Join(proxies, ", "))
}

// assistantNoClusterFor is the answer to a request that needs a cluster when the user may use none:
// they see none (with Create a cluster when they may), or may not read any of those they see.
func (repman *ReplicationManager) assistantNoClusterFor(r *http.Request, needs string, visible []*cluster.Cluster) assistantwire.Answer {
	if len(visible) > 0 {
		return assistantwire.Answer{Text: needs + ", and you may not read the catalogue of " + assistantNames(visible) + "."}
	}
	a := assistantwire.Answer{Text: needs + ", and you see no cluster on this instance."}
	offer, note := repman.assistantCreateOffer(r, repman.assistantSessionAccount(r))
	if offer {
		a.Text += " Create a cluster opens the New cluster window."
		a.Actions = append(a.Actions, assistantCreateAction)
	}
	if note != "" {
		a.Notes = append(a.Notes, note)
	}
	return a
}

// assistantNames names clusters for a sentence, three at most.
func assistantNames(cls []*cluster.Cluster) string {
	var names []string
	for i, cl := range cls {
		if i >= 3 {
			names = append(names, fmt.Sprintf("%d more", len(cls)-3))
			break
		}
		names = append(names, cl.Name)
	}
	return strings.Join(names, ", ")
}
