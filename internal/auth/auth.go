// Package auth is the authentication layer for ai-mud.
//
// A player's SSH public key is their primary identity: the fingerprint
// is looked up in the account service (Accounts in accounts.go); a known
// key logs that account in, an unknown key mints one. Keyless sessions
// get an ephemeral per-session guest identity (IsGuest) instead of the
// shared anonymous slot. Passwords are a fallback cross-device credential.
package auth

import (
	gossh "golang.org/x/crypto/ssh"
)

// User is an account. ID and Name are stable account identifiers.
type User struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// Fingerprint derives the SHA256 fingerprint of the client's public key.
// Returns "" for a nil key (non-key auth methods).
func Fingerprint(pub gossh.PublicKey) string {
	if pub == nil {
		return ""
	}
	return gossh.FingerprintSHA256(pub)
}
