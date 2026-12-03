package auth

import (
	"bytes"
	"crypto/ed25519"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	jwtgo "github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const testMethodAndPath = "GET /api/v1/auth/whoami"

// newKeypair returns a fresh Ed25519 keypair and the hex-encoded public key
// (which is what the design uses as the JWT `sub` / user ID).
func newKeypair(t *testing.T) (ed25519.PublicKey, ed25519.PrivateKey, string) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	return pub, priv, hex.EncodeToString(pub)
}

// validClaims builds a well-formed claims set for the given subject and body.
func validClaims(sub, methodAndPath string, body []byte) Claims {
	now := time.Now()
	return Claims{
		BodyHash:      HashBody(body),
		MethodAndPath: methodAndPath,
		RegisteredClaims: jwtgo.RegisteredClaims{
			Subject:   sub,
			Issuer:    "freighter-extension",
			IssuedAt:  jwtgo.NewNumericDate(now),
			ExpiresAt: jwtgo.NewNumericDate(now.Add(MaxTokenLifetime)),
		},
	}
}

// mint signs claims with the given private key using EdDSA.
func mint(t *testing.T, priv ed25519.PrivateKey, claims Claims) string {
	t.Helper()
	tok := jwtgo.NewWithClaims(jwtgo.SigningMethodEdDSA, claims)
	s, err := tok.SignedString(priv)
	require.NoError(t, err)
	return s
}

// skewedClaims builds an otherwise-valid claims set whose iat/exp are shifted by
// offset relative to now (positive = client clock ahead/"fast"; negative =
// behind/"lagging"). Everything else is correct, so only the timing can make it
// fail — which is exactly what the clock-skew leeway governs.
func skewedClaims(sub, methodAndPath string, body []byte, offset time.Duration) Claims {
	base := time.Now().Add(offset)
	return Claims{
		BodyHash:      HashBody(body),
		MethodAndPath: methodAndPath,
		RegisteredClaims: jwtgo.RegisteredClaims{
			Subject:   sub,
			Issuer:    "freighter-extension",
			IssuedAt:  jwtgo.NewNumericDate(base),
			ExpiresAt: jwtgo.NewNumericDate(base.Add(MaxTokenLifetime)),
		},
	}
}

func TestHashBody(t *testing.T) {
	// SHA-256 of empty input — the value the design doc calls out for GET requests.
	assert.Equal(t, "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855", HashBody(nil))
	assert.Equal(t, HashBody([]byte{}), HashBody(nil))
	assert.NotEqual(t, HashBody([]byte("a")), HashBody([]byte("b")))
}

func TestParseJWT_Valid(t *testing.T) {
	_, priv, sub := newKeypair(t)
	body := []byte(`{"hello":"world"}`)
	token := mint(t, priv, validClaims(sub, "PUT /api/v1/contacts", body))

	claims, err := ParseJWT(token, "PUT /api/v1/contacts", body)
	require.NoError(t, err)
	assert.Equal(t, sub, claims.Subject)
}

func TestParseJWT_CanonicalizesSubject(t *testing.T) {
	_, priv, sub := newKeypair(t)
	// Sign a token whose `sub` is uppercase hex. hex.DecodeString accepts it and
	// it verifies against the same key, but the returned user ID must be the
	// canonical lowercase form so callers can't split one key into two users.
	upper := strings.ToUpper(sub)
	token := mint(t, priv, validClaims(upper, testMethodAndPath, nil))

	claims, err := ParseJWT(token, testMethodAndPath, nil)
	require.NoError(t, err)
	assert.Equal(t, sub, claims.Subject)
	assert.Equal(t, claims.Subject, strings.ToLower(claims.Subject))
}

func TestParseJWT_WrongKey(t *testing.T) {
	pub1, _, sub1 := newKeypair(t)
	_, priv2, _ := newKeypair(t)
	require.NotEqual(t, pub1, priv2.Public())

	// Claims declare sub1, but the token is signed by priv2 → signature must not verify.
	token := mint(t, priv2, validClaims(sub1, testMethodAndPath, nil))

	_, err := ParseJWT(token, testMethodAndPath, nil)
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrUnauthorized)
}

func TestParseJWT_Tampered(t *testing.T) {
	_, priv, sub := newKeypair(t)
	token := mint(t, priv, validClaims(sub, testMethodAndPath, nil))

	// Flip a character in the payload segment.
	parts := strings.Split(token, ".")
	require.Len(t, parts, 3)
	if parts[1][0] == 'a' {
		parts[1] = "b" + parts[1][1:]
	} else {
		parts[1] = "a" + parts[1][1:]
	}
	tampered := strings.Join(parts, ".")

	_, err := ParseJWT(tampered, testMethodAndPath, nil)
	require.Error(t, err)
}

func TestParseJWT_Expired(t *testing.T) {
	_, priv, sub := newKeypair(t)
	c := validClaims(sub, testMethodAndPath, nil)
	// Well beyond any configured leeway so this stays an "expired" test
	// regardless of the default ClockSkewLeeway value.
	past := time.Now().Add(-1 * time.Hour)
	c.IssuedAt = jwtgo.NewNumericDate(past)
	c.ExpiresAt = jwtgo.NewNumericDate(past.Add(MaxTokenLifetime))
	token := mint(t, priv, c)

	_, err := ParseJWT(token, testMethodAndPath, nil)
	require.Error(t, err)
	var expiredErr *ExpiredTokenError
	assert.ErrorAs(t, err, &expiredErr)
}

func TestParseJWT_LeewayWithinSkew(t *testing.T) {
	_, priv, sub := newKeypair(t)
	c := validClaims(sub, testMethodAndPath, nil)
	// Expired only 3s ago — inside the default clock-skew leeway, so it should
	// still verify (this is the leeway doing its job on a lagging clock).
	exp := time.Now().Add(-3 * time.Second)
	c.IssuedAt = jwtgo.NewNumericDate(exp.Add(-MaxTokenLifetime))
	c.ExpiresAt = jwtgo.NewNumericDate(exp)
	token := mint(t, priv, c)

	_, err := ParseJWT(token, testMethodAndPath, nil)
	require.NoError(t, err)
}

func TestParseJWT_RejectsNonEdDSA(t *testing.T) {
	_, _, sub := newKeypair(t)
	c := validClaims(sub, testMethodAndPath, nil)
	// Sign with HMAC (alg=HS256) — an algorithm-confusion attempt.
	tok := jwtgo.NewWithClaims(jwtgo.SigningMethodHS256, c)
	token, err := tok.SignedString([]byte("attacker-symmetric-key"))
	require.NoError(t, err)

	_, err = ParseJWT(token, testMethodAndPath, nil)
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrUnauthorized)
}

func TestParseJWT_BodyHashMismatch(t *testing.T) {
	_, priv, sub := newKeypair(t)
	token := mint(t, priv, validClaims(sub, testMethodAndPath, []byte("signed-body")))

	_, err := ParseJWT(token, testMethodAndPath, []byte("different-body"))
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrUnauthorized)
}

func TestParseJWT_MethodAndPathMismatch(t *testing.T) {
	_, priv, sub := newKeypair(t)
	token := mint(t, priv, validClaims(sub, "GET /api/v1/a", nil))

	_, err := ParseJWT(token, "GET /api/v1/b", nil)
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrUnauthorized)
}

func TestParseJWT_BadSubjectEncoding(t *testing.T) {
	_, priv, _ := newKeypair(t)

	// Non-hex subject.
	token := mint(t, priv, validClaims("not-hex!!", testMethodAndPath, nil))
	_, err := ParseJWT(token, testMethodAndPath, nil)
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrUnauthorized)

	// Valid hex but wrong length for an Ed25519 key.
	token = mint(t, priv, validClaims(hex.EncodeToString([]byte("too-short")), testMethodAndPath, nil))
	_, err = ParseJWT(token, testMethodAndPath, nil)
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrUnauthorized)
}

func TestParseJWT_LifetimeTooLong(t *testing.T) {
	_, priv, sub := newKeypair(t)
	c := validClaims(sub, testMethodAndPath, nil)
	now := time.Now()
	c.IssuedAt = jwtgo.NewNumericDate(now)
	c.ExpiresAt = jwtgo.NewNumericDate(now.Add(1 * time.Hour)) // exp - iat well over the 15s cap
	token := mint(t, priv, c)

	_, err := ParseJWT(token, testMethodAndPath, nil)
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrUnauthorized)
}

// A token dated into the future beyond the clock-skew leeway must be rejected as
// bad timing — jwt/v5's WithLeeway alone does not reject a future iat, which
// would otherwise let a signer (iat=exp=now+lifetime+leeway) stretch the
// acceptance window past the intended ±skew.
func TestParseJWT_FutureIssuedAt(t *testing.T) {
	_, priv, sub := newKeypair(t)
	c := validClaims(sub, testMethodAndPath, nil)
	now := time.Now()
	// iat just past the skew window; keep exp within its own bound so the only
	// failing check is the new iat-skew check.
	c.IssuedAt = jwtgo.NewNumericDate(now.Add(ClockSkewLeeway + 2*time.Second))
	c.ExpiresAt = jwtgo.NewNumericDate(now.Add(ClockSkewLeeway + 2*time.Second))
	token := mint(t, priv, c)

	_, err := ParseJWT(token, testMethodAndPath, nil)
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrUnauthorized)
	// A fast clock is ReasonClockAhead, not the generic ReasonBadTiming: the
	// claims are well-formed, they just describe a future moment.
	assert.Equal(t, ReasonClockAhead, Reason(err))
}

// ReasonClockAhead is permitted in permissive mode, so it must never be reachable
// without a verified signature — otherwise anyone can mint the reason at will and
// drive both the served-200 path and the counter that gates the strict flip.
func TestParseJWT_FutureIssuedAtWithBadSignatureIsBadSignature(t *testing.T) {
	_, _, sub := newKeypair(t)
	_, otherPriv, _ := newKeypair(t)

	// Dated far past the leeway AND signed by a key that is not sub.
	token := mint(t, otherPriv, skewedClaims(sub, testMethodAndPath, nil, time.Hour))

	_, err := ParseJWT(token, testMethodAndPath, nil)
	require.Error(t, err)
	assert.Equal(t, ReasonBadSignature, Reason(err))
}

// The same invariant for the request-binding checks: a reason drawn from the
// claims must mean "a real key holder sent this", not "someone typed it".
func TestParseJWT_BadBodyHashWithBadSignatureIsBadSignature(t *testing.T) {
	_, _, sub := newKeypair(t)
	_, otherPriv, _ := newKeypair(t)

	token := mint(t, otherPriv, validClaims(sub, testMethodAndPath, []byte("signed")))

	_, err := ParseJWT(token, testMethodAndPath, []byte("different"))
	require.Error(t, err)
	assert.Equal(t, ReasonBadSignature, Reason(err))
}

// A future-dated nbf is a fast client clock, not a forgery. Reporting it as
// bad_signature 401s the user even in permissive and files the request under the
// counter operators read as "someone is forging tokens".
func TestParseJWT_FutureNotBeforeIsClockAhead(t *testing.T) {
	_, priv, sub := newKeypair(t)

	c := validClaims(sub, testMethodAndPath, nil)
	c.NotBefore = jwtgo.NewNumericDate(time.Now().Add(time.Hour))
	token := mint(t, priv, c)

	_, err := ParseJWT(token, testMethodAndPath, nil)
	require.Error(t, err)
	assert.Equal(t, ReasonClockAhead, Reason(err))
}

// A wrong clock does not free a token from the request it was signed for:
// permissive serves clock-skewed tokens, so an unbound one would be a reusable
// credential on routes that require a token.
func TestParseJWT_ClockSkewedTokenStillBoundToRequest(t *testing.T) {
	_, priv, sub := newKeypair(t)
	nbfAhead := validClaims(sub, testMethodAndPath, nil)
	nbfAhead.NotBefore = jwtgo.NewNumericDate(time.Now().Add(time.Hour))
	for name, c := range map[string]Claims{
		"expired":   skewedClaims(sub, testMethodAndPath, nil, -time.Hour),
		"iat ahead": skewedClaims(sub, testMethodAndPath, nil, time.Hour),
		"nbf ahead": nbfAhead,
	} {
		t.Run(name, func(t *testing.T) {
			token := mint(t, priv, c)
			_, err := ParseJWT(token, "POST /api/v1/swap/quotes", nil)
			assert.Equal(t, ReasonBadMethodPath, Reason(err))
			_, err = ParseJWT(token, testMethodAndPath, []byte(`{"other":"body"}`))
			assert.Equal(t, ReasonBadBodyHash, Reason(err))
		})
	}
}

// --- VerifyHTTPRequest ---

func newRequest(t *testing.T, method, target string, body []byte, bearer string) *http.Request {
	t.Helper()
	var r *http.Request
	if body == nil {
		r = httptest.NewRequest(method, target, nil)
	} else {
		r = httptest.NewRequest(method, target, bytes.NewReader(body))
	}
	if bearer != "" {
		r.Header.Set("Authorization", "Bearer "+bearer)
	}
	return r
}

func TestVerifyHTTPRequest_NoHeader(t *testing.T) {
	v := NewVerifier(ClockSkewLeeway)
	_, err := v.VerifyHTTPRequest(newRequest(t, http.MethodGet, "/api/v1/auth/whoami", nil, ""))
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrNoToken)
	// ErrNoToken must be distinguishable from a present-but-invalid token.
	assert.NotErrorIs(t, err, ErrUnauthorized)
}

func TestVerifyHTTPRequest_NonBearer(t *testing.T) {
	v := NewVerifier(ClockSkewLeeway)
	r := newRequest(t, http.MethodGet, "/api/v1/auth/whoami", nil, "")
	r.Header.Set("Authorization", "Basic abc123")
	_, err := v.VerifyHTTPRequest(r)
	assert.ErrorIs(t, err, ErrNoToken)
}

func TestVerifyHTTPRequest_EmptyBearerRejected(t *testing.T) {
	v := NewVerifier(ClockSkewLeeway)
	// A Bearer scheme with an empty/whitespace credential (or no credential at
	// all) is a present-but-invalid token: it must be rejected (401 in both
	// modes), not waved through as anonymous the way a missing token is.
	for _, header := range []string{"Bearer ", "Bearer", "Bearer    ", "bearer  "} {
		r := httptest.NewRequest(http.MethodGet, "/api/v1/auth/whoami", nil)
		r.Header.Set("Authorization", header)

		_, err := v.VerifyHTTPRequest(r)
		require.Error(t, err, "header %q", header)
		assert.ErrorIs(t, err, ErrUnauthorized, "header %q", header)
		assert.NotErrorIs(t, err, ErrNoToken, "header %q", header)
		assert.Equal(t, ReasonMalformed, Reason(err), "header %q", header)
	}
}

func TestVerifyHTTPRequest_Valid(t *testing.T) {
	_, priv, sub := newKeypair(t)
	body := []byte(`{"x":1}`)
	token := mint(t, priv, validClaims(sub, "POST /api/v1/thing", body))

	v := NewVerifier(ClockSkewLeeway)
	r := newRequest(t, http.MethodPost, "/api/v1/thing", body, token)

	identity, err := v.VerifyHTTPRequest(r)
	require.NoError(t, err)
	assert.Equal(t, sub, identity.SourceID)
	assert.Equal(t, "freighter-extension", identity.Issuer)
	// iat is exposed from the verified claims (second precision: NumericDate).
	assert.WithinDuration(t, time.Now(), identity.IssuedAt, 2*time.Second)

	// Body must remain readable by downstream handlers.
	got, err := readAll(r)
	require.NoError(t, err)
	assert.Equal(t, body, got)
}

// The body must also be reset when verification FAILS, not only on success.
//
// This became load-bearing when permissive mode started serving clock-skewed
// requests: middleware.Auth falls through to the handler after VerifyHTTPRequest
// returned an error, so a handler can now run on a request whose body the
// verifier already drained. It holds today only because readAndResetBody
// (verifier.go:68) runs BEFORE parseJWT (verifier.go:75) and swaps in a fresh
// reader unconditionally — an ordering that reads like an implementation detail.
//
// The refactor this guards against is a specific and tempting one: hoisting a
// cheap timing pre-check above the body read, to stop draining bodies for a
// population known to fail ~100% of the time. That would leave the handler
// reading io.EOF, and only for skewed-clock users — the population already
// labelled broken, which is exactly what would stop anyone from looking.
// TestVerifyHTTPRequest_Valid stays green through it, because on success timing
// passes and the body is read as before.
func TestVerifyHTTPRequest_ResetsBodyOnValidationFailure(t *testing.T) {
	_, priv, sub := newKeypair(t)
	body := []byte(`{"x":1}`)
	// Lagging clock well past the leeway: fails as expired, and methodAndPath /
	// bodyHash both still match so nothing else can be the reason.
	token := mint(t, priv, skewedClaims(sub, "POST /api/v1/thing", body, -(ClockSkewLeeway+time.Minute)))

	r := newRequest(t, http.MethodPost, "/api/v1/thing", body, token)
	_, err := NewVerifier(ClockSkewLeeway).VerifyHTTPRequest(r)
	require.Error(t, err)
	require.Equal(t, ReasonExpired, Reason(err))

	got, err := readAll(r)
	require.NoError(t, err)
	assert.Equal(t, body, got)
}

func TestVerifyHTTPRequest_BindsQueryString(t *testing.T) {
	_, priv, sub := newKeypair(t)
	// Token signed for the path including its query string.
	token := mint(t, priv, validClaims(sub, "GET /api/v1/thing?a=1", nil))

	v := NewVerifier(ClockSkewLeeway)
	// Same path, different query → methodAndPath mismatch → reject.
	_, err := v.VerifyHTTPRequest(newRequest(t, http.MethodGet, "/api/v1/thing?a=2", nil, token))
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrUnauthorized)
}

func TestVerifyHTTPRequest_CaseInsensitiveBearer(t *testing.T) {
	_, priv, sub := newKeypair(t)
	token := mint(t, priv, validClaims(sub, "GET /api/v1/auth/whoami", nil))

	v := NewVerifier(ClockSkewLeeway)
	r := newRequest(t, http.MethodGet, "/api/v1/auth/whoami", nil, "")
	// RFC 6750: the auth scheme is case-insensitive.
	r.Header.Set("Authorization", "bearer "+token)

	identity, err := v.VerifyHTTPRequest(r)
	require.NoError(t, err)
	assert.Equal(t, sub, identity.SourceID)
}

func TestVerifyHTTPRequest_LargeBodyNotTruncated(t *testing.T) {
	_, priv, sub := newKeypair(t)
	// Larger than the verifier's former 256KB default; the full body must be
	// hashed (no truncation), otherwise bodyHash would mismatch and 401.
	body := bytes.Repeat([]byte("x"), 300*1024)
	token := mint(t, priv, validClaims(sub, "POST /api/v1/thing", body))

	v := NewVerifier(ClockSkewLeeway)
	identity, err := v.VerifyHTTPRequest(newRequest(t, http.MethodPost, "/api/v1/thing", body, token))
	require.NoError(t, err)
	assert.Equal(t, sub, identity.SourceID)
}

func TestReason(t *testing.T) {
	_, priv, sub := newKeypair(t)
	_, otherPriv, _ := newKeypair(t)

	t.Run("malformed", func(t *testing.T) {
		_, err := ParseJWT("not-a-jwt", testMethodAndPath, nil)
		assert.Equal(t, ReasonMalformed, Reason(err))
	})
	t.Run("bad_body_hash", func(t *testing.T) {
		token := mint(t, priv, validClaims(sub, testMethodAndPath, []byte("signed")))
		_, err := ParseJWT(token, testMethodAndPath, []byte("different"))
		assert.Equal(t, ReasonBadBodyHash, Reason(err))
	})
	t.Run("bad_method_path", func(t *testing.T) {
		token := mint(t, priv, validClaims(sub, "GET /api/v1/a", nil))
		_, err := ParseJWT(token, "GET /api/v1/b", nil)
		assert.Equal(t, ReasonBadMethodPath, Reason(err))
	})
	t.Run("bad_timing", func(t *testing.T) {
		c := validClaims(sub, testMethodAndPath, nil)
		now := time.Now()
		c.IssuedAt = jwtgo.NewNumericDate(now)
		c.ExpiresAt = jwtgo.NewNumericDate(now.Add(time.Hour)) // lifetime far over the cap
		token := mint(t, priv, c)
		_, err := ParseJWT(token, testMethodAndPath, nil)
		assert.Equal(t, ReasonBadTiming, Reason(err))
	})
	t.Run("bad_subject", func(t *testing.T) {
		token := mint(t, priv, validClaims("not-hex!!", testMethodAndPath, nil))
		_, err := ParseJWT(token, testMethodAndPath, nil)
		assert.Equal(t, ReasonBadSubject, Reason(err))
	})
	t.Run("bad_signature", func(t *testing.T) {
		token := mint(t, otherPriv, validClaims(sub, testMethodAndPath, nil))
		_, err := ParseJWT(token, testMethodAndPath, nil)
		assert.Equal(t, ReasonBadSignature, Reason(err))
	})
	t.Run("expired", func(t *testing.T) {
		c := validClaims(sub, testMethodAndPath, nil)
		past := time.Now().Add(-time.Hour) // beyond any configured leeway
		c.IssuedAt = jwtgo.NewNumericDate(past)
		c.ExpiresAt = jwtgo.NewNumericDate(past.Add(MaxTokenLifetime))
		token := mint(t, priv, c)
		_, err := ParseJWT(token, testMethodAndPath, nil)
		assert.Equal(t, ReasonExpired, Reason(err))
	})
}

func TestContextRoundTrip(t *testing.T) {
	ctx := ContextWithSourceID(t.Context(), "deadbeef")
	id, ok := SourceIDFromContext(ctx)
	assert.True(t, ok)
	assert.Equal(t, "deadbeef", id)

	_, ok = SourceIDFromContext(t.Context())
	assert.False(t, ok)
}

func TestContextRoundTrip_IssuedAt(t *testing.T) {
	iat := time.Unix(1_700_000_000, 0)
	ctx := ContextWithIssuedAt(t.Context(), iat)
	got, ok := IssuedAtFromContext(ctx)
	assert.True(t, ok)
	assert.True(t, iat.Equal(got))

	_, ok = IssuedAtFromContext(t.Context())
	assert.False(t, ok)
}

// readAll drains the (possibly reset) request body.
func readAll(r *http.Request) ([]byte, error) {
	if r.Body == nil {
		return nil, nil
	}
	buf := new(bytes.Buffer)
	_, err := buf.ReadFrom(r.Body)
	return buf.Bytes(), err
}

// --- configurable clock-skew leeway (--auth-clock-skew-leeway) ---

// The verifier forwards its configured leeway into verification: a token past
// the default window is rejected by a default verifier but accepted by one built
// with a wide leeway. Guards the v.leeway -> parseJWT forwarding (verifier.go)
// against silent regression, since the other skew tests call parseJWT directly.
func TestVerifyHTTPRequest_UsesConfiguredLeeway(t *testing.T) {
	_, priv, sub := newKeypair(t)
	beyond := ClockSkewLeeway + time.Minute // past the default future bound
	token := mint(t, priv, skewedClaims(sub, "GET /api/v1/auth/whoami", nil, beyond))
	newReq := func() *http.Request {
		return newRequest(t, http.MethodGet, "/api/v1/auth/whoami", nil, token)
	}

	// Default verifier: token is outside the window -> rejected as clock_ahead.
	_, err := NewVerifier(ClockSkewLeeway).VerifyHTTPRequest(newReq())
	require.Error(t, err)
	assert.Equal(t, ReasonClockAhead, Reason(err))

	// Verifier built with a leeway wide enough to cover it -> accepted.
	id, err := NewVerifier(beyond + time.Minute).VerifyHTTPRequest(newReq())
	require.NoError(t, err)
	assert.Equal(t, sub, id.SourceID)
}

// A wider leeway accepts tokens the default leeway rejects on timing — both a
// fast clock (future iat -> clock_ahead) and a lagging clock (past exp -> expired).
func TestParseJWT_WideLeewayAcceptsClockSkew(t *testing.T) {
	_, priv, sub := newKeypair(t)
	// Skew each token just past the default leeway, then verify with a leeway
	// wide enough to cover it. Offsets are relative to ClockSkewLeeway so the
	// test holds regardless of the configured default.
	beyond := ClockSkewLeeway + time.Minute
	wide := ClockSkewLeeway + 3*time.Minute

	// Fast clock: iat past the default future bound -> clock_ahead by default...
	fast := mint(t, priv, skewedClaims(sub, testMethodAndPath, nil, beyond))
	_, err := ParseJWT(fast, testMethodAndPath, nil)
	require.Error(t, err)
	assert.Equal(t, ReasonClockAhead, Reason(err))
	// ...accepted with a wider leeway.
	claims, err := parseJWT(fast, testMethodAndPath, nil, wide)
	require.NoError(t, err)
	assert.Equal(t, sub, claims.Subject)

	// Lagging clock: exp past the default leeway -> expired by default...
	slow := mint(t, priv, skewedClaims(sub, testMethodAndPath, nil, -beyond))
	_, err = ParseJWT(slow, testMethodAndPath, nil)
	require.Error(t, err)
	assert.Equal(t, ReasonExpired, Reason(err))
	// ...accepted with a wider leeway.
	_, err = parseJWT(slow, testMethodAndPath, nil, wide)
	require.NoError(t, err)
}

// Security property: widening the leeway must NOT admit a bad-signature token,
// even when its timing is also skewed. A wider window only lets more tokens
// REACH signature verification; the signature check still gates access. Without
// this guarantee, "allow clock skew" would be a signature-bypass / impersonation.
func TestParseJWT_WideLeewayStillRejectsBadSignature(t *testing.T) {
	pub1, _, sub1 := newKeypair(t)
	_, priv2, _ := newKeypair(t)
	require.NotEqual(t, pub1, priv2.Public())

	// Claims declare sub1 (the victim) with a fast-clock timestamp, but the token
	// is signed by an attacker key. A generous leeway passes the timing gate, so
	// this isolates the post-timing signature check.
	token := mint(t, priv2, skewedClaims(sub1, testMethodAndPath, nil, 2*time.Minute))
	_, err := parseJWT(token, testMethodAndPath, nil, 5*time.Minute)
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrUnauthorized)
	assert.Equal(t, ReasonBadSignature, Reason(err))
}

// Non-clock invalidity (request-binding mismatch) is still rejected regardless
// of how wide the leeway is.
func TestParseJWT_WideLeewayStillRejectsBadBinding(t *testing.T) {
	_, priv, sub := newKeypair(t)
	token := mint(t, priv, skewedClaims(sub, "GET /api/v1/a", nil, 2*time.Minute))
	_, err := parseJWT(token, "GET /api/v1/b", nil, 5*time.Minute) // path differs
	require.Error(t, err)
	assert.Equal(t, ReasonBadMethodPath, Reason(err))
}

// The exported ParseJWT wrapper applies the default leeway, so behavior for
// existing callers is unchanged.
func TestParseJWT_DefaultWrapperUsesDefaultLeeway(t *testing.T) {
	_, priv, sub := newKeypair(t)
	// Just inside the default window is accepted...
	ok := mint(t, priv, skewedClaims(sub, testMethodAndPath, nil, 3*time.Second))
	_, err := ParseJWT(ok, testMethodAndPath, nil)
	require.NoError(t, err)
	// ...just outside it is not.
	bad := mint(t, priv, skewedClaims(sub, testMethodAndPath, nil, ClockSkewLeeway+2*time.Second))
	_, err = ParseJWT(bad, testMethodAndPath, nil)
	require.Error(t, err)
	assert.Equal(t, ReasonClockAhead, Reason(err))
}
