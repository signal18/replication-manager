package peer

import (
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/signal18/replication-manager/utils/misc"
)

// PeerCluster is one cluster entry of peer.json. Decoding goes through
// UnmarshalJSON (peer_decode.go), which reads the resource sizes with the config's
// own unit parser ("4G" or a bare number): the ",string" tags below only describe
// how they are written. Keep that decoder when touching these fields (#1948).
type PeerCluster struct {
	ClusterName                            string    `json:"cluster-name"`
	ApiPublicUrl                           string    `json:"api-public-url"`
	ApiCredentialsAclAllow                 string    `json:"api-credentials-acl-allow"`
	ApiCredentialsAclAllowExternal         string    `json:"api-credentials-acl-allow-external"`
	ProvDbMemory                           int       `json:"prov-db-memory,string"`
	ProvDbCpuCores                         int       `json:"prov-db-cpu-cores,string"`
	ProvDbDiskIops                         int64     `json:"prov-db-disk-iops,string"`
	ProvDbDiskSize                         int64     `json:"prov-db-disk-size,string"`
	ProvServicePlan                        string    `json:"prov-service-plan"`
	ProvOrchestrator                       string    `json:"prov-orchestrator"`
	Cloud18Domain                          string    `json:"cloud18-domain"`
	Cloud18PlatformDescription             string    `json:"cloud18-platform-description"`
	Cloud18Shared                          bool      `json:"cloud18-shared,string"`
	Cloud18Peer                            bool      `json:"cloud18-peer,string"`
	Cloud18SubDomain                       string    `json:"cloud18-sub-domain"`
	Cloud18SubDomainZone                   string    `json:"cloud18-sub-domain-zone"`
	Cloud18MonthlyInfraCost                float64   `json:"cloud18-monthly-infra-cost,string"`
	Cloud18MonthlyLicenseCost              float64   `json:"cloud18-monthly-license-cost,string"`
	Cloud18MonthlySysopsCost               float64   `json:"cloud18-monthly-sysops-cost,string"`
	Cloud18MonthlyDbopsCost                float64   `json:"cloud18-monthly-dbops-cost,string"`
	Cloud18CostCurrency                    string    `json:"cloud18-cost-currency"`
	Cloud18InfraCPUFreq                    string    `json:"cloud18-infra-cpu-freq"`
	Cloud18InfraCPUModel                   string    `json:"cloud18-infra-cpu-model"`
	Cloud18InfraGeoLocalizations           string    `json:"cloud18-infra-geo-localizations"`
	Cloud18InfraPublicBandwidth            float64   `json:"cloud18-infra-public-bandwidth,string"`
	Cloud18InfraDataCenters                string    `json:"cloud18-infra-data-centers"`
	Cloud18OpenDbops                       bool      `json:"cloud18-open-dbops,string"`
	Cloud18SubscribedDbops                 bool      `json:"cloud18-subscribed-dbops,string"`
	Cloud18OpenSysops                      bool      `json:"cloud18-open-sysops,string"`
	Cloud18DatabaseReadWriteSplitSrvRecord string    `json:"cloud18-database-read-write-split-srv-record"`
	Cloud18DatabaseReadSrvRecord           string    `json:"cloud18-database-read-srv-record"`
	Cloud18DatabaseReadWriteSrvRecord      string    `json:"cloud18-database-read-write-srv-record"`
	Cloud18SlaResponseTime                 float64   `json:"cloud18-sla-response-time,string"`
	Cloud18SlaRepairTime                   float64   `json:"cloud18-sla-repair-time,string"`
	Cloud18SlaProvisionTime                float64   `json:"cloud18-sla-provision-time,string"`
	Cloud18PromotionPct                    float64   `json:"cloud18-promotion-pct,string"`
	Cloud18ExtDbOps                        string    `json:"cloud18-external-dbops"`
	Cloud18ExtSysOps                       string    `json:"cloud18-external-sysops"`
	Cloud18InfraCertifications             string    `json:"cloud18-infra-certifications"`
	RepmgrVersion                          string    `json:"repmgrVersion"`
	IsDown                                 bool      `json:"isDown"`
	IsMasterDown                           bool      `json:"isMasterDown"`
	IsFailable                             bool      `json:"isFailable"`
	IsProvisioned                          bool      `json:"isProvisioned"`
	LastUpdate                             time.Time `json:"lastUpdate"`
	// Live monitoring fields — populated by the direct /api/clusters fetch from the
	// peer (auto-connect to fleet), NOT present in the BO peer.json catalog. They stay
	// empty until a successful direct connection enriches the row, and are preserved
	// across peer.json BatchUpdateClusters (which would otherwise reset them).
	Topology            string    `json:"topology"`
	DBServers           int       `json:"dbServers"`
	ProxyServers        int       `json:"proxyServers"`
	Uptime              string    `json:"uptime"`
	ActivePassiveStatus string    `json:"activePassiveStatus"`
	MonitoringPause     bool      `json:"monitoringPause"`
	DirectUpdate        time.Time `json:"directUpdate"` // last successful direct /api/clusters enrichment
}

type PeerHealth struct {
	IsDown        bool      `json:"isDown"`
	IsMasterDown  bool      `json:"isMasterDown"`
	IsFailable    bool      `json:"isFailable"`
	IsProvisioned bool      `json:"isProvisioned"`
	LastUpdate    time.Time `json:"lastUpdate"`
}

type PeerNodeStatus struct {
	Error      string
	LastUpdate time.Time
	// ConnectionError is why the poll holds no authenticated session to the peer although
	// its health answers (login refused, /api/clusters refused): the row then stays on the
	// peer.json catalog. Empty once the live fetch works. A tracked state, shown in the
	// peer view, instead of the error the poll used to drop.
	ConnectionError string
}

// maxConnectionErrorLen bounds the reason kept per peer (F4): a peer's error body is quoted.
const maxConnectionErrorLen = 300

// PeerManager manages peer clusters.
type PeerManager struct {
	mu                sync.RWMutex
	PeerUser          string
	PeerPassword      string
	PeerBearer        func() (string, bool) `json:"-"` // the instance's Cloud18 realm token and whether its password may go (#2327)
	ApiURL            string
	PeerURL           map[string]*PeerNodeStatus
	PeerClusters      map[string]*PeerCluster
	PeerForSale       map[string]*PeerCluster
	PeerUserClusters  map[string]map[string]*PeerCluster
	UserClusterAccess map[string]map[string]struct{} // Optimized mapping for user access to clusters
	Clients           map[string]*PeerClient
	Interval          int
	MissingSince      time.Time
	HealthMode        string // "peering" (HTTP poll) or "pulling" (BO via peer.json)
	// hiddenPartners: the partners (Cloud18 domains) whose clusters the getters leave out on this
	// instance (cloud18-hidden-partners, peer_hidden.go); empty shows every partner.
	hiddenPartners map[string]struct{}
}

// NewPeerManager initializes a new PeerManager.
func NewPeerManager(interval int) *PeerManager {
	return &PeerManager{
		PeerClusters:      make(map[string]*PeerCluster),
		PeerForSale:       make(map[string]*PeerCluster),
		PeerUserClusters:  make(map[string]map[string]*PeerCluster),
		UserClusterAccess: make(map[string]map[string]struct{}),
		PeerURL:           make(map[string]*PeerNodeStatus),
		Clients:           make(map[string]*PeerClient),
		Interval:          interval,
	}
}

func (pm *PeerManager) SetInterval(interval int) {
	pm.Interval = interval
}

// SetPeerUser sets the username for peer communication.
func (pm *PeerManager) SetPeerCredentials(username, password string) {
	pm.mu.Lock()
	pm.PeerUser = username
	pm.PeerPassword = password
	pm.mu.Unlock()
}

// SetPeerBearer sets where the poll gets the instance's Cloud18 realm token (#2327) and whether the
// password may still go: sent to a peer before the password, which goes only to a peer on an older
// release, and never when the realm refused the account.
func (pm *PeerManager) SetPeerBearer(bearer func() (string, bool)) {
	pm.mu.Lock()
	pm.PeerBearer = bearer
	pm.mu.Unlock()
}

// loginPeer logs the poll in on a peer as the instance (#2327): its realm token first, its password
// only when the realm did not refuse the account. user, password and bearer are read under the
// lock by the caller (a reload may set them while polls run).
func loginPeer(pclient *PeerClient, user, password string, bearer func() (string, bool)) error {
	token, sendPassword := "", true
	if bearer != nil {
		token, sendPassword = bearer()
	}
	if !sendPassword {
		password = ""
	}
	return pclient.PeerLoginWithBearer(token, user, password)
}

func (pm *PeerManager) SetApiPublicURL(apiURL string) {
	pm.ApiURL = apiURL
}

// SetHealthMode safely updates HealthMode. It can be changed at runtime from HTTP
// handlers (registration, global settings) while BatchUpdateClusters reads it under
// pm.mu, so the write must take the same lock to avoid a data race.
func (pm *PeerManager) SetHealthMode(mode string) {
	pm.mu.Lock()
	pm.HealthMode = mode
	pm.mu.Unlock()
}

func (pm *PeerManager) NewClient(baseURL string) *PeerClient {
	pclient := NewPeerClient(baseURL, 10*time.Second)
	pm.Clients[baseURL] = pclient
	return pclient
}

// HasPeerURL checks if an origin exists in the PeerURL map.
func (pm *PeerManager) HasPeerURL(origin string) bool {
	pm.mu.RLock()
	defer pm.mu.RUnlock()

	_, exists := pm.PeerURL[origin]
	return exists
}

// BatchUpdateClusters updates multiple clusters at once.
func (pm *PeerManager) BatchUpdateClusters(clusterUpdates []*PeerCluster, removeOld bool) {
	pm.mu.Lock()
	defer pm.mu.Unlock()

	updatedNames := make(map[string]bool)

	for _, pc := range clusterUpdates {
		hashID := GetPeerHashID(pc)

		// stored is the canonical object kept in PeerClusters — the one the live
		// /api/clusters poll (GetClusterDetails) enriches. We wire the user/for-sale maps
		// to THIS object below (not the transient catalog pc), so the post-reload poll's
		// live data prevails in the peer/for-sale views; catalog data remains only when
		// the live fetch can't reach the peer. Before this, ReloadUsers(pc) pointed the
		// views at a sibling object the poll never wrote to, so live info never showed.
		var stored *PeerCluster
		if cl, exists := pm.PeerClusters[hashID]; exists {
			// Preserve the direct-connection enrichment (auto-connect to fleet) — these
			// fields are never in the peer.json catalog, so a catalog refresh must not
			// wipe what the live /api/clusters fetch set. The poll refreshes them.
			pc.Topology = cl.Topology
			pc.DBServers = cl.DBServers
			pc.ProxyServers = cl.ProxyServers
			pc.Uptime = cl.Uptime
			pc.ActivePassiveStatus = cl.ActivePassiveStatus
			pc.MonitoringPause = cl.MonitoringPause
			pc.DirectUpdate = cl.DirectUpdate

			if !cl.DirectUpdate.IsZero() {
				// A live connection is authoritative over the catalog: keep its health.
				pc.IsDown = cl.IsDown
				pc.IsMasterDown = cl.IsMasterDown
				pc.IsFailable = cl.IsFailable
				pc.IsProvisioned = cl.IsProvisioned
				pc.LastUpdate = cl.LastUpdate
			} else if pm.HealthMode == "pulling" && pc.RepmgrVersion != "" {
				// Pulling mode with known version: use health from peer.json (BO).
				pc.LastUpdate = time.Now()
			} else {
				// Peering mode or unknown version: preserve health from HTTP polling.
				pc.IsDown = cl.IsDown
				pc.IsMasterDown = cl.IsMasterDown
				pc.IsFailable = cl.IsFailable
				pc.IsProvisioned = cl.IsProvisioned
				pc.LastUpdate = cl.LastUpdate
			}
			*cl = *pc
			stored = cl
		} else {
			if pm.HealthMode == "pulling" && pc.RepmgrVersion != "" {
				pc.LastUpdate = time.Now()
			}
			pm.PeerClusters[hashID] = pc
			stored = pc
		}

		pm.ReloadUsers(stored)
		updatedNames[hashID] = true

		if _, exists := pm.PeerURL[pc.ApiPublicUrl]; !exists {
			pm.PeerURL[pc.ApiPublicUrl] = new(PeerNodeStatus)
		}
	}

	if removeOld {
		for hashID := range pm.PeerClusters {
			if !updatedNames[hashID] {
				pm.removeCluster(hashID)
			}
		}
	}

	// NOTE: health polling is intentionally NOT started here. This runs inside
	// the peer package with no session-user context, so it can only poll the
	// flat, unscoped PeerURL list — which includes for-sale clusters this
	// instance has no relationship to (O(N^2) fan-out, dark-peer connection
	// leak). The caller (server_git.go, after this returns) invokes the
	// server-driven, session-scoped dispatchPeerHealthPoll instead, so live
	// polling is always restricted to PeerUserClusters for connected users.
	// See doc/implementation/peer/MARKETPLACE.md §6.
}

// removeCluster (internal function, assumes lock is held).
func (pm *PeerManager) removeCluster(hashID string) {
	delete(pm.PeerClusters, hashID)
	delete(pm.PeerForSale, hashID)
	pm.removeClusterFromUsers(hashID)
}

// DropAllClusters removes all clusters from the PeerManager.
func (pm *PeerManager) DropAllClusters() {
	pm.mu.Lock()
	defer pm.mu.Unlock()

	if pm.MissingSince.IsZero() {
		// Mark the time when the file is missing.
		pm.MissingSince = time.Now()
		return
	}

	// If the missing time is more than a minute, clear the maps.
	if time.Since(pm.MissingSince) < time.Minute {
		return
	}

	// Clear all maps associated with clusters.
	pm.PeerClusters = make(map[string]*PeerCluster)
	pm.PeerForSale = make(map[string]*PeerCluster)
	pm.PeerUserClusters = make(map[string]map[string]*PeerCluster)
	pm.UserClusterAccess = make(map[string]map[string]struct{})
	pm.MissingSince = time.Time{}
}

// GetCluster retrieves a pc.
func (pm *PeerManager) GetCluster(hashID string) (*PeerCluster, bool) {
	pm.mu.RLock()
	defer pm.mu.RUnlock()
	cluster, exists := pm.PeerClusters[hashID]
	if exists && pm.isHidden(cluster) {
		return nil, false // a hidden partner's cluster is not known on this instance
	}
	return cluster, exists
}

// isOwnCluster reports whether a peer cluster is one THIS instance manages locally —
// its name is in localNames, the live local cluster list. Such clusters already appear
// in the LOCAL cluster view, so they are excluded from the peer / for-sale views to
// avoid showing them twice. Keying on the local cluster NAME (not api-public-url) is
// deliberate: a DR standby shares its primary's api-public-url but runs a different
// (often empty) local cluster set, so a url match would wrongly hide the primary's
// clusters from the DR. An empty/nil localNames set excludes nothing.
func isOwnCluster(pc *PeerCluster, localNames map[string]bool) bool {
	return pc != nil && localNames[pc.ClusterName]
}

// GetUserClusters retrieves all clusters a user has access to, excluding clusters
// this instance manages locally (localNames) — they are already in the local list —
// and the clusters of the partners hidden on this instance (peer_hidden.go).
func (pm *PeerManager) GetUserClusters(username string, localNames map[string]bool) []*PeerCluster {
	pm.mu.RLock()
	defer pm.mu.RUnlock()

	clusters := []*PeerCluster{}
	if pcs, ok := pm.PeerUserClusters[username]; ok {
		for _, pc := range pcs {
			if isOwnCluster(pc, localNames) || pm.isHidden(pc) {
				continue
			}
			clusters = append(clusters, pc)
		}
	}

	slices.SortStableFunc(clusters, SortPeerFunc)
	return clusters
}

func (pm *PeerManager) GetPeerNodeStatus() map[string]*PeerNodeStatus {
	pm.mu.RLock()
	defer pm.mu.RUnlock()
	return pm.PeerURL
}

// GetPeerNodesJSON returns the peer node statuses as JSON. It marshals a value-copy
// snapshot taken under the lock — never the live *PeerNodeStatus pointers — because
// pollPeerHealth mutates Error/LastUpdate concurrently off the status-API path.
func (pm *PeerManager) GetPeerNodesJSON() ([]byte, error) {
	pm.mu.RLock()
	snapshot := make(map[string]PeerNodeStatus, len(pm.PeerURL))
	for url, ns := range pm.PeerURL {
		if ns != nil {
			snapshot[url] = *ns
		}
	}
	pm.mu.RUnlock()
	return json.MarshalIndent(snapshot, "", "\t")
}

// GetUserClustersJSON returns a JSON string of all clusters assigned to a user,
// excluding this instance's own local clusters (localNames).
func (pm *PeerManager) GetUserClustersJSON(username string, localNames map[string]bool) ([]byte, error) {
	clusters := pm.GetUserClusters(username, localNames)
	return json.MarshalIndent(clusters, "", "\t")
}

// GetSaleClustersJSON returns a JSON string of all clusters available for sale. Unlike
// the peer view, the for-sale marketplace is NOT filtered by local ownership — a seller
// browses the full catalog, including any of their own offers.
func (pm *PeerManager) GetSaleClustersJSON() ([]byte, error) {
	pm.mu.RLock()
	defer pm.mu.RUnlock()

	clusters := make([]*PeerCluster, 0, len(pm.PeerForSale))
	for _, pc := range pm.PeerForSale {
		if pm.isHidden(pc) {
			continue
		}
		clusters = append(clusters, pc)
	}

	slices.SortStableFunc(clusters, SortPeerFunc)

	return json.MarshalIndent(clusters, "", "\t")
}

// GetMarketplaceClusters returns a copy of every catalog cluster its owner put on the
// marketplace (cloud18-shared), whatever its sale workflow: a cluster with a pending
// request or a sponsor leaves PeerForSale, but its infrastructure stays a marketplace
// infrastructure. Built from it, the list of infrastructures no longer loses a partner
// whose only cluster for sale got a request (#2386).
func (pm *PeerManager) GetMarketplaceClusters() []PeerCluster {
	pm.mu.RLock()
	defer pm.mu.RUnlock()
	out := make([]PeerCluster, 0, len(pm.PeerClusters))
	for _, pc := range pm.PeerClusters {
		if pc != nil && pc.Cloud18Shared && !pm.isHidden(pc) {
			out = append(out, *pc)
		}
	}
	return out
}

// HealthError is why the health poll of a peer failed ("" when it answers, or when its
// last poll is older than within or never ran): a peer this instance already knows not to
// answer is not asked again by a tool that asks every infrastructure (#2386). A failure
// older than within is not trusted: the poll may no longer cover that peer.
func (pm *PeerManager) HealthError(url string, within time.Duration) string {
	pm.mu.RLock()
	defer pm.mu.RUnlock()
	ns, ok := pm.PeerURL[url]
	if !ok || ns == nil || ns.Error == "" || ns.LastUpdate.IsZero() || time.Since(ns.LastUpdate) > within {
		return ""
	}
	return ns.Error
}

// removeClusterFromUsers removes a cluster from user mapping.
func (pm *PeerManager) removeClusterFromUsers(hashID string) {
	for _, clusters := range pm.PeerUserClusters {
		delete(clusters, hashID)
	}
}

func (pm *PeerManager) ReloadUsers(pc *PeerCluster) {
	hashID := GetPeerHashID(pc)
	userlist := make(map[string]struct{})
	var forSale bool = pc.Cloud18Shared
	for _, acl := range strings.Split(pc.ApiCredentialsAclAllow+","+pc.ApiCredentialsAclAllowExternal, ",") {
		uname, _, _, roles := misc.SplitAcls(acl)
		if _, ok := pm.UserClusterAccess[uname]; !ok {
			pm.UserClusterAccess[uname] = make(map[string]struct{})
		}
		if _, ok := pm.PeerUserClusters[uname]; !ok {
			pm.PeerUserClusters[uname] = make(map[string]*PeerCluster)
		}

		pm.UserClusterAccess[uname][hashID] = struct{}{}
		pm.PeerUserClusters[uname][hashID] = pc
		userlist[uname] = struct{}{}
		if forSale {
			isSponsor := strings.Contains(roles, "sponsor")
			if isSponsor {
				forSale = false
				continue
			}

			isPending := strings.Contains(roles, "pending")
			if isPending {
				forSale = false
				continue
			}
		}
	}

	for uname, _ := range pm.UserClusterAccess {
		if _, ok := userlist[uname]; !ok {
			delete(pm.UserClusterAccess[uname], hashID)
			delete(pm.PeerUserClusters[uname], hashID)
		}
	}

	if forSale {
		pm.PeerForSale[hashID] = pc
	} else {
		delete(pm.PeerForSale, hashID)
	}
}

func (pm *PeerManager) GetHealthStatus(pclient *PeerClient) error {
	hstatus, hbody, err := pclient.Get("/api/health")
	if err != nil {
		return err
	}

	update := time.Now()

	if hstatus != http.StatusOK {
		return fmt.Errorf("health check failed with status %d: %s", hstatus, string(hbody))
	} else {
		healths := make(map[string]PeerHealth)
		if err := json.Unmarshal(hbody, &healths); err != nil {
			return fmt.Errorf("failed to parse health status: %s", err)
		}

		// Lock the map mutation: this runs off-lock (called from pollPeerHealth
		// after the network I/O) and BatchUpdateClusters writes PeerClusters under
		// the same lock.
		pm.mu.Lock()
		for clustername, status := range healths {
			hashID := GetHashID(pclient.baseURL, clustername)
			if pc, exists := pm.PeerClusters[hashID]; exists {
				pc.IsDown = status.IsDown
				pc.IsMasterDown = status.IsMasterDown
				pc.IsFailable = status.IsFailable
				pc.IsProvisioned = status.IsProvisioned
				pc.LastUpdate = update
			}
		}
		pm.mu.Unlock()
	}

	return nil
}

// peerClusterDetail is a LEAN view of a peer's /api/clusters row — only the live
// monitoring fields we merge. The peer package can't import cluster (cluster imports
// peer), so we parse just these keys. /api/clusters is the backward-compatible contract
// present in every repman version; fields missing on an older peer simply stay zero.
type peerClusterDetail struct {
	Name         string   `json:"name"`
	Topology     string   `json:"topology"`
	IsDown       bool     `json:"isDown"`
	IsMasterDown bool     `json:"isMasterDown"`
	IsFailable   bool     `json:"isFailable"`
	IsProvision  bool     `json:"isProvision"`
	Uptime       string   `json:"uptime"`
	Status       string   `json:"activePassiveStatus"`
	DBServers    []string `json:"dbServers"`
	ProxyServers []string `json:"proxyServers"`
	Config       struct {
		MonitoringPause bool `json:"monitoringPause"`
	} `json:"config"`
}

// GetClusterDetails is the auto-connect-to-fleet enrichment: it pulls the peer's
// authenticated /api/clusters and merges the live monitoring fields into the matching
// local PeerCluster rows (by GetHashID(url, name)), so /api/clusters/peers serves
// enriched data and the Peer view lights up without a manual "Enter". Mirrors
// GetHealthStatus. Requires an authenticated session (unlike public /api/health) — the
// caller only invokes it when a token is present; a 401 (peer without the SSO auth fix)
// returns an error and the row stays on the peer.json catalog. Runs only inside the
// poll, which is gated on !Cloud18DisablePeers.
func (pm *PeerManager) GetClusterDetails(pclient *PeerClient) error {
	status, body, err := pclient.Get("/api/clusters")
	if status == http.StatusUnauthorized {
		// the session ended on the peer (its restart, the token's end): dropped, so the next
		// poll logs in again; kept, it was sent forever and the peer stayed disconnected
		pclient.ClearSession()
	}
	if err != nil {
		return err
	}
	if status != http.StatusOK {
		return fmt.Errorf("clusters fetch failed with status %d", status)
	}

	var details []peerClusterDetail
	if err := json.Unmarshal(body, &details); err != nil {
		return fmt.Errorf("failed to parse clusters: %s", err)
	}

	update := time.Now()
	pm.mu.Lock()
	for _, d := range details {
		hashID := GetHashID(pclient.baseURL, d.Name)
		if pc, exists := pm.PeerClusters[hashID]; exists {
			pc.Topology = d.Topology
			pc.Uptime = d.Uptime
			pc.ActivePassiveStatus = d.Status
			pc.DBServers = len(d.DBServers)
			pc.ProxyServers = len(d.ProxyServers)
			pc.MonitoringPause = d.Config.MonitoringPause
			// Direct connection overwrites the peer.json catalog health with live data.
			pc.IsDown = d.IsDown
			pc.IsMasterDown = d.IsMasterDown
			pc.IsFailable = d.IsFailable
			pc.IsProvisioned = d.IsProvision
			pc.DirectUpdate = update
			pc.LastUpdate = update
		}
	}
	pm.mu.Unlock()
	return nil
}

func (pm *PeerManager) UpdateHealthStatus(healths map[string]PeerHealth) {
	pm.mu.Lock()
	defer pm.mu.Unlock()

	update := time.Now()
	for clustername, status := range healths {
		hashID := GetHashID(pm.ApiURL, clustername)
		if pc, exists := pm.PeerClusters[hashID]; exists {
			pc.IsDown = status.IsDown
			pc.IsMasterDown = status.IsMasterDown
			pc.IsFailable = status.IsFailable
			pc.IsProvisioned = status.IsProvisioned
			pc.LastUpdate = update
		}
	}
}

// relevantPeerURLs returns the set of peer API URLs this instance may live-poll:
// the registering user's peers (own fleet — always) plus each active-session user's
// peers. These come only from PeerUserClusters (own fleet + delegated + sale
// workflows via ReloadUsers' pending/sponsor demotion), so a for-sale catalog
// cluster nobody here is related to — keyed under the seller's user, in PeerForSale —
// never appears. A fresh/browsing instance returns an empty set. Own ApiURL is
// excluded. See doc/implementation/peer/MARKETPLACE.md §6.
func (pm *PeerManager) relevantPeerURLs(registeredUser string, activeUsers []string) map[string]bool {
	pm.mu.RLock()
	defer pm.mu.RUnlock()

	urls := make(map[string]bool)
	addUserPeers := func(user string) {
		clusters, ok := pm.PeerUserClusters[user]
		if !ok {
			return
		}
		for _, pc := range clusters {
			// a hidden partner's cluster is not shown here, so it is not polled either
			if pc.ApiPublicUrl != "" && pc.ApiPublicUrl != pm.ApiURL && !pm.isHidden(pc) {
				urls[pc.ApiPublicUrl] = true
			}
		}
	}

	if registeredUser != "" {
		addUserPeers(registeredUser)
	}
	for _, user := range activeUsers {
		if user != registeredUser {
			addUserPeers(user)
		}
	}
	return urls
}

// GetHealthStatusForActiveUsers polls only the peer URLs that the registered
// user or active session users can access. The registeredUser (cloud18-gitlab-user)
// is always included — own fleet peers are always polled. Other users' peers
// are only polled when they have an active session (non-empty GitToken).
func (pm *PeerManager) GetHealthStatusForActiveUsers(registeredUser string, activeUsers []string) {
	for url := range pm.relevantPeerURLs(registeredUser, activeUsers) {
		pm.pollPeerHealth(url)
	}
}

// pollPeerHealth checks one peer's /api/health, but only if it has not been polled
// within Interval. It "claims" the peer atomically under the lock — FIRST IN WINS:
// the first dispatch to reach a peer advances LastUpdate and does the call, while
// any overlapping dispatch sees a fresh timestamp and skips it. So each peer is
// called at most once per Interval regardless of how many dispatches overlap, and a
// failed attempt is rate-limited exactly like a success (LastUpdate is advanced
// up-front, before the call). All shared-map access (PeerURL / Clients) happens
// under the lock; the network I/O runs AFTER the lock is released, so a slow peer
// never blocks other peers or the BatchUpdateClusters mutator, and there is no
// concurrent-map race. This makes whole-poll serialization (single-flight)
// unnecessary: different peers can still be polled in parallel — only the SAME peer
// is deduplicated. See doc/implementation/peer/MARKETPLACE.md §6.
func (pm *PeerManager) pollPeerHealth(url string) {
	pm.mu.Lock()
	nodestat, ok := pm.PeerURL[url]
	if !ok || url == pm.ApiURL || time.Since(nodestat.LastUpdate) <= time.Duration(pm.Interval)*time.Second {
		pm.mu.Unlock()
		return
	}
	if !misc.IsValidPublicURL(url) {
		nodestat.Error = "not a valid public URL"
		pm.mu.Unlock()
		return
	}
	nodestat.LastUpdate = time.Now() // claim: no other dispatch polls this peer this Interval
	pclient, ok := pm.Clients[url]
	if !ok {
		pclient = pm.NewClient(url)
	}
	user, password, bearer := pm.PeerUser, pm.PeerPassword, pm.PeerBearer
	pm.mu.Unlock()

	// Network I/O outside the lock. This goroutine owns the claim, but nodestat is
	// also read by GetPeerNodesJSON (status API), so its fields are written under the
	// lock via setNodeError, not raw.
	if err := pm.GetHealthStatus(pclient); err != nil {
		pm.setNodeError(nodestat, fmt.Sprintf("failed to get health status: %s", err))
		return
	}
	pm.setNodeError(nodestat, "")

	// Auto-connect to fleet: the authenticated part, best-effort (/api/health above is
	// public and needs no session). Its failure is the peer's ConnectionError.
	pm.setNodeConnectionError(nodestat, pm.connectPeer(pclient, user, password, bearer))
}

// connectPeer holds an authenticated session to the peer and pulls its /api/clusters into the
// rows (GetClusterDetails), the outbound live-connect; it runs only inside the poll, which the
// server dispatches solely when !Cloud18DisablePeers. Without a session it logs in first: the
// instance's realm token, its password only when allowed (#2327). A session the peer no longer
// knows (its restart) is dropped on the 401, so the next poll logs in again. Returns why the
// peer is not connected, "" when the live fetch worked.
func (pm *PeerManager) connectPeer(pclient *PeerClient, user, password string, bearer func() (string, bool)) string {
	if token, ok := pclient.headers["Authorization"]; !ok || token == "" {
		if err := loginPeer(pclient, user, password, bearer); err != nil {
			return "login: " + err.Error()
		}
	}
	if err := pm.GetClusterDetails(pclient); err != nil {
		// a 401 dropped the session (next poll logs in again); any other refusal (403, 5xx)
		// keeps it: the session is valid, the peer answered something else
		return "clusters: " + err.Error()
	}
	return ""
}

// setNodeConnectionError writes ns.ConnectionError under the lock, bounded.
func (pm *PeerManager) setNodeConnectionError(ns *PeerNodeStatus, errMsg string) {
	if len(errMsg) > maxConnectionErrorLen {
		// cut on a character boundary: a peer's error body may be non-ASCII, and the
		// status is served as JSON
		errMsg = strings.ToValidUTF8(errMsg[:maxConnectionErrorLen], "")
	}
	pm.mu.Lock()
	ns.ConnectionError = errMsg
	pm.mu.Unlock()
}

// setNodeError writes ns.Error under the lock. PeerNodeStatus pointers are read by
// the status API (GetPeerNodesJSON), so field writes must be synchronized.
func (pm *PeerManager) setNodeError(ns *PeerNodeStatus, errMsg string) {
	pm.mu.Lock()
	ns.Error = errMsg
	if errMsg != "" {
		// health failing: no connect was tried, an earlier "not connected" reason would
		// describe a peer that no longer answers at all
		ns.ConnectionError = ""
	}
	pm.mu.Unlock()
}

func (pm *PeerManager) GetAllHealthStatus() {
	// Snapshot the URL set under the lock, then poll each through the atomic-claim
	// helper (network I/O off-lock). Never iterate pm.PeerURL directly during the
	// calls — BatchUpdateClusters mutates it under the same lock.
	pm.mu.RLock()
	urls := make([]string, 0, len(pm.PeerURL))
	for url := range pm.PeerURL {
		if url != pm.ApiURL {
			urls = append(urls, url)
		}
	}
	pm.mu.RUnlock()

	for _, url := range urls {
		pm.pollPeerHealth(url)
	}
}

// GetHealthStatusForUnknownVersions was removed: it polled every peer with an
// empty RepmgrVersion across the whole catalog (for-sale clusters included),
// with no ownership/relationship scope — an unscoped fan-out that broke the
// marketplace invariant. All live polling now goes through
// GetHealthStatusForActiveUsers (scoped to PeerUserClusters for connected
// users). Version back-fill for peers you have a relationship to happens there;
// for-sale catalog versions come from peer.json (BO), not direct polling.
// See doc/implementation/peer/MARKETPLACE.md §6.

func GetPeerHashID(pc *PeerCluster) string {
	md5Hash := md5.New()
	md5Hash.Write([]byte(pc.ApiPublicUrl + "/" + pc.ClusterName))
	return hex.EncodeToString(md5Hash.Sum(nil))
}

func GetHashID(peerURL, name string) string {
	md5Hash := md5.New()
	md5Hash.Write([]byte(peerURL + "/" + name))
	return hex.EncodeToString(md5Hash.Sum(nil))
}

func SortPeerFunc(a, b *PeerCluster) int {
	if a.Cloud18Domain < b.Cloud18Domain {
		return -1
	} else if a.Cloud18Domain > b.Cloud18Domain {
		return 1
	}

	if a.Cloud18SubDomain < b.Cloud18SubDomain {
		return -1
	} else if a.Cloud18SubDomain > b.Cloud18SubDomain {
		return 1
	}

	if a.Cloud18SubDomainZone < b.Cloud18SubDomainZone {
		return -1
	} else if a.Cloud18SubDomainZone > b.Cloud18SubDomainZone {
		return 1
	}

	if a.ClusterName < b.ClusterName {
		return -1
	} else if a.ClusterName > b.ClusterName {
		return 1
	}

	return 0
}
