// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package server

// Vigie's answers to the questions about Vigie itself and about what to do next
// (doc/implementation/cluster/ASSISTANT_PLUGIN.md, § What Vigie can do, what to do next). "que peux
// tu faire ?", "help", "comment j'avance", "what next?" are not documentation questions: the
// documentation never covers them, and the "I don't know" of its gate is never their answer. The
// program answers them from the asking user's own rights and clusters, never the model, and offers
// only what those rights allow: a user who sees no cluster and holds no grant is told plainly what
// they can do here and whom to ask.
//
// The routing words are read through a typo tolerance of their own (assistantRouteText): a word of
// five letters or more one edit away from a word of assistantRoutingWords is read as it
// ("calalogue" as catalogue), as the plugin reads a misspelt word of the documentation.

import (
	"context"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"unicode"

	"github.com/signal18/replication-manager/cluster"
	"github.com/signal18/replication-manager/cluster/assistantplugin"
	assistantwire "github.com/signal18/replication-manager/cluster/assistantplugin/wire"
	"github.com/signal18/replication-manager/utils/textdist"
)

// assistantRoutingWords are the words the program's routing reads (folded) that a typo may hide: the
// catalogue's, the help's and the next step's, in English and in French. One edit at most, from five
// letters (textdist.Tolerance, capped at one as for the objects of a request: two edits turn
// replication into application). "modele" is left out: "models" is one edit from it and means the
// model, never the catalogue.
var assistantRoutingWords = []string{
	"catalogue", "catalogues", "catalog", "catalogs", "template", "templates", "application", "applications",
	"produit", "produits", "product", "products", "deployer", "deploy", "deployable", "installer", "install",
	"disponible", "disponibles", "available", "propose", "proposes", "proposer",
	"aider", "aidez", "capabilities", "capacites", "fonctionnalites", "features", "faire", "pouvez", "savez",
	"avance", "avancer", "continuer", "progresser", "commencer", "commence", "demarrer", "maintenant",
	"ensuite", "prochaine", "etape", "etapes", "started", "should", "where", "first", "perdu",
}

var assistantRoutingSet = func() map[string]bool {
	m := map[string]bool{}
	for _, w := range assistantRoutingWords {
		m[w] = true
	}
	return m
}()

// assistantRouteWord is a word as the routing reads it: itself, or the routing word it misspells by
// one edit (five letters or more), the first of the list among the nearest.
func assistantRouteWord(w string) string {
	if len([]rune(w)) < 5 || assistantRoutingSet[w] {
		return w
	}
	for _, k := range assistantRoutingWords {
		if textdist.Within(w, k, 1) {
			return k
		}
	}
	return w
}

// assistantRouteText is a message as the help, next-step and catalogue routing reads it: folded,
// lower case, its words only (apostrophes and dashes split words: j'avance, peux-tu, aide-moi), each
// read through assistantRouteWord, one space between them.
func assistantRouteText(message string) string {
	q := assistantFold.Replace(strings.ToLower(message))
	words := strings.FieldsFunc(q, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) })
	for i, w := range words {
		words[i] = assistantRouteWord(w)
	}
	return strings.Join(words, " ")
}

var (
	// assistantPoliteRe: the words around a request that change nothing (a greeting, please, Vigie).
	assistantPoliteRe = regexp.MustCompile(`^((bonjour|salut|hello|hi|hey|coucou|bonsoir|vigie|please|svp|stp|s il te plait|s il vous plait)\s+)+|` +
		`(\s+(please|svp|stp|s il te plait|s il vous plait|vigie|merci|thanks))+$`)
	// assistantGreetingRe: a message of greetings only ("bonjour", "hello Vigie", "?"): answered
	// with what Vigie can do.
	assistantGreetingRe = regexp.MustCompile(`^((bonjour|salut|hello|hi|hey|coucou|bonsoir|vigie|yo|hola)\s*)*$`)
	// assistantCapabilityRe: a question about what Vigie can do (route text: folded, words only).
	assistantCapabilityRe = regexp.MustCompile(`^(help|aide|aidez moi|aide moi|au secours|menu|commands|commandes|capabilities|fonctionnalites|features)$|` +
		`\b(que|quoi|qu est ce que)\s+(je\s+peux\s+te\s+demander|(peux|pouvez|peut|sais|savez|sait)\s+(tu|vous|faire)\b)|` +
		`\b(tu|vous)\s+(peux|pouvez|sais|savez)\s+faire\s+quoi\b|\bqu\s+est\s+ce\s+que\s+(tu|vous)\s+(peux|pouvez|sais|savez)\s+faire\b|` +
		`\b(tu|vous)\s+(sers|servez)\s+a\s+quoi\b|\ba\s+quoi\s+(tu\s+sers|sers\s+tu|servez\s+vous|vous\s+servez|sert\s+vigie|ca\s+sert)\b|` +
		`\bcomment\s+((tu|vous)\s+(peux|pouvez|vas|allez)|(peux|pouvez)\s+(tu|vous))\s+((m|me|nous)\s+)?(aider|aidr|aide|aidre)\b|` +
		`\bwhat\s+(can|could)\s+(you|vigie|i\s+ask\s+you)\b|\bwhat\s+(do|are)\s+you\s+(do|doing|for|able|capable|good)\b|` +
		`\bwhat\s+are\s+your\s+(capabilities|features|skills|functions)\b|\bhow\s+(can|could|do|will)\s+you\s+help\b|` +
		`^(who|what)\s+are\s+you$|^qui\s+(es|etes)\s+(tu|vous)$|\b(tes|vos)\s+(fonctionnalites|capacites)\b|` +
		`\bwhat\s+is\s+vigie\b|\bc\s+est\s+quoi\s+vigie\b|\bqu\s+est\s+ce\s+que\s+vigie\b`)
	// assistantNextStepRe: a question about what to do next, the whole message (route text).
	assistantNextStepRe = regexp.MustCompile(`^(comment\s+(j\s+|on\s+|je\s+)?(avance|avancer|continuer|continue|progresser|commencer|commence|demarrer|demarre|debuter)` +
		`(\s+(maintenant|ensuite|ici))?|` +
		`(et\s+)?(je|on)\s+(fais|fait|dois\s+faire)\s+quoi(\s+(maintenant|ensuite|apres|d\s+abord|ici))?|` +
		`(que|qu\s+est\s+ce\s+que)\s+(je\s+dois|dois\s+je|je\s+peux|on\s+doit|on\s+peut)\s+faire(\s+(maintenant|ensuite|apres|d\s+abord|ici))?|` +
		`(que|quoi)\s+faire(\s+(maintenant|ensuite|apres|d\s+abord|ici))?|` +
		`par\s+(ou|quoi)\s+(je\s+|on\s+)?(commencer|commence)|je\s+commence\s+par\s+quoi|` +
		`(quelle\s+est\s+la\s+)?prochaine\s+etape|(les\s+)?prochaines\s+etapes|et\s+(maintenant|ensuite|apres)|je\s+suis\s+perdu|` +
		`(what|whats|what\s+s)\s+(next|now)|now\s+what|what\s+(should|do|can|must)\s+i\s+do(\s+(next|now|first|here))?|` +
		`where\s+(do\s+i|should\s+i|to|can\s+i)\s+start|how\s+(do\s+i|to|can\s+i)\s+(get\s+)?start(ed)?|(getting|get)\s+started|` +
		`next\s+steps?|(i\s+m|im|i\s+am)\s+lost)$`)
)

// assistantPolite is a route text without the words around a request that change nothing.
func assistantPolite(text string) string {
	for {
		t := strings.TrimSpace(assistantPoliteRe.ReplaceAllString(text, ""))
		if t == text {
			return t
		}
		text = t
	}
}

// assistantIsCapability: the message asks what Vigie can do ("que peux tu faire ?", "help",
// "tu sers à quoi", "comment tu peux m'aider", "what can you do"), or only greets it.
func assistantIsCapability(message string) bool {
	t := assistantRouteText(message)
	if assistantGreetingRe.MatchString(t) {
		return true
	}
	return assistantCapabilityRe.MatchString(t) || assistantCapabilityRe.MatchString(assistantPolite(t))
}

// assistantIsNextStep: the message, as a whole, asks what to do next ("comment j'avance", "what
// next?", "je fais quoi maintenant", "par où commencer").
func assistantIsNextStep(message string) bool {
	return assistantNextStepRe.MatchString(assistantPolite(assistantRouteText(message)))
}

// assistantHelpRights is what the asking user may do with Vigie here, read from the user's own
// rights, each as its REST call checks it: never an offer the ACL refuses.
type assistantHelpRights struct {
	visible   []*cluster.Cluster
	states    []*cluster.Cluster // clusters whose state the user may read (the state answer's check)
	settings  []*cluster.Cluster // clusters whose settings the user may change
	tools     []*cluster.Cluster // clusters where the user may launch an MCP tool that acts
	catalogue []*cluster.Cluster // clusters whose app catalogue the user may read
	addApp    []*cluster.Cluster // clusters where the user may create an app (the New server window)
	create    bool               // the New cluster window is offered (the rule of the cluster creation)
	note      string             // why a paid creation is not offered (the credit), when it says so
}

// assistantHelpRightsOf reads the user's rights on each cluster they see (at most
// assistantMaxUserClusters read), and whether the New cluster window is offered.
func (repman *ReplicationManager) assistantHelpRightsOf(r *http.Request, visible []*cluster.Cluster) assistantHelpRights {
	h := assistantHelpRights{visible: visible}
	for i, cl := range visible {
		if i >= assistantMaxUserClusters {
			break
		}
		if repman.assistantCan(r, cl, http.MethodGet, "/api/clusters/"+cl.Name+"/topology/servers") {
			h.states = append(h.states, cl)
		}
		if repman.assistantMayChangeSetting(r, cl, "failover-limit") {
			h.settings = append(h.settings, cl)
		}
		if len(repman.assistantToolActions(r, cl)) > 0 {
			h.tools = append(h.tools, cl)
		}
		if repman.assistantMayReadCatalogue(r, cl) {
			h.catalogue = append(h.catalogue, cl)
		}
		if repman.assistantMayAddServer(r, cl) {
			h.addApp = append(h.addApp, cl)
		}
	}
	h.create, h.note = repman.assistantCreateOffer(r, repman.assistantSessionAccount(r))
	return h
}

// assistantExample is a button that asks an example question.
func assistantExample(question string) assistantwire.Action {
	return assistantwire.Action{Kind: assistantwire.ActionReply, Name: "reply", Label: question, Target: question}
}

// assistantNoAccessText says whom a user without access asks.
const assistantNoAccessText = "To get access to a cluster, ask the administrator of this replication-manager to grant you one."

// assistantCapabilityLines are the things Vigie can do for this user, each said only when the user's
// rights allow it, with the reason when they do not.
func assistantCapabilityLines(h assistantHelpRights) []string {
	lines := []string{"- Answer your questions about replication-manager: its documentation, its settings, its API and its states (\"what does failover-limit do?\")."}
	switch {
	case len(h.states) > 0:
		lines = append(lines, fmt.Sprintf("- Show the state of your clusters (%s) and say why one is in error (\"what is the status of %s?\").",
			assistantNames(h.states), h.states[0].Name))
	case len(h.visible) > 0:
		lines = append(lines, fmt.Sprintf("- List your clusters (%s) with their open errors; their detailed state needs a member grant on them.", assistantNames(h.visible)))
	default:
		lines = append(lines, "- Show the state of your clusters: you see no cluster on this instance yet.")
	}
	if len(h.settings) > 0 {
		lines = append(lines, fmt.Sprintf("- Change a setting of %s through a card you confirm (\"set failover-limit to 3 on %s\").",
			assistantNames(h.settings), h.settings[0].Name))
	}
	if len(h.tools) > 0 {
		lines = append(lines, fmt.Sprintf("- Launch the actions you may run on %s (start or stop its services...), each through its MCP tool, after your click.",
			assistantNames(h.tools)))
	}
	switch {
	case h.create:
		lines = append(lines, "- Create a cluster: I ask the New cluster window's questions, then open it prefilled for you to confirm.")
	case h.note != "":
		lines = append(lines, "- Create a cluster: "+h.note)
	default:
		lines = append(lines, "- Create a cluster: not for you on this instance (that needs the cluster-create grant, or a Cloud18 account that pays for it).")
	}
	if len(h.addApp) > 0 {
		lines = append(lines, fmt.Sprintf("- List the app catalogue and the database engines and proxies a cluster runs, and create an app in %s.", assistantNames(h.addApp)))
	} else {
		lines = append(lines, "- List the app catalogue and the database engines and proxies a cluster runs (\"which apps can I deploy?\").")
	}
	return lines
}

// assistantExamples are 3 example questions for this user, each one the user's rights answer (with
// Create a cluster when offered: the 4 actions an answer carries, assistantplugin.MaxActions).
func assistantExamples(h assistantHelpRights) []assistantwire.Action {
	var out []assistantwire.Action
	if len(h.states) > 0 {
		out = append(out, assistantExample("What is the status of "+h.states[0].Name+"?"))
	}
	out = append(out, assistantExample("Which apps can I deploy?"), assistantExample("What does failover-limit do?"),
		assistantExample("How do I configure the backup retention?"))
	return out[:min(len(out), 3)]
}

// assistantCapabilityAnswer is the program's answer to "what can you do?": what Vigie can do for
// this user, from the user's rights, with example questions as buttons.
func (repman *ReplicationManager) assistantCapabilityAnswer(r *http.Request, visible []*cluster.Cluster) assistantwire.Answer {
	a := assistantCapabilityOf(repman.assistantHelpRightsOf(r, visible))
	a.Text = "I am Vigie, the assistant of this replication-manager. " + a.Text
	return a
}

// assistantCapabilityOf is what Vigie can do for a user of these rights: the text
// (assistantCapabilityBody) and the buttons (Create a cluster when offered, the examples), at most
// assistantplugin.MaxActions.
func assistantCapabilityOf(h assistantHelpRights) assistantwire.Answer {
	a := assistantwire.Answer{Text: assistantCapabilityBody(h), Actions: assistantExamples(h)}
	if h.create {
		a.Actions = append([]assistantwire.Action{assistantCreateAction}, a.Actions...)
	}
	if len(a.Actions) > assistantplugin.MaxActions {
		a.Actions = a.Actions[:assistantplugin.MaxActions]
	}
	return a
}

// assistantCapabilityBody is the text of what Vigie can do for a user of these rights, and whom to
// ask when they see no cluster and may not create one.
func assistantCapabilityBody(h assistantHelpRights) string {
	text := "What I can do for you here:\n" + strings.Join(assistantCapabilityLines(h), "\n")
	if len(h.visible) == 0 && !h.create {
		text += "\n" + assistantNoAccessText
	}
	return text
}

// assistantNextStepAnswer is the program's answer to "what next?", from the user's own state: no
// cluster, the creation of one (or why not, and whom to ask); clusters with open errors, each named
// with its first error and its diagnosis offered; otherwise two or three useful things to do. The
// capability list follows.
func (repman *ReplicationManager) assistantNextStepAnswer(r *http.Request, visible []*cluster.Cluster) assistantwire.Answer {
	h := repman.assistantHelpRightsOf(r, visible)
	var b strings.Builder
	var acts []assistantwire.Action
	switch {
	case len(h.visible) == 0 && h.create:
		b.WriteString("You see no cluster on this instance yet. The next step: create one. I ask the New cluster window's questions, then open it prefilled for you to confirm.")
		acts = append(acts, assistantCreateAction)
	case len(h.visible) == 0:
		b.WriteString("You see no cluster on this instance and you may not create one here")
		if h.note != "" {
			b.WriteString(": " + h.note)
		} else {
			b.WriteString(" (that needs the cluster-create grant, or a Cloud18 account that pays for it). " + assistantNoAccessText)
		}
		b.WriteString("\nMeanwhile, ask me about replication-manager, or see what a cluster can run.")
		acts = append(acts, assistantExample("Which apps can I deploy?"), assistantExample("What does failover-limit do?"))
	default:
		var inError []string
		for i, cl := range h.visible {
			if i >= assistantMaxUserClusters {
				break
			}
			errs, _ := assistantOpenStates(cl)
			if len(errs) == 0 {
				continue
			}
			code, _, _ := strings.Cut(errs[0].ErrNumber, "@")
			inError = append(inError, fmt.Sprintf("%s (%s, %s \"%s\")", cl.Name, plural(len(errs), "open error"), code, assistantCut(errs[0].ErrDesc)))
			if len(acts) < 3 && repman.assistantCan(r, cl, http.MethodGet, "/api/clusters/"+cl.Name+"/topology/servers") {
				acts = append(acts, assistantExample("What is wrong with "+cl.Name+"?"))
			}
		}
		if len(inError) > 0 {
			fmt.Fprintf(&b, "First, the errors: %s.", strings.Join(inError, "; "))
			if len(acts) > 0 {
				b.WriteString(" Ask me what is wrong with one: I say why, from its servers and its orchestrator.")
			}
		} else {
			fmt.Fprintf(&b, "None of your %s has an open error. Useful next steps:", plural(len(h.visible), "cluster"))
			if len(h.states) > 0 {
				b.WriteString("\n- check the state of " + h.states[0].Name + " (its replication, its proxies, its last failover);")
				acts = append(acts, assistantExample("What is the status of "+h.states[0].Name+"?"))
			}
			if len(h.addApp) > 0 {
				b.WriteString("\n- deploy an app of the catalogue in " + h.addApp[0].Name + ";")
				acts = append(acts, assistantExample("Which apps can I deploy?"))
			}
			b.WriteString("\n- check the backups and their retention.")
			acts = append(acts, assistantExample("How do I configure the backup retention?"))
		}
	}
	b.WriteString("\n\nWhat I can do for you:\n" + strings.Join(assistantCapabilityLines(h), "\n"))
	if len(acts) > assistantplugin.MaxActions {
		acts = acts[:assistantplugin.MaxActions]
	}
	return assistantwire.Answer{Text: b.String(), Actions: acts}
}

// assistantPreciseRe marks a precise question: a state code, a number, an identifier (a setting,
// a path, a file: a dash, an underscore, a slash or a dot inside a word), a name written as one (a
// capital inside a word or after the first word: MongoDB, Python, WAF, France).
var (
	assistantPreciseRe = regexp.MustCompile(`\b(ERR|WARN|INFO)\d{4,5}\b|\d|\w[-_/.]\w`)
	assistantNameRe    = regexp.MustCompile(`\p{Lu}`)
	// assistantCliticRe: the French pronouns joined by a dash (est-ce, peux-tu, aide-moi), never an
	// identifier
	assistantCliticRe = regexp.MustCompile(`(?i)-(ce|tu|vous|moi|nous|il|elle|ils|elles|je|on|toi|t|les|la|le|lui|y|en)\b`)
)

// assistantPrecise: the question is a precise one, whose refusal by the documentation stays the
// answer ("How do I switch the WAF to blocking mode?", "What is the capital of France?"); a question
// in lower-case common words with none of these ("je suis bloqué", "ça marche pas", "tu es là ?") is
// not: its refusal is replaced by what Vigie can do (assistantFallbackFor).
func assistantPrecise(question string) bool {
	if assistantPreciseRe.MatchString(assistantCliticRe.ReplaceAllString(question, " ")) {
		return true
	}
	words := strings.Fields(question)
	for i, w := range words {
		w = strings.Trim(w, ".,;:!?\"'«»()")
		if i == 0 {
			w = strings.TrimLeftFunc(w, unicode.IsUpper) // the sentence's first capital
		}
		if assistantNameRe.MatchString(w) && !strings.EqualFold(w, "vigie") {
			return true
		}
	}
	return false
}

// assistantFallbackFor is the answer given in place of the documentation's refusal of a question
// that is not a precise one: the refusal said in one line, then what Vigie can do for this user, with
// its example questions; nil for a precise question (its refusal stays the answer). It is built only
// when the plugin refuses (assistantAsk.Fallback), from a copy of the request detached from its
// context (the handler has returned by then); visible nil: the clusters the user sees are read then.
func (repman *ReplicationManager) assistantFallbackFor(r *http.Request, question string, visible []*cluster.Cluster) func() *assistantwire.Answer {
	if assistantPrecise(question) {
		return nil
	}
	req := r.Clone(context.Background())
	return func() *assistantwire.Answer {
		v := visible
		if v == nil {
			v = repman.assistantVisibleClusters(req)
		}
		h := repman.assistantHelpRightsOf(req, v)
		a := assistantCapabilityOf(h)
		a.Text = "I don't know this from replication-manager's documentation. " + assistantCapabilityBody(h)
		return &a
	}
}
