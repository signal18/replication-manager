// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package server

// Vigie changes a setting from the chat ("set failover-limit to 3", "active le backup restic",
// "passe la rétention à 7 jours"): the program resolves the setting and the value, never the
// model, from the instance's own setting definitions (the flags: key, type, default, help line),
// checks them as the settings API would (the type, a secret never, an immutable key refused with
// the existing message, the user's right), and shows a card: the setting, its scope, its current
// and new values, its help line. Nothing changes until the user clicks Apply, which the GUI makes
// through the same settings API call as the settings page, as the user (logged and recorded like
// any change, F11); Undo sets the previous value back the same way. Several settings matching, or a
// value that does not read, are asked with buttons (doc/implementation/cluster/ASSISTANT_PLUGIN.md,
// § Changing a setting from the chat).

import (
	"fmt"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/signal18/replication-manager/cluster"
	assistantwire "github.com/signal18/replication-manager/cluster/assistantplugin/wire"
	"github.com/signal18/replication-manager/config"
	"github.com/spf13/pflag"
)

// assistantSetting is a setting as the instance defines it: its flag's type, default and help.
type assistantSetting struct {
	key, kind, def, help string
}

var assistantSettingIndex struct {
	once sync.Once
	m    map[string]assistantSetting
	keys []string
}

// assistantSettings are the instance's settings, from the flags it defines (AddFlags, on a flag set
// of its own): the one definition of a setting's type, default and help line.
func (repman *ReplicationManager) assistantSettings() (map[string]assistantSetting, []string) {
	assistantSettingIndex.once.Do(func() {
		fs := pflag.NewFlagSet("assistant-settings", pflag.ContinueOnError)
		var c config.Config
		repman.AddFlags(fs, &c, false)
		m := map[string]assistantSetting{}
		fs.VisitAll(func(f *pflag.Flag) {
			m[f.Name] = assistantSetting{key: f.Name, kind: f.Value.Type(), def: f.DefValue, help: f.Usage}
		})
		// verbose is the root command's flag (server_cmd.go), not AddFlags', and a cluster switch of
		// the settings API: without it, "enable verbose" read backup-restic-mount-verbose
		if f := rootCmd.PersistentFlags().Lookup("verbose"); f != nil {
			m[f.Name] = assistantSetting{key: f.Name, kind: f.Value.Type(), def: f.DefValue, help: f.Usage}
		}
		keys := make([]string, 0, len(m))
		for k := range m {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		assistantSettingIndex.m, assistantSettingIndex.keys = m, keys
	})
	return assistantSettingIndex.m, assistantSettingIndex.keys
}

var (
	// assistantSetRe: "set <setting> to <value>" (English and French, folded).
	assistantSetRe = regexp.MustCompile(`^(?:please\s+|peux[- ]tu\s+|tu peux\s+|pourrais[- ]tu\s+)?(?:set|change|put|update|configure|passe|passer|mets|mettre|regle|regler|changer|fixe|fixer|definis|definir)\s+(?:the\s+|la\s+|le\s+|les\s+|l')?(.+?)\s+(?:to|at|=|a|en|sur)\s+(.+?)\s*[.!?]*$`)
	// assistantToggleRe: "enable <setting>", "désactive <setting>".
	assistantToggleRe = regexp.MustCompile(`^(?:please\s+|peux[- ]tu\s+|tu peux\s+)?(enable|disable|activate|deactivate|turn on|turn off|switch on|switch off|active|activer|activez|desactive|desactiver|desactivez)\s+(?:the\s+|la\s+|le\s+|les\s+|l')?(.+?)\s*[.!?]*$`)
	// assistantNumberRe: the first number of a value ("7 jours").
	assistantNumberRe = regexp.MustCompile(`-?\d+(?:\.\d+)?`)
)

// assistantSettingRequestOf reads a request to change a setting: the words that name the setting
// and the value; ok false when the question asks no such change.
func assistantSettingRequestOf(question string) (keyText, value string, ok bool) {
	q := strings.TrimSpace(assistantFold.Replace(strings.ToLower(question)))
	if m := assistantToggleRe.FindStringSubmatch(q); m != nil {
		on := "true"
		switch m[1] {
		case "disable", "deactivate", "turn off", "switch off", "desactive", "desactiver", "desactivez":
			on = "false"
		}
		return strings.TrimSpace(m[2]), on, true
	}
	if m := assistantSetRe.FindStringSubmatch(q); m != nil {
		return strings.TrimSpace(m[1]), strings.Trim(strings.TrimSpace(m[2]), `"'`), true
	}
	return "", "", false
}

// assistantSettingWordsFR are the French words of settings' names (folded) and the parts of keys
// they mean: the setting's words only (the documentation's French is the plugin's).
var assistantSettingWordsFR = map[string][]string{"retention": {"keep", "retention"}, "sauvegarde": {"backup"},
	"sauvegardes": {"backup"}, "bascule": {"failover", "switchover"}, "basculement": {"failover"}, "limite": {"limit"},
	"delai": {"delay", "timeout"}, "journal": {"log"}, "journaux": {"log"}, "maitre": {"master"}, "replique": {"slave"},
	"surveillance": {"monitoring"}, "alerte": {"alert"}, "alertes": {"alert"}, "chiffrement": {"encryption"},
	"planificateur": {"scheduler"}, "quotidien": {"daily"}, "quotidienne": {"daily"}, "quotidiennes": {"daily"},
	"hebdomadaire": {"weekly"}, "mensuelle": {"monthly"}, "horaire": {"hourly"}, "archive": {"archive"}}

// assistantSettingStop are words of a request that never name a setting.
var assistantSettingStop = map[string]bool{"the": true, "of": true, "for": true, "setting": true, "parameter": true,
	"de": true, "du": true, "des": true, "la": true, "le": true, "les": true, "pour": true, "parametre": true, "reglage": true}

// assistantResolveSetting is the setting the words name: a key as written (or its words joined by
// dashes), else the keys whose parts hold every word (a French word by its English parts), the
// fewest extra parts first; several equally near are all returned, for the user to pick.
func (repman *ReplicationManager) assistantResolveSetting(keyText string) []string {
	m, keys := repman.assistantSettings()
	t := strings.TrimSpace(keyText)
	if _, ok := m[t]; ok {
		return []string{t}
	}
	if dashed := strings.Join(strings.Fields(t), "-"); m[dashed].key != "" {
		return []string{dashed}
	}
	var groups [][]string
	for _, w := range strings.FieldsFunc(t, func(r rune) bool { return r == ' ' || r == '-' || r == '\'' }) {
		if assistantSettingStop[w] {
			continue
		}
		alts := append([]string{w, strings.TrimSuffix(w, "s")}, assistantSettingWordsFR[w]...)
		groups = append(groups, alts)
	}
	if len(groups) == 0 {
		return nil
	}
	best, out := 1<<30, []string(nil)
	for _, k := range keys {
		parts := strings.Split(k, "-")
		match := true
		for _, alts := range groups {
			found := false
			for _, a := range alts {
				for _, p := range parts {
					if p == a || len(a) >= 4 && strings.HasPrefix(p, a) {
						found = true
					}
				}
			}
			if !found {
				match = false
				break
			}
		}
		if !match {
			continue
		}
		switch extra := len(parts) - len(groups); {
		case extra < best:
			best, out = extra, []string{k}
		case extra == best:
			out = append(out, k)
		}
	}
	return out
}

// assistantSettingValue reads a value as the setting's type takes it: a switch on or off, a whole
// number, a number, a text. The second result is what the user is told when it does not read.
func assistantSettingValue(s assistantSetting, raw string) (string, string) {
	v := strings.TrimSpace(raw)
	switch s.kind {
	case "bool":
		switch strings.ToLower(v) {
		case "true", "on", "yes", "oui", "1", "enable", "enabled", "active", "actif", "activated":
			return "true", ""
		case "false", "off", "no", "non", "0", "disable", "disabled", "inactive", "inactif", "deactivated":
			return "false", ""
		}
		return "", fmt.Sprintf("%s is on or off: %q is neither.", s.key, v)
	case "int", "int8", "int16", "int32", "int64", "uint", "uint8", "uint16", "uint32", "uint64":
		n := assistantNumberRe.FindString(v)
		if n == "" || strings.Contains(n, ".") {
			return "", fmt.Sprintf("%s is a whole number: %q is not.", s.key, v)
		}
		if strings.HasPrefix(s.kind, "uint") && strings.HasPrefix(n, "-") {
			return "", fmt.Sprintf("%s is a whole number of 0 or more: %q is not.", s.key, v)
		}
		return n, ""
	case "float32", "float64":
		if n := assistantNumberRe.FindString(v); n != "" {
			return n, ""
		}
		return "", fmt.Sprintf("%s is a number: %q is not.", s.key, v)
	case "string":
		return v, ""
	}
	return "", fmt.Sprintf("%s (%s) is changed in its page, not from the chat.", s.key, s.kind)
}

// assistantToolValue is a setting's value as cluster-set-setting takes it: on and off for a switch.
func assistantToolValue(s assistantSetting, v string) string {
	if s.kind == "bool" {
		switch v {
		case "true":
			return "on"
		case "false":
			return "off"
		}
	}
	return v
}

// assistantSettingAnswer answers a request to change a setting: the card, or why not, or the
// settings to pick from. cl is the cluster asked about (nil: none); an instance setting needs none.
func (repman *ReplicationManager) assistantSettingAnswer(r *http.Request, cl *cluster.Cluster, keyText, rawValue string) assistantwire.Answer {
	keys := repman.assistantResolveSetting(keyText)
	where := ""
	if cl != nil {
		where = " on " + cl.Name
	}
	switch {
	case len(keys) == 0:
		return assistantwire.Answer{Text: fmt.Sprintf("No setting is named %q. Name it as the settings page does (failover-limit, backup-keep-daily...).", keyText)}
	case len(keys) > 1:
		a := assistantwire.Answer{Text: fmt.Sprintf("Several settings match %q: which one?", keyText)}
		for i, k := range keys {
			if i >= 6 {
				break
			}
			a.Actions = append(a.Actions, assistantwire.Action{Kind: assistantwire.ActionReply, Name: "reply", Label: k,
				Target: "set " + k + " to " + rawValue + where})
		}
		return a
	}
	m, _ := repman.assistantSettings()
	s := m[keys[0]]
	value, problem := assistantSettingValue(s, rawValue)
	if problem != "" {
		a := assistantwire.Answer{Text: problem}
		if s.kind == "bool" {
			for _, v := range []string{"on", "off"} {
				a.Actions = append(a.Actions, assistantwire.Action{Kind: assistantwire.ActionReply, Name: "reply", Label: v,
					Target: "set " + s.key + " to " + v + where})
			}
		}
		return a
	}
	if _, secret := credentialSettings[s.key]; secret || strings.Contains(s.key, "password") || strings.Contains(s.key, "secret") ||
		strings.Contains(s.key, "credential") || strings.HasSuffix(s.key, "-key") || strings.HasSuffix(s.key, "-token") {
		return assistantwire.Answer{Text: s.key + " is a secret or a credential: it is never changed from the chat, only in its page."}
	}
	change := &assistantwire.SettingChange{Key: s.key, New: value, Help: s.help}
	if config.IsScope(s.key, "server") {
		change.Scope = "instance"
		if err := repman.immutableGlobalSetting(s.key); err != nil {
			return assistantwire.Answer{Text: err.Error()}
		}
		claims, err := repman.GetJWTClaims(r)
		if err != nil || !repman.isInstanceAdminSession(claims) {
			return assistantwire.Answer{Text: "Only the local admin account changes global settings: " + s.key + " is one."}
		}
		change.Current, _ = repman.Conf.GetValueByKey(s.key)
	} else {
		if cl == nil {
			return assistantwire.Answer{Text: s.key + " is a cluster's setting: open the cluster, or name it in your request."}
		}
		change.Scope, change.Cluster = "cluster", cl.Name
		if err := immutableClusterSetting(cl, s.key); err != nil {
			// the settings API's own refusal (its 409); a key the cluster's orchestrator block sets
			// is changed in that block, in the global Setup
			text := err.Error()
			if cl.Conf.OrchestratorBlockOwns(s.key) {
				text += ". The orchestrators' settings are in Setup → Orchestrators."
			}
			return assistantwire.Answer{Text: text}
		}
		if cl.Conf.IsVariableImmutable(s.key) {
			return assistantwire.Answer{Text: fmt.Errorf("%s: %w", s.key, errImmutableGlobalSetting).Error()}
		}
		if !repman.assistantMayChangeSetting(r, cl, s.key) {
			return assistantwire.Answer{Text: fmt.Sprintf("You may not change %s on %s: that needs the cluster-settings grant there.", s.key, cl.Name)}
		}
		change.Current, _ = cl.Conf.GetValueByKey(s.key)
		// applied through the MCP tool cluster-set-setting (the settings API's own set, as the
		// user): a switch takes on and off there, the state set, never toggled
		change.Tool, change.ApplyValue, change.UndoValue = "cluster-set-setting", assistantToolValue(s, change.New), assistantToolValue(s, change.Current)
	}
	if change.Current == change.New {
		return assistantwire.Answer{Text: fmt.Sprintf("%s is already %s%s.", s.key, change.New, where)}
	}
	return assistantwire.Answer{
		Text: fmt.Sprintf("Change %s%s from %s to %s? Nothing changes until you click Apply.", s.key, where,
			strconv.Quote(change.Current), strconv.Quote(change.New)),
		Actions: []assistantwire.Action{{Kind: assistantwire.ActionSetting, Name: s.key, Label: "Apply", Target: change.Scope, Setting: change}},
	}
}

// assistantMayChangeSetting: the user may change the cluster's setting, as the settings API's set
// checks it (POST /api/clusters/{name}/settings/actions/set/{key}/{value}: the cluster-settings
// grant, or the key's own grant); the help's "change a setting" line asks it for failover-limit.
func (repman *ReplicationManager) assistantMayChangeSetting(r *http.Request, cl *cluster.Cluster, key string) bool {
	return repman.assistantCan(r, cl, http.MethodGet, "/api/clusters/"+cl.Name+"/settings/actions/set/"+key+"/x")
}
