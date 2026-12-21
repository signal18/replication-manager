// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package server

import (
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/codegangsta/negroni"
	"github.com/gorilla/mux"
	"github.com/signal18/replication-manager/cluster"
	"github.com/signal18/replication-manager/cluster/assistantplugin"
	assistantwire "github.com/signal18/replication-manager/cluster/assistantplugin/wire"
)

// The API of Vigie, the assistant (ASSISTANT_PLUGIN.md § API). An answer takes from seconds to
// minutes on a small CPU, longer than a gateway keeps an idle request: asking is asynchronous, the
// GUI polls the request. Nothing here executes an action: an answer may propose one, the GUI's
// button calls the existing endpoint with the user's own session.

// apiAssistantHandler registers the routes of a cluster's assistant (both API listeners).
func (repman *ReplicationManager) apiAssistantHandler(router *mux.Router) {
	router.Handle("/api/clusters/{clusterName}/assistant/actions/ask", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxAssistantAsk)),
	)).Methods(http.MethodPost)
	router.Handle("/api/clusters/{clusterName}/assistant/requests/{requestId}", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxAssistantRequest)),
	)).Methods(http.MethodGet)
	router.Handle("/api/clusters/{clusterName}/assistant/requests/{requestId}/actions/cancel", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxAssistantCancel)),
	)).Methods(http.MethodPost)
}

// apiAssistantStatusHandler registers the instance's routes (both API listeners): the status, and
// the questions asked without a selected cluster (any signed-in user: answered from what the user
// sees, under the user's rights).
func (repman *ReplicationManager) apiAssistantStatusHandler(router *mux.Router) {
	router.Handle("/api/assistant/status", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxAssistantStatus)),
	)).Methods(http.MethodGet)
	router.Handle("/api/assistant/actions/ask", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxAssistantUserAsk)),
	)).Methods(http.MethodPost)
	router.Handle("/api/assistant/actions/run", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxAssistantRun)),
	)).Methods(http.MethodPost)
	router.Handle("/api/assistant/actions/new-conversation", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxAssistantUserForget)),
	)).Methods(http.MethodPost)
	router.Handle("/api/assistant/requests/{requestId}", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxAssistantUserRequest)),
	)).Methods(http.MethodGet)
	router.Handle("/api/assistant/requests/{requestId}/actions/cancel", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxAssistantUserCancel)),
	)).Methods(http.MethodPost)
}

// AssistantAskRequest is the body of an ask.
type AssistantAskRequest struct {
	Question string `json:"question"`
}

// writeJSON answers v with the status code.
func assistantJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

// handlerMuxAssistantAsk queues a question to Vigie.
// @Summary Ask Vigie, the assistant, a question about a cluster
// @Description Queues a question to Vigie, the assistant of the GUI: it answers from the documentation of the running release and from the cluster's own tracked state (its open states, its topology, the replication of its servers, and the settings the question names when the user may read the cluster's settings), read under the asking user's rights and redacted (no secret ever leaves the instance). The program chooses the context, answers "I don't know" when the documentation does not cover the question, quotes the states verbatim and writes the Sources line; the model only writes the answer: the local model delivered with the commercial plugin, or the external provider of assistant-llm-provider (the question and the redacted state are then sent to it). One question is answered at a time: the answer comes later, poll GET /api/clusters/{clusterName}/assistant/requests/{requestId}. A full queue refuses (429). The grant is cluster-analyze: an analysis, no change, heavy on CPU.
// @Tags Assistant
// @Accept json
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param body body AssistantAskRequest true "The question (2 KB at most)"
// @Success 202 {object} assistantplugin.Request "The request, its id and its position in the queue"
// @Failure 400 {string} string "No question, or a question over 2 KB"
// @Failure 403 {string} string "No valid ACL (cluster-analyze)"
// @Failure 404 {string} string "No cluster, or Vigie is not installed"
// @Failure 409 {string} string "Vigie is disabled (assistant-enabled)"
// @Failure 429 {string} string "Vigie is busy: the queue is full"
// @Router /api/clusters/{clusterName}/assistant/actions/ask [post]
func (repman *ReplicationManager) handlerMuxAssistantAsk(w http.ResponseWriter, r *http.Request) {
	cl := repman.getClusterByName(mux.Vars(r)["clusterName"])
	if cl == nil {
		http.Error(w, "No cluster", http.StatusNotFound)
		return
	}
	if valid, _ := repman.IsValidClusterACL(r, cl); !valid {
		http.Error(w, "No valid ACL", http.StatusForbidden)
		return
	}
	var body AssistantAskRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10)).Decode(&body); err != nil {
		http.Error(w, "Body does not decode: "+err.Error(), http.StatusBadRequest)
		return
	}
	rt := repman.assistant()
	if !rt.Installed() {
		http.Error(w, assistantplugin.ErrNotInstalled.Error(), http.StatusNotFound)
		return
	}
	user := repman.GetUserFromRequest(r)
	// what the program answers itself, from facts (assistantProgramAnswer): never the documentation
	// nor the model
	a, ok, dropped := repman.assistantProgramAnswer(r, user, body.Question, cl, nil, false)
	if ok {
		if !repman.Conf.AssistantEnabled {
			http.Error(w, assistantplugin.ErrDisabled.Error(), http.StatusConflict)
			return
		}
		q, err := rt.Answered(user, cl.Name, body.Question, a)
		assistantAsked(w, q, err)
		return
	}
	host := repman.assistantClusterAsk(r, cl, user)
	if dropped != "" {
		host.notes = append(host.notes, dropped)
	}
	host.fallback = repman.assistantFallbackFor(r, body.Question, repman.assistantVisibleClusters(r))
	q, err := rt.Ask(user, cl.Name, body.Question, host)
	assistantAsked(w, q, err)
}

// assistantProgramQuestion: the program answers the question itself, from facts: a request to
// create a cluster, create an app or add a server (the questions of the GUI's window for it), a
// question about the app catalogue, about what Vigie can do or what to do next.
func assistantProgramQuestion(question string) bool {
	switch assistantActionOf(question) {
	case assistantwire.FlowCreateApp, assistantwire.FlowAddServer, assistantwire.FlowCreateCluster:
		return true
	}
	return assistantIsCatalogue(question) || assistantIsNextStep(question) || assistantIsCapability(question)
}

// assistantProgramAnswer is the program's own answer to a message, from facts, when it has one, in
// this order:
//   - the next question of a form in progress, when the message answers the current one (or is a
//     plausible answer the window would refuse: asked again); a new request drops the form, said
//     in one line before what answers it (dropped: that line, for the model's answer);
//   - a Cancel with nothing waiting;
//   - the card of a setting to change (the cluster the request names at its end);
//   - the first question of a creation window;
//   - the state of the user's clusters, the state of one cluster: information, the facts first,
//     an action only suggested under them;
//   - a request to open a cluster: the action, at once;
//   - the catalogue;
//   - what to do next, what Vigie can do (assistant_help.go).
//
// cl is the cluster asked about (selected, or named), visible the clusters the user sees (nil from
// a cluster's page: read when needed); userLevel: asked without a selected cluster.
func (repman *ReplicationManager) assistantProgramAnswer(r *http.Request, user, question string, cl *cluster.Cluster,
	visible []*cluster.Cluster, userLevel bool) (answer assistantwire.Answer, ok bool, dropped string) {
	now := time.Now()
	if f, inForm := repman.assistantForms().get(user, now); inForm {
		if assistantIsCancel(question) || repman.assistantFormAccepts(f, question) || !assistantIsNewRequest(question) {
			return repman.assistantFormReply(r, user, f, question, now), true, ""
		}
		repman.assistantForms().forget(user)
		dropped = assistantFormAbandoned(f)
	}
	said := func(a assistantwire.Answer) (assistantwire.Answer, bool, string) {
		if dropped != "" {
			a.Text = dropped + "\n" + a.Text
		}
		return a, true, ""
	}
	seen := func() []*cluster.Cluster {
		if visible == nil {
			visible = repman.assistantVisibleClusters(r)
		}
		return visible
	}
	if m := assistantRunRequestRe.FindStringSubmatch(strings.TrimSpace(question)); m != nil {
		// a card's Fill: the tool's missing arguments asked in the chat
		for _, c := range seen() {
			if c.Name == m[2] {
				return said(repman.assistantToolFormStart(r, user, m[1], c, now))
			}
		}
	}
	if tool, target, isServices := assistantServicesRequestOf(question, seen()); isServices {
		// the start or the stop of a cluster's services: its card, launched on the user's click
		label := map[string]string{"cluster-start": "Start the services of ", "cluster-stop": "Stop the services of "}[tool] + target.Name
		if card := repman.assistantRunAction(r, target, tool, map[string]string{"cluster_name": target.Name}, label); card != nil {
			effect := "Nothing runs until you click Run."
			if card.Run.Destructive {
				effect = "Nothing runs until you type " + target.Name + " and click Run."
			}
			return said(assistantwire.Answer{Text: label + ": " + card.Run.Effect + " " + effect, Actions: []assistantwire.Action{*card}})
		}
		return said(assistantwire.Answer{Text: "You may not " + strings.ToLower(strings.TrimSuffix(label, target.Name)) + target.Name + "."})
	}
	if assistantIsCancel(question) {
		// a Cancel clicked after its questions were dropped: said, never sent to the model
		return assistantwire.Answer{Text: "Nothing to cancel: no question is waiting for your answer (the questions are dropped after 10 minutes without an answer, and by a new conversation)."}, true, ""
	}
	if keyText, value, isSetting := assistantSettingRequestOf(question); isSetting {
		// the cluster a request names at its end ("to 3 on dev4", "le backup restic sur dev4") is
		// the target, whatever the page, never a word of the setting nor of the value
		target := cl
		if named, rest := assistantTrailingCluster(value, seen()); named != nil {
			target, value = named, rest
		} else if named, rest := assistantTrailingCluster(keyText, seen()); named != nil {
			target, keyText = named, rest
		}
		if target == nil && len(seen()) == 1 {
			target = seen()[0]
		}
		return said(repman.assistantSettingAnswer(r, target, keyText, value))
	}
	switch act := assistantActionOf(question); act {
	case assistantwire.FlowCreateApp, assistantwire.FlowAddServer, assistantwire.FlowCreateCluster:
		return said(repman.assistantFormStart(r, user, act, cl, visible, now))
	case "cluster-create-child", "cluster-create-staging":
		return said(repman.assistantChildCreateAnswer(r, act, question, cl, seen()))
	}
	if (userLevel && cl == nil || !userLevel) && assistantIsClustersState(question, userLevel) {
		return said(repman.assistantClustersStateAnswerFor(r, seen()))
	}
	if assistantIsClusterState(question) {
		// information about one cluster: the one it names, else the one asked about (selected), else
		// the only one; none named among several: all of them. A name that is none of the user's
		// clusters nor one of their services ("dev3" on an instance of dev4 clusters) is said, never
		// read as another cluster, then the state of the user's clusters.
		target := cl
		named, _ := assistantResolveCluster(question, seen())
		if named != nil {
			target = named
		} else if w := assistantUnknownClusterName(question, seen()); w != "" {
			a := repman.assistantClustersStateAnswerFor(r, seen())
			a.Text = "No cluster of yours on this instance is named " + w + ".\n" + a.Text
			return said(a)
		}
		if target == nil && len(seen()) == 1 {
			target = seen()[0]
		}
		if target != nil && repman.assistantCan(r, target, http.MethodGet, "/api/clusters/"+target.Name+"/topology/servers") {
			return said(repman.assistantClusterState(r, target))
		}
		if target == nil && userLevel {
			return said(repman.assistantClustersStateAnswerFor(r, seen()))
		}
	}
	if target, candidates, isNav := assistantNavigationOf(question, seen()); isNav {
		return said(assistantNavigationAnswer(target, candidates))
	}
	if assistantIsCatalogue(question) {
		return said(repman.assistantCatalogueAnswer(r, cl, seen()))
	}
	// what Vigie can do, what to do next: from the user's rights and clusters, never the
	// documentation's "I don't know"
	if assistantIsNextStep(question) {
		return said(repman.assistantNextStepAnswer(r, seen()))
	}
	if assistantIsCapability(question) {
		return said(repman.assistantCapabilityAnswer(r, seen()))
	}
	return assistantwire.Answer{}, false, dropped
}

// assistantUnknownClusterName is a word of the question that looks like a cluster's name (letters
// and digits: dev3, prod-2) and names none of the user's clusters nor a service of theirs (a server's
// or proxy's host, an app: "why is db3 down?" is about a server), "" when there is none.
func assistantUnknownClusterName(question string, visible []*cluster.Cluster) string {
	names := map[string]bool{}
	for _, cl := range visible {
		names[strings.ToLower(cl.Name)] = true
		for _, s := range cl.GetServers() {
			if s != nil {
				names[strings.ToLower(strings.SplitN(s.Host, ".", 2)[0])] = true
			}
		}
		for _, p := range cl.GetProxies() {
			if p != nil {
				names[strings.ToLower(strings.SplitN(p.GetHost(), ".", 2)[0])] = true
			}
		}
		for _, a := range cl.GetAppsCopy() {
			if a != nil {
				names[strings.ToLower(a.Name)] = true
			}
		}
	}
	for _, w := range assistantWordRe.FindAllString(strings.ToLower(question), -1) {
		w = strings.Trim(w, ".-_")
		if len(w) < 3 || names[w] || assistantCodeRe.MatchString(w) || !strings.ContainsAny(w, "0123456789") ||
			!strings.ContainsFunc(w, func(r rune) bool { return r >= 'a' && r <= 'z' }) {
			continue
		}
		return w
	}
	return ""
}

// assistantCodeRe: a state's code or a version, never a cluster's name (err00042, warn0084, v4, 3306).
var assistantCodeRe = regexp.MustCompile(`^(err|warn|info)\d+$|^v?\d+(\.\d+)*$`)

// assistantQuestionRe: a message that asks a question, by its first word (folded).
var assistantQuestionRe = regexp.MustCompile(`^\s*(how|what|what's|whats|why|which|where|when|who|whose|can|could|does|do|did|is|are|` +
	`should|would|will|comment|pourquoi|quel|quelle|quels|quelles|qu'est|est-ce|combien|ou|quand|qui|peux|peut|puis-je|faut-il|c'est)\b`)

// assistantIsNewRequest: the message asks something new, never an answer to a form's question: a
// question, a request to open a cluster, to change a setting, to create something, about a state or
// the catalogue. One word without a question mark is an answer ("no-such-template"), never a request.
func assistantIsNewRequest(message string) bool {
	q := assistantFold.Replace(strings.ToLower(strings.TrimSpace(message)))
	if strings.Contains(q, "?") {
		return true
	}
	if !strings.ContainsAny(q, " \t") {
		return false
	}
	if assistantQuestionRe.MatchString(q) || assistantNavRe.MatchString(q) || assistantServicesRequestRe.MatchString(q) {
		return true
	}
	if _, _, ok := assistantSettingRequestOf(message); ok {
		return true
	}
	return assistantActionOf(message) != "" || assistantIsCatalogue(message) || assistantIsClustersState(message, true) ||
		assistantIsClusterState(message) || assistantIsNextStep(message) || assistantIsCapability(message)
}

// assistantTrailingCluster is the cluster a request names at its end ("3 on dev4", "le backup
// restic sur dev4"), among the clusters the user sees, and the text before it; nil when it names
// none.
func assistantTrailingCluster(text string, visible []*cluster.Cluster) (*cluster.Cluster, string) {
	lower := strings.ToLower(text)
	for _, w := range []string{" on ", " sur ", " pour ", " for ", " in ", " dans ", " de ", " of "} {
		i := strings.LastIndex(lower, w)
		if i < 0 {
			continue
		}
		name := strings.TrimRight(strings.TrimSpace(text[i+len(w):]), ".!?")
		if name == "" || strings.ContainsAny(name, " \t") {
			continue
		}
		if named, _ := assistantResolveCluster(name, visible); named != nil {
			return named, strings.TrimSpace(text[:i])
		}
	}
	return nil, text
}

// assistantAsked answers an ask: the request queued (202), or why it was not.
func assistantAsked(w http.ResponseWriter, q assistantplugin.Request, err error) {
	switch {
	case errors.Is(err, assistantplugin.ErrQueueFull):
		http.Error(w, err.Error(), http.StatusTooManyRequests)
		return
	case errors.Is(err, assistantplugin.ErrDisabled):
		http.Error(w, err.Error(), http.StatusConflict)
		return
	case err != nil:
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	assistantJSON(w, http.StatusAccepted, q)
}

// assistantCan checks a call the request's user may make on the cluster as the call itself would
// be checked: the same token and session (a narrowed API token stays narrowed), its own method and
// path.
func (repman *ReplicationManager) assistantCan(r *http.Request, cl *cluster.Cluster, method, path string) bool {
	r2 := r.Clone(r.Context())
	r2.Method = method
	r2.URL.Path = path
	r2.URL.RawPath = ""
	ok, _ := repman.IsValidClusterACL(r2, cl)
	return ok
}

// assistantClusterAsk is what a question about the cluster gets from the user's rights there, now:
// the settings, the calls an answer may propose and the GUI pages it may open, each checked as its
// own REST call would be.
func (repman *ReplicationManager) assistantClusterAsk(r *http.Request, cl *cluster.Cluster, user string) assistantAsk {
	// the cluster's settings as its page reads them (GET /api/clusters/{name}, secrets masked: what
	// the Setup tab shows any user of the cluster, read-only without the settings grant)
	host := assistantAsk{settings: repman.assistantCan(r, cl, http.MethodGet, "/api/clusters/"+cl.Name)}
	for _, a := range repman.assistantActions(cl, user) {
		if repman.assistantCan(r, cl, a.Method, a.Path) {
			host.actions = append(host.actions, a)
		}
	}
	host.pages = assistantPages(host.settings, repman.assistantCan(r, cl, http.MethodGet, "/api/clusters/"+cl.Name+"/backups"), user)
	// the MCP tools this user may run on the cluster: the ACTION part (assistant_tools.go)
	host.actions = append(host.actions, repman.assistantToolActions(r, cl)...)
	return host
}

// handlerMuxAssistantUserAsk queues a question asked without a selected cluster.
// @Summary Ask Vigie, the assistant, a question without a selected cluster
// @Description Queues a question to Vigie answered from the asking user's context, gathered by the program: the clusters the user sees (as the cluster list shows them), each with its topology, its servers by state, its open states counted and its errors named, the user's rights there, and the Cloud18 credit the user's session carries (a claim of the Cloud18 sign-in, never asked to anyone). A question that names one of the user's clusters is answered about it (when the user may ask about it: cluster-analyze); one about a single cluster that several match is answered at once by asking which (writer "program"). Documentation questions need no cluster. A user who sees no cluster and may create one is offered the New cluster window: for free (the instance's admin, the person who registered it with Cloud18, a holder of cluster-create), or on the self-service path, paid, only with credit; without credit the answer says so and where credit is added. Poll GET /api/assistant/requests/{requestId}. Any signed-in user: the answer reads only what the user sees.
// @Tags Assistant
// @Accept json
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param body body AssistantAskRequest true "The question (2 KB at most)"
// @Success 202 {object} assistantplugin.Request "The request, its id and its position in the queue (or done: the program's answer)"
// @Failure 400 {string} string "No question, or a question over 2 KB"
// @Failure 401 {string} string "Not signed in"
// @Failure 404 {string} string "Vigie is not installed"
// @Failure 409 {string} string "Vigie is disabled (assistant-enabled)"
// @Failure 429 {string} string "Vigie is busy: the queue is full"
// @Router /api/assistant/actions/ask [post]
func (repman *ReplicationManager) handlerMuxAssistantUserAsk(w http.ResponseWriter, r *http.Request) {
	user := repman.GetUserFromRequest(r)
	if user == "" {
		http.Error(w, "Not signed in", http.StatusUnauthorized)
		return
	}
	var body AssistantAskRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10)).Decode(&body); err != nil {
		http.Error(w, "Body does not decode: "+err.Error(), http.StatusBadRequest)
		return
	}
	rt := repman.assistant()
	if !rt.Installed() {
		http.Error(w, assistantplugin.ErrNotInstalled.Error(), http.StatusNotFound)
		return
	}
	if !repman.Conf.AssistantEnabled {
		http.Error(w, assistantplugin.ErrDisabled.Error(), http.StatusConflict)
		return
	}
	visible := repman.assistantVisibleClusters(r)
	target, candidates := assistantResolveCluster(body.Question, visible)
	if _, inForm := repman.assistantForms().get(user, time.Now()); len(candidates) > 0 && !inForm {
		q, err := rt.Answered(user, "", body.Question, assistantWhichCluster(candidates))
		assistantAsked(w, q, err)
		return
	}
	// what the program answers itself, from facts (assistantProgramAnswer): never the documentation
	// nor the model
	a, ok, dropped := repman.assistantProgramAnswer(r, user, body.Question, target, visible, true)
	if ok {
		q, err := rt.Answered(user, "", body.Question, a)
		assistantAsked(w, q, err)
		return
	}
	host := assistantAsk{pages: assistantPages(false, false, user)}
	clusterName := ""
	if target != nil && repman.assistantCan(r, target, http.MethodPost, "/api/clusters/"+target.Name+"/assistant/actions/ask") {
		host = repman.assistantClusterAsk(r, target, user)
		clusterName = target.Name
	}
	host.user = repman.assistantUserContext(r, visible)
	if target != nil && clusterName == "" {
		// a cluster the user sees but may not ask about: answered from the summaries, and said so
		host.user.notes = append(host.user.notes, "You may not ask about "+target.Name+
			" in detail (that needs the cluster-analyze grant on it): this answer reads only your clusters' summaries.")
	}
	if host.user.create {
		host.actions = append(host.actions, assistantCreateAction)
	}
	// an action on a cluster done from its page (a backup, a switchover): answered from the
	// documentation, with the page of the cluster asked about (or the only one the user sees)
	if assistantActionOf(body.Question) == assistantwire.FlowOpenCluster {
		page := target
		if page == nil && len(visible) == 1 {
			page = visible[0]
		}
		if page != nil {
			host.actions = append(host.actions, assistantDialogAction(assistantwire.FlowOpenCluster, page.Name))
		}
	}
	if dropped != "" {
		host.notes = append(host.notes, dropped)
	}
	host.fallback = repman.assistantFallbackFor(r, body.Question, visible)
	q, err := rt.Ask(user, clusterName, body.Question, host)
	assistantAsked(w, q, err)
}

// handlerMuxAssistantUserForget starts a new conversation for the user.
// @Summary Start a new Vigie conversation: forget the user's questions, answers and form in progress
// @Description The GUI's "New conversation" button. Cancels the user's running question, removes their queued ones, forgets every answer kept for them and any form the chat was filling for them. Only the asking user's own conversation; nothing else changes.
// @Tags Assistant
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Success 200 {object} map[string]int "dropped: the requests forgotten"
// @Failure 401 {string} string "Not signed in"
// @Failure 404 {string} string "The assistant plugin is not installed"
// @Router /api/assistant/actions/new-conversation [post]
func (repman *ReplicationManager) handlerMuxAssistantUserForget(w http.ResponseWriter, r *http.Request) {
	user := repman.GetUserFromRequest(r)
	if user == "" {
		http.Error(w, "Not signed in", http.StatusUnauthorized)
		return
	}
	rt := repman.assistant()
	if !rt.Installed() {
		http.Error(w, assistantplugin.ErrNotInstalled.Error(), http.StatusNotFound)
		return
	}
	n := rt.Forget(user)
	repman.assistantForms().forget(user)
	assistantJSON(w, http.StatusOK, map[string]int{"dropped": n})
}

// handlerMuxAssistantUserRequest returns a question of the user and its answer.
// @Summary A question asked to Vigie without a selected cluster: its progress, then its answer
// @Description As GET /api/clusters/{clusterName}/assistant/requests/{requestId}, for a question asked with POST /api/assistant/actions/ask (and any question of the user). Only the user who asked reads it.
// @Tags Assistant
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param requestId path string true "The request id the ask returned"
// @Success 200 {object} assistantplugin.Request "The request"
// @Failure 401 {string} string "Not signed in"
// @Failure 404 {string} string "No such request for this user"
// @Router /api/assistant/requests/{requestId} [get]
func (repman *ReplicationManager) handlerMuxAssistantUserRequest(w http.ResponseWriter, r *http.Request) {
	user := repman.GetUserFromRequest(r)
	if user == "" {
		http.Error(w, "Not signed in", http.StatusUnauthorized)
		return
	}
	q, err := repman.assistant().Get(user, mux.Vars(r)["requestId"])
	if err != nil {
		http.Error(w, assistantplugin.ErrNotFound.Error(), http.StatusNotFound)
		return
	}
	assistantJSON(w, http.StatusOK, q)
}

// handlerMuxAssistantUserCancel cancels a question of the user.
// @Summary Cancel a question asked to Vigie without a selected cluster
// @Description As POST /api/clusters/{clusterName}/assistant/requests/{requestId}/actions/cancel, for a question of the user. Only the user who asked cancels it.
// @Tags Assistant
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param requestId path string true "The request id the ask returned"
// @Success 200 {string} string "Cancelled"
// @Failure 401 {string} string "Not signed in"
// @Failure 404 {string} string "No such request for this user"
// @Router /api/assistant/requests/{requestId}/actions/cancel [post]
func (repman *ReplicationManager) handlerMuxAssistantUserCancel(w http.ResponseWriter, r *http.Request) {
	user := repman.GetUserFromRequest(r)
	if user == "" {
		http.Error(w, "Not signed in", http.StatusUnauthorized)
		return
	}
	if err := repman.assistant().Cancel(user, mux.Vars(r)["requestId"]); err != nil {
		http.Error(w, assistantplugin.ErrNotFound.Error(), http.StatusNotFound)
		return
	}
	assistantJSON(w, http.StatusOK, map[string]string{"status": "cancelled"})
}

// handlerMuxAssistantRequest returns a question of the user and its answer.
// @Summary A question asked to Vigie: its progress, then its answer
// @Description The question's phase (queued with its position, starting, retrieval, prefill, decode, done) and, once done, its answer: the text, the states quoted verbatim, the Sources (state codes and document URLs of the context), whether the "I don't know" gate held, the writer (local or the external provider) and, when the local model answered for a failing provider, why. Only the user who asked reads it; an answer is kept 15 minutes, 4 per user at most.
// @Tags Assistant
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param requestId path string true "The request id the ask returned"
// @Success 200 {object} assistantplugin.Request "The request"
// @Failure 403 {string} string "No valid ACL"
// @Failure 404 {string} string "No such request for this user"
// @Router /api/clusters/{clusterName}/assistant/requests/{requestId} [get]
func (repman *ReplicationManager) handlerMuxAssistantRequest(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	cl := repman.getClusterByName(vars["clusterName"])
	if cl == nil {
		http.Error(w, "No cluster", http.StatusNotFound)
		return
	}
	if valid, _ := repman.IsValidClusterACL(r, cl); !valid {
		http.Error(w, "No valid ACL", http.StatusForbidden)
		return
	}
	q, err := repman.assistant().Get(repman.GetUserFromRequest(r), vars["requestId"])
	if err != nil || q.Cluster != cl.Name {
		http.Error(w, assistantplugin.ErrNotFound.Error(), http.StatusNotFound)
		return
	}
	assistantJSON(w, http.StatusOK, q)
}

// handlerMuxAssistantCancel cancels a question of the user.
// @Summary Cancel a question asked to Vigie
// @Description Removes a waiting question from the queue, or stops the one being answered (the plugin is told to stop, and killed if it does not within a few seconds; the next question starts a fresh one). Only the user who asked cancels it.
// @Tags Assistant
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param requestId path string true "The request id the ask returned"
// @Success 200 {string} string "Cancelled"
// @Failure 403 {string} string "No valid ACL"
// @Failure 404 {string} string "No such request for this user"
// @Router /api/clusters/{clusterName}/assistant/requests/{requestId}/actions/cancel [post]
func (repman *ReplicationManager) handlerMuxAssistantCancel(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	cl := repman.getClusterByName(vars["clusterName"])
	if cl == nil {
		http.Error(w, "No cluster", http.StatusNotFound)
		return
	}
	if valid, _ := repman.IsValidClusterACL(r, cl); !valid {
		http.Error(w, "No valid ACL", http.StatusForbidden)
		return
	}
	user := repman.GetUserFromRequest(r)
	rt := repman.assistant()
	if q, err := rt.Get(user, vars["requestId"]); err != nil || q.Cluster != cl.Name {
		http.Error(w, assistantplugin.ErrNotFound.Error(), http.StatusNotFound)
		return
	}
	if err := rt.Cancel(user, vars["requestId"]); err != nil {
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}
	assistantJSON(w, http.StatusOK, map[string]string{"status": "cancelled"})
}

// handlerMuxAssistantStatus is the instance's Vigie.
// @Summary Vigie on this instance: installed, able to answer, its writer, its memory
// @Description Whether Vigie is enabled (assistant-enabled), installed (its commercial plugin delivered: on an instance without it the GUI shows nothing), and able to answer; when it cannot, the reason, in the words of the state GWARN034 the instance holds (the licence, the plugin's build for this processor, its data delivered (the model and the index its -pull repository links) and loadable, the memory the model needs and the memory available). Also the processor's build, the model run, the writer (local or the external provider, its endpoint and model; never the key, only whether one is set), the process (running, resident memory, cap), the queue and the first verification of a model in progress. Any signed-in user.
// @Tags Assistant
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Success 200 {object} assistantplugin.Status "The status"
// @Failure 401 {string} string "Unauthenticated"
// @Router /api/assistant/status [get]
func (repman *ReplicationManager) handlerMuxAssistantStatus(w http.ResponseWriter, r *http.Request) {
	st := repman.assistant().Status()
	st.Writer = assistantWriterLabel(st.Writer)
	assistantJSON(w, http.StatusOK, st)
}

// assistantWriterLabel keeps the writer's name as the setting writes it.
func assistantWriterLabel(w string) string {
	if w == "" {
		return assistantwire.WriterLocal
	}
	return w
}

// assistantPages are the GUI pages on which an answer may offer to open a setting, as the GUI shows
// them to this user: a cluster's Setup and Configs tabs to whoever reads its settings, its
// Maintenance tab when the user also lists its backups (the tab's grant), and the instance's Setup
// tab, the global settings, to the admin account only (the GUI's own rule, Pages/Home). Without the
// right to change a setting, the page opens read-only, as it always does.
func assistantPages(settings, backups bool, user string) []string {
	var pages []string
	if settings {
		pages = append(pages, assistantwire.PageSetup, assistantwire.PageConfigs)
		if backups {
			pages = append(pages, assistantwire.PageMaintenance)
		}
	}
	if user == "admin" {
		pages = append(pages, assistantwire.PageGlobalSetup)
	}
	return pages
}
