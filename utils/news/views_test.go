// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package news

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestSponsorCard(t *testing.T) {
	s := validCard()
	s.ID, s.Kind, s.SponsorLabel = "sponsor-1", KindSponsor, "A Foundation"
	if _, err := Parse(encode(t, validFile(s))); err != nil {
		t.Fatalf("sponsor card refused: %v", err)
	}
	noLabel := s
	noLabel.SponsorLabel = ""
	longLabel := s
	longLabel.SponsorLabel = strings.Repeat("l", MaxSponsorLabel+1)
	labelElsewhere := validCard()
	labelElsewhere.SponsorLabel = "A Foundation"
	for name, c := range map[string]Card{"no label": noLabel, "long label": longLabel, "label on a blog card": labelElsewhere} {
		if _, err := Parse(encode(t, validFile(c))); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestViewsDistinctUsers(t *testing.T) {
	v := NewViews()
	now := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)
	allowed := map[string]bool{"a": true, "b": true}
	if n := v.Record(now, "alice", []string{"a", "b", "a", "unknown"}, allowed); n != 2 {
		t.Fatalf("first view: %d", n)
	}
	if n := v.Record(now.Add(time.Hour), "alice", []string{"a"}, allowed); n != 0 {
		t.Fatal("the same user counted twice the same day")
	}
	v.Record(now, "bob", []string{"a"}, allowed)
	v.Record(now.Add(24*time.Hour), "alice", []string{"a"}, allowed) // another day: counted again
	r := v.Snapshot(now.Add(24 * time.Hour))
	if len(r.Days) != 2 || r.Days[0].Cards["a"].Views != 2 || r.Days[0].Cards["b"].Views != 1 || r.Days[1].Cards["a"].Views != 1 {
		t.Fatalf("report %+v", r)
	}
	b, _ := json.Marshal(r)
	if strings.Contains(string(b), "alice") || strings.Contains(string(b), "bob") {
		t.Fatal("an identity in the report")
	}
	if v.Dirty() {
		t.Fatal("dirty after a snapshot")
	}
}

func TestViewsBounds(t *testing.T) {
	v := NewViews()
	day0 := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	allowed := map[string]bool{}
	var ids []string
	for i := 0; i < MaxCards+5; i++ {
		id := fmt.Sprintf("c%d", i)
		allowed[id] = true
		ids = append(ids, id)
	}
	// at most MaxCards cards a day, even over several calls
	v.Record(day0, "u", ids[:MaxCards], allowed)
	v.Record(day0, "u", ids[MaxCards:], allowed)
	if r := v.Snapshot(day0); len(r.Days[0].Cards) != MaxCards {
		t.Fatalf("%d cards in a day", len(r.Days[0].Cards))
	}
	// the dedupe set is bounded: past it the day is saturated and counted raw
	for i := 0; i < ViewsDedupeMax+10; i++ {
		v.Record(day0, fmt.Sprintf("user%d", i), []string{"c0"}, allowed)
	}
	if len(v.seen) > ViewsDedupeMax {
		t.Fatalf("dedupe set grew to %d", len(v.seen))
	}
	v.Record(day0, "user1", []string{"c0"}, allowed) // seen before saturation: still deduped
	v.Record(day0, "late", []string{"c0"}, allowed)
	v.Record(day0, "late", []string{"c0"}, allowed) // after saturation: raw
	r := v.Snapshot(day0)
	if !r.Days[0].DedupeSaturated || r.Days[0].Cards["c0"].Views != 1+ViewsDedupeMax+10+2 {
		t.Fatalf("saturated day: %+v", r.Days[0].Cards["c0"])
	}
	// at most ViewsDays days; the dedupe set of a past day is freed
	for i := 1; i <= ViewsDays+10; i++ {
		v.Record(day0.AddDate(0, 0, i), "u", []string{"c1"}, allowed)
	}
	last := day0.AddDate(0, 0, ViewsDays+10)
	r = v.Snapshot(last)
	if len(r.Days) != ViewsDays || r.Days[len(r.Days)-1].Date != dayOf(last) {
		t.Fatalf("%d days kept, last %s", len(r.Days), r.Days[len(r.Days)-1].Date)
	}
	if len(v.seen) != 1 {
		t.Fatalf("dedupe set of past days kept: %d", len(v.seen))
	}
}

func TestViewsLoad(t *testing.T) {
	now := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)
	v := NewViews()
	v.Load(ViewsReport{Version: 1, Days: []DayViews{
		{Date: "2026-12-14", Cards: map[string]CardViews{"a": {Views: 3}}},
		{Date: "2025-01-01", Cards: map[string]CardViews{"a": {Views: 9}}}, // older than ViewsDays
		{Date: "not-a-date", Cards: map[string]CardViews{"a": {Views: 9}}},
	}}, now)
	v.Record(now, "u", []string{"a"}, map[string]bool{"a": true})
	r := v.Snapshot(now)
	if len(r.Days) != 2 || r.Days[0].Cards["a"].Views != 3 || r.Days[1].Cards["a"].Views != 1 {
		t.Fatalf("loaded %+v", r.Days)
	}
}

// A clock stepped back never drops the days recorded "ahead" of it, and the days stay bounded.
func TestViewsClockBack(t *testing.T) {
	v := NewViews()
	allowed := map[string]bool{"a": true}
	now := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)
	v.Record(now, "u", []string{"a"}, allowed)
	back := now.AddDate(0, 0, -2)
	v.Record(back, "u", []string{"a"}, allowed)
	if r := v.Snapshot(back); len(r.Days) != 2 || r.Days[1].Date != "2026-12-15" {
		t.Fatalf("days after a clock step back: %+v", r.Days)
	}
}
