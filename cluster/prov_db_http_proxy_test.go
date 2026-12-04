// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"strings"
	"testing"
)

func TestDBHTTPProxyEnvironment(t *testing.T) {
	cl, _ := newTestClusterForS3(t)
	// none: nothing in the environment
	if env := cl.dbProxyEnvironment("cl1n1"); env != "" {
		t.Fatalf("no proxy: got %q", env)
	}
	// one URL for every node
	if err := cl.SetProvDBHttpProxy("http://[2001:db8::1]:3128"); err != nil {
		t.Fatal(err)
	}
	env := cl.dbProxyEnvironment("any")
	for _, want := range []string{" http_proxy=http://[2001:db8::1]:3128", " https_proxy=http://[2001:db8::1]:3128",
		" HTTPS_PROXY=http://[2001:db8::1]:3128", " no_proxy=localhost,127.0.0.1,::1,.svc.{clustername}", " NO_PROXY="} {
		if !strings.Contains(env, want) {
			t.Errorf("missing %q in %q", want, env)
		}
	}
	// one per node: each database its node's proxy, none for an unlisted node
	if err := cl.SetProvDBHttpProxy("cl1n1=http://[2001:db8:1::1]:3128, cl1n2=http://[2001:db8:2::1]:3128"); err != nil {
		t.Fatal(err)
	}
	if env := cl.dbProxyEnvironment("cl1n2"); !strings.Contains(env, "https_proxy=http://[2001:db8:2::1]:3128 ") {
		t.Errorf("cl1n2: %q", env)
	}
	if env := cl.dbProxyEnvironment("cl1n1"); !strings.Contains(env, "https_proxy=http://[2001:db8:1::1]:3128 ") {
		t.Errorf("cl1n1: %q", env)
	}
	if env := cl.dbProxyEnvironment("other"); env != "" {
		t.Errorf("unlisted node: %q", env)
	}
	// more exclusions are appended, the defaults stay
	if err := cl.SetProvDBNoProxy("2001:db8::/32,.example.com"); err != nil {
		t.Fatal(err)
	}
	if env := cl.dbProxyEnvironment("cl1n1"); !strings.Contains(env, "no_proxy=localhost,127.0.0.1,::1,.svc.{clustername},2001:db8::/32,.example.com ") {
		t.Errorf("no_proxy: %q", env)
	}
	// refused: not a URL, a space (it would split the environment line), a brace, a bad pair
	for _, bad := range []string{"squid:3128", "http://a b:3128", "http://{env.x}:3128", "=http://h:1", "ftp://h:21", "cl1n1=nourl"} {
		if err := cl.SetProvDBHttpProxy(bad); err == nil {
			t.Errorf("%q must be refused", bad)
		}
	}
	if cl.Conf.ProvDBHttpProxy != "cl1n1=http://[2001:db8:1::1]:3128, cl1n2=http://[2001:db8:2::1]:3128" {
		t.Errorf("a refused value changed the setting: %q", cl.Conf.ProvDBHttpProxy)
	}
	if err := cl.SetProvDBNoProxy("a b"); err == nil {
		t.Error("a space in no_proxy must be refused")
	}
	// cleared: none again
	if err := cl.SetProvDBHttpProxy(""); err != nil || cl.dbProxyEnvironment("cl1n1") != "" {
		t.Fatalf("clear: %v %q", err, cl.dbProxyEnvironment("cl1n1"))
	}
}
