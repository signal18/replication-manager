// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"context"
	"fmt"
	"github.com/signal18/replication-manager/cluster/configurator"
	"net"
	"sort"
	"strconv"
	"strings"

	"github.com/twmb/franz-go/pkg/kerr"
	"github.com/twmb/franz-go/pkg/kgo"
	"github.com/twmb/franz-go/pkg/kmsg"
	"github.com/twmb/franz-go/pkg/kversion"
)

// monitor_kafka: the product monitor plugin of Apache Kafka (app-monitor-mode = kafka), over the
// Kafka protocol with franz-go (pure Go; the same client as the Kafka CDC destination, T2): a
// Metadata request (the brokers, the controller, every topic and its partitions, their leader and
// in-sync replicas) and a ListOffsets of the latest offsets, summed per topic (the messages written
// into it since its start, compaction and retention aside). Every call under the check's deadline
// (F2); the topics whose offsets are read are bounded (F4). PLAINTEXT, as the app template's
// listener on the cluster network. A partition without a leader is an ERROR of the app
// (APPERR021: its messages cannot be read or written), one whose in-sync replicas are fewer than
// its replicas a WARNING.

func init() { registerAppProductMonitor(kafkaProductMonitor{}) }

type kafkaProductMonitor struct{}

func (kafkaProductMonitor) Product() string          { return "kafka" }
func (kafkaProductMonitor) ConfiguratorType() string { return configurator.TypeKafka }

// Graphs: what the Graphs page draws of a kafka app (monitor_graphs.go).
func (kafkaProductMonitor) Graphs() []MonitorGraph {
	return []MonitorGraph{
		{Key: "end_offsets", Label: "Messages", Chart: "Messages produced", Unit: "messages", Counter: true},
		{Key: "brokers", Label: "Brokers", Chart: "Brokers", Unit: "brokers"},
		{Key: "topics", Label: "Topics", Chart: "Topics and partitions", Unit: "count"},
		{Key: "partitions", Label: "Partitions", Chart: "Topics and partitions", Unit: "count"},
		{Key: "offline_partitions", Label: "Offline", Chart: "Partitions at risk", Unit: "partitions"},
		{Key: "under_replicated_partitions", Label: "Under-replicated", Chart: "Partitions at risk", Unit: "partitions"},
	}
}

// maxKafkaTopics bounds the topics whose end offsets one check reads and keeps (F4).
const maxKafkaTopics = 32

// kafkaTopicInfo is what one check keeps of a topic.
type kafkaTopicInfo struct {
	name                     string
	partitions               int
	offline, underReplicated int
	internal                 bool
	endOffsets               int64
}

func (kafkaProductMonitor) Check(ctx context.Context, t AppProductTarget) (*AppProductStatus, error) {
	cl, err := kgo.NewClient(kgo.SeedBrokers(net.JoinHostPort(t.Host, t.Port)), kgo.DialTimeout(t.Timeout))
	if err != nil {
		return nil, err
	}
	defer cl.Close()
	meta := kmsg.NewPtrMetadataRequest()
	meta.Topics = nil // every topic
	mresp, err := meta.RequestWith(ctx, cl)
	if err != nil {
		return nil, fmt.Errorf("metadata: %w", err)
	}
	topics := map[string]*kafkaTopicInfo{}
	for _, tp := range mresp.Topics {
		if tp.Topic == nil || kerr.ErrorForCode(tp.ErrorCode) != nil {
			continue
		}
		ti := &kafkaTopicInfo{name: *tp.Topic, partitions: len(tp.Partitions), internal: tp.IsInternal || strings.HasPrefix(*tp.Topic, "__")}
		for _, p := range tp.Partitions {
			if p.Leader < 0 {
				ti.offline++
			} else if len(p.ISR) < len(p.Replicas) {
				ti.underReplicated++
			}
		}
		topics[ti.name] = ti
	}
	// the end offsets of the user topics, the first maxKafkaTopics by name
	var names []string
	for n, ti := range topics {
		if !ti.internal {
			names = append(names, n)
		}
	}
	sort.Strings(names)
	if len(names) > maxKafkaTopics {
		names = names[:maxKafkaTopics]
	}
	if len(names) > 0 {
		lo := kmsg.NewPtrListOffsetsRequest()
		for _, n := range names {
			rt := kmsg.NewListOffsetsRequestTopic()
			rt.Topic = n
			for p := 0; p < topics[n].partitions; p++ {
				rp := kmsg.NewListOffsetsRequestTopicPartition()
				rp.Partition, rp.Timestamp = int32(p), -1 // latest
				rt.Partitions = append(rt.Partitions, rp)
			}
			lo.Topics = append(lo.Topics, rt)
		}
		// sharded by franz-go to each partition's leader
		for _, sh := range cl.RequestSharded(ctx, lo) {
			if sh.Err != nil {
				continue
			}
			r, ok := sh.Resp.(*kmsg.ListOffsetsResponse)
			if !ok {
				continue
			}
			for _, rt := range r.Topics {
				for _, rp := range rt.Partitions {
					if kerr.ErrorForCode(rp.ErrorCode) == nil && topics[rt.Topic] != nil && rp.Offset > 0 {
						topics[rt.Topic].endOffsets += rp.Offset
					}
				}
			}
		}
	}
	// Metadata carries no release: the broker's ApiVersions names the closest one
	version := ""
	if av, err := kmsg.NewPtrApiVersionsRequest().RequestWith(ctx, cl); err == nil && av.ErrorCode == 0 {
		version = kafkaVersionGuess(av)
	}
	return kafkaStatusFrom(len(mresp.Brokers), mresp.ControllerID, mresp.ClusterID, version, topics, names), nil
}

// kafkaVersionGuess names the broker's release from its ApiVersions (franz-go's table), "" unknown.
func kafkaVersionGuess(av *kmsg.ApiVersionsResponse) string {
	g := kversion.FromApiVersionsResponse(av).VersionGuess()
	if strings.HasPrefix(g, "unknown") || strings.HasPrefix(g, "not even") {
		return ""
	}
	return strings.TrimPrefix(strings.TrimPrefix(g, "at least "), "v")
}

// kafkaStatusFrom builds the status: brokers, controller, topics and partitions, the end offsets of
// the topics read (names), and the findings. Pure, for tests.
func kafkaStatusFrom(brokers int, controller int32, clusterID *string, version string, topics map[string]*kafkaTopicInfo, names []string) *AppProductStatus {
	st := &AppProductStatus{Flavor: "kafka", Version: version, Role: MonitorRoleStandalone, Values: map[string]string{}, Counters: map[string]int64{}}
	put := func(k, v string) {
		if v != "" {
			st.Values[k] = v
		}
	}
	put("version", version)
	put("flavor", st.Flavor)
	if clusterID != nil {
		put("cluster_id", *clusterID)
	}
	put("brokers", strconv.Itoa(brokers))
	put("controller", strconv.Itoa(int(controller)))
	if brokers > 1 {
		st.Role = MonitorRolePrimary
	}
	var user, partitions, offline, under int
	var ends int64
	var offlineTopics, underTopics []string
	for _, ti := range topics {
		if ti.internal {
			continue
		}
		user++
		partitions += ti.partitions
		offline += ti.offline
		under += ti.underReplicated
		if ti.offline > 0 {
			offlineTopics = append(offlineTopics, ti.name)
		}
		if ti.underReplicated > 0 {
			underTopics = append(underTopics, ti.name)
		}
	}
	for _, n := range names {
		ti := topics[n]
		ends += ti.endOffsets
		put("topic_"+n+"_partitions", strconv.Itoa(ti.partitions))
		put("topic_"+n+"_end_offset", strconv.FormatInt(ti.endOffsets, 10))
	}
	put("topics", strconv.Itoa(user))
	put("partitions", strconv.Itoa(partitions))
	put("offline_partitions", strconv.Itoa(offline))
	put("under_replicated_partitions", strconv.Itoa(under))
	put("end_offsets", strconv.FormatInt(ends, 10))
	st.Counters["end_offsets"] = ends
	sort.Strings(offlineTopics)
	sort.Strings(underTopics)
	switch {
	case offline > 0:
		st.Findings = append(st.Findings, AppProductFinding{Key: ErrAppProductHealth, Severity: "ERROR",
			Text: fmt.Sprintf("%d partition(s) without a leader (topics %s): their messages cannot be read or written", offline, strings.Join(firstN(offlineTopics, 5), ", "))})
	case under > 0:
		st.Findings = append(st.Findings, AppProductFinding{Key: ErrAppProductHealth, Severity: "WARN",
			Text: fmt.Sprintf("%d partition(s) under-replicated (topics %s)", under, strings.Join(firstN(underTopics, 5), ", "))})
	}
	return st
}

func firstN(s []string, n int) []string {
	if len(s) > n {
		return s[:n]
	}
	return s
}
