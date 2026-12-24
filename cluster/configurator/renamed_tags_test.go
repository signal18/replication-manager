// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package configurator

import (
	"reflect"
	"testing"
)

// TestSetTagsRenamed: a cluster whose configuration still carries the typo "backhole" gets
// "blackhole", the filterset's name since 24/12/2026, once only; other tags are left as they are.
func TestSetTagsRenamed(t *testing.T) {
	cases := []struct{ in, want []string }{
		{[]string{"innodb", "backhole", "spider"}, []string{"innodb", "blackhole", "spider"}},
		{[]string{"blackhole", "backhole"}, []string{"blackhole"}},
		{[]string{"innodb", "innodb"}, []string{"innodb", "innodb"}},
		{[]string{""}, []string{""}},
	}
	for _, c := range cases {
		var conf Configurator
		conf.SetTags(TypeDB, c.in)
		if got := conf.Tags(TypeDB); !reflect.DeepEqual(got, c.want) {
			t.Errorf("SetTags(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}
