// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package repmanmcp

import (
	"strings"
	"testing"

	"github.com/signal18/replication-manager/config"
)

// list-cluster-s3-providers: name, mode, endpoint (the app's host:port in app mode), bucket and
// region; never a key.
func TestS3ProviderViewsNoKeys(t *testing.T) {
	views := s3ProviderViews([]config.S3Provider{
		{Name: "store", ProviderSource: config.S3ProviderSourceCustom, Endpoint: "https://s3.example.com", Region: "eu", Bucket: "cdc", AccessKey: "AKIDEXAMPLE", SecretKey: "s3cr3t-value"},
		{Name: "app", ProviderSource: config.S3ProviderSourceApp, ProviderApp: "minio1:9000", Bucket: "data"},
	})
	if len(views) != 2 || views[0].Mode != "custom" || views[0].Bucket != "cdc" || views[1].Endpoint != "minio1:9000" || views[1].Mode != "app" {
		t.Fatalf("got %+v", views)
	}
	out := toJSON(views)
	if strings.Contains(out, "AKIDEXAMPLE") || strings.Contains(out, "s3cr3t-value") {
		t.Fatalf("a key is in the answer: %s", out)
	}
	if _, ok := toolACLPaths["list-cluster-s3-providers"]; !ok {
		t.Fatal("the tool needs its ACL path")
	}
}
