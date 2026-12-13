// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.
// See LICENSE in this directory for the integral text.

package server

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/signal18/replication-manager/cluster/logplugin"
	"github.com/signal18/replication-manager/cluster/pluginsig"
	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/state"
)

// OfflineLicense is the signed licence file of an instance (license.json, its detached signature
// license.sig): signed by Signal18 (the CRM) per instance, delivered at the root of the instance's
// -pull repository (or named by cloud18-license-file on an air-gapped instance). repman verifies it
// OFFLINE against the embedded plugin-signing public key and accepts only a licence whose identity is
// this instance's domain/sub-domain/zone. Kind (test or support) and ExpiresAt (the last valid
// instant, RFC 3339) are inside the signed bytes; a licence signed before them is a paid licence
// without end.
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

// commercialStateKey: GWARN031 while a commercial plugin is installed and the instance holds no
// licence that lets it start (T34).
const commercialStateKey = "GWARN031@licence"

// licenceFileName is the licence file at the root of the -pull repository.
const licenceFileName = "license.json"

// licencePluginName is the licence plugin of an air-gapped seat (its URI and end set at build).
const licencePluginName = "plugin-licence"

// licenceRead is what the instance last read of its licences: the file's checksum (the same file is
// not verified nor logged again at every pull) and the commercial plugins installed.
type licenceRead struct {
	mu         sync.Mutex
	fileSum    string
	pluginSum  string
	commercial []string
}

// licenceFilePath is cloud18-license-file when set (an override), else the licence the -pull
// repository delivers: no setting is needed.
func (repman *ReplicationManager) licenceFilePath() string {
	if p := strings.TrimSpace(repman.Conf.Cloud18LicenseFile); p != "" {
		return p
	}
	return filepath.Join(repman.Conf.WorkingDir, ".pull", licenceFileName)
}

// readInstanceLicence reads the licences the instance holds, at start and after each pull (git pull
// of the -pull repository, license-pull): the signed licence file and the licence plugin, then the
// commercial plugins installed. Soft by design (never gates monitoring, F2): a missing file changes
// nothing, a refused one keeps the licence held before and opens GWARN015.
func (repman *ReplicationManager) readInstanceLicence() {
	// the datadir directory of a licence package's detached .sig, read by every plugin check from
	// the start on (not only after a license-pull): a package upgrade leaves it in place
	pluginsig.SetLicenceSigDirs(repman.licenceSigDirs()...)
	repman.readLicenceFile()
	repman.readLicencePlugin()
	repman.readCommercialPlugins()
}

// readLicenceFile verifies the licence file (signature, identity, plan, end) and records it as the
// licence the instance holds. With cloud18-license-file (offline mode) its plan is also the
// instance's plan, as before.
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
	// Detached signature: license.json -> license.sig, also the license.json.sig form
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
	// the same file for the same identity is verified once; a refused file is verified again at
	// every read (its refusal may depend on the moment: the identity not registered yet, a key
	// unreadable), and the identity is part of the key (a registration made after the first read)
	h := sha256.New()
	h.Write(data)
	h.Write([]byte{0})
	h.Write(sig)
	h.Write([]byte{0})
	h.Write([]byte(repman.registeredInstanceURI()))
	sum := hex.EncodeToString(h.Sum(nil))
	repman.licence.mu.Lock()
	same := sum == repman.licence.fileSum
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
	repman.licence.fileSum = sum
	repman.licence.mu.Unlock()
	uri := lic.Domain + "." + lic.SubDomain + "." + lic.SubDomainZone
	config.SetLicenceFile(&config.HeldLicence{URI: uri, Plan: lic.Plan, Kind: lic.Kind, End: end, Source: licPath})
	ends := "no end"
	if !end.IsZero() {
		ends = "ends " + end.Add(-time.Second).UTC().Format("2006-01-02")
	}
	kind := lic.Kind
	if kind == "" {
		kind = "support"
	}
	repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo,
		"licence: %s accepted for %s (signed, identity-verified): plan %s, kind %s, %s", licPath, uri, lic.Plan, kind, ends)
	if override && lic.Plan != repman.Conf.Cloud18SubscriptionPlan {
		// offline mode: the licence is the courier of the plan
		repman.persistInstanceSubscriptionPlan(lic.Plan, uri)
	}
}

// verifyLicenceFile checks the licence bytes against their signature with the embedded public key,
// then the identity, the plan and the end.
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
		return nil, time.Time{}, fmt.Errorf("signature mismatch: not signed by the Signal18 key, or modified")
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
	end, err := config.ParseLicenceEnd(lic.ExpiresAt)
	if err != nil {
		return nil, time.Time{}, err
	}
	return &lic, end, nil
}

// refuseLicenceFile records why the licence file was refused (GWARN015) and logs it once per file.
func (repman *ReplicationManager) refuseLicenceFile(sum, format string, args ...interface{}) {
	desc := fmt.Sprintf(format, args...)
	logged := config.LicenceRefused() == desc
	config.SetLicenceRefused(desc)
	if !logged {
		repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModGeneral, config.LvlWarn, "licence refused: %s", desc)
	}
}

// licencePluginIdentity is what plugin-licence identity prints: the URI and the end set at build.
type licencePluginIdentity struct {
	URI    string `json:"uri"`
	Expiry string `json:"expiry"`
}

// readLicencePlugin records the licence plugin installed (WorkingDir/plugins/plugin-licence, copied
// there from the pull only after its signature check): a paid licence of a seat, held only for the
// instance's own identity. "plugin-licence identity" prints the URI and the end set at build. A licence
// plugin built before that mode answers it as a plugin call (it reads its request on stdin: "decode
// error", exit 1): held as the instance's own, it was built for it. Any other failure (a timeout, a
// crash) holds nothing this time and is asked again at the next read; an instance without its
// identity yet (not registered) holds nothing until it has one.
func (repman *ReplicationManager) readLicencePlugin() {
	bin := filepath.Join(repman.Conf.WorkingDir, logplugin.PluginDirName, licencePluginName)
	data, err := os.ReadFile(bin)
	if err != nil {
		config.SetLicencePlugin(nil)
		repman.licence.mu.Lock()
		repman.licence.pluginSum = ""
		repman.licence.mu.Unlock()
		return
	}
	uri := repman.registeredInstanceURI()
	s := sha256.Sum256(append(data, []byte("\x00"+uri)...))
	sum := hex.EncodeToString(s[:])
	repman.licence.mu.Lock()
	same := sum == repman.licence.pluginSum
	repman.licence.mu.Unlock()
	if same {
		return
	}
	if uri == "" {
		config.SetLicencePlugin(nil)
		return
	}
	held := &config.HeldLicence{URI: uri, Kind: "support", Source: licencePluginName}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, "identity") // #nosec G204 — the verified licence plugin
	cmd.Stdin = bytes.NewReader(nil)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	var id licencePluginIdentity
	switch {
	case err == nil && json.Unmarshal(out, &id) == nil && id.URI != "":
		if id.URI != uri {
			repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModGeneral, config.LvlWarn,
				"licence: the licence plugin is for %s, this instance is %s: not held", id.URI, uri)
			config.SetLicencePlugin(nil)
			repman.setLicencePluginSum(sum)
			return
		}
		end, perr := config.ParseLicenceEnd(id.Expiry)
		if perr == nil && id.Expiry == "" {
			if parts := strings.Split(id.URI, "."); len(parts) == 3 {
				end, perr = config.ParseLicenceEnd(parts[1]) // <company>.<YYYYMM>.<seat>
			}
		}
		if perr == nil {
			held.End = end
		}
	case ctx.Err() == nil && cmd.ProcessState != nil && cmd.ProcessState.ExitCode() == 1 && strings.Contains(stderr.String(), "decode error"):
		// a licence plugin built before the identity mode: held as this instance's own
	default:
		repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModGeneral, config.LvlWarn,
			"licence: the licence plugin did not tell its identity (%v): not held, asked again at the next pull", err)
		config.SetLicencePlugin(nil)
		return
	}
	config.SetLicencePlugin(held)
	repman.setLicencePluginSum(sum)
	repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo,
		"licence: licence plugin held for %s", held.URI)
}

func (repman *ReplicationManager) setLicencePluginSum(sum string) {
	repman.licence.mu.Lock()
	repman.licence.pluginSum = sum
	repman.licence.mu.Unlock()
}

// readCommercialPlugins lists the commercial plugins installed (the manifests of tier enterprise
// next to the binaries of WorkingDir/plugins, and its enterprise/ directory).
func (repman *ReplicationManager) readCommercialPlugins() {
	dir := filepath.Join(repman.Conf.WorkingDir, logplugin.PluginDirName)
	var names []string
	for _, d := range []string{dir, filepath.Join(dir, "enterprise")} {
		matches, _ := filepath.Glob(filepath.Join(d, "*.manifest.json"))
		for _, m := range matches {
			b, err := os.ReadFile(m)
			if err != nil {
				continue
			}
			var man struct {
				Tier string `json:"tier"`
			}
			if json.Unmarshal(b, &man) == nil && man.Tier == config.ConstArchiveTierEnterprise {
				names = append(names, strings.TrimSuffix(filepath.Base(m), ".manifest.json"))
			}
		}
	}
	// 3.1: the built-in enterprise-* log plugins are commercial too; named in GWARN031 on an instance
	// that declares a support, partner or developer plan (it expects them), never on a free one
	if repman.Conf.LogPlugin && repman.Conf.Cloud18GitUser != "" && (repman.Conf.IsEnterprisePlan() ||
		strings.EqualFold(strings.TrimSpace(repman.Conf.Cloud18SubscriptionPlan), "developer")) {
		names = append(names, logplugin.CommercialBuiltins()...)
	}
	repman.licence.mu.Lock()
	repman.licence.commercial = names
	repman.licence.mu.Unlock()
}

// ProduceLicenceState keeps the licence states open, every tick: GWARN015 while the last licence
// file read was refused, GWARN031 while a commercial plugin is installed and no licence of the
// instance lets it start (evaluated against the clock: a test licence that ends mid-run).
func (repman *ReplicationManager) ProduceLicenceState() {
	if refused := config.LicenceRefused(); refused != "" {
		repman.SetState(licenseStateKey, state.State{ErrType: "WARNING", ErrKey: "GWARN015",
			ErrDesc: fmt.Sprintf(config.GlobalError["GWARN015"], refused), ErrFrom: "REPMAN"})
	}
	repman.licence.mu.Lock()
	commercial := append([]string(nil), repman.licence.commercial...)
	repman.licence.mu.Unlock()
	if len(commercial) == 0 {
		return
	}
	if err := config.CommercialPluginsLicensed(time.Now()); err != nil {
		repman.SetState(commercialStateKey, state.State{ErrType: "WARNING", ErrKey: "GWARN031",
			ErrDesc: fmt.Sprintf(config.GlobalError["GWARN031"], strings.Join(commercial, ", "), err), ErrFrom: "REPMAN"})
	}
}
