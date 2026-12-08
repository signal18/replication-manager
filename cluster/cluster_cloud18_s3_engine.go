// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/signal18/replication-manager/cluster/configurator"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go/aws/credentials"
	v4 "github.com/aws/aws-sdk-go/aws/signer/v4"
	"github.com/secure-io/sio-go"
	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/s3helper"
	"golang.org/x/crypto/argon2"
)

// The S3 engine of an analytic child on the Cloud18 storage (CDC_S3_STREAM.md "The S3 engine on the
// Cloud18 storage"). MariaDB's S3 engine reads its keys from engine_s3.cnf at start, so the
// short-lived keys of the Cloud18 SSO cannot back it. With the registered user's stored credential
// (its STS keys, cluster_s3_sso.go), replication-manager:
//  1. creates the bucket <sub>-dwh, sub being the identity's permanent id (the storage's role policy
//     lets an identity create and use the buckets ${jwt:sub}-*);
//  2. creates an access key of that identity (MinIO's add-service-account, signed with the STS keys)
//     whose policy is that bucket only;
//  3. keeps it as the S3 provider cloud18-dwh of the cluster (its keys encrypted at rest by the
//     providers' save path, never returned by the API, never logged) and backs the S3 engine with it
//     (prov-db-s3-provider, the s3 db tag).
// An access key already kept for that bucket is reused: no new key on each call.

// ConstCloud18DWHProvider names the S3 provider of the analytic child's S3 engine on the Cloud18 storage.
const ConstCloud18DWHProvider = "cloud18-dwh"

// cloud18DWHBucketSuffix: the bucket is <sub><suffix>.
const cloud18DWHBucketSuffix = "-dwh"

// Cloud18S3EngineResult is what the action did (never a key).
type Cloud18S3EngineResult struct {
	Provider   string `json:"provider"`
	Bucket     string `json:"bucket"`
	Endpoint   string `json:"endpoint"`
	BucketMade bool   `json:"bucketMade"`
	KeyMade    bool   `json:"keyMade"`
	// Restart: the S3 engine reads its keys at start: a rolling restart loads them
	Restart string `json:"restart"`
}

// cloud18DWHToken is the registered user's identity token and its subject; a variable for the tests.
var cloud18DWHToken = func(cluster *Cluster) (token, sub string, err error) {
	if err := cluster.Cloud18SSOReady(); err != nil {
		return "", "", err
	}
	token, _, err = cluster.Conf.Cloud18IdentityToken()
	if err != nil {
		return "", "", err
	}
	sub, err = config.TokenSubject(token)
	return token, sub, err
}

// SetupCloud18S3Engine makes the S3 engine of the cluster use a bucket of its own on the Cloud18
// storage, in the registered user's area (steps above).
func (cluster *Cluster) SetupCloud18S3Engine(ctx context.Context) (Cloud18S3EngineResult, error) {
	var res Cloud18S3EngineResult
	var sso *config.S3Provider
	for _, p := range cluster.GetS3ProvidersSnapshot() {
		if p.Name == ConstCloud18Provider && p.Cloud18SSO {
			p := p
			sso = &p
		}
	}
	if sso == nil {
		return res, fmt.Errorf("no S3 provider %s reached with the Cloud18 SSO on %s: the instance is not registered to Cloud18, or backup-streaming-endpoint is empty", ConstCloud18Provider, cluster.Name)
	}
	token, sub, err := cloud18DWHToken(cluster)
	if err != nil {
		return res, err
	}
	if sub == "" || strings.ContainsAny(sub, " /.") {
		return res, fmt.Errorf("the identity's subject %q cannot name a bucket", sub)
	}
	role := sso.RoleArn
	if role == "" {
		role = minioRoleArn(sso.Region, config.ConstCloud18StorageAudience)
	}
	keys, _, err := assumeRoleWithWebIdentity(sso.Endpoint, role, token)
	if err != nil {
		return res, err
	}
	res.Provider, res.Bucket, res.Endpoint = ConstCloud18DWHProvider, strings.ToLower(sub)+cloud18DWHBucketSuffix, sso.Endpoint

	// 1. the bucket
	client, err := s3helper.NewClient(keys.AccessKeyID, keys.SecretAccessKey, keys.SessionToken, sso.Region, sso.Endpoint)
	if err != nil {
		return res, err
	}
	if _, err := client.HeadBucket(ctx, &s3.HeadBucketInput{Bucket: aws.String(res.Bucket)}); err != nil {
		if _, err := client.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: aws.String(res.Bucket)}); err != nil {
			return res, fmt.Errorf("bucket %s: %w", res.Bucket, err)
		}
		res.BucketMade = true
	}

	// 2. its access key, kept and reused
	var kept *config.S3Provider
	for _, p := range cluster.GetS3ProvidersSnapshot() {
		if p.Name == ConstCloud18DWHProvider {
			p := p
			kept = &p
		}
	}
	p := config.S3Provider{Name: ConstCloud18DWHProvider, ProviderSource: config.S3ProviderSourceCustom, Endpoint: sso.Endpoint, Region: sso.Region, Bucket: res.Bucket}
	if kept != nil && kept.Bucket == res.Bucket && kept.AccessKey != "" && kept.SecretKey != "" {
		p.AccessKey, p.SecretKey = kept.AccessKey, kept.SecretKey
	} else {
		ak, sk, err := minioAddServiceAccount(ctx, sso.Endpoint, sso.Region, keys, minioAccessKeyRequest{
			Policy:      bucketOnlyPolicy(res.Bucket),
			Name:        "repman-" + cluster.Name,
			Description: "replication-manager: the S3 engine of " + cluster.Name + " (bucket " + res.Bucket + ")",
		})
		if err != nil {
			return res, err
		}
		p.AccessKey, p.SecretKey, res.KeyMade = ak, sk, true
	}

	// 3. kept as a provider (keys encrypted at rest), backing the S3 engine
	if err := cluster.WithS3ProviderCRUDLock(func() error {
		if kept != nil {
			if err := cluster.UpdateS3Provider(p); err != nil {
				return err
			}
		} else if err := cluster.AddS3Provider(p); err != nil {
			return err
		}
		return cluster.SaveS3Providers()
	}); err != nil {
		return res, fmt.Errorf("the S3 provider %s not kept: %w", ConstCloud18DWHProvider, err)
	}
	if cluster.Conf.ProvDbS3Provider != ConstCloud18DWHProvider {
		if err := cluster.SetProvDbS3Provider(ConstCloud18DWHProvider); err != nil {
			return res, err
		}
	}
	if !cluster.Configurator.HaveTag(configurator.TypeDB, "s3") {
		cluster.AddDBTag("s3", false)
	}
	res.Restart = "a rolling restart loads the S3 engine with this bucket: it reads its keys (engine_s3.cnf) at start"
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "S3 engine of %s: bucket %s on %s (made: %v), access key %s (made: %v)", cluster.Name, res.Bucket, sso.Endpoint, res.BucketMade, ConstCloud18DWHProvider, res.KeyMade)
	return res, nil
}

// bucketOnlyPolicy is an IAM policy that opens bucket, and only it.
func bucketOnlyPolicy(bucket string) json.RawMessage {
	p, _ := json.Marshal(map[string]any{
		"Version": "2012-10-17",
		"Statement": []map[string]any{{
			"Effect":   "Allow",
			"Action":   []string{"s3:*"},
			"Resource": []string{"arn:aws:s3:::" + bucket, "arn:aws:s3:::" + bucket + "/*"},
		}},
	})
	return p
}

// minioAccessKeyRequest is the body of MinIO's add-service-account (an access key of the caller).
type minioAccessKeyRequest struct {
	Policy      json.RawMessage `json:"policy,omitempty"`
	Name        string          `json:"name,omitempty"`
	Description string          `json:"description,omitempty"`
}

// minioAddServiceAccount creates an access key of the identity keys belong to, through MinIO's admin
// API (PUT /minio/admin/v3/add-service-account), its body and answer encrypted with the caller's
// secret key (minioAdminEncrypt), the request signed with keys (AWS signature v4, service s3). MinIO's
// refusal is returned as it answered (its code and message), never a key.
func minioAddServiceAccount(ctx context.Context, endpoint, region string, keys credentials.Value, req minioAccessKeyRequest) (string, string, error) {
	body, err := json.Marshal(req)
	if err != nil {
		return "", "", err
	}
	enc, err := minioAdminEncrypt(keys.SecretAccessKey, body)
	if err != nil {
		return "", "", err
	}
	ctx, cancel := context.WithTimeout(ctx, cloud18SSOHTTPTimeout)
	defer cancel()
	r, err := http.NewRequestWithContext(ctx, http.MethodPut, strings.TrimRight(endpoint, "/")+"/minio/admin/v3/add-service-account", bytes.NewReader(enc))
	if err != nil {
		return "", "", err
	}
	sum := sha256.Sum256(enc)
	r.Header.Set("X-Amz-Content-Sha256", hex.EncodeToString(sum[:]))
	r.Header.Set("Content-Type", "application/octet-stream")
	signer := v4.NewSigner(credentials.NewStaticCredentials(keys.AccessKeyID, keys.SecretAccessKey, keys.SessionToken))
	if _, err := signer.Sign(r, bytes.NewReader(enc), "s3", region, time.Now()); err != nil {
		return "", "", err
	}
	resp, err := (&http.Client{Timeout: cloud18SSOHTTPTimeout}).Do(r)
	if err != nil {
		return "", "", fmt.Errorf("the storage's admin API: %w", err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		var e struct {
			Code    string `json:"Code"`
			Message string `json:"Message"`
		}
		json.Unmarshal(data, &e)
		if e.Code == "" {
			e.Message = strings.TrimSpace(string(data))
			if len(e.Message) > 300 {
				e.Message = e.Message[:300]
			}
		}
		return "", "", fmt.Errorf("the storage refused the access key (HTTP %d %s: %s)", resp.StatusCode, e.Code, e.Message)
	}
	plain, err := minioAdminDecrypt(keys.SecretAccessKey, data)
	if err != nil {
		return "", "", fmt.Errorf("the storage's answer: %w", err)
	}
	var out struct {
		Credentials struct {
			AccessKey string `json:"accessKey"`
			SecretKey string `json:"secretKey"`
		} `json:"credentials"`
	}
	if err := json.Unmarshal(plain, &out); err != nil || out.Credentials.AccessKey == "" || out.Credentials.SecretKey == "" {
		return "", "", errors.New("the storage's answer holds no access key")
	}
	return out.Credentials.AccessKey, out.Credentials.SecretKey, nil
}

// MinIO's admin payload encryption: salt (32 bytes) | algorithm id (1) | nonce (8) | the data sealed
// by sio (DARE) under a key derived from the caller's secret key by Argon2id (time 1, 64 MiB, 4
// threads, 32 bytes). Id 0: AES-256-GCM, 1: ChaCha20-Poly1305 (2, PBKDF2 under FIPS, is not used here).
const (
	minioAdminAESGCM   = 0x00
	minioAdminChaCha20 = 0x01
)

func minioAdminKey(secret string, salt []byte) []byte {
	return argon2.IDKey([]byte(secret), salt, 1, 64*1024, 4, 32)
}

func minioAdminEncrypt(secret string, data []byte) ([]byte, error) {
	salt := make([]byte, 32)
	if _, err := rand.Read(salt); err != nil {
		return nil, err
	}
	stream, err := sio.AES_256_GCM.Stream(minioAdminKey(secret, salt))
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, stream.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	buf.Write(salt)
	buf.WriteByte(minioAdminAESGCM)
	buf.Write(nonce)
	w := stream.EncryptWriter(&buf, nonce, nil)
	if _, err := w.Write(data); err != nil {
		return nil, err
	}
	if err := w.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func minioAdminDecrypt(secret string, data []byte) ([]byte, error) {
	if len(data) < 41 {
		return nil, errors.New("too short to be an encrypted answer")
	}
	salt, id, nonce := data[0:32], data[32], data[33:41]
	var stream *sio.Stream
	var err error
	switch id {
	case minioAdminAESGCM:
		stream, err = sio.AES_256_GCM.Stream(minioAdminKey(secret, salt))
	case minioAdminChaCha20:
		stream, err = sio.ChaCha20Poly1305.Stream(minioAdminKey(secret, salt))
	default:
		return nil, fmt.Errorf("unknown encryption id %d", id)
	}
	if err != nil {
		return nil, err
	}
	return io.ReadAll(stream.DecryptReader(bytes.NewReader(data[41:]), nonce, nil))
}
