// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package server

import (
	"crypto/ed25519"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/signal18/replication-manager/config"
	logtest "github.com/sirupsen/logrus/hooks/test"
)

// The licence file of the -pull is read at each pull with no setting: a licence of the instance
// (paid valid, paid expired, test running) lets the commercial plugins start; an ended test
// licence, no licence, or a licence of another identity (copied) does not, and nothing held before
// is taken back by a refused file (T34).
func TestReadLicenceFileCommercialGate(t *testing.T) {
	defer config.ResetHeldLicences()
	tmp := t.TempDir()
	pub, priv, _ := ed25519.GenerateKey(nil) // a test key
	pubPath := filepath.Join(tmp, "plugin-signing.pub")
	os.WriteFile(pubPath, pub, 0644)
	pullDir := filepath.Join(tmp, ".pull")
	os.MkdirAll(pullDir, 0755)
	logger, _ := logtest.NewNullLogger()
	newRepman := func() *ReplicationManager {
		return &ReplicationManager{Logrus: logger, Conf: &config.Config{WorkingDir: tmp, PluginSigningPublicKey: pubPath,
			Cloud18Domain: "acme", Cloud18SubDomain: "prod", Cloud18SubDomainZone: "fr-1", Cloud18: true, Daemon: true}}
	}
	deliver := func(lic OfflineLicense, key ed25519.PrivateKey) {
		t.Helper()
		data, _ := json.Marshal(lic)
		os.WriteFile(filepath.Join(pullDir, "license.json"), data, 0644)
		os.WriteFile(filepath.Join(pullDir, "license.sig"), ed25519.Sign(key, data), 0644)
	}
	now := time.Now().UTC()
	past, future := now.AddDate(0, -1, 0).Format(time.RFC3339), now.AddDate(0, 1, 0).Format(time.RFC3339)
	mine := func(kind, end string) OfflineLicense {
		return OfflineLicense{Domain: "acme", SubDomain: "prod", SubDomainZone: "fr-1", Plan: "support", Kind: kind, ExpiresAt: end}
	}
	_, otherKey, _ := ed25519.GenerateKey(nil)
	for _, c := range []struct {
		name string
		lic  *OfflineLicense
		key  ed25519.PrivateKey
		ok   bool
	}{
		{"no licence delivered", nil, priv, false},
		{"paid valid", ptr(mine("support", future)), priv, true},
		{"paid expired: kept for life", ptr(mine("support", past)), priv, true},
		{"paid signed before kinds", ptr(mine("", "")), priv, true},
		{"test running", ptr(mine("test", future)), priv, true},
		{"test ended", ptr(mine("test", past)), priv, false},
		{"another identity (copied)", &OfflineLicense{Domain: "other", SubDomain: "prod", SubDomainZone: "fr-1", Plan: "support", Kind: "support"}, priv, false},
		{"not signed by the key", ptr(mine("support", future)), otherKey, false},
	} {
		config.ResetHeldLicences()
		os.Remove(filepath.Join(pullDir, "license.json"))
		os.Remove(filepath.Join(pullDir, "license.sig"))
		if c.lic != nil {
			deliver(*c.lic, c.key)
		}
		newRepman().readInstanceLicence()
		if err := config.CommercialPluginsLicensed(time.Now()); (err == nil) != c.ok {
			t.Errorf("%s: licensed %v, want %v (%v)", c.name, err == nil, c.ok, err)
		}
	}
	// a licence held is not taken back when a copied licence replaces it at the next pull
	config.ResetHeldLicences()
	r := newRepman()
	deliver(mine("support", past), priv)
	r.readInstanceLicence()
	deliver(OfflineLicense{Domain: "other", SubDomain: "prod", SubDomainZone: "fr-1", Plan: "support"}, priv)
	r.readInstanceLicence()
	if err := config.CommercialPluginsLicensed(time.Now()); err != nil {
		t.Fatalf("the licence held must stay: %v", err)
	}
	if config.LicenceRefused() == "" {
		t.Fatal("the copied licence must be refused (GWARN015)")
	}
}

func ptr(l OfflineLicense) *OfflineLicense { return &l }

// A licence file refused because the instance had no identity yet is accepted once it registers:
// a refusal is never latched (review of #2530).
func TestLicenceFileAcceptedAfterRegistration(t *testing.T) {
	defer config.ResetHeldLicences()
	config.ResetHeldLicences()
	tmp := t.TempDir()
	pub, priv, _ := ed25519.GenerateKey(nil)
	pubPath := filepath.Join(tmp, "plugin-signing.pub")
	os.WriteFile(pubPath, pub, 0644)
	os.MkdirAll(filepath.Join(tmp, ".pull"), 0755)
	data, _ := json.Marshal(OfflineLicense{Domain: "acme", SubDomain: "prod", SubDomainZone: "fr-1", Plan: "support", Kind: "support"})
	os.WriteFile(filepath.Join(tmp, ".pull", "license.json"), data, 0644)
	os.WriteFile(filepath.Join(tmp, ".pull", "license.sig"), ed25519.Sign(priv, data), 0644)
	logger, _ := logtest.NewNullLogger()
	r := &ReplicationManager{Logrus: logger, Conf: &config.Config{WorkingDir: tmp, PluginSigningPublicKey: pubPath, Daemon: true}}
	r.readInstanceLicence()
	if config.CommercialPluginsLicensed(time.Now()) == nil {
		t.Fatal("no identity yet: the licence must not be held")
	}
	r.Conf.Cloud18, r.Conf.Cloud18Domain, r.Conf.Cloud18SubDomain, r.Conf.Cloud18SubDomainZone = true, "acme", "prod", "fr-1"
	r.readInstanceLicence()
	if err := config.CommercialPluginsLicensed(time.Now()); err != nil {
		t.Fatalf("registered: the same file must now be accepted: %v", err)
	}
}

// The licence plugin is held for its own identity only: one that tells another identity is not
// held; one built before the identity mode ("decode error", exit 1) is held; one that fails
// otherwise is not held and asked again (review of #2530). The commercial plugins installed are
// listed from their manifests.
func TestLicencePluginIdentity(t *testing.T) {
	defer config.ResetHeldLicences()
	tmp := t.TempDir()
	dir := filepath.Join(tmp, "plugins")
	os.MkdirAll(dir, 0755)
	logger, _ := logtest.NewNullLogger()
	r := &ReplicationManager{Logrus: logger, Conf: &config.Config{WorkingDir: tmp, Daemon: true,
		Cloud18: true, Cloud18Domain: "acme", Cloud18SubDomain: "prod", Cloud18SubDomainZone: "fr-1"}}
	for _, c := range []struct {
		name, script string
		held         bool
	}{
		{"its identity", `echo '{"uri":"acme.prod.fr-1","expiry":"2020-01-01"}'`, true},
		{"another identity", `echo '{"uri":"other.prod.fr-1","expiry":"2030-01-01"}'`, false},
		{"built before the identity mode", `echo "decode error: EOF" >&2; exit 1`, true},
		{"crashes", `echo boom >&2; exit 2`, false},
	} {
		config.ResetHeldLicences()
		r.licence.pluginSum = ""
		os.WriteFile(filepath.Join(dir, "plugin-licence"), []byte("#!/bin/sh\n"+c.script+"\n"), 0755)
		r.readLicencePlugin()
		if got := config.CommercialPluginsLicensed(time.Now()) == nil; got != c.held {
			t.Errorf("%s: held %v, want %v", c.name, got, c.held)
		}
	}
	os.WriteFile(filepath.Join(dir, "replplugin-x.manifest.json"), []byte(`{"tier":"enterprise"}`), 0644)
	os.WriteFile(filepath.Join(dir, "plugin-free.manifest.json"), []byte(`{"tier":""}`), 0644)
	r.readCommercialPlugins()
	if len(r.licence.commercial) != 1 || r.licence.commercial[0] != "replplugin-x" {
		t.Fatalf("commercial plugins %v", r.licence.commercial)
	}
}
