// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"testing"

	"github.com/signal18/replication-manager/plugins/replication/wire"
)

// The index stream of a stream TOML, and the capture's checkpoint counters kept in its State.
func TestReplStreamIndexOfPathAndCheckpointCounters(t *testing.T) {
	for path, want := range map[string]string{"/x/publish.toml": "all", "/x/feed.toml": "all", "/x/publish-orders.toml": "orders", "/x/feed-aria.toml": "aria"} {
		side := "publish"
		if want != "all" && path[3] == 'f' || path == "/x/feed.toml" {
			side = "feed"
		}
		if got := replStreamIndexOfPath(side, path); got != want {
			t.Errorf("%s: %s, want %s", path, got, want)
		}
	}
	var st wire.State
	st.CountCheckpoint(100)
	st.CountCheckpoint(40)
	if st.LastCheckpointBytes != 40 || st.PublishedBytes != 140 {
		t.Fatalf("%+v", st)
	}
}
