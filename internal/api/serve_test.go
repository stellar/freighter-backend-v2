package api

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stellar/go-stellar-sdk/txnbuild"
	"github.com/stellar/go-stellar-sdk/xdr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/stellar/freighter-backend-v2/internal/api/handlers"
	"github.com/stellar/freighter-backend-v2/internal/auth"
	"github.com/stellar/freighter-backend-v2/internal/auth/authtest"
	"github.com/stellar/freighter-backend-v2/internal/config"
	"github.com/stellar/freighter-backend-v2/internal/metrics"
	"github.com/stellar/freighter-backend-v2/internal/types"
)

// testCfg returns the standard handler-test config, varying only the auth mode.
// Most initHandlers tests differ from each other only in AuthMode, so they share
// this literal rather than each rebuilding it inline.
func testCfg(authMode string) *config.Config {
	return &config.Config{AppConfig: config.AppConfig{
		ProtocolsConfigPath:        "testdata/protocols.json",
		AccountHistoryDefaultLimit: 20,
		AccountHistoryMaxLimit:     100,
		AuthMode:                   authMode,
		// Mirrors the --wallet-backend-routes-enabled default (true). Without this the
		// zero-value false would leave the balances and account-history routes
		// unregistered, and AllUserFacingRoutesGatedInStrict — which probes every
		// gated route in routes() for a 401 — would see a 404 and fail in a way that
		// looks like an auth regression. Tests that want the off state set it false
		// explicitly (see WalletBackendRoutesDisabledNotRegistered).
		WalletBackendRoutesEnabled: true,
	}}
}

// wildcardSegment matches a ServeMux path wildcard like {address} so tests can
// substitute a concrete segment when probing a route pattern.
var wildcardSegment = regexp.MustCompile(`\{[^}]+\}`)

// newTestAPIServer builds a fully-initialized ApiServer for handler-level tests
// (registry, metrics, and resolved auth mode), mirroring what Start() sets up so
// initHandlers can rely on the same non-nil invariants as production.
func newTestAPIServer(t *testing.T, cfg *config.Config) *ApiServer {
	t.Helper()
	reg := prometheus.NewRegistry()
	mode, err := auth.ParseMode(cfg.AppConfig.AuthMode)
	require.NoError(t, err)
	return &ApiServer{
		cfg:        cfg,
		registry:   reg,
		appMetrics: metrics.NewMetrics(reg),
		authMode:   mode,
	}
}

// The cross-chain handler deadline must end before the server's write
// deadline, or a 504 upstream_timeout cannot reach the client.
func TestCrossChainDepositTimeoutLeavesTimeToWriteError(t *testing.T) {
	assert.LessOrEqual(t, handlers.CrossChainDepositContextTimeout, DefaultWriteTimeout-2*time.Second)
}

func TestNewApiServer(t *testing.T) {
	cfg := &config.Config{}
	s := NewApiServer(cfg)
	require.NotNil(t, s)
	assert.Equal(t, cfg, s.cfg)
}

func TestApiServer_initServices_RequiresAPIKey(t *testing.T) {
	s := &ApiServer{
		cfg:        &config.Config{},
		appMetrics: metrics.NewMetrics(prometheus.NewRegistry()),
	}
	err := s.initServices()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "STELLAR_EXPERT_API_KEY")
}

func TestApiServer_initServices_AcceptsAPIKey(t *testing.T) {
	// Minimal but valid config: WalletBackendBalanceConcurrency must be > 0
	// because NewWalletBackendService rejects non-positive values to avoid
	// errgroup.SetLimit(0)/(-1) surprises.
	s := &ApiServer{
		cfg: &config.Config{
			PricesConfig: config.PricesConfig{StellarExpertAPIKey: "test-key"},
			AppConfig:    config.AppConfig{WalletBackendBalanceConcurrency: 10},
		},
		appMetrics: metrics.NewMetrics(prometheus.NewRegistry()),
	}
	err := s.initServices()
	assert.NoError(t, err)
}

func TestApiServer_initServices_RejectsNonPositiveBalanceConcurrency(t *testing.T) {
	for _, n := range []int{0, -1} {
		s := &ApiServer{
			cfg: &config.Config{
				PricesConfig: config.PricesConfig{StellarExpertAPIKey: "test-key"},
				AppConfig:    config.AppConfig{WalletBackendBalanceConcurrency: n},
			},
			appMetrics: metrics.NewMetrics(prometheus.NewRegistry()),
		}
		err := s.initServices()
		require.Error(t, err, "expected error for WalletBackendBalanceConcurrency=%d", n)
		assert.Contains(t, err.Error(), "maxBalanceConcurrency")
	}
}

func TestApiServer_initHandlers(t *testing.T) {
	s := newTestAPIServer(t, testCfg("permissive"))
	mux, err := s.initHandlers()
	require.NoError(t, err)
	require.NotNil(t, mux)
	handler, pattern := mux.Handler(&http.Request{Method: "GET", URL: mustParseURL("/api/v1/ping")})
	assert.NotNil(t, handler)
	assert.Contains(t, pattern, "/api/v1/ping")
	healthHandler := handlers.NewHealthHandler()
	assert.IsType(t, handlers.CustomHandler(healthHandler.CheckHealth), handler, "returned handler should be the health check handler")
}

func TestApiServer_initHandlers_DoesNotServeMetrics(t *testing.T) {
	s := newTestAPIServer(t, testCfg("permissive"))
	mux, err := s.initHandlers()
	require.NoError(t, err)

	req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusNotFound, rec.Code, "/metrics must not be reachable on the public API mux")
}

func TestApiServer_initMetricsHandler(t *testing.T) {
	reg := prometheus.NewRegistry()
	reg.MustRegister(collectors.NewGoCollector())
	s := &ApiServer{cfg: &config.Config{}, registry: reg}

	handler := s.initMetricsHandler()
	require.NotNil(t, handler)

	req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Contains(t, rec.Body.String(), "# HELP go_")
}

func TestApiServer_initMetricsHandler_RejectsOtherPaths(t *testing.T) {
	s := &ApiServer{cfg: &config.Config{}, registry: prometheus.NewRegistry()}
	handler := s.initMetricsHandler()

	req := httptest.NewRequest(http.MethodGet, "/api/v1/ping", nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusNotFound, rec.Code, "metrics server must only expose /metrics")
}

func TestApiServer_initMiddleware(t *testing.T) {
	s := &ApiServer{
		cfg:        &config.Config{},
		appMetrics: metrics.NewMetrics(prometheus.NewRegistry()),
	}
	mux := http.NewServeMux()
	h := s.initMiddleware(mux)
	require.NotNil(t, h)
}

func TestApiServer_initHandlers_RegistersAccountHistoryRoutes(t *testing.T) {
	s := newTestAPIServer(t, testCfg("permissive"))
	mux, err := s.initHandlers()
	require.NoError(t, err)
	require.NotNil(t, mux)

	path := "/api/v1/accounts/GBTYAFHGNZSTE4VBWZYAGB3SRGJEPTI5I4Y22KZ4JTVAN56LESB6JZOF/transactions"
	handler, pattern := mux.Handler(&http.Request{Method: "GET", URL: mustParseURL(path)})
	assert.NotNil(t, handler, "no handler registered for %s", path)
	assert.NotEmpty(t, pattern, "no pattern matched for %s", path)
}

// walletBackendRoutes is every route gated by --wallet-backend-routes-enabled.
// Both tests below iterate it, so adding a third wallet-backend-fronted route
// extends the on/off coverage by one line here rather than being silently missed.
// The {address} wildcard is pre-substituted: auth and registration both run before
// path-parameter validation, so any non-empty segment reaches the assertion.
var walletBackendRoutes = []struct {
	name   string
	method string
	path   string
}{
	{"balances", http.MethodPost, "/api/v1/accounts/balances"},
	{"account-history", http.MethodGet, "/api/v1/accounts/GBTYAFHGNZSTE4VBWZYAGB3SRGJEPTI5I4Y22KZ4JTVAN56LESB6JZOF/transactions"},
}

// TestApiServer_initHandlers_WalletBackendRoutesDisabledNotRegistered pins the off
// state of the toggle: with the flag false each route is absent from the mux
// entirely, so its path 404s exactly as an unknown path would. Asserting on the
// status (rather than that mux.Handler returns nil) is what a caller actually
// observes, and it distinguishes non-registration from a registered-but-short-
// circuiting route, which would answer 500/503 here instead. Each of these patterns
// is registered under a single method, so an unregistered one yields 404 rather than
// 405 — ServeMux only reports 405 when the same pattern exists under another method.
func TestApiServer_initHandlers_WalletBackendRoutesDisabledNotRegistered(t *testing.T) {
	cfg := testCfg("permissive")
	cfg.AppConfig.WalletBackendRoutesEnabled = false

	mux, err := newTestAPIServer(t, cfg).initHandlers()
	require.NoError(t, err)

	for _, rt := range walletBackendRoutes {
		t.Run(rt.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, httptest.NewRequest(rt.method, rt.path, nil))
			assert.Equal(t, http.StatusNotFound, rec.Code,
				"a disabled %s route must 404 without reaching a handler", rt.name)
		})
	}
}

// TestApiServer_initHandlers_WalletBackendRoutesEnabledStayGated guards the on state
// against the toggle silently becoming an auth bypass: enabling these routes must
// register them AND keep them wrapped in Auth. In strict mode Auth rejects an
// anonymous request with 401 before the handler runs, so no wallet-backend stub is
// needed — the nil service left by newTestAPIServer is never reached. A 404 here
// would mean the flag failed to register the route; a 200 or 500 would mean it
// registered bare, skipping auth.
func TestApiServer_initHandlers_WalletBackendRoutesEnabledStayGated(t *testing.T) {
	cfg := testCfg("strict")
	cfg.AppConfig.WalletBackendRoutesEnabled = true

	mux, err := newTestAPIServer(t, cfg).initHandlers()
	require.NoError(t, err)

	for _, rt := range walletBackendRoutes {
		t.Run(rt.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, httptest.NewRequest(rt.method, rt.path, nil))
			assert.Equal(t, http.StatusUnauthorized, rec.Code,
				"an enabled %s route must be registered and still auth-gated", rt.name)
		})
	}
}

// TestApiServer_initHandlers_WalletBackendRoutesGatedTogether pins the "one flag,
// both routes" decision. The two share a dependency and a failure mode, so a change
// that gated only one — leaving the other publicly 500ing in prd, which is the exact
// bug this flag exists to close — would otherwise pass every test above.
func TestApiServer_initHandlers_WalletBackendRoutesGatedTogether(t *testing.T) {
	cfg := testCfg("permissive")
	cfg.AppConfig.WalletBackendRoutesEnabled = false

	s := newTestAPIServer(t, cfg)
	rts, err := s.routes()
	require.NoError(t, err)

	disabled := map[string]bool{}
	for _, rt := range rts {
		if !rt.enabled {
			disabled[rt.method+" "+rt.pattern] = true
		}
	}

	assert.Equal(t, map[string]bool{
		"POST /api/v1/accounts/balances":              true,
		"GET /api/v1/accounts/{address}/transactions": true,
	}, disabled, "exactly the wallet-backend-fronted routes must be disabled by the flag")
}

func TestApiServer_initHandlers_WhoamiRouteRespectsAuthMode(t *testing.T) {
	// Permissive: an unauthenticated request passes through.
	mux, err := newTestAPIServer(t, testCfg("permissive")).initHandlers()
	require.NoError(t, err)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/auth/whoami", nil))
	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Contains(t, rec.Body.String(), "\"authenticated\":false")

	// Strict: an unauthenticated request is rejected.
	mux, err = newTestAPIServer(t, testCfg("strict")).initHandlers()
	require.NoError(t, err)
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/auth/whoami", nil))
	assert.Equal(t, http.StatusUnauthorized, rec.Code)
}

func TestApiServer_initHandlers_ReturnsErrorOnInvalidConfig(t *testing.T) {
	// Zero AccountHistoryDefaultLimit makes the constructor fail.
	cfg := &config.Config{AppConfig: config.AppConfig{
		ProtocolsConfigPath: "testdata/protocols.json",
		AuthMode:            "permissive",
	}}
	s := newTestAPIServer(t, cfg)
	mux, err := s.initHandlers()
	require.Error(t, err)
	assert.Nil(t, mux)
	assert.Contains(t, err.Error(), "init account-history handler")
}

func TestApiServer_initHandlers_UserFacingRoutesRespectAuthMode(t *testing.T) {
	// feature-flags is a dependency-free user-facing GET that returns 200 with no
	// file or service, so it isolates auth behavior from handler dependencies.

	// Permissive: an anonymous request to a user-facing route passes through.
	mux, err := newTestAPIServer(t, testCfg("permissive")).initHandlers()
	require.NoError(t, err)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/feature-flags", nil))
	assert.Equal(t, http.StatusOK, rec.Code, "permissive: anonymous must pass")

	// Permissive: an invalid token that is not a CLOCK failure is still rejected
	// on that route. (Only expired and clock_ahead pass through anonymously in
	// permissive; that fall-through is covered in the middleware truth table.
	// "not-a-real-token" is `malformed`, so it stays a 401 here.)
	rec = httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/feature-flags", nil)
	req.Header.Set("Authorization", "Bearer not-a-real-token")
	mux.ServeHTTP(rec, req)
	assert.Equal(t, http.StatusUnauthorized, rec.Code, "permissive: malformed token must 401")

	// Strict: an anonymous request to a previously-open route is rejected.
	mux, err = newTestAPIServer(t, testCfg("strict")).initHandlers()
	require.NoError(t, err)
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/feature-flags", nil))
	assert.Equal(t, http.StatusUnauthorized, rec.Code, "strict: anonymous must 401")
}

func mustParseURL(path string) *url.URL {
	u, err := url.Parse(path)
	if err != nil {
		panic(err)
	}
	return u
}

// stubRPCService is a no-network RPCService double so /rpc-health can be invoked
// in tests without a live RPC endpoint. Only GetHealth is used by CheckRPCHealth.
type stubRPCService struct{}

func (stubRPCService) Name() string { return "stub-rpc" }

func (stubRPCService) GetHealth(ctx context.Context, network string) (types.GetHealthResponse, error) {
	return types.GetHealthResponse{Status: types.StatusHealthy}, nil
}

func (stubRPCService) SimulateTx(ctx context.Context, tx *txnbuild.Transaction, network string) (types.SimulateTransactionResponse, error) {
	return nil, nil
}

func (stubRPCService) SimulateInvocation(ctx context.Context, contractId xdr.ScAddress, sourceAccount *txnbuild.SimpleAccount, functionName xdr.ScSymbol, params []xdr.ScVal, timeout txnbuild.TimeBounds, network string) (types.SimulateTransactionResponse, error) {
	return nil, nil
}

func (stubRPCService) GetLedgerEntries(ctx context.Context, keys []string, network string) ([]types.LedgerEntryMap, error) {
	return nil, nil
}

func (stubRPCService) GetLedgerEntriesXDR(ctx context.Context, keys []string, network string) (map[string]string, error) {
	return nil, nil
}

func TestApiServer_initHandlers_HealthRoutesAnonymousInStrict(t *testing.T) {
	s := newTestAPIServer(t, testCfg("strict"))
	s.rpcService = stubRPCService{} // so /rpc-health can be invoked without a live RPC

	mux, err := s.initHandlers()
	require.NoError(t, err)

	for _, path := range []string{"/api/v1/ping", "/api/v1/db-health", "/api/v1/rpc-health"} {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		assert.NotEqual(t, http.StatusUnauthorized, rec.Code,
			"%s must stay anonymous (no 401) even in strict mode", path)
		assert.Equal(t, http.StatusOK, rec.Code, "%s should return 200", path)
	}
}

// mintAPIToken mints a valid, full-lifetime GET token via the shared authtest
// helper, so this package and middleware can't drift on the claims format.
func mintAPIToken(t *testing.T, priv ed25519.PrivateKey, sub, methodAndPath string) string {
	t.Helper()
	return authtest.MintToken(t, priv, sub, methodAndPath, auth.MaxTokenLifetime, time.Now(), nil)
}

func TestApiServer_initHandlers_ValidTokenPopulatesWhoami(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	sub := hex.EncodeToString(pub)

	mux, err := newTestAPIServer(t, testCfg("permissive")).initHandlers()
	require.NoError(t, err)

	req := httptest.NewRequest(http.MethodGet, "/api/v1/auth/whoami", nil)
	req.Header.Set("Authorization", "Bearer "+mintAPIToken(t, priv, sub, "GET /api/v1/auth/whoami"))
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)

	require.Equal(t, http.StatusOK, rec.Code)
	assert.Contains(t, rec.Body.String(), "\"authenticated\":true")
	assert.Contains(t, rec.Body.String(), sub)
}

func TestApiServer_authenticatedRequestKeepsRouteMetricLabel(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	sub := hex.EncodeToString(pub)

	s := newTestAPIServer(t, testCfg("permissive"))
	mux, err := s.initHandlers()
	require.NoError(t, err)
	assembled := s.initMiddleware(mux) // full chain incl. Metrics, so r.Pattern is exercised

	req := httptest.NewRequest(http.MethodGet, "/api/v1/feature-flags", nil)
	req.Header.Set("Authorization", "Bearer "+mintAPIToken(t, priv, sub, "GET /api/v1/feature-flags"))
	rec := httptest.NewRecorder()
	assembled.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code)

	// The authenticated request must be metered under its real route pattern,
	// not "unknown" (which is what a pre-routing context fork would have caused).
	got := testutil.ToFloat64(s.appMetrics.HTTP.RequestsTotal.WithLabelValues("GET /api/v1/feature-flags", "GET", "200"))
	assert.Equal(t, float64(1), got, "authed request should be counted under its route pattern")
	unknown := testutil.ToFloat64(s.appMetrics.HTTP.RequestsTotal.WithLabelValues("unknown", "GET", "200"))
	assert.Equal(t, float64(0), unknown, "authed request must not collapse to the unknown handler label")
}

// TestApiServer_initHandlers_AllUserFacingRoutesGatedInStrict guards the full set
// of user-facing routes against one being added (or left) without the Auth wrapper
// — a silent fail-open. It derives its coverage from routes() (the same table
// initHandlers registers from), so a NEW gated route is probed automatically, and
// a route added with gated=false is a visible, reviewable decision sitting next to
// the health probes rather than an invisible omission a hand-maintained list here
// would miss. In strict mode Auth rejects an anonymous request with 401 BEFORE the
// handler runs, so this needs no service stubs: the nil services left by
// newTestAPIServer are never reached. A route registered bare would instead reach
// its handler (returning 200/404, or panicking on a nil service) and fail this
// assertion. Health probes (gated=false) are covered separately by
// TestApiServer_initHandlers_HealthRoutesAnonymousInStrict.
func TestApiServer_initHandlers_AllUserFacingRoutesGatedInStrict(t *testing.T) {
	s := newTestAPIServer(t, testCfg("strict"))
	mux, err := s.initHandlers()
	require.NoError(t, err)

	rts, err := s.routes()
	require.NoError(t, err)

	gated := 0
	for _, rt := range rts {
		if !rt.gated {
			continue // health probes are covered by HealthRoutesAnonymousInStrict
		}
		gated++
		// Substitute a concrete value for any {wildcard} segment so the request
		// matches the pattern. Auth runs before path-parameter validation, so any
		// non-empty segment is enough to reach the 401.
		path := wildcardSegment.ReplaceAllString(rt.pattern, "probe")
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(rt.method, path, nil))
		// Deliberately NOT skipping enabled=false routes: skipping would silently
		// drop a route from this guard's coverage the moment someone disabled it in
		// testCfg. A disabled route shows up here as a 404 instead of a 401, so the
		// message names that case explicitly rather than leaving a confusing
		// "must run the auth middleware" failure on a route that was never registered.
		assert.Equal(t, http.StatusUnauthorized, rec.Code,
			"%s %s must run the auth middleware (401 for anonymous in strict); a 404 here means the route is not registered at all — check its enabled flag in routes() and WalletBackendRoutesEnabled in testCfg",
			rt.method, rt.pattern)
	}
	require.Positive(t, gated, "expected routes() to contain at least one gated route")
}

// TestApiServer_initHandlers_RequireAuthRoutesRejectAnonymousInBothModes proves
// that every route declaring requireAuth in routes() runs auth.Required
// REGARDLESS of the global --auth-mode. Production runs permissive, where the
// shared gate serves anonymous requests and tolerates wrong-clock tokens; a
// route that writes user-scoped data must do neither. Two probes per mode:
//
//   - no token at all: permissive would fall through anonymously, Required 401s;
//   - an expired (signature-valid) token: permissive would serve it anonymously
//     as a wrong-clock client, Required 401s.
//
// Either probe passing under permissive would mean the route picked up the
// shared gate instead of its own. The test also pins that the table contains the
// link route with requireAuth and that requireAuth implies gated, so the
// strict-mode guard above keeps covering it too.
func TestApiServer_initHandlers_RequireAuthRoutesRejectAnonymousInBothModes(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	sub := hex.EncodeToString(pub)

	for _, mode := range []string{"permissive", "strict"} {
		t.Run(mode, func(t *testing.T) {
			s := newTestAPIServer(t, testCfg(mode))
			mux, err := s.initHandlers()
			require.NoError(t, err)
			rts, err := s.routes()
			require.NoError(t, err)

			var covered []string
			for _, rt := range rts {
				if !rt.requireAuth {
					continue
				}
				assert.True(t, rt.gated, "%s %s: requireAuth must imply gated", rt.method, rt.pattern)
				assert.True(t, rt.enabled, "%s %s: a requireAuth route must be registered for this guard to probe it", rt.method, rt.pattern)
				covered = append(covered, rt.method+" "+rt.pattern)
				path := wildcardSegment.ReplaceAllString(rt.pattern, "probe")

				rec := httptest.NewRecorder()
				mux.ServeHTTP(rec, httptest.NewRequest(rt.method, path, nil))
				assert.Equal(t, http.StatusUnauthorized, rec.Code,
					"%s %s: anonymous must 401 under %s", rt.method, rt.pattern, mode)

				// Expired by far more than the leeway, signed by a real key: the
				// shared permissive gate would serve this anonymously.
				expired := authtest.MintToken(t, priv, sub, rt.method+" "+path, auth.MaxTokenLifetime,
					time.Now().Add(-24*time.Hour), nil)
				req := httptest.NewRequest(rt.method, path, nil)
				req.Header.Set("Authorization", "Bearer "+expired)
				rec = httptest.NewRecorder()
				mux.ServeHTTP(rec, req)
				assert.Equal(t, http.StatusUnauthorized, rec.Code,
					"%s %s: an expired token must 401 under %s (permissive fall-through must not apply)", rt.method, rt.pattern, mode)
			}
			assert.Contains(t, covered, "POST /api/v1/user/link", "the link route must declare requireAuth")
			assert.Contains(t, covered, "GET /api/v1/user", "the user route must declare requireAuth")
		})
	}
}

// A valid token reaches the link handler under permissive: the Required wrap
// rejects the anonymous and wrong-clock cases above, not authenticated ones.
// With no database in the test server the handler answers 503, which is past
// the auth gate and proves the request was served by the handler itself.
func TestApiServer_initHandlers_UserLinkValidTokenReachesHandler(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	sub := hex.EncodeToString(pub)

	mux, err := newTestAPIServer(t, testCfg("permissive")).initHandlers()
	require.NoError(t, err)

	// The body must hash into the token; its consent is irrelevant here because
	// the DB-disabled check runs after validation only when the consents verify,
	// so sign a real one.
	iat := time.Now()
	sig := ed25519.Sign(priv, auth.LinkConsentMessage(sub, auth.SourceKindPhrase, sub, iat))
	body := []byte(`{"sources":[{"id":"` + sub + `","kind":"phrase","sig":"` + base64.StdEncoding.EncodeToString(sig) + `"}]}`)
	token := authtest.MintToken(t, priv, sub, "POST /api/v1/user/link", auth.MaxTokenLifetime, iat, body)

	req := httptest.NewRequest(http.MethodPost, "/api/v1/user/link", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	assert.Equal(t, http.StatusServiceUnavailable, rec.Code, "past auth, into the handler, which has no DB: %s", rec.Body.String())
}

// A valid token reaches the user handler under permissive, same as for link:
// the Required wrap rejects anonymous and wrong-clock callers, not
// authenticated ones. With no database in the test server the handler answers
// 503, which is past the auth gate and proves the handler itself served it.
func TestApiServer_initHandlers_UserValidTokenReachesHandler(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	sub := hex.EncodeToString(pub)

	mux, err := newTestAPIServer(t, testCfg("permissive")).initHandlers()
	require.NoError(t, err)

	req := httptest.NewRequest(http.MethodGet, "/api/v1/user", nil)
	req.Header.Set("Authorization", "Bearer "+mintAPIToken(t, priv, sub, "GET /api/v1/user"))
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	assert.Equal(t, http.StatusServiceUnavailable, rec.Code, "past auth, into the handler, which has no DB: %s", rec.Body.String())
}

// The DB-backed handlers' budgets must leave room under the server's write
// timeout: WriteTimeout does not cancel a handler, so work that outlives it
// would finish (or commit) after the response can no longer be written.
func TestApiServer_DBRequestTimeoutsFitWriteTimeout(t *testing.T) {
	for name, timeout := range map[string]time.Duration{
		"handlers.LinkRequestTimeout": handlers.LinkRequestTimeout,
		"handlers.UserRequestTimeout": handlers.UserRequestTimeout,
	} {
		assert.Less(t, timeout, DefaultWriteTimeout,
			"%s must stay under DefaultWriteTimeout with room to write the response", name)
	}
}

// The swap routes spend a rate-limited LI.FI key, so they reject anonymous
// requests even while --auth-mode is permissive. A correctly signed token from
// a device with a wrong clock still gets through, as on every other route.
func TestApiServer_initHandlers_SwapRoutesRequireTokenInPermissive(t *testing.T) {
	s := newTestAPIServer(t, testCfg("permissive"))
	mux, err := s.initHandlers()
	require.NoError(t, err)
	pub, priv, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	sub := hex.EncodeToString(pub)

	for _, path := range []string{"/api/v1/swap/quotes", "/api/v1/swap/tx"} {
		send := func(authz string) int {
			req := httptest.NewRequest(http.MethodPost, path, strings.NewReader("{}"))
			if authz != "" {
				req.Header.Set("Authorization", authz)
			}
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, req)
			return rec.Code
		}
		assert.Equal(t, http.StatusUnauthorized, send(""), path+" no token")
		assert.Equal(t, http.StatusUnauthorized, send("Basic dXNlcjpwdw=="), path+" non-bearer scheme")
		assert.Equal(t, http.StatusUnauthorized, send("Bearer not-a-jwt"), path+" invalid bearer token")
		skewed := authtest.MintToken(t, priv, sub, "POST "+path, auth.MaxTokenLifetime, time.Now().Add(-time.Hour), []byte("{}"))
		// 400: past auth, rejected for the empty body.
		assert.Equal(t, http.StatusBadRequest, send("Bearer "+skewed), path+" clock-skewed token")
		stale := authtest.MintToken(t, priv, sub, "GET /api/v1/protocols", auth.MaxTokenLifetime, time.Now().Add(-time.Hour), nil)
		assert.Equal(t, http.StatusUnauthorized, send("Bearer "+stale), path+" clock-skewed token signed for another request")
	}

	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/auth/whoami", nil))
	assert.Equal(t, http.StatusOK, rec.Code, "other gated routes stay anonymous-friendly in permissive")
}

// The asset search is wired end to end from config: a cap set by flag reaches
// the upstream call (not the service's own default), with our key, and the
// route answers anonymous callers in permissive mode like its siblings.
func TestApiServer_AssetSearchRouteIsWiredFromConfig(t *testing.T) {
	var gotPath, gotLimit, gotAuth string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotLimit = r.URL.Query().Get("limit")
		gotAuth = r.Header.Get("Authorization")
		_, _ = w.Write([]byte(`{"_embedded":{"records":[]}}`))
	}))
	t.Cleanup(upstream.Close)

	cfg := testCfg("permissive")
	cfg.AppConfig.WalletBackendBalanceConcurrency = 10
	cfg.PricesConfig = config.PricesConfig{
		StellarExpertAPIKey:    "test-key",
		StellarExpertPubnetURL: upstream.URL + "/explorer/public",
	}
	cfg.AssetSearchConfig = config.AssetSearchConfig{CacheTTLSeconds: 60, MaxLimit: 25}
	// There is no Redis here, so the cache read and write each fail after
	// go-redis's own retries (about 2s apiece): that is this test's runtime.
	// A cache that cannot be reached only costs the cache, so the request
	// still succeeds; the service tests cover the cache itself.
	s := newTestAPIServer(t, cfg)
	require.NoError(t, s.initServices())
	mux, err := s.initHandlers()
	require.NoError(t, err)

	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/assets/search?network=PUBLIC&sort=volume7d&limit=500", nil))

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.JSONEq(t, `{"data":{"_embedded":{"records":[]}}}`, rec.Body.String())
	assert.Equal(t, "/explorer/public/asset", gotPath)
	assert.Equal(t, "25", gotLimit, "--asset-search-max-limit must reach the service")
	assert.Equal(t, "Bearer test-key", gotAuth)
}

// The cross-chain chains list is public (D2); the address and deposits routes
// act on an account and sit behind the global auth mode like other user routes.
// All three are always registered: an unconfigured network answers 404 from
// the handler instead.
func TestRoutes_CrossChainGating(t *testing.T) {
	rts, err := newTestAPIServer(t, testCfg("strict")).routes()
	require.NoError(t, err)

	want := map[string]bool{
		"GET /api/v1/cross-chain-deposit/chains":                      false,
		"POST /api/v1/cross-chain-deposit/addresses":                  true,
		"GET /api/v1/cross-chain-deposit/accounts/{account}/address":  true,
		"GET /api/v1/cross-chain-deposit/accounts/{account}/deposits": true,
	}
	for _, rt := range rts {
		key := rt.method + " " + rt.pattern
		gated, ok := want[key]
		if !ok {
			continue
		}
		assert.Equal(t, gated, rt.gated, "%s gated", key)
		assert.True(t, rt.enabled, "%s enabled", key)
		delete(want, key)
	}
	assert.Empty(t, want, "routes missing from routes()")
}
