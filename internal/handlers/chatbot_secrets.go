package handlers

import "github.com/shridarpatil/whatomate/internal/crypto"

// The chatbot's AI provider key and outgoing webhook signing secrets are
// stored encrypted (batch B follow-up). Values prefixed "enc:" are ciphertext;
// un-prefixed values are legacy plaintext and read as they are, so a database
// written before this change keeps working until EncryptPlaintextSecrets
// rewrites it on the next start.

// encryptionKey is the app's encryption key, or "" when none is configured
// (crypto then leaves values as they are).
func (a *App) encryptionKey() string {
	if a.Config == nil {
		return ""
	}
	return a.Config.App.EncryptionKey
}

// sealSecret encrypts a secret for storage. A value already encrypted is
// returned unchanged.
func (a *App) sealSecret(v string) (string, error) {
	if v == "" || crypto.IsEncrypted(v) {
		return v, nil
	}
	return crypto.Encrypt(v, a.encryptionKey())
}

// openSecret decrypts a stored secret. A value that does not decrypt with the
// current key is returned empty rather than used as-is: sending ciphertext as
// an API key or HMAC key would fail anyway, and quietly.
func (a *App) openSecret(v string) string {
	out, err := crypto.Decrypt(v, a.encryptionKey())
	if err != nil {
		a.Log.Warn("A stored secret could not be decrypted with the current encryption key")
		return ""
	}
	return out
}
