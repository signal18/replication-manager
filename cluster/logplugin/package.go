// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2021 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.
// See LICENSE in this directory for the integral text.

package logplugin

import (
	"archive/tar"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/signal18/replication-manager/utils/misc"
)

// A licence package is a tar.gz of plugins signed by the Signal18 key, with settings
// files (cloud18.toml, a cluster's inject.toml), loaded by license-pull (#2309) on a
// replication-manager without internet access: what a git pull of its -pull repo would
// bring. The manifest says where each file goes. Signature verification + loading stay
// the pull's job (syncPluginsFromPull), against plugin-signing-public-key.
type PackageManifest struct {
	Format  string `json:"format"`
	Company string `json:"company"`
	// Wire is the log plugin protocol the plugins were built for (wire.WireVersion, the
	// wire-v<N> of the plugin publishing) and Platform their GOOS/GOARCH: license-pull
	// refuses a package built for another replication-manager.
	Wire     int    `json:"wire"`
	Platform string `json:"platform"`
	// URI is the licence of the package (<company>.<expiry YYYYMM>.<seat>), Built when it was
	// made (RFC3339): two builds of one seat are two packages for license-pull's checksum.
	URI     string          `json:"uri,omitempty"`
	Built   string          `json:"built,omitempty"`
	Entries []ManifestEntry `json:"entries"`
}

// ManifestEntry maps one file in the tar.gz to its destination under the base dir.
type ManifestEntry struct {
	Path string `json:"path"` // name inside the tar.gz
	Dest string `json:"dest"` // relative destination under the base dir (no abs, no ..)
	Kind string `json:"kind"` // plugin | plugin-sig | config | pubkey | data
	// SHA256 and Size of a data file: checked while it is extracted, a file that does not match is
	// never left in place. The plugin that reads it checks it again against the sha256 compiled into
	// its signed binary before it loads it.
	SHA256 string `json:"sha256,omitempty"`
	Size   int64  `json:"size,omitempty"`
}

// KindData is a plugin's data file (Vigie's model files and index), placed under
// <ShareDir>/plugins/data, where the back office's data files go, as a git pull places them.
const KindData = "data"

// maxPackageFileBytes bounds a single extracted file (F3/F4: never extract to
// infinity). A plugin binary is tens of MB; 256 MB is a generous ceiling.
const maxPackageFileBytes = 256 << 20

// maxPackageDataBytes bounds a single data file: a quantized model is under 1 GB.
const maxPackageDataBytes = 2 << 30

// dataSpaceMargin is the free space kept beyond a data file before it is extracted (F3).
const dataSpaceMargin = 256 << 20

// safeJoin resolves a manifest Dest under baseDir, refusing absolute paths and
// traversal so a crafted package can never write outside the datadir.
func safeJoin(baseDir, dest string) (string, error) {
	d := strings.ReplaceAll(dest, `\`, "/")
	if d == "" || d == "." || strings.HasPrefix(d, "/") {
		return "", fmt.Errorf("unsafe package destination %q", dest)
	}
	for _, part := range strings.Split(d, "/") {
		if part == ".." {
			return "", fmt.Errorf("unsafe package destination %q (no '..')", dest)
		}
	}
	full := filepath.Join(baseDir, filepath.Clean(d))
	rel, err := filepath.Rel(baseDir, full)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
		return "", fmt.Errorf("package destination escapes base dir: %q", dest)
	}
	return full, nil
}

// ExtractPackage opens the licence package tar.gz and writes each file its manifest
// lists to its destination. baseByKind maps a manifest Kind (plugin, plugin-sig,
// config, pubkey) to the base directory for that kind; a file whose kind has no base
// is skipped. This lets repman place the plugin binaries and the settings files in
// the pull dir (so the pull's steps run unchanged), and their .sig where the verify
// already looks (ShareDir/plugins). Plugin binaries are made executable. Returns the manifest. It does NOT verify or load; the caller runs
// the usual sync/verify afterwards.
func ExtractPackage(tarGzPath string, baseByKind map[string]string) (*PackageManifest, error) {
	man, err := ReadPackageManifest(tarGzPath)
	if err != nil {
		return nil, err
	}
	want := make(map[string]ManifestEntry, len(man.Entries))
	for _, e := range man.Entries {
		if e.Dest != "" && baseByKind[e.Kind] != "" {
			want[e.Path] = e
		}
	}

	f, err := os.Open(tarGzPath)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return nil, err
	}
	defer gz.Close()

	tr := tar.NewReader(gz)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
		e, ok := want[h.Name]
		if !ok {
			continue
		}
		full, err := safeJoin(baseByKind[e.Kind], e.Dest)
		if err != nil {
			return nil, err
		}
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			return nil, err
		}
		if e.Kind == KindData {
			if err := extractData(tr, h, e, full); err != nil {
				return nil, err
			}
			continue
		}
		mode := os.FileMode(0o644)
		if e.Kind == "plugin" {
			mode = 0o755 // plugin binaries must be executable for LoadPluginsFromDir
		}
		// Replace (unlink + create) rather than truncate in place: an existing destination may
		// be owned by another user or read-only (e.g. a .sig the build wrote as root into a
		// ShareDir the monitor now writes as a less-privileged user). Unlink needs only a
		// writable directory, so the fresh file is created owned by us.
		_ = os.Remove(full)
		out, err := os.OpenFile(full, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, mode)
		if err != nil {
			return nil, err
		}
		n, err := io.Copy(out, io.LimitReader(tr, maxPackageFileBytes+1))
		cerr := out.Close()
		if err != nil {
			return nil, err
		}
		if cerr != nil {
			return nil, cerr
		}
		if n > maxPackageFileBytes {
			_ = os.Remove(full)
			return nil, fmt.Errorf("package file %q exceeds %d bytes", h.Name, int64(maxPackageFileBytes))
		}
	}
	return man, nil
}

// extractData writes one data file of a package: its size bounded, then installData. An unchanged
// file (same size and sha256 in place) is not written again.
func extractData(tr io.Reader, h *tar.Header, e ManifestEntry, full string) error {
	if h.Size > maxPackageDataBytes || (e.Size > 0 && h.Size != e.Size) {
		return fmt.Errorf("package data file %q: %d bytes (manifest %d, bound %d)", h.Name, h.Size, e.Size, int64(maxPackageDataBytes))
	}
	if e.SHA256 != "" {
		if same, _ := fileHasSHA256(full, h.Size, e.SHA256); same {
			_, err := io.Copy(io.Discard, io.LimitReader(tr, h.Size))
			return err
		}
	}
	if err := installData(tr, h.Size, e.SHA256, full); err != nil {
		return fmt.Errorf("package data file %q: %w", h.Name, err)
	}
	return nil
}

// installData writes size bytes of r at full: the free space of its file system checked first (the
// file plus a margin, F3), written beside its destination then renamed over it once complete and,
// when want is set, of that sha256 (atomic: a reader sees the old file or the new one, never a
// part; a failure leaves the old one).
func installData(r io.Reader, size int64, want, full string) error {
	if err := misc.CheckDiskSpace(filepath.Dir(full), uint64(size)+dataSpaceMargin); err != nil {
		return fmt.Errorf("not written: %w", err)
	}
	tmp, err := os.CreateTemp(filepath.Dir(full), "."+filepath.Base(full)+".part-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name()) // nothing once renamed
	sum := sha256.New()
	n, err := io.Copy(io.MultiWriter(tmp, sum), io.LimitReader(r, size+1))
	cerr := tmp.Close()
	if err != nil {
		return err
	}
	if cerr != nil {
		return cerr
	}
	if n != size {
		return fmt.Errorf("%d bytes read, %d expected", n, size)
	}
	if want != "" && hex.EncodeToString(sum.Sum(nil)) != want {
		return fmt.Errorf("does not match its sha256")
	}
	if err := os.Chmod(tmp.Name(), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), full)
}

// SyncDataDir makes dst hold the data files of src, the plugins/data/<plugin> directory of a git
// pull: a file new or changed (another size or time) is copied with installData (bounded, free
// space first, atomic), its time kept so an unchanged file is never read again; a file src no longer
// has is removed from dst, so one version of each file is kept (F3). Dot files and directories are
// skipped. Returns the files written and removed.
func SyncDataDir(src, dst string) (changed int, err error) {
	entries, err := os.ReadDir(src)
	if err != nil {
		return 0, err
	}
	if err := os.MkdirAll(dst, 0o755); err != nil {
		return 0, err
	}
	keep := map[string]bool{}
	var errs []string
	for _, e := range entries {
		if e.IsDir() || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		keep[e.Name()] = true
		si, err := e.Info()
		if err != nil || !si.Mode().IsRegular() {
			continue
		}
		if si.Size() > maxPackageDataBytes {
			errs = append(errs, fmt.Sprintf("%s: %d bytes over the bound %d", e.Name(), si.Size(), int64(maxPackageDataBytes)))
			continue
		}
		target := filepath.Join(dst, e.Name())
		if di, err := os.Stat(target); err == nil && di.Size() == si.Size() && di.ModTime().Equal(si.ModTime()) {
			continue
		}
		f, err := os.Open(filepath.Join(src, e.Name())) // #nosec G304 -- a file of the pull's data dir
		if err != nil {
			errs = append(errs, err.Error())
			continue
		}
		err = installData(f, si.Size(), "", target)
		f.Close()
		if err != nil {
			errs = append(errs, e.Name()+": "+err.Error())
			continue
		}
		_ = os.Chtimes(target, si.ModTime(), si.ModTime())
		changed++
	}
	if old, err := os.ReadDir(dst); err == nil {
		for _, e := range old {
			if e.IsDir() || strings.HasPrefix(e.Name(), ".") || keep[e.Name()] {
				continue
			}
			if os.Remove(filepath.Join(dst, e.Name())) == nil {
				changed++
			}
		}
	}
	if len(errs) > 0 {
		return changed, fmt.Errorf("%s", strings.Join(errs, "; "))
	}
	return changed, nil
}

// fileHasSHA256 says whether the file at path has that size and sha256.
func fileHasSHA256(path string, size int64, want string) (bool, error) {
	f, err := os.Open(path) // #nosec G304 -- a destination checked by safeJoin
	if err != nil {
		return false, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || st.Size() != size {
		return false, err
	}
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return false, err
	}
	return hex.EncodeToString(h.Sum(nil)) == want, nil
}

// ReadPackageManifest reads the manifest.json of a package, without extracting anything.
func ReadPackageManifest(tarGzPath string) (*PackageManifest, error) {
	f, err := os.Open(tarGzPath)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return nil, err
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return nil, fmt.Errorf("manifest.json not found in package %s", tarGzPath)
		}
		if err != nil {
			return nil, err
		}
		if h.Name == "manifest.json" {
			var man PackageManifest
			if err := json.NewDecoder(io.LimitReader(tr, 1<<20)).Decode(&man); err != nil {
				return nil, fmt.Errorf("manifest.json: %w", err)
			}
			return &man, nil
		}
	}
}
