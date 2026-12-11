package dbhelper

import (
	"database/sql"
	"strings"
	"testing"
)

func TestPostgresRepointConninfo(t *testing.T) {
	in := "user=postgres password=s3cret channel_binding=prefer host=pg1.c.svc port=5432 sslmode=prefer"
	want := "user=postgres password=s3cret channel_binding=prefer host=pg2.c.svc port=5433 sslmode=prefer"
	if got := postgresRepointConninfo(in, "pg2.c.svc", "5433"); got != want {
		t.Fatalf("got %q", got)
	}
	// a quoted value, and a conninfo that names no host: both end on the new primary
	if got := postgresRepointConninfo("host='old one' user=u", "pg2", "5432"); got != "host=pg2 user=u port=5432" {
		t.Fatalf("got %q", got)
	}
	// "host=" inside another keyword's value is not the host keyword
	if got := postgresRepointConninfo("application_name=xhost=1 host=a port=1", "b", "2"); got != "application_name=xhost=1 host=b port=2" {
		t.Fatalf("got %q", got)
	}
	if got := postgresConninfoPass.ReplaceAllString("ALTER SYSTEM SET primary_conninfo = 'user=u password=s3cret host=a'", "password=<hidden>"); got != "ALTER SYSTEM SET primary_conninfo = 'user=u password=<hidden> host=a'" {
		t.Fatalf("password not hidden: %q", got)
	}
}

// A subscription's connection string is read by key, in any order (#2508): the positional read took
// the second word as the host and gave "port=5432" for a connection string that starts with the port.
func TestParsePostgresConninfo(t *testing.T) {
	cases := []struct {
		name, conninfo         string
		host, port, user, base string
	}{
		{"port first (found on a test cluster)", "port=5432 user=postgres dbname=postgres host=/var/run/postgresql", "/var/run/postgresql", "5432", "postgres", "postgres"},
		{"replication-manager's order", "dbname=postgres host=db1.c.svc.cloud18 user=repl port=5433 password=s3cret", "db1.c.svc.cloud18", "5433", "repl", "postgres"},
		{"a host starting with h, o, s or t", "host=srv1 port=5432 user=repl", "srv1", "5432", "repl", ""},
		{"spaces around =, quoted values, escapes", `host = 'my host' user='o\'brien' port =5434 application_name=a\ b`, "my host", "5434", "o'brien", ""},
		{"a URI", "postgresql://repl:s3cret@db1.c.svc:5435/app?sslmode=require", "db1.c.svc", "5435", "repl", "app"},
		{"a URI without port", "postgres://repl@db2.c.svc/app", "db2.c.svc", "", "repl", "app"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			opts, err := parsePostgresConninfo(tc.conninfo)
			if err != nil {
				t.Fatalf("parse: %v", err)
			}
			if opts["host"] != tc.host || opts["port"] != tc.port || opts["user"] != tc.user || opts["dbname"] != tc.base {
				t.Fatalf("host %q port %q user %q dbname %q", opts["host"], opts["port"], opts["user"], opts["dbname"])
			}
		})
	}
	if opts, _ := parsePostgresConninfo(`host='my host' user='o\'brien' port =5434 application_name=a\ b`); opts["application_name"] != "a b" {
		t.Fatalf("an escaped space in an unquoted value: %q", opts["application_name"])
	}
	for _, bad := range []string{"host", "host=a port", "host='unterminated", `host=a\`} {
		if _, err := parsePostgresConninfo(bad); err == nil {
			t.Errorf("%q must not parse", bad)
		}
	}
	if opts, err := parsePostgresConninfo("host=a port"); err == nil || opts["host"] != "a" {
		t.Fatalf("what is read before an error is kept: %v %v", opts, err)
	}
}

// The source of a subscription row comes from its connection string, which is then forgotten (it may
// hold the password); an unset port is 5432, hostaddr stands for an unset host; a row without a
// connection string is left as it is.
func TestPostgresSubscriptionSource(t *testing.T) {
	ss := SlaveStatus{MasterConninfo: sql.NullString{String: "port=5433 password=s3cret user=repl host=db1.c.svc", Valid: true}}
	postgresSubscriptionSource(&ss)
	if ss.MasterHost.String != "db1.c.svc" || ss.MasterPort.String != "5433" || ss.MasterUser.String != "repl" {
		t.Fatalf("source %q:%q user %q", ss.MasterHost.String, ss.MasterPort.String, ss.MasterUser.String)
	}
	if ss.MasterConninfo.Valid || strings.Contains(ss.MasterConninfo.String, "s3cret") {
		t.Fatal("the connection string, and its password, must not stay in the row")
	}
	ss = SlaveStatus{MasterConninfo: sql.NullString{String: "hostaddr=10.0.0.1 user=repl", Valid: true}}
	postgresSubscriptionSource(&ss)
	if ss.MasterHost.String != "10.0.0.1" || ss.MasterPort.String != "5432" {
		t.Fatalf("hostaddr and default port: %q:%q", ss.MasterHost.String, ss.MasterPort.String)
	}
	standby := SlaveStatus{MasterHost: sql.NullString{String: "db1", Valid: true}, MasterPort: sql.NullString{String: "5432", Valid: true}}
	postgresSubscriptionSource(&standby)
	if standby.MasterHost.String != "db1" || standby.MasterPort.String != "5432" {
		t.Fatalf("a standby row changed: %q:%q", standby.MasterHost.String, standby.MasterPort.String)
	}
}
