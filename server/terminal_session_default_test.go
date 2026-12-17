// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package server

import (
	"testing"

	"github.com/signal18/replication-manager/config"
)

// TestTerminalSessionDefaultOnResolvedType: the terminal sessions stay on for a block of type
// opensvc (the type is compared, never the block's name), go off for another type, and a value
// the operator saved at runtime stays.
func TestTerminalSessionDefaultOnResolvedType(t *testing.T) {
	blocks := map[string]*config.OrchestratorConfig{
		"infra1": {Name: "infra1", Type: config.ConstOrchestratorOpenSVC},
		"k8s":    {Name: "k8s", Type: config.ConstOrchestratorKubernetes},
	}
	cases := []struct {
		name      string
		def       string
		clusters  []string
		immutable bool
		dynamic   bool
		want      bool
	}{
		{"opensvc type", "opensvc", nil, false, false, true},
		{"opensvc block", "infra1", nil, false, false, true},
		{"cluster on an opensvc block", "opensvc", []string{"infra1"}, false, false, true},
		{"kube block", "k8s", nil, false, false, false},
		{"cluster on a kube block", "infra1", []string{"k8s"}, false, false, false},
		{"immutable default", "onpremise", nil, true, false, true},
		{"saved at runtime", "onpremise", []string{"k8s"}, false, true, true},
	}
	for _, c := range cases {
		conf := &config.Config{TerminalSessionEnabled: true}
		conf.SetOrchestratorBlocks(blocks)
		dyn := map[string]interface{}{}
		if c.dynamic {
			dyn["terminal-session-enabled"] = true
		}
		applyTerminalSessionDefault(conf, c.immutable, dyn, c.def, c.clusters)
		if conf.TerminalSessionEnabled != c.want {
			t.Errorf("%s: terminal-session-enabled %v, want %v", c.name, conf.TerminalSessionEnabled, c.want)
		}
	}
}
