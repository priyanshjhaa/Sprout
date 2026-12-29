// Package secret makes and recognises the random bearer credentials Sprout
// issues: a visible prefix naming the kind of credential, then 256 random
// bits. Only a credential's hash is ever stored, so a database leak does not
// reveal usable ones. A fast hash is enough because the secret is random:
// there is nothing to guess, unlike a password a person chose.
package secret

import (
	"crypto/sha256"
	"encoding/base32"
	"encoding/hex"
	"io"
	"strings"
)

const randomBytes = 32

var encoding = base32.StdEncoding.WithPadding(base32.NoPadding)

// New returns prefix followed by 52 lowercase base32 characters from random.
func New(random io.Reader, prefix string) (string, error) {
	raw := make([]byte, randomBytes)
	if _, err := io.ReadFull(random, raw); err != nil {
		return "", err
	}
	return prefix + strings.ToLower(encoding.EncodeToString(raw)), nil
}

// WellFormed reports whether value has the shape New gives to prefix. Callers
// check it first, so garbage never costs a database lookup.
func WellFormed(prefix, value string) bool {
	body, ok := strings.CutPrefix(value, prefix)
	if !ok || len(body) != encoding.EncodedLen(randomBytes) {
		return false
	}
	for _, r := range body {
		if !(r >= 'a' && r <= 'z' || r >= '2' && r <= '7') {
			return false
		}
	}
	return true
}

// Hash is the form in which a credential is stored and looked up.
func Hash(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:])
}

// Hint is the end of a credential, enough for a person to tell two apart.
func Hint(value string) string { return value[len(value)-4:] }
