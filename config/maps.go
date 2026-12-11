package config

import (
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/signal18/replication-manager/utils/version"
	"gopkg.in/ini.v1"
)

const EnvPrefix = "REPLICATION_MANAGER"

// EnvScopePrefix builds a config env prefix for a scope.
func EnvScopePrefix(scope string) string {
	normalized := normalizeEnvScope(scope)
	if normalized == "" {
		return EnvPrefix
	}
	return EnvPrefix + "_" + normalized
}

func normalizeEnvScope(scope string) string {
	normalized := strings.ToUpper(scope)
	normalized = strings.ReplaceAll(normalized, "-", "_")
	normalized = strings.ReplaceAll(normalized, ".", "_")
	return normalized
}

type StringsMap struct {
	*sync.Map
}

func (m *StringsMap) Get(key string) string {
	if v, ok := m.Load(key); ok {
		return v.(string)
	}
	return ""
}

func (m *StringsMap) CheckAndGet(key string) (string, bool) {
	v, ok := m.Load(key)
	if ok {
		return v.(string), true
	}
	return "", false
}

func (m *StringsMap) ToNormalMap(c map[string]string) {
	// clear old value
	c = make(map[string]string)

	//Insert all values to new map
	m.Range(func(k any, v any) bool {
		c[k.(string)] = v.(string)
		return true
	})
}

func (m *StringsMap) ToNewMap() map[string]string {
	// clear old value
	c := make(map[string]string)

	//Insert all values to new map
	m.Range(func(k any, v any) bool {
		c[k.(string)] = v.(string)
		return true
	})

	return c
}

func (m *StringsMap) Set(k string, v string) {
	m.Store(k, v)
}

// FromNormalStringMap makes m hold exactly c and returns it (a new map when m is nil). m is
// refilled in place, never emptied first: every key of c is written, then only the keys c no
// longer has are deleted. A reader in another goroutine (the CDC supervisor of a child cluster
// reads its source's variables while the source's monitor refills them) sees each key either with
// its old or its new value, never missing. Emptying then refilling made such a reader see a
// half-filled map: log_bin absent read as OFF, and the CDC plugins of an analytic child stopped
// on a false ERR00130 several times a night.
func FromNormalStringMap(m *StringsMap, c map[string]string) *StringsMap {
	if m == nil {
		m = NewStringsMap()
	}
	for k, v := range c {
		m.Store(k, v)
	}
	m.Range(func(k any, _ any) bool {
		if _, ok := c[k.(string)]; !ok {
			m.Delete(k)
		}
		return true
	})
	return m
}

// FromStringSyncMap makes m hold exactly the content of c (nothing when c is nil), refilled in
// place like FromNormalStringMap: a concurrent reader never sees a key missing.
func FromStringSyncMap(m *StringsMap, c *StringsMap) *StringsMap {
	src := map[string]string{}
	if c != nil {
		src = c.ToNewMap()
	}
	return FromNormalStringMap(m, src)
}

func (m *StringsMap) Callback(f func(key, value any) bool) {
	//Insert all values to new map
	m.Range(f)
}

func (m *StringsMap) Clear() {
	//Insert all values to new map
	m.Range(func(key any, value any) bool {
		k := key.(string)
		m.Delete(k)
		return true
	})
}

func NewStringsMap() *StringsMap {
	s := new(sync.Map)
	m := &StringsMap{Map: s}
	return m
}

type UIntsMap struct {
	*sync.Map
}

func (m *UIntsMap) Get(key string) uint {
	if v, ok := m.Load(key); ok {
		return v.(uint)
	}
	return 0
}

func (m *UIntsMap) CheckAndGet(key string) (uint, bool) {
	v, ok := m.Load(key)
	if ok {
		return v.(uint), true
	}
	return 0, false
}

func (m *UIntsMap) ToNormalMap(c map[string]uint) {
	// clear old value
	c = make(map[string]uint)

	//Insert all values to new map
	m.Range(func(k any, v any) bool {
		c[k.(string)] = v.(uint)
		return true
	})
}

func (m *UIntsMap) ToNewMap() map[string]uint {
	// clear old value
	c := make(map[string]uint)

	//Insert all values to new map
	m.Range(func(k any, v any) bool {
		c[k.(string)] = v.(uint)
		return true
	})

	return c
}

func (m *UIntsMap) Set(k string, v uint) {
	m.Store(k, v)
}

// FromNormalUIntsMap makes m hold exactly c, refilled in place like FromNormalStringMap: a
// concurrent reader never sees a key missing.
func FromNormalUIntsMap(m *UIntsMap, c map[string]uint) *UIntsMap {
	if m == nil {
		m = NewUIntsMap()
	}
	for k, v := range c {
		m.Store(k, v)
	}
	m.Range(func(k any, _ any) bool {
		if _, ok := c[k.(string)]; !ok {
			m.Delete(k)
		}
		return true
	})
	return m
}

// FromUIntSyncMap makes m hold exactly the content of c (nothing when c is nil), refilled in place
// like FromNormalStringMap: a concurrent reader never sees a key missing.
func FromUIntSyncMap(m *UIntsMap, c *UIntsMap) *UIntsMap {
	src := map[string]uint{}
	if c != nil {
		src = c.ToNewMap()
	}
	return FromNormalUIntsMap(m, src)
}

func (m *UIntsMap) Callback(f func(key, value any) bool) {
	//Insert all values to new map
	m.Range(f)
}

func (m *UIntsMap) Clear() {
	//Insert all values to new map
	m.Range(func(key any, value any) bool {
		k := key.(string)
		m.Delete(k)
		return true
	})
}

func NewUIntsMap() *UIntsMap {
	s := new(sync.Map)
	m := &UIntsMap{Map: s}
	return m
}

type WorkLoadsMap struct {
	*sync.Map
}

func NewWorkLoadsMap() *WorkLoadsMap {
	s := new(sync.Map)
	m := &WorkLoadsMap{Map: s}
	return m
}

func (m *WorkLoadsMap) Get(key string) *WorkLoad {
	if v, ok := m.Load(key); ok {
		return v.(*WorkLoad)
	}
	return nil
}

func (m *WorkLoadsMap) GetOrNew(key string) *WorkLoad {
	if v, ok := m.Load(key); ok {
		return v.(*WorkLoad)
	}
	return new(WorkLoad)
}

func (m *WorkLoadsMap) CheckAndGet(key string) (*WorkLoad, bool) {
	v, ok := m.Load(key)
	if ok {
		return v.(*WorkLoad), true
	}
	return nil, false
}

func (m *WorkLoadsMap) Set(key string, value *WorkLoad) {
	m.Store(key, value)
}

func (m *WorkLoadsMap) ToNormalMap(c map[string]*WorkLoad) {
	// Clear the old values in the output map
	for k := range c {
		delete(c, k)
	}

	// Insert all values from the WorkLoadsMap to the output map
	m.Callback(func(key string, value *WorkLoad) bool {
		c[key] = value
		return true
	})
}

func (m *WorkLoadsMap) ToNewMap() map[string]*WorkLoad {
	result := make(map[string]*WorkLoad)
	m.Range(func(k, v any) bool {
		result[k.(string)] = v.(*WorkLoad)
		return true
	})
	return result
}

func (m *WorkLoadsMap) Callback(f func(key string, value *WorkLoad) bool) {
	m.Range(func(k, v any) bool {
		return f(k.(string), v.(*WorkLoad))
	})
}

func (m *WorkLoadsMap) Clear() {
	m.Range(func(key, value any) bool {
		m.Delete(key.(string))
		return true
	})
}

func FromNormalWorkLoadsMap(m *WorkLoadsMap, c map[string]*WorkLoad) *WorkLoadsMap {
	if m == nil {
		m = NewWorkLoadsMap()
	} else {
		m.Clear()
	}

	for k, v := range c {
		m.Set(k, v)
	}

	return m
}

func FromWorkLoadsMap(m *WorkLoadsMap, c *WorkLoadsMap) *WorkLoadsMap {
	if m == nil {
		m = NewWorkLoadsMap()
	} else {
		m.Clear()
	}

	if c != nil {
		c.Callback(func(key string, value *WorkLoad) bool {
			m.Set(key, value)
			return true
		})
	}

	return m
}

type TasksMap struct {
	*sync.Map
}

func NewTasksMap() *TasksMap {
	s := new(sync.Map)
	m := &TasksMap{Map: s}
	return m
}

func (m *TasksMap) Get(key string) *Task {
	if v, ok := m.Load(key); ok {
		return v.(*Task)
	}
	return nil
}

func (m *TasksMap) CheckAndGet(key string) (*Task, bool) {
	v, ok := m.Load(key)
	if ok {
		return v.(*Task), true
	}
	return nil, false
}

func (m *TasksMap) Set(key string, value *Task) {
	m.Store(key, value)
}

func (m *TasksMap) LoadOrStore(key string, value *Task) (*Task, bool) {
	v, ok := m.Map.LoadOrStore(key, value)
	return v.(*Task), ok
}

func (m *TasksMap) ToNormalMap(c map[string]*Task) {
	// Clear the old values in the output map
	for k := range c {
		delete(c, k)
	}

	// Insert all values from the TasksMap to the output map
	m.Callback(func(key string, value *Task) bool {
		c[key] = value
		return true
	})
}

func (m *TasksMap) ToNewMap() map[string]*Task {
	result := make(map[string]*Task)
	m.Range(func(k, v any) bool {
		result[k.(string)] = v.(*Task)
		return true
	})
	return result
}

func (m *TasksMap) Callback(f func(key string, value *Task) bool) {
	m.Range(func(k, v any) bool {
		return f(k.(string), v.(*Task))
	})
}

func (m *TasksMap) Clear() {
	m.Range(func(key, value any) bool {
		m.Delete(key.(string))
		return true
	})
}

func FromNormalTasksMap(m *TasksMap, c map[string]*Task) *TasksMap {
	if m == nil {
		m = NewTasksMap()
	} else {
		m.Clear()
	}

	for k, v := range c {
		m.Set(k, v)
	}

	return m
}

func FromTasksMap(m *TasksMap, c *TasksMap) *TasksMap {
	if m == nil {
		m = NewTasksMap()
	} else {
		m.Clear()
	}

	if c != nil {
		c.Callback(func(key string, value *Task) bool {
			m.Set(key, value)
			return true
		})
	}

	return m
}

type VersionsMap struct {
	*sync.Map
}

func NewVersionsMap() *VersionsMap {
	s := new(sync.Map)
	m := &VersionsMap{Map: s}
	return m
}

func (m *VersionsMap) Get(key string) *version.Version {
	if v, ok := m.Load(key); ok {
		return v.(*version.Version)
	}
	return nil
}

func (m *VersionsMap) CheckAndGet(key string) (*version.Version, bool) {
	v, ok := m.Load(key)
	if ok {
		return v.(*version.Version), true
	}
	return nil, false
}

func (m *VersionsMap) Set(key string, value *version.Version) {
	m.Store(key, value)
}

func (m *VersionsMap) ToNormalMap(c map[string]*version.Version) {
	// Clear the old values in the output map
	for k := range c {
		delete(c, k)
	}

	// Insert all values from the VersionsMap to the output map
	m.Callback(func(key string, value *version.Version) bool {
		c[key] = value
		return true
	})
}

func (m *VersionsMap) ToNewMap() map[string]*version.Version {
	result := make(map[string]*version.Version)
	m.Range(func(k, v any) bool {
		result[k.(string)] = v.(*version.Version)
		return true
	})
	return result
}

func (m *VersionsMap) Callback(f func(key string, value *version.Version) bool) {
	m.Range(func(k, v any) bool {
		return f(k.(string), v.(*version.Version))
	})
}

func (m *VersionsMap) Clear() {
	m.Range(func(key, value any) bool {
		m.Delete(key.(string))
		return true
	})
}

func FromNormalVersionsMap(m *VersionsMap, c map[string]*version.Version) *VersionsMap {
	if m == nil {
		m = NewVersionsMap()
	} else {
		m.Clear()
	}

	for k, v := range c {
		m.Set(k, v)
	}

	return m
}

func FromVersionsMap(m *VersionsMap, c *VersionsMap) *VersionsMap {
	if m == nil {
		m = NewVersionsMap()
	} else {
		m.Clear()
	}

	if c != nil {
		c.Callback(func(key string, value *version.Version) bool {
			m.Set(key, value)
			return true
		})
	}

	return m
}

type SingleValue string

func (s SingleValue) String() string {
	return string(s)
}

func (s *SingleValue) Print(varname string) string {
	return fmt.Sprintf("%s=%s", varname, s.String())
}

func (s *SingleValue) PrintWithExclude(varname string, exclude VariableValue) []string {
	if exclude != nil && s.IsEqual(exclude) {
		return nil
	}

	return []string{s.Print(varname)}
}

func (s *SingleValue) Append(value string) {
	s.Set(value)
}

func (s *SingleValue) Set(value string) {
	*s = SingleValue(value)
}

func (s SingleValue) IsEqual(other VariableValue) bool {
	if o, ok := other.(*SingleValue); ok {
		return s == *o
	}
	return false
}

type SliceValue []string

func (sv SliceValue) String() string {
	sorted := make([]string, len(sv))
	copy(sorted, sv)
	slices.Sort(sorted)
	return strings.Join(sorted, ",")
}

func (sv SliceValue) Print(varname string) string {
	return strings.Join(sv.PrintWithExclude(varname, nil), "\n")
}

func (sv SliceValue) PrintWithExclude(varname string, exclude VariableValue) []string {
	excludeMap := make(map[string]struct{})
	if exclude != nil {
		if o, ok := exclude.(*SliceValue); ok {
			for _, v := range *o {
				excludeMap[v] = struct{}{}
			}
		}
	}

	filtered := make([]string, 0, len(sv))
	for _, v := range sv {
		if _, found := excludeMap[v]; !found {
			filtered = append(filtered, v)
		}
	}

	slices.Sort(filtered)

	pairs := make([]string, 0, len(filtered))
	for _, v := range filtered {
		pairs = append(pairs, fmt.Sprintf("%s=%s", varname, v))
	}
	return pairs
}

func (sv *SliceValue) Append(value string) {
	parts := strings.Split(value, ",")
	for _, part := range parts {
		v := strings.TrimSpace(part)
		if !slices.Contains(*sv, v) {
			*sv = append(*sv, v)
		}
	}
}

func (sv *SliceValue) Set(value string) {
	parts := strings.Split(value, ",")
	for _, part := range parts {
		v := strings.TrimSpace(part)
		*sv = append(*sv, v)
	}
}

func (sv *SliceValue) IsEqual(other VariableValue) bool {
	o, ok := other.(*SliceValue)
	if !ok {
		return false
	}
	if len(*sv) != len(*o) {
		return false
	}

	sortedA := make([]string, len(*sv))
	copy(sortedA, *sv)
	slices.Sort(sortedA)

	sortedB := make([]string, len(*o))
	copy(sortedB, *o)
	slices.Sort(sortedB)

	for i := range sortedA {
		if sortedA[i] != sortedB[i] {
			return false
		}
	}
	return true
}

type MapValue map[string]string

func (mv MapValue) String() string {
	pairs := make([]string, 0, len(mv))
	for k, v := range mv {
		pairs = append(pairs, fmt.Sprintf("%s=%s", k, v))
	}
	slices.Sort(pairs)
	return strings.Join(pairs, ",")
}

func (mv MapValue) Print(varname string) string {
	return strings.Join(mv.PrintWithExclude(varname, nil), "\n")
}

func (mv MapValue) PrintWithExclude(varname string, exclude VariableValue) []string {
	pairs := make([]string, 0)

	if strings.ToLower(varname) == "optimizer_switch" {
		varname = "loose_optimizer_switch"
	}

	o, ok := exclude.(MapValue)
	if !ok {
		o = make(MapValue)
	}

	for k, v := range mv {
		if ov, found := o[k]; found && ov == v {
			continue
		}

		pairs = append(pairs, fmt.Sprintf("%s='%s=%s'", varname, k, v))
	}

	slices.Sort(pairs)
	return pairs
}

func (mv MapValue) Append(value string) {
	mv.Set(value)
}

func (mv MapValue) Set(value string) {
	parts := strings.Split(value, ",")
	for _, part := range parts {
		kv := strings.SplitN(part, "=", 2)
		if len(kv) == 2 {
			k := strings.TrimSpace(kv[0])
			vv := strings.TrimSpace(kv[1])
			mv[k] = vv
		}
	}
}

func (mv MapValue) IsEqual(other VariableValue) bool {
	o, ok := other.(MapValue)
	if !ok {
		return false
	}
	if len(mv) != len(o) {
		return false
	}
	for k, v := range mv {
		if ov, ok := o[k]; !ok || ov != v {
			return false
		}
	}
	return true
}

type VariableValue interface {
	String() string
	Print(varname string) string
	PrintWithExclude(varname string, exclude VariableValue) []string
	Append(value string)
	Set(value string)
	IsEqual(other VariableValue) bool
}

var RepeatOptions = []string{
	"optimizer_switch",
	"performance_schema_instrument",
	"replicate_do_db",
	"replicate_ignore_db",
	"replicate_do_table",
	"replicate_ignore_table",
	"replicate_wild_do_table",
	"replicate_wild_ignore_table",
	"replicate_rewrite_db",
	"binlog_do_db",
	"binlog_ignore_db",
	"plugin_load_add",
	"init_connect",
	"ignore_db_dir",
}

type VariableState struct {
	VariableName          string        `json:"variableName"`
	RuntimeName           string        `json:"runtimeName"`
	Config                VariableValue `json:"cfgValue"`
	Deployed              VariableValue `json:"value"`
	Runtime               VariableValue `json:"runtimeValue"`
	Preserved             VariableValue `json:"preservedValue"`
	PreservedSource       string        `json:"preservedSource,omitempty"`       // "server-specific", "cluster-level", or empty
	PreservedPriority     int           `json:"preservedPriority,omitempty"`     // 1=server-specific, 2=cluster-level, 3=none/excluded
	IsExcludedFromCluster bool          `json:"isExcludedFromCluster,omitempty"` // true if server is excluded from cluster-level preserved var
	Dropped               bool          `json:"dropped,omitempty"`               // true if variable was intentionally removed (e.g. deprecated in newer version)
}

type LastConfigUpdate struct {
	Config   time.Time `json:"config"`
	Deployed time.Time `json:"deployed"`
}

func NewVariableState(varname string) *VariableState {
	return &VariableState{
		VariableName: strings.ToLower(varname),
		Config:       nil,
		Deployed:     nil,
		Preserved:    nil,
		Runtime:      nil,
	}
}

func (v *VariableState) IsEqual() bool {
	if v.Config == nil && v.Deployed == nil {
		return true
	}
	if v.Config == nil || v.Deployed == nil {
		return false
	}

	return v.Config.String() == v.Deployed.String()
}

func (v *VariableState) IsPreserved() bool {
	if v.Preserved == nil {
		return false
	}

	// If the preserved value is different from the config value
	if !v.Preserved.IsEqual(v.Config) {
		return true
	}

	return false
}

func (v *VariableState) AllowRepeatOptions() bool {
	return slices.Contains(RepeatOptions, v.VariableName)
}

func (v *VariableState) setVariableValue(target *VariableValue, value string) {
	if *target == nil {
		isMap := strings.Contains(value, "=")
		if !v.AllowRepeatOptions() {
			*target = new(SingleValue)
		} else if isMap {
			*target = make(MapValue)
		} else {
			*target = new(SliceValue)
		}
	}

	if v.AllowRepeatOptions() {
		(*target).Append(value)
	} else {
		(*target).Set(value)
	}
}

func (v *VariableState) SetConfigValue(value string) {
	v.setVariableValue(&v.Config, value)
}

func (v *VariableState) SetDeployedValue(value string) {
	v.setVariableValue(&v.Deployed, value)
}

func (v *VariableState) SetRuntimeValue(value string) {
	v.setVariableValue(&v.Runtime, value)
}

func (v *VariableState) SetPreservedValue(value string) {
	v.setVariableValue(&v.Preserved, value)
}

func (v *VariableState) UnsetConfigValue() {
	v.Config = nil
}

func (v *VariableState) UnsetDeployedValue() {
	v.Deployed = nil
}

func (v *VariableState) UnsetRuntimeValue() {
	v.Runtime = nil
}

func (v *VariableState) UnsetPreservedValue() {
	v.Preserved = nil
}

func (v *VariableState) Print(conftype string) string {
	if conftype == "config" && v.Config != nil {
		return v.Config.Print(v.VariableName)
	} else if conftype == "deployed" && v.Deployed != nil {
		return v.Deployed.Print(v.VariableName)
	} else if conftype == "runtime" && v.Runtime != nil {
		return v.Runtime.Print(v.VariableName)
	} else if conftype == "preserved" && v.Preserved != nil {
		return v.Preserved.Print(v.VariableName)
	}
	return ""
}

func (v *VariableState) PrintDeployedDelta() string {
	if v.Deployed == nil {
		return ""
	}

	return strings.Join(v.Deployed.PrintWithExclude(v.VariableName, v.Config), "\n")
}

func (vs VariableState) MarshalJSON() ([]byte, error) {
	type Alias VariableState

	// the JSON is what the API shows: a secret variable's values never go out in clear (F10)
	secret := IsSecretVariableName(vs.VariableName)
	toStr := func(v VariableValue) *string {
		if v == nil {
			return nil
		}
		s := v.String()
		if secret {
			s = RedactedValue
		}
		return &s
	}

	return json.Marshal(&struct {
		Config    *string `json:"cfgValue"`
		Deployed  *string `json:"value"`
		Runtime   *string `json:"runtimeValue"`
		Preserved *string `json:"preservedValue"`
		Alias
	}{
		Config:    toStr(vs.Config),
		Deployed:  toStr(vs.Deployed),
		Runtime:   toStr(vs.Runtime),
		Preserved: toStr(vs.Preserved),
		Alias:     (Alias)(vs),
	})
}

type VariablesMap struct {
	*sync.Map
	deployedChanged bool       // Flag to track if deployed values have changed
	changeMutex     sync.Mutex // Mutex to protect the flag
}

func NewVariablesMap() *VariablesMap {
	s := new(sync.Map)
	m := &VariablesMap{
		Map:             s,
		deployedChanged: false,
	}
	return m
}

func (m *VariablesMap) Get(key string) *VariableState {
	lowKey := strings.ToLower(key)
	if v, ok := m.Load(lowKey); ok {
		return v.(*VariableState)
	}
	return nil
}

func (m *VariablesMap) CheckAndGet(key string) (*VariableState, bool) {
	lowKey := strings.ToLower(key)
	v, ok := m.Load(lowKey)
	if ok {
		return v.(*VariableState), true
	}
	return nil, false
}

func (m *VariablesMap) Set(key string, value *VariableState) {
	m.Store(strings.ToLower(key), value)
}

func (m *VariablesMap) ToNormalMap(c map[string]*VariableState) {
	// Clear the old values in the output map
	for k := range c {
		delete(c, k)
	}

	// Insert all values from the VariablesMap to the output map
	m.Callback(func(key string, value *VariableState) bool {
		c[key] = value
		return true
	})
}

func (m *VariablesMap) ToNewMap() map[string]*VariableState {
	result := make(map[string]*VariableState)
	m.Range(func(k, v any) bool {
		result[k.(string)] = v.(*VariableState)
		return true
	})
	return result
}

func (m *VariablesMap) Callback(f func(key string, value *VariableState) bool) {
	m.Range(func(k, v any) bool {
		return f(k.(string), v.(*VariableState))
	})
}

func (m *VariablesMap) Clear() {
	m.Range(func(key, value any) bool {
		m.Delete(key.(string))
		return true
	})
}

func FromNormalVariablesMap(m *VariablesMap, c map[string]*VariableState) *VariablesMap {
	if m == nil {
		m = NewVariablesMap()
	} else {
		m.Clear()
	}

	for k, v := range c {
		m.Set(k, v)
	}

	return m
}

func FromVariablesMap(m *VariablesMap, c *VariablesMap) *VariablesMap {
	if m == nil {
		m = NewVariablesMap()
	} else {
		m.Clear()
	}

	if c != nil {
		c.Callback(func(key string, value *VariableState) bool {
			m.Set(key, value)
			return true
		})
	}

	return m
}

// HasConfigValues returns true if any variable has a non-nil Config value.
// Used to guard delta computation: without config data (e.g. dummy.cnf missing),
// every deployed variable would appear deprecated.
func (m *VariablesMap) HasConfigValues() bool {
	hasConfig := false
	m.Range(func(key, value any) bool {
		if state, ok := value.(*VariableState); ok && state.Config != nil {
			hasConfig = true
			return false
		}
		return true
	})
	return hasConfig
}

// HasDeployedValues returns true if any variable has a non-nil Deployed value.
func (m *VariablesMap) HasDeployedValues() bool {
	hasDeployed := false
	m.Range(func(key, value any) bool {
		if state, ok := value.(*VariableState); ok && state.Deployed != nil {
			hasDeployed = true
			return false
		}
		return true
	})
	return hasDeployed
}

func (m *VariablesMap) EmptyDeployedValues() {
	m.Range(func(key, value any) bool {
		if state, ok := value.(*VariableState); ok {
			state.Deployed = nil
		}
		return true
	})
}

func (m *VariablesMap) EmptyConfigValues() {
	m.Range(func(key, value any) bool {
		if state, ok := value.(*VariableState); ok {
			state.Config = nil
		}
		return true
	})
}

func (m *VariablesMap) EmptyRuntimeValues() {
	m.Range(func(key, value any) bool {
		if state, ok := value.(*VariableState); ok {
			state.Runtime = nil
		}
		return true
	})
}

func (m *VariablesMap) EmptyPreservedValues() {
	m.Range(func(key, value any) bool {
		if state, ok := value.(*VariableState); ok {
			state.Preserved = nil
		}
		return true
	})
}

// DropReconciledAgreed drops the agreed (03_agreed.cnf) marking of every variable
// the DB now actually runs at the compliance (Config) value: the agree has served
// its purpose (it only exists to hold a value "until the DB is restarted with the
// compliance value"), so once Runtime == Config it must be cleared to avoid a
// phantom pending diff. It NEVER touches operator-forced values: only agreed ones
// (Preserved set with an empty PreservedSource) are considered — server-specific
// or cluster-level preserved values (PreservedSource != "") are left untouched.
// Returns the names of the variables whose agree was dropped.
func (m *VariablesMap) DropReconciledAgreed() []string {
	var dropped []string
	m.Range(func(key, value any) bool {
		state, ok := value.(*VariableState)
		if !ok {
			return true
		}
		// Only agreed values: Preserved set, no explicit preserve source.
		if state.Preserved == nil || state.PreservedSource != "" {
			return true
		}
		// Need both the runtime value and the compliance value to compare.
		if state.Runtime == nil || state.Config == nil {
			return true
		}
		if state.Runtime.String() == state.Config.String() {
			state.UnsetPreservedValue()
			dropped = append(dropped, state.VariableName)
		}
		return true
	})
	return dropped
}

// DynamicResizeMemoryVariables are the variables the dynamic memory resize sets online
// (cluster resizeMemorySQL and applyRedoLogResize; a unit test there keeps both in step
// with this list). Their value follows the memory of the container, so a value kept
// from an earlier size is wrong after a resize.
var DynamicResizeMemoryVariables = []string{
	"innodb_buffer_pool_size",
	"key_buffer_size",
	"tmp_table_size",
	"max_heap_table_size",
	"join_buffer_size",
	"join_buffer_space_limit",
	"mrr_buffer_size",
	"max_session_mem_used",
	"query_cache_size",
	"innodb_log_file_size",
	"innodb_redo_log_capacity",
}

// ReleaseDynamicResizeMemoryPreserved, for auto-agree (prov-db-compliance-auto-agree),
// releases the variables the dynamic resize manages from any value kept in
// 01_preserved.cnf or 03_agreed.cnf that differs from the configurator value: the value
// is agreed to Config (PreservedSource cleared, so it goes to 03_agreed.cnf and the DB
// takes it at its next restart). Without it, a value preserved at one container size
// (e.g. an 8 GB buffer pool kept from a 32 GB container) came back at every restart after
// a resize down, and the first full read OOM-killed the server. A cluster-level preserve
// (prov-db-config-preserve-vars) is a cluster setting re-read at every load and is left
// alone. Returns "name old -> new" for each released variable.
func (m *VariablesMap) ReleaseDynamicResizeMemoryPreserved() []string {
	var released []string
	for _, name := range DynamicResizeMemoryVariables {
		state, ok := m.CheckAndGet(name)
		if !ok || state.Preserved == nil || state.Config == nil || state.PreservedSource == "cluster-level" {
			continue
		}
		if state.Preserved.String() == state.Config.String() {
			continue
		}
		old := state.Preserved.String()
		state.SetPreservedValue(state.Config.String())
		state.PreservedSource = ""
		released = append(released, fmt.Sprintf("%s %s -> %s", state.VariableName, old, state.Config.String()))
	}
	return released
}

// AutoAgreeValueDeltas agrees every value-differs delta to the compliance
// (Config) value: a known variable (Config != nil) whose deployed value differs
// from Config and is neither preserved nor dropped. Agreeing sets Preserved =
// Config, which routes it to 03_agreed.cnf so the DB adopts the compliance value
// on its next restart (and DropReconciledAgreed clears it afterwards). Scoped to
// value-differs only: no-config / dropped variables are left for manual review
// (loose_ hides deprecation — see #1495). Returns the agreed variable names.
func (m *VariablesMap) AutoAgreeValueDeltas() []string {
	var agreed []string
	m.Range(func(key, value any) bool {
		state, ok := value.(*VariableState)
		if !ok {
			return true
		}
		// Skip anything already decided (preserved/agreed) or an accepted drop.
		if state.Preserved != nil || state.Dropped {
			return true
		}
		// Value-differs only: needs both a compliance value and a deployed value.
		if state.Config == nil || state.Deployed == nil {
			return true
		}
		if state.Deployed.String() != state.Config.String() {
			state.SetPreservedValue(state.Config.String())
			agreed = append(agreed, state.VariableName)
		}
		return true
	})
	return agreed
}

func (m *VariablesMap) SetDeployedValue(varname string, value string) {
	lowerVarName := strings.ToLower(varname)
	if state, ok := m.Load(lowerVarName); ok {
		state.(*VariableState).SetDeployedValue(value)
	} else {
		state := NewVariableState(lowerVarName)
		state.SetDeployedValue(value)
		m.Store(lowerVarName, state)
	}
}

func (m *VariablesMap) SetDeployedValues(strmap map[string]string) {
	for k, v := range strmap {
		m.SetDeployedValue(k, v)
	}
}

func (m *VariablesMap) SetRuntimeValue(varname string, value string) {
	lowervarname := strings.ToLower(varname)
	if state, ok := m.Load(lowervarname); ok {
		state.(*VariableState).SetRuntimeValue(value)
	} else {
		state := NewVariableState(lowervarname)
		state.SetRuntimeValue(value)
		m.Store(lowervarname, state)
	}
}

// SetRuntimeValues applies the live DB variable values and returns how many
// actually changed since the previous tick. Callers gate per-tick reconciliation
// work (DropReconciledAgreed) on a non-zero return: a variable can only become
// reconciled (Runtime == Config) when its runtime value moves, so in the steady
// state — runtime identical tick to tick — the drop walk is skipped entirely.
func (m *VariablesMap) SetRuntimeValues(strmap map[string]string) int {
	changed := 0
	for k, v := range strmap {
		lowervarname := strings.ToLower(k)
		state, ok := m.Load(lowervarname)
		if !ok {
			ns := NewVariableState(lowervarname)
			ns.SetRuntimeValue(v)
			m.Store(lowervarname, ns)
			changed++
			continue
		}
		vs := state.(*VariableState)
		before := ""
		if vs.Runtime != nil {
			before = vs.Runtime.String()
		}
		vs.SetRuntimeValue(v)
		after := ""
		if vs.Runtime != nil {
			after = vs.Runtime.String()
		}
		if before != after {
			changed++
		}
	}
	return changed
}

func (m *VariablesMap) SetConfigValue(varname string, value string) {
	lowervarname := strings.ToLower(varname)
	if state, ok := m.Load(lowervarname); ok {
		state.(*VariableState).SetConfigValue(value)
	} else {
		state := NewVariableState(lowervarname)
		state.SetConfigValue(value)
		m.Store(lowervarname, state)
	}
}

func (m *VariablesMap) SetConfigValues(strmap map[string]string) {
	for k, v := range strmap {
		m.SetConfigValue(k, v)
	}
}

func (m *VariablesMap) SetPreservedValue(varname string, value string) {
	lowerVarName := strings.ToLower(varname)
	if state, ok := m.Load(lowerVarName); ok {
		state.(*VariableState).SetPreservedValue(value)
	} else {
		state := NewVariableState(lowerVarName)
		state.SetPreservedValue(value)
		m.Store(lowerVarName, state)
	}
}

func (m *VariablesMap) SetPreservedValues(strmap map[string]string) {
	for k, v := range strmap {
		m.SetPreservedValue(k, v)
	}
}

// HasDeployedChanged returns true if deployed values have changed since last check
func (m *VariablesMap) HasDeployedChanged() bool {
	m.changeMutex.Lock()
	defer m.changeMutex.Unlock()
	return m.deployedChanged
}

// MarkDeployedChanged marks that deployed values have changed
func (m *VariablesMap) MarkDeployedChanged() {
	m.changeMutex.Lock()
	defer m.changeMutex.Unlock()
	m.deployedChanged = true
}

// ClearDeployedChanged clears the deployed changed flag
func (m *VariablesMap) ClearDeployedChanged() {
	m.changeMutex.Lock()
	defer m.changeMutex.Unlock()
	m.deployedChanged = false
}

func (m *VariablesMap) ToNormalDeployedMap() map[string]string {
	result := make(map[string]string)
	m.Range(func(k, v any) bool {
		val := v.(VariableState)
		if val.Deployed == nil {
			return true
		}

		result[k.(string)] = val.Deployed.String()
		return true
	})
	return result
}

func (m *VariablesMap) ToNormalConfigMap() map[string]string {
	result := make(map[string]string)
	m.Range(func(k, v any) bool {
		val := v.(VariableState)
		if val.Config == nil {
			return true
		}

		result[k.(string)] = val.Config.String()
		return true
	})
	return result
}

func (m *VariablesMap) GetVariables(diff bool) []VariableState {
	result := make([]VariableState, 0)
	m.Range(func(k, v any) bool {
		val := v.(*VariableState)

		if !diff || !val.IsEqual() {
			result = append(result, *val)
		}

		return true
	})
	return result
}

// HasDifferences returns true if there are any differences between config and deployed values
func (m *VariablesMap) HasDifferences() bool {
	hasDiff := false
	m.Range(func(k, v any) bool {
		val := v.(*VariableState)
		if !val.IsEqual() {
			hasDiff = true
			return false // stop iteration
		}
		return true // continue iteration
	})
	return hasDiff
}

func validateVariablesConfigType(cnftype string) error {
	if cnftype != "config" && cnftype != "deployed" && cnftype != "preserved" {
		return fmt.Errorf("invalid config type: %s", cnftype)
	}
	return nil
}

// CredentialConfigVars are the my.cnf options that carry a credential replication-manager
// writes for the database (the S3 storage engine's keys, prov-db-s3-provider): read from a
// cnf, they are left out of the variables map (no API JSON, no delta, no log). The database
// itself shows them as ***** in SHOW VARIABLES.
var CredentialConfigVars = []string{"s3_access_key", "s3_secret_key"}

// IsCredentialConfigVar says whether a normalized option name is one of CredentialConfigVars.
func IsCredentialConfigVar(varname string) bool {
	return slices.Contains(CredentialConfigVars, strings.ToLower(varname))
}

func NormalizeConfigVarName(name string) string {
	return strings.TrimSpace(strings.TrimPrefix(strings.ReplaceAll(name, "-", "_"), "loose_"))
}

// IsValidConfigVarName reports whether name is a usable MariaDB/MySQL option name, i.e.
// safe to read into the variables map and later write to a my.cnf. A name that is empty,
// or the bare "loose_"/"loose-" prefix with nothing after it, would be written as
// "loose_=<value>", which mariadbd rejects at startup as a fatal ambiguous option
// ("--loose-=...", "variable prefix ... is not unique") during its config check, so the
// server never starts and emits no server error log (#2278). A name is accepted when,
// after stripping a loose_/loose- prefix, it is non-empty and made only of letters,
// digits, underscore, dot or hyphen (dot covers plugin-qualified options).
func IsValidConfigVarName(name string) bool {
	name = strings.TrimPrefix(name, "loose_")
	name = strings.TrimPrefix(name, "loose-")
	if name == "" {
		return false
	}
	for _, r := range name {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' || r == '.' || r == '-') {
			return false
		}
	}
	return true
}

func LoadMySQLConfigSection(path string) (*ini.Section, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	// Convert bare boolean keys (no '=') to 'key = ' so AllowShadows works for
	// duplicate boolean keys too. The ini library forbids shadowing boolean keys.
	preprocessed := preprocessMySQLConfigContent(string(raw))
	cfgFile, err := ini.LoadSources(ini.LoadOptions{AllowShadows: true}, []byte(preprocessed))
	if err != nil {
		return nil, err
	}
	return cfgFile.Section("mysqld"), nil
}

// preprocessMySQLConfigContent converts bare boolean keys (keys without '=') to
// 'key = ' so that AllowShadows can handle duplicate occurrences of them.
func preprocessMySQLConfigContent(content string) string {
	lines := strings.Split(content, "\n")
	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || trimmed[0] == '#' || trimmed[0] == ';' || trimmed[0] == '[' {
			continue
		}
		// Strip inline comment to check if the key portion has '='
		keyPart := trimmed
		for _, ch := range []string{"#", ";"} {
			if idx := strings.Index(keyPart, ch); idx != -1 {
				keyPart = strings.TrimSpace(keyPart[:idx])
			}
		}
		if keyPart != "" && !strings.Contains(keyPart, "=") {
			// Boolean key — rewrite as 'key = true' so the ini parser treats it as a
			// regular key. This allows AllowShadows to work for duplicate occurrences.
			leading := line[:len(line)-len(strings.TrimLeft(line, " \t"))]
			lines[i] = leading + keyPart + " = true"
		}
	}
	return strings.Join(lines, "\n")
}

func (m *VariablesMap) loadFromSection(section *ini.Section, cnftype string) {
	if section != nil {
		var setValue func(string, string)
		switch cnftype {
		case "config":
			setValue = m.SetConfigValue
		case "deployed":
			setValue = m.SetDeployedValue
		case "preserved":
			setValue = m.SetPreservedValue
		}

		quoteTrimmer := strings.NewReplacer("\u2018", "", "\u2019", "")

		for _, key := range section.Keys() {
			varname := NormalizeConfigVarName(key.Name())
			// Drop an empty/malformed name (e.g. a "loose_=true" line whose loose_ prefix
			// strips to nothing) so the junk never enters the map and cannot later be
			// written back as a fatal bare "loose_=" (#2278).
			if !IsValidConfigVarName(varname) {
				continue
			}
			// A credential the database masks in SHOW VARIABLES (the S3 engine's keys) never
			// enters the map: it would reach the API JSON and the config deltas (F10).
			if IsCredentialConfigVar(varname) {
				continue
			}
			// Use INI shadows to honor MySQL last-wins behavior for non-repeat options.
			values := key.ValueWithShadows()
			if len(values) == 0 {
				continue
			}

			if slices.Contains(RepeatOptions, varname) {
				for _, v := range values {
					if strings.ContainsAny(v, "\u2018\u2019") {
						v = quoteTrimmer.Replace(v)
					}
					setValue(varname, v)
				}
			} else {
				// Non-repeat option: last occurrence wins.
				v := values[len(values)-1]
				if strings.ContainsAny(v, "\u2018\u2019") {
					v = quoteTrimmer.Replace(v)
				}
				setValue(varname, v)
			}
		}
	}

	// Mark deployed values as changed if this was a deployed config load
	if cnftype == "deployed" {
		m.MarkDeployedChanged()
	}
}

func (m *VariablesMap) LoadFromSection(section *ini.Section, cnftype string) error {
	if err := validateVariablesConfigType(cnftype); err != nil {
		return err
	}
	m.loadFromSection(section, cnftype)
	return nil
}

func (m *VariablesMap) LoadFromConfigFile(path string, cnftype string) error {
	if err := validateVariablesConfigType(cnftype); err != nil {
		return err
	}

	section, err := LoadMySQLConfigSection(path)
	if err != nil {
		return err
	}

	m.loadFromSection(section, cnftype)
	return nil
}
