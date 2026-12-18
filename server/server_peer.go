package server

import (
	"bytes"
	"compress/gzip"
	"compress/zlib"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"runtime/debug"
	"strings"
	"time"

	"github.com/klauspost/compress/zstd"
	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/peer"
	log "github.com/sirupsen/logrus"
)

func (repman *ReplicationManager) GetPeerCluster(peerURL, clustername string) (*peer.PeerCluster, bool) {
	return repman.PeerManager.GetCluster(peer.GetHashID(peerURL, clustername))
}

func (repman *ReplicationManager) PeerLogin(parsedPeerURL *url.URL, user userCredentials) (int, []byte) {

	// Marshal the modified JSON back to a byte slice
	loginBody, err := json.Marshal(user)
	if err != nil {
		return http.StatusInternalServerError, []byte("Failed to marshal modified JSON")
	}
	return repman.peerLoginRequest(parsedPeerURL, loginBody, "")
}

// peerLoginAsIdentity logs in on another instance: with the caller's Cloud18 realm token when it
// has one (#2182), with the password otherwise, or when the instance refuses the token with a 401
// (an older release, which knows only passwords, answers an empty login so; also a token that
// ended on the way). Any other answer (unreachable, 403, 429, 5xx) is returned as is: the password
// does not go out for it.
func (repman *ReplicationManager) peerLoginAsIdentity(parsedPeerURL *url.URL, id peerIdentity) (int, []byte) {
	if id.bearer != "" {
		status, body := repman.peerLoginRequest(parsedPeerURL, []byte("{}"), id.bearer)
		if status != http.StatusUnauthorized || id.password == "" {
			return status, body
		}
		if id.instance && strings.Contains(string(body), config.ConstCloud18TokenRefused) {
			// a peer that knows realm tokens refused the instance's: its password would not
			// do better there, and repeated it would lock the account (#2327)
			return status, body
		}
	}
	return repman.PeerLogin(parsedPeerURL, userCredentials{Username: id.user, Password: id.password})
}

// instancePeerLogin is how this instance logs in to another one as itself (#2327): the realm
// token of the account it is registered with, which the peer verifies by itself without knowing the
// account's password, and whether that password may still go to a peer on an older release. It may
// not when the realm refused the account (wrong or stale password, ended session): a peer would
// refuse it too, and every poll repeating it would lock the account there. With the realm out of
// reach, no token and the password may go, as before.
func (repman *ReplicationManager) instancePeerLogin() (bearer string, sendPassword bool) {
	t, err := repman.Conf.Cloud18InstanceLoginToken()
	if err == nil {
		return t, true
	}
	if config.IsCloud18LoginRefusal(err) {
		repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModGeneral, config.LvlDbg,
			"Cloud18 refused this instance's account, no login on the other instances: %s", err)
		return "", false
	}
	repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModGeneral, config.LvlDbg,
		"no Cloud18 token of this instance for the other instances, the password is sent: %s", err)
	return "", true
}

// peerLoginRequest posts a login to another instance, with a bearer when one is given.
func (repman *ReplicationManager) peerLoginRequest(parsedPeerURL *url.URL, loginBody []byte, bearer string) (int, []byte) {
	rBody := io.NopCloser(bytes.NewBuffer(loginBody))

	// Create a new request to forward to Peer
	req, err := http.NewRequest("POST", parsedPeerURL.String(), rBody)
	if err != nil {
		return http.StatusInternalServerError, []byte("Failed to create request: " + err.Error())
	}
	req.Header.Set("Content-Type", "application/json")
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}

	req.Close = true

	// Send the request to GoApp 2
	client := &http.Client{Timeout: 30 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return http.StatusBadGateway, []byte("Error forwarding request: " + err.Error())
	}
	defer resp.Body.Close()

	return repman.PeerResponseHandler(resp)
}

func (repman *ReplicationManager) PeerRequestForwarder(parsedPeerURL *url.URL, r *http.Request) (int, []byte) {

	// Log the forwarding request
	log.Printf("Forwarding request to: %s", parsedPeerURL.String())

	// Create a new request to forward to Peer
	req, err := http.NewRequest(r.Method, parsedPeerURL.String(), r.Body)
	if err != nil {
		return http.StatusInternalServerError, []byte("Failed to create request: " + err.Error())
	}

	// Copy Content-Type and other headers from the original request
	req.Header = r.Header.Clone()
	req.Close = true

	// Send the request to GoApp 2
	client := &http.Client{Timeout: 30 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return http.StatusBadGateway, []byte("Error forwarding request: " + err.Error())
	}
	defer resp.Body.Close()

	return repman.PeerResponseHandler(resp)
}

// peerAnswerMaxBytes bounds the answer of another instance that PeerResponseHandler reads,
// as received and once decoded: a longer answer is an error of the request.
const peerAnswerMaxBytes = 64 << 20

// PeerResponseHandler reads the answer of another instance and decodes its
// Content-Encoding in the caller's goroutine: the zstd decoder runs with one thread, the
// caller's, and gzip uses the standard reader, which has no read-ahead goroutine. A body
// that cannot be read or decoded, however its decoder fails, is an error of this request
// only, whoever the caller is (the peer forward, a peer login, an MCP tool). The answer
// is read up to peerAnswerMaxBytes, as received and once decoded.
func (repman *ReplicationManager) PeerResponseHandler(resp *http.Response) (status int, body []byte) {
	encoding := resp.Header.Get("Content-Encoding")
	defer func() {
		if r := recover(); r != nil {
			from := ""
			if resp.Request != nil && resp.Request.URL != nil {
				from = " from " + resp.Request.URL.Host
			}
			log.Warnf("Peer response%s with Content-Encoding %q not decoded: %v", from, encoding, r)
			log.Debugf("Peer response decoding stack: %s", debug.Stack())
			status, body = http.StatusInternalServerError, []byte("Failed to read response body: the body could not be decoded")
		}
	}()

	received := http.MaxBytesReader(nil, resp.Body, peerAnswerMaxBytes)
	var reader io.Reader = received
	switch encoding {
	case "zstd":
		decoder, err := zstd.NewReader(received, zstd.WithDecoderConcurrency(1), zstd.WithDecoderMaxMemory(peerAnswerMaxBytes))
		if err != nil {
			return http.StatusInternalServerError, []byte("Failed to create zstd decoder: " + err.Error())
		}
		defer decoder.Close()
		reader = decoder

	case "gzip":
		gz, err := gzip.NewReader(received)
		if err != nil {
			return http.StatusInternalServerError, []byte("Failed to create gzip reader: " + err.Error())
		}
		defer gz.Close()
		reader = gz

	case "deflate":
		zr, err := zlib.NewReader(received)
		if err != nil {
			return http.StatusInternalServerError, []byte("Failed to create deflate reader: " + err.Error())
		}
		defer zr.Close()
		reader = zr
	}

	var err error
	if body, err = io.ReadAll(http.MaxBytesReader(nil, io.NopCloser(reader), peerAnswerMaxBytes)); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			return http.StatusInternalServerError, []byte(fmt.Sprintf("Failed to read response body: larger than %d MiB", peerAnswerMaxBytes>>20))
		}
		return http.StatusInternalServerError, []byte("Failed to read response body: " + err.Error())
	}

	return resp.StatusCode, body
}

func (repman *ReplicationManager) GetLocalHealth() map[string]peer.PeerHealth {
	healths := make(map[string]peer.PeerHealth)
	for _, mycluster := range repman.Clusters {
		healths[mycluster.Name] = mycluster.GetPeerHealth()
	}

	return healths
}

func (repman *ReplicationManager) UpdateLocalPeer() {
	repman.PeerManager.UpdateHealthStatus(repman.GetLocalHealth())
}

// dispatchPeerHealthPoll runs a scoped health poll in a goroutine (callers — the
// reload path included — never block) and returns false if one was already in
// flight. It holds peerHealthBusy for the WHOLE poll, so the flag genuinely reflects
// "a poll is running": the timer raises GWARN013@peerhealth when it finds a poll
// that hasn't finished within a cycle (a slow/stuck poll — the operator signal that
// would have flagged the original incident). This coarse guard is complementary to
// pollPeerHealth's per-peer first-in-wins claim, which handles fine-grained dedup and
// map safety against BatchUpdateClusters. See MARKETPLACE.md §6.
//
// pulling (default) and smart both scope live polling to the connected-users set
// (own registering identity + active-session users) via GetHealthStatusForActiveUsers.
// This is the invariant: a for-sale cluster is polled only once a user here has a
// relationship to it (delegation, or a pending/sponsor sale workflow) — never while
// merely browsing the catalog. A fresh instance with no such relationship polls zero
// sellers.
//
// peering is the only unscoped mode: a deliberate full-mesh that polls every peer
// URL, for-sale included. It ignores the invariant on purpose and must stay opt-in
// (never the default), reserved for legacy/debug full-mesh fleets.
func (repman *ReplicationManager) dispatchPeerHealthPoll() bool {
	if !repman.peerHealthBusy.CompareAndSwap(false, true) {
		return false
	}
	go func() {
		defer repman.peerHealthBusy.Store(false)
		switch repman.Conf.Cloud18PeerHealthMode {
		case "peering":
			repman.PeerManager.GetAllHealthStatus()
		case "smart", "pulling":
			activeUsers := repman.getActiveSessionUsers()
			repman.PeerManager.GetHealthStatusForActiveUsers(repman.Conf.Cloud18GitUser, activeUsers)
		}
		repman.UpdateLocalPeer()
	}()
	return true
}

// getActiveSessionUsers returns usernames of users with an active session
// (non-empty GitToken from OAuth login). These are the users currently
// connected to the dashboard who need peer health data.
func (repman *ReplicationManager) getActiveSessionUsers() []string {
	seen := make(map[string]bool)
	for _, cl := range repman.Clusters {
		for username, apiuser := range cl.GetAPIUsers() {
			if apiuser.GitToken != "" && !seen[username] {
				seen[username] = true
			}
		}
	}
	users := make([]string, 0, len(seen))
	for u := range seen {
		users = append(users, u)
	}
	return users
}
