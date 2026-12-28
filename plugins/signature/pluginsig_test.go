// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package pluginsig

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha512"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	logwire "github.com/signal18/replication-manager/plugins/logs/wire"
	replwire "github.com/signal18/replication-manager/plugins/replication/wire"
	"github.com/signal18/replication-manager/config"
)

// a test key, never the official one
func testKey(t *testing.T) (ed25519.PublicKey, ed25519.PrivateKey) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	return pub, priv
}

func TestSignVerify(t *testing.T) {
	pub, priv := testKey(t)
	bin := []byte("\x7fELF fake plugin")
	signed, err := Sign(priv, bin, "plugin-demo", "")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.HasPrefix(signed, bin) {
		t.Fatal("the signed binary must start with the unsigned one")
	}
	meta, err := Verify(pub, signed, "plugin-demo")
	if err != nil {
		t.Fatal(err)
	}
	if meta.Family != FamilyLog || meta.Wire != logwire.WireVersion {
		t.Fatalf("meta %+v", meta)
	}
	// signing again gives the same bytes (reproducible builds stay reproducible)
	again, err := Sign(priv, signed, "plugin-demo", "")
	if err != nil || !bytes.Equal(again, signed) {
		t.Fatalf("re-sign differs: %v", err)
	}
}

func TestTamperedByteRefused(t *testing.T) {
	pub, priv := testKey(t)
	signed, _ := Sign(priv, []byte("plugin body 0123456789"), "plugin-demo", "")
	for _, i := range []int{0, 5, len("plugin body 0123456789") - 1} {
		bad := append([]byte(nil), signed...)
		bad[i] ^= 0x01
		if _, err := Verify(pub, bad, "plugin-demo"); !errors.Is(err, ErrBadSignature) {
			t.Fatalf("byte %d tampered: got %v", i, err)
		}
	}
}

func TestOtherKeyRefused(t *testing.T) {
	_, priv := testKey(t)
	other, _ := testKey(t)
	signed, _ := Sign(priv, []byte("body"), "plugin-demo", "")
	if _, err := Verify(other, signed, "plugin-demo"); !errors.Is(err, ErrBadSignature) {
		t.Fatalf("got %v", err)
	}
}

func TestSignatureMovedToAnotherPluginRefused(t *testing.T) {
	pub, priv := testKey(t)
	a, _ := Sign(priv, []byte("plugin A body"), "plugin-a", "")
	b, _ := Sign(priv, []byte("plugin B body"), "plugin-b", "")
	// a renamed: the signature names plugin-a
	if _, err := Verify(pub, a, "plugin-b"); !errors.Is(err, ErrWrongName) {
		t.Fatalf("renamed: got %v", err)
	}
	// a's trailer on b's body
	binA, _, _, _ := Split(a)
	binB, _, _, _ := Split(b)
	moved := append(append([]byte(nil), binB...), a[len(binA):]...)
	if _, err := Verify(pub, moved, "plugin-a"); !errors.Is(err, ErrBadSignature) {
		t.Fatalf("moved trailer: got %v", err)
	}
	// a's trailer with its meta rewritten to name plugin-b
	ta, _, _ := readTrailer(bytes.NewReader(a), int64(len(a)))
	metaA, sigA := ta.metaJSON, ta.sig
	meta := strings.Replace(string(metaA), "plugin-a", "plugin-b", 1)
	forged := append(append([]byte(nil), binA...), meta...)
	forged = append(forged, sigA...)
	forged = binary.BigEndian.AppendUint32(forged, uint32(len(meta)))
	forged = binary.BigEndian.AppendUint32(forged, Format)
	forged = append(forged, Magic...)
	if _, err := Verify(pub, forged, "plugin-b"); !errors.Is(err, ErrBadSignature) {
		t.Fatalf("rewritten meta: got %v", err)
	}
}

// a plugin signed by a build of another wire, with the official key: refused for its wire
func TestWrongWireRefused(t *testing.T) {
	pub, priv := testKey(t)
	bin := []byte("repl plugin body")
	metaJSON, _ := json.Marshal(Meta{Name: "replplugin-demo", Family: FamilyReplication, Wire: replwire.WireVersion + 1})
	d := sha512.Sum512(bin)
	sig := ed25519.Sign(priv, message(metaJSON, d[:]))
	data := append(append([]byte(nil), bin...), metaJSON...)
	data = append(data, sig...)
	data = binary.BigEndian.AppendUint32(data, uint32(len(metaJSON)))
	data = binary.BigEndian.AppendUint32(data, Format)
	data = append(data, Magic...)
	if _, err := Verify(pub, data, "replplugin-demo"); !errors.Is(err, ErrWrongWire) {
		t.Fatalf("got %v", err)
	}
}

// signedAs is bin with a trailer signed by priv for meta as given (any wire: what a build of
// another wire produced).
func signedAs(priv ed25519.PrivateKey, bin []byte, meta Meta) []byte {
	metaJSON, _ := json.Marshal(meta)
	d := sha512.Sum512(bin)
	data := append(append([]byte(nil), bin...), metaJSON...)
	data = append(data, ed25519.Sign(priv, message(metaJSON, d[:]))...)
	data = binary.BigEndian.AppendUint32(data, uint32(len(metaJSON)))
	data = binary.BigEndian.AppendUint32(data, Format)
	return append(data, Magic...)
}

// The orchestrator contract is wire 2 (the proxies' VMs): an executable signed by a wire-1 build,
// with the official key, is refused; one this build signs is wire 2 and accepted; ReadMeta reads
// the trailer of both without verifying it, and finds none in an unsigned binary.
func TestOrchestratorWire2(t *testing.T) {
	if _, w, _ := FamilyOf("orchestrator-proxmox"); w != 2 || OrchestratorWireVersion != 2 {
		t.Fatalf("orchestrator wire %d", w)
	}
	pub, priv := testKey(t)
	bin := []byte("#!/bin/sh\nexit 3\n")
	old := signedAs(priv, bin, Meta{Name: "orchestrator-proxmox", Family: FamilyOrchestrator, Wire: 1, Version: "v4.0.5"})
	if _, err := Verify(pub, old, "orchestrator-proxmox"); !errors.Is(err, ErrWrongWire) || !strings.Contains(err.Error(), "orchestrator wire 1") {
		t.Fatalf("a wire-1 executable: %v", err)
	}
	cur, err := Sign(priv, bin, "orchestrator-proxmox", "v4.0.6")
	if err != nil {
		t.Fatal(err)
	}
	if m, err := Verify(pub, cur, "orchestrator-proxmox"); err != nil || m.Wire != 2 {
		t.Fatalf("this build's: %+v %v", m, err)
	}
	dir := t.TempDir()
	for name, data := range map[string][]byte{"old": old, "cur": cur, "unsigned": bin} {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, data, 0o755); err != nil {
			t.Fatal(err)
		}
		m, found, err := ReadMeta(p)
		want := map[string]int{"old": 1, "cur": 2}[name]
		if err != nil || found != (name != "unsigned") || m.Wire != want {
			t.Errorf("ReadMeta %s: %+v %v %v", name, m, found, err)
		}
	}
}

func TestUnsignedAndMalformed(t *testing.T) {
	pub, priv := testKey(t)
	if _, err := Verify(pub, []byte("no trailer"), "plugin-demo"); !errors.Is(err, ErrUnsigned) {
		t.Fatalf("got %v", err)
	}
	signed, _ := Sign(priv, []byte("body"), "plugin-demo", "")
	// truncated meta length
	bad := append([]byte(nil), signed...)
	end := len(bad) - len(Magic)
	binary.BigEndian.PutUint32(bad[end-8:end-4], 1<<20)
	if _, err := Verify(pub, bad, "plugin-demo"); !errors.Is(err, ErrMalformed) {
		t.Fatalf("got %v", err)
	}
	// a wrong format number, a meta length of 0, a truncated trailer
	bad = append([]byte(nil), signed...)
	binary.BigEndian.PutUint32(bad[end-4:end], Format+1)
	if _, err := Verify(pub, bad, "plugin-demo"); !errors.Is(err, ErrMalformed) {
		t.Fatalf("format: got %v", err)
	}
	bad = append([]byte(nil), signed...)
	binary.BigEndian.PutUint32(bad[end-8:end-4], 0)
	if _, err := Verify(pub, bad, "plugin-demo"); !errors.Is(err, ErrMalformed) {
		t.Fatalf("meta length 0: got %v", err)
	}
	if _, err := Verify(pub, signed[:len(signed)-1], "plugin-demo"); !errors.Is(err, ErrUnsigned) {
		t.Fatalf("truncated (magic cut): got %v", err)
	}
	if _, err := Verify(pub, []byte(Magic), "plugin-demo"); !errors.Is(err, ErrUnsigned) {
		t.Fatalf("magic only: got %v", err)
	}
	if _, err := Sign(priv, []byte("body"), "notaplugin", ""); !errors.Is(err, ErrUnknownFamily) {
		t.Fatalf("got %v", err)
	}
}

func TestFamilies(t *testing.T) {
	if SnapshotBinaryPrefix != config.ConstSnapshotPluginBinaryPrefix {
		t.Fatal("snapshot prefix differs from config's")
	}
	for name, want := range map[string]string{
		"plugin-slow-query":       FamilyLog,
		"replplugin-columnstore":  FamilyReplication,
		"replplugin-plugin-x":     FamilyReplication,
		"archiveplugin-plugin-x":  FamilyArchive,
		"repl-mariadb-valkey-cdc": FamilyReplication,
		"archiveplugin-plakar":    FamilyArchive,
		"snapshotplugin-array":    FamilySnapshot,
		"plugin-licence":          FamilyLog,
		"orchestrator-proxmox":    FamilyOrchestrator,
		"orchestrator-openstack":  FamilyOrchestrator,
		"assistantplugin-rag":     FamilyAssistant,
		"assistantplugin-rag-avx": FamilyAssistant,
	} {
		if f, _, err := FamilyOf(name); err != nil || f != want {
			t.Errorf("%s: %s %v", name, f, err)
		}
	}
}

// TestAssistantWireRefused: an assistant plugin signed for another wire is refused, and the
// refusal names both versions (the state the operator reads, WARN0206).
func TestAssistantWireRefused(t *testing.T) {
	pub, priv := testKey(t)
	bin := []byte("assistant plugin")
	metaJSON, _ := json.Marshal(Meta{Name: "assistantplugin-rag", Family: FamilyAssistant, Wire: AssistantWireVersion + 1})
	d := sha512.Sum512(bin)
	sig := ed25519.Sign(priv, message(metaJSON, d[:]))
	signed := append(append(append([]byte{}, bin...), metaJSON...), sig...)
	signed = binary.BigEndian.AppendUint32(signed, uint32(len(metaJSON)))
	signed = binary.BigEndian.AppendUint32(signed, Format)
	signed = append(signed, Magic...)
	_, err := Verify(pub, signed, "assistantplugin-rag")
	if !errors.Is(err, ErrWrongWire) {
		t.Fatalf("want ErrWrongWire, got %v", err)
	}
	want := fmt.Sprintf("plugin built for assistant wire %d, this replication-manager speaks assistant wire %d", AssistantWireVersion+1, AssistantWireVersion)
	if !strings.Contains(err.Error(), want) {
		t.Fatalf("the refusal must name both versions: %v", err)
	}
	// the same binary signed for this wire passes
	ok, err := Sign(priv, bin, "assistantplugin-rag", "v4.0.4")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Verify(pub, ok, "assistantplugin-rag"); err != nil {
		t.Fatalf("this wire: %v", err)
	}
}

func TestVerifyFileLegacyFallback(t *testing.T) {
	pub, priv := testKey(t)
	dir := t.TempDir()
	pubPath := filepath.Join(dir, "plugin-signing.pub")
	os.WriteFile(pubPath, pub, 0o644)
	sigDir := filepath.Join(dir, "share")
	os.MkdirAll(sigDir, 0o755)

	// an old binary, unsigned, with the detached .sig of its release: accepted
	old := []byte("old plugin")
	oldPath := filepath.Join(dir, "plugin-old")
	os.WriteFile(oldPath, old, 0o755)
	if err := VerifyFile(oldPath, pubPath, sigDir); !errors.Is(err, ErrUnsigned) {
		t.Fatalf("no .sig: got %v", err)
	}
	os.WriteFile(filepath.Join(sigDir, "plugin-old.sig"), ed25519.Sign(priv, old), 0o644)
	if err := VerifyFile(oldPath, pubPath, sigDir); err != nil {
		t.Fatalf("legacy .sig: %v", err)
	}
	// a .sig that does not match: refused
	os.WriteFile(filepath.Join(sigDir, "plugin-old.sig"), ed25519.Sign(priv, []byte("x")), 0o644)
	if err := VerifyFile(oldPath, pubPath, sigDir); !errors.Is(err, ErrUnsigned) {
		t.Fatalf("bad .sig: got %v", err)
	}

	// a signed binary, streamed: accepted with no .sig; under another name: refused
	good, _ := Sign(priv, []byte("signed plugin body"), "plugin-good", "")
	goodPath := filepath.Join(dir, "plugin-good")
	os.WriteFile(goodPath, good, 0o755)
	if err := VerifyFile(goodPath, pubPath, ""); err != nil {
		t.Fatalf("signed file: %v", err)
	}
	os.WriteFile(filepath.Join(dir, "plugin-renamed"), good, 0o755)
	if err := VerifyFile(filepath.Join(dir, "plugin-renamed"), pubPath, sigDir); !errors.Is(err, ErrWrongName) {
		t.Fatalf("renamed file: %v", err)
	}

	// a signed binary whose signature is bad is never rescued by a .sig
	signed, _ := Sign(priv, []byte("new plugin"), "plugin-new", "")
	signed[0] ^= 1
	newPath := filepath.Join(dir, "plugin-new")
	os.WriteFile(newPath, signed, 0o755)
	signed[0] ^= 1
	os.WriteFile(filepath.Join(sigDir, "plugin-new.sig"), ed25519.Sign(priv, signed), 0o644)
	if err := VerifyFile(newPath, pubPath, sigDir); !errors.Is(err, ErrBadSignature) {
		t.Fatalf("got %v", err)
	}
}

// A real Go binary still runs once signed: the trailer is outside its image.
func TestSignedBinaryRuns(t *testing.T) {
	if testing.Short() || runtime.GOOS == "windows" {
		t.Skip("builds a program")
	}
	dir := t.TempDir()
	src := filepath.Join(dir, "main.go")
	os.WriteFile(src, []byte("package main\nimport \"fmt\"\nfunc main(){fmt.Print(\"alive\")}\n"), 0o644)
	bin := filepath.Join(dir, "plugin-run")
	cmd := exec.Command("go", "build", "-o", bin, src)
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0", "GOFLAGS=-mod=mod")
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Skipf("go build: %v %s", err, out)
	}
	pub, priv := testKey(t)
	data, _ := os.ReadFile(bin)
	signed, err := Sign(priv, data, "plugin-run", "")
	if err != nil {
		t.Fatal(err)
	}
	os.WriteFile(bin, signed, 0o755)
	out, err := exec.Command(bin).Output()
	if err != nil || string(out) != "alive" {
		t.Fatalf("signed binary: %q %v", out, err)
	}
	if _, err := Verify(pub, signed, "plugin-run"); err != nil {
		t.Fatal(err)
	}
}

// The build version is in the signed data and a per-family minimum refuses an older build (T34).
func TestBuildVersionSignedAndMinimum(t *testing.T) {
	pub, priv, _ := ed25519.GenerateKey(nil)
	signed, err := Sign(priv, []byte("versioned body"), "plugin-demo", "v4.0.2-25-g49b95d29e")
	if err != nil {
		t.Fatal(err)
	}
	meta, err := Verify(pub, signed, "plugin-demo")
	if err != nil || meta.Version != "v4.0.2-25-g49b95d29e" {
		t.Fatalf("verify: %v, version %q", err, meta.Version)
	}
	// the version cannot be changed without breaking the signature
	tampered := bytes.Replace(signed, []byte("v4.0.2-25"), []byte("v4.0.9-25"), 1)
	if _, err := Verify(pub, tampered, "plugin-demo"); !errors.Is(err, ErrBadSignature) {
		t.Fatalf("a changed version must break the signature, got %v", err)
	}
	unversioned, _ := Sign(priv, []byte("old body"), "plugin-demo", "")
	defer func(old string) { MinBuildVersion[FamilyLog] = old }(MinBuildVersion[FamilyLog])
	MinBuildVersion[FamilyLog] = ""
	if _, err := Verify(pub, unversioned, "plugin-demo"); err != nil {
		t.Fatalf("empty minimum accepts every build: %v", err)
	}
	MinBuildVersion[FamilyLog] = "4.0.2-30"
	if _, err := Verify(pub, signed, "plugin-demo"); !errors.Is(err, ErrTooOld) {
		t.Fatalf("older than the minimum: %v", err)
	}
	if _, err := Verify(pub, unversioned, "plugin-demo"); !errors.Is(err, ErrTooOld) {
		t.Fatalf("unversioned under a minimum: %v", err)
	}
	MinBuildVersion[FamilyLog] = "4.0.2-25"
	if _, err := Verify(pub, signed, "plugin-demo"); err != nil {
		t.Fatalf("at the minimum: %v", err)
	}
}

func TestCompareBuildVersions(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want int
	}{
		{"v4.0.3", "4.0.3", 0}, {"4.0.2-25-gabc", "4.0.3", -1}, {"4.0.3", "4.0.2-99-gabc", 1},
		{"3.1.55", "4.0.1", -1}, {"4.0.2-30-gx", "4.0.2-25-gy", 1}, {"", "3.1.0", -1}, {"", "", 0},
		{"v3.1.10", "v3.1.9", 1}, {"3.1.55-rc1", "3.1.55", 0},
	} {
		if got := CompareBuildVersions(c.a, c.b); got != c.want {
			t.Errorf("CompareBuildVersions(%q, %q) = %d, want %d", c.a, c.b, got, c.want)
		}
	}
}

// A detached .sig a licence package brought is read from the datadir directory too (license-pull
// keeps it there: a package upgrade replaces ShareDir/plugins and removed them).
func TestLicenceSigDirs(t *testing.T) {
	defer SetLicenceSigDirs()
	pub, priv, _ := ed25519.GenerateKey(nil)
	tmp := t.TempDir()
	pubPath := filepath.Join(tmp, "pub")
	os.WriteFile(pubPath, pub, 0o644)
	share, datadir := filepath.Join(tmp, "share"), filepath.Join(tmp, "licence-sigs")
	os.MkdirAll(share, 0o755)
	os.MkdirAll(datadir, 0o755)
	bin := filepath.Join(tmp, "plugin-seat")
	os.WriteFile(bin, []byte("a seat plugin built before the embedded signature"), 0o755)
	os.WriteFile(filepath.Join(datadir, "plugin-seat.sig"), ed25519.Sign(priv, []byte("a seat plugin built before the embedded signature")), 0o644)
	SetLicenceSigDirs()
	if err := VerifyFile(bin, pubPath, share); !errors.Is(err, ErrUnsigned) {
		t.Fatalf("without the datadir directory: %v", err)
	}
	SetLicenceSigDirs(datadir)
	if err := VerifyFile(bin, pubPath, share); err != nil {
		t.Fatalf("the licence package's .sig in the datadir: %v", err)
	}
}

// The family wires of the current set wire: a family whose wire moves without PluginSetWireVersion
// going up (and this table with it) would publish a set of other wires into the directory the
// instances of the older ones receive.
func TestPluginSetWireFollowsFamilyWires(t *testing.T) {
	setWires := map[int]map[string]int{
		5: {FamilyLog: 4, FamilyReplication: 3, FamilyArchive: 1, FamilySnapshot: 1, FamilyOrchestrator: 2, FamilyAssistant: 1},
	}
	want, ok := setWires[PluginSetWireVersion]
	if !ok {
		t.Fatalf("PluginSetWireVersion %d: its family wires are not recorded here", PluginSetWireVersion)
	}
	for name, family := range map[string]string{
		"plugin-x": FamilyLog, "replplugin-x": FamilyReplication, "archiveplugin-x": FamilyArchive,
		"snapshotplugin-x": FamilySnapshot, "orchestrator-x": FamilyOrchestrator, "assistantplugin-x": FamilyAssistant,
	} {
		f, wire, err := FamilyOf(name)
		if err != nil || f != family {
			t.Fatalf("FamilyOf(%s) = %s, %v", name, f, err)
		}
		if wire != want[family] {
			t.Errorf("family %s speaks wire %d, set wire %d records %d: raise PluginSetWireVersion (and the signer's release-lines.json embeddedWires) with a family wire", family, wire, PluginSetWireVersion, want[family])
		}
	}
}
