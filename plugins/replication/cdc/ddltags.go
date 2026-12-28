// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cdc

import (
	"fmt"
	"slices"
	"strings"

	"github.com/signal18/replication-manager/plugins/replication/wire"
)

// The DDL tags (CONFIGURATOR_TYPES.md, section 5): the configurator tags of the target app's type
// (wire.Config.TargetTags) that change how a destination makes its tables (Manticore: engine,
// full-text, fast fetch, docstore compression; Elasticsearch: source, keyword-only strings, numeric
// indexing, codec). They apply to the tables of a new version only: a change on a built index
// marks it reload required, the live table is never altered.

// DDLTagged is a destination whose tables depend on the target tags: DDLSignature is the DDL its
// tables get from tags (only the tags it reads, in a fixed order), the same for the same effect.
type DDLTagged interface {
	DDLSignature(tags []string) string
}

// hasTag tells whether tag is among tags.
func hasTag(tags []string, tag string) bool {
	return slices.Contains(tags, tag)
}

// ddlSignature is the signature of the target tags for the applier's destination, "" when the
// destination has no DDL tags.
func (a *applier) ddlSignature(tags []string) string {
	if d, ok := a.dest.(DDLTagged); ok {
		return d.DDLSignature(tags)
	}
	return ""
}

// recordDDL records that the index of id is made now with the target tags in force.
func (a *applier) recordDDL(done *wire.Applied, id string) {
	sig := a.ddlSignature(a.cfg.TargetTags)
	if sig == "" {
		return
	}
	if done.DDL == nil {
		done.DDL = map[string]string{}
	}
	done.DDL[indexName(id)] = sig
}

// checkDDLTags, at the reader's start: an index built with other DDL tags than the target's now
// is marked reload required with the reason (the reload builds a version with them); one not built
// yet takes them at its init. It returns whether done changed.
func (a *applier) checkDDLTags(done *wire.Applied) bool {
	cur := a.ddlSignature(a.cfg.TargetTags)
	if cur == "" {
		return false
	}
	changed := false
	for _, idx := range a.cfg.Indexes {
		name := idx.Name
		prev, ok := done.DDL[name]
		// made: its table recorded (DDL), or a version of its table there (current or building:
		// a build started before the change runs with the old tags), or its init done
		built := ok || slices.ContainsFunc(done.Indexes, func(id string) bool { return indexName(id) == name })
		for _, vs := range done.Versions {
			for _, v := range []*wire.IndexVersion{vs.Current, vs.Building} {
				if v != nil && indexName(v.Index) == name {
					built = true
				}
			}
		}
		if !ok {
			prev = a.ddlSignature(nil) // made before the tags: the destination's defaults
		}
		if !built || prev == cur || done.ReloadRequired[name] != "" {
			continue
		}
		if done.ReloadRequired == nil {
			done.ReloadRequired = map[string]string{}
		}
		done.ReloadRequired[name] = fmt.Sprintf("the DDL tags of its target changed (%s -> %s): a reload builds a version with them, the live table is never altered", prev, cur)
		changed = true
	}
	return changed
}

// ddlSigOf joins a destination's DDL settings as a signature.
func ddlSigOf(parts ...string) string { return strings.Join(parts, ",") }
