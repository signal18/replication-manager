// Package licensebuilder is the Cloud18 licence-builder (#2309): it builds, for one seat, the
// licence package an instance loads with license-pull (or receives through its -pull repo), and
// tests it on the replication-manager monitor it runs beside. See
// dbaas-portal/doc/LICENSE_PACKAGE_DESIGN.md and doc/implementation/licensebuilder/LICENSE_BUILDER.md.
//
// This file writes the package tar.gz that cluster/logplugin.ExtractPackage reads: the plugins
// and their signatures (made by the Makefile with the Signal18 plugin key) and the manifest.
// The public key is not in the package: every replication-manager release ships it
// (share/plugins/plugin-signing.pub), so a package cannot bring a key of its own.
package licensebuilder

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/signal18/replication-manager/cluster/logplugin"
	"github.com/signal18/replication-manager/cluster/pluginsig"
)

const packageFormat = "cloud18-license-package/v1"

// Plugin is a built plugin binary and its detached signature.
type Plugin struct {
	Name string
	Data []byte
	Sig  []byte
}

// DataFile is a plugin's data file to package, read from disk while the package is written (a
// model is hundreds of MB: never held in memory): Name is its name under the plugin's data
// directory (assistant/<file>), Path where it is.
type DataFile struct {
	Name string
	Path string
}

// WritePackage builds the package of one seat in memory: each plugin under plugins/ (kind plugin,
// placed in the pull dir), its signature embedded in it; a plugin built before the embedded
// signature has its detached one under sigs/ (kind plugin-sig, placed where the verify looks),
// with the manifest naming the seat's URI, the log plugin wire and the platform.
func WritePackage(company, uri string, wire int, platform string, built time.Time, plugins []Plugin) ([]byte, error) {
	var buf bytes.Buffer
	if err := WritePackageTo(&buf, company, uri, wire, platform, built, plugins, nil); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// WritePackageTo writes the package to w, streamed: the plugins, then each data file (kind data,
// placed under <ShareDir>/plugins/data/<name>, its sha256 and size in the manifest, computed while
// it is copied), the manifest last.
func WritePackageTo(w io.Writer, company, uri string, wire int, platform string, built time.Time, plugins []Plugin, data []DataFile) error {
	if len(plugins) == 0 {
		return fmt.Errorf("no plugin to package")
	}
	gz := gzip.NewWriter(w)
	tw := tar.NewWriter(gz)
	man := logplugin.PackageManifest{Format: packageFormat, Company: company, URI: uri, Wire: wire,
		Platform: platform, Built: built.UTC().Format(time.RFC3339)}

	add := func(path string, data []byte) error {
		if err := tw.WriteHeader(&tar.Header{Name: path, Mode: 0o644, Size: int64(len(data)), ModTime: built}); err != nil {
			return err
		}
		_, err := tw.Write(data)
		return err
	}

	sort.Slice(plugins, func(i, j int) bool { return plugins[i].Name < plugins[j].Name })
	for _, p := range plugins {
		if len(p.Sig) == 0 && !pluginsig.HasSignature(p.Data) {
			return fmt.Errorf("plugin %s has no signature", p.Name)
		}
		if err := add("plugins/"+p.Name, p.Data); err != nil {
			return err
		}
		man.Entries = append(man.Entries, logplugin.ManifestEntry{Path: "plugins/" + p.Name, Dest: p.Name, Kind: "plugin"})
		if len(p.Sig) == 0 { // the signature is in the binary
			continue
		}
		if err := add("sigs/"+p.Name+".sig", p.Sig); err != nil {
			return err
		}
		man.Entries = append(man.Entries,
			logplugin.ManifestEntry{Path: "sigs/" + p.Name + ".sig", Dest: p.Name + ".sig", Kind: "plugin-sig"})
	}

	sort.Slice(data, func(i, j int) bool { return data[i].Name < data[j].Name })
	for _, d := range data {
		e, err := addData(tw, d, built)
		if err != nil {
			return err
		}
		man.Entries = append(man.Entries, e)
	}

	manJSON, err := json.MarshalIndent(man, "", "  ")
	if err != nil {
		return err
	}
	if err := add("manifest.json", manJSON); err != nil {
		return err
	}
	if err := tw.Close(); err != nil {
		return err
	}
	return gz.Close()
}

// addData copies one data file into the package, its sha256 computed on the way.
func addData(tw *tar.Writer, d DataFile, built time.Time) (logplugin.ManifestEntry, error) {
	var e logplugin.ManifestEntry
	if d.Name == "" || strings.HasPrefix(d.Name, "/") || strings.Contains(d.Name, "..") {
		return e, fmt.Errorf("data file name %q refused", d.Name)
	}
	f, err := os.Open(d.Path) // #nosec G304 -- a file of the build
	if err != nil {
		return e, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return e, err
	}
	path := "data/" + d.Name
	if err := tw.WriteHeader(&tar.Header{Name: path, Mode: 0o644, Size: st.Size(), ModTime: built}); err != nil {
		return e, err
	}
	h := sha256.New()
	if _, err := io.Copy(io.MultiWriter(tw, h), f); err != nil {
		return e, err
	}
	return logplugin.ManifestEntry{Path: path, Dest: d.Name, Kind: logplugin.KindData,
		SHA256: hex.EncodeToString(h.Sum(nil)), Size: st.Size()}, nil
}

// samePackage tells whether two packages carry the same files and the same manifest apart from its
// build time (Built): a rebuild of the same seat, plugins and expiry. Any unreadable package is
// different.
func samePackage(a, b []byte) bool {
	fa, err := packageFiles(a)
	if err != nil {
		return false
	}
	fb, err := packageFiles(b)
	if err != nil || len(fa) != len(fb) {
		return false
	}
	for name, data := range fa {
		if other, ok := fb[name]; !ok || !bytes.Equal(data, other) {
			return false
		}
	}
	return true
}

// samePackageFiles is samePackage for two package files, streamed: each file compared by its
// sha256, the data files by the manifest's (a rebuild of a seat with Vigie: never a new 1 GB blob
// for the same content, F3).
func samePackageFiles(a, b string) bool {
	fa, err := packageDigests(a)
	if err != nil {
		return false
	}
	fb, err := packageDigests(b)
	if err != nil || len(fa) != len(fb) {
		return false
	}
	for name, d := range fa {
		if fb[name] != d {
			return false
		}
	}
	return true
}

// packageDigests reads a package file into name -> sha256 (the manifest without Built).
func packageDigests(path string) (map[string]string, error) {
	f, err := os.Open(path) // #nosec G304 -- a package of the builder or of its -pull clone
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
	out := map[string]string{}
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return out, nil
		}
		if err != nil {
			return nil, err
		}
		if h.Name == "manifest.json" {
			var man logplugin.PackageManifest
			if err := json.NewDecoder(io.LimitReader(tr, 1<<20)).Decode(&man); err != nil {
				return nil, err
			}
			man.Built = ""
			b, err := json.Marshal(man)
			if err != nil {
				return nil, err
			}
			s := sha256.Sum256(b)
			out[h.Name] = hex.EncodeToString(s[:])
			continue
		}
		d := sha256.New()
		if _, err := io.Copy(d, io.LimitReader(tr, 4<<30)); err != nil {
			return nil, err
		}
		out[h.Name] = hex.EncodeToString(d.Sum(nil))
	}
}

// packageFiles reads a package into name -> content, the manifest re-encoded without Built.
func packageFiles(pkg []byte) (map[string][]byte, error) {
	gz, err := gzip.NewReader(bytes.NewReader(pkg))
	if err != nil {
		return nil, err
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	files := map[string][]byte{}
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
		if strings.HasPrefix(h.Name, "data/") {
			// a data file is compared by the sha256 the manifest carries: never read into memory
			continue
		}
		data, err := io.ReadAll(io.LimitReader(tr, 256<<20))
		if err != nil {
			return nil, err
		}
		if h.Name == "manifest.json" {
			var man logplugin.PackageManifest
			if err := json.Unmarshal(data, &man); err != nil {
				return nil, err
			}
			man.Built = ""
			if data, err = json.Marshal(man); err != nil {
				return nil, err
			}
		}
		files[h.Name] = data
	}
	return files, nil
}
