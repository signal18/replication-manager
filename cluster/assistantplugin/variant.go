// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package assistantplugin

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"time"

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

// Choice is the local variant chosen for the memory available, or why none is.
type Choice struct {
	Variant wire.Variant  `json:"variant"`
	Model   wire.DataFile `json:"model"`
	// AvailableBytes: the memory available to the assistant (hostres.Memory.AvailableBytes less
	// ReserveBytes) when the choice was made.
	AvailableBytes int64 `json:"availableBytes"`
	// Reason: why no variant runs (empty when one was chosen).
	Reason string `json:"reason,omitempty"`
	// Skipped: the faster variants not chosen, and why.
	Skipped []string `json:"skipped,omitempty"`
}

// ErrNoVariant: no local variant can run here.
var ErrNoVariant = errors.New("no local model variant can run")

// MB renders bytes in MB for the states and the GUI.
func MB(b int64) string {
	return fmt.Sprintf("%d MB", (b+(1<<19))>>20)
}

// ChooseVariant picks the fastest variant of the manifest whose memory need fits the memory
// available less the reserve and whose model file is delivered and verified (verify: nil when the
// file is there and matches its sha256). Variants are tried in the manifest's order (fastest
// first). A variant that does not fit is never verified: no model file is read for nothing.
func ChooseVariant(m *wire.Manifest, mem hostres.Memory, verify func(wire.DataFile) error) (Choice, error) {
	var c Choice
	c.AvailableBytes = mem.AvailableBytes - ReserveBytes
	if c.AvailableBytes < 0 {
		c.AvailableBytes = 0
	}
	if len(m.Variants) == 0 {
		c.Reason = "the plugin declares no local model"
		return c, fmt.Errorf("%w: %s", ErrNoVariant, c.Reason)
	}
	var smallest *wire.Variant
	var undelivered []string
	for i := range m.Variants {
		v := m.Variants[i]
		if smallest == nil || v.RSSBytes < smallest.RSSBytes {
			smallest = &m.Variants[i]
		}
		if v.RSSBytes > c.AvailableBytes {
			c.Skipped = append(c.Skipped, fmt.Sprintf("%s needs %s", v.Name, MB(v.RSSBytes)))
			continue
		}
		f, ok := m.ModelOf(v)
		if !ok {
			continue
		}
		if err := verify(f); err != nil {
			undelivered = append(undelivered, err.Error())
			c.Skipped = append(c.Skipped, fmt.Sprintf("%s: %v", v.Name, err))
			continue
		}
		c.Variant, c.Model = v, f
		return c, nil
	}
	if len(undelivered) > 0 {
		c.Reason = "the model is not delivered or does not match the plugin: " + undelivered[0]
	} else {
		c.Reason = fmt.Sprintf("not enough memory for the local model: the smallest variant (%s) needs %s, %s available (%s)",
			smallest.Name, MB(smallest.RSSBytes), MB(c.AvailableBytes), memoryOrigin(mem))
	}
	return c, fmt.Errorf("%w: %s", ErrNoVariant, c.Reason)
}

// memoryOrigin says where the available memory comes from, for the state.
func memoryOrigin(mem hostres.Memory) string {
	if mem.LimitBytes > 0 {
		return fmt.Sprintf("%s limit %s, %s in use, %s kept for monitoring", mem.Source, MB(mem.LimitBytes), MB(mem.UsedBytes), MB(ReserveBytes))
	}
	return fmt.Sprintf("host memory available %s, %s kept for monitoring", MB(mem.HostAvailableBytes), MB(ReserveBytes))
}

// Verifier checks data files against the sha256 the plugin's manifest compiles in. A file is
// hashed once per content: the result is kept for its path, size and modification time, so a
// file delivered again (new size or time) is hashed again and an unchanged one never is. The
// progress of a hash in progress is readable (the GUI shows the first verification of a model).
type Verifier struct {
	mu       sync.Mutex
	verified map[string]verifiedFile
	// the hash in progress
	hashing     string
	hashedBytes int64
	hashTotal   int64
}

type verifiedFile struct {
	size  int64
	mtime time.Time
	err   error
}

// NewVerifier returns a verifier with no file known.
func NewVerifier() *Verifier {
	return &Verifier{verified: map[string]verifiedFile{}}
}

// maxVerifierEntries bounds the remembered files (F4): the data directory holds a few.
const maxVerifierEntries = 32

// Verify checks dir/f.File: present, of the declared size, with the declared sha256.
func (v *Verifier) Verify(dir string, f wire.DataFile) error {
	if f.File == "" || f.File != filepath.Base(f.File) {
		return fmt.Errorf("data file name %q refused", f.File)
	}
	path := filepath.Join(dir, f.File)
	st, err := os.Stat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return fmt.Errorf("%s is missing", path)
		}
		return err
	}
	if !st.Mode().IsRegular() {
		return fmt.Errorf("%s is not a regular file", path)
	}
	if f.Size > 0 && st.Size() != f.Size {
		return fmt.Errorf("%s has %d bytes, the plugin expects %d", path, st.Size(), f.Size)
	}
	v.mu.Lock()
	if c, ok := v.verified[path]; ok && c.size == st.Size() && c.mtime.Equal(st.ModTime()) {
		v.mu.Unlock()
		return c.err
	}
	v.hashing, v.hashedBytes, v.hashTotal = f.File, 0, st.Size()
	v.mu.Unlock()
	err = v.hash(path, f.SHA256)
	v.mu.Lock()
	defer v.mu.Unlock()
	v.hashing = ""
	if len(v.verified) >= maxVerifierEntries {
		v.verified = map[string]verifiedFile{}
	}
	v.verified[path] = verifiedFile{size: st.Size(), mtime: st.ModTime(), err: err}
	return err
}

// hash compares the file's sha256 with want.
func (v *Verifier) hash(path, want string) error {
	fh, err := os.Open(path) // #nosec G304 -- a data file name of the signed manifest, under the data dir
	if err != nil {
		return err
	}
	defer fh.Close()
	h := sha256.New()
	buf := make([]byte, 1<<20)
	for {
		n, rerr := fh.Read(buf)
		if n > 0 {
			h.Write(buf[:n])
			v.mu.Lock()
			v.hashedBytes += int64(n)
			v.mu.Unlock()
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			return rerr
		}
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != want {
		return fmt.Errorf("%s does not match the sha256 of the plugin (%s, expected %s): refused", path, got[:12], shortHash(want))
	}
	return nil
}

func shortHash(s string) string {
	if len(s) > 12 {
		return s[:12]
	}
	return s
}

// Progress is the file being hashed, its bytes read and total ("" when none).
func (v *Verifier) Progress() (file string, done, total int64) {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.hashing, v.hashedBytes, v.hashTotal
}
