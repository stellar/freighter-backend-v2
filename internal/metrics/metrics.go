// ABOUTME: Defines all Prometheus metric collectors and the Record helper for the Freighter backend.
// ABOUTME: Groups HTTP request metrics and external service call metrics into a single Metrics struct.
package metrics

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"

	"github.com/creachadair/jrpc2"
	"github.com/prometheus/client_golang/prometheus"

	"github.com/stellar/freighter-backend-v2/internal/types"
)

// sanitizeNetwork buckets any value that is not one of the finite, supported
// networks into a single "unknown" label. The network label flows into
// Prometheus metric vectors, which retain a time series per unique label value
// for the lifetime of the process. Bucketing here caps the cardinality of the
// network label so a caller-controlled value can never cause unbounded series
// (and thus unbounded memory) growth, independent of any handler-level
// validation.
func sanitizeNetwork(network string) string {
	switch network {
	case types.PUBLIC, types.TESTNET, types.FUTURENET:
		return network
	default:
		return "unknown"
	}
}

// UpstreamError represents an error from an upstream service that should be
// classified with a specific kind and optional error code for metric labels.
type UpstreamError struct {
	Kind string // "simulation_error", "graphql_error", "http_error"
	Code int    // optional: HTTP status code, 0 if not applicable
	Err  error
}

func (e *UpstreamError) Error() string {
	if e.Code != 0 {
		return fmt.Sprintf("%s (code %d): %v", e.Kind, e.Code, e.Err)
	}
	return fmt.Sprintf("%s: %v", e.Kind, e.Err)
}

func (e *UpstreamError) Unwrap() error { return e.Err }

// Metrics groups all Prometheus metrics. Must be created via NewMetrics.
type Metrics struct {
	HTTP       *HTTP
	Service    *Service
	Auth       *Auth
	Prices     *Prices
	UserLink   *UserLink
	Swap       *Swap
	CrossChain *CrossChain
}

// NewMetrics creates and registers all application metrics with the given registerer.
func NewMetrics(reg prometheus.Registerer) *Metrics {
	return &Metrics{
		HTTP:       NewHTTP(reg),
		Service:    NewService(reg),
		Auth:       NewAuth(reg),
		Prices:     NewPrices(reg),
		UserLink:   NewUserLink(reg),
		Swap:       NewSwap(reg),
		CrossChain: NewCrossChain(reg),
	}
}

// CrossChain holds cross-chain deposit metrics.
type CrossChain struct {
	// VerificationFailures counts Cross Mesh deposit addresses that did not
	// match the backend's own CREATE2 derivation, by network.
	VerificationFailures *prometheus.CounterVec
}

// NewCrossChain creates and registers cross-chain deposit metrics with the given registerer.
func NewCrossChain(reg prometheus.Registerer) *CrossChain {
	c := &CrossChain{
		VerificationFailures: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "freighter_crosschain_verification_failures_total",
			Help: "Cross Mesh deposit addresses that did not match the backend's CREATE2 derivation; each one was withheld from the user.",
		}, []string{"network"}),
	}
	reg.MustRegister(c.VerificationFailures)
	return c
}

// RecordVerificationFailure counts one deposit address that failed
// verification. Nil-safe.
func RecordVerificationFailure(c *CrossChain, network string) {
	if c == nil {
		return
	}
	c.VerificationFailures.WithLabelValues(sanitizeNetwork(network)).Inc()
}

// Client-type label values for the auth metric. The set is closed so a
// client-controlled `iss` cannot grow label cardinality without bound.
const (
	clientExtension = "freighter-extension"
	clientMobile    = "freighter-mobile"
	// ClientNone labels a request that carried no token at all (permissive
	// anonymous path). Kept distinct from "other" so "has not adopted auth"
	// is never confused with "token present, client unknown".
	ClientNone  = "none"
	clientOther = "other"
)

// SanitizeClient buckets a JWT `iss` (client type) into the closed allowlist.
// Anything outside it — including "" — becomes "other". This bounds the
// cardinality of the client label, which derives from a client-controlled
// claim. The allowlist mirrors the design doc's `iss` contract; a client that
// ships a different `iss` shows up as "other" (a useful drift canary).
func SanitizeClient(iss string) string {
	switch iss {
	case clientExtension, clientMobile:
		return iss
	default:
		return clientOther
	}
}

// ResultInvalidPermitted is the RequestsTotal `result` for a token rejected on
// CLOCK grounds that was served anonymously rather than 401ed (permissive mode
// only — see middleware.Auth).
//
// Scope is exactly two reasons, the two directions a client clock can be wrong.
// Both imply the signature verified — parseJWT checks it before validating
// claims, and jwt/v5 likewise returns on signature failure before running its own
// claim checks — so both are counts of real users rather than upper bounds, and
// one increment costs one genuine signing key:
//   - "expired"     — clock lagging. `client` is the signature-verified iss,
//     carried out of the failure by ExpiredTokenError.
//   - "clock_ahead" — clock fast (iat, exp, or nbf). `client` is the
//     signature-verified iss, carried out of the failure by ClockAheadError.
//
// Both reasons are therefore safe to split by client to decide which app still
// needs fixing: the sender cannot choose its own bucket.
//
// Both must stay in any permissive→strict readiness gate. As of the 7 days ending
// 2026-08-03, prd ran 442 "expired" to 78 "clock_ahead", with clock_ahead the
// majority on the two most recent days — so gating on "expired" alone would read
// ready-to-flip while a growing fast-clock population is still broken.
//
// "bad_timing" is NOT counted here. It is what remains of the old catch-all
// timing bucket once the clock cases were split out: missing exp/iat, exp
// preceding iat, over-long lifetimes — malformed tokens rather than wrong
// clocks, and still 401ed.
//
// It is deliberately NOT "rejected": these requests succeed, and folding them in
// would make the rejection rate unreadable. It is deliberately NOT "anonymous"
// either: a client that sent a broken token is not the same population as one
// that sent none, and telling them apart is what gates the permissive→strict
// flip. Anything watching the invalid-token rate must sum this with "rejected".
const ResultInvalidPermitted = "invalid_permitted"

// Auth holds JWT authentication metrics. During the client rollout these track
// adoption (authenticated vs anonymous), rejection reasons, and client type.
type Auth struct {
	// RequestsTotal counts auth-checked requests, labeled by outcome, reason,
	// and client.
	//   result: "authenticated" | "anonymous" | "rejected" | "invalid_permitted"
	//   reason: "ok" | "no_token" | "expired" | "clock_ahead" | "bad_signature" | "bad_timing" |
	//           "bad_method_path" | "bad_body_hash" | "bad_subject" | "malformed" |
	//           "invalid" | "too_large" | "internal"
	//   client: "freighter-extension" | "freighter-mobile" | "none" | "other"
	RequestsTotal *prometheus.CounterVec
}

// NewAuth creates and registers auth metrics with the given registerer.
func NewAuth(reg prometheus.Registerer) *Auth {
	a := &Auth{
		RequestsTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "freighter_auth_requests_total",
			Help: "Total number of auth-checked HTTP requests, by result, reason, and client.",
		}, []string{"result", "reason", "client"}),
	}
	reg.MustRegister(a.RequestsTotal)
	return a
}

// RecordAuth records the outcome of an auth check. It is nil-safe so the
// middleware and its tests can run without a metrics registry.
func RecordAuth(a *Auth, result, reason, client string) {
	if a == nil {
		return
	}
	a.RequestsTotal.WithLabelValues(result, reason, client).Inc()
}

// UserLink source outcome label values. The set is closed: every value is
// assigned by the handler from the store's outcome, never from a request field,
// so a caller cannot grow cardinality.
const (
	LinkSourceWritten  = "written"  // a user_sources row this call inserted
	LinkSourceConflict = "conflict" // a submitted id that belongs to another user, left untouched
	LinkSourceOverCap  = "over_cap" // a source in a request rejected for passing users.MaxSourcesPerUser; none were written
)

// UserLink holds metrics for POST /api/v1/user/link, the only write to the
// identity tables. A valid JWT proves possession of some keypair and anyone can
// mint one, so every request can create permanent rows that are never retired;
// these series are how a storage-exhaustion attack is seen. Request outcomes
// (400, 403, 5xx, 200) are not repeated here: they come from
// freighter_http_requests_total{handler="POST /api/v1/user/link", code}.
type UserLink struct {
	// UsersCreatedTotal counts link requests that created a new users row (the
	// signer rooted a new cluster). Its rate is the alert signal: a real wallet
	// creates one user, once. Resolved requests are the 200s minus this.
	UsersCreatedTotal prometheus.Counter
	// SourcesTotal counts submitted sources by what happened to them. Only the
	// outcomes that carry a signal are counted: rows written (the
	// amplification of one request into permanent storage), conflicts (a
	// caller presenting sources another user owns), and sources in a request
	// rejected at the per-user cap (abuse, or a cap set too low). Sources
	// already in the caller's cluster are not counted.
	//   outcome: "written" | "conflict" | "over_cap"
	SourcesTotal *prometheus.CounterVec
}

// NewUserLink creates and registers user-link metrics with the given registerer.
func NewUserLink(reg prometheus.Registerer) *UserLink {
	m := &UserLink{
		UsersCreatedTotal: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "freighter_user_link_users_created_total",
			Help: "Total number of users created by POST /api/v1/user/link. A rising rate is a sybil storage-exhaustion signal. Request outcomes are in freighter_http_requests_total.",
		}),
		SourcesTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "freighter_user_link_sources_total",
			Help: "Total number of sources submitted to POST /api/v1/user/link, by outcome (written: a new user_sources row; conflict: owned by another user, left untouched; over_cap: in a request rejected at the per-user source cap).",
		}, []string{"outcome"}),
	}
	reg.MustRegister(m.UsersCreatedTotal, m.SourcesTotal)
	return m
}

// RecordUserLinkUserCreated records one link request that created a user.
// Nil-safe so the handler and its tests can run without a metrics registry.
func RecordUserLinkUserCreated(m *UserLink) {
	if m == nil {
		return
	}
	m.UsersCreatedTotal.Inc()
}

// RecordUserLinkSources adds n sources with the given outcome. Nil-safe; a
// non-positive n records nothing.
func RecordUserLinkSources(m *UserLink, outcome string, n int) {
	if m == nil || n <= 0 {
		return
	}
	m.SourcesTotal.WithLabelValues(outcome).Add(float64(n))
}

// HTTP holds HTTP request metrics.
type HTTP struct {
	// RequestsTotal counts completed HTTP requests, labeled by handler pattern, method, and status code.
	RequestsTotal *prometheus.CounterVec
	// RequestDuration observes request latency in seconds as a histogram, with the same labels as RequestsTotal.
	RequestDuration *prometheus.HistogramVec
	// InFlightRequests is a gauge tracking the number of HTTP requests currently being processed.
	// It increments on request entry and decrements on response completion.
	InFlightRequests prometheus.Gauge
}

// NewHTTP creates and registers HTTP metrics with the given registerer.
func NewHTTP(reg prometheus.Registerer) *HTTP {
	h := &HTTP{
		RequestsTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "freighter_http_requests_total",
			Help: "Total number of HTTP requests.",
		}, []string{"handler", "method", "code"}),
		RequestDuration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "freighter_http_request_duration_seconds",
			Help:    "Duration of HTTP requests in seconds.",
			Buckets: []float64{0.005, 0.01, 0.025, 0.05, 0.075, 0.1, 0.15, 0.25, 0.35, 0.5, 0.75, 1, 2.5, 5, 10, 30},
		}, []string{"handler", "method", "code"}),
		InFlightRequests: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "freighter_http_in_flight_requests",
			Help: "Number of HTTP requests currently being processed.",
		}),
	}
	reg.MustRegister(h.RequestsTotal, h.RequestDuration, h.InFlightRequests)
	return h
}

// Service holds external service call metrics (RPC, wallet-backend, etc.).
type Service struct {
	// CallsTotal counts completed external service calls, labeled by service name, method, and network.
	CallsTotal *prometheus.CounterVec
	// CallDuration observes service call latency in seconds as a histogram, with the same labels as CallsTotal.
	CallDuration *prometheus.HistogramVec
	// ErrorsTotal counts failed service calls, labeled by service name, method, network, and error_type.
	// Error types: "timeout", "connection", "rpc_error:<code>", "simulation_error",
	// "graphql_error", "http_error[:<code>]", "internal".
	ErrorsTotal *prometheus.CounterVec
}

// NewService creates and registers service call metrics with the given registerer.
func NewService(reg prometheus.Registerer) *Service {
	s := &Service{
		CallsTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "freighter_service_calls_total",
			Help: "Total number of external service calls.",
		}, []string{"service", "method", "network"}),
		CallDuration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "freighter_service_call_duration_seconds",
			Help:    "Duration of external service calls in seconds.",
			Buckets: []float64{0.01, 0.025, 0.05, 0.075, 0.1, 0.15, 0.25, 0.35, 0.5, 0.75, 1, 2.5, 5, 10, 30},
		}, []string{"service", "method", "network"}),
		ErrorsTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "freighter_service_errors_total",
			Help: "Total number of external service call errors.",
		}, []string{"service", "method", "network", "error_type"}),
	}
	reg.MustRegister(s.CallsTotal, s.CallDuration, s.ErrorsTotal)
	return s
}

// Prices holds the price-family metrics — the prices service's own cache and
// degraded-mode signals, plus the price-history and token-stats series.
//
// NOT prices-only, despite the name, and NOT one-per-service: api/serve.go
// deliberately passes a SINGLE *Prices to THREE consumers — the prices
// service, the price-history service, and the token-prices HANDLER, which is
// what actually writes SkippedTokens — and NewPrices is called exactly once.
//
// Counting caveat for ALL THREE cache-outcome series: every one records its
// outcome BEFORE joining the singleflight group, so concurrent cold requests
// for the same key each log a miss against one shared upstream fetch. The
// token detail view makes that routine — it issues /token-price-history and
// /token-stats together, and they share the tokenstats:v1 key. Miss count is
// therefore not fetch count on any of them; derive upstream volume from the
// service-call metrics instead.
//
// Building a second instance against the app registry does not silently
// double-count — NewPrices ends in MustRegister, so the duplicate Desc
// panics the process at startup. The dangerous shape is a second instance
// against a DIFFERENT registry: it registers cleanly, and that service's
// increments then land somewhere nothing scrapes, so the series simply
// under-reports with no error anywhere.
type Prices struct {
	// CacheOutcomes counts per-token cache outcomes by network and outcome.
	//
	// NOT only /token-prices any more: every /token-price-history request
	// resolves its spot anchor through this service, so token-detail-view
	// traffic lands in these series too. A hit-rate panel built from them
	// mixes the two endpoints; use the route label on the HTTP metrics to
	// separate them.
	//
	// The outcome label is a closed enum:
	//   "hit"          — live priced entry within --price-cache-ttl-seconds
	//   "negative_hit" — live cached null within negativeCacheTTL; we
	//                    served an unpriceable token from cache. Counted
	//                    separately so a mass negative-caching incident does
	//                    not read as an improving hit rate.
	//   "miss"         — no entry, expired, or upstream-only path
	CacheOutcomes *prometheus.CounterVec
	// MissBudgetExhausted counts requests whose miss-fetch budget
	// (--price-fetch-timeout-seconds) tripped before all misses resolved.
	// Also driven by /token-price-history's spot lookup, not just
	// /token-prices — see CacheOutcomes. Labeled by network.
	MissBudgetExhausted *prometheus.CounterVec
	// RedisErrors counts Redis operations that failed and were silently
	// fallen-through. Labeled by op: "mget" or "set".
	//
	// Written by the prices service AND the price-history service, which
	// serves both /token-price-history and /token-stats — so three routes
	// drive this one series.
	//
	// Caller cancellation is deliberately excluded: a client closing the tab
	// is not Redis degrading. Do NOT hand-roll that — every increment goes
	// through services.reportRedisFailure, which owns the guard, the op
	// label and the nil check. A new site means one more call to it, not
	// one more copy of the block.
	RedisErrors *prometheus.CounterVec
	// SkippedTokens counts token-prices request entries that failed to parse
	// into a canonical asset id and were skipped-and-nulled (entry present in
	// the response with a null price) instead of failing the batch; 400 is
	// returned only when nothing in the batch parses. Skips are counted
	// before any 400 is returned, so they are recorded on the rejected
	// batches too — both the nothing-parsed 400 (the loudest instance of
	// skipping) and the too-many-tokens 400, where some inputs had already
	// been skipped before the size check ran. Labeled by network.
	SkippedTokens *prometheus.CounterVec
	// HistoryCacheOutcomes counts pricehistory:v1 series-cache outcomes.
	// range is the closed 1H|1D|1W|1M|1Y|ALL enum (cardinality-safe: the
	// handler 400s anything else before the service runs).
	HistoryCacheOutcomes *prometheus.CounterVec
	// TokenStatsCacheOutcomes counts tokenstats:v1 asset-payload cache
	// outcomes (the cache entry shared by the history service's volume
	// verdict and the token-stats endpoint). The outcome
	// label is the same closed enum as CacheOutcomes: "hit",
	// "negative_hit" (a cached authoritative asset-not-found), "miss".
	TokenStatsCacheOutcomes *prometheus.CounterVec
	// VolumeVerdictNull counts history responses whose lowVolume verdict was
	// null BECAUSE UPSTREAM DEGRADED: the candles call succeeded but the
	// asset-payload call (the verdict's input) failed. A failed lookup is
	// never reported as false, so this metric is how operators see that
	// quadrant.
	//
	// It deliberately does NOT count every null verdict. FIVE other
	// conditions produce one without upstream having failed, and folding
	// them in would bury the signal under traffic-shaped noise:
	//
	//   - an authoritative asset-not-found (404) — the designed common case
	//     for unpriced SEP-41 tokens, and served from cache on repeat with
	//     no upstream call at all;
	//   - an authoritative malformed-id (400) — upstream rejecting an id,
	//     which is likewise an answer rather than a failure;
	//   - a caller that cancelled mid-request;
	//   - an absent volume7d — upstream reported no usable reading, so
	//     there is nothing to compare;
	//   - a zero conversion divisor, which every response then shares.
	//
	// A fleet-wide 404/400 storm is a real outage, and it stays visible on
	// freighter_service_errors_total{error_type="http_error:404"} rather
	// than here. Labeled by network.
	VolumeVerdictNull *prometheus.CounterVec
	// AssetSearchCacheOutcomes counts assetsearch:v1 cache outcomes for
	// /assets/search: "hit" or "miss", by network. StellarExpert bills every
	// call we make, so each miss is a paid call unless a concurrent miss for
	// the same query is already fetching it.
	AssetSearchCacheOutcomes *prometheus.CounterVec
}

// NewPrices creates and registers prices-service metrics with the given registerer.
func NewPrices(reg prometheus.Registerer) *Prices {
	p := &Prices{
		CacheOutcomes: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "freighter_prices_cache_outcomes_total",
			Help: "Per-token cache outcomes of the shared spot-price cache (hit, negative_hit, miss). Driven by /token-prices AND by /token-price-history, which resolves its spot anchor through the same service. Miss is not fetch: concurrent cold requests for one key each record a miss against a single coalesced upstream call.",
		}, []string{"network", "outcome"}),
		MissBudgetExhausted: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "freighter_prices_miss_budget_exhausted_total",
			Help: "Requests whose spot-price miss-fetch budget elapsed before all misses resolved. Driven by /token-prices and by /token-price-history's spot lookup.",
		}, []string{"network"}),
		RedisErrors: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "freighter_prices_redis_errors_total",
			Help: "Redis operation failures, shared by four routes: /token-prices, /token-price-history, /token-stats (the last two both served by the price-history service) and /assets/search. Caller cancellations are excluded.",
		}, []string{"op"}),
		SkippedTokens: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "freighter_prices_skipped_tokens_total",
			Help: "Unparseable /token-prices request entries skipped-and-nulled instead of failing the batch. This series is that route only, unlike its neighbours here.",
		}, []string{"network"}),
		HistoryCacheOutcomes: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "freighter_price_history_cache_outcomes_total",
			Help: "Series-cache outcomes for the token-price-history endpoint. Miss is not fetch: concurrent cold requests for one key each record a miss against a single coalesced upstream call.",
		}, []string{"network", "range", "outcome"}),
		TokenStatsCacheOutcomes: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "freighter_token_stats_cache_outcomes_total",
			Help: "Asset-payload cache outcomes. Driven by /token-stats AND by /token-price-history, which resolves the same payload on EVERY request — not only when the volume verdict is enabled — so a zero conversion divisor, which nulls every verdict, does not stop history driving this series. Miss is not fetch: concurrent cold requests for one key each record a miss against a single coalesced upstream call.",
		}, []string{"network", "outcome"}),
		VolumeVerdictNull: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "freighter_price_history_volume_verdict_null_total",
			Help: "/token-price-history responses whose lowVolume verdict was null because UPSTREAM DEGRADED. Deliberately excludes the other four routes to a null verdict — an authoritative 404/400, a caller that cancelled, an absent volume7d, and a zero conversion divisor — so ordinary traffic cannot bury the signal.",
		}, []string{"network"}),
		AssetSearchCacheOutcomes: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "freighter_asset_search_cache_outcomes_total",
			Help: "Cache outcomes for /assets/search (hit, miss). StellarExpert bills every call, so a miss is a paid call. Miss is not fetch: concurrent cold requests for one query each record a miss against a single coalesced upstream call.",
		}, []string{"network", "outcome"}),
	}
	reg.MustRegister(p.CacheOutcomes, p.MissBudgetExhausted, p.RedisErrors, p.SkippedTokens,
		p.HistoryCacheOutcomes, p.TokenStatsCacheOutcomes, p.VolumeVerdictNull, p.AssetSearchCacheOutcomes)
	return p
}

// Record records call metrics for a service method invocation.
// It is nil-safe: if m is nil, it is a no-op, allowing services to work without metrics in tests.
func Record(m *Service, service, method, network string, duration float64, err error) {
	if m == nil {
		return
	}
	network = sanitizeNetwork(network)
	m.CallsTotal.WithLabelValues(service, method, network).Inc()
	m.CallDuration.WithLabelValues(service, method, network).Observe(duration)
	if err != nil {
		m.ErrorsTotal.WithLabelValues(service, method, network, ClassifyError(err)).Inc()
	}
}

// ClassifyError categorizes a service call error for the error_type metric label.
//   - "timeout":              context deadline exceeded or canceled
//   - "connection":           network-level failures (dial, DNS, connection refused)
//   - "simulation_error":     RPC simulation returned error string
//   - "graphql_error":        GraphQL response errors from wallet-backend
//   - "http_error" / "http_error:<code>": HTTP 4xx/5xx (code when available)
//   - "rpc_error:<code>":     jrpc2 errors with JSON-RPC error code
//   - "internal":             local failures (encoding, decoding, validation)
func ClassifyError(err error) string {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return "timeout"
	}

	var netErr *net.OpError
	var urlErr *url.Error
	if errors.As(err, &netErr) || errors.As(err, &urlErr) {
		return "connection"
	}

	var upErr *UpstreamError
	if errors.As(err, &upErr) {
		if upErr.Code != 0 {
			return fmt.Sprintf("%s:%d", upErr.Kind, upErr.Code)
		}
		return upErr.Kind
	}

	var rpcErr *jrpc2.Error
	if errors.As(err, &rpcErr) {
		return fmt.Sprintf("rpc_error:%d", rpcErr.Code)
	}

	return "internal"
}
