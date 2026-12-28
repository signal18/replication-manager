// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cdc

import (
	"regexp"
	"strings"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/jmoiron/sqlx"
)

// the S3 destination's target: refused without the S3 engine, without its backend, or on
// MariaDB's defaults; taken with an engine whose bucket and host are set.
func TestS3EngineRefusal(t *testing.T) {
	cases := []struct {
		name, support string
		vars          [][2]string
		want          string
	}{
		{"no engine", "", nil, "no S3 storage engine"},
		{"disabled", "NO", nil, "no S3 storage engine"},
		{"no bucket", "YES", [][2]string{{"s3_host_name", "s3.example.com"}, {"s3_bucket", ""}}, "no backend"},
		{"no host", "YES", [][2]string{{"s3_bucket", "cdc"}, {"s3_host_name", ""}}, "no backend"},
		{"defaults", "YES", [][2]string{{"s3_bucket", "MariaDB"}, {"s3_host_name", "s3.amazonaws.com"}, {"s3_access_key", ""}}, "no backend"},
		{"set", "YES", [][2]string{{"s3_bucket", "cdc"}, {"s3_host_name", "s3.example.com"}, {"s3_access_key", "*****"}}, ""},
	}
	for _, c := range cases {
		raw, mock, _ := sqlmock.New()
		db := sqlx.NewDb(raw, "mysql")
		rows := sqlmock.NewRows([]string{"SUPPORT"})
		if c.support != "" {
			rows.AddRow(c.support)
		}
		mock.ExpectQuery(regexp.QuoteMeta("SELECT SUPPORT FROM information_schema.ENGINES")).WithArgs("S3").WillReturnRows(rows)
		vars := sqlmock.NewRows([]string{"Variable_name", "Value"})
		for _, v := range c.vars {
			vars.AddRow(v[0], v[1])
		}
		mock.ExpectQuery(regexp.QuoteMeta("SHOW GLOBAL VARIABLES")).WillReturnRows(vars)
		got := S3EngineRefusal(db)
		if (c.want == "") != (got == "") || !strings.Contains(got, c.want) {
			t.Errorf("%s: got %q, want %q", c.name, got, c.want)
		}
		raw.Close()
	}
}

type refusingDest struct{ InnoDB }

func (refusingDest) RefuseTarget(*sqlx.DB) string { return "no S3 engine" }

// a destination's TargetRefuser is asked; one without it takes any target.
func TestRefuseTarget(t *testing.T) {
	if got := refuseTarget(refusingDest{}, nil); got != "no S3 engine" {
		t.Fatalf("got %q", got)
	}
	if got := refuseTarget(InnoDB{}, nil); got != "" {
		t.Fatalf("got %q", got)
	}
}
