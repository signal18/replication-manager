// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"context"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/signal18/replication-manager/cluster/replplugin/wire"
	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/s3helper"
)

// ReplicationStreamUsage is a stream in the bucket: its checkpoints (the objects but the
// subscribers' and the markers), their bytes, against its cap; counted by replication-manager with
// the keys it holds for the stream, in the background, at most every replStreamUsageEvery.
type ReplicationStreamUsage struct {
	Objects int64  `json:"objects"`
	Bytes   int64  `json:"bytes"`
	At      string `json:"at"` // RFC 3339, when counted
	Error   string `json:"error,omitempty"`
	// CapBytes, CapAgeSeconds: the stream's cap (publish only: its source's binary log budget and
	// expiry, replStreamCapOf); 0 none
	CapBytes      int64 `json:"capBytes,omitempty"`
	CapAgeSeconds int64 `json:"capAgeSeconds,omitempty"`
}

const (
	replStreamUsageEvery = 5 * time.Minute
	// replStreamUsageMaxObjects bounds one count (F4): a stream past it is reported counted so far
	replStreamUsageMaxObjects = 100000
)

type replStreamUsageEntry struct {
	mu      sync.Mutex
	usage   *ReplicationStreamUsage
	at      time.Time
	running bool
}

// replStreamUsageOf is the last count of the stream of the TOML path (nil before the first), a
// new count started in the background when the last one is older than replStreamUsageEvery.
func (cluster *Cluster) replStreamUsageOf(side, path string) *ReplicationStreamUsage {
	v, _ := cluster.replStreamUsage.LoadOrStore(path, &replStreamUsageEntry{})
	e := v.(*replStreamUsageEntry)
	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.running && time.Since(e.at) >= replStreamUsageEvery {
		e.running = true
		go func() {
			u := cluster.countReplStream(side, path)
			e.mu.Lock()
			e.usage, e.at, e.running = u, time.Now(), false
			e.mu.Unlock()
		}()
	}
	if e.usage == nil {
		return nil
	}
	u := *e.usage
	return &u
}

// countReplStream lists the stream's prefix with the stream's keys and counts its checkpoints.
func (cluster *Cluster) countReplStream(side, path string) *ReplicationStreamUsage {
	u := &ReplicationStreamUsage{At: time.Now().UTC().Format(time.RFC3339)}
	if side == "publish" {
		c := replStreamCapOf(cluster.GetMaster())
		u.CapBytes, u.CapAgeSeconds = c.MaxBytes, c.MaxAgeSeconds
	}
	index := replStreamIndexOfPath(side, path)
	st, keys, err := cluster.replStream(side == "publish", index)
	if err != nil {
		u.Error = err.Error()
		return u
	}
	k, err := keys()
	if err != nil {
		u.Error = err.Error()
		return u
	}
	client, err := s3helper.NewClient(k.AccessKey, k.SecretKey, k.SessionToken, st.Region, st.Endpoint)
	if err != nil {
		u.Error = err.Error()
		return u
	}
	prefix := strings.Trim(st.Prefix, "/") + "/"
	skip := prefix + wire.S3SubscribersDir + "/"
	var token *string
	for u.Objects < replStreamUsageMaxObjects {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		out, err := client.ListObjectsV2(ctx, &s3.ListObjectsV2Input{Bucket: aws.String(st.Bucket), Prefix: aws.String(prefix), ContinuationToken: token})
		cancel()
		if err != nil {
			u.Error = err.Error()
			return u
		}
		for _, o := range out.Contents {
			key := aws.ToString(o.Key)
			if strings.HasPrefix(key, skip) || !strings.HasSuffix(key, ".tar.gz") {
				continue
			}
			u.Objects++
			u.Bytes += aws.ToInt64(o.Size)
		}
		if !aws.ToBool(out.IsTruncated) {
			break
		}
		token = out.NextContinuationToken
	}
	return u
}

// replStreamIndexOfPath is the index stream of a publish or feed TOML: all, or <index> of
// <side>-<index>.toml.
func replStreamIndexOfPath(side, path string) string {
	base := strings.TrimSuffix(path[strings.LastIndex(path, "/")+1:], ".toml")
	if i := strings.TrimPrefix(base, side+"-"); i != base && i != "" {
		return i
	}
	return config.ReplicationStreamAll
}
