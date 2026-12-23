// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package server

// A request to create something (a cluster, an app, a server) is answered by the program with the
// questions the creation window asks, one at a time, checked as the window checks them, then with
// the window itself opened prefilled with the answers: the user still reviews and confirms in the
// real window, nothing is created from the chat (doc/implementation/cluster/ASSISTANT_PLUGIN.md, §
// The creation windows, asked in the chat). The questions are the window's own fields: one list,
// share/assistant/forms.json, that the windows read too (T2).

import (
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/signal18/replication-manager/cluster"
	assistantwire "github.com/signal18/replication-manager/cluster/assistantplugin/wire"
	"github.com/signal18/replication-manager/share"
	"github.com/signal18/replication-manager/utils/textdist"
)

// The forms of share/assistant/forms.json, by the window they fill.
const (
	assistantFormNewCluster = "new-cluster"
	assistantFormNewApp     = "new-app"
	assistantFormNewServer  = "new-server"
)

// The bounds of the forms in progress: one per user, forgotten after assistantFormIdle without an
// answer, assistantMaxForms in all (the oldest dropped first, F4); assistantMaxChoices buttons a
// question offers.
const (
	assistantFormIdle   = 10 * time.Minute
	assistantMaxForms   = 1000
	assistantMaxChoices = 60
)

// assistantFormField is a field of a creation window (share/assistant/forms.json).
type assistantFormField struct {
	Name            string `json:"name"`
	Label           string `json:"label"`
	Question        string `json:"question"`
	Required        bool   `json:"required"`
	RequiredMessage string `json:"requiredMessage"`
	Kind            string `json:"kind"`
	Choices         string `json:"choices"`
	Default         string `json:"default"`
	None            string `json:"none"`
}

// assistantFormDef is a creation window: its title, its type (the New server window's monitor
// type, app), its fields.
type assistantFormDef struct {
	Window string               `json:"window"`
	Type   string               `json:"type"`
	Fields []assistantFormField `json:"fields"`
}

// assistantFormSpec is share/assistant/forms.json.
type assistantFormSpec struct {
	Forms        map[string]assistantFormDef `json:"forms"`
	MonitorTypes []assistantChoice           `json:"monitorTypes"`
}

// assistantChoice is a value a field takes from a list, with the name the window shows.
type assistantChoice struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

var assistantFormSpecRead struct {
	once sync.Once
	spec *assistantFormSpec
	err  error
}

// assistantFormSpec reads share/assistant/forms.json once (embedded, or the share directory).
func (repman *ReplicationManager) assistantFormSpec() (*assistantFormSpec, error) {
	assistantFormSpecRead.once.Do(func() {
		b, err := share.ReadFileFromSharedDir(repman.Conf.WithEmbed, repman.Conf.ShareDir, "assistant/forms.json")
		if err != nil {
			assistantFormSpecRead.err = err
			return
		}
		var s assistantFormSpec
		if err := json.Unmarshal(b, &s); err != nil {
			assistantFormSpecRead.err = fmt.Errorf("assistant/forms.json: %w", err)
			return
		}
		assistantFormSpecRead.spec = &s
	})
	return assistantFormSpecRead.spec, assistantFormSpecRead.err
}

// asked are the fields the chat asks: the required ones and those with no default.
func (d assistantFormDef) asked() []assistantFormField {
	var out []assistantFormField
	for _, f := range d.Fields {
		if f.Required || f.Default == "" {
			out = append(out, f)
		}
	}
	return out
}

// assistantForm is a form in progress for a user: the window, the cluster it creates in (an app, a
// server), the clusters to pick from (step -1), the field asked (its index in asked) and the answers.
type assistantForm struct {
	// def: the fields of a form that is no creation window's (a tool's missing arguments), its
	// tool and the arguments already known; nil for a window's form (forms.json)
	def  *assistantFormDef
	tool string
	args map[string]string

	form     string
	cluster  string
	clusters []string
	step     int
	values   map[string]string
	updated  time.Time
}

// clone is a copy of the form that shares nothing with it: what the store hands out and keeps, so
// that two messages of one user at once (a double click, two tabs) never write the same form.
func (f *assistantForm) clone() *assistantForm {
	c := *f
	c.clusters = slices.Clone(f.clusters)
	c.values = maps.Clone(f.values)
	c.args = maps.Clone(f.args)
	if f.def != nil {
		def := *f.def
		def.Fields = slices.Clone(f.def.Fields)
		c.def = &def
	}
	if c.values == nil {
		c.values = map[string]string{}
	}
	return &c
}

// assistantFormStore holds the forms in progress, by user.
type assistantFormStore struct {
	mu sync.Mutex
	m  map[string]*assistantForm
}

// assistantForms is the instance's forms in progress.
func (repman *ReplicationManager) assistantForms() *assistantFormStore {
	repman.assistantState.formsOnce.Do(func() {
		repman.assistantState.forms = &assistantFormStore{m: map[string]*assistantForm{}}
	})
	return repman.assistantState.forms
}

// assistantDigitsRe: a port as the window takes it, digits only (src/utility/formSpec.js checkField).
var assistantDigitsRe = regexp.MustCompile(`^\d+$`)

// assistantPortRe is a template's port (app-port), its default port in the window.
var assistantPortRe = regexp.MustCompile(`(?m)^\s*app-port\s*=\s*"?(\d{1,5})"?`)

// get is a copy of the user's form in progress, if any, not idle beyond assistantFormIdle (an idle
// one is forgotten): the caller changes its copy, then puts it back.
func (s *assistantFormStore) get(user string, now time.Time) (*assistantForm, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f, ok := s.m[user]
	if !ok {
		return nil, false
	}
	if now.Sub(f.updated) > assistantFormIdle {
		delete(s.m, user)
		return nil, false
	}
	return f.clone(), true
}

// put keeps a copy of the user's form in progress, dropping the oldest when assistantMaxForms are
// kept.
func (s *assistantFormStore) put(user string, f *assistantForm, now time.Time) {
	f = f.clone()
	s.mu.Lock()
	defer s.mu.Unlock()
	f.updated = now
	if _, ok := s.m[user]; !ok && len(s.m) >= assistantMaxForms {
		oldest := ""
		for u, g := range s.m {
			if oldest == "" || g.updated.Before(s.m[oldest].updated) {
				oldest = u
			}
		}
		delete(s.m, oldest)
	}
	s.m[user] = f
}

// forget drops the user's form in progress (a cancel, a new conversation, a finished form).
func (s *assistantFormStore) forget(user string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.m, user)
}

// assistantCancelWords end a form in progress (folded).
var assistantCancelWords = map[string]bool{"cancel": true, "stop": true, "abort": true, "quit": true, "annuler": true,
	"annule": true, "arreter": true, "arrete": true, "laisse tomber": true, "non merci": true}

// assistantIsCancel: the message is a cancel word alone ("Annuler", "stop.").
func assistantIsCancel(message string) bool {
	return assistantCancelWords[strings.Trim(assistantFold.Replace(strings.ToLower(strings.TrimSpace(message))), " .!")]
}

// assistantFormStart starts the form of a request to create something: its first question, or why
// the user may not. visible are the clusters the user sees, target the one the question names.
func (repman *ReplicationManager) assistantFormStart(r *http.Request, user, flow string, target *cluster.Cluster,
	visible []*cluster.Cluster, now time.Time) assistantwire.Answer {
	if flow == assistantwire.FlowCreateCluster {
		offer, note := repman.assistantCreateOffer(r, repman.assistantSessionAccount(r))
		if !offer {
			if note == "" {
				note = "Creating a cluster here needs the cluster-create grant, or a Cloud18 account that pays for it. " +
					"To get it, ask the administrator of this replication-manager."
			}
			return assistantwire.Answer{Text: note}
		}
		f := &assistantForm{form: assistantFormNewCluster, values: map[string]string{}}
		repman.assistantForms().put(user, f, now)
		return repman.assistantFormQuestion(r, f, "Creating a cluster: a few questions, then the New cluster window opens with your answers.", false, nil)
	}
	candidates := visible
	if target != nil {
		candidates = []*cluster.Cluster{target}
	}
	what, form := "a server", assistantFormNewServer
	if flow == assistantwire.FlowCreateApp {
		what, form = "an app", assistantFormNewApp
	}
	if len(candidates) == 0 {
		return repman.assistantNoClusterFor(r, "An app or a server is added to a cluster", nil)
	}
	var allowed []string
	for _, cl := range candidates {
		if repman.assistantMayAddServer(r, cl) {
			allowed = append(allowed, cl.Name)
		}
	}
	if len(allowed) == 0 {
		return assistantwire.Answer{Text: fmt.Sprintf("You may not add %s to %s: that needs the cluster-create-monitor or app-deployment grant on the cluster.",
			what, assistantNames(candidates))}
	}
	f := &assistantForm{form: form, values: map[string]string{}}
	if len(allowed) == 1 {
		f.cluster = allowed[0]
	} else {
		f.clusters, f.step = allowed, -1
	}
	repman.assistantForms().put(user, f, now)
	return repman.assistantFormQuestion(r, f, fmt.Sprintf("Adding %s: a few questions, then the New server window opens with your answers.", what), false, nil)
}

// assistantFormReply takes the user's message as the answer to the question of their form in
// progress: a cancel ends it, an answer the window would refuse is asked again with the window's
// message and the choices as buttons (the ones it matches when it matches several), the last
// answer opens the window prefilled.
func (repman *ReplicationManager) assistantFormReply(r *http.Request, user string, f *assistantForm, message string, now time.Time) assistantwire.Answer {
	m := strings.TrimSpace(message)
	if assistantIsCancel(m) {
		repman.assistantForms().forget(user)
		return assistantwire.Answer{Text: "Cancelled: nothing was created."}
	}
	spec, err := repman.assistantFormSpec()
	if err != nil {
		repman.assistantForms().forget(user)
		return assistantwire.Answer{Text: "The creation questions cannot be read: " + err.Error()}
	}
	if f.step == -1 {
		choice, several := assistantMatchChoice(m, assistantClusterChoices(f.clusters))
		if choice.Value != "" {
			f.cluster, f.step = choice.Value, 0
			repman.assistantForms().put(user, f, now)
			return repman.assistantFormQuestion(r, f, "", false, nil)
		}
		repman.assistantForms().put(user, f, now)
		if len(several) > 0 {
			return repman.assistantFormQuestion(r, f, fmt.Sprintf("%q matches several clusters: which one?", m), true, several)
		}
		return repman.assistantFormQuestion(r, f, fmt.Sprintf("%q is not one of your clusters: pick one below.", m), true, nil)
	}
	fields := formDef(f, spec).asked()
	if f.step >= len(fields) {
		repman.assistantForms().forget(user)
		return assistantwire.Answer{Text: "This form is already complete."}
	}
	field := fields[f.step]
	value, problem, several := repman.assistantFormCheck(f, field, m, spec)
	if problem != "" {
		repman.assistantForms().put(user, f, now)
		return repman.assistantFormQuestion(r, f, problem, true, several)
	}
	f.values[field.Name] = value
	f.step++
	if f.step < len(fields) {
		repman.assistantForms().put(user, f, now)
		return repman.assistantFormQuestion(r, f, "", false, nil)
	}
	repman.assistantForms().forget(user)
	return repman.assistantFormDone(f, spec)
}

// assistantFormAccepts: the message answers the current question of the form, as it is (a choice
// of the list, a value of the field's type): it is taken, never read as a new request.
func (repman *ReplicationManager) assistantFormAccepts(f *assistantForm, message string) bool {
	if f.step == -1 {
		choice, _ := assistantMatchChoice(message, assistantClusterChoices(f.clusters))
		return choice.Value != ""
	}
	spec, err := repman.assistantFormSpec()
	if err != nil {
		return false
	}
	fields := formDef(f, spec).asked()
	if f.step >= len(fields) {
		return false
	}
	_, problem, _ := repman.assistantFormCheck(f, fields[f.step], message, spec)
	return problem == ""
}

// formDef is the form's fields: its own (a tool's), else its window's in forms.json.
func formDef(f *assistantForm, spec *assistantFormSpec) assistantFormDef {
	if f.def != nil {
		return *f.def
	}
	return spec.Forms[f.form]
}

// assistantFormAbandoned is the line that says a new request dropped the form.
func assistantFormAbandoned(f *assistantForm) string {
	if f.tool != "" {
		return "Run " + f.tool + " abandoned."
	}
	switch f.form {
	case "new-cluster":
		return "Create cluster abandoned."
	case "new-server":
		return "Add server abandoned."
	}
	return "Create app abandoned."
}

// assistantClusterChoices are clusters as the choices of "In which cluster?".
func assistantClusterChoices(names []string) []assistantChoice {
	out := make([]assistantChoice, 0, len(names))
	for _, n := range names {
		out = append(out, assistantChoice{Name: n, Value: n})
	}
	return out
}

// assistantMatchChoice reads an answer as one of a list, in this order: its value or its name as
// written (case ignored); the last part of one value ("wordpress" for wordpress/wordpress); the
// start of one value, name or last part only ("word"); one value, name or last part one edit away
// from four letters, two from six ("wordpes": a closed list, one match only). A step that several
// choices match: none, and those choices (the next steps are not tried).
func assistantMatchChoice(answer string, choices []assistantChoice) (assistantChoice, []assistantChoice) {
	v := strings.ToLower(strings.TrimSpace(answer))
	if v == "" {
		return assistantChoice{}, nil
	}
	last := func(s string) string { return s[strings.LastIndexByte(s, '/')+1:] }
	steps := []func(c assistantChoice) bool{
		func(c assistantChoice) bool { return v == strings.ToLower(c.Value) || v == strings.ToLower(c.Name) },
		func(c assistantChoice) bool { return v == strings.ToLower(last(c.Value)) },
		func(c assistantChoice) bool {
			return len(v) >= 2 && (strings.HasPrefix(strings.ToLower(c.Value), v) || strings.HasPrefix(strings.ToLower(c.Name), v) ||
				strings.HasPrefix(strings.ToLower(last(c.Value)), v))
		},
		func(c assistantChoice) bool {
			tol := 0
			switch {
			case len(v) >= 6:
				tol = 2
			case len(v) >= 4:
				tol = 1
			}
			near := func(s string) bool { return assistantSameDigits(v, s) && textdist.Within(v, s, tol) }
			return tol > 0 && (near(strings.ToLower(c.Value)) || near(strings.ToLower(c.Name)) || near(strings.ToLower(last(c.Value))))
		},
	}
	for _, match := range steps {
		var found []assistantChoice
		for _, c := range choices {
			if match(c) {
				found = append(found, c)
			}
		}
		if len(found) == 1 {
			return found[0], nil
		}
		if len(found) > 1 {
			return assistantChoice{}, found
		}
	}
	return assistantChoice{}, nil
}

// assistantFormCheck checks an answer as the window checks its field: required, a port a whole
// number from 1 to 65535, a value of the field's list (assistantMatchChoice; the list's "none"
// leaves it empty), a name or a host one word. It returns the value, or the window's message and,
// when the answer matches several choices, those choices.
func (repman *ReplicationManager) assistantFormCheck(f *assistantForm, field assistantFormField, answer string, spec *assistantFormSpec) (string, string, []assistantChoice) {
	v := strings.TrimSpace(answer)
	lv := strings.ToLower(v)
	if field.Default == "type-port" && (lv == "default" || lv == "defaut") {
		return "", "", nil // the window computes the type's port from the cluster's settings
	}
	if field.None != "" && (strings.EqualFold(v, field.None) || lv == "none" || lv == "aucun" || lv == "aucune") {
		return "", "", nil
	}
	if v == "" {
		if field.Required {
			return "", field.RequiredMessage, nil
		}
		return "", "", nil
	}
	if field.Kind == "port" {
		n, err := strconv.Atoi(v)
		if !assistantDigitsRe.MatchString(v) || err != nil || n < 1 || n > 65535 {
			return "", field.RequiredMessage, nil
		}
		return strconv.Itoa(n), "", nil
	}
	if field.Choices != "" {
		choice, several := assistantMatchChoice(v, repman.assistantFormChoices(f, field, spec))
		switch {
		case choice.Value != "":
			return choice.Value, "", nil
		case len(several) > 0:
			return "", fmt.Sprintf("%s: %q matches several: which one?", field.Label, v), several
		}
		return "", fmt.Sprintf("%s: %q is not in the list: pick one below.", field.Label, v), nil
	}
	if strings.ContainsAny(v, " \t") {
		return "", fmt.Sprintf("%s: one word, without spaces.", field.Label), nil
	}
	return v, "", nil
}

// assistantFormChoices is the list a field offers, from the same source as the window: the
// orchestrators available, the plans, the cluster's app catalogue, the monitor types.
func (repman *ReplicationManager) assistantFormChoices(f *assistantForm, field assistantFormField, spec *assistantFormSpec) []assistantChoice {
	var out []assistantChoice
	switch field.Choices {
	case "orchestrators":
		for _, o := range repman.ServiceOrchestrators {
			if o.Available {
				out = append(out, assistantChoice{Name: o.Name, Value: o.Name})
			}
		}
	case "plans":
		for _, p := range repman.ServicePlans {
			out = append(out, assistantChoice{Name: p.Plan, Value: p.Plan})
		}
	case "app-templates":
		if cl := repman.getClusterByName(f.cluster); cl != nil {
			list, _ := repman.appTemplateCatalogue(cl, false, true)
			for _, t := range list {
				out = append(out, assistantChoice{Name: t.Name, Value: t.Name})
			}
		}
	case "monitorTypes":
		out = append(out, spec.MonitorTypes...)
	case "servers", "proxies", "apps":
		if cl := repman.getClusterByName(f.cluster); cl != nil {
			out = assistantUnitChoices(cl, field.Choices)
		}
	}
	return out
}

// assistantFormDefault is the value a field takes when the user keeps the default: the instance's
// orchestrator, the template's port; "" when the window computes it or there is none.
func (repman *ReplicationManager) assistantFormDefault(f *assistantForm, field assistantFormField) string {
	switch field.Default {
	case "default-orchestrator":
		return repman.Conf.ProvOrchestrator
	case "template-port":
		if cl := repman.getClusterByName(f.cluster); cl != nil && f.values["template"] != "" {
			if content, err := cl.ReadTemplateContent(f.values["template"]); err == nil {
				if m := assistantPortRe.FindSubmatch(content); m != nil {
					return string(m[1])
				}
			}
		}
	}
	return ""
}

// assistantFormQuestion asks the form's current question: its text (after a line saying why, when
// it is asked again: reask, without the catalogue then), the field's list as buttons (only the
// choices an answer matched, when it matched several), its default, and Cancel.
func (repman *ReplicationManager) assistantFormQuestion(r *http.Request, f *assistantForm, before string, reask bool, only []assistantChoice) assistantwire.Answer {
	reply := func(label, value string) assistantwire.Action {
		return assistantwire.Action{Kind: assistantwire.ActionReply, Name: "reply", Label: label, Target: value}
	}
	var a assistantwire.Answer
	var lines []string
	if before != "" {
		lines = append(lines, before)
	}
	if f.step == -1 {
		lines = append(lines, "In which cluster?")
		choices := only
		if choices == nil {
			choices = assistantClusterChoices(f.clusters)
		}
		for _, c := range choices {
			a.Actions = append(a.Actions, reply(c.Name, c.Value))
		}
	} else if spec, err := repman.assistantFormSpec(); err == nil {
		def := formDef(f, spec)
		field := def.asked()[f.step]
		if f.cluster != "" && f.step == 0 && !reask {
			lines = append(lines, "In "+f.cluster+".")
		}
		if field.Choices == "app-templates" && !reask {
			if cl := repman.getClusterByName(f.cluster); cl != nil && repman.assistantMayReadCatalogue(r, cl) {
				lines = append(lines, repman.assistantCatalogue(cl))
			}
		}
		lines = append(lines, field.Question)
		if d := repman.assistantFormDefault(f, field); d != "" {
			a.Actions = append(a.Actions, reply(d+" (default)", d))
		} else if field.Default == "type-port" {
			a.Actions = append(a.Actions, reply("The type's default port", "default"))
		}
		choices := only
		if choices == nil {
			choices = repman.assistantFormChoices(f, field, spec)
		}
		for i, c := range choices {
			if i >= assistantMaxChoices {
				break
			}
			a.Actions = append(a.Actions, reply(c.Name, c.Value))
		}
		if field.None != "" {
			a.Actions = append(a.Actions, reply(field.None, field.None))
		}
	}
	a.Actions = append(a.Actions, reply("Cancel", "cancel"))
	a.Text = strings.Join(lines, "\n")
	return a
}

// assistantFormDone is the end of a form: the window opened prefilled with the answers, after the
// user's confirmation; the window then checks again and creates, as the user.
func (repman *ReplicationManager) assistantFormDone(f *assistantForm, spec *assistantFormSpec) assistantwire.Answer {
	if f.tool != "" {
		return repman.assistantToolFormDone(f)
	}
	def := formDef(f, spec)
	var parts []string
	prefill := map[string]string{}
	for _, field := range def.Fields {
		if v := f.values[field.Name]; v != "" {
			prefill[field.Name] = v
			parts = append(parts, field.Label+" "+v)
		}
	}
	flow, label := assistantwire.FlowAddServer, "Open the New server window of "+f.cluster+", prefilled"
	switch f.form {
	case assistantFormNewApp:
		flow = assistantwire.FlowCreateApp
	case assistantFormNewCluster:
		flow, label = assistantwire.FlowCreateCluster, "Open the New cluster window, prefilled"
	}
	where := def.Window + " window"
	if f.cluster != "" {
		where += " of " + f.cluster
	}
	return assistantwire.Answer{
		Text: fmt.Sprintf("Ready: the %s opens with %s. Review it and confirm there: nothing is created from the chat.",
			where, strings.Join(parts, ", ")),
		// Auto: the window opens at once, prefilled; the user still reviews and confirms there
		Actions: []assistantwire.Action{{Kind: assistantwire.ActionFlow, Name: flow, Label: label, Target: f.cluster, Prefill: prefill, Auto: true}},
	}
}
