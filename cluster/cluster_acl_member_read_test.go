// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2021 SIGNAL18 CLOUD SAS
// Author: Stephane Varoqui  <svaroqui@gmail.com>
// License: GNU General Public License, version 3. Redistribution/Reuse of this code is permitted under the GNU v3 license, as an additional term ALL code must carry the original Author(s) credit in comment form.
// See LICENSE in this directory for the integral text.

package cluster

import "testing"

// The member reads are exact shapes: an action, a log type, another cluster or a longer path
// under the same prefix keeps its own rule.
func TestIsMemberReadURL(t *testing.T) {
	for url, want := range map[string]bool{
		"/api/clusters/c2/topology/servers":                      true,
		"/api/clusters/c2/topology/servers/count":                true,
		"/api/clusters/c2/topology/rows":                         true,
		"/api/clusters/c2/topology/slaves/index/1":               true,
		"/api/clusters/c2/topology/slaves/index/1/attr/url":      true,
		"/api/clusters/c2/topology/state/Master":                 true,
		"/api/clusters/c2/topology/state/Master/count":           true,
		"/api/clusters/c2/topology/state/Master/index/0":         true,
		"/api/clusters/c2/topology/state/Master/index/0/attr/ip": true,
		"/api/clusters/c2/servers/db1":                           true,
		"/api/clusters/c2/servers/db1/attr/url":                  true,
		"/api/clusters/c2/proxies/px1":                           true,
		"/api/clusters/c2/apps/app1":                             true,
		"/api/clusters/c2/apps/app1/deployment":                  true,
		"/api/clusters/c2/tags":                                  true,
		"/api/clusters/c2/graphite-filterlist":                   true,

		"/api/clusters/c2":                                   false,
		"/api/clusters/c22/topology/servers":                 false,
		"/api/clusters/c1/topology/servers":                  false,
		"/api/clusters/c2/topology/logs/sysbench":            false,
		"/api/clusters/c2/topology/http-logs/x":              false,
		"/api/clusters/c2/servers/db1/3306":                  false,
		"/api/clusters/c2/servers/db1/actions/stop":          false,
		"/api/clusters/c2/servers/db1/lost-events":           false,
		"/api/clusters/c2/servers/db1/3306/dbu":              false,
		"/api/clusters/c2/servers/db1/attr/url/x":            false,
		"/api/clusters/c2/proxies/px1/actions/stop":          false,
		"/api/clusters/c2/apps/app1/deployment/x":            false,
		"/api/clusters/c2/apps/app1/actions/stop":            false,
		"/api/clusters/c2/topology/slaves/index/1/actions":   false,
		"/api/clusters/c2/topology/state/Master/index":       false,
		"/api/clusters/c2/servers//attr/url":                 false,
		"/api/clusters/c2/certificates":                      false,
		"/api/clusters/c2/settings/actions/reload":           false,
		"/api/clusters/c2/topology/state/Master/index/0/x/y": false,
	} {
		if got := isMemberReadURL("c2", url); got != want {
			t.Errorf("isMemberReadURL(%s) = %v, want %v", url, got, want)
		}
	}
}
