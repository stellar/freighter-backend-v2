package api

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"golang.org/x/sync/errgroup"

	"github.com/stellar/freighter-backend-v2/internal/api/handlers"
	"github.com/stellar/freighter-backend-v2/internal/api/middleware"
	"github.com/stellar/freighter-backend-v2/internal/auth"
	"github.com/stellar/freighter-backend-v2/internal/config"
	"github.com/stellar/freighter-backend-v2/internal/db"
	"github.com/stellar/freighter-backend-v2/internal/logger"
	"github.com/stellar/freighter-backend-v2/internal/metrics"
	"github.com/stellar/freighter-backend-v2/internal/services"
	"github.com/stellar/freighter-backend-v2/internal/services/swap"
	"github.com/stellar/freighter-backend-v2/internal/store"
	"github.com/stellar/freighter-backend-v2/internal/types"
	"github.com/stellar/freighter-backend-v2/internal/users"
)

const (
	DefaultReadTimeout  = 10 * time.Second
	DefaultWriteTimeout = 10 * time.Second
	// swapBuildTimeout leaves the handler time to write its error before the write timeout.
	swapBuildTimeout      = DefaultWriteTimeout - 2*time.Second
	DefaultIdleTimeout    = 120 * time.Second
	ServerShutdownTimeout = 10 * time.Second
	// DatabaseConnectTimeout bounds the boot-time connect + ping so a reachable
	// but unresponsive database (LB misroute, network blackhole) fails startup
	// fast instead of hanging the process indefinitely.
	DatabaseConnectTimeout = 30 * time.Second
)

type ApiServer struct {
	cfg                  *config.Config
	redis                *store.RedisStore
	dbPool               *pgxpool.Pool
	rpcService           types.RPCService
	walletBackendService types.WalletBackendService
	pricesService        types.PricesService
	priceHistoryService  types.PriceHistoryService
	tokenStatsService    types.TokenStatsService
	swapService          types.SwapService
	assetSearchService   types.AssetSearchService
	crossChainDeposit    *services.CrossChainDepositService
	registry             *prometheus.Registry
	appMetrics           *metrics.Metrics
	authMode             auth.Mode
}

func NewApiServer(cfg *config.Config) *ApiServer {
	return &ApiServer{cfg: cfg}
}

func (s *ApiServer) Start() error {
	// Resolve the auth mode once, up front, so a misconfigured value fails before
	// we bind ports or open connections. Downstream code reads s.authMode.
	authMode, err := auth.ParseMode(s.cfg.AppConfig.AuthMode)
	if err != nil {
		return fmt.Errorf("parsing auth mode: %w", err)
	}
	s.authMode = authMode

	s.registry = prometheus.NewRegistry()
	s.registry.MustRegister(collectors.NewGoCollector())
	s.registry.MustRegister(collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}))
	s.registry.MustRegister(collectors.NewBuildInfoCollector())
	s.appMetrics = metrics.NewMetrics(s.registry)

	if err = s.initServices(); err != nil {
		logger.Error("Failed to initialize services", "error", err)
		return err
	}

	// The database is initialized separately from initServices because it eagerly
	// connects (to fail fast), whereas the other clients are lazy. Keeping it out
	// of initServices keeps that function unit-testable without real infrastructure.
	// Skipped entirely when the DB is disabled: no pool is opened and dbPool stays
	// nil, so DB-backed features (and db-health) report unavailable.
	if s.cfg.DatabaseConfig.Enabled {
		if err = s.initDatabase(); err != nil {
			logger.Error("Failed to initialize database", "error", err)
			return err
		}
	} else {
		logger.Warn("Database is disabled (--db-enabled=false); running without a database")
	}
	defer s.closeServices()

	mux, err := s.initHandlers()
	if err != nil {
		return fmt.Errorf("initializing handlers: %w", err)
	}
	apiHandler := s.initMiddleware(mux)
	metricsHandler := middleware.Chain(s.initMetricsHandler(), middleware.Recover())
	return s.startServers(apiHandler, metricsHandler)
}

func (s *ApiServer) initServices() error {
	if s.cfg.PricesConfig.StellarExpertAPIKey == "" {
		return fmt.Errorf("STELLAR_EXPERT_API_KEY is required")
	}

	s.redis = store.NewRedisStore(s.cfg.RedisConfig.Host, s.cfg.RedisConfig.Port, s.cfg.RedisConfig.Password)

	s.rpcService = services.NewRPCService(s.cfg.RpcConfig.PubnetRpcUrl, s.cfg.RpcConfig.TestnetRpcUrl, s.cfg.RpcConfig.FuturenetRpcUrl, s.appMetrics.Service)

	// Initialize wallet backend service if configured
	walletBackendService, err := services.NewWalletBackendService(
		s.cfg.WalletBackendConfig.PubnetUrl,
		s.cfg.WalletBackendConfig.TestnetUrl,
		s.cfg.WalletBackendConfig.PubnetSigningKey,
		s.cfg.WalletBackendConfig.TestnetSigningKey,
		s.cfg.AppConfig.WalletBackendBalanceConcurrency,
		s.appMetrics.Service,
	)
	if err != nil {
		logger.Error("Failed to initialize wallet backend service", "error", err)
		return err
	}
	s.walletBackendService = walletBackendService

	stellarExpert := services.NewStellarExpertService(
		s.cfg.PricesConfig.StellarExpertPubnetURL,
		s.cfg.PricesConfig.StellarExpertTestnetURL,
		s.cfg.PricesConfig.StellarExpertAPIKey,
		s.cfg.PricesConfig.StellarExpertOrigin,
		s.appMetrics.Service,
	)
	s.pricesService = services.NewPricesService(stellarExpert, s.redis, services.PricesServiceConfig{
		CacheTTL:         time.Duration(s.cfg.PricesConfig.PriceCacheTTLSeconds) * time.Second,
		MissFetchTimeout: time.Duration(s.cfg.PricesConfig.PriceFetchTimeoutSeconds) * time.Second,
		MaxConcurrent:    s.cfg.PricesConfig.MaxConcurrentPriceFetches,
	}, s.appMetrics.Service, s.appMetrics.Prices)

	// One implementation serves both the history and stats endpoints: they
	// share the tokenstats:v1-cached asset payload, and the history delta
	// anchors on the prices service's 30s-cached spot.
	historyAndStats := services.NewPriceHistoryService(stellarExpert, s.redis, s.pricesService, services.PriceHistoryServiceConfig{
		CacheTTLs: map[string]time.Duration{
			"1H":  time.Duration(s.cfg.PriceHistoryConfig.CacheTTL1HSeconds) * time.Second,
			"1D":  time.Duration(s.cfg.PriceHistoryConfig.CacheTTL1DSeconds) * time.Second,
			"1W":  time.Duration(s.cfg.PriceHistoryConfig.CacheTTL1WSeconds) * time.Second,
			"1M":  time.Duration(s.cfg.PriceHistoryConfig.CacheTTL1MSeconds) * time.Second,
			"1Y":  time.Duration(s.cfg.PriceHistoryConfig.CacheTTL1YSeconds) * time.Second,
			"ALL": time.Duration(s.cfg.PriceHistoryConfig.CacheTTLALLSeconds) * time.Second,
		},
		FetchTimeout:              time.Duration(s.cfg.PriceHistoryConfig.FetchTimeoutSeconds) * time.Second,
		MinVolume7dUSD:            s.cfg.PriceHistoryConfig.MinVolume7dUSD,
		Volume7dConversionDivisor: s.cfg.PriceHistoryConfig.Volume7dConversionDivisor,
		TokenStatsCacheTTL:        time.Duration(s.cfg.PriceHistoryConfig.TokenStatsCacheTTLSeconds) * time.Second,
	}, s.appMetrics.Service, s.appMetrics.Prices)
	s.priceHistoryService = historyAndStats
	s.tokenStatsService = historyAndStats

	var sources []swap.Source
	sources = append(sources, swap.NewClassicSource(swap.ClassicConfig{
		HorizonURLs: map[string]string{
			types.PUBLIC:    s.cfg.HorizonConfig.HorizonPubnetURL,
			types.TESTNET:   s.cfg.HorizonConfig.HorizonTestnetURL,
			types.FUTURENET: s.cfg.HorizonConfig.HorizonFuturenetURL,
		},
		OrderbookURLs: map[string]string{
			types.PUBLIC:    s.cfg.SwapConfig.SdexOrderbookPubnetURL,
			types.TESTNET:   s.cfg.SwapConfig.SdexOrderbookTestnetURL,
			types.FUTURENET: s.cfg.SwapConfig.SdexOrderbookFuturenetURL,
		},
		Metrics: s.appMetrics.Swap,
	}, s.rpcService))
	if s.cfg.SwapConfig.LifiEnabled {
		sources = append(sources, swap.NewLifiSource(swap.LifiConfig{
			Client:       swap.NewLifiClient(swap.LifiBaseURL, s.cfg.SwapConfig.LifiAPIKey, nil),
			SwapContract: swap.LifiSwapContract,
			FeeRecipient: swap.LifiFeeRecipient,
			PartnerID:    swap.LifiPartnerID,
			Aggregator:   swap.SoroswapAggregator,
			RPC:          s.rpcService,
		}, s.appMetrics.Swap))
	}
	s.swapService = swap.NewRouter(sources,
		time.Duration(s.cfg.SwapConfig.SourceTimeoutSeconds)*time.Second,
		swapBuildTimeout, s.appMetrics.Swap)

	s.assetSearchService = services.NewAssetSearchService(stellarExpert, s.redis, services.AssetSearchServiceConfig{
		CacheTTL:      time.Duration(s.cfg.AssetSearchConfig.CacheTTLSeconds) * time.Second,
		EmptyCacheTTL: time.Duration(s.cfg.AssetSearchConfig.EmptyCacheTTLSeconds) * time.Second,
		MaxLimit:      s.cfg.AssetSearchConfig.MaxLimit,
	}, s.appMetrics.Prices)

	s.crossChainDeposit = services.NewCrossChainDepositService(
		services.NewCrossMeshService(s.cfg.CrossMeshConfig, s.appMetrics.Service),
		s.rpcService, s.redis, s.cfg.CrossMeshConfig, s.appMetrics.CrossChain,
	)

	return nil
}

// initDatabase opens the long-lived connection pool and pings it so a
// misconfigured or unreachable database aborts startup. Migrations are NOT run
// here: they are applied out-of-band via the `migrate` subcommand (a deploy Job
// or a manual step), so booting serve never mutates a shared database's schema.
func (s *ApiServer) initDatabase() error {
	ctx, cancel := context.WithTimeout(context.Background(), DatabaseConnectTimeout)
	defer cancel()

	pool, err := db.OpenDBConnectionPool(ctx, s.cfg.DatabaseConfig.URL, db.PoolConfig{
		MaxConns:        int32(s.cfg.DatabaseConfig.MaxConns), //nolint:gosec // operator-supplied pool size, within int32
		MinConns:        int32(s.cfg.DatabaseConfig.MinConns), //nolint:gosec // operator-supplied pool size, within int32
		MaxConnLifetime: s.cfg.DatabaseConfig.MaxConnLifetime,
		MaxConnIdleTime: s.cfg.DatabaseConfig.MaxConnIdleTime,
		// QueryExecMode is left at pgx's default (CacheStatement): we connect
		// directly to the CNPG primary (-rw), with no transaction-mode pooler in
		// front, so server-side prepared-statement caching is safe and faster.
	})
	if err != nil {
		logger.Error("Failed to open database connection pool", "error", err)
		return fmt.Errorf("opening database connection pool: %w", err)
	}
	s.dbPool = pool

	// Expose pool saturation/exhaustion to Prometheus so a pool starved by load
	// (the failure mode db-health surfaces) is observable, not just inferable.
	metrics.RegisterDBPoolMetrics(s.registry, s.dbPool)

	return nil
}

// closeServices releases service-level resources during shutdown.
func (s *ApiServer) closeServices() {
	if s.dbPool != nil {
		s.dbPool.Close()
	}
}

// route describes a single registered API endpoint. It is the single source of
// truth consumed by both initHandlers (which registers it) and the strict-mode
// gating guard test (which enumerates it): gated routes are wrapped in the Auth
// middleware, bare routes are not. Keeping method/pattern/gated together in one
// table means a newly-added route cannot silently skip the auth guard — it must
// declare `gated` here, and the test derives its coverage from the same table
// rather than a hand-maintained parallel list that could drift.
type route struct {
	method  string
	pattern string
	handler http.Handler
	gated   bool
	// requireAuth pins the route to auth.Required REGARDLESS of the global
	// --auth-mode. The shared gate follows the configured mode, and production
	// runs permissive, where an anonymous request falls through with no source
	// id; a route that writes user-scoped data cannot serve that request, so it
	// opts out of the mode here and is wrapped with its own Required Auth value.
	// requireAuth implies gated: the route still counts as user-facing for the
	// strict-mode guard test, and a second test proves it 401s anonymous callers
	// under BOTH modes.
	requireAuth bool
	// enabled reports whether the route should be registered at all. A false entry
	// stays in this table (so it remains visible and reviewable here, rather than
	// vanishing behind a conditional append that would make the table's shape depend
	// on config) but is skipped by initHandlers, leaving its path to 404. Config-
	// driven toggles belong here; everything permanently registered declares true.
	enabled bool
}

// routes builds the full endpoint table. It constructs each handler with its
// dependencies but performs no middleware wrapping or mux registration, so both
// initHandlers and tests can enumerate the routes (and their gated flags) without
// standing up the auth middleware.
func (s *ApiServer) routes() ([]route, error) {
	// Pass a true nil interface when the DB is disabled — a nil *pgxpool.Pool
	// boxed in the interface is not == nil, which would defeat the handler's
	// disabled check.
	var dbPinger handlers.DBPinger
	if s.dbPool != nil {
		dbPinger = s.dbPool
	}

	healthHandler := handlers.NewHealthHandler()
	rpcHealthHandler := handlers.NewRPCHealthHandler(s.rpcService)
	dbHealthHandler := handlers.NewDBHealthHandler(dbPinger)

	protocolsHandler := handlers.NewProtocolsHandler(s.cfg.AppConfig.ProtocolsConfigPath)
	collectiblesHandler := handlers.NewCollectiblesHandler(s.rpcService, s.cfg.AppConfig.MeridianPayTreasureHuntAddress, s.cfg.AppConfig.MeridianPayTreasurePoapAddress, s.cfg.AppConfig.MeridianPayStellarHouseAddress, s.cfg.RpcConfig.MaxConcurrentRPCCalls)
	ledgerKeyAccountsHandler := handlers.NewLedgerKeyAccountHandler(s.rpcService, s.cfg.AppConfig.MaxLedgerKeyAddresses)
	featureFlagsHandler := handlers.NewFeatureFlagsHandler(services.CrossMeshConfiguredNetworks(s.cfg.CrossMeshConfig))
	accountBalancesHandler := handlers.NewAccountBalancesHandler(s.walletBackendService, s.cfg.AppConfig.MaxBalanceAddresses)
	tokenPricesHandler := handlers.NewTokenPricesHandler(s.pricesService, s.cfg.PricesConfig.MaxTokensPerRequest, s.appMetrics.Prices)
	tokenPriceHistoryHandler := handlers.NewTokenPriceHistoryHandler(s.priceHistoryService)
	tokenStatsHandler := handlers.NewTokenStatsHandler(s.tokenStatsService)
	swapHandler := handlers.NewSwapHandler(s.swapService)
	assetSearchHandler := handlers.NewAssetSearchHandler(s.assetSearchService)
	accountHistoryHandler, err := handlers.NewAccountHistoryHandler(
		s.walletBackendService,
		s.cfg.AppConfig.AccountHistoryDefaultLimit,
		s.cfg.AppConfig.AccountHistoryMaxLimit,
	)
	if err != nil {
		return nil, fmt.Errorf("init account-history handler: %w", err)
	}
	whoamiHandler := handlers.NewWhoamiHandler()
	// Same true-nil discipline as dbPinger: with the DB disabled the handler
	// answers 503 instead of dereferencing a nil pool.
	var linker handlers.SourceLinker
	if s.dbPool != nil {
		linker = users.NewLinker(s.dbPool)
	}
	userLinkHandler := handlers.NewUserLinkHandler(linker, s.appMetrics.UserLink)
	var userReader handlers.UserReader
	if s.dbPool != nil {
		userReader = users.NewStore(s.dbPool)
	}
	userHandler := handlers.NewUserHandler(userReader)
	crossChainDepositHandler := handlers.NewCrossChainDepositHandler(s.crossChainDeposit)

	return []route{
		// Health/liveness/readiness probes: gated=false, registered BARE — never
		// wrapped by Auth. K8s and the docker-compose wget healthcheck cannot present
		// per-request JWTs, and db-health is designed never to fail the request;
		// gating any of these would 401 probes under `--auth-mode strict` and cause
		// pod churn.
		{http.MethodGet, "/api/v1/ping", handlers.CustomHandler(healthHandler.CheckHealth), false, false, true},
		{http.MethodGet, "/api/v1/rpc-health", handlers.CustomHandler(rpcHealthHandler.CheckRPCHealth), false, false, true},
		{http.MethodGet, "/api/v1/db-health", handlers.CustomHandler(dbHealthHandler.CheckDBHealth), false, false, true},

		// User-facing routes: gated=true, wrapped in the shared Auth middleware.
		// Flipping --auth-mode permissive<->strict moves all of these together.
		// whoami reads the source id from context and reports authenticated:false
		// when absent (permissive anonymous).
		{http.MethodGet, "/api/v1/protocols", handlers.CustomHandler(protocolsHandler.GetProtocols), true, false, true},
		{http.MethodPost, "/api/v1/collectibles", handlers.CustomHandler(collectiblesHandler.GetCollectibles), true, false, true},
		{http.MethodPost, "/api/v1/ledger-key/accounts", handlers.CustomHandler(ledgerKeyAccountsHandler.GetLedgerKeyAccounts), true, false, true},
		{http.MethodGet, "/api/v1/feature-flags", handlers.CustomHandler(featureFlagsHandler.GetFeatureFlags), true, false, true},
		// The wallet-backend-fronted routes, config-gated together by
		// --wallet-backend-routes-enabled. These are the ONLY two routes that touch
		// walletBackendService, and both fail identically when it is unconfigured:
		// configureNetworkClient returns nil and the handler errors before any network
		// call, so every request 500s. wallet-backend is configured only in dev, so
		// they are disabled in production until that upstream is wired up.
		// enabled=false leaves both paths 404ing.
		//
		// They share one flag deliberately: they share one dependency and one failure
		// mode, so there is no state where enabling exactly one is correct. If a route
		// is ever added here that can work without wallet-backend, give it its own
		// gate rather than widening this one.
		{http.MethodPost, "/api/v1/accounts/balances", handlers.CustomHandler(accountBalancesHandler.GetAccountBalances), true, false, s.cfg.AppConfig.WalletBackendRoutesEnabled},
		{http.MethodGet, "/api/v1/accounts/{address}/transactions", handlers.CustomHandler(accountHistoryHandler.GetAccountTransactions), true, false, s.cfg.AppConfig.WalletBackendRoutesEnabled},

		{http.MethodPost, "/api/v1/token-prices", handlers.CustomHandler(tokenPricesHandler.GetPrices), true, false, true},
		{http.MethodPost, "/api/v1/swap/quotes", handlers.CustomHandler(swapHandler.Quotes), true, false, true},
		{http.MethodPost, "/api/v1/swap/tx", handlers.CustomHandler(swapHandler.Build), true, false, true},
		{http.MethodGet, "/api/v1/token-price-history", handlers.CustomHandler(tokenPriceHistoryHandler.GetTokenPriceHistory), true, false, true},
		{http.MethodGet, "/api/v1/token-stats", handlers.CustomHandler(tokenStatsHandler.GetTokenStats), true, false, true},
		// StellarExpert's /asset list (search, and sorted lists such as
		// trending) behind our API key and a shared cache. The wallets call
		// it instead of StellarExpert since anonymous access there ended on
		// 2026-11-06.
		{http.MethodGet, "/api/v1/assets/search", handlers.CustomHandler(assetSearchHandler.SearchAssets), true, false, true},
		{http.MethodGet, "/api/v1/auth/whoami", handlers.CustomHandler(whoamiHandler.Whoami), true, false, true},

		// The only write to the identity tables. Every source in the body carries a
		// consent signed by its own key and bound to the JWT sub, so there is no
		// anonymous form of this request: requireAuth pins it to auth.Required even
		// while the global mode is permissive. See handlers.UserLinkHandler.
		{http.MethodPost, "/api/v1/user/link", handlers.CustomHandler(userLinkHandler.Link), true, true, true},
		// The client contract for its identity: resolves the JWT sub to its user
		// and returns the canonical source id plus every source in the cluster.
		// Reads user-scoped data, so it has no anonymous form either: requireAuth
		// pins it to auth.Required. 404 until the source is linked. See
		// handlers.UserHandler.
		{http.MethodGet, "/api/v1/user", handlers.CustomHandler(userHandler.GetUser), true, true, true},
		// Cross-chain deposits via Cross Mesh. The chains list is public
		// reference data; the address and deposits routes act on an account. Always
		// registered: a network without a configured Cross Mesh environment
		// answers 404 network_not_supported from the handler.
		{http.MethodGet, "/api/v1/cross-chain-deposit/chains", handlers.CustomHandler(crossChainDepositHandler.GetChains), false, false, true},
		{http.MethodPost, "/api/v1/cross-chain-deposit/addresses", handlers.CustomHandler(crossChainDepositHandler.CreateAddress), true, false, true},
		{http.MethodGet, "/api/v1/cross-chain-deposit/accounts/{account}/address", handlers.CustomHandler(crossChainDepositHandler.LookupAddress), true, false, true},
		{http.MethodGet, "/api/v1/cross-chain-deposit/accounts/{account}/deposits", handlers.CustomHandler(crossChainDepositHandler.ListDeposits), true, false, true},
	}, nil
}

func (s *ApiServer) initHandlers() (*http.ServeMux, error) {
	rts, err := s.routes()
	if err != nil {
		return nil, err
	}

	// One Auth instance, bound to s.authMode (resolved once in Start), wraps every
	// gated route. A future user-scoped route opts into auth simply by adding itself
	// to routes() with gated=true.
	verifier := auth.NewVerifier(s.cfg.AppConfig.AuthClockSkewLeeway)
	authed := middleware.Auth(verifier, s.authMode, s.appMetrics.Auth)
	// A second Auth value pinned to Required for routes that declare
	// requireAuth. It shares the verifier and the metrics, so its rejections
	// land in the same freighter_auth_requests_total series.
	required := middleware.Auth(verifier, auth.Required, s.appMetrics.Auth)

	mux := http.NewServeMux()
	for _, rt := range rts {
		// A disabled route is never registered, so its path falls through to the
		// mux's 404 — no handler, no auth middleware, no upstream call.
		if !rt.enabled {
			logger.Warn("route disabled by config; not registering", "method", rt.method, "pattern", rt.pattern)
			continue
		}
		h := rt.handler
		switch {
		case rt.requireAuth:
			h = required(h)
		case rt.gated:
			h = authed(h)
		}
		mux.Handle(rt.method+" "+rt.pattern, h)
	}

	return mux, nil
}

func (s *ApiServer) initMetricsHandler() http.Handler {
	mux := http.NewServeMux()
	mux.Handle("GET /metrics", promhttp.HandlerFor(s.registry, promhttp.HandlerOpts{Registry: s.registry}))
	return mux
}

func (s *ApiServer) initMiddleware(mux *http.ServeMux) http.Handler {
	middlewares := []middleware.Middleware{
		middleware.Recover(),
		middleware.ResponseHeader(),
		middleware.BodySizeLimit(s.cfg.AppConfig.MaxRequestBodySize),
		middleware.Logging(),
		middleware.Metrics(s.appMetrics.HTTP),
	}

	// Apply the middlewares to the mux
	handler := middleware.Chain(mux, middlewares...)
	return handler
}

func (s *ApiServer) startServers(apiHandler http.Handler, metricsHandler http.Handler) error {
	apiServer := &http.Server{
		Addr:         fmt.Sprintf("%s:%d", s.cfg.AppConfig.FreighterBackendHost, s.cfg.AppConfig.FreighterBackendPort),
		Handler:      apiHandler,
		ReadTimeout:  DefaultReadTimeout,
		WriteTimeout: DefaultWriteTimeout,
		IdleTimeout:  DefaultIdleTimeout,
	}
	metricsServer := &http.Server{
		Addr:         fmt.Sprintf("%s:%d", s.cfg.AppConfig.MetricsHost, s.cfg.AppConfig.MetricsPort),
		Handler:      metricsHandler,
		ReadTimeout:  DefaultReadTimeout,
		WriteTimeout: DefaultWriteTimeout,
		IdleTimeout:  DefaultIdleTimeout,
	}

	// errgroup: if either ListenAndServe returns an unexpected error, ctx is
	// canceled so we tear down the surviving server and surface the failure.
	g, ctx := errgroup.WithContext(context.Background())
	g.Go(func() error {
		logger.Info("Starting API server", "address", apiServer.Addr)
		if err := apiServer.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			return fmt.Errorf("api server: %w", err)
		}
		return nil
	})
	g.Go(func() error {
		logger.Info("Starting metrics server", "address", metricsServer.Addr)
		if err := metricsServer.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			return fmt.Errorf("metrics server: %w", err)
		}
		return nil
	})

	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)

	select {
	case <-quit:
		logger.Info("Shutting down servers...")
	case <-ctx.Done():
		logger.Error("Server exited unexpectedly; shutting down siblings")
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), ServerShutdownTimeout)
	defer cancel()

	if err := apiServer.Shutdown(shutdownCtx); err != nil {
		logger.Error("API server forced to shutdown", "error", err)
	}
	if err := metricsServer.Shutdown(shutdownCtx); err != nil {
		logger.Error("Metrics server forced to shutdown", "error", err)
	}

	if err := g.Wait(); err != nil {
		return err
	}
	logger.Info("Servers gracefully stopped")
	return nil
}
