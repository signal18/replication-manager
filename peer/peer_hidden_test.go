package peer

import (
	"encoding/json"
	"strings"
	"testing"
)

// hiddenFixture: a catalogue of two partners, each with a cluster for sale and a cluster the
// user u@x.io holds; acme runs at one URL, beta at another.
func hiddenFixture(t *testing.T) *PeerManager {
	t.Helper()
	pm := NewPeerManager(60)
	pm.BatchUpdateClusters([]*PeerCluster{
		{ClusterName: "acme-sale", ApiPublicUrl: "https://acme.example", Cloud18Domain: "acme", Cloud18Shared: true, ApiCredentialsAclAllow: "seller@acme:pw:all"},
		{ClusterName: "acme-mine", ApiPublicUrl: "https://acme.example", Cloud18Domain: "acme", ApiCredentialsAclAllow: "u@x.io:pw:all"},
		{ClusterName: "beta-sale", ApiPublicUrl: "https://beta.example", Cloud18Domain: "Beta", Cloud18Shared: true, ApiCredentialsAclAllow: "seller@beta:pw:all"},
		{ClusterName: "beta-mine", ApiPublicUrl: "https://beta.example", Cloud18Domain: "Beta", ApiCredentialsAclAllow: "u@x.io:pw:all"},
	}, true)
	return pm
}

// names lists every cluster a consumer sees: the for-sale list, the marketplace, the user's
// peer view; and whether each cluster is found by name.
func visibleNames(t *testing.T, pm *PeerManager) map[string]bool {
	t.Helper()
	seen := map[string]bool{}
	raw, err := pm.GetSaleClustersJSON()
	if err != nil {
		t.Fatal(err)
	}
	var sale []*PeerCluster
	if err := json.Unmarshal(raw, &sale); err != nil {
		t.Fatal(err)
	}
	for _, pc := range sale {
		seen["sale:"+pc.ClusterName] = true
	}
	for _, pc := range pm.GetMarketplaceClusters() {
		seen["market:"+pc.ClusterName] = true
	}
	for _, pc := range pm.GetUserClusters("u@x.io", nil) {
		seen["user:"+pc.ClusterName] = true
	}
	for _, n := range []string{"acme-sale", "acme-mine", "beta-sale", "beta-mine"} {
		url := "https://acme.example"
		if n[0] == 'b' {
			url = "https://beta.example"
		}
		if _, ok := pm.GetCluster(GetHashID(url, n)); ok {
			seen["get:"+n] = true
		}
	}
	for u := range pm.relevantPeerURLs("u@x.io", nil) {
		seen["poll:"+u] = true
	}
	return seen
}

func TestHiddenPartnersEmptyListUnchanged(t *testing.T) {
	pm := hiddenFixture(t)
	before := visibleNames(t, pm)
	pm.SetHiddenPartners(nil)
	after := visibleNames(t, pm)
	if len(before) != 12 || len(after) != len(before) {
		t.Fatalf("an empty list must show everything: before %v after %v", before, after)
	}
	for k := range before {
		if !after[k] {
			t.Fatalf("%s lost with an empty list", k)
		}
	}
}

func TestHiddenPartnerGoneFromEveryPath(t *testing.T) {
	pm := hiddenFixture(t)
	pm.SetHiddenPartners([]string{" BETA "}) // compared normalized: the catalogue says "Beta"
	seen := visibleNames(t, pm)
	for k := range seen {
		if strings.Contains(k, "beta") {
			t.Fatalf("hidden partner still visible: %s (all %v)", k, seen)
		}
	}
	for _, k := range []string{"sale:acme-sale", "market:acme-sale", "user:acme-mine", "get:acme-mine", "get:acme-sale", "poll:https://acme.example"} {
		if !seen[k] {
			t.Fatalf("other partner must stay visible: %s missing (all %v)", k, seen)
		}
	}
	if !pm.IsHiddenURL("https://beta.example/") || pm.IsHiddenURL("https://acme.example") || pm.IsHiddenURL("https://unknown.example") {
		t.Fatal("IsHiddenURL: beta hidden, acme and an unknown URL not")
	}
	// the catalogue is kept whole: the choices still list the hidden partner, and showing it
	// again needs no reload
	if got := pm.CatalogPartners(); len(got) != 2 || got[0] != "acme" || got[1] != "beta" {
		t.Fatalf("CatalogPartners = %v", got)
	}
	pm.SetHiddenPartners(nil)
	if !visibleNames(t, pm)["sale:beta-sale"] {
		t.Fatal("unhidden partner must come back at once")
	}
}

func TestHiddenPartnerUnknownIgnored(t *testing.T) {
	pm := hiddenFixture(t)
	pm.SetHiddenPartners([]string{"nobody", ""})
	if got := visibleNames(t, pm); len(got) != 12 {
		t.Fatalf("an unknown identifier hides nothing: %v", got)
	}
	if got := pm.HiddenPartners(); len(got) != 1 || got[0] != "nobody" {
		t.Fatalf("HiddenPartners = %v", got)
	}
}

// A cluster without a Cloud18 domain is never hidden nor offered as a choice.
func TestHiddenPartnerEmptyDomain(t *testing.T) {
	pm := hiddenFixture(t)
	pm.BatchUpdateClusters([]*PeerCluster{{ClusterName: "nodomain", ApiPublicUrl: "https://x.example", Cloud18Shared: true, ApiCredentialsAclAllow: "s@x:pw:all"}}, false)
	pm.SetHiddenPartners([]string{"", " ", "acme", "beta"})
	if got := pm.CatalogPartners(); len(got) != 2 {
		t.Fatalf("no empty choice: %v", got)
	}
	found := false
	for _, pc := range pm.GetMarketplaceClusters() {
		found = found || pc.ClusterName == "nodomain"
	}
	if !found || pm.IsHiddenURL("https://x.example") {
		t.Fatal("a cluster without a domain stays visible")
	}
}
