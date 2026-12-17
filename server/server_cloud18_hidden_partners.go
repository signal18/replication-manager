// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package server

import (
	"errors"
	"slices"
	"strings"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/peer"
)

// Hidden partners (cloud18-hidden-partners, cloud18-hide-new-partners): a partner instance hides
// the offers of chosen other partners on its own instance only. A partner is named by its
// Cloud18 domain (peer/peer_hidden.go). Both settings work on the partner plan only: the plan the
// back office delivered (the pull repository's cloud18.toml) in the state "active". On any other
// plan the filter is not applied and the saved values are kept for when the plan comes back.

// errHiddenPartnersNeedPartnerPlan: the global settings API refuses both settings off the partner plan.
var errHiddenPartnersNeedPartnerPlan = errors.New("partner plan only: hiding partners needs the Cloud18 partner plan, active")

// isHiddenPartnersSetting: the settings that need the partner plan.
func isHiddenPartnersSetting(name string) bool {
	return name == "cloud18-hidden-partners" || name == "cloud18-hide-new-partners"
}

// cloud18PartnerPlanActive: this instance is registered to Cloud18 and the back office answered
// the partner plan, active (cloud18SubscriptionView: "active" only for the plan requested).
func (repman *ReplicationManager) cloud18PartnerPlanActive() bool {
	if repman.Conf == nil || !repman.Conf.Cloud18 {
		return false
	}
	v := repman.cloud18SubscriptionView()
	return v["planActive"] == "partner" && v["state"] == "active"
}

// partnerList reads a comma-separated list of partner domains: normalized, without blanks nor
// duplicates, in the order given.
func partnerList(value string) []string {
	out := []string{}
	for _, d := range config.SplitGatewayList(value) {
		if d = peer.NormalizePartnerDomain(d); d != "" && !slices.Contains(out, d) {
			out = append(out, d)
		}
	}
	return out
}

// ownPartnerDomain is this instance's own partner identifier: it is never hidden nor listed.
func (repman *ReplicationManager) ownPartnerDomain() string {
	return peer.NormalizePartnerDomain(repman.Conf.Cloud18Domain)
}

// CatalogPartners: the partners of the catalogue another than this instance's, the choices of the
// hidden partners list in the global settings.
func (repman *ReplicationManager) CatalogPartners() []string {
	if repman.PeerManager == nil {
		return []string{}
	}
	own := repman.ownPartnerDomain()
	out := []string{}
	for _, d := range repman.PeerManager.CatalogPartners() {
		if d != own {
			out = append(out, d)
		}
	}
	return out
}

// applyHiddenPartners hands the peer manager the partners to hide: the saved list on the partner
// plan, none on any other plan (the list stays saved). The instance's own domain is never hidden.
func (repman *ReplicationManager) applyHiddenPartners() {
	if repman.PeerManager == nil {
		return
	}
	var hidden []string
	if repman.cloud18PartnerPlanActive() {
		own := repman.ownPartnerDomain()
		for _, d := range partnerList(repman.Conf.Cloud18HiddenPartners) {
			if d != own {
				hidden = append(hidden, d)
			}
		}
	}
	repman.PeerManager.SetHiddenPartners(hidden)
}

// hiddenPartnersInForce: the partners hidden on this instance now (none off the partner plan).
func (repman *ReplicationManager) hiddenPartnersInForce() []string {
	if repman.PeerManager == nil {
		return []string{}
	}
	return repman.PeerManager.HiddenPartners()
}

// recordCatalogPartners records the partners of the catalogue this instance has not seen yet in
// cloud18-known-partners and, when hide is true, adds them to cloud18-hidden-partners. The first
// record (no partner known yet) is the baseline: it hides nothing, since nobody can tell which of
// those partners came after the setting. It reports whether a value changed (the caller saves).
// A list set in the configuration file (immutable) is the operator's: nothing is added to it.
func (repman *ReplicationManager) recordCatalogPartners(hide bool) bool {
	catalog := repman.CatalogPartners()
	if len(catalog) == 0 {
		return false // no catalogue read yet: not a baseline
	}
	known := partnerList(repman.Conf.Cloud18KnownPartners)
	baseline := len(known) == 0
	_, hiddenImmutable := repman.Conf.GetImmuableFlag("cloud18-hidden-partners")
	hidden := partnerList(repman.Conf.Cloud18HiddenPartners)
	changed, hiddenChanged := false, false
	for _, d := range catalog {
		if slices.Contains(known, d) {
			continue
		}
		known = append(known, d)
		changed = true
		if !hide || baseline || hiddenImmutable || slices.Contains(hidden, d) {
			continue
		}
		hidden = append(hidden, d)
		hiddenChanged = true
		repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo,
			"Cloud18: new partner %s in the catalogue, hidden on this instance (cloud18-hide-new-partners)", d)
	}
	if !changed {
		return false
	}
	repman.Conf.Cloud18KnownPartners = strings.Join(known, ",")
	if hiddenChanged {
		repman.Conf.Cloud18HiddenPartners = strings.Join(hidden, ",")
	}
	return true
}

// reconcileHiddenPartners runs after each read of the catalogue and of the plan: on the partner
// plan it records the new partners (hiding them when cloud18-hide-new-partners is on) and saves
// through the config save path; then it applies the list. Off the partner plan nothing is
// recorded and nothing is hidden.
func (repman *ReplicationManager) reconcileHiddenPartners() {
	if repman.cloud18PartnerPlanActive() && repman.recordCatalogPartners(repman.Conf.Cloud18HideNewPartners) {
		repman.saveConfig()
	}
	repman.applyHiddenPartners()
}

// saveConfig persists the settings through the config save path (T25), when there is one.
func (repman *ReplicationManager) saveConfig() {
	if repman.ConfigManager != nil {
		repman.ConfigManager.SaveConfig(repman, false)
	}
}
