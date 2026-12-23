// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

// Package opensvc is the OpenSVC orchestrator backend: it translates a service description
// (orchestrators.ServiceDescription) into an OpenSVC service definition (the v3 ini, the v2 JSON)
// and drives the agent. It never imports the cluster package: what it knows of a service is the
// description, what it knows of the cluster is its Settings
// (doc/implementation/cluster/SERVICE_DESCRIPTION.md).
package opensvc

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"sort"

	"gopkg.in/ini.v1"
)

// Sections is a service definition as OpenSVC sections: section name, then keyword, then value.
type Sections map[string]map[string]string

// IniBytes renders sections as an OpenSVC v3 definition: the sections and their keywords sorted,
// one writer for every kind of service.
func IniBytes(svcsection Sections) ([]byte, error) {
	cfg := ini.Empty()
	sectionNames := make([]string, 0, len(svcsection))
	for k := range svcsection {
		sectionNames = append(sectionNames, k)
	}
	sort.Strings(sectionNames)
	for _, sectionName := range sectionNames {
		kv := svcsection[sectionName]
		sec, err := cfg.NewSection(sectionName)
		if err != nil {
			return nil, err
		}
		keys := make([]string, 0, len(kv))
		for k := range kv {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			if _, err := sec.NewKey(k, kv[k]); err != nil {
				return nil, err
			}
		}
	}
	var buf bytes.Buffer
	if _, err := cfg.WriteTo(&buf); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// JSONBytes renders sections as an OpenSVC v2 definition.
func JSONBytes(svcsection Sections) ([]byte, error) {
	b, err := json.MarshalIndent(svcsection, "", "\t")
	if err != nil {
		return []byte(""), err
	}
	return b, nil
}

// CPUQuotaKeyword renders cores as an om3 pg_cpu_quota value meaning exactly that many cores:
// the percent is of ONE core (measured on om3 rc43, 2026-10-06). "" for a non-positive value.
func CPUQuotaKeyword(cores float64) string {
	if cores <= 0 {
		return ""
	}
	return fmt.Sprintf("%d%%", int(math.Round(cores*100)))
}
