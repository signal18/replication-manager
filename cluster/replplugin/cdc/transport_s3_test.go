// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cdc

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/signal18/replication-manager/cluster/replplugin/wire"
)

// fakeS3 keeps objects in memory; a multipart upload is visible only once completed, as S3.
type fakeS3 struct {
	mu       sync.Mutex
	objects  map[string][]byte
	uploads  map[string]map[int32][]byte
	keyOf    map[string]string
	next     int
	listErr  error
	aborted  int
	pageSize int
	times    map[string]time.Time // when an object became visible (LastModified)
}

func newFakeS3() *fakeS3 {
	return &fakeS3{objects: map[string][]byte{}, uploads: map[string]map[int32][]byte{}, keyOf: map[string]string{}, pageSize: 1000, times: map[string]time.Time{}}
}

func (f *fakeS3) PutObject(_ context.Context, in *s3.PutObjectInput, _ ...func(*s3.Options)) (*s3.PutObjectOutput, error) {
	b, _ := io.ReadAll(in.Body)
	f.mu.Lock()
	f.objects[*in.Key] = b
	f.times[*in.Key] = time.Now()
	f.mu.Unlock()
	return &s3.PutObjectOutput{}, nil
}

func (f *fakeS3) GetObject(_ context.Context, in *s3.GetObjectInput, _ ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	b, ok := f.objects[*in.Key]
	if !ok {
		return nil, &types.NoSuchKey{}
	}
	return &s3.GetObjectOutput{Body: io.NopCloser(bytes.NewReader(append([]byte(nil), b...)))}, nil
}

func (f *fakeS3) DeleteObject(_ context.Context, in *s3.DeleteObjectInput, _ ...func(*s3.Options)) (*s3.DeleteObjectOutput, error) {
	f.mu.Lock()
	delete(f.objects, *in.Key)
	f.mu.Unlock()
	return &s3.DeleteObjectOutput{}, nil
}

func (f *fakeS3) ListObjectsV2(_ context.Context, in *s3.ListObjectsV2Input, _ ...func(*s3.Options)) (*s3.ListObjectsV2Output, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.listErr != nil {
		return nil, f.listErr
	}
	var keys []string
	for k := range f.objects {
		if strings.HasPrefix(k, aws.ToString(in.Prefix)) {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	start := 0
	if in.ContinuationToken != nil {
		fmt.Sscan(*in.ContinuationToken, &start)
	}
	out := &s3.ListObjectsV2Output{}
	end := start + f.pageSize
	if end < len(keys) {
		out.IsTruncated = aws.Bool(true)
		out.NextContinuationToken = aws.String(fmt.Sprint(end))
	} else {
		end = len(keys)
	}
	for _, k := range keys[start:end] {
		out.Contents = append(out.Contents, types.Object{Key: aws.String(k), Size: aws.Int64(int64(len(f.objects[k]))), LastModified: aws.Time(f.times[k])})
	}
	return out, nil
}

func (f *fakeS3) CreateMultipartUpload(_ context.Context, in *s3.CreateMultipartUploadInput, _ ...func(*s3.Options)) (*s3.CreateMultipartUploadOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.next++
	id := fmt.Sprint(f.next)
	f.uploads[id] = map[int32][]byte{}
	f.keyOf[id] = *in.Key
	return &s3.CreateMultipartUploadOutput{UploadId: aws.String(id)}, nil
}

func (f *fakeS3) UploadPart(_ context.Context, in *s3.UploadPartInput, _ ...func(*s3.Options)) (*s3.UploadPartOutput, error) {
	b, _ := io.ReadAll(in.Body)
	f.mu.Lock()
	f.uploads[*in.UploadId][*in.PartNumber] = b
	f.mu.Unlock()
	return &s3.UploadPartOutput{ETag: aws.String(fmt.Sprint(*in.PartNumber))}, nil
}

func (f *fakeS3) CompleteMultipartUpload(_ context.Context, in *s3.CompleteMultipartUploadInput, _ ...func(*s3.Options)) (*s3.CompleteMultipartUploadOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var all []byte
	for _, p := range in.MultipartUpload.Parts {
		all = append(all, f.uploads[*in.UploadId][*p.PartNumber]...)
	}
	f.objects[f.keyOf[*in.UploadId]] = all
	f.times[f.keyOf[*in.UploadId]] = time.Now()
	delete(f.uploads, *in.UploadId)
	return &s3.CompleteMultipartUploadOutput{}, nil
}

func (f *fakeS3) AbortMultipartUpload(_ context.Context, in *s3.AbortMultipartUploadInput, _ ...func(*s3.Options)) (*s3.AbortMultipartUploadOutput, error) {
	f.mu.Lock()
	delete(f.uploads, *in.UploadId)
	f.aborted++
	f.mu.Unlock()
	return &s3.AbortMultipartUploadOutput{}, nil
}

func testCheckpoint(seq int64, rows int) (wire.Manifest, map[string][]byte) {
	var b strings.Builder
	for i := 0; i < rows; i++ {
		fmt.Fprintf(&b, "%d\trow %d %d\n", i, seq, i*7919)
	}
	return wire.Manifest{Seq: seq, GTID: fmt.Sprintf("0-1-%d", seq)}, map[string][]byte{"t.rows": []byte(b.String())}
}

// A checkpoint goes through the bucket whole, in one PutObject or in parts, and reads back.
func TestS3QueueRoundTrip(t *testing.T) {
	f := newFakeS3()
	q := newS3Queue(f, "b", "/stream/a/", 1<<30)
	q.partSize = 64 << 10 // the big checkpoint goes in parts
	for seq, rows := range map[int64]int{1: 10, 2: 200000} {
		m, files := testCheckpoint(seq, rows)
		if err := publish(q, m, files); err != nil {
			t.Fatal(err)
		}
		gm, gf, err := readSeq(q, seq)
		if err != nil {
			t.Fatal(err)
		}
		if gm.Seq != seq || !bytes.Equal(gf["t.rows"], files["t.rows"]) {
			t.Fatalf("checkpoint %d differs after the bucket", seq)
		}
	}
	if _, ok := f.objects["stream/a/"+wire.CheckpointName(2)]; !ok {
		t.Fatalf("object key: %v", f.objects)
	}
	if got := q.Pending(0); len(got) != 2 || got[0] != 1 || got[1] != 2 {
		t.Fatalf("pending %v", got)
	}
	if got := q.Pending(1); len(got) != 1 || got[0] != 2 {
		t.Fatalf("pending after 1: %v", got)
	}
}

// A checkpoint being written, or aborted, is never listed: the apply never reads half of one.
func TestS3QueuePartialNeverVisible(t *testing.T) {
	f := newFakeS3()
	q := newS3Queue(f, "b", "s", 1<<30)
	q.partSize = 1 << 10
	w, err := q.Create(5)
	if err != nil {
		t.Fatal(err)
	}
	w.Write(bytes.Repeat([]byte("x"), 10<<10)) // several parts sent
	if len(q.Pending(0)) != 0 || q.PendingBytes() != 0 {
		t.Fatal("a checkpoint in upload is visible")
	}
	w.Abort()
	if len(q.Pending(0)) != 0 || len(f.uploads) != 0 || f.aborted != 1 {
		t.Fatalf("aborted upload left something: pending %v, uploads %d", q.Pending(0), len(f.uploads))
	}
	// a small one aborted before Close: nothing was ever sent
	w, _ = q.Create(6)
	w.Write([]byte("abc"))
	w.Abort()
	if len(q.Pending(0)) != 0 {
		t.Fatal("aborted small checkpoint visible")
	}
}

// Ack deletes the checkpoint and records it in the marker; a new transport on the same bucket
// (a restart, or the other replication-manager) numbers past it.
func TestS3QueueAckAndResume(t *testing.T) {
	f := newFakeS3()
	q := newS3Queue(f, "b", "s", 1<<30)
	for seq := int64(1); seq <= 3; seq++ {
		m, files := testCheckpoint(seq, 5)
		if err := publish(q, m, files); err != nil {
			t.Fatal(err)
		}
	}
	for _, seq := range []int64{1, 2, 3} {
		if err := q.Ack(seq); err != nil {
			t.Fatal(err)
		}
	}
	if len(q.Pending(0)) != 0 || q.PendingBytes() != 0 {
		t.Fatalf("applied checkpoints stay in the bucket: %v", q.Pending(0))
	}
	if err := q.Ack(3); err != nil { // applied twice: harmless
		t.Fatal(err)
	}
	r := newS3Queue(f, "b", "s", 1<<30) // restarted
	last, err := r.LastSeq()
	if err != nil || last != 3 {
		t.Fatalf("LastSeq %d %v, want 3: every checkpoint was applied and deleted", last, err)
	}
	m, files := testCheckpoint(7, 5)
	publish(r, m, files)
	if last, _ := r.LastSeq(); last != 7 {
		t.Fatalf("LastSeq %d, want 7 (an object waiting)", last)
	}
	// another stream under the prefix is not this one's
	other := newS3Queue(f, "b", "s/child", 1<<30)
	publish(other, m, files)
	if got := r.Pending(0); len(got) != 1 || got[0] != 7 {
		t.Fatalf("pending %v", got)
	}
	f.mu.Lock()
	f.listErr = fmt.Errorf("unreachable")
	f.mu.Unlock()
	if _, err := r.LastSeq(); err == nil {
		t.Fatal("LastSeq guessed without the bucket")
	}
}

// Create waits while the bucket holds more than the bound, tells the pause, and goes on once
// the apply acknowledged enough; never a dropped checkpoint.
func TestS3QueueBounded(t *testing.T) {
	f := newFakeS3()
	q := newS3Queue(f, "b", "s", 100)
	q.poll = 10 * time.Millisecond
	var mu sync.Mutex
	var told []int64
	q.paused = func(p int64) { mu.Lock(); told = append(told, p); mu.Unlock() }
	w, _ := q.Create(1)
	w.Write(bytes.Repeat([]byte("y"), 500))
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	created := make(chan struct{})
	go func() {
		w, _ := q.Create(2)
		w.Write([]byte("z"))
		w.Close()
		close(created)
	}()
	select {
	case <-created:
		t.Fatal("Create did not wait over the bound")
	case <-time.After(100 * time.Millisecond):
	}
	q.Ack(1)
	select {
	case <-created:
	case <-time.After(2 * time.Second):
		t.Fatal("Create still waits after the ack")
	}
	mu.Lock()
	got := append([]int64(nil), told...)
	mu.Unlock()
	if len(got) < 2 || got[0] != 500 || got[len(got)-1] != 0 {
		t.Fatalf("pause told %v", got)
	}
	// a bucket that can not be listed is no room: the capture stays paused
	f.mu.Lock()
	f.listErr = fmt.Errorf("down")
	f.mu.Unlock()
	done := make(chan struct{})
	go func() { q.Create(3); close(done) }()
	select {
	case <-done:
		t.Fatal("Create went on without knowing the bucket's size")
	case <-time.After(100 * time.Millisecond):
	}
	f.mu.Lock()
	f.listErr = nil
	f.mu.Unlock()
	<-done
}

// Pending pages through a long listing; Clear removes the checkpoints, not the marker.
func TestS3QueueListPagesAndClear(t *testing.T) {
	f := newFakeS3()
	f.pageSize = 2
	q := newS3Queue(f, "b", "s", 1<<30)
	for seq := int64(1); seq <= 5; seq++ {
		m, files := testCheckpoint(seq, 1)
		publish(q, m, files)
	}
	q.Ack(1)
	if got := q.Pending(0); len(got) != 4 || got[3] != 5 {
		t.Fatalf("pending %v", got)
	}
	if err := q.Clear(); err != nil {
		t.Fatal(err)
	}
	if len(q.Pending(0)) != 0 {
		t.Fatal("Clear left checkpoints")
	}
	if last, _ := q.LastSeq(); last != 1 {
		t.Fatalf("marker lost by Clear: %d", last)
	}
}

// The roles need the S3 transport; through S3, the table mode only (the denormalize mode's
// unpack queries the source at the apply).
func TestCheckRoleTransport(t *testing.T) {
	table := wire.Index{Name: "t", Mode: "table", Schema: "s", Tables: []string{"s.t"}}
	index := wire.Index{Name: "i", SQL: "select 1"}
	for _, tc := range []struct {
		cfg wire.Config
		ok  bool
	}{
		{wire.Config{}, true},
		{wire.Config{Role: wire.RoleCapture}, false},
		{wire.Config{Transport: "ftp"}, false},
		{wire.Config{Role: wire.RoleCapture, Transport: wire.TransportS3, Indexes: []wire.Index{table}}, true},
		{wire.Config{Role: wire.RoleApply, Transport: wire.TransportS3, Indexes: []wire.Index{table}}, true},
		{wire.Config{Role: wire.RoleCapture, Transport: wire.TransportS3, Indexes: []wire.Index{index}}, false},
		{wire.Config{Role: wire.RoleCapture, Transport: wire.TransportS3, Rules: []wire.Rule{{Schema: "s"}}}, false},
		{wire.Config{Role: "both", Transport: wire.TransportS3}, false},
	} {
		if err := checkRoleTransport(tc.cfg, false); (err == nil) != tc.ok {
			t.Errorf("%+v: %v", tc.cfg, err)
		}
	}
	// through S3 a table keeps its schema and name on the other instance's server
	cfg := wire.Config{Transport: wire.TransportS3, Indexes: []wire.Index{{Name: "tpcc.item", Mode: "table", Schema: "tpcc", Tables: []string{"tpcc.item"}}}}
	if d, err := copyDests(cfg); err != nil || len(d) != 1 || d[0].destSchema != "tpcc" {
		t.Fatalf("copyDests through S3: %v %v", d, err)
	}
	cfg.Transport = ""
	if _, err := copyDests(cfg); err == nil {
		t.Fatal("a local copy onto itself accepted")
	}
}

// The renewed keys arrive as frames on stdin; another frame is ignored.
func TestReadS3Credentials(t *testing.T) {
	var buf bytes.Buffer
	wire.WriteInput(&buf, wire.Input{Type: "row"}, []byte("x"))
	b, _ := jsonMarshal(wire.S3Credentials{AccessKey: "a2", SecretKey: "s2", SessionToken: "t2"})
	wire.WriteInput(&buf, wire.Input{Type: wire.InputS3Credentials}, b)
	keys := &S3Keys{}
	keys.Set(wire.S3Credentials{AccessKey: "a1", SecretKey: "s1"})
	readS3Credentials(&buf, keys, nil)
	c, err := keys.Retrieve(context.Background())
	if err != nil || c.AccessKeyID != "a2" || c.SessionToken != "t2" {
		t.Fatalf("keys not renewed: %v", err)
	}
}

var jsonMarshal = json.Marshal

// The bounded stream (CDC_S3_STREAM.md): with a cap, the publisher deletes its oldest
// checkpoints, whole, past the size or the age, keeps the newest, and does not pause; the reader
// behind a deleted checkpoint then meets the continuity check.
func TestS3StreamCap(t *testing.T) {
	put := func(q *S3Queue, seq int64, n int) {
		t.Helper()
		w, err := q.Create(seq)
		if err != nil {
			t.Fatal(err)
		}
		w.Write(bytes.Repeat([]byte("x"), n))
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
	}
	f := newFakeS3()
	q := newS3Queue(f, "b", "publishers/p/u/c/all", 1<<30)
	for seq := int64(1); seq <= 5; seq++ {
		put(q, seq, 100)
	}
	// size: 500 bytes, cap 250: 1, 2 and 3 go; a max_pending under the stream does not pause it
	q.maxPending = 100
	q.SetCap(wire.StreamCap{MaxBytes: 250})
	before := streamPurged.Load()
	created := make(chan struct{})
	go func() { put(q, 6, 100); close(created) }()
	select {
	case <-created:
	case <-time.After(2 * time.Second):
		t.Fatal("a capped publisher paused instead of deleting past its cap")
	}
	if got := q.Pending(0); !slices.Equal(got, []int64{4, 5, 6}) {
		t.Fatalf("after the size cap: %v, want 4 5 6", got)
	}
	if n := streamPurged.Load() - before; n != 3 {
		t.Errorf("deletions counted: %d, want 3", n)
	}
	// a reader that had applied 1 meets the gap: 2 missing, needs reseed, never a jump
	if run, missing := continuous(1, q.Pending(1)); run != nil || missing != 2 {
		t.Errorf("the reader behind the cap: run %v missing %d, want none and 2", run, missing)
	}
	// age: 4 and 5 older than the cap's age go, 6 stays
	f.mu.Lock()
	for _, seq := range []int64{4, 5} {
		f.times[q.key(wire.CheckpointName(seq))] = time.Now().Add(-2 * time.Hour)
	}
	f.mu.Unlock()
	if n, err := q.purgeOverCap(wire.StreamCap{MaxAgeSeconds: 3600}); err != nil || n != 2 {
		t.Fatalf("age cap: %d deleted, %v; want 2", n, err)
	}
	// the newest is always kept, even past the size
	put(q, 7, 100)
	if n, err := q.purgeOverCap(wire.StreamCap{MaxBytes: 1}); err != nil || n != 1 {
		t.Fatalf("size cap under one checkpoint: %d deleted, %v; want 1", n, err)
	}
	if got := q.Pending(0); !slices.Equal(got, []int64{7}) {
		t.Fatalf("the newest must stay: %v", got)
	}
	// no cap: the bound pauses again (the local behaviour)
	q.SetCap(wire.StreamCap{})
	if q.cap.Load() != nil {
		t.Error("a zero cap is no cap")
	}
}

// Mixed versions (CDC_S3_STREAM.md): a reader of all reads the flat layout of an older
// publisher (its manifest, its checkpoints) until that layout is drained and the stream is at
// its prefix, then moves for good, with no gap: the publisher numbers on.
func TestS3QueueLegacyLayout(t *testing.T) {
	f := newFakeS3()
	old := newS3Queue(f, "b", "publishers/p/u/c", 1<<30) // an older publisher: no index segment
	if err := old.PutStreamManifest(wire.S3StreamManifest{Cluster: "c"}); err != nil {
		t.Fatal(err)
	}
	for _, seq := range []int64{545, 546} {
		w, _ := old.Create(seq)
		w.Write([]byte("x"))
		w.Close()
	}
	r := newS3Queue(f, "b", "publishers/p/u/c/all", 1<<30)
	r.legacy = "publishers/p/u/c"
	if _, ok, err := r.StreamManifest(); err != nil || !ok {
		t.Fatalf("a new reader finds the older publisher's manifest: %v %v", ok, err)
	}
	if got := r.Pending(544); !slices.Equal(got, []int64{545, 546}) {
		t.Fatalf("the flat layout's checkpoints: %v", got)
	}
	if _, err := r.Open(545); err != nil {
		t.Fatalf("opened from the flat layout: %v", err)
	}
	r.Ack(545)
	// the publisher upgraded: it numbers on under all; the flat layout still has 546
	pub := newS3Queue(f, "b", "publishers/p/u/c/all", 1<<30)
	w, _ := pub.Create(547)
	w.Write([]byte("y"))
	w.Close()
	if got := r.Pending(545); !slices.Equal(got, []int64{546}) || r.switched.Load() {
		t.Fatalf("the flat layout is drained first: %v switched=%v", got, r.switched.Load())
	}
	r.Ack(546)
	if got := r.Pending(546); !slices.Equal(got, []int64{547}) || !r.switched.Load() {
		t.Fatalf("then the stream at all: %v switched=%v", got, r.switched.Load())
	}
	if run, missing := continuous(546, r.Pending(546)); missing != 0 || len(run) != 1 {
		t.Fatalf("no gap across the move: run %v missing %d", run, missing)
	}
	// moved for good: a stray flat checkpoint is never read again
	w, _ = old.Create(548)
	w.Write([]byte("z"))
	w.Close()
	if got := r.Pending(547); len(got) != 0 {
		t.Fatalf("after the move, only all: %v", got)
	}
	// without a legacy prefix nothing changes
	plain := newS3Queue(f, "b", "publishers/p/u/c/all", 1<<30)
	if got := plain.Pending(546); !slices.Equal(got, []int64{547}) {
		t.Fatalf("a reader without the fallback: %v", got)
	}
}
