// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

// Package pluginsig is the signature a plugin binary carries in itself: the only proof that
// Signal18 built it. The build signs every plugin with the official key and appends the
// signature to the binary; replication-manager verifies it with its public key and checks the
// plugin's name and wire version against what it speaks for that plugin family. A plugin then
// runs on every release of the same wire, whatever build made it, with no file beside it.
//
// Format (doc/implementation/cluster/PLUGIN_EMBEDDED_SIGNATURE.md), appended to the binary:
//
//	<binary> <meta JSON> <signature, 64 bytes> <len(meta JSON), uint32 BE> <format, uint32 BE> <magic, 8 bytes>
//
// The signed message is the domain prefix, the format, the meta JSON and the SHA-512 of the
// binary, so the signature covers the plugin's name, family and wire: it cannot be moved to
// another plugin. The digest is computed while the file is read: a verification holds the
// trailer in memory, never the binary. Executables ignore bytes after their image (ELF and
// Mach-O load what their headers map), so the signed binary runs unchanged.
//
// The licence file (license.json + license.sig) is not a plugin and keeps its detached
// signature: this package is for plugin binaries only.
//
// Standard library and the wire packages only: the signing tool imports it.
package pluginsig

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha512"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"

	archivewire "github.com/signal18/replication-manager/plugins/archives/wire"
	logwire "github.com/signal18/replication-manager/plugins/logs/wire"
	replwire "github.com/signal18/replication-manager/plugins/replication/wire"
)

// Format is the version of the trailer layout.
const Format = 1

// Scheme names the plugin signature this build reads, reported to the back office with the
// cluster state (repmgrPluginSignature): an instance reporting it is delivered the
// embedded-signature sets; one that does not keeps the sets of its own build (T34).
const Scheme = "embedded-v1"

// Magic ends every signed plugin binary.
const Magic = "S18PLSIG"

// domain separates a plugin signature from any other message the same key signs (the licence).
const domain = "replication-manager-plugin-signature\x00"

// maxMetaLen bounds the meta JSON read from a binary.
const maxMetaLen = 4096

// footerLen: signature + meta length + format + magic.
const footerLen = ed25519.SignatureSize + 4 + 4 + len(Magic)

// The plugin families, each with its binary name prefix and its wire version.
const (
	FamilyLog         = "log"
	FamilyReplication = "replication"
	FamilyArchive     = "archive"
	FamilySnapshot    = "snapshot"
	// FamilyOrchestrator: a delivered orchestrator executable (orchestrator-proxmox,
	// orchestrator-openstack), run through the script contract (ORCHESTRATOR_INTERFACE.md 14.3)
	FamilyOrchestrator = "orchestrator"
	// FamilyAssistant: the plugin of Vigie, the assistant of the GUI (assistantplugin-rag), a
	// long-running process fed by the frames of plugins/assistant/wire (ASSISTANT_PLUGIN.md)
	FamilyAssistant = "assistant"
)

// SnapshotBinaryPrefix names an external snapshot plugin (config.ConstSnapshotPluginBinaryPrefix).
const SnapshotBinaryPrefix = "snapshotplugin-"

// SnapshotWireVersion is the version of the snapshot plugin contract (the arguments and the
// --manifest JSON of share/scripts/volume_snapshot.sh). Bump it when that contract breaks.
const SnapshotWireVersion = 1

// OrchestratorBinaryPrefix names a delivered orchestrator executable: orchestrator-<type>.
const OrchestratorBinaryPrefix = "orchestrator-"

// OrchestratorWireVersion is the version of the orchestrator script contract (the arguments,
// the REPLICATION_MANAGER_* environment and the host actions' answers of
// ORCHESTRATOR_INTERFACE.md sections 4.2 and 14.3). Bump it when that contract breaks.
//   - 1: the host actions of a database server's VM.
//   - 2: the host actions of a proxy's VM too: provision-host, unprovision-host and host-status
//     with kind proxy (prov-proxy-host-template, ProxySQL and HAProxy proxies), and
//     REPLICATION_MANAGER_HOST_PORTS, the service's TCP ports. An executable of wire 1 does not
//     know a proxy: it is refused, never asked anything (deliveredOrchestratorExecutable).
//
// Bumping it raises PluginSetWireVersion too.
const OrchestratorWireVersion = 2

// PluginSetWireVersion is the wire of the published plugin set as a whole: the store keeps one set
// per set wire (plugins/<platform>/<line>/embedded/[nightly/]wire-v<N>/, the Makefile's
// PLUGIN_SET_WIRE reads this number), and the back office delivers each instance the set of its own
// set wire (T34). One rule: it goes up by one whenever the wire of ANY family goes up (log,
// replication, archive, snapshot, orchestrator, assistant), never a second set name beside it, so
// the releases of the older set wire keep their set and their release symlinks. The bump goes with
// the signer's release-lines.json (the line's embeddedWires entry: the set wire, the first nightly
// build that publishes it, its nightly dir) in the same change; TestPluginSetWireFollowsFamilyWires
// fails when a family wire moves without it.
//   - 4: log wire 4, replication 3, archive 1, snapshot 1, orchestrator 1, assistant 1.
//   - 5: orchestrator wire 2.
const PluginSetWireVersion = 5

// AssistantBinaryPrefix names an assistant plugin: assistantplugin-<name> (assistantplugin-rag,
// and assistantplugin-rag-avx, its build for x86 processors without AVX2). Not "plugin-": the log
// plugin loader takes every plugin-* it finds.
const AssistantBinaryPrefix = "assistantplugin-"

// AssistantWireVersion is the version of the assistant plugin contract: the init, ready, ask,
// progress, answer and cancel frames and the --manifest JSON of plugins/assistant/wire. Any
// change to one of those messages bumps it: replication-manager then refuses a plugin built for
// another version, and the plugin refuses an init of another version.
const AssistantWireVersion = 1

// replNamedPrefix: a replication plugin named after its link, repl-<source>-<target>-cdc.
const replNamedPrefix = "repl-"

// Meta is what the signature says about the plugin. Version is the build version of the
// plugin (the release, or the nightly's git describe), inside the signed data: repman refuses a
// plugin older than the minimum it ships for its family (MinBuildVersion). A plugin signed before
// the version was carried has none: it passes while the family's minimum is empty.
type Meta struct {
	Name    string `json:"name"`
	Family  string `json:"family"`
	Wire    int    `json:"wire"`
	Version string `json:"version,omitempty"`
}

// MinBuildVersion is the oldest plugin build this replication-manager runs, per family (T34).
// Empty accepts every build of the family's wire. Raised only when a fix in a plugin must not be
// undone by an older build still delivered somewhere.
var MinBuildVersion = map[string]string{
	FamilyLog:          "",
	FamilyReplication:  "",
	FamilyArchive:      "",
	FamilySnapshot:     "",
	FamilyOrchestrator: "",
	FamilyAssistant:    "",
}

// parseBuildVersion reads a build version: "v4.0.3", "4.0.3", "v4.0.2-25-g49b95d29e" (25 commits
// after 4.0.2). ok is false when it names no release.
func parseBuildVersion(v string) (nums [3]int, commits int, ok bool) {
	v = strings.TrimPrefix(strings.TrimSpace(v), "v")
	if v == "" {
		return nums, 0, false
	}
	base, rest, _ := strings.Cut(v, "-")
	parts := strings.Split(base, ".")
	if len(parts) == 0 || len(parts) > 3 {
		return nums, 0, false
	}
	for i, p := range parts {
		n := 0
		if p == "" {
			return nums, 0, false
		}
		for _, c := range p {
			if c < '0' || c > '9' {
				return nums, 0, false
			}
			n = n*10 + int(c-'0')
		}
		nums[i] = n
	}
	if rest != "" {
		if c, _, _ := strings.Cut(rest, "-"); c != "" {
			n := 0
			digits := c != ""
			for _, d := range c {
				if d < '0' || d > '9' {
					digits = false
					break
				}
				n = n*10 + int(d-'0')
			}
			if digits {
				commits = n
			}
		}
	}
	return nums, commits, true
}

// CompareBuildVersions orders two build versions: -1, 0 or 1. A version that names no release
// (empty, unreadable) is older than any that does.
func CompareBuildVersions(a, b string) int {
	an, ac, aok := parseBuildVersion(a)
	bn, bc, bok := parseBuildVersion(b)
	switch {
	case !aok && !bok:
		return 0
	case !aok:
		return -1
	case !bok:
		return 1
	}
	for i := 0; i < 3; i++ {
		if an[i] != bn[i] {
			if an[i] < bn[i] {
				return -1
			}
			return 1
		}
	}
	switch {
	case ac < bc:
		return -1
	case ac > bc:
		return 1
	}
	return 0
}

// The reasons a plugin is refused; VerifyFile wraps them with the details.
var (
	ErrUnsigned      = errors.New("unsigned: the binary carries no signature")
	ErrBadSignature  = errors.New("bad signature: the binary was not built by Signal18 or was modified")
	ErrWrongName     = errors.New("wrong name: the signature belongs to another plugin")
	ErrWrongWire     = errors.New("wrong wire version")
	ErrUnknownFamily = errors.New("unknown plugin family")
	ErrMalformed     = errors.New("malformed signature trailer")
	ErrTooOld        = errors.New("build too old")
)

// FamilyOf is the family of a plugin binary by its name and the wire version this
// replication-manager speaks for that family.
func FamilyOf(name string) (family string, wire int, err error) {
	switch {
	case strings.HasPrefix(name, archivewire.BinaryPrefix):
		return FamilyArchive, archivewire.WireVersion, nil
	case strings.HasPrefix(name, SnapshotBinaryPrefix):
		return FamilySnapshot, SnapshotWireVersion, nil
	case strings.HasPrefix(name, replwire.BinaryPrefix), strings.HasPrefix(name, replNamedPrefix):
		return FamilyReplication, replwire.WireVersion, nil
	case strings.HasPrefix(name, "plugin-"):
		return FamilyLog, logwire.WireVersion, nil
	case strings.HasPrefix(name, OrchestratorBinaryPrefix):
		return FamilyOrchestrator, OrchestratorWireVersion, nil
	case strings.HasPrefix(name, AssistantBinaryPrefix):
		return FamilyAssistant, AssistantWireVersion, nil
	}
	return "", 0, fmt.Errorf("%w: %s", ErrUnknownFamily, name)
}

// message is what the key signs: the domain, the format, the meta and the binary's SHA-512.
func message(metaJSON, binDigest []byte) []byte {
	msg := make([]byte, 0, len(domain)+4+len(metaJSON)+len(binDigest))
	msg = append(msg, domain...)
	msg = binary.BigEndian.AppendUint32(msg, Format)
	msg = append(msg, metaJSON...)
	return append(msg, binDigest...)
}

func digestOf(r io.Reader) ([]byte, error) {
	h := sha512.New()
	if _, err := io.Copy(h, r); err != nil {
		return nil, err
	}
	return h.Sum(nil), nil
}

// trailer is a signature trailer read from a binary of size n: binLen is the size of the
// binary before it.
type trailer struct {
	binLen   int64
	meta     Meta
	metaJSON []byte
	sig      []byte
}

// readTrailer reads the trailer at the end of r (n bytes). found is false when there is none;
// err is set when a trailer is there but cannot be read.
func readTrailer(r io.ReaderAt, n int64) (t trailer, found bool, err error) {
	if n < int64(footerLen) {
		return t, false, nil
	}
	foot := make([]byte, footerLen)
	if _, err := r.ReadAt(foot, n-int64(footerLen)); err != nil {
		return t, false, err
	}
	if string(foot[footerLen-len(Magic):]) != Magic {
		return t, false, nil
	}
	end := footerLen - len(Magic)
	format := binary.BigEndian.Uint32(foot[end-4 : end])
	metaLen := int64(binary.BigEndian.Uint32(foot[end-8 : end-4]))
	if format != Format {
		return t, true, fmt.Errorf("%w: format %d, this replication-manager reads %d", ErrMalformed, format, Format)
	}
	if metaLen <= 0 || metaLen > maxMetaLen || n-int64(footerLen)-metaLen < 0 {
		return t, true, fmt.Errorf("%w: meta length %d", ErrMalformed, metaLen)
	}
	t.sig = append([]byte(nil), foot[:ed25519.SignatureSize]...)
	t.binLen = n - int64(footerLen) - metaLen
	t.metaJSON = make([]byte, metaLen)
	if _, err := r.ReadAt(t.metaJSON, t.binLen); err != nil {
		return t, true, err
	}
	if err := json.Unmarshal(t.metaJSON, &t.meta); err != nil {
		return t, true, fmt.Errorf("%w: %v", ErrMalformed, err)
	}
	return t, true, nil
}

// Split separates a binary from its signature trailer. found is false when the binary has
// none; err is set when a trailer is there but cannot be read.
func Split(data []byte) (bin []byte, meta Meta, found bool, err error) {
	t, found, err := readTrailer(bytes.NewReader(data), int64(len(data)))
	if !found || err != nil {
		return data, meta, found, err
	}
	return data[:t.binLen], t.meta, true, nil
}

// Sign returns the binary with its signature appended, for the plugin of that name built as
// version (the build's version, in the signed data). A binary already signed is signed again from
// its unsigned bytes (the same key gives the same bytes: Ed25519 is deterministic, so a
// reproducible build stays reproducible once signed).
func Sign(priv ed25519.PrivateKey, data []byte, name, version string) ([]byte, error) {
	bin, _, _, err := Split(data)
	if err != nil {
		return nil, err
	}
	family, wire, err := FamilyOf(name)
	if err != nil {
		return nil, err
	}
	metaJSON, err := json.Marshal(Meta{Name: name, Family: family, Wire: wire, Version: strings.TrimSpace(version)})
	if err != nil {
		return nil, err
	}
	d := sha512.Sum512(bin)
	sig := ed25519.Sign(priv, message(metaJSON, d[:]))
	out := make([]byte, 0, len(bin)+len(metaJSON)+footerLen)
	out = append(out, bin...)
	out = append(out, metaJSON...)
	out = append(out, sig...)
	out = binary.BigEndian.AppendUint32(out, uint32(len(metaJSON)))
	out = binary.BigEndian.AppendUint32(out, Format)
	return append(out, Magic...), nil
}

// verify checks a trailer against the binary's digest, for the plugin named name: the
// signature with the public key, then the name and the wire version this replication-manager
// speaks for the plugin's family.
func verify(pub ed25519.PublicKey, t trailer, binDigest []byte, name string) (Meta, error) {
	if !ed25519.Verify(pub, message(t.metaJSON, binDigest), t.sig) {
		return t.meta, ErrBadSignature
	}
	if t.meta.Name != name {
		return t.meta, fmt.Errorf("%w: signed for %s, installed as %s", ErrWrongName, t.meta.Name, name)
	}
	family, wire, err := FamilyOf(name)
	if err != nil {
		return t.meta, err
	}
	if t.meta.Family != family || t.meta.Wire != wire {
		return t.meta, fmt.Errorf("%w: plugin built for %s wire %d, this replication-manager speaks %s wire %d", ErrWrongWire, t.meta.Family, t.meta.Wire, family, wire)
	}
	if min := MinBuildVersion[family]; min != "" && CompareBuildVersions(t.meta.Version, min) < 0 {
		v := t.meta.Version
		if v == "" {
			v = "unversioned"
		}
		return t.meta, fmt.Errorf("%w: plugin build %s, this replication-manager runs %s plugins from build %s on", ErrTooOld, v, family, min)
	}
	return t.meta, nil
}

// Verify checks the signature a binary in memory carries, for the plugin named name. Returns
// ErrUnsigned (wrapped) when there is no signature.
func Verify(pub ed25519.PublicKey, data []byte, name string) (Meta, error) {
	t, found, err := readTrailer(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return t.meta, err
	}
	if !found {
		return t.meta, ErrUnsigned
	}
	d := sha512.Sum512(data[:t.binLen])
	return verify(pub, t, d[:], name)
}

// ReadMeta is what the signature trailer of the binary at path says (its name, family, wire and
// build version), NOT verified (VerifyFile verifies it): found is false for a binary without a
// trailer. It lets a caller refuse a plugin of another wire where no public key is configured to
// verify it (a source build), never accept one.
func ReadMeta(path string) (meta Meta, found bool, err error) {
	f, err := os.Open(path) // #nosec G304 — a plugin path from the plugin directories
	if err != nil {
		return Meta{}, false, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return Meta{}, false, err
	}
	t, found, err := readTrailer(f, info.Size())
	return t.meta, found, err
}

// HasSignature says whether a binary carries a signature trailer (verified or not).
func HasSignature(data []byte) bool {
	_, _, found, _ := Split(data)
	return found
}

// ReadPublicKey reads a raw 32-byte Ed25519 public key file.
func ReadPublicKey(path string) (ed25519.PublicKey, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("cannot read public key %s: %w", path, err)
	}
	if len(b) != ed25519.PublicKeySize {
		return nil, fmt.Errorf("invalid public key length %d (expected %d)", len(b), ed25519.PublicKeySize)
	}
	return ed25519.PublicKey(b), nil
}

// VerifyFile is the check of every plugin family before it is copied or run: the signature the
// binary carries, verified with the public key at pubKeyPath, for the name the binary has on
// disk. The file is streamed through the digest: only its trailer is held in memory.
// Transition for binaries built before the embedded signature: a binary with no signature in
// it is accepted when legacySigDir holds a detached <name>.sig that verifies the whole binary
// (the .sig a release shipped in ShareDir/plugins); nothing else.
func VerifyFile(binPath, pubKeyPath, legacySigDir string) error {
	pub, err := ReadPublicKey(pubKeyPath)
	if err != nil {
		return err
	}
	f, err := os.Open(binPath) // #nosec G304 — a plugin path from the plugin directories
	if err != nil {
		return fmt.Errorf("cannot read plugin binary %s: %w", binPath, err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return fmt.Errorf("cannot read plugin binary %s: %w", binPath, err)
	}
	name := filepath.Base(binPath)
	t, found, err := readTrailer(f, info.Size())
	if err != nil {
		return err
	}
	if found {
		d, err := digestOf(io.NewSectionReader(f, 0, t.binLen))
		if err != nil {
			return fmt.Errorf("cannot read plugin binary %s: %w", binPath, err)
		}
		_, err = verify(pub, t, d, name)
		return err
	}
	return verifyLegacy(pub, binPath, name, legacySigDir)
}

// licenceSigDirs are the other directories a detached .sig is read from: the datadir's, where
// license-pull keeps the .sig of a licence package (an air-gapped seat built before the embedded
// signature). The package's own plugin directory is replaced at each upgrade; these are not.
var licenceSigDirs struct {
	sync.RWMutex
	dirs []string
}

// SetLicenceSigDirs sets the datadir directories a detached .sig is also read from.
func SetLicenceSigDirs(dirs ...string) {
	licenceSigDirs.Lock()
	licenceSigDirs.dirs = append([]string(nil), dirs...)
	licenceSigDirs.Unlock()
}

// verifyLegacy is the transition: a detached .sig over the whole binary (pure Ed25519 needs the
// whole message: the binary is read, as before this package), the one the release shipped
// (legacySigDir) or the one a licence package brought (SetLicenceSigDirs).
func verifyLegacy(pub ed25519.PublicKey, binPath, name, legacySigDir string) error {
	licenceSigDirs.RLock()
	dirs := append([]string{legacySigDir}, licenceSigDirs.dirs...)
	licenceSigDirs.RUnlock()
	var sigs [][]byte
	for _, d := range dirs {
		if d == "" {
			continue
		}
		if sig, err := os.ReadFile(filepath.Join(d, name+".sig")); err == nil {
			sigs = append(sigs, sig)
		}
	}
	if len(sigs) == 0 {
		return ErrUnsigned
	}
	// a detached .sig carries no build version: refused once the family has a minimum
	if family, _, err := FamilyOf(name); err == nil && MinBuildVersion[family] != "" {
		return fmt.Errorf("%w: a plugin with a detached .sig carries no build version, this replication-manager runs %s plugins from build %s on", ErrTooOld, family, MinBuildVersion[family])
	}
	data, err := os.ReadFile(binPath) // #nosec G304
	if err != nil {
		return fmt.Errorf("cannot read plugin binary %s: %w", binPath, err)
	}
	for _, sig := range sigs {
		if ed25519.Verify(pub, data, sig) {
			return nil
		}
	}
	return fmt.Errorf("%w (no detached %s.sig, of this release or of a licence package, matches it either)", ErrUnsigned, name)
}

// ReadPrivateKey reads a raw 64-byte Ed25519 private key file (the build machine's only).
func ReadPrivateKey(path string) (ed25519.PrivateKey, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("cannot read private key %s: %w", path, err)
	}
	if len(b) != ed25519.PrivateKeySize {
		return nil, fmt.Errorf("invalid private key length %d (expected %d)", len(b), ed25519.PrivateKeySize)
	}
	return ed25519.PrivateKey(b), nil
}

// SignFile signs the plugin binary at path in place, for the name it has on disk and the build
// version: written to a temporary file of the same directory, then renamed over it, with its mode
// kept.
func SignFile(priv ed25519.PrivateKey, path, version string) (Meta, error) {
	info, err := os.Stat(path)
	if err != nil {
		return Meta{}, err
	}
	data, err := os.ReadFile(path) // #nosec G304 — a build output named on the command line
	if err != nil {
		return Meta{}, err
	}
	name := filepath.Base(path)
	signed, err := Sign(priv, data, name, version)
	if err != nil {
		return Meta{}, err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+name+".sign-*")
	if err != nil {
		return Meta{}, err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(signed); err != nil {
		tmp.Close()
		return Meta{}, err
	}
	if err := tmp.Close(); err != nil {
		return Meta{}, err
	}
	if err := os.Chmod(tmp.Name(), info.Mode().Perm()); err != nil {
		return Meta{}, err
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return Meta{}, err
	}
	_, meta, _, _ := Split(signed)
	return meta, nil
}
