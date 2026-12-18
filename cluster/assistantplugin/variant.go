// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package assistantplugin

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/signal18/replication-manager/cluster/assistantplugin/wire"
	"github.com/signal18/replication-manager/utils/hostres"
)

// PluginName is the assistant plugin: assistantplugin-rag, built for x86 processors with AVX2 and
// FMA and for arm64; PluginName+AVXSuffix is its build for x86 processors with AVX only.
const (
	PluginName = wire.BinaryPrefix + "rag"
	AVXSuffix  = "-avx"
)

// BinaryFor is the plugin binary this processor runs, "" when none can (no AVX on x86, no dot
// product on arm64).
func BinaryFor(baseline string) string {
	switch baseline {
	case hostres.BaselineAVX2, hostres.BaselineARM64:
		return PluginName
	case hostres.BaselineAVX:
		return PluginName + AVXSuffix
	}
	return ""
}

// ReserveBytes is the memory kept for monitoring (F2): the assistant is given what is available
// less this reserve, never more, so it never pushes replication-manager into memory pressure.
const ReserveBytes = 512 << 20

// Choice is the model chosen for the memory available, or why none runs.
type Choice struct {
	// Model: the model file of the data directory (its name, the Init.Variant), NeedBytes what it
	// needs resident (its size plus the plugin's ModelOverheadBytes).
	Model     string `json:"model,omitempty"`
	NeedBytes int64  `json:"needBytes,omitempty"`
	// AvailableBytes: the memory available to the assistant (hostres.Memory.AvailableBytes less
	// ReserveBytes) when the choice was made.
	AvailableBytes int64 `json:"availableBytes"`
	// Reason: why no model runs (empty when one was chosen).
	Reason string `json:"reason,omitempty"`
}

// ErrNoVariant: no local model can run here.
var ErrNoVariant = errors.New("no local model can run")

// ErrNoData: Vigie's data (the model and the index) is not in the data directory.
var ErrNoData = errors.New("Vigie's data is not delivered")

// MB renders bytes in MB for the states and the GUI.
func MB(b int64) string {
	return fmt.Sprintf("%d MB", (b+(1<<19))>>20)
}

// FindData returns the model file of the data directory (the one file with wire.ModelExtension)
// and checks the index is there. Nothing is read: git delivered the files, the plugin checks it
// can load them.
func FindData(dir string) (model string, size int64, err error) {
	if _, err := os.Stat(filepath.Join(dir, wire.IndexFile)); err != nil {
		return "", 0, fmt.Errorf("%w: no %s in %s", ErrNoData, wire.IndexFile, dir)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return "", 0, fmt.Errorf("%w: %v", ErrNoData, err)
	}
	var models []string
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), wire.ModelExtension) && !strings.HasPrefix(e.Name(), ".") {
			models = append(models, e.Name())
		}
	}
	switch len(models) {
	case 0:
		return "", 0, fmt.Errorf("%w: no model (*%s) in %s", ErrNoData, wire.ModelExtension, dir)
	case 1:
	default:
		return "", 0, fmt.Errorf("%w: %d models in %s (%s), one is shipped", ErrNoData, len(models), dir, strings.Join(models, ", "))
	}
	st, err := os.Stat(filepath.Join(dir, models[0]))
	if err != nil {
		return "", 0, fmt.Errorf("%w: %v", ErrNoData, err)
	}
	return models[0], st.Size(), nil
}

// ChooseModel runs the data directory's model when its file plus the plugin's overhead fits the
// memory available less the reserve; else a state says what it needs and what is available.
func ChooseModel(model string, size, overhead int64, mem hostres.Memory) (Choice, error) {
	c := Choice{AvailableBytes: max(0, mem.AvailableBytes-ReserveBytes), NeedBytes: size + overhead}
	if c.NeedBytes <= c.AvailableBytes {
		c.Model = model
		return c, nil
	}
	c.Reason = fmt.Sprintf("not enough memory for the local model (%s): it needs %s, %s available (%s)",
		strings.TrimSuffix(model, wire.ModelExtension), MB(c.NeedBytes), MB(c.AvailableBytes), memoryOrigin(mem))
	return c, fmt.Errorf("%w: %s", ErrNoVariant, c.Reason)
}

// memoryOrigin says where the available memory comes from, for the state.
func memoryOrigin(mem hostres.Memory) string {
	if mem.LimitBytes > 0 {
		return fmt.Sprintf("%s limit %s, %s in use, %s kept for monitoring", mem.Source, MB(mem.LimitBytes), MB(mem.UsedBytes), MB(ReserveBytes))
	}
	return fmt.Sprintf("host memory available %s, %s kept for monitoring", MB(mem.HostAvailableBytes), MB(ReserveBytes))
}
