// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package server

import (
	"strings"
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

// Who starts a link on the Cloud18 storage: a Cloud18 user as itself; an instance admin as the
// account this replication-manager is registered with, with the credential repman keeps for it;
// any other user refused; an admin refused when the instance is not registered or keeps no
// credential.
func TestReplStreamAccountOf(t *testing.T) {
	dir := t.TempDir()
	cl := &cluster.Cluster{Conf: &config.Config{WorkingDir: dir, Cloud18: true, Cloud18GitUser: "owner@example.com", Cloud18GitPassword: "kept"}}
	if a, err := replStreamAccountOf(cl, replStreamCaller{User: "someone@example.com", Cloud18: true}); err != nil || a != "someone@example.com" {
		t.Fatalf("a Cloud18 user: %q %v", a, err)
	}
	if a, err := replStreamAccountOf(cl, replStreamCaller{User: "admin", Admin: true}); err != nil || a != "owner@example.com" {
		t.Fatalf("an instance admin, the registered account: %q %v", a, err)
	}
	if _, err := replStreamAccountOf(cl, replStreamCaller{User: "dba"}); err == nil || !strings.Contains(err.Error(), "not a Cloud18 account nor an instance admin") {
		t.Fatalf("another local user: %v", err)
	}
	unregistered := &cluster.Cluster{Conf: &config.Config{WorkingDir: t.TempDir()}}
	if _, err := replStreamAccountOf(unregistered, replStreamCaller{User: "admin", Admin: true}); err == nil {
		t.Fatal("an admin of an instance not registered to Cloud18")
	}
	nokept := &cluster.Cluster{Conf: &config.Config{WorkingDir: t.TempDir(), Cloud18: true, Cloud18GitUser: "owner@example.com"}}
	if _, err := replStreamAccountOf(nokept, replStreamCaller{User: "admin", Admin: true}); err == nil {
		t.Fatal("an admin while no credential is kept for the registered account")
	}
}
