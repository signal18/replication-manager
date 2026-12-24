// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package configurator

import (
	"strings"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/plugins/orchestrators"
)

// The host delivery scripts (SERVICE_DESCRIPTION.md section 8): the on-premise tree
// (share/dashboard/static/configurator/onpremise/<packaging>/<os>/<product>/<action>) is fed to the
// collector by tools/compliance-scripts as one ruleset per directory,
// <moduleset>.cnf.host.<packaging>.<os>.<product>, on the filterset of the directory's tag
// (system.deb, system.rpm, system.package), each file a file rule at init/host/<product>/<file>,
// mode 755. The configurator writes them into config.tar.gz like any file rule, matched against
// the tags in force plus the ones the delivery implies (hostTags), never stored.

// HostRulesetSegment names a ruleset of the host delivery scripts.
const HostRulesetSegment = ".cnf.host."

// IsHostRuleset tells whether name is a ruleset of the host delivery scripts.
func IsHostRuleset(name string) bool { return strings.Contains(name, HostRulesetSegment) }

// SetDelivery records the delivery kind of the cluster's orchestrator (OrchestratorTraits.Delivery),
// which the host scripts' rulesets are matched with; set by the cluster before each generation.
func (configurator *Configurator) SetDelivery(kind orchestrators.DeliveryKind) {
	configurator.delivery.Store(kind)
}

// Delivery is the delivery kind SetDelivery recorded, empty when none was.
func (configurator *Configurator) Delivery() orchestrators.DeliveryKind {
	kind, _ := configurator.delivery.Load().(orchestrators.DeliveryKind)
	return kind
}

// hostTags are the tags a host scripts' ruleset is matched with besides those of type t, for the
// delivery kind: none for an image or a software release (the image replaces the install and the
// upgrade, the configuration comes in the same archive: no host script goes into it); for a host
// delivery (on-premise, a VM, a binary package), the OS and packaging tags of the database tags
// (rpm, package; a proxy's host follows them as HostDelivery does), the package tag for an
// orchestrator that says it delivers a binary package, and deb when the database tags name neither
// rpm nor package (debian is the default of the host bootstraps, which no tag says). Only the host
// scripts' rulesets see them: every other file of the archive is unchanged.
func (configurator *Configurator) hostTags(t string) ([]string, bool) {
	kind := configurator.Delivery()
	switch kind {
	case orchestrators.DeliveryImage, orchestrators.DeliverySoftwareRelease:
		return nil, false
	}
	tags := append([]string{}, configurator.Tags(t)...)
	rpm, pkg := configurator.HaveTag(TypeDB, "rpm"), configurator.HaveTag(TypeDB, "package")
	if rpm {
		tags = append(tags, "rpm")
	}
	if pkg || kind == orchestrators.DeliveryTarball {
		tags = append(tags, "package")
	}
	if !rpm && !pkg && kind != orchestrators.DeliveryTarball {
		tags = append(tags, "deb")
	}
	return tags, true
}

// ruleApplies tells whether a file rule of rule is written for type t: today's answer (matched)
// for every ruleset but the host scripts' ones, which match hostTags.
func (configurator *Configurator) ruleApplies(t string, rule *config.ComplianceRuleset, matched bool) bool {
	if !IsHostRuleset(rule.Name) {
		return matched
	}
	tags, ok := configurator.hostTags(t)
	if !ok {
		return false
	}
	for _, tag := range tags {
		if filterMatchesTag(rule.Filter, tag) {
			return true
		}
	}
	return false
}
