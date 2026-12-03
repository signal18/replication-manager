// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"fmt"
	"strconv"
	"strings"
)

// The IPv6 forward of an app (app-ipv6-forward-ports). Some images listen on IPv4 only and
// have no IPv6 listen syntax at all (Manticore 32: "listen = [::]:9306" is "invalid listen
// format"). On an IPv6-only network (RapidSpace: the containers have a public IPv6 address and
// no IPv4) such an app answers nothing, and its monitor fails with "connection refused". The
// forward is a sidecar sharing the app's network namespace that accepts on each global IPv6
// address of the namespace and relays to 127.0.0.1 on the same port (socat, appIPv6ForwardImage).
//
// It binds the addresses themselves, never [::]: a socket on [::] is dual-stack and collides
// with the image's own 0.0.0.0 listener ("Address already in use").
//
// Orchestrators (ORCHESTRATOR_INTERFACE.md, T7): what is forwarded and how is decided here,
// backend-neutral (appIPv6ForwardPorts, appIPv6ForwardScript). Each backend that provisions
// apps renders it in its own service shape:
//   - OpenSVC (docker, podman): a container#v6fwd section, netns container#01
//     (openSVCAppIPv6ForwardSection, added by openSVCAppTemplateSectionMap);
//   - Kubernetes: the same script as a sidecar container of the app's pod (a pod shares one
//     network namespace); not needed on a dual-stack cluster whose pods also carry IPv4. The
//     Kubernetes backend does not provision apps yet (its ProvisionAppService is the
//     unsupported adapter): it takes the same two functions when it does;
//   - localhost, on-premise, Proxmox, SlapOS: no app service is provisioned by repman, nothing
//     to render (the host's own network decides).

// maxAppIPv6ForwardPorts bounds the ports of one app (one socat process each per address).
const maxAppIPv6ForwardPorts = 8

// appIPv6ForwardImage is the sidecar's image, pinned (socat on alpine: its sh, ip, tr and cut).
const appIPv6ForwardImage = "alpine/socat:1.8.1.1"

// appIPv6ForwardMaxConns: the connections socat serves at once per port and address.
const appIPv6ForwardMaxConns = 128

// ParseAppIPv6ForwardPorts reads an app-ipv6-forward-ports value: space- or comma-separated
// ports 1-65535, each once, at most maxAppIPv6ForwardPorts; empty is no forward.
func ParseAppIPv6ForwardPorts(value string) ([]string, error) {
	fields := strings.FieldsFunc(value, func(r rune) bool { return r == ' ' || r == ',' || r == '\t' })
	if len(fields) > maxAppIPv6ForwardPorts {
		return nil, fmt.Errorf("app-ipv6-forward-ports: %d ports, at most %d", len(fields), maxAppIPv6ForwardPorts)
	}
	seen := map[int]bool{}
	var out []string
	for _, f := range fields {
		n, err := strconv.Atoi(f)
		if err != nil || n < 1 || n > 65535 {
			return nil, fmt.Errorf("app-ipv6-forward-ports: %q is not a port (1-65535)", f)
		}
		if seen[n] {
			continue
		}
		seen[n] = true
		out = append(out, strconv.Itoa(n))
	}
	return out, nil
}

// appIPv6ForwardPorts are the ports the app's service forwards from IPv6, none when the app
// sets none, the cluster switched the forward off (prov-app-ipv6-forward, T14), or the value
// is not valid (refused when it is set: app_set.go).
func (cluster *Cluster) appIPv6ForwardPorts(app *App) []string {
	if app == nil || app.AppConfig == nil || !cluster.Conf.ProvAppIPv6Forward {
		return nil
	}
	ports, err := ParseAppIPv6ForwardPorts(app.AppConfig.AppIPv6ForwardPorts)
	if err != nil {
		return nil
	}
	return ports
}

// appIPv6ForwardScript is the sidecar's shell script (alpine sh, one line, no braces: an
// OpenSVC reference is {...}): wait up to two minutes for the namespace's global IPv6
// addresses (the network resource may be set after the sidecar starts), then one socat per
// address and port, socat TCP6-LISTEN bound to the address relaying to TCP4 127.0.0.1; with none
// (an IPv4 network) it idles, harmless. It
// exits when every relay died, so the orchestrator sees the sidecar down.
func appIPv6ForwardScript(ports []string) string {
	return `P="` + strings.Join(ports, " ") + `"; i=0; A=""; ` +
		`while [ -z "$A" ] && [ $i -lt 60 ]; do A=$(ip -6 -o addr show scope global | tr -s " " | cut -d" " -f4 | cut -d/ -f1); [ -n "$A" ] || sleep 2; i=$((i+1)); done; ` +
		`if [ -z "$A" ]; then echo "no global IPv6 address: nothing to forward"; exec sleep 2147483647; fi; ` +
		`for a in $A; do for p in $P; do echo "forward [$a]:$p to 127.0.0.1:$p"; socat TCP6-LISTEN:$p,bind=[$a],fork,reuseaddr,max-children=` + strconv.Itoa(appIPv6ForwardMaxConns) + ` TCP4:127.0.0.1:$p & done; done; wait; exit 1`
}

// openSVCAppIPv6ForwardSection is the OpenSVC rendering of the forward: a socat
// container in the app's network namespace (container#01), nil when the app has no port to
// forward or the service is not made of containers.
func (cluster *Cluster) openSVCAppIPv6ForwardSection(app *App) map[string]string {
	ports := cluster.appIPv6ForwardPorts(app)
	if len(ports) == 0 || (cluster.Conf.ProvType != "docker" && cluster.Conf.ProvType != "podman") {
		return nil
	}
	return map[string]string{
		"type":          "docker",
		"image":         appIPv6ForwardImage,
		"netns":         "container#01",
		"detach":        "true",
		"rm":            "true",
		"start_timeout": app.GetStartTimeout(),
		"pull_timeout":  app.GetStartTimeout(),
		"entrypoint":    "/bin/sh",
		"command":       "-c '" + appIPv6ForwardScript(ports) + "'",
	}
}
