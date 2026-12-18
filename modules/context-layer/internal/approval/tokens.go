package approval

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
)

// LinkToken is the unguessable URL token a request page is fetched by: 32 random
// bytes (256 bits), unpadded base64url, used as the URL path. It is not a sequential
// or guessable id (AC21). Only its SHA-256 is stored.
func NewLinkToken() (string, error) {
	b, err := NewNonce()
	if err != nil {
		return "", err
	}
	return EncodeNonce(b), nil
}

// LinkHash is the stored form of a link token. A malformed token is an error, so a
// guess of the wrong shape never reaches the database.
func LinkHash(token string) (string, error) {
	b, err := DecodeNonce(token)
	if err != nil {
		return "", errors.New("approval: bad link token")
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:]), nil
}

// enrolDomain separates the enrolment-assertion challenge from the approval challenge.
const enrolDomain = "ms10-enrol-v1"

// EnrolChallenge is the challenge an already-enrolled passkey signs to authorise a
// further key: SHA-256("ms10-enrol-v1" || token hash bytes || server nonce).
func EnrolChallenge(tokenHash string, nonce []byte) ([]byte, error) {
	h, err := hex.DecodeString(tokenHash)
	if err != nil || len(h) != sha256.Size || len(nonce) != 32 {
		return nil, errors.New("approval: bad enrolment challenge input")
	}
	m := sha256.New()
	m.Write([]byte(enrolDomain))
	m.Write(h)
	m.Write(nonce)
	return m.Sum(nil), nil
}

// codeAlphabet has no 0/O, 1/I/L.
const codeAlphabet = "ABCDEFGHJKMNPQRSTUVWXYZ23456789"

// NewEnrolCode is the short enrolment code: 8 characters, shown only on the owner's
// terminal and typed on the phone page. It is never in the URL and never stored in
// clear (code_hash only; five wrong tries kill the token).
func NewEnrolCode() (string, error) {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	out := make([]byte, 8)
	for i, c := range b {
		out[i] = codeAlphabet[int(c)%len(codeAlphabet)]
	}
	return string(out), nil
}

// FormatCode shows a code as XXXX-XXXX.
func FormatCode(c string) string {
	if len(c) == 8 {
		return c[:4] + "-" + c[4:]
	}
	return c
}

// CodeHash normalises a typed code (case, spaces, hyphens) and hashes it. A code of
// the wrong shape returns "" (the SQL then counts it as a miss).
func CodeHash(code string) string {
	c := strings.ToUpper(strings.NewReplacer(" ", "", "-", "").Replace(code))
	if len(c) != 8 {
		return ""
	}
	for _, r := range c {
		if !strings.ContainsRune(codeAlphabet, r) {
			return ""
		}
	}
	sum := sha256.Sum256([]byte("ms10-enrol-code-v1|" + c))
	return hex.EncodeToString(sum[:])
}
