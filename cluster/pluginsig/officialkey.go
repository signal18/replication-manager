// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package pluginsig

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
)

// OfficialKeyFingerprint is the SHA-256 (hex) of the official Signal18 plugin signing public key,
// the raw 32 bytes of plugin-signing.pub. Every official build (release, nightly, image) ships that
// key; the plugins the back office delivers are signed with its private half. A source build
// without the signer credentials signs with a local keypair instead and ships its local public
// key: such an instance refuses every delivered plugin. The fingerprint, never the key, is kept
// here so a build and a running instance can tell which one they hold (plugin-signer check-key,
// the GWARN032 state).
const OfficialKeyFingerprint = "a8281c2e2c2cadf0d4d9bc9566c94887f7850030a8a1328d38cda7c4353e250e"

// KeyFingerprint is the SHA-256 (hex) of a raw Ed25519 public key.
func KeyFingerprint(pub ed25519.PublicKey) string {
	d := sha256.Sum256(pub)
	return hex.EncodeToString(d[:])
}

// IsOfficialKey says whether pub is the official Signal18 plugin signing public key.
func IsOfficialKey(pub ed25519.PublicKey) bool {
	return KeyFingerprint(pub) == OfficialKeyFingerprint
}
