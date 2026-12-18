package approval

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/go-webauthn/webauthn/protocol"
	"github.com/go-webauthn/webauthn/webauthn"

	"github.com/example-org/ai-context-layer/internal/store"
)

// RP is the WebAuthn relying party for the approval service. The RP ID is the
// service hostname and the only accepted origin is https://<hostname> exactly.
// User verification (Face ID) is REQUIRED for every registration and every
// approval. Attestation is not requested: the service trusts a credential because
// the owner enrolled it himself through an owner-minted token, not because of a vendor
// statement.
type RP struct {
	wa      *webauthn.WebAuthn
	rpID    string
	origin  string
	origins []string
}

// RPConfig is the server-side relying-party configuration (APPROVAL_RP_ID,
// APPROVAL_ORIGIN and APPROVAL_EXTRA_ORIGINS, from the service's environment or
// Secret Manager-provided environment). Neither value is ever read from a request:
// not the Host header, not a forwarded header, not the Origin header (which is only
// compared against this list).
type RPConfig struct {
	RPID string
	// Origins is the exact-origin allow-list. The first is the primary origin used in
	// links. Every other origin is rejected (AC15).
	Origins []string
}

// ValidateRPConfig checks that every origin is https://<RPID> with no path, query, port
// or userinfo. http is accepted only for localhost (tests and local runs).
func ValidateRPConfig(c RPConfig) error {
	if len(c.Origins) == 0 || len(c.Origins) > 4 {
		return errors.New("approval: APPROVAL_ORIGIN is required (and at most 4 origins)")
	}
	for _, o := range c.Origins {
		u, err := url.Parse(o)
		if err != nil || u.Host == "" || u.Path != "" || u.RawQuery != "" || u.Fragment != "" || u.User != nil {
			return errors.New("approval: an origin must be https://<hostname> with no path")
		}
		host := u.Hostname()
		local := host == "localhost" || host == "127.0.0.1"
		if u.Scheme != "https" && !(u.Scheme == "http" && local) {
			return errors.New("approval: an origin must be https")
		}
		if c.RPID == "" || strings.ToLower(c.RPID) != host {
			return errors.New("approval: APPROVAL_RP_ID must equal every origin hostname")
		}
	}
	return nil
}

// NewRP builds the relying party.
func NewRP(c RPConfig) (*RP, error) {
	if err := ValidateRPConfig(c); err != nil {
		return nil, err
	}
	wa, err := webauthn.New(&webauthn.Config{
		RPID:                  c.RPID,
		RPDisplayName:         "Context layer approvals",
		RPOrigins:             c.Origins,
		AttestationPreference: protocol.PreferNoAttestation, // "none" is enough; packed is never required
		AuthenticatorSelection: protocol.AuthenticatorSelection{
			UserVerification: protocol.VerificationRequired,
			ResidentKey:      protocol.ResidentKeyRequirementPreferred,
		},
	})
	if err != nil {
		return nil, fmt.Errorf("approval: webauthn config: %w", err)
	}
	return &RP{wa: wa, rpID: c.RPID, origin: c.Origins[0], origins: c.Origins}, nil
}

// Origin is the primary page origin (used in links).
func (r *RP) Origin() string { return r.origin }

// OriginAllowed reports whether o is exactly one of the configured origins.
func (r *RP) OriginAllowed(o string) bool {
	for _, a := range r.origins {
		if o == a {
			return true
		}
	}
	return false
}

// ErrSignCount marks an assertion whose non-zero sign count did not strictly increase
// (a possible cloned authenticator, M3). A count of 0 is accepted: synced passkeys,
// iCloud Keychain included, often never increment.
var ErrSignCount = errors.New("approval: sign count did not increase")

// owner is the single WebAuthn user: the owner. The handle is fixed and not secret.
type owner struct{ creds []webauthn.Credential }

var ownerHandle = func() []byte { s := sha256.Sum256([]byte("ms10-owner")); return s[:] }()

func (o owner) WebAuthnID() []byte                         { return ownerHandle }
func (o owner) WebAuthnName() string                       { return "owner" }
func (o owner) WebAuthnDisplayName() string                { return "Owner" }
func (o owner) WebAuthnCredentials() []webauthn.Credential { return o.creds }

func credsFrom(rows []store.PasskeyRow) ([]webauthn.Credential, error) {
	out := make([]webauthn.Credential, 0, len(rows))
	for _, r := range rows {
		var c webauthn.Credential
		if err := json.Unmarshal(r.Credential, &c); err != nil {
			return nil, errors.New("approval: unreadable credential record")
		}
		c.ID = r.CredentialID
		c.Authenticator.SignCount = r.SignCount
		out = append(out, c)
	}
	return out, nil
}

// BeginApprove returns the assertion options for one request. The challenge is
// SHA-256("ms10-approve-v1" || content hash || nonce), computed here from the
// stored request, never taken from the client.
func (r *RP) BeginApprove(creds []store.PasskeyRow, contentHash string, nonce []byte) (*protocol.CredentialAssertion, error) {
	ch, err := Challenge(contentHash, nonce)
	if err != nil {
		return nil, err
	}
	return r.BeginAssert(creds, ch)
}

// BeginAssert returns assertion options over a server-computed challenge, with
// userVerification REQUIRED and allowCredentials from the stored credential ids. At
// least one active credential is required (no passkey, no approval).
func (r *RP) BeginAssert(creds []store.PasskeyRow, challenge []byte) (*protocol.CredentialAssertion, error) {
	cs, err := credsFrom(creds)
	if err != nil {
		return nil, err
	}
	if len(cs) == 0 {
		return nil, errors.New("approval: no active passkey")
	}
	opts, _, err := r.wa.BeginLogin(owner{cs}, webauthn.WithChallenge(challenge), webauthn.WithUserVerification(protocol.VerificationRequired))
	if err != nil {
		return nil, fmt.Errorf("approval: begin login: %w", err)
	}
	return opts, nil
}

// Verified is a successful assertion: the credential's id and the authenticator's
// new sign count. The SQL re-checks both before it writes anything.
type Verified struct {
	CredentialID []byte
	SignCount    uint32
}

// FinishApprove verifies an approval assertion (see FinishAssert).
func (r *RP) FinishApprove(creds []store.PasskeyRow, contentHash string, nonce []byte, assertion []byte, expires time.Time) (Verified, error) {
	ch, err := Challenge(contentHash, nonce)
	if err != nil {
		return Verified{}, err
	}
	return r.FinishAssert(creds, ch, assertion, expires)
}

// FinishAssert verifies an assertion against the active credentials: the challenge, the
// origin (against the pinned allow-list), the RP ID hash, the user-presence and
// user-verification flags (UV is required: a missing UV flag fails closed) and the
// signature. The session is rebuilt here: nothing about the challenge comes from the
// client.
func (r *RP) FinishAssert(creds []store.PasskeyRow, challenge []byte, assertion []byte, expires time.Time) (Verified, error) {
	cs, err := credsFrom(creds)
	if err != nil {
		return Verified{}, err
	}
	if len(cs) == 0 {
		return Verified{}, errors.New("approval: no active passkey")
	}
	parsed, err := protocol.ParseCredentialRequestResponseBytes(assertion)
	if err != nil {
		return Verified{}, errors.New("approval: assertion not parseable")
	}
	allowed := make([][]byte, 0, len(cs))
	for _, c := range cs {
		allowed = append(allowed, c.ID)
	}
	session := webauthn.SessionData{
		Challenge:            base64.RawURLEncoding.EncodeToString(challenge),
		RelyingPartyID:       r.rpID,
		UserID:               ownerHandle,
		AllowedCredentialIDs: allowed,
		Expires:              expires,
		UserVerification:     protocol.VerificationRequired,
	}
	cred, err := r.wa.ValidateLogin(owner{cs}, session, parsed)
	if err != nil {
		return Verified{}, errors.New("approval: assertion rejected")
	}
	if cred.Authenticator.CloneWarning {
		return Verified{}, ErrSignCount
	}
	return Verified{CredentialID: cred.ID, SignCount: cred.Authenticator.SignCount}, nil
}

// BeginEnrol returns the registration options and the session to keep. Credentials
// already enrolled are excluded so the same authenticator is not registered twice.
// User verification is required; a platform authenticator is preferred by the
// browser's own UI, not forced, so a backup on another device works.
func (r *RP) BeginEnrol(existing []store.PasskeyRow) (*protocol.CredentialCreation, *webauthn.SessionData, error) {
	cs, err := credsFrom(existing)
	if err != nil {
		return nil, nil, err
	}
	var excl []protocol.CredentialDescriptor
	for _, c := range cs {
		excl = append(excl, protocol.CredentialDescriptor{Type: protocol.PublicKeyCredentialType, CredentialID: c.ID})
	}
	creation, session, err := r.wa.BeginRegistration(owner{cs},
		webauthn.WithExclusions(excl),
		webauthn.WithAuthenticatorSelection(protocol.AuthenticatorSelection{
			UserVerification: protocol.VerificationRequired,
			ResidentKey:      protocol.ResidentKeyRequirementPreferred,
		}))
	if err != nil {
		return nil, nil, fmt.Errorf("approval: begin registration: %w", err)
	}
	return creation, session, nil
}

// FinishEnrol verifies a registration response against the stored session and
// returns the new credential record (JSON), its id and its sign count.
func (r *RP) FinishEnrol(existing []store.PasskeyRow, sessionJSON json.RawMessage, response []byte) (credJSON []byte, id []byte, signCount uint32, err error) {
	cs, err := credsFrom(existing)
	if err != nil {
		return nil, nil, 0, err
	}
	var session webauthn.SessionData
	if err := json.Unmarshal(sessionJSON, &session); err != nil {
		return nil, nil, 0, errors.New("approval: unreadable enrolment session")
	}
	parsed, err := protocol.ParseCredentialCreationResponseBytes(response)
	if err != nil {
		return nil, nil, 0, errors.New("approval: registration not parseable")
	}
	cred, err := r.wa.CreateCredential(owner{cs}, session, parsed)
	if err != nil {
		return nil, nil, 0, errors.New("approval: registration rejected")
	}
	if !cred.Flags.UserVerified {
		return nil, nil, 0, errors.New("approval: user verification missing")
	}
	b, err := json.Marshal(cred)
	if err != nil {
		return nil, nil, 0, errors.New("approval: credential not storable")
	}
	return b, cred.ID, cred.Authenticator.SignCount, nil
}
