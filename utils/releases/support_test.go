// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package releases

import "testing"

func TestSupportOf(t *testing.T) {
	table, _, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	cat := &Catalog{Table: table, Tags: map[string][]Tag{
		"clickhouse/clickhouse-server": {{Name: "26.8.57.3"}, {Name: "26.8.60.1"}, {Name: "26.9.2.5"}, {Name: "26.8"}},
		"valkey/valkey":                {{Name: "8.0.4"}, {Name: "8.1.12"}, {Name: "8.1.13"}},
		"elasticsearch":                {{Name: "8.17.4"}, {Name: "8.19.7"}},
		"postgres":                     {{Name: "17.12"}, {Name: "17.9"}, {Name: "17.12-alpine"}, {Name: "18.7"}},
	}}
	ch := cat.SupportOf("clickhouse", "26.8.57.3")
	if !ch.Known || !ch.LTS || ch.Line != "26.8" || ch.LatestOfLine != "26.8.60.1" || ch.Source == "" {
		t.Fatalf("clickhouse: %+v", ch)
	}
	vk := cat.SupportOf("valkey", "8.0.4")
	if vk.LTS || !vk.HasLTS || vk.EndOfSupport != "2027-09-15" || vk.NextLTS != "8.1.13" {
		t.Fatalf("valkey 8.0: %+v", vk)
	}
	es := cat.SupportOf("elasticsearch", "8.17.4")
	if es.LTS || es.HasLTS || es.EndOfSupport != "2027-07-15" || es.LatestOfLine != "8.17.4" {
		t.Fatalf("elasticsearch 8.17: %+v", es)
	}
	pg := cat.SupportOf("PostgreSQL", "17.12.0")
	if !pg.Known || pg.HasLTS || pg.Line != "17" || pg.EndOfSupport != "2029-11-08" || pg.LatestOfLine != "17.12" {
		t.Fatalf("postgresql 17: %+v", pg)
	}
	mc := cat.SupportOf("memcached", "1.6.45")
	if !mc.Known || mc.HasLTS || mc.LTS {
		t.Fatalf("memcached: %+v", mc)
	}
	if u := cat.SupportOf("nosuchproduct", "1.0.0"); u.Known {
		t.Fatalf("unknown flavor claimed: %+v", u)
	}
	if e := cat.SupportOf("clickhouse", ""); e.Known {
		t.Fatalf("no version: %+v", e)
	}
	if CompareReleases("26.8.57.3", "26.8.57.10") != -1 {
		t.Fatal("a fourth number orders as the build")
	}
}
