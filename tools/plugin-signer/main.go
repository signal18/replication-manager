// plugin-signer — standalone Ed25519 key-management and signing tool for
// replication-manager plugins (every family: log, replication, archive, snapshot).
//
// It depends on the standard library and the small, standard-library-only packages of the
// plugin contract (cluster/pluginsig and the wire packages it reads the wire versions from),
// so it builds fast and before any repman server binary.
//
// Commands:
//
//	plugin-signer keygen  --private-key <path> --public-key <path>
//	plugin-signer sign    --private-key <path> <binary> [...]
//
// Security model:
//
//	The private key stays on the build/CI machine only.
//	The public key is deployed on every repman server and referenced via
//	'plugin-signing-public-key' in config.toml.
//	sign embeds the signature in the binary itself (cluster/pluginsig): the signed
//	binary is the only artifact, delivered as it is; no .sig file beside it.
package main

import (
	"crypto/ed25519"
	"flag"
	"fmt"
	"log"
	"os"
	"path/filepath"

	"github.com/signal18/replication-manager/cluster/pluginsig"
)

const usage = `plugin-signer — Ed25519 plugin signing tool for replication-manager

Usage:
  plugin-signer keygen --private-key <path> --public-key <path>
  plugin-signer sign   --private-key <path> <binary> [<binary>...]

Commands:
  keygen   Generate a new Ed25519 keypair.
  sign     Sign one or more plugin binaries in place: the signature, the plugin's name
           and its wire version are appended to the binary.
`

func main() {
	log.SetFlags(0)

	if len(os.Args) < 2 {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(1)
	}

	switch os.Args[1] {
	case "keygen":
		runKeygen(os.Args[2:])
	case "sign":
		runSign(os.Args[2:])
	default:
		fmt.Fprintf(os.Stderr, "unknown command %q\n\n%s", os.Args[1], usage)
		os.Exit(1)
	}
}

func runKeygen(args []string) {
	fs := flag.NewFlagSet("keygen", flag.ExitOnError)
	privPath := fs.String("private-key", "", "Path to write the Ed25519 private key (build machine only)")
	pubPath := fs.String("public-key", "", "Path to write the Ed25519 public key (deploy to repman servers)")
	_ = fs.Parse(args)

	if *privPath == "" || *pubPath == "" {
		log.Fatal("keygen: --private-key and --public-key are required")
	}

	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		log.Fatalf("keygen: failed to generate key: %v", err)
	}
	if err := writeKeyFile(*privPath, priv, 0600); err != nil {
		log.Fatalf("keygen: cannot write private key to %s: %v", *privPath, err)
	}
	if err := writeKeyFile(*pubPath, pub, 0644); err != nil {
		log.Fatalf("keygen: cannot write public key to %s: %v", *pubPath, err)
	}

	fmt.Printf("Private key → %s  (build machine only — never commit or deploy)\n", *privPath)
	fmt.Printf("Public  key → %s  (deploy to all repman servers)\n", *pubPath)
	fmt.Println()
	fmt.Println("Add to config.toml on every repman server:")
	fmt.Printf("  plugin-signing-public-key = %q\n", *pubPath)
}

func runSign(args []string) {
	fs := flag.NewFlagSet("sign", flag.ExitOnError)
	privPath := fs.String("private-key", "", "Path to the Ed25519 private key")
	_ = fs.String("sig-dir", "", "Ignored: the signature is embedded in the binary (kept so older build scripts run)")
	version := fs.String("build-version", os.Getenv("PLUGIN_BUILD_VERSION"), "The build version signed with the plugin (the release, or git describe for a nightly)")
	_ = fs.Parse(args)

	if *privPath == "" {
		log.Fatal("sign: --private-key is required")
	}
	binaries := fs.Args()
	if len(binaries) == 0 {
		log.Fatal("sign: at least one binary path is required")
	}
	priv, err := pluginsig.ReadPrivateKey(*privPath)
	if err != nil {
		log.Fatalf("sign: %v", err)
	}
	failed := 0
	for _, binPath := range binaries {
		meta, err := pluginsig.SignFile(priv, binPath, *version)
		if err != nil {
			log.Printf("sign: %s: %v", binPath, err)
			failed++
			continue
		}
		fmt.Printf("Signed: %-40s  (%s wire %d, build %s, signature embedded)\n", binPath, meta.Family, meta.Wire, meta.Version)
	}
	if failed > 0 {
		os.Exit(1)
	}
}

func writeKeyFile(path string, key []byte, perm os.FileMode) error {
	if _, err := os.Stat(path); err == nil {
		return fmt.Errorf("file already exists: %s (delete it first to regenerate)", path)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return fmt.Errorf("cannot create parent directory: %w", err)
	}
	return os.WriteFile(path, key, perm)
}
