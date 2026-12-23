// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package assistantplugin

import (
	"slices"
	"unicode/utf8"

	"github.com/signal18/replication-manager/cluster/assistantplugin/wire"
)

// MaxActions bounds the actions an answer offers.
const MaxActions = 4

// maxLocationText bounds each text of a location the GUI shows.
const maxLocationText = 200

// KeepOffered keeps, of the actions an answer offers, those its ask allowed: an API call or a GUI
// flow only when it is one the ask offered, exactly (the ask's own copy is kept: its label, its
// path), and a GUI location only on a page the ask lets the user open, for the setting it names. The plugin's
// checks are not trusted for this: what the GUI renders as a button comes from here.
func KeepOffered(actions []wire.Action, ask wire.Ask) []wire.Action {
	var out []wire.Action
	seen := map[string]bool{}
	keep := func(a wire.Action) {
		key := a.Kind + "|" + a.Name + "|" + a.Target + "|" + a.Path
		if !seen[key] { // once each
			seen[key] = true
			out = append(out, a)
		}
	}
	for _, a := range actions {
		if len(out) >= MaxActions {
			break
		}
		switch a.Kind {
		case wire.ActionCall, wire.ActionFlow, wire.ActionRun:
			// the ask's own copy: a plugin built before a field (Run) drops it from its copy
			for _, o := range ask.Actions {
				if o.Kind == a.Kind && o.Name == a.Name && o.Target == a.Target && o.Method == a.Method && o.Path == a.Path {
					keep(o)
					break
				}
			}
		case wire.ActionOpen:
			if l := a.Open; l != nil && l.Setting != "" && a.Target == l.Setting && slices.Contains(ask.Pages, l.Page) && plainLocation(a) {
				keep(a)
			}
		}
	}
	return out
}

// plainLocation: the texts of an open action are short, valid UTF-8.
func plainLocation(a wire.Action) bool {
	texts := append([]string{a.Name, a.Label, a.Target, a.Open.Setting, a.Open.Section, a.Open.Frame, a.Open.Label}, a.Open.Tabs...)
	if len(a.Open.Tabs) > 6 {
		return false
	}
	for _, t := range texts {
		if len(t) > maxLocationText || !utf8.ValidString(t) {
			return false
		}
	}
	return true
}
