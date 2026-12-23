// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package opensvc

import (
	"bytes"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/signal18/replication-manager/config"
)

// The routes of an app on the gateway: HAProxy fragments written as config keys of the gateway
// service (haproxy.cfg.d/...), merged on its nodes by its task#mergecfg. Which routes, their
// validation, the conflicts between apps and their DNS are the common code's; the backend builds
// the fragments and publishes them (a leftover of the OpenSVC backend until the routes are common
// code over the gateway's SetConfigKey, SERVICE_DESCRIPTION.md section 8).

// AppDNSName is the name the gateway reaches an app's instances by:
// <app>.<namespace>.svc.<orchestrator cluster>.
func AppDNSName(app, namespace, orchestratorCluster string) string {
	return app + "." + namespace + ".svc." + orchestratorCluster
}

// AppRouteFragmentPrefix returns the shared prefix for all HAProxy fragment keys owned by this
// app, matching the origin/develop naming convention.
func AppRouteFragmentPrefix(opensvcDNS string) string {
	return "haproxy.cfg.d/" + opensvcDNS + "_"
}

// StaleBranchRoutePrefix is the prefix of the fragments of a former naming scheme
// (haproxy.cfg.d/repman_<cluster>_<app>_<routeToken>.cfg), always removed.
func StaleBranchRoutePrefix(namespace, app string) string {
	return "haproxy.cfg.d/repman_" + namespace + "_" + app + "_"
}

// SanitizeRouteNameToken replaces characters that are unsafe in HAProxy object names and
// OpenSVC config keys with '_', preserving HAProxy-safe chars ([A-Za-z0-9._:-]) so distinct
// CNAMEs remain distinct.
func SanitizeRouteNameToken(s string) string {
	return strings.Map(func(r rune) rune {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') ||
			r == '_' || r == '-' || r == '.' || r == ':' {
			return r
		}
		return '_'
	}, s)
}

// BuildRouteObjectName is the HAProxy object name of a route.
func BuildRouteObjectName(route config.Route, opensvcDNS string) string {
	if route.Mode == "port" {
		return opensvcDNS + "_" + SanitizeRouteNameToken(route.CName) + "_" + route.SourcePort + "_" + route.DestinationPort
	}
	return opensvcDNS + "_" + route.DestinationPort
}

// NormalizeRouteCNAME lowercases a CNAME and trims surrounding whitespace and any trailing dot,
// matching the canonical DNS wire format used in HAProxy rules.
func NormalizeRouteCNAME(cname string) string {
	return strings.ToLower(strings.TrimRight(strings.TrimSpace(cname), "."))
}

// BuildGroupedHostRouteFragment generates a single HAProxy config fragment for all host routes
// sharing the same destination port. Multiple CNAMEs produce multiple use_backend rules in the
// shared 'frontend https' block. All CNAMEs are normalized before being emitted.
//
// A host route is always served over https by the gateway, so its backend tells the app with
// X-Forwarded-Proto (set, never added: a client cannot inject its own). An app that rebuilds its
// URL from the request otherwise believes it is plain http: Mattermost sent an http redirect_uri
// to its OAuth provider at the code exchange and every GitLab sign-in failed with invalid_grant
// (#2252). The gateway's head template may set it too; the backend does not depend on it.
func BuildGroupedHostRouteFragment(routes []config.Route, opensvcDNS string, numBE int) (fragmentKey, haproxyfragment string, err error) {
	if len(routes) == 0 {
		return "", "", errors.New("buildGroupedHostRouteFragment: no routes provided")
	}
	destPort := routes[0].DestinationPort
	backend := opensvcDNS + "_" + destPort
	fragmentKey = "haproxy.cfg.d/" + backend

	var frontendLines strings.Builder
	for _, r := range routes {
		cname := NormalizeRouteCNAME(r.CName)
		fmt.Fprintf(&frontendLines, "    use_backend %s if { hdr(host) -i %s }\n", backend, cname)
	}

	haproxyfragment = fmt.Sprintf(`
frontend https
%s
backend %s
    cookie SERVER insert indirect nocache dynamic
    balance roundrobin
    dynamic-cookie-key mysecretphrase
    option http-server-close
    http-request set-header X-Forwarded-Proto https
    timeout connect 10s
    timeout server 5m
    timeout tunnel 1h
%s    server-template srv %d %s:%s resolvers cluster check init-addr none
`, frontendLines.String(), backend, RouteHealthCheckLines(routes[0]), numBE, opensvcDNS, destPort)
	return fragmentKey, haproxyfragment, nil
}

// RouteHealthCheckLines turns the route's monitor, when it has a path, into the gateway's own
// health check on the backend: an instance whose health path stops answering the expected status
// leaves the rotation instead of answering in turn with the healthy ones (the arbitrator instance
// cut from its store kept answering "looser" for 75 minutes behind an L4 check, #1929). No
// monitor, or no path: the L4 check as before.
func RouteHealthCheckLines(r config.Route) string {
	if r.Monitor == nil {
		return ""
	}
	m := *r.Monitor
	m.Normalize()
	path := strings.TrimSpace(m.Path)
	if path == "" || path == "/" {
		return ""
	}
	if !healthCheckPathRe.MatchString(path) {
		return "" // a path that could carry a directive never reaches the gateway config
	}
	status := strings.TrimSpace(m.ExpectStatus)
	if status == "" {
		status = "200"
	}
	if !healthCheckStatusRe.MatchString(status) {
		return ""
	}
	return fmt.Sprintf("    option httpchk GET %s\n    http-check expect status %s\n", path, status)
}

// A health path is a plain URL path (no whitespace, no quotes), a status three digits.
var (
	healthCheckPathRe   = regexp.MustCompile(`^/[A-Za-z0-9._~%/?=&:-]*$`)
	healthCheckStatusRe = regexp.MustCompile(`^[1-5][0-9]{2}$`)
)

// BuildRouteFragment generates the HAProxy config fragment and its gateway fragment key for the
// given route. It does not perform DNS provisioning.
//
// For port routes the listener binds on cname:sourcePort so the gateway resolves the CNAME
// itself; repman does not need to know the VIP.
func BuildRouteFragment(route config.Route, opensvcDNS string, numBE int) (fragmentKey, haproxyfragment string, err error) {
	routeName := BuildRouteObjectName(route, opensvcDNS)
	fragmentKey = "haproxy.cfg.d/" + routeName

	switch route.Mode {
	case "port":
		frontend := routeName + "_frontend"
		backend := routeName + "_backend"
		if route.Protocol == "tcp" {
			haproxyfragment = fmt.Sprintf(`
frontend %s
    bind %s:%s
    mode tcp
    default_backend %s

backend %s
    mode tcp
    balance leastconn
    default-server inter 5s fastinter 2s downinter 10s fall 3 rise 2
    server-template srv %d %s:%s resolvers cluster check init-addr none
`, frontend, route.CName, route.SourcePort, backend, backend, numBE, opensvcDNS, route.DestinationPort)
		} else {
			haproxyfragment = fmt.Sprintf(`
frontend %s
    bind %s:%s
    mode http
    option forwardfor
    default_backend %s

backend %s
    mode http
    balance leastconn
    option http-server-close
    timeout connect 10s
    timeout server 5m
    timeout tunnel 1h
    default-server inter 5s fastinter 2s downinter 10s fall 3 rise 2
%s    server-template srv %d %s:%s resolvers cluster check init-addr none
`, frontend, route.CName, route.SourcePort, backend, backend, RouteHealthCheckLines(route), numBE, opensvcDNS, route.DestinationPort)
		}
	default:
		return "", "", fmt.Errorf("buildRouteFragment: unsupported mode %q — host routes must use buildGroupedHostRouteFragment", route.Mode)
	}
	return fragmentKey, haproxyfragment, nil
}

// ErrSlice is the failures of the merge task on the gateway's nodes, one per line.
type ErrSlice []error

func (e ErrSlice) Error() string {
	var buf bytes.Buffer
	for i, err := range e {
		if i > 0 {
			buf.WriteString("\n")
		}
		buf.WriteString(err.Error())
	}
	return buf.String()
}

// RoutePublication is an app's routes as the gateways get them.
type RoutePublication struct {
	// App and AppID name the app in the log lines and the errors.
	App   string
	AppID string
	// Namespace is the cluster's namespace (the merge task runs there).
	Namespace string
	// Gateways are the gateway services (namespace/svc/name), validated by the common code.
	Gateways []string
	// OwnerPrefix and StaleBranchPrefix: the fragments of the app already on a gateway.
	OwnerPrefix       string
	StaleBranchPrefix string
	// Desired is fragment key -> fragment.
	Desired map[string]string
}

// PublishRoutes writes the app's fragments on every gateway: the app's fragments no longer
// desired and those of the former naming scheme deleted, the desired ones upserted, then the
// merge task run on each node of the gateway.
func (b *Backend) PublishRoutes(p RoutePublication) error {
	svc := b.Svc
	for _, gwRef := range p.Gateways { // #1873: publish on every gateway
		gwNamespace, gwService, _ := config.GatewayServiceParts(gwRef)
		existingKeys, listErr := svc.ListConfigKeys(gwNamespace, gwService)
		if listErr != nil {
			return fmt.Errorf("cannot list gateway config keys for stale-fragment cleanup (app %s): %w", p.App, listErr)
		}

		for _, key := range existingKeys {
			isOwned := strings.HasPrefix(key, p.OwnerPrefix)
			isStaleBranch := strings.HasPrefix(key, p.StaleBranchPrefix)
			if !isOwned && !isStaleBranch {
				continue
			}
			if isOwned {
				if _, stillWanted := p.Desired[key]; stillWanted {
					continue
				}
			}
			// Branch-specific repman_ keys are always stale once we reconcile with
			// the restored origin/develop naming scheme.
			b.LogModule(config.ConstLogModGeneral, config.LvlInfo,
				"Deleting stale route fragment key=%s (app %s)", key, p.App)
			if delErr := svc.DeleteConfigKeyValue(gwNamespace, gwService, key); delErr != nil {
				return fmt.Errorf("failed to delete stale fragment key=%s (app %s): %w", key, p.App, delErr)
			}
		}

		// upsert desired fragments
		for key, frag := range p.Desired {
			b.LogModule(config.ConstLogModGeneral, config.LvlInfo,
				"Upserting route fragment key=%s (app %s)", key, p.App)
			if err := svc.CreateConfigKeyValue(gwNamespace, gwService, key, frag); err != nil {
				return fmt.Errorf("failed to upsert fragment %s: %w", key, err)
			}
		}

		// run mergecfg on all gateway nodes
		nodes, err := svc.GetServiceNodeFromState(gwRef)
		if err != nil {
			b.Log(config.LvlErr, "Cannot find node of gateway service: %s", err)
			return err
		}

		var errtask ErrSlice
		for _, node := range nodes {
			b.LogModule(config.ConstLogModGeneral, config.LvlInfo,
				"Merging app route fragments for %s on host %s", p.AppID, node)
			if err := svc.RunTask(p.Namespace, gwRef, node, "task#mergecfg", ""); err != nil {
				b.Log(config.LvlErr, "Cannot aggregate gateway fragments: %s", err)
				errtask = append(errtask, err)
			}
		}

		if len(errtask) > 0 {
			return ErrSlice(errtask)
		}
	}
	return nil
}

// WithdrawRoutes deletes the fragments of an app (ownerPrefix, staleBranchPrefix) from one
// gateway service.
func (b *Backend) WithdrawRoutes(gwNamespace, gwService, app, ownerPrefix, staleBranchPrefix string) error {
	svc := b.Svc
	existingKeys, err := svc.ListConfigKeys(gwNamespace, gwService)
	if err != nil {
		return fmt.Errorf("cannot list gateway config keys for conflict withdrawal (app %s): %w", app, err)
	}

	var errs []error
	for _, key := range existingKeys {
		if !strings.HasPrefix(key, ownerPrefix) && !strings.HasPrefix(key, staleBranchPrefix) {
			continue
		}
		b.LogModule(config.ConstLogModGeneral, config.LvlInfo,
			"Withdrawing stale gateway fragment key=%s for conflicted app %s", key, app)
		if delErr := svc.DeleteConfigKeyValue(gwNamespace, gwService, key); delErr != nil {
			errs = append(errs, fmt.Errorf("failed to delete fragment key=%s (app %s): %w", key, app, delErr))
		}
	}
	return errors.Join(errs...)
}
