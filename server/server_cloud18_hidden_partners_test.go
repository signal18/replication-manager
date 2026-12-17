// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package server

import (
	"errors"
	"testing"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/peer"
)

// hiddenPartnersRepman: an instance of partner "me" (plan requested and answered as given) and a
// catalogue with a cluster for sale of each partner named.
func hiddenPartnersRepman(t *testing.T, planActive, state string, conf *config.Config, partners ...string) *ReplicationManager {
	t.Helper()
	if conf == nil {
		conf = &config.Config{}
	}
	conf.Cloud18, conf.Cloud18Domain, conf.Cloud18SubscriptionPlan = true, "me", "partner"
	rm := &ReplicationManager{Conf: conf, PeerManager: peer.NewPeerManager(60)}
	rm.cloud18Pull.planActive, rm.cloud18Pull.state = planActive, state
	setCatalog(rm, partners...)
	return rm
}

func setCatalog(rm *ReplicationManager, partners ...string) {
	var list []*peer.PeerCluster
	for _, p := range append([]string{"me"}, partners...) {
		list = append(list, &peer.PeerCluster{ClusterName: p + "-sale", ApiPublicUrl: "https://" + p + ".example",
			Cloud18Domain: p, Cloud18Shared: true, ApiCredentialsAclAllow: "seller@" + p + ":pw:all"})
	}
	rm.PeerManager.BatchUpdateClusters(list, true)
}

// forSale: the cluster names the for-sale path (REST and MCP) returns.
func forSale(t *testing.T, rm *ReplicationManager) map[string]bool {
	t.Helper()
	list, err := rm.Cloud18ClustersForSale()
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]bool{}
	for _, pc := range list {
		out[pc.ClusterName] = true
	}
	return out
}

func TestHiddenPartnersPartnerPlanOnly(t *testing.T) {
	// on the partner plan, active: the list applies, the own domain is never hidden
	rm := hiddenPartnersRepman(t, "partner", "active", &config.Config{Cloud18HiddenPartners: "beta, ME"}, "acme", "beta")
	rm.reconcileHiddenPartners()
	if got := forSale(t, rm); !got["acme-sale"] || got["beta-sale"] || !got["me-sale"] {
		t.Fatalf("partner plan: beta hidden, acme and me shown: %v", got)
	}
	if infra, _ := rm.Cloud18Infrastructures(); len(infra) != 2 {
		t.Fatalf("infrastructures without beta: %v", infra)
	}
	if got := rm.CatalogPartners(); len(got) != 2 || got[0] != "acme" || got[1] != "beta" {
		t.Fatalf("choices: the other partners, own domain left out: %v", got)
	}

	// the plan moves away from partner: everything shown, the saved list kept
	for _, st := range [][2]string{{"support", "active"}, {"partner", "pending"}, {"", ""}} {
		rm.cloud18Pull.planActive, rm.cloud18Pull.state = st[0], st[1]
		rm.reconcileHiddenPartners()
		if got := forSale(t, rm); !got["beta-sale"] {
			t.Fatalf("plan %v: the filter must not apply: %v", st, got)
		}
		if rm.Conf.Cloud18HiddenPartners != "beta, ME" {
			t.Fatalf("plan %v: the saved list must be kept, got %q", st, rm.Conf.Cloud18HiddenPartners)
		}
		for _, name := range []string{"cloud18-hidden-partners", "cloud18-hide-new-partners"} {
			if err := rm.setServerSetting("admin", "/api/clusters/settings/actions/set/"+name, name, "beta"); !errors.Is(err, errHiddenPartnersNeedPartnerPlan) {
				t.Fatalf("plan %v: set %s must be refused, got %v", st, name, err)
			}
			if err := rm.switchServerSetting("admin", "/api/clusters/settings/actions/switch/"+name, name, ""); !errors.Is(err, errHiddenPartnersNeedPartnerPlan) {
				t.Fatalf("plan %v: switch %s must be refused, got %v", st, name, err)
			}
		}
	}

	// back to the partner plan: the saved list applies again
	rm.cloud18Pull.planActive, rm.cloud18Pull.state = "partner", "active"
	rm.reconcileHiddenPartners()
	if got := forSale(t, rm); got["beta-sale"] {
		t.Fatalf("partner plan again: beta hidden: %v", got)
	}
}

func TestHideNewPartners(t *testing.T) {
	conf := &config.Config{Cloud18HideNewPartners: true}
	rm := hiddenPartnersRepman(t, "partner", "active", conf, "acme")

	// first read: the baseline, nothing hidden
	rm.reconcileHiddenPartners()
	if conf.Cloud18KnownPartners != "acme" || conf.Cloud18HiddenPartners != "" {
		t.Fatalf("baseline: known %q hidden %q", conf.Cloud18KnownPartners, conf.Cloud18HiddenPartners)
	}

	// a new partner appears: hidden at once
	setCatalog(rm, "acme", "newco")
	rm.reconcileHiddenPartners()
	if conf.Cloud18HiddenPartners != "newco" || conf.Cloud18KnownPartners != "acme,newco" {
		t.Fatalf("new partner: known %q hidden %q", conf.Cloud18KnownPartners, conf.Cloud18HiddenPartners)
	}
	if got := forSale(t, rm); got["newco-sale"] || !got["acme-sale"] {
		t.Fatalf("new partner hidden: %v", got)
	}

	// the admin unticks it; after a restart (a new instance on the saved values) it stays shown
	conf.Cloud18HiddenPartners = ""
	saved := config.Config{Cloud18HideNewPartners: conf.Cloud18HideNewPartners,
		Cloud18HiddenPartners: conf.Cloud18HiddenPartners, Cloud18KnownPartners: conf.Cloud18KnownPartners}
	rm2 := hiddenPartnersRepman(t, "partner", "active", &saved, "acme", "newco")
	rm2.reconcileHiddenPartners()
	if saved.Cloud18HiddenPartners != "" {
		t.Fatalf("restart: an unhidden partner must not be hidden again: %q", saved.Cloud18HiddenPartners)
	}
	if got := forSale(t, rm2); !got["newco-sale"] {
		t.Fatalf("restart: newco shown: %v", got)
	}

	// turned off: a partner that appears is recorded, never hidden
	saved.Cloud18HideNewPartners = false
	setCatalog(rm2, "acme", "newco", "later")
	rm2.reconcileHiddenPartners()
	if saved.Cloud18HiddenPartners != "" || saved.Cloud18KnownPartners != "acme,newco,later" {
		t.Fatalf("off: known %q hidden %q", saved.Cloud18KnownPartners, saved.Cloud18HiddenPartners)
	}

	// switched on afterwards: the partners present then are not hidden, only those after
	rm2.recordCatalogPartners(false) // what the switch does before turning on
	saved.Cloud18HideNewPartners = true
	setCatalog(rm2, "acme", "newco", "later", "last")
	rm2.reconcileHiddenPartners()
	if saved.Cloud18HiddenPartners != "last" {
		t.Fatalf("on again: only the partner after the switch is hidden: %q", saved.Cloud18HiddenPartners)
	}
}

func TestHideNewPartnersNotOffPartnerPlan(t *testing.T) {
	conf := &config.Config{Cloud18HideNewPartners: true, Cloud18KnownPartners: "acme"}
	rm := hiddenPartnersRepman(t, "support", "active", conf, "acme", "newco")
	rm.reconcileHiddenPartners()
	if conf.Cloud18HiddenPartners != "" || conf.Cloud18KnownPartners != "acme" {
		t.Fatalf("off the partner plan nothing is recorded nor hidden: known %q hidden %q", conf.Cloud18KnownPartners, conf.Cloud18HiddenPartners)
	}
	if got := forSale(t, rm); !got["newco-sale"] {
		t.Fatalf("every partner shown: %v", got)
	}
}

// A hidden list set in the configuration file (immutable) is the operator's: a new partner is
// recorded, never added to it.
func TestHideNewPartnersImmutableListNotExtended(t *testing.T) {
	conf := &config.Config{Cloud18HideNewPartners: true, Cloud18KnownPartners: "acme", Cloud18HiddenPartners: "acme"}
	conf.SetImmuableFlag("cloud18-hidden-partners", "acme")
	rm := hiddenPartnersRepman(t, "partner", "active", conf, "acme", "newco")
	rm.reconcileHiddenPartners()
	if conf.Cloud18HiddenPartners != "acme" || conf.Cloud18KnownPartners != "acme,newco" {
		t.Fatalf("immutable list: known %q hidden %q", conf.Cloud18KnownPartners, conf.Cloud18HiddenPartners)
	}
	if got := forSale(t, rm); got["acme-sale"] || !got["newco-sale"] {
		t.Fatalf("the immutable list applies as set: %v", got)
	}
}

// The API path: switched on, the partners present are recorded first, then only later ones
// are hidden; the list set through it is normalized and applied at once.
func TestHiddenPartnersSettingPath(t *testing.T) {
	conf := &config.Config{}
	rm := hiddenPartnersRepman(t, "partner", "active", conf, "acme", "beta")
	rm.setHiddenPartnersSetting("cloud18-hide-new-partners", "", true)
	if !conf.Cloud18HideNewPartners || conf.Cloud18KnownPartners != "acme,beta" || conf.Cloud18HiddenPartners != "" {
		t.Fatalf("switch on: known %q hidden %q", conf.Cloud18KnownPartners, conf.Cloud18HiddenPartners)
	}
	rm.setHiddenPartnersSetting("cloud18-hidden-partners", " Beta ,beta,", false)
	if conf.Cloud18HiddenPartners != "beta" {
		t.Fatalf("normalized list: %q", conf.Cloud18HiddenPartners)
	}
	if got := forSale(t, rm); got["beta-sale"] || !got["acme-sale"] {
		t.Fatalf("applied at once: %v", got)
	}
}
