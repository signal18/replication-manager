// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"fmt"
	"testing"
)

// Elasticsearch: the health colour is the app's state, the hidden indices left out, the indices kept bounded
func TestElasticsearchStatusFrom(t *testing.T) {
	var idx []esCatIndex
	for i := 0; i < 20; i++ {
		idx = append(idx, esCatIndex{Index: fmt.Sprintf("i%02d", i), Health: "green", Docs: fmt.Sprint(i * 10), Store: "100"})
	}
	idx = append(idx, esCatIndex{Index: ".security-7", Docs: "999999", Store: "5"})
	root := esRoot{ClusterName: "c"}
	root.Version.Number = "8.17.4"
	st := elasticsearchStatusFrom(root, esHealth{Status: "green", NumberOfNodes: 1}, idx)
	if st.Values["documents"] != "1900" || st.Values["indices"] != "20" || st.Values["store_bytes"] != "2000" || st.Version != "8.17.4" {
		t.Fatalf("values %v", st.Values)
	}
	if _, ok := st.Values["index_i19_documents"]; !ok {
		t.Fatal("the largest index is not kept")
	}
	if _, ok := st.Values["index_i00_documents"]; ok {
		t.Fatal("more than the bound kept")
	}
	if len(st.Findings) != 0 {
		t.Fatalf("green has a finding: %v", st.Findings)
	}
	if st := elasticsearchStatusFrom(root, esHealth{Status: "yellow", UnassignedShards: 2}, nil); len(st.Findings) != 1 || st.Findings[0].Severity != "WARN" || st.Findings[0].Key != ErrAppProductHealth {
		t.Fatalf("yellow %v", st.Findings)
	}
	if st := elasticsearchStatusFrom(root, esHealth{Status: "red"}, nil); len(st.Findings) != 1 || st.Findings[0].Severity != "ERROR" {
		t.Fatalf("red %v", st.Findings)
	}
}

// Kafka: the internal topics left out, offsets summed, an offline partition an ERROR
func TestKafkaStatusFrom(t *testing.T) {
	id := "abc"
	topics := map[string]*kafkaTopicInfo{
		"__consumer_offsets": {name: "__consumer_offsets", partitions: 50, internal: true},
		"orders":             {name: "orders", partitions: 3, endOffsets: 120},
		"lines":              {name: "lines", partitions: 1, endOffsets: 7, underReplicated: 1},
	}
	st := kafkaStatusFrom(1, 1, &id, "3.9", topics, []string{"lines", "orders"})
	if st.Values["topics"] != "2" || st.Values["partitions"] != "4" || st.Values["end_offsets"] != "127" || st.Values["topic_orders_end_offset"] != "120" {
		t.Fatalf("values %v", st.Values)
	}
	if len(st.Findings) != 1 || st.Findings[0].Severity != "WARN" {
		t.Fatalf("findings %v", st.Findings)
	}
	topics["orders"].offline = 1
	if st := kafkaStatusFrom(1, 1, &id, "", topics, nil); st.Findings[0].Severity != "ERROR" {
		t.Fatalf("offline %v", st.Findings)
	}
}

// RabbitMQ: the totals and the largest queues kept, a resource alarm an ERROR
func TestRabbitMQStatusFrom(t *testing.T) {
	var ov rmqOverview
	ov.RabbitMQVersion = "4.1.4"
	ov.QueueTotals.Messages = 42
	var qs []rmqQueue
	for i := 0; i < 40; i++ {
		qs = append(qs, rmqQueue{Name: fmt.Sprintf("q%02d", i), Vhost: "/", Messages: int64(i)})
	}
	st := rabbitmqStatusFrom(ov, []rmqNode{{Name: "rabbit@a", Running: true, MemUsed: 50, MemLimit: 100}}, qs)
	if st.Values["messages"] != "42" || st.Values["memory_pct"] != "50" || st.Version != "4.1.4" {
		t.Fatalf("values %v", st.Values)
	}
	if _, ok := st.Values["queue_q39_messages"]; !ok {
		t.Fatal("the largest queue is not kept")
	}
	if _, ok := st.Values["queue_q00_messages"]; ok {
		t.Fatal("more than the bound kept")
	}
	if len(st.Findings) != 0 {
		t.Fatalf("findings %v", st.Findings)
	}
	st = rabbitmqStatusFrom(ov, []rmqNode{{Name: "rabbit@a", Running: true, DiskFreeAlarm: true}}, nil)
	if len(st.Findings) != 1 || st.Findings[0].Severity != "ERROR" || st.Findings[0].Key != ErrAppProductHealth {
		t.Fatalf("alarm %v", st.Findings)
	}
}
