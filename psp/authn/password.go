// Package authn is sign-in for the people of a shop: a password and then a
// second factor (an authenticator-app code, or a one-time recovery code),
// followed by a server-side session. It names no provider and keeps no secret
// in the clear: passwords are stored as PBKDF2 hashes, authenticator secrets
// sealed with AES-GCM, and session, challenge and recovery tokens as SHA-256.
package authn

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"hash"
	"strconv"
	"strings"
)

// DefaultIterations is the PBKDF2-HMAC-SHA256 work factor (OWASP 2023).
const DefaultIterations = 600_000

func pbkdf2(h func() hash.Hash, password, salt []byte, iter, keyLen int) []byte {
	prf := hmac.New(h, password)
	hLen := prf.Size()
	blocks := (keyLen + hLen - 1) / hLen
	out := make([]byte, 0, blocks*hLen)
	var ctr [4]byte
	for b := 1; b <= blocks; b++ {
		prf.Reset()
		prf.Write(salt)
		binary.BigEndian.PutUint32(ctr[:], uint32(b))
		prf.Write(ctr[:])
		u := prf.Sum(nil)
		t := append([]byte(nil), u...)
		for i := 1; i < iter; i++ {
			prf.Reset()
			prf.Write(u)
			u = prf.Sum(u[:0])
			for j := range t {
				t[j] ^= u[j]
			}
		}
		out = append(out, t...)
	}
	return out[:keyLen]
}

// HashPassword returns "pbkdf2-sha256$<iterations>$<salt>$<hash>".
func HashPassword(password string, iter int) (string, error) {
	if iter < 1 {
		return "", fmt.Errorf("authn: iterations must be positive")
	}
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return "", err
	}
	dk := pbkdf2(sha256.New, []byte(password), salt, iter, 32)
	e := base64.RawStdEncoding
	return "pbkdf2-sha256$" + strconv.Itoa(iter) + "$" + e.EncodeToString(salt) + "$" + e.EncodeToString(dk), nil
}

// CheckPassword compares in constant time. A malformed hash never matches.
func CheckPassword(password, encoded string) bool {
	parts := strings.Split(encoded, "$")
	if len(parts) != 4 || parts[0] != "pbkdf2-sha256" {
		return false
	}
	iter, err := strconv.Atoi(parts[1])
	if err != nil || iter < 1 || iter > 10_000_000 {
		return false
	}
	e := base64.RawStdEncoding
	salt, err1 := e.DecodeString(parts[2])
	want, err2 := e.DecodeString(parts[3])
	if err1 != nil || err2 != nil || len(want) == 0 {
		return false
	}
	return subtle.ConstantTimeCompare(pbkdf2(sha256.New, []byte(password), salt, iter, len(want)), want) == 1
}
