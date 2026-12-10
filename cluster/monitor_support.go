// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"sync"
	"time"

	"github.com/signal18/replication-manager/utils/releases"
)

// monitor_support: the release support of what a monitor runs (its line, LTS, the vendor's end of
// support, the newest release of its line and of the next LTS line), from the same release table
// and image list as the databases' LTS score and rolling upgrades (utils/releases, the back
// office's repos.json harvest). An app is read by its product's flavor and version, as a server.

// supportCatalogTTL: the image list is read again at most this often (it is a file of several MB,
// refreshed daily by the back office), never per row.
const supportCatalogTTL = 10 * time.Minute

var supportCatalogCache struct {
	sync.Mutex
	cat  *releases.Catalog
	at   time.Time
	from string
}

// supportCatalog is the cluster's image catalog, cached for supportCatalogTTL; nil when it cannot
// be read (no claim is made then).
func (cluster *Cluster) supportCatalog() *releases.Catalog {
	if cluster == nil || cluster.Conf == nil {
		return nil
	}
	c := &supportCatalogCache
	c.Lock()
	defer c.Unlock()
	if c.cat != nil && c.from == cluster.Conf.ShareDir && time.Since(c.at) < supportCatalogTTL {
		return c.cat
	}
	cat, err := cluster.ImageCatalog()
	if err != nil || cat == nil {
		return c.cat
	}
	c.cat, c.at, c.from = cat, time.Now(), cluster.Conf.ShareDir
	return cat
}

// monitorSupport: the release support of a monitor's version, nil when it has no version or the
// catalog says nothing of its flavor.
func (cluster *Cluster) monitorSupport(m Monitor) *releases.Support {
	v := m.GetVersion()
	if v == nil || v.Flavor == "" {
		return nil
	}
	version := v.ToString()
	if d, ok := m.(interface{ DisplayVersion() string }); ok && d.DisplayVersion() != "" {
		version = d.DisplayVersion()
	}
	cat := cluster.supportCatalog()
	if cat == nil {
		return nil
	}
	s := cat.SupportOf(v.Flavor, version)
	if !s.Known {
		return nil
	}
	return &s
}

// applyAppsLTSScore adds the apps to the cluster's LTS score (HasLastLTS, AND over every server
// and app): a product-monitored app whose vendor publishes long-term lines passes when it runs one;
// a product without an LTS policy makes no claim.
func (cluster *Cluster) applyAppsLTSScore(score *SecurityScore) {
	for _, a := range cluster.GetAppsCopy() {
		if a == nil || cluster.engineServerOfApp(a) != nil {
			continue
		}
		if s := cluster.monitorSupport(a); s != nil && s.HasLTS {
			score.ApplyCheck("HasLastLTS", s.LTS)
		}
	}
}
