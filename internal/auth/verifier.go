package auth

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// Identity is the authenticated principal extracted from a verified request JWT.
// Every field is taken from a signature-verified token.
//
// SourceID is a SOURCE id, not a user id: the signature proves the caller holds
// the private key for `sub`, and nothing more. Which user (if any) owns that
// source is a database question the verifier never asks; see
// users.ResolveUser, which handlers call lazily.
type Identity struct {
	SourceID string    // hex-encoded auth public key (the JWT `sub`): the source the token was signed with
	Issuer   string    // client type (the JWT `iss`), e.g. "freighter-extension"
	IssuedAt time.Time // the JWT `iat`; handlers that sign consents over the issue time read it from here, never from the body
}

// HTTPRequestVerifier verifies the JWT carried by an HTTP request and returns
// the authenticated Identity: the source id (hex-encoded auth public key, the
// JWT `sub`), the client-type issuer (the JWT `iss`), and the issue time (`iat`).
type HTTPRequestVerifier interface {
	VerifyHTTPRequest(r *http.Request) (Identity, error)
}

// Verifier is the default HTTPRequestVerifier. It holds no key material — the
// verification key comes from each token's subject — and no body-size limit:
// request bodies are bounded upstream by the BodySizeLimit middleware
// (http.MaxBytesReader), so the verifier reads them in full rather than imposing
// a second, divergent cap that could silently truncate the body it hashes.
type Verifier struct {
	// leeway is the clock-skew tolerance applied to iat/exp validation
	// (--auth-clock-skew-leeway). It does not affect signature verification.
	leeway time.Duration
}

// NewVerifier returns a Verifier that tolerates the given clock-skew leeway when
// validating token timing. Pass auth.ClockSkewLeeway for the default.
func NewVerifier(leeway time.Duration) *Verifier {
	return &Verifier{leeway: leeway}
}

// VerifyHTTPRequest extracts the bearer token, binds it to the request's
// method+path and body, and verifies it. It returns ErrNoToken when no bearer
// token is present (so callers can allow anonymous access in permissive mode);
// any other error indicates a present-but-invalid token.
func (v *Verifier) VerifyHTTPRequest(r *http.Request) (Identity, error) {
	authHeader := r.Header.Get("Authorization")
	if authHeader == "" {
		return Identity{}, ErrNoToken
	}
	token, ok := bearerCredential(authHeader)
	if !ok {
		// A different (or unparseable) auth scheme — not a bearer token this
		// verifier handles, so treat it as no token (anonymous in permissive mode).
		return Identity{}, ErrNoToken
	}
	// A Bearer scheme with an empty or whitespace-only credential is a
	// present-but-invalid token, not "no token": reject it (401 in both modes)
	// rather than letting permissive mode pass it through as anonymous.
	token = strings.TrimSpace(token)
	if token == "" {
		return Identity{}, &VerificationError{Reason: ReasonMalformed, Err: errors.New("empty bearer credential")}
	}

	body, err := readAndResetBody(r)
	if err != nil {
		// Operational failure, not an auth failure: don't wrap ErrUnauthorized.
		return Identity{}, fmt.Errorf("reading request body: %w", err)
	}

	methodAndPath := fmt.Sprintf("%s %s", r.Method, r.URL.RequestURI())
	claims, err := parseJWT(token, methodAndPath, body, v.leeway)
	if err != nil {
		return Identity{}, err
	}
	// claims.IssuedAt is non-nil here: Validate rejects a token without iat.
	return Identity{SourceID: claims.Subject, Issuer: claims.Issuer, IssuedAt: claims.IssuedAt.Time}, nil
}

// readAndResetBody reads the full body (already bounded upstream by
// http.MaxBytesReader) for hashing, then restores r.Body so downstream handlers
// can read it again.
func readAndResetBody(r *http.Request) ([]byte, error) {
	if r.Body == nil {
		return nil, nil
	}
	b, err := io.ReadAll(r.Body)
	if err != nil {
		return nil, err
	}
	r.Body = io.NopCloser(bytes.NewReader(b))
	return b, nil
}

// HasBearerToken reports whether r carries a Bearer token, by the same rule the
// verifier uses, so a caller can't count as a token what the verifier treats as
// none.
func HasBearerToken(r *http.Request) bool {
	_, ok := bearerCredential(r.Header.Get("Authorization"))
	return ok
}

// bearerCredential splits an Authorization header. RFC 6750: the "Bearer"
// scheme is case-insensitive.
func bearerCredential(authHeader string) (string, bool) {
	scheme, token, _ := strings.Cut(authHeader, " ")
	return token, strings.EqualFold(scheme, "Bearer")
}

var _ HTTPRequestVerifier = (*Verifier)(nil)
