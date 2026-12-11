package server

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	gitclient "github.com/go-git/go-git/v5/plumbing/transport/client"
	githttp "github.com/go-git/go-git/v5/plumbing/transport/http"
	"github.com/signal18/replication-manager/utils/netguard"
)

// isPrivateIP: an address the git clients must never reach (netguard.Strict: loopback, private,
// link-local and metadata, shared address space, unspecified). One implementation with the alert
// webhooks' guard (utils/netguard).
func isPrivateIP(ip net.IP) bool {
	return netguard.Strict.Check(ip) != nil
}

// isSSRFTarget returns true when repoURL should be blocked.
// Enforces scheme allowlist, IP-literal blocking, and DNS resolution checking.
// DNS resolution failure is treated as a block (fail-closed).
func isSSRFTarget(repoURL string) bool {
	raw := repoURL
	if !strings.Contains(raw, "://") && !strings.HasPrefix(raw, "git@") {
		raw = "https://" + raw
	}

	var host string
	if strings.HasPrefix(repoURL, "git@") {
		// SSH short form: git@host:path — extract hostname only.
		// No early return here: host falls through to the IP-literal check and
		// DNS resolution below, so SSH hostnames receive the same validation
		// as HTTPS ones. (safeDialContext covers HTTP/HTTPS at connect-time;
		// SSH transport requires key negotiation, so the residual risk is lower.)
		part := strings.TrimPrefix(repoURL, "git@")
		if idx := strings.Index(part, ":"); idx != -1 {
			host = part[:idx]
		}
	} else {
		u, err := url.Parse(raw)
		if err != nil {
			return true
		}
		if u.Scheme != "http" && u.Scheme != "https" {
			return true
		}
		host = u.Hostname()
	}

	if host == "" {
		return true
	}

	// Well-known loopback names — skip DNS round-trip.
	switch strings.ToLower(host) {
	case "localhost", "ip6-localhost", "ip6-loopback":
		return true
	}

	// IP literal: check directly.
	if ip := net.ParseIP(host); ip != nil {
		return isPrivateIP(ip)
	}

	// Hostname: resolve and check every returned address (SSH and HTTPS).
	// Fail-closed on DNS error to prevent unknown destinations.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	addrs, err := net.DefaultResolver.LookupIPAddr(ctx, host)
	if err != nil {
		return true
	}
	for _, a := range addrs {
		if isPrivateIP(a.IP) {
			return true
		}
	}
	return false
}

// safeDialContext checks the connection target at TCP-connect time (DNS rebinding between the URL
// check and the connection, redirects to an internal address): netguard.Strict.
func safeDialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	return netguard.Strict.DialContext(ctx, network, addr)
}

// safeGitHTTPClient is an http.Client used for all go-git HTTP/HTTPS operations.
// It enforces SSRF protection at connection time and on every redirect.
var safeGitHTTPClient = &http.Client{
	Transport: &http.Transport{
		DialContext:           safeDialContext,
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: 30 * time.Second,
		MaxIdleConns:          10,
		IdleConnTimeout:       90 * time.Second,
	},
	// No client-level Timeout: all callers pass a context deadline, which
	// cancels first. A fixed client Timeout would conflict with per-request
	// context timeouts and is never reached in practice.
	CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if isSSRFTarget(req.URL.String()) {
			return errors.New("redirect to private/internal address blocked")
		}
		if len(via) >= 3 {
			return errors.New("too many redirects")
		}
		return nil
	},
}

func init() {
	// Replace go-git's default HTTP/HTTPS transports globally so every outbound
	// git operation in this process uses the safe client. This applies to
	// GetRepositoryTree, CheckRepo, DownloadFileFromRepo, and any future go-git
	// calls added to the codebase.
	gitclient.InstallProtocol("https", githttp.NewClient(safeGitHTTPClient))
	gitclient.InstallProtocol("http", githttp.NewClient(safeGitHTTPClient))
}
