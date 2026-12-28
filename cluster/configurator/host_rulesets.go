// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package configurator

import (
	"strings"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/plugins/orchestrators"
	"github.com/signal18/replication-manager/utils/moduleset"
)

// The host delivery scripts (SERVICE_DESCRIPTION.md section 8, OVERLAY.md section 8.1): files of
// the overlay, <product>/<deb|rpm|package/deb|package/rpm>/bootstrap/<arch>/ for a database server,
// proxy/<haproxy|proxysql/default>/bootstrap/<arch>/ for a proxy, written into config.tar.gz at
// bootstrap/<arch>/ for a host delivery only. Which branch is chosen by the delivery (the tags it
// implies, never stored), not by the collector's filters: one branch per archive.

// IsHostRuleset tells whether name is a ruleset of the host scripts as the exports of 24/12
// carried them (<moduleset>.cnf.host.*): none is rendered any more (a pull copy of that day may
// still have them; the scripts come from the overlay).
func IsHostRuleset(name string) bool { return strings.Contains(name, moduleset.HostRulesetSegment) }

// SetDelivery records the delivery kind of the cluster's orchestrator (OrchestratorTraits.Delivery),
// which the host scripts are chosen with; set by the cluster before each generation.
func (configurator *Configurator) SetDelivery(kind orchestrators.DeliveryKind) {
	configurator.delivery.Store(kind)
}

// Delivery is the delivery kind SetDelivery recorded, empty when none was.
func (configurator *Configurator) Delivery() orchestrators.DeliveryKind {
	kind, _ := configurator.delivery.Load().(orchestrators.DeliveryKind)
	return kind
}

// hostDelivery tells whether the archive carries host scripts: not for an image or a software
// release (the image replaces the install and the upgrade, the configuration comes in the same
// archive), yes for a host delivery (on-premise, a VM, a binary package) and when the orchestrator
// does not say.
func (configurator *Configurator) hostDelivery() bool {
	switch configurator.Delivery() {
	case orchestrators.DeliveryImage, orchestrators.DeliverySoftwareRelease:
		return false
	}
	return true
}

// DBBootstrapDir is the branch of a database server's host scripts under its product's overlay
// directory, the tags the delivery implies: package/<os> for a binary package (the package
// database tag, or an orchestrator delivering a tarball), else <os>; the OS family deb, or rpm
// with the rpm database tag (debian is the default of the host bootstraps, which no tag says).
// The two are exclusive: one branch writes bootstrap/<arch>/.
func (configurator *Configurator) DBBootstrapDir() string {
	os := "deb"
	if configurator.HaveTag(TypeDB, "rpm") {
		os = "rpm"
	}
	if configurator.HaveTag(TypeDB, "package") || configurator.Delivery() == orchestrators.DeliveryTarball {
		return "package/" + os
	}
	return os
}

// bootstrapRuleset is the ruleset whose overlay branch gives the host scripts (bootstrap/) of
// type t's archive, root being the moduleset's root ruleset: the delivery's branch for a database
// server, the one of the proxy's own type (proxyType) for a proxy; "" when the archive carries
// none (not a host delivery, an app, a proxy type without scripts).
func (configurator *Configurator) bootstrapRuleset(t, root, proxyType string) string {
	if !configurator.hostDelivery() {
		return ""
	}
	dir := ""
	switch t {
	case TypeDB:
		dir = configurator.DBBootstrapDir()
	case TypeProxy:
		dir = moduleset.ProxyBootstrapDir(proxyType)
	}
	if dir == "" {
		return ""
	}
	return root + "." + strings.ReplaceAll(dir, "/", ".")
}

// ruleApplies tells whether a file rule of rule is written for type t: today's answer (matched)
// for every ruleset but the host scripts' ones of 24/12, never written (IsHostRuleset).
func (configurator *Configurator) ruleApplies(t string, rule *config.ComplianceRuleset, matched bool) bool {
	return matched && !IsHostRuleset(rule.Name)
}
