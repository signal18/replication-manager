// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/signal18/replication-manager/plugins/replication/wire"
	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/state"
)

// streamBucket is a bucket of one stream for the reset's clearing.
type streamBucket struct{ keys map[string]bool }

func (b *streamBucket) ListObjectsV2(_ context.Context, in *s3.ListObjectsV2Input, _ ...func(*s3.Options)) (*s3.ListObjectsV2Output, error) {
	var out s3.ListObjectsV2Output
	for k := range b.keys {
		if strings.HasPrefix(k, aws.ToString(in.Prefix)) {
			out.Contents = append(out.Contents, s3types.Object{Key: aws.String(k)})
		}
	}
	return &out, nil
}

func (b *streamBucket) DeleteObjects(_ context.Context, in *s3.DeleteObjectsInput, _ ...func(*s3.Options)) (*s3.DeleteObjectsOutput, error) {
	for _, o := range in.Delete.Objects {
		delete(b.keys, aws.ToString(o.Key))
	}
	return &s3.DeleteObjectsOutput{}, nil
}

// The reset clears the stream's checkpoints, manifest and markers, never the subscribers' objects
// nor another stream's.
func TestDeleteReplStreamObjects(t *testing.T) {
	root := "2/publishers/repl-mariadb-mariadb-cdc/uri/tpcc/"
	b := &streamBucket{keys: map[string]bool{
		root + "all/00000000000000000001.tar.gz": true, root + "all/00000000000000000002.tar.gz": true,
		root + "all/stream.json": true, root + "all/applied.json": true, root + "all/" + ReplStreamResetMarker: true,
		root + "all/" + wire.S3SubscribersDir + "/dev4/tpcc": true,
		root + "orders/00000000000000000001.tar.gz":          true,
	}}
	n, err := deleteReplStreamObjects(b, "repman", root+"all/")
	if err != nil || n != 5 {
		t.Fatalf("%d deleted, %v", n, err)
	}
	var left []string
	for k := range b.keys {
		left = append(left, strings.TrimPrefix(k, root))
	}
	sort.Strings(left)
	if strings.Join(left, ",") != "all/"+wire.S3SubscribersDir+"/dev4/tpcc,orders/00000000000000000001.tar.gz" {
		t.Fatalf("left %v", left)
	}
}

// A reset is asked on the reader's cluster of an S3 feed only, for a stream it reads; the pending
// request keeps the feed stopped and is named in its subscriber object until the publisher's marker
// names it.
func TestResetReplicationStreamRefusals(t *testing.T) {
	cl := &Cluster{Name: "tpcc", Conf: &config.Config{WorkingDir: t.TempDir()}}
	if _, err := cl.ResetReplicationStream("all"); !errors.Is(err, ErrReplStreamNotS3) {
		t.Fatalf("not an S3 feed: %v", err)
	}
	cl.Conf.ReplicationPluginFeedS3Provider = "cloud18"
	if _, err := cl.ResetReplicationStream("nosuch"); !errors.Is(err, ErrNoReplicationPlugin) {
		t.Fatalf("an unknown stream: %v", err)
	}
	path := filepath.Join(t.TempDir(), "feed.toml")
	if replStreamResetPending(path) != "" {
		t.Fatal("no request yet")
	}
	os.WriteFile(replStreamResetPath(path), []byte("20261130T150000.000000000Z\n"), 0640)
	if replStreamResetPending(path) != "20261130T150000.000000000Z" {
		t.Fatal("the pending request")
	}
}

// A link running as the registered account: CINF0042 with who started it while its credential is
// kept; stopped with WARN0370 when that credential is revoked, started again once a valid version
// is kept (no restart).
func TestReplStreamAccountState(t *testing.T) {
	cl := &Cluster{Name: "tpcc", Conf: &config.Config{WorkingDir: t.TempDir(), Cloud18: true, Cloud18GitUser: "owner@example.com", Cloud18GitPassword: "",
		ReplicationPluginFeedCloud18User: "owner@example.com", ReplicationPluginFeedStartedBy: "admin"}}
	cl.StateMachine = new(state.StateMachine)
	cl.StateMachine.Init()
	if !cl.replStreamAccountState("feed", true) {
		t.Fatal("no credential kept: the link must stop")
	}
	cl.Conf.Cloud18GitPassword = "rotated"
	if cl.replStreamAccountState("feed", true) {
		t.Fatal("a kept credential: the link runs")
	}
	if cl.replStreamAccountState("feed", false) {
		t.Fatal("a link switched off is not stopped by the account check")
	}
}

// A stream's subscriber objects, in its own folder or under one of its versions, are kept by a
// reset and left out of its usage; every other object is not one.
func TestIsReplSubscriberKey(t *testing.T) {
	p := "publishers/innodb/u/c/all/"
	for k, want := range map[string]bool{
		p + "subscribers/uri/cl":                                   true,
		p + "0123456789abcdef0123456789abcdef/subscribers/uri/cl":  true,
		p + "0123456789abcdef0123456789abcdef/000000000001.tar.gz": false,
		p + "current.json":                                         false,
		p + "000000000001.tar.gz":                                  false,
	} {
		if isReplSubscriberKey(p, k) != want {
			t.Errorf("%s: want %v", k, want)
		}
	}
}
