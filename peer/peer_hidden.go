package peer

import (
	"slices"
	"strings"
)

// Hidden partners (cloud18-hidden-partners): a partner instance may hide the offers of chosen
// other partners on its own instance only. A partner is named by its Cloud18 domain, the
// cloud18-domain each catalogue cluster carries (PeerCluster.Cloud18Domain), the identifier the
// quote already shows as "partner".
// The filter lives here, in the getters every consumer reads the catalogue through (the peer
// view, the for-sale list, the marketplace infrastructures and quotes, the MCP tools, a cluster
// looked up by name): one place, never a copy per consumer. The catalogue itself is kept
// whole, so changing the list or the plan takes effect at once, without a reload.

// NormalizePartnerDomain is the form a partner identifier is compared in: trimmed, lower case
// (the back office writes the domains in lower case).
func NormalizePartnerDomain(domain string) string {
	return strings.ToLower(strings.TrimSpace(domain))
}

// SetHiddenPartners replaces the partners whose clusters this instance does not show. An empty
// list shows every partner. An identifier no catalogue cluster carries hides nothing.
func (pm *PeerManager) SetHiddenPartners(domains []string) {
	hidden := make(map[string]struct{}, len(domains))
	for _, d := range domains {
		if d = NormalizePartnerDomain(d); d != "" {
			hidden[d] = struct{}{}
		}
	}
	pm.mu.Lock()
	pm.hiddenPartners = hidden
	pm.mu.Unlock()
}

// HiddenPartners returns the partners hidden on this instance, sorted.
func (pm *PeerManager) HiddenPartners() []string {
	pm.mu.RLock()
	defer pm.mu.RUnlock()
	out := make([]string, 0, len(pm.hiddenPartners))
	for d := range pm.hiddenPartners {
		out = append(out, d)
	}
	slices.Sort(out)
	return out
}

// isHidden (lock held): the cluster belongs to a hidden partner.
func (pm *PeerManager) isHidden(pc *PeerCluster) bool {
	if pc == nil || len(pm.hiddenPartners) == 0 {
		return false
	}
	_, hidden := pm.hiddenPartners[NormalizePartnerDomain(pc.Cloud18Domain)]
	return hidden
}

// IsHiddenURL tells whether the infrastructure at url only runs clusters of hidden partners:
// it is then not a choice on this instance (no quote, no creation, no login to it).
func (pm *PeerManager) IsHiddenURL(url string) bool {
	pm.mu.RLock()
	defer pm.mu.RUnlock()
	if len(pm.hiddenPartners) == 0 {
		return false
	}
	url = strings.TrimRight(url, "/")
	seen := false
	for _, pc := range pm.PeerClusters {
		if pc == nil || strings.TrimRight(pc.ApiPublicUrl, "/") != url {
			continue
		}
		if !pm.isHidden(pc) {
			return false
		}
		seen = true
	}
	return seen
}

// CatalogPartners lists the partners the catalogue holds clusters of (their Cloud18 domains,
// normalized, sorted), hidden ones included: the choices of the hidden partners list.
func (pm *PeerManager) CatalogPartners() []string {
	pm.mu.RLock()
	defer pm.mu.RUnlock()
	set := map[string]struct{}{}
	for _, pc := range pm.PeerClusters {
		if pc == nil {
			continue
		}
		if d := NormalizePartnerDomain(pc.Cloud18Domain); d != "" {
			set[d] = struct{}{}
		}
	}
	out := make([]string, 0, len(set))
	for d := range set {
		out = append(out, d)
	}
	slices.Sort(out)
	return out
}
