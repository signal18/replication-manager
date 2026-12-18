// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package server

import (
	"encoding/json"
	"errors"
	"net/http"

	"github.com/codegangsta/negroni"
	"github.com/gorilla/mux"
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

// apiAssistantStatusHandler registers the instance's status route (both API listeners).
func (repman *ReplicationManager) apiAssistantStatusHandler(router *mux.Router) {
	router.Handle("/api/assistant/status", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxAssistantStatus)),
	)).Methods(http.MethodGet)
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
	// the user's rights now: the settings (the REST settings rule) and the actions an answer may
	// propose, each checked as its own REST call would be (a narrowed API token included)
	// can checks a call this user may make as the call itself would be checked: the same token
	// and session (a narrowed API token stays narrowed), its own method and path
	can := func(method, path string) bool {
		r2 := r.Clone(r.Context())
		r2.Method = method
		r2.URL.Path = path
		r2.URL.RawPath = ""
		ok, _ := repman.IsValidClusterACL(r2, cl)
		return ok
	}
	user := repman.GetUserFromRequest(r)
	// the cluster's settings as its page reads them (GET /api/clusters/{name}, secrets masked: what
	// the Setup tab shows any user of the cluster, read-only without the settings grant)
	host := assistantAsk{settings: can(http.MethodGet, "/api/clusters/"+cl.Name)}
	for _, a := range repman.assistantActions(cl, user) {
		if can(a.Method, a.Path) {
			host.actions = append(host.actions, a)
		}
	}
	host.pages = assistantPages(host.settings, can(http.MethodGet, "/api/clusters/"+cl.Name+"/backups"), user)
	q, err := rt.Ask(user, cl.Name, body.Question, host)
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
// @Description Whether Vigie is enabled (assistant-enabled), installed (its commercial plugin delivered: on an instance without it the GUI shows nothing), and able to answer; when it cannot, the reason, in the words of the state GWARN034 the instance holds (the licence, the plugin's build for this processor, its data delivered and matching the sha256 of the signed plugin, the memory: the variant of the model that needs the least and the memory available). Also the processor's build, the variant chosen by memory, the writer (local or the external provider, its endpoint and model; never the key, only whether one is set), the process (running, resident memory, cap), the queue and the first verification of a model in progress. Any signed-in user.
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
