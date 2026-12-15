// ABOUTME: Wallet-backend service implementation that wraps the wbclient SDK and exposes the methods used by API handlers.
// ABOUTME: Hosts the balances fan-out and the single account-transactions history method (with embedded ops + state changes), sharing translate/page-info helpers.
package services

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/stellar/go-stellar-sdk/xdr"
	"github.com/stellar/wallet-backend/pkg/wbclient"
	"github.com/stellar/wallet-backend/pkg/wbclient/auth"
	wbtypes "github.com/stellar/wallet-backend/pkg/wbclient/types"
	"golang.org/x/sync/errgroup"

	"github.com/stellar/freighter-backend-v2/internal/logger"
	"github.com/stellar/freighter-backend-v2/internal/metrics"
	"github.com/stellar/freighter-backend-v2/internal/types"
	"github.com/stellar/freighter-backend-v2/internal/utils"
)

const (
	walletBackendServiceName = "wallet-backend"
)

// httpStatusCodeRegex extracts the numeric status code from wbclient's
// "unexpected statusCode=N, body=..." error string. wbclient builds the message
// with fmt.Errorf and no %w wrapping, so string parsing is the only option.
var httpStatusCodeRegex = regexp.MustCompile(`statusCode=(\d{3})`)

type walletBackendService struct {
	pubnetClient          *wbclient.Client
	testnetClient         *wbclient.Client
	httpClient            *http.Client
	svcMetrics            *metrics.Service
	maxBalanceConcurrency int
}

// NewWalletBackendService constructs a wallet-backend service backed by the
// shared wbclient HTTP client. maxBalanceConcurrency caps the per-request
// goroutine count for the multi-account balances fan-out and must be > 0.
func NewWalletBackendService(pubnetUrl, testnetUrl, pubnetSigningKey, testnetSigningKey string, maxBalanceConcurrency int, m *metrics.Service) (types.WalletBackendService, error) {
	if maxBalanceConcurrency <= 0 {
		return nil, fmt.Errorf("maxBalanceConcurrency must be > 0, got %d", maxBalanceConcurrency)
	}

	httpClient := &http.Client{
		Timeout: 30 * time.Second,
		Transport: &http.Transport{
			MaxIdleConns:          100,
			MaxIdleConnsPerHost:   10,
			MaxConnsPerHost:       50,
			IdleConnTimeout:       90 * time.Second,
			ResponseHeaderTimeout: 10 * time.Second,
			ExpectContinueTimeout: 1 * time.Second,
			DisableKeepAlives:     false,
			DisableCompression:    false,
			ForceAttemptHTTP2:     true,
		},
	}

	var pubnetClient *wbclient.Client
	var testnetClient *wbclient.Client

	// Initialize pubnet client if URL and signing key are provided
	if pubnetUrl != "" && pubnetSigningKey != "" {
		pubnetJWTGenerator, err := auth.NewJWTTokenGenerator(pubnetSigningKey)
		if err != nil {
			return nil, fmt.Errorf("creating pubnet JWT generator: %w", err)
		}
		pubnetSigner := auth.NewHTTPRequestSigner(pubnetJWTGenerator)
		pubnetClient = wbclient.NewClient(pubnetUrl, pubnetSigner)
		pubnetClient.HTTPClient = httpClient
	}

	// Initialize testnet client if URL and signing key are provided
	if testnetUrl != "" && testnetSigningKey != "" {
		testnetJWTGenerator, err := auth.NewJWTTokenGenerator(testnetSigningKey)
		if err != nil {
			return nil, fmt.Errorf("creating testnet JWT generator: %w", err)
		}
		testnetSigner := auth.NewHTTPRequestSigner(testnetJWTGenerator)
		testnetClient = wbclient.NewClient(testnetUrl, testnetSigner)
		testnetClient.HTTPClient = httpClient
	}

	return &walletBackendService{
		pubnetClient:          pubnetClient,
		testnetClient:         testnetClient,
		httpClient:            httpClient,
		svcMetrics:            m,
		maxBalanceConcurrency: maxBalanceConcurrency,
	}, nil
}

func (w *walletBackendService) Name() string {
	return walletBackendServiceName
}

func (w *walletBackendService) GetHealth(ctx context.Context, network string) (_ types.GetHealthResponse, err error) {
	start := time.Now()
	defer func() {
		metrics.Record(w.svcMetrics, walletBackendServiceName, "GetHealth", network, time.Since(start).Seconds(), err)
	}()

	client := w.configureNetworkClient(network)
	if client == nil {
		return types.GetHealthResponse{Status: types.StatusError}, fmt.Errorf("wallet backend client not configured for network: %s", network)
	}

	// Make a GET request to the /health endpoint
	healthURL := client.BaseURL + "/health"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, healthURL, nil)
	if err != nil {
		return types.GetHealthResponse{Status: types.StatusError}, fmt.Errorf("creating health request: %w", err)
	}

	resp, err := w.httpClient.Do(req)
	if err != nil {
		return types.GetHealthResponse{Status: types.StatusError}, fmt.Errorf("making health request: %w", err)
	}
	defer resp.Body.Close() //nolint:errcheck

	if resp.StatusCode != http.StatusOK {
		return types.GetHealthResponse{Status: types.StatusError}, &metrics.UpstreamError{
			Kind: "http_error",
			Code: resp.StatusCode,
			Err:  fmt.Errorf("health endpoint returned status %d", resp.StatusCode),
		}
	}

	return types.GetHealthResponse{Status: types.StatusHealthy}, nil
}

func (w *walletBackendService) configureNetworkClient(network string) *wbclient.Client {
	switch network {
	case types.TESTNET:
		return w.testnetClient
	case types.PUBLIC:
		return w.pubnetClient
	}
	return w.pubnetClient
}

// GetBalancesByAccountAddresses fans out one wbclient.GetAllAccountBalances call
// per unique address using a per-request errgroup bounded by
// maxBalanceConcurrency.
//
//   - Duplicate input addresses collapse to a single result while preserving
//     first-seen order.
//   - is_funded is derived from the presence of a native balance, so an account
//     is reported unfunded (is_funded=false with an empty balances slice) via two
//     address-scoped paths, while other accounts in the same request still return
//     their balances: the typed wbclient.ErrAccountNotFound sentinel
//     (accountByAddress:null upstream — the account isn't indexed), and a
//     successful fetch whose balances contain no native entry (a merged or
//     contract-token-only account with no classic account).
//   - Every other failure is systemic and returned as a top-level error so
//     the handler emits a 5xx and monitoring sees the outage rather than a
//     200 that hides it. This includes GraphQL errors[]
//     from the server (no structured signal to prove account-locality —
//     schema/query/resolver bugs hit every account the same way), HTTP
//     4xx/5xx, transport failures, signing failures, and request-level
//     cancellation/timeout.
//
// The returned interface{} is a []*types.AccountBalances; the interface type
// is preserved for compatibility with the existing handler signature.
func (w *walletBackendService) GetBalancesByAccountAddresses(ctx context.Context, addresses []string, network string) (_ interface{}, err error) {
	start := time.Now()
	defer func() {
		metrics.Record(w.svcMetrics, walletBackendServiceName, "GetBalancesByAccountAddresses", network, time.Since(start).Seconds(), err)
	}()

	client := w.configureNetworkClient(network)
	if client == nil {
		return nil, fmt.Errorf("wallet backend client not configured for network: %s", network)
	}

	unique := utils.DedupePreserveOrder(addresses)

	results := make([]*types.AccountBalances, len(unique))
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(w.maxBalanceConcurrency)

	for i, addr := range unique {
		g.Go(func() error {
			balances, fetchErr := client.GetAllAccountBalances(gctx, addr)
			// Balances is always non-nil so the JSON encoder emits "balances": []
			// even if a future SDK regression returned nil for an account with zero
			// balances. GetAllAccountBalances currently returns a non-nil empty
			// slice; keeping the guard is cheap insurance. IsFunded defaults to
			// false and is set true only when the fetched balances include a
			// native balance (below).
			ab := &types.AccountBalances{
				Address:  addr,
				Balances: []types.Balance{},
			}
			if fetchErr != nil {
				if !errors.Is(fetchErr, wbclient.ErrAccountNotFound) {
					// Everything except the typed account-not-found sentinel
					// is systemic. wbclient exposes no structured signal that
					// proves a GraphQL errors[] entry or an HTTP 4xx is
					// account-local — most such failures (schema/query bugs,
					// auth/signing, rate limits, transport, ctx cancellation,
					// 5xx) affect every account in the fan-out the same way.
					// Surface them at the top level so monitoring sees the
					// outage instead of a 200 of per-account error strings.
					return classifyWBError(fetchErr)
				}
				// ErrAccountNotFound is a normal outcome (the account doesn't exist
				// on-chain), not a fetch failure — every systemic error already
				// returned above. It's conveyed to the client via is_funded=false
				// and an empty balances slice; log at Info (not Error) for a
				// breadcrumb, matching the metrics layer's non-error treatment.
				logger.InfoWithContext(gctx, "account not found", "address", addr)
			} else {
				// "Funded" means the classic account exists, which on-chain is exactly
				// the presence of a native balance. A successful fetch only proves
				// wallet-backend has data for the address — which also holds for merged
				// accounts (history but no classic account) and holders of only Soroban
				// tokens. So derive IsFunded from the native balance rather than from the
				// fetch succeeding, hoisting SubentryCount from the same entry.
				mapped := make([]types.Balance, 0, len(balances))
				for _, b := range balances {
					if nb, ok := b.(*wbtypes.NativeBalance); ok {
						ab.IsFunded = true
						ab.SubentryCount = nb.NumSubentries
					}
					mapped = append(mapped, mapBalance(b))
				}
				// Only surface balances for a funded account: an account with no classic
				// account is reported as unfunded with an empty balance set, so any
				// residual Soroban token balances it holds are not exposed here.
				if ab.IsFunded {
					ab.Balances = mapped
				}
			}
			results[i] = ab
			return nil
		})
	}
	if waitErr := g.Wait(); waitErr != nil {
		return nil, waitErr
	}
	return results, nil
}

// translateParams converts AccountHistoryParams into the wbclient.Page the SDK
// methods take. PaginationDirectionPrev maps to (Last, Before); anything else
// (including the default "next") maps to (First, After). Cursor is opaque and
// forwarded verbatim.
func translateParams(p types.AccountHistoryParams) *wbclient.Page {
	limit := p.Limit
	if p.Direction == types.PaginationDirectionPrev {
		return &wbclient.Page{Last: &limit, Before: p.Cursor}
	}
	return &wbclient.Page{First: &limit, After: p.Cursor}
}

// translateTimeRange converts the optional Since/Until bounds into a
// wbclient.TimeRange, returning nil when both are unset so the SDK applies no
// time bounds.
func translateTimeRange(p types.AccountHistoryParams) *wbclient.TimeRange {
	if p.Since == nil && p.Until == nil {
		return nil
	}
	return &wbclient.TimeRange{Since: p.Since, Until: p.Until}
}

// toPaginationInfo copies an upstream PageInfo into the freighter-backend
// response envelope shape. Cursors that the SDK omits (HasNextPage=false /
// HasPreviousPage=false) are returned as nil pointers per the spec. A nil pi
// returns a zero-value PaginationInfo (defense-in-depth: the SDK's connection
// validators reject null pageInfo, but the nil-safe path costs one line).
func toPaginationInfo(pi *wbtypes.PageInfo) types.PaginationInfo {
	if pi == nil {
		return types.PaginationInfo{}
	}
	out := types.PaginationInfo{
		HasNext:     pi.HasNextPage,
		HasPrevious: pi.HasPreviousPage,
	}
	if pi.HasNextPage {
		out.NextCursor = pi.EndCursor
	}
	if pi.HasPreviousPage {
		out.PrevCursor = pi.StartCursor
	}
	return out
}

// recordWBCall records call metrics with one carve-out: ErrAccountNotFound
// is a normal client outcome (the account doesn't exist in wallet-backend's
// view), not a service failure, so the ErrorsTotal counter is not incremented
// for it. CallsTotal and CallDuration always record.
func (w *walletBackendService) recordWBCall(method, network string, start time.Time, err error) {
	if w.svcMetrics == nil {
		return
	}
	dur := time.Since(start).Seconds()
	w.svcMetrics.CallsTotal.WithLabelValues(walletBackendServiceName, method, network).Inc()
	w.svcMetrics.CallDuration.WithLabelValues(walletBackendServiceName, method, network).Observe(dur)
	var rejected *types.SimulationRejectedError
	if err != nil && !errors.Is(err, wbclient.ErrAccountNotFound) && !errors.As(err, &rejected) {
		w.svcMetrics.ErrorsTotal.WithLabelValues(walletBackendServiceName, method, network, metrics.ClassifyError(err)).Inc()
	}
}

// GetAccountTransactions returns one page of an account's transactions, each
// embedding that account's operations and state changes, via the wallet-backend
// single nested GraphQL call. ErrAccountNotFound is returned unwrapped so callers
// can distinguish a missing account from systemic upstream failures.
func (w *walletBackendService) GetAccountTransactions(ctx context.Context, address, network string, p types.AccountHistoryParams) (_ *types.PaginatedResponse[*types.AccountTransaction], err error) {
	start := time.Now()
	defer func() { w.recordWBCall("GetAccountTransactions", network, start, err) }()

	client := w.configureNetworkClient(network)
	if client == nil {
		return nil, fmt.Errorf("wallet backend client not configured for network: %s", network)
	}

	// The SDK enforces the schema's non-null contract: on success the connection
	// is never nil (a null connection is an upstream error surfaced via err).
	conn, err := client.GetAccountTransactionsWithOpsAndStateChanges(ctx, address, translateTimeRange(p), translateParams(p))
	if err != nil {
		if errors.Is(err, wbclient.ErrAccountNotFound) {
			return nil, err
		}
		return nil, classifyWBError(err)
	}

	items := make([]*types.AccountTransaction, 0, len(conn.Edges))
	for _, e := range conn.Edges {
		if e == nil || e.Node == nil {
			continue
		}
		items = append(items, mapAccountTransactionEdge(e))
	}
	return &types.PaginatedResponse[*types.AccountTransaction]{
		Data:       items,
		Pagination: toPaginationInfo(conn.PageInfo),
	}, nil
}

// PreviewTransaction previews the state changes an unsubmitted transaction
// would produce on accountAddress. A transaction wallet-backend cannot preview
// is returned as a *types.SimulationRejectedError so callers can tell it from
// an upstream failure.
//
// When the transaction carries auth for the account, it is also simulated with
// the auth removed, and the calls that auth allows are compared with what that
// simulation used. The preview has CallsCompared false when they cannot be
// compared.
func (w *walletBackendService) PreviewTransaction(ctx context.Context, transactionXDR, accountAddress, network string) (_ *types.TransactionPreview, err error) {
	start := time.Now()
	defer func() { w.recordWBCall("PreviewTransaction", network, start, err) }()

	client := w.configureNetworkClient(network)
	if client == nil {
		return nil, fmt.Errorf("wallet backend client not configured for network: %s", network)
	}

	// Both simulations run at once, so the comparison adds no time.
	type simulation struct {
		result *wbtypes.SimulatedStateChanges
		err    error
	}
	txAuth, authErr := newTransactionAuth(transactionXDR, accountAddress)
	withoutAuth := make(chan simulation, 1)
	if txAuth != nil {
		go func() {
			result, simErr := client.SimulateStateChanges(ctx, txAuth.TransactionXDR)
			withoutAuth <- simulation{result: result, err: simErr}
		}()
	}

	// The tokens the account's auth names are looked up in the same request.
	var authTokenIDs []string
	if txAuth != nil {
		authTokenIDs = tokenContractIDs(txAuth.Authorized)
	}
	result, err := client.SimulateStateChanges(ctx, transactionXDR, authTokenIDs...)
	if err != nil {
		if rejected := simulationRejection(err); rejected != nil {
			return nil, rejected
		}
		return nil, classifyWBError(err)
	}
	preview := mapTransactionPreview(result, accountAddress)
	if authErr != nil {
		preview.CallsCompared = false
		return preview, nil
	}
	if txAuth == nil {
		return preview, nil
	}

	recordedSimulation := <-withoutAuth
	if recordedSimulation.err != nil {
		// The transaction can need its auth to simulate at all.
		if simulationRejection(recordedSimulation.err) != nil {
			preview.CallsCompared = false
			return preview, nil
		}
		return nil, classifyWBError(recordedSimulation.err)
	}
	recorded, err := decodeRecordedAuth(recordedSimulation.result)
	if err != nil {
		return nil, err
	}
	// The rows are from the first simulation and the calls from the second, so
	// the comparison only holds when both change the account the same way.
	withoutAuthRows := mapTransactionPreview(recordedSimulation.result, accountAddress).StateChanges
	if !reflect.DeepEqual(preview.StateChanges, withoutAuthRows) {
		preview.CallsCompared = false
		return preview, nil
	}
	calls, err := callsNotPreviewed(recorded, accountAddress, txAuth.SourceAccount, txAuth.Authorized)
	if err != nil {
		// The two simulations disagree on what the account must allow.
		if errors.Is(err, ErrAuthEntryInsufficient) {
			preview.CallsCompared = false
			return preview, nil
		}
		return nil, err
	}
	setCallsNotPreviewed(preview, calls, result)
	return preview, nil
}

// PreviewAuthEntry previews what the call an auth entry allows
// would change on accountAddress. It simulates the entry's root call with no
// auth attached and lists the calls the entry allows that the simulation did
// not use. An entry that cannot be previewed is returned as a
// *types.SimulationRejectedError.
func (w *walletBackendService) PreviewAuthEntry(ctx context.Context, authEntryXDR, accountAddress, network string) (_ *types.TransactionPreview, err error) {
	// An unusable entry is rejected here, before the call is timed and counted.
	authEntry, err := newAuthEntryTransaction(authEntryXDR, accountAddress, network)
	if err != nil {
		if rejected := authEntryRejection(err); rejected != nil {
			return nil, rejected
		}
		return nil, err
	}

	start := time.Now()
	defer func() { w.recordWBCall("PreviewAuthEntry", network, start, err) }()

	client := w.configureNetworkClient(network)
	if client == nil {
		return nil, fmt.Errorf("wallet backend client not configured for network: %s", network)
	}

	authorized := []authorizedTree{{Invocation: authEntry.Invocation}}
	// The tokens the entry names are looked up in the same request.
	result, err := client.SimulateStateChanges(ctx, authEntry.TransactionXDR, tokenContractIDs(authorized)...)
	if err != nil {
		if rejected := simulationRejection(err); rejected != nil {
			return nil, rejected
		}
		return nil, classifyWBError(err)
	}

	recorded, err := decodeRecordedAuth(result)
	if err != nil {
		return nil, err
	}
	calls, err := callsNotPreviewed(recorded, accountAddress, "", authorized)
	if err != nil {
		if errors.Is(err, ErrAuthEntryInsufficient) {
			return nil, &types.SimulationRejectedError{
				Code:    types.SimulationCodeAuthEntryInsufficient,
				Message: "the call needs an authorization from the account that the auth entry does not include",
			}
		}
		return nil, err
	}
	preview := mapTransactionPreview(result, accountAddress)
	setCallsNotPreviewed(preview, calls, result)
	return preview, nil
}

// decodeRecordedAuth decodes the auth entries a simulation recorded.
func decodeRecordedAuth(result *wbtypes.SimulatedStateChanges) ([]xdr.SorobanAuthorizationEntry, error) {
	recorded := make([]xdr.SorobanAuthorizationEntry, len(result.AuthEntries))
	for i, encoded := range result.AuthEntries {
		if err := xdr.SafeUnmarshalBase64(encoded, &recorded[i]); err != nil {
			return nil, &metrics.UpstreamError{Kind: "invalid_response", Err: fmt.Errorf("decoding simulated auth entry %d: %w", i, err)}
		}
	}
	return recorded, nil
}

// authEntryRejection returns the "cannot preview" outcome for an unusable auth
// entry, or nil for any other error. Messages are fixed text.
func authEntryRejection(err error) *types.SimulationRejectedError {
	code := types.SimulationCodeInvalidAuthEntryXDR
	var message string
	switch {
	case errors.Is(err, ErrInvalidAuthEntryXDR):
		message = "auth_entry_xdr is not a Soroban authorization entry preimage"
	case errors.Is(err, ErrAuthEntryNetworkMismatch):
		message = "auth_entry_xdr is for a different network"
	case errors.Is(err, ErrAuthEntryAddressMismatch):
		message = "auth_entry_xdr is for a different address than account_address"
	case errors.Is(err, ErrAuthEntryTooLarge):
		code = types.SimulationCodeUnsupportedTransaction
		message = "auth_entry_xdr has too many calls to preview"
	default:
		return nil
	}
	return &types.SimulationRejectedError{Code: code, Message: message}
}

// simulationRejection returns the "cannot preview" outcome carried by a
// wbclient error, or nil when the error is anything else.
func simulationRejection(err error) *types.SimulationRejectedError {
	var gqlErrs wbclient.GraphQLErrors
	if !errors.As(err, &gqlErrs) {
		return nil
	}
	for _, gqlErr := range gqlErrs {
		code, _ := gqlErr.Extensions["code"].(string)
		switch code {
		case types.SimulationCodeInvalidTransactionXDR, types.SimulationCodeUnsupportedTransaction, types.SimulationCodeSimulationFailed:
			return &types.SimulationRejectedError{Code: code, Message: gqlErr.Message}
		}
	}
	return nil
}

// classifyWBError wraps a systemic wbclient error with an UpstreamError so
// metrics.ClassifyError can emit a faithful sub-label
// (graphql_error / http_error[:code]). The typed account-not-found case is
// address-scoped and handled at the call site, so it is intentionally not
// matched here. GraphQL errors arrive as the typed wbclient.GraphQLErrors
// slice, matched via errors.As; the HTTP branch falls back to substring
// inspection because wbclient builds that error via fmt.Errorf without %w
// wrapping.
func classifyWBError(err error) error {
	var gqlErrs wbclient.GraphQLErrors
	if errors.As(err, &gqlErrs) {
		return &metrics.UpstreamError{Kind: "graphql_error", Err: err}
	}
	msg := err.Error()
	if strings.Contains(msg, "unexpected statusCode=") {
		code := 0
		if m := httpStatusCodeRegex.FindStringSubmatch(msg); len(m) == 2 {
			if parsed, parseErr := strconv.Atoi(m[1]); parseErr == nil {
				code = parsed
			}
		}
		return &metrics.UpstreamError{Kind: "http_error", Code: code, Err: err}
	}
	return err
}
