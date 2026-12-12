// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2021 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.
// See LICENSE in this directory for the integral text.

package cluster

import (
	"github.com/signal18/replication-manager/cluster/logplugin"
	"github.com/signal18/replication-manager/utils/licence"
)

// Cloud18 licence expiry (#2309, #2525). The licence is the instance's: the server evaluates the
// best licence it holds, the signed licence file or the licence plugin, at each tick
// (server/license.go ProduceLicenceState), opens the instance's licence state and sets
// LicenseExpired on every cluster once the renewal grace has elapsed (ERR00122). The cluster
// only keeps the verdict of the licence plugin it runs (RunLogPlugins). The flag has two effects,
// both re-derived, never a shutdown or an on-disk cookie:
//   - the PASSIVE (standby) monitor's tick is paused (cluster.Run) so two un-arbitrated repman
//     never both act;
//   - the ACTIVE monitor treats arbitration as off (isActiveArbitration) so it keeps failover
//     without the lapsed external arbitrator — safe because the passive stood down.

// SetLicenseExpired records the instance's licence verdict for this cluster.
func (cluster *Cluster) SetLicenseExpired(expired bool) {
	if cluster.LicenseExpired != expired {
		cluster.LicenseExpired = expired
	}
}

// IsLicenseExpired reports whether the instance's licence renewal grace has elapsed.
func (cluster *Cluster) IsLicenseExpired() bool { return cluster.LicenseExpired }

// setLicencePluginVerdict keeps the verdict of the licence plugin's last run, from its findings:
// none is a valid licence.
func (cluster *Cluster) setLicencePluginVerdict(findings []logplugin.Finding) {
	v := licence.Verdict{Status: licence.Valid}
	for _, f := range findings {
		fv := licence.Verdict{Key: f.ErrKey, Desc: f.Description}
		switch f.ErrKey {
		case licence.KeyExpiring:
			fv.Status = licence.Expiring
		case licence.KeyGrace:
			fv.Status = licence.Grace
		case licence.KeyExpired:
			fv.Status = licence.Expired
		default:
			continue
		}
		if fv.Status > v.Status {
			v = fv
		}
	}
	cluster.licencePluginMu.Lock()
	cluster.licencePluginVerdict, cluster.licencePluginRan = v, true
	cluster.licencePluginMu.Unlock()
}

// LicencePluginVerdict is the verdict of the licence plugin's last run on this cluster; false
// when it has not run since the licence plugin was installed.
func (cluster *Cluster) LicencePluginVerdict() (licence.Verdict, bool) {
	cluster.licencePluginMu.Lock()
	defer cluster.licencePluginMu.Unlock()
	return cluster.licencePluginVerdict, cluster.licencePluginRan
}

// ClearLicencePluginVerdict forgets the licence plugin's verdict: another licence plugin was
// installed, the next run gives its own.
func (cluster *Cluster) ClearLicencePluginVerdict() {
	cluster.licencePluginMu.Lock()
	cluster.licencePluginVerdict, cluster.licencePluginRan = licence.Verdict{}, false
	cluster.licencePluginMu.Unlock()
}
