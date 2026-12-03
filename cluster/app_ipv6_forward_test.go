// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"strings"
	"sync"
	"testing"

	"github.com/signal18/replication-manager/config"
)

func TestParseAppIPv6ForwardPorts(t *testing.T) {
	for _, c := range []struct {
		in   string
		want string
		bad  bool
	}{
		{"", "", false},
		{"9306 9308 9312", "9306 9308 9312", false},
		{"9306,9306, 9312", "9306 9312", false},
		{"0", "", true},
		{"65536", "", true},
		{"9306;rm", "", true},
		{"1 2 3 4 5 6 7 8 9", "", true},
	} {
		got, err := ParseAppIPv6ForwardPorts(c.in)
		if (err != nil) != c.bad {
			t.Fatalf("%q: error %v, want error %v", c.in, err, c.bad)
		}
		if !c.bad && strings.Join(got, " ") != c.want {
			t.Fatalf("%q: %v, want %q", c.in, got, c.want)
		}
	}
}

func TestAppIPv6ForwardSection(t *testing.T) {
	cl := &Cluster{Conf: &config.Config{ProvType: "docker", ProvAppIPv6Forward: true}}
	app := &App{Name: "manticore1", AppConfig: &config.AppConfig{AppIPv6ForwardPorts: "9306 9312"}, Mutex: &sync.Mutex{}, ClusterGroup: cl}

	s := cl.openSVCAppIPv6ForwardSection(app)
	if s == nil {
		t.Fatal("no section for an app with ports")
	}
	if s["netns"] != "container#01" || s["image"] != appIPv6ForwardImage || s["entrypoint"] != "/bin/sh" {
		t.Fatalf("section %v", s)
	}
	cmd := s["command"]
	for _, want := range []string{`P="9306 9312"`, "socat TCP6-LISTEN:$p,bind=[$a],fork,reuseaddr,max-children=128 TCP4:127.0.0.1:$p", "scope global"} {
		if !strings.Contains(cmd, want) {
			t.Fatalf("command %q lacks %q", cmd, want)
		}
	}
	// an OpenSVC reference is {...}: the script must carry none, nor a line break
	if strings.ContainsAny(cmd, "{}\n\r") {
		t.Fatalf("command %q has braces or a line break", cmd)
	}
	// the off switches: the cluster's, the app's empty value, a service not made of containers
	cl.Conf.ProvAppIPv6Forward = false
	if cl.openSVCAppIPv6ForwardSection(app) != nil {
		t.Fatal("section with prov-app-ipv6-forward off")
	}
	cl.Conf.ProvAppIPv6Forward = true
	app.AppConfig.AppIPv6ForwardPorts = ""
	if cl.openSVCAppIPv6ForwardSection(app) != nil {
		t.Fatal("section without ports")
	}
	app.AppConfig.AppIPv6ForwardPorts = "9306"
	cl.Conf.ProvType = "package"
	if cl.openSVCAppIPv6ForwardSection(app) != nil {
		t.Fatal("section on a package service")
	}
}
