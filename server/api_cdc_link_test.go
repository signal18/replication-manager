// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package server

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// An action on a CDC link's other side signs in with the user's own token and sends the remote
// API call; a switch already in the wanted state is not flipped.
func TestCDCLinkRemoteAction(t *testing.T) {
	var auth string
	var posted []string
	feedOn := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/login":
			auth = r.Header.Get("Authorization")
			fmt.Fprint(w, `{"token":"s"}`)
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/replication-plugin-stream"):
			fmt.Fprintf(w, `[{"side":"feed","stream":"all","enabled":%v}]`, feedOn)
		case r.Method == http.MethodPost:
			posted = append(posted, r.URL.Path)
			fmt.Fprint(w, `{}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	res, err := cdcLinkRemoteAction(srv.URL, "dev4 tpcc", "all", "start", "user-token")
	if err != nil || auth != "Bearer user-token" || len(posted) != 1 || !strings.HasSuffix(posted[0], "/settings/actions/switch/replication-plugin-feed-enabled") || res.Status != 200 {
		t.Fatalf("start: %+v %v %q %v", res, err, auth, posted)
	}
	feedOn = true
	if res, err := cdcLinkRemoteAction(srv.URL, "c", "all", "start", "t"); err != nil || len(posted) != 1 || !strings.Contains(res.Answer, "already") {
		t.Fatalf("already started: %+v %v %v", res, err, posted)
	}
	if _, err := cdcLinkRemoteAction(srv.URL, "c", "idx1", "reset-stream", "t"); err != nil || !strings.HasSuffix(posted[len(posted)-1], "/replication-plugin-actions/reset-stream/idx1") {
		t.Fatalf("reset: %v %v", err, posted)
	}
}
