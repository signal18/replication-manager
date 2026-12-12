// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.
// See LICENSE in this directory for the integral text.

package server

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/signal18/replication-manager/cluster/logplugin"
	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/licence"
	"github.com/signal18/replication-manager/utils/state"
)

// OfflineLicense is the signed licence file of an instance (license.json, its detached signature
// license.sig): generated and signed by Signal18 per instance, delivered at the root of the
// instance's -pull repository (or in an air-gapped seat's package, or dropped by hand and named
// by cloud18-license-file). repman verifies it OFFLINE against the embedded plugin-signing public
// key and only accepts a licence whose identity matches this instance's domain/sub-domain/zone.
//
// Kind and ExpiresAt (#2525) are inside the signed bytes: test (a registered instance, a month,
// renewed while registered) or support (a contract); ExpiresAt is the last valid instant (RFC
// 3339), absent for a licence without end. Rotating the signing key still invalidates every
// licence signed with the old one.
type OfflineLicense struct {
	Domain        string `json:"domain"`
	SubDomain     string `json:"subDomain"`
	SubDomainZone string `json:"subDomainZone"`
	Plan          string `json:"plan"`
	IssuedAt      string `json:"issuedAt"`
	Nonce         string `json:"nonce"`
	Kind          string `json:"kind,omitempty"`
	ExpiresAt     string `json:"expiresAt,omitempty"`
}

const licenseStateKey = "GWARN015@license"

// licenceStateKeySuffix names the licence's expiry state (WARN0315, WARN0316 or ERR00122) in the
// instance state machine: one licence per instance.
const licenceStateKeySuffix = "@licence"

// licenceFileName is the licence file at the root of the -pull repository.
const licenceFileName = "license.json"

// heldLicence is the licence the instance holds (#2525). The pull goroutine writes it, the tick
// reads it: mu guards every field.
type heldLicence struct {
	mu sync.Mutex
	// file is the last licence file accepted, end its end (zero: no end). Kept when the file
	// disappears or a new one is refused: a licence once granted is never taken back by us.
	file *OfflineLicense
	end  time.Time
	// sum identifies the last file read (its bytes and its signature), accepted or refused: the
	// same file is not verified nor logged again at every pull.
	sum string
	// refused is why the last licence file read was refused, kept as GWARN015 until a file is
	// accepted.
	refused string
	// pluginSum identifies the licence plugin installed: a new one resets the verdicts the
	// clusters keep of the previous one.
	pluginSum string
}

// licenceFilePath is cloud18-license-file when set, else the licence the -pull repository
// delivers (also where license-pull places a package's licence file).
func (repman *ReplicationManager) licenceFilePath() string {
	if p := strings.TrimSpace(repman.Conf.Cloud18LicenseFile); p != "" {
		return p
	}
	return filepath.Join(repman.Conf.WorkingDir, ".pull", licenceFileName)
}

// readLicenceFile reads the signed licence file, at start and after each pull (git pull of the
// -pull repository, license-pull), with no setting needed. Soft by design (never gates
// monitoring, F2): a missing file changes nothing, a refused one (bad signature, identity
// mismatch, unreadable end) keeps the licence held before and opens GWARN015.
//
// An accepted licence is the licence the instance holds. Its plan grants the paid features
// (config.IsEnterprisePlan) without overwriting the plan a registered instance declares: the
// declaration is the request the back office answers (#2159). An instance that does not declare
// (not registered, or the cloud18-license-file offline mode) takes the licence's plan as its plan,
// as before.
func (repman *ReplicationManager) readLicenceFile() {
	licPath := repman.licenceFilePath()
	override := strings.TrimSpace(repman.Conf.Cloud18LicenseFile) != ""
	data, err := os.ReadFile(licPath)
	if err != nil {
		if os.IsNotExist(err) && !override {
			return // nothing delivered: an unlicensed instance, or the licence held stays
		}
		repman.refuseLicenceFile("", "cannot read licence file %s: %s", licPath, err)
		return
	}
	// Detached signature: <name>.sig next to the licence (license.json -> license.sig), also
	// accepting the <name>.json.sig form (plugin-signer sign).
	sigPath := strings.TrimSuffix(licPath, filepath.Ext(licPath)) + ".sig"
	sig, err := os.ReadFile(sigPath)
	if err != nil {
		alt, altErr := os.ReadFile(licPath + ".sig")
		if altErr != nil {
			repman.refuseLicenceFile("", "cannot read licence signature %s: %s", sigPath, err)
			return
		}
		sig = alt
	}
	h := sha256.New()
	h.Write(data)
	h.Write([]byte{0})
	h.Write(sig)
	sum := hex.EncodeToString(h.Sum(nil))
	repman.licence.mu.Lock()
	same := sum == repman.licence.sum
	repman.licence.mu.Unlock()
	if same {
		return
	}

	lic, end, err := repman.verifyLicenceFile(data, sig)
	if err != nil {
		repman.refuseLicenceFile(sum, "%s: %s", licPath, err)
		return
	}
	repman.licence.mu.Lock()
	repman.licence.file, repman.licence.end, repman.licence.sum, repman.licence.refused = lic, end, sum, ""
	repman.licence.mu.Unlock()

	uri := repman.registeredInstanceURI()
	ends := "no end"
	if !end.IsZero() {
		ends = "ends " + end.Add(-time.Second).UTC().Format("2006-01-02")
	}
	repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo,
		"licence: %s accepted for %s (signed, identity-verified): plan %s, kind %s, %s", licPath, uri, lic.Plan, licenceKind(lic), ends)
	if override || !repman.Conf.Cloud18 {
		if lic.Plan != repman.Conf.Cloud18SubscriptionPlan {
			repman.persistInstanceSubscriptionPlan(lic.Plan, uri)
		}
	}
	repman.applyLicenceToConfigs(repman.licenceVerdict(time.Now()))
}

// verifyLicenceFile checks the licence bytes against their signature with the embedded public
// key, then the identity, the plan and the end.
func (repman *ReplicationManager) verifyLicenceFile(data, sig []byte) (*OfflineLicense, time.Time, error) {
	pubKeyPath := repman.Conf.PluginSigningPublicKey
	pubBytes, err := os.ReadFile(pubKeyPath)
	if err != nil {
		return nil, time.Time{}, fmt.Errorf("cannot read signing public key %s: %s", pubKeyPath, err)
	}
	if len(pubBytes) != ed25519.PublicKeySize {
		return nil, time.Time{}, fmt.Errorf("invalid public key length %d (expected %d)", len(pubBytes), ed25519.PublicKeySize)
	}
	if !ed25519.Verify(ed25519.PublicKey(pubBytes), data, sig) {
		return nil, time.Time{}, fmt.Errorf("signature mismatch: not signed by the Signal18 key of this release, or modified")
	}
	var lic OfflineLicense
	if err := json.Unmarshal(data, &lic); err != nil {
		return nil, time.Time{}, fmt.Errorf("cannot parse the licence: %s", err)
	}
	// Identity binding: the licence only applies to the instance it was issued for.
	if lic.Domain != repman.Conf.Cloud18Domain ||
		lic.SubDomain != repman.Conf.Cloud18SubDomain ||
		lic.SubDomainZone != repman.Conf.Cloud18SubDomainZone {
		return nil, time.Time{}, fmt.Errorf("identity mismatch: the licence is for %s.%s.%s, this instance is %q",
			lic.Domain, lic.SubDomain, lic.SubDomainZone, repman.registeredInstanceURI())
	}
	if lic.Plan == "" {
		return nil, time.Time{}, fmt.Errorf("the licence carries no plan")
	}
	end, err := licence.ParseEnd(lic.ExpiresAt)
	if err != nil {
		return nil, time.Time{}, err
	}
	return &lic, end, nil
}

// refuseLicenceFile records why the licence file was refused (GWARN015, kept by
// ProduceLicenceState) and logs it once per file.
func (repman *ReplicationManager) refuseLicenceFile(sum, format string, args ...interface{}) {
	desc := fmt.Sprintf(format, args...)
	repman.licence.mu.Lock()
	logged := sum != "" && sum == repman.licence.sum && repman.licence.refused == desc
	repman.licence.sum, repman.licence.refused = sum, desc
	repman.licence.mu.Unlock()
	if !logged {
		repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModGeneral, config.LvlWarn, "licence refused: %s", desc)
	}
}

// licenceKind is the licence's kind, "support" for a file signed before kinds existed.
func licenceKind(lic *OfflineLicense) string {
	if lic == nil || lic.Kind == "" {
		return "support"
	}
	return lic.Kind
}

// licenceFileVerdict evaluates the licence file held at now. A licence of the free plan grants
// nothing, so its end opens no state.
func licenceFileVerdict(lic *OfflineLicense, end, now time.Time) licence.Verdict {
	if lic == nil || strings.EqualFold(strings.TrimSpace(lic.Plan), "free") {
		return licence.Verdict{Status: licence.Valid}
	}
	uri := lic.Domain + "." + lic.SubDomain + "." + lic.SubDomainZone
	return licence.Evaluate(uri, licenceKind(lic), end, now, licence.DefaultWarnDays)
}

// checkLicencePluginChanged resets the verdicts the clusters keep of the licence plugin when the
// pull installed another one, so a renewed plugin clears the states at once, even on a standby
// monitor whose cluster ticks are paused (they would never run the new plugin).
func (repman *ReplicationManager) checkLicencePluginChanged() {
	sum := ""
	if f, err := os.Open(filepath.Join(repman.Conf.WorkingDir, logplugin.PluginDirName, "plugin-licence")); err == nil {
		h := sha256.New()
		if _, err := io.Copy(h, f); err == nil {
			sum = hex.EncodeToString(h.Sum(nil))
		}
		f.Close()
	}
	repman.licence.mu.Lock()
	changed := sum != repman.licence.pluginSum
	repman.licence.pluginSum = sum
	repman.licence.mu.Unlock()
	if !changed {
		return
	}
	for _, cl := range repman.Clusters {
		cl.ClearLicencePluginVerdict()
	}
}

// licenceVerdict is the verdict of the best licence the instance holds at now, from both forms:
// the licence file and the licence plugin (each cluster runs it, the verdicts it keeps). ok is
// false when the instance holds no licence at all: an unlicensed instance has no licence state.
func (repman *ReplicationManager) licenceVerdict(now time.Time) (v licence.Verdict, ok bool) {
	repman.licence.mu.Lock()
	lic, end := repman.licence.file, repman.licence.end
	repman.licence.mu.Unlock()
	if lic != nil {
		v, ok = licenceFileVerdict(lic, end, now), true
	}
	for _, cl := range repman.Clusters {
		if pv, has := cl.LicencePluginVerdict(); has && (!ok || pv.Better(v)) {
			v, ok = pv, true
		}
	}
	return v, ok
}

// ProduceLicenceState keeps the licence states open, every tick (#2525): GWARN015 while the last
// licence file read was refused, and the expiry state of the best licence held (WARN0315,
// WARN0316, ERR00122), evaluated against the clock, so the states follow the date with no pull.
// ERR00122 turns arbitration off and pauses a standby monitor (cluster.LicenseExpired); a new
// licence clears it at the next tick. The databases, their monitoring and their failover are
// never affected (F2).
func (repman *ReplicationManager) ProduceLicenceState() {
	repman.licence.mu.Lock()
	refused := repman.licence.refused
	repman.licence.mu.Unlock()
	if refused != "" {
		repman.SetState(licenseStateKey, state.State{ErrType: config.LvlWarn, ErrKey: "GWARN015",
			ErrDesc: fmt.Sprintf(config.GlobalError["GWARN015"], refused), ErrFrom: "REPMAN"})
	}
	v, ok := repman.licenceVerdict(time.Now())
	if ok && v.Key != "" {
		errType := config.LvlWarn
		if v.Status == licence.Expired {
			errType = config.LvlErr
		}
		repman.SetState(v.Key+licenceStateKeySuffix, state.State{ErrType: errType, ErrKey: v.Key,
			ErrDesc: fmt.Sprintf(config.GlobalError[v.Key], v.Desc), ErrFrom: "REPMAN"})
	}
	expired := ok && v.Status == licence.Expired
	for _, cl := range repman.Clusters {
		cl.SetLicenseExpired(expired)
	}
	repman.applyLicenceToConfigs(v, ok)
}

// applyLicenceToConfigs carries the licence held and its verdict v (ok: a licence is held) to the
// instance's and each cluster's configuration (runtime fields, never saved): its plan for the paid
// features, its kind, end and state for the GUI. Written only when they change.
func (repman *ReplicationManager) applyLicenceToConfigs(v licence.Verdict, ok bool) {
	repman.licence.mu.Lock()
	lic, end := repman.licence.file, repman.licence.end
	repman.licence.mu.Unlock()
	var plan, kind, expiresAt, key string
	if lic != nil {
		plan, kind = lic.Plan, licenceKind(lic)
		if !end.IsZero() {
			expiresAt = end.Add(-time.Second).UTC().Format(time.RFC3339)
		}
	}
	expired := false
	if ok {
		key, expired = v.Key, v.Status == licence.Expired
	}
	repman.Conf.SetLicenceHeld(plan, kind, expiresAt, key, expired)
	for _, cl := range repman.Clusters {
		cl.Conf.SetLicenceHeld(plan, kind, expiresAt, key, expired)
	}
}
