// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/signal18/replication-manager/plugins/replication/wire"
	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/dbhelper"
	"github.com/signal18/replication-manager/utils/s3helper"
	"github.com/signal18/replication-manager/utils/state"
)

// The reset of an S3 stream from zero (CDC_S3_STREAM.md, "Restarting a stream from zero"), asked on
// the reader's cluster: the reader stops and drops its position (its files and its cdc_position
// row on the target) and asks, in its subscriber object, for the stream to be reset; the
// publisher's replication-manager, at its next pass, stops its capture of that stream, deletes
// the stream's checkpoints and markers in the bucket (never the subscribers' objects), starts its
// capture again from a new initial load, and acknowledges with the stream's reset marker. The
// reader starts again once the marker names its request: from the new initial load, never from
// an old checkpoint. The source database is only read (the new initial load's snapshot).

// ReplStreamResetMarker is the stream's object acknowledging a reset: the request it carried out.
const ReplStreamResetMarker = "reset.json"

// ReplStreamReset is the reset marker's content.
type ReplStreamReset struct {
	ID string `json:"id"`
	At string `json:"at"` // RFC 3339, when the stream was cleared
}

// replStreamAccountState keeps the states of the account a link of side (feed or publish) runs as,
// and says whether the link must stay stopped: CINF0042 "runs as <account>, started by <user>"
// while it is on; WARN0370 when it runs as the registered account and the credential repman keeps
// for it is revoked (Cloud18LoginRevoked): the link is stopped until a valid credential is back
// (read at each pass: a rotated version is picked up without a restart).
func (cluster *Cluster) replStreamAccountState(side string, enabled bool) (stop bool) {
	user, by := cluster.Conf.ReplicationPluginFeedCloud18User, cluster.Conf.ReplicationPluginFeedStartedBy
	if side == "publish" {
		user, by = cluster.Conf.ReplicationPluginPublishCloud18User, cluster.Conf.ReplicationPluginPublishStartedBy
	}
	if !enabled || strings.TrimSpace(user) == "" {
		return false
	}
	if by == "" {
		by = user
	}
	if strings.EqualFold(user, cluster.Conf.Cloud18RegisteredUser()) {
		if why := cluster.Conf.Cloud18LoginRevoked(); why != "" {
			cluster.SetState("WARN0370", state.State{ErrType: config.LvlWarn, ErrDesc: fmt.Sprintf(clusterError["WARN0370"], side, cluster.Name, user, why), ErrFrom: "REPL"})
			return true
		}
	}
	cluster.SetState("CINF0042", state.State{ErrType: config.LvlInfo, ErrDesc: fmt.Sprintf(clusterError["CINF0042"], side, cluster.Name, user, by), ErrFrom: "REPL"})
	return false
}

// ErrReplStreamNotS3 refuses a reset of a feed that does not read an S3 stream.
var ErrReplStreamNotS3 = errors.New("not an S3 stream: a feed of this cluster's own source restarts with a new seed (reinit)")

// replStreamResetPath is the reader's pending reset request of the feed TOML path: its id.
func replStreamResetPath(path string) string { return path + ".reset" }

// replStreamResetPending is the id of the reset the feed of path waits for, "" when none.
func replStreamResetPending(path string) string {
	b, err := os.ReadFile(replStreamResetPath(path))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

// ResetReplicationStream asks for the S3 stream index (all, or a table-mode index) of this
// cluster's feed to restart from zero: its reader stops and drops its position, the publisher
// clears the stream and starts a new initial load. Returns the request's id. The reader stays
// stopped until the publisher acknowledges (CINF0041).
func (cluster *Cluster) ResetReplicationStream(index string) (string, error) {
	if strings.TrimSpace(cluster.Conf.ReplicationPluginFeedS3Provider) == "" {
		return "", ErrReplStreamNotS3
	}
	if index == "" {
		index = config.ReplicationStreamAll
	}
	names, _ := cluster.replFeedIndexes()
	found := false
	for _, n := range names {
		found = found || n == index
	}
	if !found {
		return "", fmt.Errorf("%w: stream %s (the feed reads %s)", ErrNoReplicationPlugin, index, strings.Join(names, ", "))
	}
	path := cluster.replStreamTOML("feed", index)
	id := time.Now().UTC().Format("20060102T150405.000000000Z")
	// the request first: from now on the feed stays stopped (syncReplicationFeed), whatever the
	// position drop below does
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return "", err
	}
	if err := os.WriteFile(replStreamResetPath(path), []byte(id+"\n"), 0640); err != nil {
		return "", err
	}
	release := cluster.holdReplPluginAt(path)
	defer release()
	if err := os.RemoveAll(wire.CheckpointDir(path)); err != nil {
		return "", err
	}
	for _, f := range []string{wire.AppliedPath(path), wire.MergedPath(path)} {
		if err := os.Remove(f); err != nil && !os.IsNotExist(err) {
			return "", err
		}
	}
	if err := wire.WriteState(wire.StatePath(path), wire.State{RestoreDone: true}); err != nil {
		return "", err
	}
	// the position the destination keeps in its own transaction, or the new stream's checkpoints
	// would be taken as applied
	reader := strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))
	if m := cluster.GetMaster(); m != nil && m.Conn != nil {
		conn, done, err := m.cdcTargetConn(replPluginStreamAt(path))
		if err != nil {
			return "", fmt.Errorf("reset of stream %s of %s: no session out of the binlog on %s: %w", index, cluster.Name, m.URL, err)
		}
		defer done()
		q, err := dbhelper.DeleteCDCPosition(context.Background(), conn, wire.CDCSchema, wire.CDCPositionTable, reader)
		cluster.LogSQL(q, err, m.URL, "ReplStreamReset", config.LvlErr, "Reset of stream %s of %s: position of %s not dropped on %s: %s", index, cluster.Name, reader, m.URL, err)
		if err != nil {
			return "", err
		}
	} else {
		return "", fmt.Errorf("reset of stream %s of %s: no master to drop the reader's position on", index, cluster.Name)
	}
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Reset of S3 stream %s of %s requested (%s): the reader stopped, its position dropped; waiting for the publisher %s/%s", index, cluster.Name, id, cluster.Conf.ReplicationPluginFeedS3SourceUri, cluster.Conf.ReplicationPluginFeedS3SourceCluster)
	return id, nil
}

// checkReplStreamResets keeps the CINF0041 of every pending reset of the feed and, in the
// background, reads each stream's reset marker: the request it names is done, the reader starts
// again (its request file removed).
func (cluster *Cluster) checkReplStreamResets(names []string) {
	for _, index := range names {
		path := cluster.replStreamTOML("feed", index)
		id := replStreamResetPending(path)
		if id == "" {
			continue
		}
		cluster.SetState("CINF0041", state.State{ErrType: config.LvlInfo, ErrDesc: fmt.Sprintf(clusterError["CINF0041"], index, cluster.Name, id, cluster.Conf.ReplicationPluginFeedS3SourceUri+"/"+cluster.Conf.ReplicationPluginFeedS3SourceCluster), ErrFrom: "REPL"})
		if _, running := cluster.replStreamResetReading.LoadOrStore(path, true); running {
			continue
		}
		go func(path, id, index string) {
			defer cluster.replStreamResetReading.Delete(path)
			st, keys, err := cluster.replStream(false, index)
			if err != nil {
				return
			}
			got, err := readReplStreamReset(st, keys)
			if err != nil || got.ID != id {
				return
			}
			if err := os.Remove(replStreamResetPath(path)); err == nil {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Reset of S3 stream %s of %s done by the publisher at %s (%s): the reader starts from the new initial load", index, cluster.Name, got.At, id)
			}
		}(path, id, index)
	}
}

// readReplStreamReset reads the stream's reset marker; a missing one is an empty reset.
func readReplStreamReset(st wire.S3Stream, keys replStreamKeys) (ReplStreamReset, error) {
	var r ReplStreamReset
	k, err := keys()
	if err != nil {
		return r, err
	}
	client, err := s3helper.NewClient(k.AccessKey, k.SecretKey, k.SessionToken, st.Region, st.Endpoint)
	if err != nil {
		return r, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	out, err := client.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(st.Bucket), Key: aws.String(strings.Trim(st.Prefix, "/") + "/" + ReplStreamResetMarker)})
	if err != nil {
		return r, err
	}
	defer out.Body.Close()
	err = json.NewDecoder(io.LimitReader(out.Body, 4096)).Decode(&r)
	return r, err
}

// replStreamResetDonePath is the publisher's record of the last reset it carried out on the
// stream of the publish TOML path.
func replStreamResetDonePath(path string) string { return path + ".reset-done" }

// handleReplStreamResets carries out, on the publisher's side, the reset a subscriber of a
// stream asks for and this instance has not carried out yet: in the background, one at a time
// per stream.
func (cluster *Cluster) handleReplStreamResets(subs []wire.S3Subscriber) {
	for _, sub := range subs {
		if sub.Reset == "" {
			continue
		}
		index := sub.Stream
		if index == "" {
			index = config.ReplicationStreamAll
		}
		path := cluster.replStreamTOML("publish", index)
		if b, _ := os.ReadFile(replStreamResetDonePath(path)); strings.TrimSpace(string(b)) == sub.Reset {
			continue
		}
		if _, running := cluster.replStreamResetReading.LoadOrStore(path, true); running {
			continue
		}
		go func(path, index string, sub wire.S3Subscriber) {
			defer cluster.replStreamResetReading.Delete(path)
			if err := cluster.resetReplStreamPublish(path, index, sub.Reset); err != nil {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Reset of S3 stream %s of %s asked by %s/%s (%s) not done: %s", index, cluster.Name, sub.URI, sub.Cluster, sub.Reset, err)
				return
			}
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Reset of S3 stream %s of %s asked by %s/%s (%s): the stream cleared, its capture starts a new initial load", index, cluster.Name, sub.URI, sub.Cluster, sub.Reset)
		}(path, index, sub)
	}
}

// resetReplStreamPublish stops the capture of the stream, deletes its objects but the
// subscribers', drops the capture's local position so it starts a new initial load, writes the
// reset marker and records the request as done; the capture starts again at the next tick.
func (cluster *Cluster) resetReplStreamPublish(path, index, id string) error {
	st, keys, err := cluster.replStream(true, index)
	if err != nil {
		return err
	}
	release := cluster.holdReplPluginAt(path)
	defer release()
	k, err := keys()
	if err != nil {
		return err
	}
	client, err := s3helper.NewClient(k.AccessKey, k.SecretKey, k.SessionToken, st.Region, st.Endpoint)
	if err != nil {
		return err
	}
	prefix := strings.Trim(st.Prefix, "/") + "/"
	if n, err := deleteReplStreamObjects(client, st.Bucket, prefix); err != nil {
		return fmt.Errorf("%d objects deleted, then: %w", n, err)
	}
	if err := os.RemoveAll(wire.CheckpointDir(path)); err != nil {
		return err
	}
	for _, f := range []string{wire.AppliedPath(path), wire.MergedPath(path)} {
		if err := os.Remove(f); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	// no GTID, its restore done: the capture's own init, by select (syncReplStreamTOML's first start)
	if err := wire.WriteState(wire.StatePath(path), wire.State{RestoreDone: true}); err != nil {
		return err
	}
	b, _ := json.Marshal(ReplStreamReset{ID: id, At: time.Now().UTC().Format(time.RFC3339)})
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := client.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(st.Bucket), Key: aws.String(prefix + ReplStreamResetMarker), Body: bytes.NewReader(b), ContentLength: aws.Int64(int64(len(b)))}); err != nil {
		return err
	}
	return os.WriteFile(replStreamResetDonePath(path), []byte(id+"\n"), 0640)
}

// replStreamDeleteAPI is what the stream's clearing needs of an S3 client.
type replStreamDeleteAPI interface {
	ListObjectsV2(ctx context.Context, params *s3.ListObjectsV2Input, optFns ...func(*s3.Options)) (*s3.ListObjectsV2Output, error)
	DeleteObjects(ctx context.Context, params *s3.DeleteObjectsInput, optFns ...func(*s3.Options)) (*s3.DeleteObjectsOutput, error)
}

// deleteReplStreamObjects deletes every object under the stream's prefix but its subscribers'
// (prefix/subscribers/..., prefix/<version>/subscribers/...): the checkpoints of every version,
// the manifest, the applied, current and reset markers. Returns how many were deleted.
func deleteReplStreamObjects(client replStreamDeleteAPI, bucket, prefix string) (int, error) {
	deleted := 0
	var token *string
	for {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		out, err := client.ListObjectsV2(ctx, &s3.ListObjectsV2Input{Bucket: aws.String(bucket), Prefix: aws.String(prefix), ContinuationToken: token})
		cancel()
		if err != nil {
			return deleted, err
		}
		var objs []s3types.ObjectIdentifier
		for _, o := range out.Contents {
			if k := aws.ToString(o.Key); !isReplSubscriberKey(prefix, k) {
				objs = append(objs, s3types.ObjectIdentifier{Key: o.Key})
			}
		}
		if len(objs) > 0 {
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			res, err := client.DeleteObjects(ctx, &s3.DeleteObjectsInput{Bucket: aws.String(bucket), Delete: &s3types.Delete{Objects: objs, Quiet: aws.Bool(true)}})
			cancel()
			if err != nil {
				return deleted, err
			}
			if len(res.Errors) > 0 {
				return deleted, fmt.Errorf("%s: %s", aws.ToString(res.Errors[0].Key), aws.ToString(res.Errors[0].Message))
			}
			deleted += len(objs)
		}
		if !aws.ToBool(out.IsTruncated) {
			return deleted, nil
		}
		token = out.NextContinuationToken
	}
}

// isReplSubscriberKey says whether key, under a stream's prefix, is a subscriber object: in the
// stream's subscribers folder, or in one of its versions' (CDC_S3_STREAM.md: every stream object
// under its version's path).
func isReplSubscriberKey(prefix, key string) bool {
	rest := strings.TrimPrefix(key, prefix)
	if strings.HasPrefix(rest, wire.S3SubscribersDir+"/") {
		return true
	}
	_, after, ok := strings.Cut(rest, "/")
	return ok && strings.HasPrefix(after, wire.S3SubscribersDir+"/")
}
