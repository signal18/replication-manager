// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package configurator

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/plugins/orchestrators"
)

// onPremiseTree is where replication-manager serves the host bootstraps from.
const onPremiseTree = "../../share/dashboard/static/configurator/onpremise"

// tagged is a configurator with the database tags tags.
func tagged(tags ...string) *Configurator {
	c := &Configurator{}
	for _, tag := range tags {
		c.AddTag(TypeDB, tag)
	}
	return c
}

// Every host bootstrap the tree holds is selected, for today's tags, at exactly the path
// HostBootstrapPath gave (debian by default, redhat with rpm, package/linux with package, package
// over rpm), on-premise (DeliveryNone), on a VM (DeliveryPackages) and when the orchestrator does not
// say; each selected directory holds a bootstrap.
func TestSelectDeliveryHostBootstraps(t *testing.T) {
	cases := []struct {
		tags    []string
		product Product
		want    string
	}{
		{nil, ProductMariaDB, "repository/debian/mariadb"},
		{nil, ProductMySQL, "repository/debian/mysql"},
		{nil, ProductProxySQL, "repository/debian/proxysql"},
		{nil, ProductHaproxy, "repository/debian/haproxy"},
		{[]string{"rpm"}, ProductMariaDB, "repository/redhat/mariadb"},
		{[]string{"rpm"}, ProductProxySQL, "repository/redhat/proxysql"},
		{[]string{"rpm"}, ProductHaproxy, "repository/redhat/haproxy"},
		{[]string{"package"}, ProductMariaDB, "package/linux/mariadb"},
		{[]string{"package"}, ProductProxySQL, "package/linux/proxysql"},
		{[]string{"package"}, ProductHaproxy, "package/linux/haproxy"},
		{[]string{"rpm", "package"}, ProductMariaDB, "package/linux/mariadb"},
		{[]string{"rpm", "package"}, ProductHaproxy, "package/linux/haproxy"},
	}
	for _, kind := range []orchestrators.DeliveryKind{"", orchestrators.DeliveryNone, orchestrators.DeliveryPackages} {
		for _, c := range cases {
			got, err := SelectDelivery(tagged(c.tags...).HostDelivery(c.product, kind))
			if err != nil || got != c.want {
				t.Errorf("%q %v %s: %q (%v), want %q", kind, c.tags, c.product, got, err, c.want)
				continue
			}
			if _, err := os.Stat(filepath.Join(onPremiseTree, got, "bootstrap")); err != nil {
				t.Errorf("%s: %s", got, err)
			}
		}
	}
	// the orchestrator's binary package wins over the tags
	if got, err := SelectDelivery(tagged("rpm").HostDelivery(ProductHaproxy, orchestrators.DeliveryTarball)); err != nil || got != "package/linux/haproxy" {
		t.Errorf("tarball: %q (%v)", got, err)
	}
	// an OS family the orchestrator tells wins over the default
	if got, err := SelectDelivery(DeliveryRequest{Product: ProductProxySQL, Kind: orchestrators.DeliveryPackages, OsFamily: OsFamilyRedhat}); err != nil || got != "repository/redhat/proxysql" {
		t.Errorf("redhat told: %q (%v)", got, err)
	}
}

// Every directory of the tree is in the selection's table, and every entry of the table is in the
// tree: an artefact added or removed is selected, or refused, the same day.
func TestSelectDeliveryTableMatchesTree(t *testing.T) {
	seen := map[string]bool{}
	for dir, products := range hostArtefacts {
		for _, p := range products {
			seen[dir+"/"+string(p)] = true
			if _, err := os.Stat(filepath.Join(onPremiseTree, dir, string(p), "bootstrap")); err != nil {
				t.Errorf("table entry without a bootstrap: %s", err)
			}
		}
	}
	matches, err := filepath.Glob(filepath.Join(onPremiseTree, "*", "*", "*", "bootstrap"))
	if err != nil || len(matches) == 0 {
		t.Fatalf("no bootstrap under %s (%v)", onPremiseTree, err)
	}
	for _, m := range matches {
		rel, _ := filepath.Rel(onPremiseTree, filepath.Dir(m))
		if !seen[filepath.ToSlash(rel)] {
			t.Errorf("bootstrap %s is not in the selection's table", rel)
		}
	}
}

// A product without a host bootstrap (an app, MySQL outside debian) and a delivery that is not a
// host one are ErrNotDelivered, never a path.
func TestSelectDeliveryNotDelivered(t *testing.T) {
	for _, r := range []DeliveryRequest{
		tagged().HostDelivery(Product("redis"), orchestrators.DeliveryNone),
		tagged("package").HostDelivery(Product("memcached"), orchestrators.DeliveryPackages),
		tagged("rpm").HostDelivery(ProductMySQL, orchestrators.DeliveryNone),
		{Product: ProductMariaDB, Kind: orchestrators.DeliveryImage},
		{Product: ProductMariaDB, Kind: orchestrators.DeliverySoftwareRelease},
	} {
		if got, err := SelectDelivery(r); !errors.Is(err, ErrNotDelivered) || got != "" {
			t.Errorf("%+v: %q (%v), want ErrNotDelivered", r, got, err)
		}
	}
}

// The start and upgrade scripts keep today's URLs: rpm over package (the bootstrap the reverse),
// the setting first.
func TestDBScriptURLs(t *testing.T) {
	root := "/usr/share/replication-manager/dashboard"
	cases := []struct {
		tags          []string
		start, upgrde string
	}{
		{nil, "repository/debian/mariadb/start", "repository/debian/mariadb/upgrade"},
		{[]string{"rpm"}, "repository/redhat/mariadb/start", "repository/redhat/mariadb/upgrade"},
		{[]string{"package"}, "package/linux/mariadb/start", "package/linux/mariadb/upgrade"},
		{[]string{"rpm", "package"}, "repository/redhat/mariadb/start", "repository/redhat/mariadb/upgrade"},
	}
	for _, c := range cases {
		cf := tagged(c.tags...)
		cf.ClusterConfig = config.Config{HttpRoot: root}
		if got, want := cf.GetSshStartDBScript(), root+"/static/configurator/onpremise/"+c.start; got != want {
			t.Errorf("start %v: %q, want %q", c.tags, got, want)
		}
		if got, want := cf.GetSshUpgradeDBScript(), root+"/static/configurator/onpremise/"+c.upgrde; got != want {
			t.Errorf("upgrade %v: %q, want %q", c.tags, got, want)
		}
	}
	cf := tagged("rpm")
	cf.ClusterConfig = config.Config{HttpRoot: root, OnPremiseSSHStartDbScript: "/my/start", OnPremiseSSHUpgradeDbScript: "/my/upgrade"}
	if cf.GetSshStartDBScript() != "/my/start" || cf.GetSshUpgradeDBScript() != "/my/upgrade" {
		t.Error("the settings must win")
	}
}
