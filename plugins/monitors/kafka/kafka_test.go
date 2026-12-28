// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package kafka

import (
	"testing"
)

// Kafka: the internal topics left out, offsets summed, an offline partition an ERROR
func TestKafkaStatusFrom(t *testing.T) {
	id := "abc"
	topics := map[string]*kafkaTopicInfo{
		"__consumer_offsets": {name: "__consumer_offsets", partitions: 50, internal: true},
		"orders":             {name: "orders", partitions: 3, endOffsets: 120},
		"lines":              {name: "lines", partitions: 1, endOffsets: 7, underReplicated: 1},
	}
	st := statusFrom(1, 1, &id, "3.9", topics, []string{"lines", "orders"})
	if st.Values["topics"] != "2" || st.Values["partitions"] != "4" || st.Values["end_offsets"] != "127" || st.Values["topic_orders_end_offset"] != "120" {
		t.Fatalf("values %v", st.Values)
	}
	if len(st.Findings) != 1 || st.Findings[0].Severity != "WARN" {
		t.Fatalf("findings %v", st.Findings)
	}
	topics["orders"].offline = 1
	if st := statusFrom(1, 1, &id, "", topics, nil); st.Findings[0].Severity != "ERROR" {
		t.Fatalf("offline %v", st.Findings)
	}
}
