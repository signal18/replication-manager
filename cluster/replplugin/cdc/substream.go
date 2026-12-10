// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cdc

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

// A version's sub-stream (CDC_S3_STREAM.md, "The build and the reload of an index: versions"):
// the init parts of a reload and the catch-up deltas of its second binlog cursor travel in a
// stream of their own, beside the live one (<stream>/v-<uuid>/: a directory of the local queue,
// a prefix of the S3 stream), so the live stream is never held back by a build. Its reader writes
// the switch into it (a mark), its publisher then stops its cursor and removes it whole.

// SubStreamer is a transport that holds sub-streams.
type SubStreamer interface {
	// Sub is the sub-stream name of this stream, a transport of its own with the same bound
	Sub(name string) (Transport, error)
	// Remove deletes the whole stream: its checkpoints and its marks
	Remove() error
	// PutMark writes the mark name (a JSON value) into the stream; Mark reads it, false when
	// it was never written
	PutMark(name string, v any) error
	Mark(name string, v any) (bool, error)
	// RemoveMark deletes the mark name (none: nothing to do)
	RemoveMark(name string) error
}

// VersionSubStream is the name of the path of version uuid under its stream's root: the UUID.
func VersionSubStream(uuid string) string { return uuid }

// VersionSwitchedMark is the mark the reader writes into a version's sub-stream once the version
// is switched in: its publisher stops the version's cursor and removes the sub-stream.
const VersionSwitchedMark = "switched.json"

// VersionAbandonedMark is the mark the reader writes into a version's sub-stream when it dropped
// the version (a stop of the reader interrupted its build: never resumed): its publisher's next
// write into the path is refused, the build fails, is aborted and built again from scratch.
const VersionAbandonedMark = "abandoned.json"

// versionAbandoned is the content of VersionAbandonedMark.
type versionAbandoned struct {
	UUID   string `json:"uuid"`
	Reason string `json:"reason"`
	At     string `json:"at"`
}

// abandonedReason is the reason of tr's abandon mark, "" when its reader did not abandon it.
func abandonedReason(tr Transport) string {
	ss, ok := tr.(SubStreamer)
	if !ok {
		return ""
	}
	var ab versionAbandoned
	if found, err := ss.Mark(VersionAbandonedMark, &ab); err != nil || !found {
		return ""
	}
	return fmt.Sprintf("its reader dropped version %s: %s", ab.UUID, ab.Reason)
}

// subName refuses a name that is not one path element.
func subName(name string) error {
	if name == "" || name == "." || name == ".." || strings.ContainsAny(name, "/\\") {
		return fmt.Errorf("sub-stream %q: one path element", name)
	}
	return nil
}

func (w *diskQueue) Sub(name string) (Transport, error) {
	if err := subName(name); err != nil {
		return nil, err
	}
	return &diskQueue{dir: filepath.Join(w.dir, name), maxPending: w.maxPending}, nil
}

func (w *diskQueue) Remove() error { return os.RemoveAll(w.dir) }

func (w *diskQueue) PutMark(name string, v any) error {
	if err := subName(name); err != nil {
		return err
	}
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(w.dir, 0750); err != nil {
		return err
	}
	path := filepath.Join(w.dir, name)
	if err := os.WriteFile(path+".tmp", b, 0640); err != nil {
		return err
	}
	return os.Rename(path+".tmp", path)
}

func (w *diskQueue) RemoveMark(name string) error {
	if err := subName(name); err != nil {
		return err
	}
	if err := os.Remove(filepath.Join(w.dir, name)); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

func (w *diskQueue) Mark(name string, v any) (bool, error) {
	if err := subName(name); err != nil {
		return false, err
	}
	b, err := os.ReadFile(filepath.Join(w.dir, name))
	if os.IsNotExist(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, json.Unmarshal(b, v)
}

func (q *S3Queue) Sub(name string) (Transport, error) {
	if err := subName(name); err != nil {
		return nil, err
	}
	s := newS3Queue(q.client, q.bucket, q.key(name), q.maxPending)
	s.partSize, s.poll, s.timeout, s.now = q.partSize, q.poll, q.timeout, q.now
	return s, nil
}

// Remove deletes every object under the stream's prefix (its checkpoints, its marks, a deeper
// stream's too); the prefix of a stream at the bucket's root is never removed whole.
func (q *S3Queue) Remove() error {
	if q.prefix == "" {
		return fmt.Errorf("S3 transport: a stream at the bucket's root is never removed whole")
	}
	pfx := q.key("")
	var token *string
	for {
		ctx, cancel := q.ctx()
		out, err := q.client.ListObjectsV2(ctx, &s3.ListObjectsV2Input{Bucket: aws.String(q.bucket), Prefix: aws.String(pfx), ContinuationToken: token})
		cancel()
		if err != nil {
			return err
		}
		for _, o := range out.Contents {
			ctx, cancel := q.ctx()
			_, err := q.client.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String(q.bucket), Key: o.Key})
			cancel()
			if err != nil && !isNotFound(err) {
				return err
			}
		}
		if !aws.ToBool(out.IsTruncated) || out.NextContinuationToken == nil {
			return nil
		}
		token = out.NextContinuationToken
	}
}

func (q *S3Queue) PutMark(name string, v any) error {
	if err := subName(name); err != nil {
		return err
	}
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	ctx, cancel := q.ctx()
	defer cancel()
	if _, err := q.client.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(q.bucket), Key: aws.String(q.key(name)), Body: bytes.NewReader(b), ContentLength: aws.Int64(int64(len(b)))}); err != nil {
		return fmt.Errorf("S3 transport: %s: %w", name, err)
	}
	return nil
}

func (q *S3Queue) RemoveMark(name string) error {
	if err := subName(name); err != nil {
		return err
	}
	ctx, cancel := q.ctx()
	defer cancel()
	if _, err := q.client.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String(q.bucket), Key: aws.String(q.key(name))}); err != nil && !isNotFound(err) {
		return fmt.Errorf("S3 transport: %s: %w", name, err)
	}
	return nil
}

func (q *S3Queue) Mark(name string, v any) (bool, error) {
	if err := subName(name); err != nil {
		return false, err
	}
	ctx, cancel := q.ctx()
	defer cancel()
	out, err := q.client.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(q.bucket), Key: aws.String(q.key(name))})
	if err != nil {
		if isNotFound(err) {
			return false, nil
		}
		return false, fmt.Errorf("S3 transport: %s: %w", name, err)
	}
	defer out.Body.Close()
	return true, json.NewDecoder(io.LimitReader(out.Body, 1<<16)).Decode(v)
}

// versionSub is the sub-stream of version uuid on tr, an error when tr holds none.
func versionSub(tr Transport, uuid string) (Transport, error) {
	ss, ok := tr.(SubStreamer)
	if !ok {
		return nil, fmt.Errorf("the transport holds no version sub-stream")
	}
	return ss.Sub(VersionSubStream(uuid))
}

// versionSwitched is the mark of a switched version: the GTID it was switched at.
type versionSwitched struct {
	UUID string `json:"uuid"`
	GTID string `json:"gtid"`
	// Seq: the checkpoint of the version's path its reader had applied at the switch
	Seq int64  `json:"seq,omitempty"`
	At  string `json:"at"`
}
