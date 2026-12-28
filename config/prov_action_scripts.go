// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package config

import (
	"reflect"
	"strings"
	"sync"
)

// The client's scripts around each orchestrator action (F6): prov-<type>-<action>-pre-script runs
// before the action, prov-<type>-<action>-post-script after it. One key per type, action and
// phase; an empty key runs nothing (T14). The cluster runs them from one place
// (cluster/prov_action_scripts.go). Design: doc/implementation/cluster/PROV_ACTION_SCRIPTS.md.
const (
	ProvActionScriptPre  = "pre"
	ProvActionScriptPost = "post"
)

// The types of the keys: the service a database server, a proxy, an app, or the host (VM) under a
// database server or a proxy.
const (
	ProvActionTypeDb    = "db"
	ProvActionTypeProxy = "proxy"
	ProvActionTypeApp   = "app"
	ProvActionTypeHost  = "host"
)

// ProvActionScriptActions are the actions of each type that get scripts: the actions of the
// Orchestrator sub-interfaces (cluster/orchestrator.go) the common code runs on a service. Getters,
// abort, clear state and the internal steps (the Galera bootstrap option, the definition refresh)
// get none; the failover and switchover keep failover-pre-script and failover-post-script.
var ProvActionScriptActions = []struct {
	Type    string
	Actions []string
}{
	{ProvActionTypeDb, []string{"provision", "unprovision", "start", "stop", "restart", "freeze", "unfreeze", "update-config", "upgrade"}},
	{ProvActionTypeProxy, []string{"provision", "unprovision", "start", "stop"}},
	{ProvActionTypeApp, []string{"provision", "unprovision", "start", "stop", "restart", "update-config", "reload"}},
	{ProvActionTypeHost, []string{"provision", "unprovision", "start", "stop", "reboot"}},
}

// ProvActionScriptKey is the key of the script of one type, action and phase.
func ProvActionScriptKey(typ, action, phase string) string {
	return "prov-" + typ + "-" + action + "-" + phase + "-script"
}

// ProvActionScriptKeys are every pre and post script key, in the order of ProvActionScriptActions.
func ProvActionScriptKeys() []string {
	var keys []string
	for _, t := range ProvActionScriptActions {
		for _, a := range t.Actions {
			keys = append(keys, ProvActionScriptKey(t.Type, a, ProvActionScriptPre), ProvActionScriptKey(t.Type, a, ProvActionScriptPost))
		}
	}
	return keys
}

// ProvActionScriptLegacyKeysOf are the legacy names of a script key, from the alias map
// (GetKeyAliasMap: prov-db-bootstrap-script for prov-db-provision-post-script...), none for most.
// They ran after the database or proxy action with the credentials on the command line; a script
// set under one of them keeps those arguments.
func ProvActionScriptLegacyKeysOf(key string) []string {
	var names []string
	for legacy, k := range keyAliases {
		if k == key {
			names = append(names, legacy)
		}
	}
	return names
}

// provActionScriptFields maps each script key to its Config field, from the mapstructure tags.
var provActionScriptFields = sync.OnceValue(func() map[string]int {
	want := map[string]bool{}
	for _, k := range ProvActionScriptKeys() {
		want[k] = true
	}
	m := map[string]int{}
	t := reflect.TypeOf(Config{})
	for i := 0; i < t.NumField(); i++ {
		key, _, _ := strings.Cut(t.Field(i).Tag.Get("mapstructure"), ",")
		if want[key] && t.Field(i).Type.Kind() == reflect.String {
			m[key] = i
		}
	}
	return m
})

// IsProvActionScriptKey tells whether key is one of the pre or post script keys.
func IsProvActionScriptKey(key string) bool {
	_, ok := provActionScriptFields()[key]
	return ok
}

// ProvActionScriptField is the field of a script key, nil for another key: the flags and the
// settings API set it through this pointer.
func (conf *Config) ProvActionScriptField(key string) *string {
	i, ok := provActionScriptFields()[key]
	if !ok || conf == nil {
		return nil
	}
	return reflect.ValueOf(conf).Elem().Field(i).Addr().Interface().(*string)
}

// ProvActionScript is the script of one type, action and phase: "" when none is set.
func (conf *Config) ProvActionScript(typ, action, phase string) string {
	if f := conf.ProvActionScriptField(ProvActionScriptKey(typ, action, phase)); f != nil {
		return strings.TrimSpace(*f)
	}
	return ""
}
