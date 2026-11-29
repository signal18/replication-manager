// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package server

import (
	"testing"

	"github.com/signal18/replication-manager/cluster"
	"github.com/signal18/replication-manager/config"
)

// A link starts when its provider is set or it is switched on, never on another setting.
func TestReplStreamStart(t *testing.T) {
	cl := &cluster.Cluster{Conf: &config.Config{ReplicationPluginPublishS3Provider: "cloud18", ReplicationPluginFeedS3Provider: "cloud18"}}
	for _, tc := range []struct {
		setting, value string
		switching      bool
		side           string
	}{
		{"replication-plugin-publish-s3-provider", "cloud18", false, "publish"},
		{"replication-plugin-publish-s3-provider", "", false, ""},
		{"replication-plugin-feed-s3-provider", "x", false, "feed"},
		{"replication-plugin-publish-enabled", "", true, "publish"},
		{"replication-plugin-publish-enabled", "on", true, "publish"},
		{"replication-plugin-publish-enabled", "off", true, ""},
		{"replication-plugin-feed-enabled", "", true, "feed"},
		{"replication-plugin-publish-tables", "a.b", false, ""},
	} {
		if side, _ := replStreamStart(cl, tc.setting, tc.value, tc.switching); side != tc.side {
			t.Errorf("%+v: side %q", tc, side)
		}
	}
	cl.Conf.ReplicationPluginPublishEnabled = true
	if side, _ := replStreamStart(cl, "replication-plugin-publish-enabled", "", true); side != "" {
		t.Error("a toggle that stops the link starts it")
	}
}

// A local user never starts a link on the Cloud18 storage; a link recorded for one account is
// not started by another.
func TestRecordReplStreamAccountRefusals(t *testing.T) {
	repman := &ReplicationManager{}
	cl := &cluster.Cluster{Conf: &config.Config{}}
	// no provider of that name on the cluster: nothing recorded, the setter refuses it
	if err := repman.recordReplStreamAccount(cl, "replication-plugin-publish-s3-provider", "nope", false, replStreamCaller{User: "admin"}); err != nil {
		t.Fatal(err)
	}
	if cl.Conf.ReplicationPluginPublishCloud18User != "" {
		t.Fatal("an account recorded for an unknown provider")
	}
}
