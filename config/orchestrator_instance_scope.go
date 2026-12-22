// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package config

import (
	"fmt"
	"reflect"
)

// Type-scoped instance keys (#2681). Some keys name one infrastructure of one orchestrator type:
// prov-orchestrator-cluster (the OpenSVC cluster, the domain of its services) and
// prov-net-cni-cluster (its network), tagged orchestrator-instance. The instance's value of such
// a key (its configuration file, command line, environment, or its global settings) describes the
// instance's own type: the clusters of that type inherit it as before (and an /etc value stays
// immutable for them, T16); a cluster of another type (an OpenStack or Proxmox cluster on an
// OpenSVC instance) does not inherit it: it gets its block's value, its own, or the setting's
// default. A type entry of another type does not get it either.
//
// The instance's type is its prov-orchestrator as its configuration file, command line or
// environment sets it, else the setting's default: never the default the admin marks at runtime,
// so marking another default never moves the instance's values onto other clusters.

// InstanceOrchestratorValue is the instance's value of a type-scoped key, as a cluster got it:
// Immutable when the instance's configuration file, command line or environment sets it,
// dynamic (the instance's global settings) otherwise.
type InstanceOrchestratorValue struct {
	Value     interface{}
	Immutable bool
}

// IsOrchestratorInstanceKey: key is type-scoped (the orchestrator-instance tag).
func IsOrchestratorInstanceKey(key string) bool {
	f, ok := orchestratorFieldOf(key)
	return ok && len(f.instanceTypes) > 0
}

// orchestratorInstanceKeyScoped: the instance's value of key is its own type's only, because
// the key is type-scoped and the instance is of a type that owns it (OpenSVC, Kubernetes). On
// an onpremise or local instance, which has no such infrastructure, the value stays the default
// of every cluster, as before (an instance's zone for its Proxmox clusters, F8).
func orchestratorInstanceKeyScoped(key, instanceType string) bool {
	f, ok := orchestratorFieldOf(key)
	if !ok {
		return false
	}
	for _, t := range f.instanceTypes {
		if t == instanceType {
			return true
		}
	}
	return false
}

// OrchestratorInstanceKeys are the type-scoped keys, in field order.
func OrchestratorInstanceKeys() []string {
	var keys []string
	for _, f := range orchestratorFields {
		if len(f.instanceTypes) > 0 {
			keys = append(keys, f.key)
		}
	}
	return keys
}

// InstanceOrchestratorTypeOf is the type the instance's own settings describe, given the
// instance's immutable map: its prov-orchestrator there, else the setting's default.
func (conf *Config) InstanceOrchestratorTypeOf(immutable map[string]interface{}) string {
	v, ok := immutable["prov-orchestrator"]
	if !ok || v == nil {
		v = conf.DefaultFlagMap["prov-orchestrator"]
	}
	if v == nil {
		return ""
	}
	return conf.OrchestratorTypeOf(fmt.Sprintf("%v", v))
}

// InstanceOrchestratorType is InstanceOrchestratorTypeOf for the instance's own config.
func (conf *Config) InstanceOrchestratorType() string {
	return conf.InstanceOrchestratorTypeOf(CopyImmuableFlags(conf.ImmuableFlagMap))
}

// InstanceOrchestratorKeyApplies (conf is the instance's): the instance's value of key reaches
// a cluster or a type entry of type typ. Always true for a key that is not type-scoped.
func (conf *Config) InstanceOrchestratorKeyApplies(key, typ string) bool {
	inst := conf.InstanceOrchestratorType()
	if !orchestratorInstanceKeyScoped(key, inst) {
		return true
	}
	return conf.OrchestratorTypeOf(typ) == inst
}

// setOrchestratorKeyValue sets the flat field of key to value (its text form), the field's zero
// value when value does not parse.
func (conf *Config) setOrchestratorKeyValue(key string, value interface{}) {
	f, ok := orchestratorFieldOf(key)
	if !ok || f.twin < 0 {
		return
	}
	field := reflect.ValueOf(conf).Elem().Field(f.twin)
	if value == nil {
		value = ""
	}
	if err := setFieldText(field, key, fmt.Sprintf("%v", value)); err != nil {
		field.Set(reflect.Zero(field.Type()))
	}
}

// ScopeInstanceOrchestratorKeysAtLoad runs while a cluster's config is built (conf, whose fields
// hold the instance's values and the cluster's own section's): imm and dyn are the cluster's
// immutable and dynamic maps as built so far (the instance's, the command line's, the cluster's
// own section's), before its saved section is read. own tells whether the cluster's own section of
// a configuration file or its environment sets a key: such a value is the cluster's, never
// scoped. For each type-scoped key the instance gives, the value is recorded (the runtime and the
// save read it); for a cluster whose type (clusterType) is not the instance's (instanceType), it
// leaves both maps and the field goes back to the setting's default, so the cluster's saved
// value, or its block's, applies.
func (conf *Config) ScopeInstanceOrchestratorKeysAtLoad(instanceType, clusterType string, imm, dyn map[string]interface{}, own func(string) bool) {
	values := map[string]InstanceOrchestratorValue{}
	for _, k := range OrchestratorInstanceKeys() {
		if own != nil && own(k) {
			continue
		}
		if !orchestratorInstanceKeyScoped(k, instanceType) {
			continue
		}
		if v, ok := imm[k]; ok && v != nil {
			values[k] = InstanceOrchestratorValue{Value: v, Immutable: true}
		} else if v, ok := dyn[k]; ok && v != nil {
			values[k] = InstanceOrchestratorValue{Value: v}
		} else {
			continue
		}
		// the instance's copy leaves the cluster's dynamic map: a dynamic value is then always
		// the cluster's own (the runtime scope keeps it, whatever it equals)
		delete(dyn, k)
		if clusterType != instanceType {
			delete(imm, k)
			conf.setOrchestratorKeyValue(k, conf.DefaultFlagMap[k])
		}
	}
	conf.instanceOrchestratorType = instanceType
	conf.instanceOrchestratorValues = values
}

// ScopeInstanceOrchestratorKeys runs after a cluster's orchestrator changes at runtime
// (ResolveOrchestrator, on the cluster's own maps): a cluster now of the instance's type gets
// the instance's values of the type-scoped keys back (an /etc value immutable again), a cluster
// now of another type loses them: its own value set at runtime, else the setting's default. A
// key the block in use sets keeps the block's value.
func (conf *Config) ScopeInstanceOrchestratorKeys() {
	if conf.instanceOrchestratorType == "" {
		return
	}
	same := conf.ProvOrchestrator == conf.instanceOrchestratorType
	for k, iv := range conf.instanceOrchestratorValues {
		owned := conf.OrchestratorBlockOwns(k)
		if same {
			if iv.Immutable {
				conf.SetImmuableFlag(k, iv.Value)
			} else if _, ok := conf.GetDynamicFlag(k); ok {
				continue // the cluster's own value set at runtime
			}
			if !owned {
				conf.setOrchestratorKeyValue(k, iv.Value)
			}
			continue
		}
		if iv.Immutable {
			conf.DeleteImmuableFlag(k)
		}
		if owned {
			continue
		}
		if dv, ok := conf.GetDynamicFlag(k); ok && dv != nil {
			conf.setOrchestratorKeyValue(k, dv)
		} else {
			conf.setOrchestratorKeyValue(k, conf.DefaultFlagMap[k])
		}
	}
}

// InstanceOrchestratorValueDiffers (a cluster's config): the cluster would get another value
// than value for key at the next load if its save left the key out, because the instance gives
// it one (a type-scoped key, the cluster of the instance's type, a value from the instance's
// global settings). The save then writes the cluster's value even at the setting's default: an
// empty value the cluster set is empty, never the instance's (#2681).
func (conf *Config) InstanceOrchestratorValueDiffers(key string, value interface{}) bool {
	iv, ok := conf.instanceOrchestratorValues[key]
	if !ok || conf.ProvOrchestrator != conf.instanceOrchestratorType {
		return false
	}
	return fmt.Sprintf("%v", iv.Value) != fmt.Sprintf("%v", value)
}
