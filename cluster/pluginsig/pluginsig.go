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
// The signed message is the domain prefix, the format, the meta JSON and the binary, so the
// signature covers the plugin's name, family and wire: it cannot be moved to another plugin.
// Executables ignore bytes after their image (ELF and Mach-O load what their headers map), so
// the signed binary runs unchanged.
//
// The licence file (license.json + license.sig) is not a plugin and keeps its detached
// signature: this package is for plugin binaries only.
//
// Standard library and the wire packages only: the signing tool imports it.
package pluginsig

import (
	"crypto/ed25519"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	archivewire "github.com/signal18/replication-manager/cluster/archiveplugin/wire"
	logwire "github.com/signal18/replication-manager/cluster/logplugin/plugins/wire"
	replwire "github.com/signal18/replication-manager/cluster/replplugin/wire"
)

// Format is the version of the trailer layout.
const Format = 1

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
)

// SnapshotBinaryPrefix names an external snapshot plugin (config.ConstSnapshotPluginBinaryPrefix).
const SnapshotBinaryPrefix = "snapshotplugin-"

// SnapshotWireVersion is the version of the snapshot plugin contract (the arguments and the
// --manifest JSON of share/scripts/volume_snapshot.sh). Bump it when that contract breaks.
const SnapshotWireVersion = 1

// replNamedPrefix: a replication plugin named after its link, repl-<source>-<target>-cdc.
const replNamedPrefix = "repl-"

// Meta is what the signature says about the plugin.
type Meta struct {
	Name   string `json:"name"`
	Family string `json:"family"`
	Wire   int    `json:"wire"`
}

// The reasons a plugin is refused; VerifyFile wraps them with the details.
var (
	ErrUnsigned      = errors.New("unsigned: the binary carries no signature")
	ErrBadSignature  = errors.New("bad signature: the binary was not built by Signal18 or was modified")
	ErrWrongName     = errors.New("wrong name: the signature belongs to another plugin")
	ErrWrongWire     = errors.New("wrong wire version")
	ErrUnknownFamily = errors.New("unknown plugin family")
	ErrMalformed     = errors.New("malformed signature trailer")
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
	}
	return "", 0, fmt.Errorf("%w: %s", ErrUnknownFamily, name)
}

func message(metaJSON, bin []byte) []byte {
	msg := make([]byte, 0, len(domain)+4+len(metaJSON)+len(bin))
	msg = append(msg, domain...)
	msg = binary.BigEndian.AppendUint32(msg, Format)
	msg = append(msg, metaJSON...)
	return append(msg, bin...)
}

// Split separates a binary from its signature trailer. found is false when the binary has
// none; err is set when a trailer is there but cannot be read.
func Split(data []byte) (bin []byte, meta Meta, metaJSON, sig []byte, found bool, err error) {
	if len(data) < footerLen || string(data[len(data)-len(Magic):]) != Magic {
		return data, meta, nil, nil, false, nil
	}
	end := len(data) - len(Magic)
	format := binary.BigEndian.Uint32(data[end-4 : end])
	metaLen := int(binary.BigEndian.Uint32(data[end-8 : end-4]))
	if format != Format {
		return data, meta, nil, nil, true, fmt.Errorf("%w: format %d, this replication-manager reads %d", ErrMalformed, format, Format)
	}
	sigEnd := end - 8
	sigStart := sigEnd - ed25519.SignatureSize
	if metaLen <= 0 || metaLen > maxMetaLen || sigStart-metaLen < 0 {
		return data, meta, nil, nil, true, fmt.Errorf("%w: meta length %d", ErrMalformed, metaLen)
	}
	metaStart := sigStart - metaLen
	metaJSON = data[metaStart:sigStart]
	if err := json.Unmarshal(metaJSON, &meta); err != nil {
		return data, meta, nil, nil, true, fmt.Errorf("%w: %v", ErrMalformed, err)
	}
	return data[:metaStart], meta, metaJSON, data[sigStart:sigEnd], true, nil
}

// Sign returns the binary with its signature appended, for the plugin of that name. A binary
// already signed is signed again from its unsigned bytes (the same key gives the same bytes:
// Ed25519 is deterministic, so a reproducible build stays reproducible once signed).
func Sign(priv ed25519.PrivateKey, data []byte, name string) ([]byte, error) {
	bin, _, _, _, _, err := Split(data)
	if err != nil {
		return nil, err
	}
	family, wire, err := FamilyOf(name)
	if err != nil {
		return nil, err
	}
	metaJSON, err := json.Marshal(Meta{Name: name, Family: family, Wire: wire})
	if err != nil {
		return nil, err
	}
	sig := ed25519.Sign(priv, message(metaJSON, bin))
	out := make([]byte, 0, len(bin)+len(metaJSON)+footerLen)
	out = append(out, bin...)
	out = append(out, metaJSON...)
	out = append(out, sig...)
	out = binary.BigEndian.AppendUint32(out, uint32(len(metaJSON)))
	out = binary.BigEndian.AppendUint32(out, Format)
	return append(out, Magic...), nil
}

// Verify checks the signature a binary carries, for the plugin named name: the signature with
// the public key, then the name and the wire version this replication-manager speaks for the
// plugin's family. Returns ErrUnsigned (wrapped) when there is no signature.
func Verify(pub ed25519.PublicKey, data []byte, name string) (Meta, error) {
	bin, meta, metaJSON, sig, found, err := Split(data)
	if err != nil {
		return meta, err
	}
	if !found {
		return meta, ErrUnsigned
	}
	if !ed25519.Verify(pub, message(metaJSON, bin), sig) {
		return meta, ErrBadSignature
	}
	if meta.Name != name {
		return meta, fmt.Errorf("%w: signed for %s, installed as %s", ErrWrongName, meta.Name, name)
	}
	family, wire, err := FamilyOf(name)
	if err != nil {
		return meta, err
	}
	if meta.Family != family || meta.Wire != wire {
		return meta, fmt.Errorf("%w: plugin built for %s wire %d, this replication-manager speaks %s wire %d", ErrWrongWire, meta.Family, meta.Wire, family, wire)
	}
	return meta, nil
}

// HasSignature says whether a binary carries a signature trailer (verified or not).
func HasSignature(data []byte) bool {
	_, _, _, _, found, _ := Split(data)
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
// disk. Transition for binaries built before the embedded signature: a binary with no
// signature in it is accepted when legacySigDir holds a detached <name>.sig that verifies the
// whole binary (the .sig a release shipped in ShareDir/plugins); nothing else.
func VerifyFile(binPath, pubKeyPath, legacySigDir string) error {
	pub, err := ReadPublicKey(pubKeyPath)
	if err != nil {
		return err
	}
	data, err := os.ReadFile(binPath)
	if err != nil {
		return fmt.Errorf("cannot read plugin binary %s: %w", binPath, err)
	}
	name := filepath.Base(binPath)
	_, verr := Verify(pub, data, name)
	if !errors.Is(verr, ErrUnsigned) || legacySigDir == "" {
		return verr
	}
	sig, err := os.ReadFile(filepath.Join(legacySigDir, name+".sig"))
	if err != nil {
		return verr
	}
	if !ed25519.Verify(pub, data, sig) {
		return fmt.Errorf("%w (the detached %s.sig of this release does not match it either)", ErrUnsigned, name)
	}
	return nil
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

// SignFile signs the plugin binary at path in place, for the name it has on disk: written to a
// temporary file of the same directory, then renamed over it, with its mode kept.
func SignFile(priv ed25519.PrivateKey, path string) (Meta, error) {
	info, err := os.Stat(path)
	if err != nil {
		return Meta{}, err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return Meta{}, err
	}
	name := filepath.Base(path)
	signed, err := Sign(priv, data, name)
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
	_, meta, _, _, _, _ := Split(signed)
	return meta, nil
}
