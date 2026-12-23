// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cdc

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
	"github.com/signal18/replication-manager/plugins/replication/wire"
	"github.com/signal18/replication-manager/utils/s3helper"
)

// The S3 transport (CDC_CORE.md "The stream and its transport"): the stream of one link is one
// prefix of a bucket, each element the object <prefix>/<wire.CheckpointName(seq)>, so the
// capture on one replication-manager and the apply on another, which cannot reach each other,
// exchange the checkpoints through the bucket only.
//
//   - A checkpoint is buffered in memory up to one part (s3PartSize): smaller, it is one
//     PutObject at Close; larger, a multipart upload completed at Close. S3 makes an object
//     visible only once its PutObject or CompleteMultipartUpload succeeds: a partial upload is
//     never listed. Abort, or any failure, aborts the multipart upload (no orphan parts). The
//     memory of a stream is one part, whatever the checkpoint's size: no local spool (T18).
//   - Create waits while the checkpoints of the prefix take more than the bound (the capture
//     pauses, F3: never a dropped change).
//   - Ack writes the marker <prefix>/applied.json (the last sequence applied), then deletes
//     the checkpoint: the bucket keeps what waits to be applied, nothing more (F4). The marker
//     is what the capture numbers past after a restart (LastSeq): the apply's own applied.json
//     is on the other replication-manager.

// s3PartSize is the part of a multipart upload, and the most a stream holds in memory (S3's
// smallest part is 5 MiB).
const s3PartSize = 8 << 20

// S3AppliedMarker is the object, under the prefix, that holds the last sequence applied.
const S3AppliedMarker = "applied.json"

// s3API is the part of the S3 client the transport uses (a fake in the tests).
type s3API interface {
	PutObject(ctx context.Context, in *s3.PutObjectInput, opts ...func(*s3.Options)) (*s3.PutObjectOutput, error)
	GetObject(ctx context.Context, in *s3.GetObjectInput, opts ...func(*s3.Options)) (*s3.GetObjectOutput, error)
	DeleteObject(ctx context.Context, in *s3.DeleteObjectInput, opts ...func(*s3.Options)) (*s3.DeleteObjectOutput, error)
	ListObjectsV2(ctx context.Context, in *s3.ListObjectsV2Input, opts ...func(*s3.Options)) (*s3.ListObjectsV2Output, error)
	CreateMultipartUpload(ctx context.Context, in *s3.CreateMultipartUploadInput, opts ...func(*s3.Options)) (*s3.CreateMultipartUploadOutput, error)
	UploadPart(ctx context.Context, in *s3.UploadPartInput, opts ...func(*s3.Options)) (*s3.UploadPartOutput, error)
	CompleteMultipartUpload(ctx context.Context, in *s3.CompleteMultipartUploadInput, opts ...func(*s3.Options)) (*s3.CompleteMultipartUploadOutput, error)
	AbortMultipartUpload(ctx context.Context, in *s3.AbortMultipartUploadInput, opts ...func(*s3.Options)) (*s3.AbortMultipartUploadOutput, error)
}

// S3Queue is the S3 transport of one stream: bucket, prefix (no leading or trailing slash).
type S3Queue struct {
	client     s3API
	bucket     string
	prefix     string
	maxPending int64
	partSize   int
	poll       time.Duration
	timeout    time.Duration
	paused     func(pending int64) // as diskQueue's: told while Create waits, 0 when it ends
	// cap: the stream's cap (InputStreamCap), nil until replication-manager sends it
	cap atomic.Pointer[wire.StreamCap]
	now func() time.Time
}

// SetCap sets the stream's cap: from then on the publisher deletes past it instead of pausing.
func (q *S3Queue) SetCap(c wire.StreamCap) {
	if c.MaxBytes <= 0 && c.MaxAgeSeconds <= 0 {
		q.cap.Store(nil)
		return
	}
	q.cap.Store(&c)
}

// S3Keys are the stream's keys, renewed while the plugin runs (InputS3Credentials frames on
// its stdin: a storage reached with the Cloud18 SSO gives keys of an hour). The S3 client asks
// them at each request.
type S3Keys struct {
	v atomic.Pointer[aws.Credentials]
}

// Set replaces the keys.
func (k *S3Keys) Set(c wire.S3Credentials) {
	k.v.Store(&aws.Credentials{AccessKeyID: c.AccessKey, SecretAccessKey: c.SecretKey, SessionToken: c.SessionToken, Source: "replication-manager"})
}

// Retrieve is aws.CredentialsProvider.
func (k *S3Keys) Retrieve(context.Context) (aws.Credentials, error) {
	c := k.v.Load()
	if c == nil || c.AccessKeyID == "" || c.SecretAccessKey == "" {
		return aws.Credentials{}, fmt.Errorf("S3 transport: no keys")
	}
	return *c, nil
}

// S3KeysFromEnv are the keys of the plugin's environment.
func S3KeysFromEnv() *S3Keys {
	k := &S3Keys{}
	k.Set(wire.S3Credentials{AccessKey: os.Getenv(wire.EnvS3AccessKey), SecretKey: os.Getenv(wire.EnvS3SecretKey), SessionToken: os.Getenv(wire.EnvS3SessionToken)})
	return k
}

// NewS3Queue opens the stream st with keys, bounded at maxPending bytes; the bucket made when
// missing when st says so (s3helper.EnsureBucket).
func NewS3Queue(st wire.S3Stream, keys *S3Keys, maxPending int64) (*S3Queue, error) {
	if strings.TrimSpace(st.Bucket) == "" {
		return nil, fmt.Errorf("S3 transport: no bucket")
	}
	if _, err := keys.Retrieve(context.Background()); err != nil {
		return nil, err
	}
	client := s3helper.NewUploadClientWith(keys, st.Region, st.Endpoint)
	if st.EnsureBucket {
		if _, err := s3helper.EnsureBucket(client, st.Bucket); err != nil {
			return nil, fmt.Errorf("S3 transport: bucket %s: %w", st.Bucket, err)
		}
	}
	return newS3Queue(client, st.Bucket, st.Prefix, maxPending), nil
}

func newS3Queue(client s3API, bucket, prefix string, maxPending int64) *S3Queue {
	return &S3Queue{client: client, bucket: bucket, prefix: strings.Trim(prefix, "/"), maxPending: maxPending,
		partSize: s3PartSize, poll: time.Second, timeout: s3helper.UploadPartTimeout, now: time.Now}
}

func (q *S3Queue) key(name string) string {
	if q.prefix == "" {
		return name
	}
	return q.prefix + "/" + name
}

func (q *S3Queue) ctx() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), q.timeout)
}

// list is every checkpoint of the prefix with its size, in order.
func (q *S3Queue) list() ([]int64, map[int64]int64, error) {
	seqs, sizes, _, err := q.listTimes()
	return seqs, sizes, err
}

// listTimes is list with each checkpoint's time (when its upload completed).
func (q *S3Queue) listTimes() ([]int64, map[int64]int64, map[int64]time.Time, error) {
	sizes := map[int64]int64{}
	times := map[int64]time.Time{}
	var token *string
	pfx := q.key("")
	for {
		ctx, cancel := q.ctx()
		out, err := q.client.ListObjectsV2(ctx, &s3.ListObjectsV2Input{Bucket: aws.String(q.bucket), Prefix: aws.String(pfx), ContinuationToken: token})
		cancel()
		if err != nil {
			return nil, nil, nil, err
		}
		for _, o := range out.Contents {
			name := strings.TrimPrefix(aws.ToString(o.Key), pfx)
			if strings.Contains(name, "/") {
				continue // another stream below this prefix
			}
			if seq, ok := wire.ParseCheckpointName(name); ok {
				sizes[seq] = aws.ToInt64(o.Size)
				times[seq] = aws.ToTime(o.LastModified)
			}
		}
		if !aws.ToBool(out.IsTruncated) || out.NextContinuationToken == nil {
			break
		}
		token = out.NextContinuationToken
	}
	seqs := make([]int64, 0, len(sizes))
	for s := range sizes {
		seqs = append(seqs, s)
	}
	sort.Slice(seqs, func(i, j int) bool { return seqs[i] < seqs[j] })
	return seqs, sizes, times, nil
}

func (q *S3Queue) pendingBytes() (int64, error) {
	_, sizes, err := q.list()
	var n int64
	for _, s := range sizes {
		n += s
	}
	return n, err
}

// purgeOverCap deletes the oldest checkpoints, whole, while the stream is past its cap: more
// bytes than MaxBytes, or a checkpoint older than MaxAgeSeconds. The newest is always kept (a
// binary log purge never removes the current file). A reader behind a deleted checkpoint meets
// the continuity check (needs reseed); the deletions are counted (StreamPurged). It returns how
// many it deleted.
func (q *S3Queue) purgeOverCap(c wire.StreamCap) (int, error) {
	seqs, sizes, times, err := q.listTimes()
	if err != nil {
		return 0, err
	}
	var total int64
	for _, s := range sizes {
		total += s
	}
	now := q.now()
	deleted := 0
	for i := 0; i < len(seqs)-1; i++ {
		seq := seqs[i]
		overSize := c.MaxBytes > 0 && total > c.MaxBytes
		overAge := c.MaxAgeSeconds > 0 && !times[seq].IsZero() && now.Sub(times[seq]) > time.Duration(c.MaxAgeSeconds)*time.Second
		if !overSize && !overAge {
			break
		}
		if err := q.DeleteCheckpoint(seq); err != nil {
			return deleted, fmt.Errorf("past the stream's cap: %w", err)
		}
		total -= sizes[seq]
		deleted++
		streamPurged.Add(1)
	}
	return deleted, nil
}

// waitRoom, with a cap (a publisher with a separate reader, CDC_S3_STREAM.md): the oldest
// checkpoints past the cap are deleted and the capture goes on, as a master never waits for a
// replica. Without one, it waits while the prefix holds more than the bound. A listing that
// fails counts as no room (the bound is never passed blind): the capture stays paused and
// tries again.
func (q *S3Queue) waitRoom() error {
	start := time.Now()
	defer func() { stages.add(stageRoomWait, time.Since(start)) }()
	if why := abandonedReason(q); why != "" {
		return errors.New(why) // a version path its reader dropped: never written again
	}
	if c := q.cap.Load(); c != nil {
		if _, err := q.purgeOverCap(*c); err == nil {
			return nil
		}
		// the cap could not be applied: the bound below still holds, never passed blind
	}
	for waited := false; ; waited = true {
		p, err := q.pendingBytes()
		if err == nil && p <= q.maxPending && !q.overInFlight() {
			if waited && q.paused != nil {
				q.paused(0)
			}
			return nil
		}
		if waited {
			if why := abandonedReason(q); why != "" {
				if q.paused != nil {
					q.paused(0)
				}
				return errors.New(why)
			}
		}
		if err != nil {
			p = q.maxPending + 1
		}
		if q.paused != nil {
			q.paused(p)
		}
		time.Sleep(q.poll)
	}
}

// overInFlight: the checkpoints not applied reach the count its reader takes in flight (its
// InFlightMark; none or unreadable: no bound but the bytes).
func (q *S3Queue) overInFlight() bool {
	var f wire.InFlight
	if found, err := q.Mark(wire.InFlightMark, &f); err != nil || !found || f.N <= 0 {
		return false
	}
	seqs, _, err := q.list()
	return err == nil && len(seqs) >= aheadOfReader(f.N)
}

// SetInFlight writes the count of checkpoints in flight this reader takes, for its publisher.
func (q *S3Queue) SetInFlight(n int) error {
	return q.PutMark(wire.InFlightMark, wire.InFlight{N: n, At: time.Now().UTC().Format(time.RFC3339)})
}

type s3Stream struct {
	q        *S3Queue
	key      string
	buf      bytes.Buffer
	uploadID *string
	parts    []types.CompletedPart
	err      error
	done     bool
}

func (s *s3Stream) Write(b []byte) (int, error) {
	if s.err != nil {
		return 0, s.err
	}
	s.buf.Write(b)
	for s.buf.Len() >= s.q.partSize {
		if err := s.uploadPart(s.buf.Next(s.q.partSize)); err != nil {
			s.err = err
			return 0, err
		}
	}
	if s.buf.Len() == 0 {
		s.buf = bytes.Buffer{} // the parts sent: their memory freed
	}
	return len(b), nil
}

func (s *s3Stream) uploadPart(data []byte) error {
	if s.uploadID == nil {
		ctx, cancel := s.q.ctx()
		out, err := s.q.client.CreateMultipartUpload(ctx, &s3.CreateMultipartUploadInput{Bucket: aws.String(s.q.bucket), Key: aws.String(s.key)})
		cancel()
		if err != nil {
			return fmt.Errorf("S3 transport: start upload of %s: %w", s.key, err)
		}
		s.uploadID = out.UploadId
	}
	n := int32(len(s.parts) + 1)
	ctx, cancel := s.q.ctx()
	out, err := s.q.client.UploadPart(ctx, &s3.UploadPartInput{Bucket: aws.String(s.q.bucket), Key: aws.String(s.key), UploadId: s.uploadID,
		PartNumber: aws.Int32(n), Body: bytes.NewReader(data), ContentLength: aws.Int64(int64(len(data)))})
	cancel()
	if err != nil {
		return fmt.Errorf("S3 transport: part %d of %s: %w", n, s.key, err)
	}
	s.parts = append(s.parts, types.CompletedPart{ETag: out.ETag, PartNumber: aws.Int32(n)})
	return nil
}

// Abort drops the checkpoint: a multipart upload begun is aborted, nothing becomes visible.
func (s *s3Stream) Abort() {
	if s.done {
		return
	}
	s.done = true
	s.buf = bytes.Buffer{}
	if s.uploadID != nil {
		ctx, cancel := s.q.ctx()
		s.q.client.AbortMultipartUpload(ctx, &s3.AbortMultipartUploadInput{Bucket: aws.String(s.q.bucket), Key: aws.String(s.key), UploadId: s.uploadID})
		cancel()
	}
}

// Close makes the checkpoint visible whole: the one PutObject, or the multipart upload's last
// part and its completion.
func (s *s3Stream) Close() error {
	if s.done {
		return fmt.Errorf("S3 transport: %s already closed", s.key)
	}
	if s.err != nil {
		s.Abort()
		return s.err
	}
	if s.uploadID == nil {
		data := s.buf.Bytes()
		ctx, cancel := s.q.ctx()
		_, err := s.q.client.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(s.q.bucket), Key: aws.String(s.key), Body: bytes.NewReader(data), ContentLength: aws.Int64(int64(len(data)))})
		cancel()
		s.done = true
		s.buf = bytes.Buffer{}
		if err != nil {
			return fmt.Errorf("S3 transport: put %s: %w", s.key, err)
		}
		return nil
	}
	if s.buf.Len() > 0 {
		if err := s.uploadPart(s.buf.Bytes()); err != nil {
			s.Abort()
			return err
		}
	}
	ctx, cancel := s.q.ctx()
	_, err := s.q.client.CompleteMultipartUpload(ctx, &s3.CompleteMultipartUploadInput{Bucket: aws.String(s.q.bucket), Key: aws.String(s.key), UploadId: s.uploadID,
		MultipartUpload: &types.CompletedMultipartUpload{Parts: s.parts}})
	cancel()
	if err != nil {
		s.Abort()
		return fmt.Errorf("S3 transport: complete %s: %w", s.key, err)
	}
	s.done = true
	s.buf = bytes.Buffer{}
	return nil
}

func (q *S3Queue) Create(seq int64) (CheckpointStream, error) {
	if err := q.waitRoom(); err != nil {
		return nil, err
	}
	return &s3Stream{q: q, key: q.key(wire.CheckpointName(seq))}, nil
}

// Pending: a listing that fails gives none this round (the apply tries again at its next one).
func (q *S3Queue) Pending(after int64) []int64 {
	seqs, _, err := q.list()
	if err != nil {
		return nil
	}
	i := sort.Search(len(seqs), func(i int) bool { return seqs[i] > after })
	return seqs[i:]
}

type s3Body struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (b s3Body) Close() error { err := b.ReadCloser.Close(); b.cancel(); return err }

func (q *S3Queue) Open(seq int64) (io.ReadCloser, error) {
	ctx, cancel := q.ctx()
	out, err := q.client.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(q.bucket), Key: aws.String(q.key(wire.CheckpointName(seq)))})
	if err != nil {
		cancel()
		return nil, fmt.Errorf("S3 transport: get checkpoint %d: %w", seq, err)
	}
	return s3Body{ReadCloser: out.Body, cancel: cancel}, nil
}

type s3Applied struct {
	Seq  int64  `json:"seq"`
	Time string `json:"time"`
}

// Ack records seq in the applied marker, then deletes its object.
func (q *S3Queue) Ack(seq int64) error {
	b, _ := json.Marshal(s3Applied{Seq: seq, Time: time.Now().UTC().Format(time.RFC3339)})
	ctx, cancel := q.ctx()
	_, err := q.client.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(q.bucket), Key: aws.String(q.key(S3AppliedMarker)), Body: bytes.NewReader(b), ContentLength: aws.Int64(int64(len(b)))})
	cancel()
	if err != nil {
		return fmt.Errorf("S3 transport: applied marker: %w", err)
	}
	return q.DeleteCheckpoint(seq)
}

// DeleteCheckpoint deletes checkpoint seq's object, without acknowledging it; one already gone is
// no error.
func (q *S3Queue) DeleteCheckpoint(seq int64) error {
	ctx, cancel := q.ctx()
	defer cancel()
	if _, err := q.client.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String(q.bucket), Key: aws.String(q.key(wire.CheckpointName(seq)))}); err != nil && !isNotFound(err) {
		return fmt.Errorf("S3 transport: delete checkpoint %d: %w", seq, err)
	}
	return nil
}

// PendingBytes: 0 when the bucket can not be listed.
func (q *S3Queue) PendingBytes() int64 {
	n, _ := q.pendingBytes()
	return n
}

// Clear deletes the checkpoints of the prefix; the applied marker stays.
func (q *S3Queue) Clear() error {
	seqs, _, err := q.list()
	if err != nil {
		return err
	}
	for _, seq := range seqs {
		if err := q.DeleteCheckpoint(seq); err != nil {
			return err
		}
	}
	return nil
}

// LastSeq is the highest sequence the stream knows: the applied marker's or an object's still
// waiting. An error (the bucket not listed, the marker not read) is returned, never a guess:
// the capture must not reuse a number the apply already applied and deleted.
func (q *S3Queue) LastSeq() (int64, error) {
	seqs, _, err := q.list()
	if err != nil {
		return 0, fmt.Errorf("S3 transport: list %s/%s: %w", q.bucket, q.key(""), err)
	}
	var last int64
	if len(seqs) > 0 {
		last = seqs[len(seqs)-1]
	}
	applied, err := q.AppliedSeq()
	if err != nil {
		return 0, err
	}
	return max(last, applied), nil
}

// AppliedSeq is the last sequence its reader applied (the applied marker), 0 when it wrote none.
func (q *S3Queue) AppliedSeq() (int64, error) {
	ctx, cancel := q.ctx()
	defer cancel()
	out, err := q.client.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(q.bucket), Key: aws.String(q.key(S3AppliedMarker))})
	if err != nil {
		if isNotFound(err) {
			return 0, nil
		}
		return 0, fmt.Errorf("S3 transport: read %s: %w", path.Join(q.bucket, q.key(S3AppliedMarker)), err)
	}
	defer out.Body.Close()
	var a s3Applied
	if err := json.NewDecoder(io.LimitReader(out.Body, 1<<16)).Decode(&a); err != nil {
		return 0, fmt.Errorf("S3 transport: %s: %w", S3AppliedMarker, err)
	}
	return a.Seq, nil
}

// MarkStale adds r to the stream's stale marker (wire.StaleMarker), under the prefix.
func (q *S3Queue) MarkStale(r wire.SeqRange) error {
	ranges, err := q.Stale()
	if err != nil {
		return err
	}
	b, err := json.Marshal(wire.AddStaleRange(ranges, r))
	if err != nil {
		return err
	}
	ctx, cancel := q.ctx()
	defer cancel()
	if _, err := q.client.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(q.bucket), Key: aws.String(q.key(wire.StaleMarker)), Body: bytes.NewReader(b), ContentLength: aws.Int64(int64(len(b)))}); err != nil {
		return fmt.Errorf("S3 transport: %s: %w", wire.StaleMarker, err)
	}
	return nil
}

// Stale reads the stream's stale marker; none when it was never written.
func (q *S3Queue) Stale() ([]wire.SeqRange, error) {
	ctx, cancel := q.ctx()
	defer cancel()
	out, err := q.client.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(q.bucket), Key: aws.String(q.key(wire.StaleMarker))})
	if err != nil {
		if isNotFound(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("S3 transport: %s: %w", wire.StaleMarker, err)
	}
	defer out.Body.Close()
	var ranges []wire.SeqRange
	if err := json.NewDecoder(io.LimitReader(out.Body, 1<<16)).Decode(&ranges); err != nil {
		return nil, fmt.Errorf("S3 transport: %s: %w", wire.StaleMarker, err)
	}
	return ranges, nil
}

func isNotFound(err error) bool {
	var nsk *types.NoSuchKey
	if errors.As(err, &nsk) {
		return true
	}
	var api smithy.APIError
	if errors.As(err, &api) {
		switch api.ErrorCode() {
		case "NoSuchKey", "NotFound":
			return true
		}
	}
	return false
}

// S3StreamManifestName is the object, under the prefix, that holds what the capture publishes.
const S3StreamManifestName = "stream.json"

// PutStreamManifest writes what the capture publishes.
func (q *S3Queue) PutStreamManifest(m wire.S3StreamManifest) error {
	m.Wire = wire.WireVersion
	m.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
	b, err := json.Marshal(m)
	if err != nil {
		return err
	}
	ctx, cancel := q.ctx()
	defer cancel()
	if _, err := q.client.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(q.bucket), Key: aws.String(q.key(S3StreamManifestName)), Body: bytes.NewReader(b), ContentLength: aws.Int64(int64(len(b)))}); err != nil {
		return fmt.Errorf("S3 transport: %s: %w", S3StreamManifestName, err)
	}
	return nil
}

// StreamManifest reads what the capture publishes; ok false when it has not written it yet.
func (q *S3Queue) StreamManifest() (wire.S3StreamManifest, bool, error) {
	var m wire.S3StreamManifest
	ctx, cancel := q.ctx()
	defer cancel()
	out, err := q.client.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(q.bucket), Key: aws.String(q.key(S3StreamManifestName))})
	if err != nil {
		if isNotFound(err) {
			return m, false, nil
		}
		return m, false, fmt.Errorf("S3 transport: %s: %w", S3StreamManifestName, err)
	}
	defer out.Body.Close()
	if err := json.NewDecoder(io.LimitReader(out.Body, 16<<20)).Decode(&m); err != nil {
		return m, false, fmt.Errorf("S3 transport: %s: %w", S3StreamManifestName, err)
	}
	return m, true, nil
}
