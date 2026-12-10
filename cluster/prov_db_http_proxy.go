// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"fmt"
	"net/url"
	"strings"
)

// The declared HTTP proxy of the database containers (prov-db-http-proxy, prov-db-no-proxy).
//
// An infrastructure whose containers have IPv6 addresses only reaches an IPv4-only service
// (an S3 storage of a partner, the Cloud18 storage) through its proxy. A database needs it for
// what it fetches over HTTP(S): the S3 storage engine (libmarias3 uses libcurl, which reads
// http_proxy / https_proxy / no_proxy from the environment), ColumnStore's and DuckDB's storage.
// The proxy is written in the environment of the database container only: the replication, the
// CDC and the monitoring speak the MySQL protocol, which no HTTP proxy variable touches, and the
// jobs and sensor containers keep their own environment. See
// doc/implementation/cluster/DB_HTTP_PROXY.md.

// dbHTTPProxyDefaultNoProxy: never through the proxy, whatever the setting adds.
const dbHTTPProxyDefaultNoProxy = "localhost,127.0.0.1,::1,.svc.{clustername}"

// parseDBHTTPProxy reads prov-db-http-proxy: one URL for every node, or node=URL pairs
// separated by commas. It returns the URL for every node ("" when pairs are given) and the
// per-node URLs.
func parseDBHTTPProxy(value string) (all string, byNode map[string]string, err error) {
	value = strings.TrimSpace(value)
	byNode = map[string]string{}
	if value == "" {
		return "", byNode, nil
	}
	if !strings.Contains(value, "=") {
		return value, byNode, checkProxyURL(value)
	}
	for _, pair := range strings.Split(value, ",") {
		pair = strings.TrimSpace(pair)
		if pair == "" {
			continue
		}
		node, u, ok := strings.Cut(pair, "=")
		node, u = strings.TrimSpace(node), strings.TrimSpace(u)
		if !ok || node == "" {
			return "", nil, fmt.Errorf("prov-db-http-proxy: %q is not node=URL", pair)
		}
		if err := checkProxyURL(u); err != nil {
			return "", nil, err
		}
		byNode[node] = u
	}
	return "", byNode, nil
}

// checkProxyURL refuses what would break the environment line or is not an http(s) proxy URL.
func checkProxyURL(u string) error {
	if strings.ContainsAny(u, " \t\r\n\"'{}") {
		return fmt.Errorf("prov-db-http-proxy: %q holds a space, a quote or a brace", u)
	}
	p, err := url.Parse(u)
	if err != nil || (p.Scheme != "http" && p.Scheme != "https") || p.Host == "" {
		return fmt.Errorf("prov-db-http-proxy: %q is not an http:// or https:// proxy URL", u)
	}
	return nil
}

// checkNoProxy refuses what would break the environment line.
func checkNoProxy(v string) error {
	if strings.ContainsAny(v, " \t\r\n\"'{}") {
		return fmt.Errorf("prov-db-no-proxy: %q holds a space, a quote or a brace: names and ranges separated by commas", v)
	}
	return nil
}

// dbHTTPProxyFor is the proxy URL of a database on the node, "" for none.
func (cluster *Cluster) dbHTTPProxyFor(node string) string {
	all, byNode, err := parseDBHTTPProxy(cluster.Conf.ProvDBHttpProxy)
	if err != nil {
		return ""
	}
	if all != "" {
		return all
	}
	return byNode[node]
}

// dbProxyEnvironment is what the database container's environment line gets for the node: the
// proxy variables, lower and upper case (libcurl reads the lower case ones, other tools the
// upper case), and no_proxy; empty without a proxy for that node.
func (cluster *Cluster) dbProxyEnvironment(node string) string {
	proxy := cluster.dbHTTPProxyFor(node)
	if proxy == "" {
		return ""
	}
	noProxy := dbHTTPProxyDefaultNoProxy
	if extra := strings.Trim(strings.TrimSpace(cluster.Conf.ProvDBNoProxy), ","); extra != "" && checkNoProxy(extra) == nil {
		noProxy += "," + extra
	}
	return fmt.Sprintf(" http_proxy=%[1]s https_proxy=%[1]s HTTP_PROXY=%[1]s HTTPS_PROXY=%[1]s no_proxy=%[2]s NO_PROXY=%[2]s", proxy, noProxy)
}

// SetProvDBHttpProxy sets prov-db-http-proxy, refusing a value that does not parse. The
// databases get it at the next push of their service definition (update-opensvc-template) and
// restart.
func (cluster *Cluster) SetProvDBHttpProxy(value string) error {
	value = strings.TrimSpace(value)
	if _, _, err := parseDBHTTPProxy(value); err != nil {
		return err
	}
	cluster.Conf.ProvDBHttpProxy = value
	return nil
}

// SetProvDBNoProxy sets prov-db-no-proxy.
func (cluster *Cluster) SetProvDBNoProxy(value string) error {
	value = strings.TrimSpace(value)
	if err := checkNoProxy(value); err != nil {
		return err
	}
	cluster.Conf.ProvDBNoProxy = value
	return nil
}
