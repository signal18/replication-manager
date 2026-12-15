// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package news

import (
	"crypto/rand"
	"crypto/sha256"
	"sort"
	"sync"
	"time"
)

// The bounds of the view counts (F4, T18): the days kept, and the users told apart in one day.
const (
	ViewsDays      = 35
	ViewsDedupeMax = 10000
	ViewsVersion   = 1
)

// CardViews is the count of one card on one day.
type CardViews struct {
	Views int `json:"views"`
}

// DayViews is one UTC day of counts. DedupeSaturated: the day's dedupe set was full, the views
// counted after it are raw (one per card per browser session, a user possibly more than once).
type DayViews struct {
	Date            string               `json:"date"`
	Cards           map[string]CardViews `json:"cards"`
	DedupeSaturated bool                 `json:"dedupe_saturated"`
}

// ViewsReport is news-views.json: the last ViewsDays days, counts only (no user, login or address).
type ViewsReport struct {
	Version   int        `json:"version"`
	Generated string     `json:"generated"`
	Days      []DayViews `json:"days"`
}

// Views counts the distinct users who saw each card, per UTC day. A user is told apart by a salted
// hash of its identity and the card, kept in memory for the current day only (at most
// ViewsDedupeMax of them; the salt is random per process and never written), so no identity is
// ever stored or reported. Memory is bounded: ViewsDays days of at most MaxCards cards, one dedupe
// set. Safe for concurrent use; every call is a few map operations under one mutex.
type Views struct {
	mu    sync.Mutex
	salt  [16]byte
	days  map[string]*viewsDay
	today string
	seen  map[[16]byte]struct{} // the current day's (today) users-and-cards already counted
	dirty bool
}

type viewsDay struct {
	cards     map[string]int
	saturated bool
}

// NewViews is an empty counter.
func NewViews() *Views {
	v := &Views{days: map[string]*viewsDay{}}
	_, _ = rand.Read(v.salt[:])
	return v
}

func dayOf(t time.Time) string { return t.UTC().Format(dateLayout) }

// prune drops the days older than ViewsDays and the dedupe set of a past day. Under mu.
func (v *Views) prune(today string) {
	if v.today != today {
		v.today = today
		v.seen = nil // a past day takes no more views: its set is freed
	}
	t, _ := time.Parse(dateLayout, today)
	oldest := t.AddDate(0, 0, -(ViewsDays - 1)).Format(dateLayout)
	for d := range v.days {
		if d < oldest {
			delete(v.days, d)
		}
	}
	// a clock stepped back keeps the days recorded "ahead" of it (never dropped silently), still
	// at most ViewsDays days: the oldest go first
	for len(v.days) > ViewsDays {
		first := ""
		for d := range v.days {
			if first == "" || d < first {
				first = d
			}
		}
		delete(v.days, first)
	}
}

// Record counts the cards a user saw now, ids limited to the allowed ones (the cards of the panel
// shown), at most MaxCards per call and per day. It answers how many views were counted.
func (v *Views) Record(now time.Time, user string, ids []string, allowed map[string]bool) int {
	v.mu.Lock()
	defer v.mu.Unlock()
	today := dayOf(now)
	v.prune(today)
	d := v.days[today]
	if d == nil {
		d = &viewsDay{cards: map[string]int{}}
		v.days[today] = d
	}
	if v.seen == nil {
		v.seen = map[[16]byte]struct{}{}
	}
	counted := 0
	done := map[string]bool{}
	for i, id := range ids {
		if i >= MaxCards {
			break
		}
		if !allowed[id] || done[id] {
			continue
		}
		done[id] = true
		if _, known := d.cards[id]; !known && len(d.cards) >= MaxCards {
			continue
		}
		h := sha256.New()
		h.Write(v.salt[:])
		h.Write([]byte(user))
		h.Write([]byte{0})
		h.Write([]byte(id))
		var key [16]byte
		copy(key[:], h.Sum(nil))
		if _, ok := v.seen[key]; ok {
			continue
		}
		if len(v.seen) >= ViewsDedupeMax {
			d.saturated = true // counted raw from now on
		} else {
			v.seen[key] = struct{}{}
		}
		d.cards[id]++
		counted++
	}
	if counted > 0 {
		v.dirty = true
	}
	return counted
}

// Snapshot is the report of the last ViewsDays days, oldest first; it marks the counts clean (call
// MarkDirty when the report could not be written).
func (v *Views) Snapshot(now time.Time) ViewsReport {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.prune(dayOf(now))
	r := ViewsReport{Version: ViewsVersion, Generated: now.UTC().Format(time.RFC3339), Days: []DayViews{}}
	for date, d := range v.days {
		dv := DayViews{Date: date, Cards: make(map[string]CardViews, len(d.cards)), DedupeSaturated: d.saturated}
		for id, n := range d.cards {
			dv.Cards[id] = CardViews{Views: n}
		}
		r.Days = append(r.Days, dv)
	}
	sort.Slice(r.Days, func(i, j int) bool { return r.Days[i].Date < r.Days[j].Date })
	v.dirty = false
	return r
}

// Dirty says whether views were counted since the last Snapshot.
func (v *Views) Dirty() bool {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.dirty
}

// MarkDirty asks for the next write again (the last one failed).
func (v *Views) MarkDirty() {
	v.mu.Lock()
	v.dirty = true
	v.mu.Unlock()
}

// Load restores the counts of a report written before (a restart), within the bounds; the dedupe
// of the current day starts empty again.
func (v *Views) Load(r ViewsReport, now time.Time) {
	v.mu.Lock()
	defer v.mu.Unlock()
	for _, dv := range r.Days {
		if _, err := time.Parse(dateLayout, dv.Date); err != nil {
			continue
		}
		d := &viewsDay{cards: map[string]int{}, saturated: dv.DedupeSaturated}
		for id, c := range dv.Cards {
			if len(d.cards) >= MaxCards || len(id) > MaxIDLen || c.Views < 0 {
				continue
			}
			d.cards[id] = c.Views
		}
		v.days[dv.Date] = d
	}
	v.prune(dayOf(now))
}
