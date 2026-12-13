// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package server

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"sync/atomic"

	"github.com/signal18/replication-manager/config"
)

// lastUnlockWriteError is the last failure to record the unlock, logged once.
var lastUnlockWriteError atomic.Value

func init() { lastUnlockWriteError.Store("") }

// sourceReleaseLine is the release line this source belongs to (release/3.1): the line of a build
// whose version names none (a source build).
const sourceReleaseLine = "3.1"

// arbitrationReleaseLine is the release line an unlock of arbitration is recorded for: the one of
// the build's version, else this source's.
func arbitrationReleaseLine() string {
	if line := config.ReleaseLineOf(Version); line != "" {
		return line
	}
	return sourceReleaseLine
}

// trackArbitrationUnlock (each tick of the server loop, both instances of a pair, whether arbitration
// is on or not) reads whether arbitration was unlocked on this instance for its release line, and
// records the unlock when arbitration is on (globally or in a cluster) with a support or partner
// plan (T34, #2529). From then on the plan, the licence, a re-registration or an unregistration
// never turn arbitration off on this line (config.IsEligibleForArbitration). An unlock in force
// whose write failed is written again at the next tick. A never-unlocked instance keeps the plan's
// rule.
func (repman *ReplicationManager) trackArbitrationUnlock() {
	dir, line := repman.Conf.WorkingDir, arbitrationReleaseLine()
	unlocked := config.LoadArbitrationUnlock(dir, line)
	if unlocked && config.ArbitrationUnlockRecorded() {
		return
	}
	if !unlocked {
		if !repman.Conf.IsEnterprisePlan() {
			return
		}
		on := repman.Conf.Arbitration
		for _, cl := range repman.clustersSnapshot() {
			on = on || cl.Conf.Arbitration
		}
		if !on {
			return
		}
	}
	if err := config.MarkArbitrationUnlocked(dir, line); err != nil {
		// tried again at each tick, logged once per error (never a line per tick, F4)
		if msg := err.Error(); msg != lastUnlockWriteError.Swap(msg) {
			repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModArbitration, config.LvlErr, "Arbitration unlocked on release line %s, not recorded in %s yet (tried again at each tick): %s", line, config.ArbitrationUnlockFile, err)
		}
		return
	}
	lastUnlockWriteError.Store("")
	repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModArbitration, config.LvlInfo, "Arbitration unlocked on this instance for release line %s: it stays unlocked on this line", line)
}

// heartbeatNonceParam is the query parameter of a peer heartbeat that carries the requester's challenge:
// the answering instance proves with it that it belongs to the pair (Heartbeat.ArbitrationProof).
const heartbeatNonceParam = "nonce"

// newHeartbeatNonce is a fresh random challenge for one peer heartbeat, "" if the system has no randomness.
func newHeartbeatNonce() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return ""
	}
	return hex.EncodeToString(b)
}

// validHeartbeatNonce: 32 to 128 hexadecimal characters.
func validHeartbeatNonce(n string) bool {
	if len(n) < 32 || len(n) > 128 {
		return false
	}
	_, err := hex.DecodeString(n)
	return err == nil
}

// arbitrationUnlockProof is the proof an instance gives with the arbitration unlock of its release line:
// an HMAC-SHA256, keyed by the pair's arbitration secret, of the requester's challenge and the line.
// "" when any is missing.
func arbitrationUnlockProof(secret, nonce, line string) string {
	if secret == "" || nonce == "" || line == "" {
		return ""
	}
	m := hmac.New(sha256.New, []byte(secret))
	m.Write([]byte("replication-manager arbitration unlock v1\x00" + nonce + "\x00" + line))
	return hex.EncodeToString(m.Sum(nil))
}

// heartbeatAnswer is this instance's answer to a peer heartbeat (/api/heartbeat, and /heartbeat on the
// http port): its identity and status, its API URL, and, when arbitration is unlocked here, the release
// line with the proof for the request's challenge (takePeerArbitrationUnlock).
func (repman *ReplicationManager) heartbeatAnswer(r *http.Request) Heartbeat {
	h := Heartbeat{
		UUID:      repman.UUID,
		StartTime: repman.StartTime,
		UID:       repman.Conf.ArbitrationSasUniqueId,
		Status:    repman.Status,
		APIURL:    repman.selfAPIURL(),
	}
	if config.ArbitrationUnlocked() {
		h.ArbitrationUnlocked = arbitrationReleaseLine()
		if n := r.URL.Query().Get(heartbeatNonceParam); validHeartbeatNonce(n) {
			h.ArbitrationProof = arbitrationUnlockProof(repman.Conf.ArbitrationSasSecret, n, h.ArbitrationUnlocked)
		}
	}
	return h
}

// takePeerArbitrationUnlock records the unlock the peer of the pair reports for this instance's
// release line (Heartbeat.ArbitrationUnlocked): the pair is unlocked together. Only a peer of the
// same pair counts: its answer carries the proof for this request's challenge (nonce), keyed by the
// pair's arbitration secret (arbitrationUnlockProof).
func (repman *ReplicationManager) takePeerArbitrationUnlock(peer string, h Heartbeat, nonce string) {
	line := arbitrationReleaseLine()
	if h.ArbitrationUnlocked == "" || h.ArbitrationUnlocked != line || config.ArbitrationUnlocked() {
		return
	}
	want := arbitrationUnlockProof(repman.Conf.ArbitrationSasSecret, nonce, line)
	if want == "" || !hmac.Equal([]byte(h.ArbitrationProof), []byte(want)) {
		return
	}
	if err := config.MarkArbitrationUnlocked(repman.Conf.WorkingDir, line); err != nil {
		// in force in memory: ArbitrationUnlocked is now true, so this is not asked again; the
		// write is retried by trackArbitrationUnlock at each tick
		repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModArbitration, config.LvlErr, "Arbitration unlocked by the peer %s on release line %s, not recorded yet: %s", peer, line, err)
		return
	}
	repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModArbitration, config.LvlInfo, "Arbitration unlocked on this instance for release line %s, as on its peer %s", line, peer)
}
