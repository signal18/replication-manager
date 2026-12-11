// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

// Package netguard decides which addresses replication-manager may connect to on behalf of a URL a
// user configured (a git repository, an alert webhook), and gives the HTTP clients that enforce it
// at connection time and on every redirect. One implementation for every such client.
package netguard

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"time"
)

func mustNets(cidrs ...string) []*net.IPNet {
	nets := make([]*net.IPNet, 0, len(cidrs))
	for _, c := range cidrs {
		if _, n, err := net.ParseCIDR(c); err == nil {
			nets = append(nets, n)
		}
	}
	return nets
}

var (
	// linkLocal holds the cloud metadata services (169.254.169.254, fd00:ec2::254 is ULA): refused
	// whatever the policy and its exceptions.
	linkLocal = mustNets("169.254.0.0/16", "fe80::/10")
	// internal: loopback, unspecified, shared address space (CGNAT): refused unless an exception
	// names them.
	internal = mustNets("127.0.0.0/8", "0.0.0.0/8", "100.64.0.0/10", "::1/128", "::/128")
	// private: RFC 1918 and IPv6 unique local: refused unless the policy allows private networks or
	// an exception names them.
	private = mustNets("10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16", "fc00::/7")
)

func inNets(nets []*net.IPNet, ip net.IP) bool {
	for _, n := range nets {
		if n.Contains(ip) {
			return true
		}
	}
	return false
}

// Policy is what a client may reach. The zero value is the strict policy: no private, no
// internal network, no exception.
type Policy struct {
	// AllowPrivate lets RFC 1918 and IPv6 unique local addresses through (an on-premise
	// replication-manager whose chat server is on its own network).
	AllowPrivate bool
	// Allowed are exceptions: networks reached even when private or internal; never the
	// link-local and metadata ranges.
	Allowed []*net.IPNet
}

// Strict is the policy of the clients that must never reach an internal address (git).
var Strict = Policy{}

// ErrBlocked is the error of a refused address.
var ErrBlocked = errors.New("address not allowed")

// Check refuses an address the policy does not allow. The error names the address, never a URL.
func (p Policy) Check(ip net.IP) error {
	if ip == nil {
		return fmt.Errorf("%w: no address", ErrBlocked)
	}
	if inNets(linkLocal, ip) {
		return fmt.Errorf("%w: %s is link-local or a metadata service", ErrBlocked, ip)
	}
	if inNets(p.Allowed, ip) {
		return nil
	}
	if inNets(internal, ip) || ip.IsUnspecified() || ip.IsLoopback() {
		return fmt.Errorf("%w: %s is an internal address", ErrBlocked, ip)
	}
	if inNets(private, ip) && !p.AllowPrivate {
		return fmt.Errorf("%w: %s is a private address", ErrBlocked, ip)
	}
	return nil
}

// ParseNetworks reads a list of networks (CIDR or a single address), separated by commas or
// spaces. An empty list is no network.
func ParseNetworks(list string) ([]*net.IPNet, error) {
	out := make([]*net.IPNet, 0)
	for _, f := range strings.FieldsFunc(list, func(r rune) bool { return r == ',' || r == ' ' || r == '\t' || r == '\n' }) {
		if !strings.Contains(f, "/") {
			ip := net.ParseIP(f)
			if ip == nil {
				return nil, fmt.Errorf("%q is neither a network nor an address", f)
			}
			if ip.To4() != nil {
				f += "/32"
			} else {
				f += "/128"
			}
		}
		_, n, err := net.ParseCIDR(f)
		if err != nil {
			return nil, fmt.Errorf("%q is not a network: %w", f, err)
		}
		out = append(out, n)
	}
	return out, nil
}

// DialContext connects only to an address the policy allows: checked at connection time, after
// the name resolution, so a name that resolves elsewhere later is checked too.
func (p Policy) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, fmt.Errorf("invalid address %q: %w", addr, err)
	}
	d := &net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}
	if ip := net.ParseIP(host); ip != nil {
		if err := p.Check(ip); err != nil {
			return nil, err
		}
		return d.DialContext(ctx, network, addr)
	}
	rctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	ips, err := net.DefaultResolver.LookupIPAddr(rctx, host)
	if err != nil {
		return nil, fmt.Errorf("name resolution failed: %w", err)
	}
	for _, a := range ips {
		if err := p.Check(a.IP); err != nil {
			return nil, err
		}
	}
	if len(ips) == 0 {
		return nil, fmt.Errorf("%w: no address", ErrBlocked)
	}
	return d.DialContext(ctx, network, net.JoinHostPort(ips[0].IP.String(), port))
}

// HTTPClient is a client that reaches only what the policy allows, follows at most 3 redirects
// (each one connected through the same check), and gives up after timeout (0: no client timeout,
// the caller's context decides).
func (p Policy) HTTPClient(timeout time.Duration) *http.Client {
	return &http.Client{
		Timeout: timeout,
		Transport: &http.Transport{
			Proxy:                 nil,
			DialContext:           p.DialContext,
			TLSHandshakeTimeout:   10 * time.Second,
			ResponseHeaderTimeout: 30 * time.Second,
			MaxIdleConns:          10,
			IdleConnTimeout:       90 * time.Second,
		},
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 3 {
				return errors.New("too many redirects")
			}
			return nil
		},
	}
}

var webhookPolicy atomic.Pointer[Policy]

// SetWebhookPolicy is the policy of the alert webhooks, set from the server configuration
// (alert-webhook-allowed-networks, Cloud18 or on-premise) at start and when it changes.
func SetWebhookPolicy(p Policy) { webhookPolicy.Store(&p) }

// WebhookPolicy is the current policy of the alert webhooks: strict until the server sets it.
func WebhookPolicy() Policy {
	if p := webhookPolicy.Load(); p != nil {
		return *p
	}
	return Strict
}

// WebhookClient is the HTTP client of an alert webhook send: the current webhook policy, the
// send's timeout.
func WebhookClient(timeout time.Duration) *http.Client {
	return WebhookPolicy().HTTPClient(timeout)
}
