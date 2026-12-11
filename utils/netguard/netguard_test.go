package netguard

import (
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func mustAllowed(t *testing.T, list string) []*net.IPNet {
	n, err := ParseNetworks(list)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func TestCheckAddressClasses(t *testing.T) {
	onPrem := Policy{AllowPrivate: true}
	cloud := Policy{}
	exceptions := Policy{Allowed: mustAllowed(t, "10.1.0.0/16, 127.0.0.1, 169.254.169.254, 100.64.1.1")}
	for _, c := range []struct {
		ip                           string
		onPrem, cloud, withException bool // allowed?
	}{
		{"8.8.8.8", true, true, true},
		{"2001:4860:4860::8888", true, true, true},
		{"10.1.2.3", true, false, true},
		{"10.2.2.3", true, false, false},
		{"192.168.1.1", true, false, false},
		{"172.16.0.1", true, false, false},
		{"fd00::1", true, false, false},
		{"127.0.0.1", false, false, true},
		{"::1", false, false, false},
		{"0.0.0.0", false, false, false},
		{"100.64.1.1", false, false, true},
		{"169.254.169.254", false, false, false}, // metadata: never, even named as an exception
		{"fe80::1", false, false, false},
		{"::ffff:127.0.0.1", false, false, true},
	} {
		ip := net.ParseIP(c.ip)
		for _, p := range []struct {
			name string
			pol  Policy
			want bool
		}{{"on-premise", onPrem, c.onPrem}, {"cloud18", cloud, c.cloud}, {"exceptions", exceptions, c.withException}} {
			if got := p.pol.Check(ip) == nil; got != p.want {
				t.Errorf("%s %s: allowed %v, want %v", p.name, c.ip, got, p.want)
			}
		}
	}
}

func TestParseNetworksRefusesGarbage(t *testing.T) {
	if _, err := ParseNetworks("10.0.0.0/8, nonsense"); err == nil {
		t.Fatal("a word was accepted as a network")
	}
	if n, err := ParseNetworks(""); err != nil || len(n) != 0 {
		t.Fatalf("empty list: %v %v", n, err)
	}
}

// A redirect is connected through the same check: a redirect to a private address is refused.
func TestClientRefusesARedirectToAPrivateAddress(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/redirect" {
			http.Redirect(w, r, "http://10.255.255.1/hook", http.StatusFound)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	p := Policy{Allowed: mustAllowed(t, "127.0.0.1")} // the test server only
	c := p.HTTPClient(5 * time.Second)
	resp, err := c.Get(srv.URL + "/ok")
	if err != nil {
		t.Fatalf("an allowed address: %v", err)
	}
	resp.Body.Close()
	if _, err := c.Get(srv.URL + "/redirect"); err == nil || !strings.Contains(err.Error(), "private address") {
		t.Fatalf("redirect to a private address: %v", err)
	}
	if _, err := Strict.HTTPClient(5 * time.Second).Get(srv.URL + "/ok"); err == nil {
		t.Fatal("the strict policy reached a loopback address")
	}
}
