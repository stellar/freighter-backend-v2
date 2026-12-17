package types

import (
	"context"
	"encoding/json"
	"net/url"
	"time"

	"github.com/stellar/go-stellar-sdk/txnbuild"
	"github.com/stellar/go-stellar-sdk/xdr"
)

const (
	StatusHealthy   = "healthy"
	StatusUnhealthy = "unhealthy"
	StatusError     = "error"
	// StatusDisabled is reported by db-health when the database is turned off
	// (DB_ENABLED=false / no pool opened), so probes can tell "off on purpose"
	// apart from "configured but unreachable" (StatusUnhealthy).
	StatusDisabled = "disabled"
)

const (
	PUBLIC    = "PUBLIC"
	TESTNET   = "TESTNET"
	FUTURENET = "FUTURENET"
)

type Service interface {
	Name() string
}

type RPCService interface {
	Service
	GetHealth(ctx context.Context, network string) (GetHealthResponse, error)
	SimulateTx(ctx context.Context, tx *txnbuild.Transaction, network string) (SimulateTransactionResponse, error)
	SimulateInvocation(
		ctx context.Context,
		contractId xdr.ScAddress,
		sourceAccount *txnbuild.SimpleAccount,
		functionName xdr.ScSymbol,
		params []xdr.ScVal,
		timeout txnbuild.TimeBounds,
		network string,
	) (SimulateTransactionResponse, error)
	GetLedgerEntries(ctx context.Context, keys []string, network string) ([]LedgerEntryMap, error)
	// GetLedgerEntriesXDR returns base64 LedgerEntryData keyed by the base64
	// LedgerKey requested. Entries that don't exist are absent.
	GetLedgerEntriesXDR(ctx context.Context, keys []string, network string) (map[string]string, error)
}

type WalletBackendService interface {
	Service
	GetHealth(ctx context.Context, network string) (GetHealthResponse, error)
	GetBalancesByAccountAddresses(ctx context.Context, addresses []string, network string) (interface{}, error)
	GetAccountTransactions(ctx context.Context, address, network string, params AccountHistoryParams) (*PaginatedResponse[*AccountTransaction], error)
	// PreviewTransaction previews the state changes an unsubmitted transaction
	// would produce on accountAddress, and compares the calls its auth allows
	// for the account with the simulation. A transaction that cannot be
	// previewed is returned as a *SimulationRejectedError.
	PreviewTransaction(ctx context.Context, transactionXDR, accountAddress, network string) (*TransactionPreview, error)
	// PreviewAuthEntry previews what the call an auth entry allows
	// would change on accountAddress. An entry that cannot be previewed is
	// returned as a *SimulationRejectedError.
	PreviewAuthEntry(ctx context.Context, authEntryXDR, accountAddress, network string) (*TransactionPreview, error)
}

// StellarExpertAsset is the subset of the Stellar Expert /asset/{id} response
// we care about for pricing, price history, and token stats. A zero Price
// means unpriceable — either Stellar Expert omitted the `price` field (a
// known but illiquid asset; JSON absence decodes to 0) or reported a genuine
// 0. Callers map that to a null price rather than a "0" string.
type StellarExpertAsset struct {
	Price float64 `json:"price"`
	// Supply is the raw Stellar-scoped issued amount, scaled by Decimals.
	// Kept as json.Number because real supplies exceed float64's 2^53 exact-
	// integer range (XLM: 1054439020873472865) and must not be corrupted.
	// Empty when upstream omits the field.
	Supply json.Number `json:"supply"`
	// Decimals is the supply scale; nil when upstream omits it (default 7).
	Decimals *int `json:"decimals"`
	// Volume7d is the raw upstream 7-day volume, nil when upstream omitted
	// the field or its shape drifted. A POINTER because the verdict is a
	// tri-state: collapsing absent/undecodable into 0 the way a float64
	// does makes "no volume signal" indistinguishable from "genuinely zero
	// volume", and once the conversion is enabled the second reports
	// lowVolume:true — accusing a token of manipulation on data we never
	// received. It is USD scaled by 1e7, whatever the token's decimals; it
	// must never be compared against a USD threshold without the divisor
	// conversion.
	Volume7d              *float64 `json:"volume7d"`
	DailyVolume           *float64 `json:"dailyVolume"`
	WeeklyVolume          *float64 `json:"weeklyVolume"`
	MarketCap             *float64 `json:"marketCap"`
	FullyDilutedValuation *float64 `json:"fullyDilutedValuation"`
	AllTimeHigh           *float64 `json:"allTimeHigh"`
	AllTimeLow            *float64 `json:"allTimeLow"`
	// Trustlines.Funded is the funded-trustline count ("Holders"); nil when
	// upstream omits it.
	Trustlines struct {
		Funded *int64 `json:"funded"`
	} `json:"trustlines"`
}

// stellarExpertAssetCore is the part of /asset/{id} the service depends on:
// `price`, which /token-prices exists to serve. It decodes strictly — a
// shape change there is a real failure that must surface as an error so the
// result goes uncached and is retried, not be flattened to a zero and
// negative-cached as unpriceable.
//
// Nothing else belongs here. A field decoded strictly but never read has the
// blast radius of `price` and none of its value — an upstream reshape of
// something nobody consults would null every price on the home screen.
type stellarExpertAssetCore struct {
	Price float64 `json:"price"`
}

// UnmarshalJSON decodes the core fields strictly and each stats field
// independently, dropping any whose upstream shape has drifted.
//
// The tolerance is not politeness, it is blast radius. This struct is shared
// by /token-prices, /token-price-history and /token-stats, but only
// /token-prices is on the home screen and it reads nothing but `price`.
// Under a single strict struct, encoding/json fails the WHOLE payload on the
// first mismatched field, doJSON returns a generic error, fetchFromUpstream
// reports unresolved, and every token's price goes null — over a stats field
// that caller never reads. `trustlines` is the live example: upstream has
// shipped both an object and an array for that key, so the shape is not
// something we control. Decoding it per field means such a drift costs the
// one section that needs it, not the price of every asset.
//
// Dropping rather than coercing is deliberate: a field we cannot parse is
// reported as absent, which every caller already handles (nil Decimals means
// "default to 7", an empty Supply means "hide the row"). Guessing at a new
// shape would put an unverified number in front of users instead.
func (a *StellarExpertAsset) UnmarshalJSON(data []byte) error {
	var core stellarExpertAssetCore
	if err := json.Unmarshal(data, &core); err != nil {
		return err
	}

	// Per-field envelope. Any JSON value parses into a RawMessage, so this
	// decode fails only on input the strict decode above already rejected.
	var raw struct {
		Supply                json.RawMessage `json:"supply"`
		Decimals              json.RawMessage `json:"decimals"`
		Volume7d              json.RawMessage `json:"volume7d"`
		Trustlines            json.RawMessage `json:"trustlines"`
		DailyVolume           json.RawMessage `json:"dailyVolume"`
		WeeklyVolume          json.RawMessage `json:"weeklyVolume"`
		MarketCap             json.RawMessage `json:"marketCap"`
		FullyDilutedValuation json.RawMessage `json:"fullyDilutedValuation"`
		AllTimeHigh           json.RawMessage `json:"allTimeHigh"`
		AllTimeLow            json.RawMessage `json:"allTimeLow"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}

	*a = StellarExpertAsset{Price: core.Price}
	// Errors are dropped by design (see the doc comment); an unparseable
	// field is left at its zero value, which means "upstream omitted it".
	decodeOptional(raw.Supply, &a.Supply)
	decimalsUnderstood := decodeOptional(raw.Decimals, &a.Decimals)
	decodeOptional(raw.Volume7d, &a.Volume7d)
	decodeOptional(raw.Trustlines, &a.Trustlines)
	decodeOptional(raw.DailyVolume, &a.DailyVolume)
	decodeOptional(raw.WeeklyVolume, &a.WeeklyVolume)
	decodeOptional(raw.MarketCap, &a.MarketCap)
	decodeOptional(raw.FullyDilutedValuation, &a.FullyDilutedValuation)
	decodeOptional(raw.AllTimeHigh, &a.AllTimeHigh)
	decodeOptional(raw.AllTimeLow, &a.AllTimeLow)

	// Decimals is the one field where "absent" and "present but UNDECODABLE"
	// must not collapse together. Absent — an omitted key or an explicit
	// null — legitimately means "assume 7", the Stellar classic default.
	// Undecodable means the scale is genuinely unknown, and applying 7 to a
	// supply that was actually scaled by, say, 18 reports a number wrong by
	// eleven orders of magnitude. Omitting the row is the honest outcome, so
	// drop the supply and let it report as unsourceable.
	//
	// Keyed on the decode result, not on `a.Decimals == nil`: unmarshalling
	// a literal `null` into a *int SUCCEEDS and leaves the pointer nil, so a
	// nil check alone would treat the canonical "no value" encoding as drift
	// and silently drop the supply row for every asset upstream chose to
	// spell that way.
	if !decimalsUnderstood {
		a.Supply = ""
	}
	return nil
}

// decodeOptional decodes one stats field, leaving dst untouched when the
// field is absent or its shape has drifted. Absent and undecodable give the
// same VALUE — callers treat the zero value as "upstream did not report
// this" — but they are distinguishable via the returned bool, which reports
// whether the field was understood.
//
// An explicit JSON `null` counts as understood: it is the canonical encoding
// of "no value", so it must behave exactly like an omitted key and not like
// shape drift.
func decodeOptional[T any](raw json.RawMessage, dst *T) (understood bool) {
	if len(raw) == 0 {
		return true
	}
	var v T
	if err := json.Unmarshal(raw, &v); err != nil {
		return false
	}
	*dst = v
	return true
}

// StellarExpertCandle is one row of /asset/{id}/candles.
// Measured wire shape: [ts, open, high, low, close, quote_volume,
// base_volume, trades]. NOTE: the upstream API docs list low before high,
// but index 2 >= index 3 held in 96/96 sampled candles for both XLM and
// USDC — index 2 is the high and index 3 is the low. Anyone adding
// High()/Low() accessors must wire them from this measured order, not the
// docs.
type StellarExpertCandle [8]float64

func (c StellarExpertCandle) TS() int64 { return int64(c[0]) }

// Open is not read by the service — the change formula uses Close at both
// ends. It is kept because the decode tests assert through it, and what they
// are pinning is the column order above, which is the one thing here that is
// easy to get wrong and contradicts upstream's own documentation. Indexing
// the array directly in those tests would assert the same fact less legibly.
func (c StellarExpertCandle) Open() float64  { return c[1] }
func (c StellarExpertCandle) Close() float64 { return c[4] }

type StellarExpertService interface {
	Service
	GetAsset(ctx context.Context, network, assetID string) (*StellarExpertAsset, error)
	GetAssetCandles(ctx context.Context, network, assetID string, from, to time.Time, resolutionSec int) ([]StellarExpertCandle, error)
	// ListAssets calls the /asset list endpoint (search and sorted lists)
	// with query exactly as given and returns the response body unchanged.
	ListAssets(ctx context.Context, network string, query url.Values) (json.RawMessage, error)
}

// PriceEntry is the per-token shape returned to the client. Numeric fields
// are JSON strings to match the legacy v1 BigNumber output;
// PercentagePriceChange24h is nullable when 24h history is unavailable.
type PriceEntry struct {
	CurrentPrice             string  `json:"currentPrice"`
	PercentagePriceChange24h *string `json:"percentagePriceChange24h"`
}

type PricesService interface {
	Service
	GetPrices(ctx context.Context, tokens []string, network string) (map[string]*PriceEntry, error)
}

// PricePoint is one plotted chart point: T is the candle's bucket-start
// timestamp (unix seconds, as upstream returns it) and P the bucket's close,
// serialized as a JSON string for the clients' BigNumber parsers.
type PricePoint struct {
	T int64  `json:"t"`
	P string `json:"p"`
}

// PriceChange is the spot-anchored range delta (D8): absolute =
// spot − first plotted close; percent = the same, relative, ×100. Both are
// JSON strings.
type PriceChange struct {
	Absolute string `json:"absolute"`
	Percent  string `json:"percent"`
}

// TokenPriceHistory is the /token-price-history payload minus the echoed
// token key (the handler adds it). Field semantics are frozen by the §6.1
// wire contract:
//   - ResolutionSeconds is DERIVED from the returned timestamps, never
//     echoed from the request (upstream silently coarsens).
//   - LowVolume is true|false|null and answers "did the check run?".
//     null means it could not: the asset payload was unavailable, the
//     volume7d unit conversion is disabled (divisor 0), or
//     upstream omitted volume7d. false means it ran and the token passed,
//     or the operator disabled the guard. While the guard is enabled,
//     absence of a signal is never reported as false.
//   - Change is null when the coverage guard rejects the window.
//   - Points is always present ([] when there is no data — never null, and
//     no-data is a 200, never a 404).
type TokenPriceHistory struct {
	Range             string       `json:"range"`
	ResolutionSeconds int64        `json:"resolutionSeconds"`
	Currency          string       `json:"currency"`
	LowVolume         *bool        `json:"lowVolume"`
	Change            *PriceChange `json:"change"`
	Points            []PricePoint `json:"points"`
}

type PriceHistoryService interface {
	Service
	// GetPriceHistory returns the chart series for one canonical token id.
	// No data is (points: [], change: null), not an error; only transient
	// upstream/system failures return errors.
	GetPriceHistory(ctx context.Context, canonical, network, historyRange string) (*TokenPriceHistory, error)
}

// TokenStats is the /token-stats payload minus the echoed token key. It
// contains ONLY sourceable fields: anything absent from the upstream payload
// is omitted entirely, never emitted as null. Market cap, FDV and ATH/ATL are
// never zero; volumes, supply and holders can be.
type TokenStats struct {
	// SupplyOnStellar is the raw upstream supply scaled by decimals
	// (default 7 when absent) — the Stellar-scoped issued amount, which is
	// NOT a global circulating supply.
	SupplyOnStellar *string `json:"supplyOnStellar,omitempty"`
	// Holders is trustlines.funded.
	Holders *int64 `json:"holders,omitempty"`

	MarketCap             *float64 `json:"marketCap,omitempty"`
	FullyDilutedValuation *float64 `json:"fullyDilutedValuation,omitempty"`
	// MarketCapScope says what MarketCap and FullyDilutedValuation measure:
	// MarketCapScopeGlobal or MarketCapScopeStellar. Set only when one of
	// them is present.
	MarketCapScope string   `json:"marketCapScope,omitempty"`
	DailyVolume    *float64 `json:"dailyVolume,omitempty"`
	WeeklyVolume   *float64 `json:"weeklyVolume,omitempty"`
	AllTimeHigh    *float64 `json:"allTimeHigh,omitempty"`
	AllTimeLow     *float64 `json:"allTimeLow,omitempty"`
}

const (
	MarketCapScopeGlobal  = "global"
	MarketCapScopeStellar = "stellar"
)

type TokenStatsService interface {
	Service
	GetTokenStats(ctx context.Context, canonical, network string) (*TokenStats, error)
}

// AssetSearchService serves StellarExpert's /asset list (searches and sorted
// lists such as trending) through our API key and a shared cache.
type AssetSearchService interface {
	Service
	// SearchAssets returns StellarExpert's /asset response body for params,
	// which is the client's query minus `network`. Params the service refuses
	// return an error wrapping services.ErrInvalidAssetSearchParams.
	SearchAssets(ctx context.Context, network string, params url.Values) (json.RawMessage, error)
}
