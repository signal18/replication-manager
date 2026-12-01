// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go/aws/credentials"
)

// The admin payload round-trips under the caller's secret, and only under it.
func TestMinioAdminEncryption(t *testing.T) {
	enc, err := minioAdminEncrypt("secret", []byte(`{"a":1}`))
	if err != nil {
		t.Fatal(err)
	}
	if enc[32] != minioAdminAESGCM || len(enc) <= 41 {
		t.Fatalf("header: id %d, %d bytes", enc[32], len(enc))
	}
	if plain, err := minioAdminDecrypt("secret", enc); err != nil || string(plain) != `{"a":1}` {
		t.Fatalf("%q %v", plain, err)
	}
	if _, err := minioAdminDecrypt("other", enc); err == nil {
		t.Fatal("another secret must not decrypt")
	}
}

// An access key of the caller: the request signed with its STS keys (session token included),
// its body the policy of the one bucket, encrypted; the answer decrypted; a refusal said with the
// storage's code and message.
func TestMinioAddServiceAccount(t *testing.T) {
	keys := credentials.Value{AccessKeyID: "STSKEY", SecretAccessKey: "stssecret", SessionToken: "tok"}
	var got minioAccessKeyRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPut || r.URL.Path != "/minio/admin/v3/add-service-account" || !strings.Contains(r.Header.Get("Authorization"), "Credential=STSKEY/") || r.Header.Get("X-Amz-Security-Token") != "tok" {
			w.WriteHeader(http.StatusForbidden)
			io.WriteString(w, `{"Code":"AccessDenied","Message":"bad request shape"}`)
			return
		}
		body, _ := io.ReadAll(r.Body)
		plain, err := minioAdminDecrypt("stssecret", body)
		if err != nil || json.Unmarshal(plain, &got) != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		ans, _ := minioAdminEncrypt("stssecret", []byte(`{"credentials":{"accessKey":"AK","secretKey":"SK"}}`))
		w.Write(ans)
	}))
	defer srv.Close()
	ak, sk, err := minioAddServiceAccount(context.Background(), srv.URL, "us-east-1", keys, minioAccessKeyRequest{Policy: bucketOnlyPolicy("42-dwh"), Name: "repman-dwh"})
	if err != nil || ak != "AK" || sk != "SK" {
		t.Fatalf("%q %q %v", ak, sk, err)
	}
	if !strings.Contains(string(got.Policy), `arn:aws:s3:::42-dwh/*`) || strings.Contains(string(got.Policy), `"*"`) || got.Name != "repman-dwh" {
		t.Fatalf("policy %s", got.Policy)
	}
	keys.AccessKeyID = "OTHER"
	if _, _, err := minioAddServiceAccount(context.Background(), srv.URL, "us-east-1", keys, minioAccessKeyRequest{}); err == nil || !strings.Contains(err.Error(), "AccessDenied") || strings.Contains(err.Error(), "stssecret") {
		t.Fatalf("a refusal: %v", err)
	}
}
