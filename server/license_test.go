package server

import (
	"crypto/ed25519"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/signal18/replication-manager/cluster"
	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/licence"
	"github.com/signal18/replication-manager/utils/state"
	log "github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"
)

// licenceTestRepman is a registered instance acme.east.z1 with a signing key in its share dir and
// one cluster.
func licenceTestRepman(t *testing.T) (*ReplicationManager, ed25519.PrivateKey) {
	t.Helper()
	tmp := t.TempDir()
	workingDir := filepath.Join(tmp, "data")
	shareDir := filepath.Join(tmp, "share")
	for _, dir := range []string{filepath.Join(workingDir, ".pull"), filepath.Join(shareDir, "plugins")} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	pubPath := filepath.Join(shareDir, "plugins", "plugin-signing.pub")
	if err := os.WriteFile(pubPath, []byte(pub), 0o644); err != nil {
		t.Fatal(err)
	}
	logger, _ := logtest.NewNullLogger()
	logger.SetLevel(log.DebugLevel)
	conf := &config.Config{WorkingDir: workingDir, ShareDir: shareDir, PluginSigningPublicKey: pubPath,
		Cloud18: true, Cloud18Domain: "acme", Cloud18SubDomain: "east", Cloud18SubDomainZone: "z1",
		Cloud18GitUser: "admin@acme.example", Cloud18SubscriptionPlan: "free"}
	cl := &cluster.Cluster{Name: "c1", Conf: &config.Config{Cloud18SubscriptionPlan: "free"}}
	repman := &ReplicationManager{Conf: conf, Logrus: logger, Clusters: map[string]*cluster.Cluster{"c1": cl}}
	repman.InitAlertStateMachine()
	return repman, priv
}

// writeLicence writes a signed licence file into the pull dir, as the back office delivers it.
func writeLicence(t *testing.T, repman *ReplicationManager, priv ed25519.PrivateKey, lic OfflineLicense) {
	t.Helper()
	data, err := json.Marshal(lic)
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(repman.Conf.WorkingDir, ".pull")
	if err := os.WriteFile(filepath.Join(dir, "license.json"), data, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "license.sig"), ed25519.Sign(priv, data), 0o644); err != nil {
		t.Fatal(err)
	}
}

// has reports whether the state key is open.
func has(st map[string]state.State, key string) bool { _, ok := st[key]; return ok }

// licenceStates returns the instance states the last tick opened, by key.
func licenceStates(repman *ReplicationManager) map[string]state.State {
	out := map[string]state.State{}
	for k, s := range *repman.StateMachine.CurState {
		out[k] = s
	}
	return out
}

// TestLicenceFileFromPull verifies #2525: the licence the -pull repository delivers is read with
// no setting, its plan grants the paid features without overwriting the plan a registered
// instance declares, its end opens WARN0315 / WARN0316 / ERR00122 at the right dates (ERR00122
// sets LicenseExpired on the clusters), a renewed licence clears them at the next tick, and a
// licence for another instance is refused (GWARN015) while the one held stays.
func TestLicenceFileFromPull(t *testing.T) {
	repman, priv := licenceTestRepman(t)
	cl := repman.Clusters["c1"]
	lic := OfflineLicense{Domain: "acme", SubDomain: "east", SubDomainZone: "z1", Plan: "support", Kind: "support", Nonce: "1"}

	tick := func() map[string]state.State {
		repman.StateMachine.ClearState()
		repman.ProduceLicenceState()
		return licenceStates(repman)
	}
	endIn := func(d time.Duration) string {
		return time.Now().Add(d).UTC().Format(time.RFC3339)
	}

	// nothing delivered: no licence, no state
	repman.readLicenceFile()
	if st := tick(); len(st) != 0 || repman.Conf.LicencePlan != "" {
		t.Fatalf("no licence: states %v, plan %q", st, repman.Conf.LicencePlan)
	}

	// a valid support licence, 90 days left: held, no state, plan declared untouched
	lic.ExpiresAt = endIn(90 * 24 * time.Hour)
	writeLicence(t, repman, priv, lic)
	repman.readLicenceFile()
	st := tick()
	if len(st) != 0 {
		t.Fatalf("valid licence: states %v", st)
	}
	if repman.Conf.LicencePlan != "support" || cl.Conf.LicencePlan != "support" || repman.Conf.LicenceKind != "support" || repman.Conf.LicenceExpiresAt == "" {
		t.Fatalf("valid licence not held: %+v", repman.Conf)
	}
	if repman.Conf.Cloud18SubscriptionPlan != "free" {
		t.Fatalf("the declared plan was overwritten: %q", repman.Conf.Cloud18SubscriptionPlan)
	}
	if !cl.Conf.IsEnterprisePlan() || !cl.Conf.EnterprisePluginsPlan() {
		t.Fatal("a valid support licence does not grant the enterprise features")
	}

	// 10 days left: WARN0315
	lic.ExpiresAt, lic.Nonce = endIn(10*24*time.Hour), "2"
	writeLicence(t, repman, priv, lic)
	repman.readLicenceFile()
	if st := tick(); !has(st, "WARN0315@licence") || len(st) != 1 || cl.IsLicenseExpired() {
		t.Fatalf("near the end: states %v, expired %v", st, cl.IsLicenseExpired())
	}

	// ended 10 days ago: WARN0316, full function
	lic.ExpiresAt, lic.Nonce = endIn(-10*24*time.Hour), "3"
	writeLicence(t, repman, priv, lic)
	repman.readLicenceFile()
	if st := tick(); !has(st, "WARN0316@licence") || len(st) != 1 || cl.IsLicenseExpired() || !cl.Conf.IsEnterprisePlan() {
		t.Fatalf("in the grace: states %v, expired %v", st, cl.IsLicenseExpired())
	}

	// ended 70 days ago: ERR00122, LicenseExpired on the clusters, the plan still held
	lic.ExpiresAt, lic.Nonce = endIn(-70*24*time.Hour), "4"
	writeLicence(t, repman, priv, lic)
	repman.readLicenceFile()
	st = tick()
	if !has(st, "ERR00122@licence") || st["ERR00122@licence"].ErrType != config.LvlErr || !cl.IsLicenseExpired() || !repman.Conf.LicenceExpired {
		t.Fatalf("grace over: states %v, expired %v", st, cl.IsLicenseExpired())
	}
	if repman.Conf.LicencePlan != "support" {
		t.Fatalf("the licence plan was dropped at ERR00122: %q", repman.Conf.LicencePlan)
	}

	// a licence for another instance: refused (GWARN015), the one held stays
	other := lic
	other.SubDomain, other.Nonce = "west", "5"
	other.ExpiresAt = endIn(365 * 24 * time.Hour)
	writeLicence(t, repman, priv, other)
	repman.readLicenceFile()
	st = tick()
	if !has(st, licenseStateKey) || !has(st, "ERR00122@licence") {
		t.Fatalf("foreign licence: states %v", st)
	}

	// a licence signed by another key: refused
	_, otherPriv, _ := ed25519.GenerateKey(nil)
	forged := lic
	forged.ExpiresAt, forged.Nonce = endIn(365*24*time.Hour), "6"
	writeLicence(t, repman, otherPriv, forged)
	repman.readLicenceFile()
	if st := tick(); !has(st, licenseStateKey) || !cl.IsLicenseExpired() {
		t.Fatalf("forged licence: states %v", st)
	}

	// the renewed licence: every state cleared at the next tick, no restart
	renewed := lic
	renewed.ExpiresAt, renewed.Nonce = endIn(365*24*time.Hour), "7"
	writeLicence(t, repman, priv, renewed)
	repman.readLicenceFile()
	if st := tick(); len(st) != 0 || cl.IsLicenseExpired() || repman.Conf.LicenceExpired || repman.Conf.LicenceState != "" {
		t.Fatalf("renewed licence: states %v, expired %v", st, cl.IsLicenseExpired())
	}

	// the file disappears (a failed fetch): the licence held stays
	os.Remove(filepath.Join(repman.Conf.WorkingDir, ".pull", "license.json"))
	repman.readLicenceFile()
	if st := tick(); len(st) != 0 || repman.Conf.LicencePlan != "support" {
		t.Fatalf("file gone: states %v, plan %q", st, repman.Conf.LicencePlan)
	}
}

// TestLicenceFileNotRegistered: an instance that declares no plan (not registered) takes the
// licence's plan as its plan, as cloud18-license-file did; a free licence opens no expiry state.
func TestLicenceFileNotRegistered(t *testing.T) {
	repman, priv := licenceTestRepman(t)
	repman.Conf.Cloud18, repman.Conf.Cloud18GitUser = false, ""
	writeLicence(t, repman, priv, OfflineLicense{Domain: "acme", SubDomain: "east", SubDomainZone: "z1", Plan: "support", Nonce: "1"})
	repman.readLicenceFile()
	if repman.Conf.Cloud18SubscriptionPlan != "support" {
		t.Fatalf("plan of an unregistered instance = %q, want support", repman.Conf.Cloud18SubscriptionPlan)
	}
	if !repman.Conf.IsEnterprisePlan() {
		t.Fatal("a support licence without a Cloud18 account does not grant the enterprise features")
	}
	// a licence without end: no state
	repman.StateMachine.ClearState()
	repman.ProduceLicenceState()
	if st := licenceStates(repman); len(st) != 0 {
		t.Fatalf("licence without end: states %v", st)
	}

	// a free test licence ended long ago: no expiry state, nothing to enforce
	if v := licenceFileVerdict(&OfflineLicense{Plan: "free", Kind: "test"}, time.Now().AddDate(-1, 0, 0), time.Now()); v.Status != licence.Valid {
		t.Fatalf("free licence verdict %+v, want valid", v)
	}
}
