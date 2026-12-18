package testutil

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"

	"github.com/fxamacker/cbor/v2"
)

// SoftAuth is a software WebAuthn authenticator for tests: an ECDSA P-256 key that
// builds the same registration (attestation "none") and assertion bytes a platform
// authenticator would. It exists so the approval service's verification is tested
// with real signatures, including the negative cases a Tweak can produce. Nothing
// here is used outside tests.
type SoftAuth struct {
	Key       *ecdsa.PrivateKey
	CredID    []byte
	SignCount uint32
	RPID      string
	Origin    string
}

// Tweak bends one part of a ceremony so a test can prove the server refuses it.
type Tweak struct {
	Origin     string // wrong origin in the client data
	RPID       string // wrong RP ID hash
	Challenge  []byte // sign a different challenge than the server asked for
	NoUV       bool   // clear the user-verified flag
	NoUP       bool   // clear the user-present flag
	SignCount  *uint32
	CredID     []byte // present another credential id
	WrongKey   bool   // sign with a different key
	ClientType string // wrong client data type
}

// NewSoftAuth makes an authenticator bound to an RP ID and origin.
func NewSoftAuth(rpID, origin string) *SoftAuth {
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		panic(err)
	}
	id := make([]byte, 32)
	_, _ = rand.Read(id)
	return &SoftAuth{Key: k, CredID: id, RPID: rpID, Origin: origin}
}

func b64(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

// optionsChallenge reads publicKey.challenge from a server options document.
func optionsChallenge(opts []byte) ([]byte, error) {
	var o struct {
		PublicKey struct {
			Challenge string `json:"challenge"`
		} `json:"publicKey"`
	}
	if err := json.Unmarshal(opts, &o); err != nil {
		return nil, err
	}
	return base64.RawURLEncoding.DecodeString(o.PublicKey.Challenge)
}

func (a *SoftAuth) cose() []byte {
	x := a.Key.PublicKey.X.FillBytes(make([]byte, 32))
	y := a.Key.PublicKey.Y.FillBytes(make([]byte, 32))
	b, err := cbor.Marshal(map[int]any{1: 2, 3: -7, -1: 1, -2: x, -3: y})
	if err != nil {
		panic(err)
	}
	return b
}

func flags(up, uv, at bool) byte {
	var f byte
	if up {
		f |= 0x01
	}
	if uv {
		f |= 0x04
	}
	if at {
		f |= 0x40
	}
	return f
}

func rpHash(id string) []byte {
	h := sha256.Sum256([]byte(id))
	return h[:]
}

func clientData(typ, challenge, origin string) []byte {
	b, _ := json.Marshal(map[string]any{"type": typ, "challenge": challenge, "origin": origin, "crossOrigin": false})
	return b
}

// Register answers a server registration options document with a registration
// response (JSON, as the browser would POST it).
func (a *SoftAuth) Register(opts []byte, tw Tweak) ([]byte, error) {
	ch, err := optionsChallenge(opts)
	if err != nil {
		return nil, err
	}
	if tw.Challenge != nil {
		ch = tw.Challenge
	}
	origin, rp := a.Origin, a.RPID
	if tw.Origin != "" {
		origin = tw.Origin
	}
	if tw.RPID != "" {
		rp = tw.RPID
	}
	cd := clientData("webauthn.create", b64(ch), origin)
	var att []byte
	att = append(att, rpHash(rp)...)
	att = append(att, flags(!tw.NoUP, !tw.NoUV, true))
	att = binary.BigEndian.AppendUint32(att, a.SignCount)
	att = append(att, make([]byte, 16)...) // aaguid
	att = binary.BigEndian.AppendUint16(att, uint16(len(a.CredID)))
	att = append(att, a.CredID...)
	att = append(att, a.cose()...)
	obj, err := cbor.Marshal(map[string]any{"fmt": "none", "attStmt": map[string]any{}, "authData": att})
	if err != nil {
		return nil, err
	}
	return json.Marshal(map[string]any{
		"id": b64(a.CredID), "rawId": b64(a.CredID), "type": "public-key",
		"response": map[string]any{"clientDataJSON": b64(cd), "attestationObject": b64(obj)},
	})
}

// Assert answers a server assertion options document. SignCount is bumped by one
// unless the tweak sets it.
func (a *SoftAuth) Assert(opts []byte, tw Tweak) ([]byte, error) {
	ch, err := optionsChallenge(opts)
	if err != nil {
		return nil, err
	}
	if tw.Challenge != nil {
		ch = tw.Challenge
	}
	origin, rp := a.Origin, a.RPID
	if tw.Origin != "" {
		origin = tw.Origin
	}
	if tw.RPID != "" {
		rp = tw.RPID
	}
	typ := "webauthn.get"
	if tw.ClientType != "" {
		typ = tw.ClientType
	}
	a.SignCount++
	count := a.SignCount
	if tw.SignCount != nil {
		count = *tw.SignCount
	}
	cd := clientData(typ, b64(ch), origin)
	var ad []byte
	ad = append(ad, rpHash(rp)...)
	ad = append(ad, flags(!tw.NoUP, !tw.NoUV, false))
	ad = binary.BigEndian.AppendUint32(ad, count)
	cdh := sha256.Sum256(cd)
	digest := sha256.Sum256(append(append([]byte{}, ad...), cdh[:]...))
	key := a.Key
	if tw.WrongKey {
		key, _ = ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	}
	sig, err := ecdsa.SignASN1(rand.Reader, key, digest[:])
	if err != nil {
		return nil, fmt.Errorf("sign: %w", err)
	}
	id := a.CredID
	if tw.CredID != nil {
		id = tw.CredID
	}
	return json.Marshal(map[string]any{
		"id": b64(id), "rawId": b64(id), "type": "public-key",
		"response": map[string]any{"clientDataJSON": b64(cd), "authenticatorData": b64(ad), "signature": b64(sig)},
	})
}
