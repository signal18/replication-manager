// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package configurator

import (
	"fmt"
	"slices"
	"sort"
	"strings"
)

// Who relies on a tag (CONFIGURATOR_TYPES.md section 4). A consumer that uses a functionality ensures
// its tag (EnsureTag): an analytic CDC index ensures its target type's tags ("index:<name>"), the
// user's add is ClaimUser. The claims are re-derived at every start (each consumer ensures its tags
// again), so they are never stored: prov-<type>-tags stays the source of what is in force. A tag in
// force that nobody has claimed since the start came from the configuration: it is the user's.

// ClaimUser is the consumer of a tag added by the user (API, GUI, configuration).
const ClaimUser = "user"

// exclusiveGroups are, per type, the tags of which one at most is in force (the registry of section
// 4): a table stored by columns or by rows, never both.
var exclusiveGroups = map[string][][]string{
	TypeManticore: {{"columnar", "rowwise"}},
	// a cache that drops its data and evicts, or a store that keeps every key
	TypeValkey: {{"cache", "persistent"}},
	// one retention of the topics' log
	TypeKafka: {{"retentionshort", "retentionlong"}},
}

// ExclusiveGroup is the group of type t a tag belongs to, nil when it belongs to none.
func ExclusiveGroup(t, tag string) []string {
	for _, g := range exclusiveGroups[t] {
		if slices.Contains(g, tag) {
			return g
		}
	}
	return nil
}

// TagConflict is a tag refused because it excludes one in force that another consumer holds.
type TagConflict struct {
	Type, Tag, Consumer string // what was asked, by whom
	Holding, Holders    string // the tag in force it excludes, and who holds it
}

func (e *TagConflict) Error() string {
	return fmt.Sprintf("%s tag %s asked by %s conflicts with %s, in force for %s", e.Type, e.Tag, e.Consumer, e.Holding, e.Holders)
}

// holders are the consumers holding a tag in force of type t: its claims, or the user's when nobody
// claimed it (it came from the configuration).
func (m *Module) holders(tag string) []string {
	if c := m.Claims[tag]; len(c) > 0 {
		return c
	}
	return []string{ClaimUser}
}

// EnsureTag puts a tag of type t in force for a consumer, claimed by it. It is refused with a
// *TagConflict when the tag excludes one in force (its exclusive group) held by another consumer:
// never a silent swap. A tag of the group in force that only this consumer held is replaced (the
// consumer changed its mind). It returns whether the tags in force changed.
func (configurator *Configurator) EnsureTag(t, tag, consumer string) (bool, error) {
	tag, consumer = strings.TrimSpace(tag), strings.TrimSpace(consumer)
	if tag == "" || consumer == "" {
		return false, fmt.Errorf("%s tag: a tag and a consumer are expected", t)
	}
	m := configurator.mod(t)
	changed := false
	for _, other := range ExclusiveGroup(t, tag) {
		if other == tag || !configurator.HaveTag(t, other) {
			continue
		}
		hs := m.holders(other)
		if len(hs) == 1 && hs[0] == consumer {
			configurator.DropTag(t, other)
			delete(m.Claims, other)
			changed = true
			continue
		}
		return changed, &TagConflict{Type: t, Tag: tag, Consumer: consumer, Holding: other, Holders: strings.Join(hs, ", ")}
	}
	if !configurator.HaveTag(t, tag) {
		configurator.AddTag(t, tag)
		changed = true
	}
	if m.Claims == nil {
		m.Claims = map[string][]string{}
	}
	if !slices.Contains(m.Claims[tag], consumer) {
		m.Claims[tag] = append(slices.Clone(m.Claims[tag]), consumer)
		sort.Strings(m.Claims[tag])
	}
	return changed, nil
}

// ReleaseTag removes a consumer's claim on a tag of type t (an index deleted); the tag stays in
// force (the user drops it).
func (configurator *Configurator) ReleaseTag(t, tag, consumer string) {
	m := configurator.Module(t)
	if m == nil || m.Claims == nil {
		return
	}
	kept := slices.DeleteFunc(slices.Clone(m.Claims[tag]), func(c string) bool { return c == consumer })
	if len(kept) == 0 {
		delete(m.Claims, tag)
	} else {
		m.Claims[tag] = kept
	}
}

// CanDropTag tells whether consumer may drop a tag of type t: refused, naming them, while other
// consumers claim it (an index relying on it).
func (configurator *Configurator) CanDropTag(t, tag, consumer string) error {
	m := configurator.Module(t)
	if m == nil {
		return nil
	}
	var others []string
	for _, c := range m.Claims[tag] {
		if c != consumer && c != ClaimUser {
			others = append(others, c)
		}
	}
	if len(others) > 0 {
		return fmt.Errorf("%s tag %s is claimed by %s: dropped when they no longer need it", t, tag, strings.Join(others, ", "))
	}
	return nil
}
