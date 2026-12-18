// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package server

import (
	"errors"
	"fmt"
	"strings"

	"github.com/signal18/replication-manager/config"
)

// The default orchestrator (#2657) is the instance's prov-orchestrator, the key of the default
// section every new cluster inherits: no new key. The admin marks it in Setup →
// Orchestrators (the global settings API, local admin only); a change never moves a cluster
// (no fan-out, setServerSetting). A cluster created without a choice deploys on it.

// errDefaultOrchestratorRemoved refuses removing the block marked as the default.
var errDefaultOrchestratorRemoved = errors.New("it is the default orchestrator of new clusters: mark another one as the default first")

// defaultOrchestratorExplicit: the admin set the instance's prov-orchestrator (in /etc, through
// the API, or to a value other than the setting's default).
func (repman *ReplicationManager) defaultOrchestratorExplicit() bool {
	conf := repman.Conf
	if _, ok := conf.GetImmuableFlag("prov-orchestrator"); ok {
		return true
	}
	if _, ok := conf.GetDynamicFlag("prov-orchestrator"); ok {
		return true
	}
	def, _ := conf.DefaultFlagMap["prov-orchestrator"].(string)
	return conf.ProvOrchestrator != def
}

// defaultOrchestrator is the orchestrator (a block name or a type) a cluster created without a
// choice deploys on: the instance's prov-orchestrator; when the admin never set it and a single
// block exists, that block.
func (repman *ReplicationManager) defaultOrchestrator() string {
	if !repman.defaultOrchestratorExplicit() {
		// the extra instances only: a type's entry is the type itself (#2657)
		var extras []string
		for name, b := range repman.Conf.OrchestratorBlocks() {
			if !config.IsOrchestratorTypeEntry(b) {
				extras = append(extras, name)
			}
		}
		if len(extras) == 1 {
			return extras[0]
		}
	}
	return repman.Conf.ProvOrchestrator
}

// defaultOrchestratorType is the type the default orchestrator resolves to: what the
// instance-level checks compare (self-service needs OpenSVC or Kubernetes).
func (repman *ReplicationManager) defaultOrchestratorType() string {
	return repman.Conf.OrchestratorTypeOf(repman.defaultOrchestrator())
}

// validOrchestratorChoice: value names a block, or a type enabled on the instance
// (prov-orchestrator-enable), the list the clusters choose from (GetOrchestratorsProv).
func (repman *ReplicationManager) validOrchestratorChoice(value string) error {
	value = strings.TrimSpace(value)
	for _, o := range repman.Conf.GetOrchestratorsProv() {
		if o.Name == value && o.Available {
			return nil
		}
	}
	return fmt.Errorf("prov-orchestrator %q: not an orchestrator block nor an enabled type of this instance", value)
}

// isDefaultOrchestratorBlock: name is the block the admin marked as the default.
func (repman *ReplicationManager) isDefaultOrchestratorBlock(name string) bool {
	return repman.defaultOrchestratorExplicit() && strings.EqualFold(repman.Conf.ProvOrchestrator, name)
}

// newClusterOrchestrator is the orchestrator a new cluster deploys on: the one its creator
// chose (the new cluster dialog, the add-cluster API's orchestrator, a child cluster's plan),
// else the default (the API without it, the marketplace self-service).
func (repman *ReplicationManager) newClusterOrchestrator(chosen string) string {
	if chosen = strings.TrimSpace(chosen); chosen != "" {
		return chosen
	}
	return repman.defaultOrchestrator()
}
