// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import "testing"

// --- MaxscaleUsesPinloki mode resolution ---

func TestMaxscaleUsesPinloki_ExplicitLegacyIgnoresImageTag(t *testing.T) {
	cluster := newTestCluster("k8stest")
	cluster.Conf.MxsMode = "legacy"
	cluster.Conf.ProvProxMaxscaleImg = "mariadb/maxscale:23.08"
	if cluster.MaxscaleUsesPinloki() {
		t.Fatalf("expected explicit legacy mode to ignore a modern-looking tag")
	}
}

func TestMaxscaleUsesPinloki_ExplicitPinlokiIgnoresImageTag(t *testing.T) {
	cluster := newTestCluster("k8stest")
	cluster.Conf.MxsMode = "pinloki"
	cluster.Conf.ProvProxMaxscaleImg = "mariadb/maxscale:2.2"
	if !cluster.MaxscaleUsesPinloki() {
		t.Fatalf("expected explicit pinloki mode to ignore a legacy-looking tag")
	}
}

func TestMaxscaleUsesPinloki_AutoDetectsCalendarVersionedTagAsPinloki(t *testing.T) {
	cluster := newTestCluster("k8stest")
	cluster.Conf.MxsMode = "auto"
	for _, tag := range []string{"mariadb/maxscale:23.08", "mariadb/maxscale:22.08", "mariadb/maxscale:25.01", "mariadb/maxscale:6.4"} {
		cluster.Conf.ProvProxMaxscaleImg = tag
		if !cluster.MaxscaleUsesPinloki() {
			t.Fatalf("expected %q to auto-detect as pinloki (calendar-versioned majors are always >= 2.5 numerically)", tag)
		}
	}
}

func TestMaxscaleUsesPinloki_AutoDetectsOldSemverTagAsLegacy(t *testing.T) {
	cluster := newTestCluster("k8stest")
	cluster.Conf.MxsMode = "auto"
	for _, tag := range []string{"mariadb/maxscale:2.2", "mariadb/maxscale:2.4", "mariadb/maxscale:1.4"} {
		cluster.Conf.ProvProxMaxscaleImg = tag
		if cluster.MaxscaleUsesPinloki() {
			t.Fatalf("expected %q to auto-detect as legacy (pre-2.5)", tag)
		}
	}
}

func TestMaxscaleUsesPinloki_AutoFallsBackToLegacyWhenTagUnparseable(t *testing.T) {
	cluster := newTestCluster("k8stest")
	cluster.Conf.MxsMode = "auto"
	for _, tag := range []string{"mariadb/maxscale:latest", "mariadb/maxscale", "myregistry.example.com:5000/mariadb/maxscale:custom-build"} {
		cluster.Conf.ProvProxMaxscaleImg = tag
		if cluster.MaxscaleUsesPinloki() {
			t.Fatalf("expected unparseable tag %q to fall back to legacy (the safe, non-breaking default)", tag)
		}
	}
}

func TestMaxscaleUsesPinloki_UnsetModeDefaultsToAutoDetection(t *testing.T) {
	cluster := newTestCluster("k8stest")
	// MxsMode left as the struct zero value (""), matching a test cluster
	// that never went through AddFlags -- must behave like "auto", not
	// silently force one choice.
	cluster.Conf.ProvProxMaxscaleImg = "mariadb/maxscale:23.08"
	if !cluster.MaxscaleUsesPinloki() {
		t.Fatalf("expected unset MxsMode to auto-detect from the image tag")
	}
	cluster.Conf.ProvProxMaxscaleImg = "mariadb/maxscale:2.2"
	if cluster.MaxscaleUsesPinloki() {
		t.Fatalf("expected unset MxsMode to auto-detect the legacy tag too")
	}
}

func TestMaxscaleUsesPinloki_RegistryPortNotMistakenForTag(t *testing.T) {
	cluster := newTestCluster("k8stest")
	cluster.Conf.MxsMode = "auto"
	// myregistry.example.com:5000/mariadb/maxscale has no tag at all (bare
	// "latest" pull) -- the ":5000" must not be parsed as if it were one.
	cluster.Conf.ProvProxMaxscaleImg = "myregistry.example.com:5000/mariadb/maxscale"
	if cluster.MaxscaleUsesPinloki() {
		t.Fatalf("expected a registry port to never be mistaken for a version tag")
	}
}
