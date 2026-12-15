package services

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/stellar/go-stellar-sdk/network"
	"github.com/stellar/go-stellar-sdk/strkey"
	"github.com/stellar/go-stellar-sdk/xdr"

	"github.com/stellar/freighter-backend-v2/internal/logger"
	"github.com/stellar/freighter-backend-v2/internal/metrics"
	"github.com/stellar/freighter-backend-v2/internal/types"
	"github.com/stellar/freighter-backend-v2/internal/utils/assetid"
)

// defaultSupplyDecimals is the scale applied when the asset payload omits
// `decimals` (classic assets and XLM — Appendix A.2).
const defaultSupplyDecimals = 7

// maxSupplyDecimals bounds the contract-controlled `decimals` field. A SEP-41
// contract can report any value it likes, and scaling shifts the decimal
// point by that many digits — so an unbounded value is an allocation lever
// aimed at us. No real token exceeds ~18 decimals (Stellar's classic default
// is 7), so anything past 30 is reported unsourceable and the supply row is
// omitted rather than allocated for.
const maxSupplyDecimals = 30

// GetTokenStats returns the sourceable stats rows for one canonical token
// id, read off the same cached asset payload the history service fetches.
// Absent/unsourceable fields are omitted entirely (D4): no nulls, and market
// cap, FDV and ATH/ATL are never zero.
// An unknown asset yields an empty stats block, not an error.
func (s *priceHistoryService) GetTokenStats(ctx context.Context, canonical, network string) (_ *types.TokenStats, err error) {
	start := time.Now()
	defer func() {
		metrics.Record(s.svcMetrics, priceHistoryServiceName, "GetTokenStats", network, time.Since(start).Seconds(), err)
	}()

	if network != types.PUBLIC && network != types.TESTNET {
		return nil, fmt.Errorf("unsupported network for token stats: %s", network)
	}
	cacheNet := strings.ToLower(network)

	meta, err := s.getAssetMeta(ctx, network, cacheNet, canonical)
	if err != nil {
		switch {
		case errors.Is(err, ErrAssetNotFound), errors.Is(err, ErrAssetMalformed):
			// No rows — clients hide the section. 200, never 404.
			return &types.TokenStats{}, nil

		case errors.Is(err, ErrUpstreamAuth):
			// OUR misconfiguration, not a data gap. It fails every asset
			// until config changes, so it must stay loud and land in our
			// error budget rather than being absorbed into an empty section.
			// FreighterBackendV2StellarExpertCredentialsRejected pages on
			// the same condition from the dependency metric.
			return nil, err

		case errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
			// A budget problem, not an answer about the asset. The handler
			// maps these to 503, which correctly tells the client to retry;
			// an empty 200 would claim the token has no stats.
			//
			// OPEN QUESTION, in tension with the default arm below: a 5xx
			// degrades to an empty 200 so FreighterBackendV2High5xxRate does
			// not page on an upstream fault, but a HANGING upstream — the
			// more common case — expires the 9s cap, lands here, and pages
			// it anyway. Unsettled because it is a wire contract: B.3 and
			// §5.3 still specify 503 here, and a retryable timeout is
			// genuinely different information from "upstream is down".
			return nil, err

		default:
			// A transient UPSTREAM failure — 5xx, a rate limit, a dropped
			// connection — is the only remaining case that degrades.
			// Previously it 500'd, which converted an upstream blip into our
			// own 5xx and paged FreighterBackendV2High5xxRate as though
			// Freighter were failing user traffic. Switching to 503 would not
			// have helped; that alert fires on any 5xx.
			//
			// The route already has a documented way to say "I have nothing
			// for this asset" — the empty 200 above, which clients render by
			// hiding the section — and an unreachable upstream is exactly
			// that state. Detection moves to
			// FreighterBackendV2StellarExpertDependencyErrors, which watches
			// the dependency metric where the signal belongs.
			//
			// The cost is real and accepted: an empty 200 here is
			// indistinguishable from an asset that genuinely has no stats.
			// The response shape could not express that difference anyway —
			// an unknown asset already returns the same empty body.
			var upErr *metrics.UpstreamError
			if errors.As(err, &upErr) {
				logger.Warn("token-stats: upstream unavailable; returning empty stats",
					"asset", canonical, "network", network, "error", err)
				return &types.TokenStats{}, nil
			}

			// Anything left is OURS, not upstream's: a response we could not
			// decode, or an unexpected wrapper failure. Those are bugs and
			// must not be laundered into "this token has no stats".
			return nil, err
		}
	}

	stats := &types.TokenStats{}
	decimals := defaultSupplyDecimals
	if meta.Decimals != nil {
		decimals = *meta.Decimals
	}
	if supply, ok := scaleSupplyByDecimals(meta.Supply.String(), decimals); ok {
		stats.SupplyOnStellar = &supply
	}
	if meta.Trustlines.Funded != nil {
		holders := *meta.Trustlines.Funded
		stats.Holders = &holders
	}

	stats.MarketCap = positiveFinite(meta.MarketCap)
	stats.FullyDilutedValuation = positiveFinite(meta.FullyDilutedValuation)
	isNative := canonical == assetid.NativeCanonical || canonical == nativeContractIDs[network]
	if isNative && network == types.PUBLIC && stats.FullyDilutedValuation != nil {
		if stats.MarketCap == nil {
			// The adjustment's double-reduction check needs a market cap.
			stats.FullyDilutedValuation = nil
		} else if locked, ok := s.lockedLumens(ctx); ok {
			stats.FullyDilutedValuation = excludeLockedLumens(stats.FullyDilutedValuation, stats.MarketCap, meta.Supply.String(), locked)
		} else {
			stats.FullyDilutedValuation = nil
		}
	}
	// Equal figures would render as two identical rows, which reads as a bug.
	if stats.MarketCap != nil && stats.FullyDilutedValuation != nil && *stats.FullyDilutedValuation == *stats.MarketCap {
		stats.FullyDilutedValuation = nil
	}
	// Zero volume is a real answer for an illiquid token; zero elsewhere is not.
	stats.DailyVolume = nonNegativeFinite(meta.DailyVolume)
	stats.WeeklyVolume = nonNegativeFinite(meta.WeeklyVolume)
	stats.AllTimeHigh = positiveFinite(meta.AllTimeHigh)
	stats.AllTimeLow = positiveFinite(meta.AllTimeLow)

	if stats.MarketCap != nil || stats.FullyDilutedValuation != nil {
		stats.MarketCapScope = types.MarketCapScopeStellar
		if isNative {
			stats.MarketCapScope = types.MarketCapScopeGlobal
		}
	}
	return stats, nil
}

// lockedLumensAccount received SDF's 2019 burn. Its only signer has weight 0,
// so its lumens can never move. stellar.expert counts them in XLM's FDV; SDF's
// supply figures and other trackers do not.
const lockedLumensAccount = "GALAXYVOIDAOPZTDLHILAJQKCVVFMD4IKLXLSZV5YHO7VY74IWZILUTO"

// lockedLumens returns the account's current mainnet balance in stroops,
// cached for TokenStatsCacheTTL. Anyone can still send XLM to it. A failed
// read is not cached and reports !ok, which omits the FDV.
// The read is optional to the response, so it gets a budget well inside the
// request's, and a failure backs off rather than retrying on every request.
const (
	lockedLumensFetchTimeout = 2 * time.Second
	lockedLumensRetryAfter   = time.Minute
)

// lockedLumens returns the account's mainnet balance in stroops, cached for
// TokenStatsCacheTTL. Anyone can still send XLM to it. When a refresh fails,
// the last good balance is served; with none, !ok omits the FDV.
func (s *priceHistoryService) lockedLumens(ctx context.Context) (int64, bool) {
	if s.rpc == nil {
		return 0, false
	}
	s.lockedMu.Lock()
	last, hasLast := s.lockedStroops, !s.lockedFetchedAt.IsZero()
	fresh := hasLast && time.Since(s.lockedFetchedAt) < s.cfg.TokenStatsCacheTTL
	backingOff := !s.lockedFailedAt.IsZero() && time.Since(s.lockedFailedAt) < s.lockedRetryAfter
	s.lockedMu.Unlock()
	if fresh || backingOff {
		return last, hasLast
	}

	ch := s.fetchGroup.DoChan("locked-lumens", func() (any, error) {
		fctx, cancel := context.WithTimeout(context.Background(), lockedLumensFetchTimeout)
		defer cancel()
		balance, err := fetchAccountBalance(fctx, s.rpc, lockedLumensAccount)
		s.lockedMu.Lock()
		defer s.lockedMu.Unlock()
		if err != nil {
			s.lockedFailedAt = time.Now()
			return nil, err
		}
		s.lockedStroops, s.lockedFetchedAt, s.lockedFailedAt = balance, time.Now(), time.Time{}
		return balance, nil
	})
	select {
	case <-ctx.Done():
		return last, hasLast
	case res := <-ch:
		if res.Err != nil {
			logger.Warn("token-stats: locked lumens balance unavailable", "error", res.Err, "servingLastGood", hasLast)
			return last, hasLast
		}
		return res.Val.(int64), true
	}
}

func fetchAccountBalance(ctx context.Context, rpc types.RPCService, address string) (int64, error) {
	var key xdr.LedgerKey
	if err := key.SetAccount(xdr.MustAddress(address)); err != nil {
		return 0, err
	}
	keyB64, err := xdr.MarshalBase64(key)
	if err != nil {
		return 0, err
	}
	entries, err := rpc.GetLedgerEntriesXDR(ctx, []string{keyB64}, types.PUBLIC)
	if err != nil {
		return 0, err
	}
	raw, ok := entries[keyB64]
	if !ok {
		return 0, fmt.Errorf("account %s not found", address)
	}
	var data xdr.LedgerEntryData
	if err := xdr.SafeUnmarshalBase64(raw, &data); err != nil {
		return 0, fmt.Errorf("decoding account %s: %w", address, err)
	}
	if data.Account == nil {
		return 0, fmt.Errorf("ledger entry for %s is not an account", address)
	}
	return int64(data.Account.Balance), nil
}

// excludeLockedLumens rescales stellar.expert's XLM FDV (price × ledger
// supply) to exclude the locked lumens. A result below market cap means
// upstream already excludes them; with no market cap that cannot be checked.
// Either way the figure is dropped rather than risk reducing it twice.
func excludeLockedLumens(fdv, marketCap *float64, rawSupply string, lockedStroops int64) *float64 {
	if fdv == nil || marketCap == nil {
		return nil
	}
	supply, err := strconv.ParseFloat(rawSupply, 64)
	locked := float64(lockedStroops)
	if err != nil || math.IsNaN(supply) || math.IsInf(supply, 0) || locked <= 0 || supply <= locked {
		return nil
	}
	adjusted := *fdv * (supply - locked) / supply
	if adjusted < *marketCap {
		return nil
	}
	return &adjusted
}

// nativeContractIDs holds XLM's SAC contract id per network; stellar.expert
// resolves it to XLM's own payload.
var nativeContractIDs = map[string]string{
	types.PUBLIC:  mustNativeContractID(network.PublicNetworkPassphrase),
	types.TESTNET: mustNativeContractID(network.TestNetworkPassphrase),
}

func mustNativeContractID(passphrase string) string {
	id, err := xdr.MustNewNativeAsset().ContractID(passphrase)
	if err != nil {
		panic(err)
	}
	return strkey.MustEncode(strkey.VersionByteContract, id[:])
}

func positiveFinite(v *float64) *float64 {
	if v == nil || math.IsNaN(*v) || math.IsInf(*v, 0) || *v <= 0 {
		return nil
	}
	out := *v
	return &out
}

func nonNegativeFinite(v *float64) *float64 {
	if v == nil || math.IsNaN(*v) || math.IsInf(*v, 0) || *v < 0 {
		return nil
	}
	out := *v
	return &out
}

// scaleSupplyByDecimals converts the raw integer supply string into its
// decimal representation by shifting the decimal point left by `decimals`
// digits — pure string arithmetic, because real supplies (19+ digits) exceed
// float64's exact-integer range and may exceed int64 for high-decimal
// SEP-41 tokens. Anything that is not a plain unsigned integer is reported
// unsourceable (ok=false) so the row is omitted rather than emitted wrong.
// `decimals` is contract-controlled, so it is bounded on BOTH sides: the
// padding below is proportional to it, and an unbounded value would let a
// hostile token dictate a multi-gigabyte allocation.
func scaleSupplyByDecimals(raw string, decimals int) (string, bool) {
	if raw == "" || decimals < 0 || decimals > maxSupplyDecimals {
		return "", false
	}
	for _, r := range raw {
		if r < '0' || r > '9' {
			return "", false
		}
	}

	if decimals == 0 {
		return raw, true
	}

	// intPart defaults to "0" for the raw-shorter-than-decimals case, which
	// leaves it alone; fracPart is always assigned by both branches.
	intPart := "0"
	var fracPart string
	if len(raw) > decimals {
		intPart, fracPart = raw[:len(raw)-decimals], raw[len(raw)-decimals:]
	} else {
		fracPart = strings.Repeat("0", decimals-len(raw)) + raw
	}
	fracPart = strings.TrimRight(fracPart, "0")
	if fracPart == "" {
		return intPart, true
	}
	return intPart + "." + fracPart, true
}
