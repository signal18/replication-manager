package meethelper

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/mattermost/mattermost/server/public/model"
	"github.com/signal18/replication-manager/utils/netguard"
)

// A refused or failed send never carries the webhook URL (its token) nor the remote answer.
func TestWebhookErrorsCarryNoURLNorBody(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		w.Write([]byte("internal secret page"))
	}))
	defer srv.Close()
	hookURL := srv.URL + "/hooks/TOKEN123"

	netguard.SetWebhookPolicy(netguard.Policy{}) // strict: the loopback test server is refused
	err := NewWebHook(hookURL).PostWebhookMessage(&model.IncomingWebhookRequest{Text: "x"})
	if err == nil || strings.Contains(err.Error(), "TOKEN123") || !strings.Contains(err.Error(), "internal address") {
		t.Fatalf("refused send: %v", err)
	}

	allowed, _ := netguard.ParseNetworks("127.0.0.1")
	netguard.SetWebhookPolicy(netguard.Policy{Allowed: allowed})
	err = NewWebHook(hookURL).PostWebhookMessage(&model.IncomingWebhookRequest{Text: "x"})
	if err == nil || strings.Contains(err.Error(), "TOKEN123") || strings.Contains(err.Error(), "secret page") || !strings.Contains(err.Error(), "403") {
		t.Fatalf("failed send: %v", err)
	}
	netguard.SetWebhookPolicy(netguard.Policy{AllowPrivate: true})
}
