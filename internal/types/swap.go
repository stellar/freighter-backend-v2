package types

import "context"

const (
	SwapModeSend    = "send"
	SwapModeReceive = "receive"
)

// SwapQuoteRequest is a validated POST /api/v1/swap/quotes body plus the network.
type SwapQuoteRequest struct {
	Network   string `json:"-"`
	Account   string `json:"account"`
	Mode      string `json:"mode"`
	FromAsset string `json:"fromAsset"`
	ToAsset   string `json:"toAsset"`
	Amount    string `json:"amount"`
}

type SwapHop struct {
	Venue string `json:"venue"`
	From  string `json:"from"`
	To    string `json:"to"`
	Pool  string `json:"pool,omitempty"`
	// Icon is the venue's icon URL from the venue icons file; unset when it has none.
	// Set on LI.FI hops only: clients draw their own Stellar logo for the DEX.
	Icon string `json:"icon,omitempty"`
	// ToAmount is LI.FI's quote-time estimate of this hop's output, in To's
	// display units (not base units). Set on every hop of a route or on none.
	ToAmount string `json:"toAmount,omitempty"`
}

type SwapPath struct {
	Share string    `json:"share"`
	Hops  []SwapHop `json:"hops"`
}

type SwapFee struct {
	Name   string `json:"name"`
	Amount string `json:"amount"`
	Asset  string `json:"asset"`
}

type SwapRoute struct {
	Source     string     `json:"source"`
	FromAmount string     `json:"fromAmount"`
	ToAmount   string     `json:"toAmount"`
	Paths      []SwapPath `json:"paths"`
	Fees       []SwapFee  `json:"fees"`
	// ResourceFee is the Soroban resource fee in XLM, from a transaction the
	// source already simulated; the fee before review is it plus the inclusion fee.
	ResourceFee string `json:"resourceFee,omitempty"`
}

type SwapUnavailable struct {
	Source string `json:"source"`
	Reason string `json:"reason"`
}

type SwapQuotesResponse struct {
	Routes      []SwapRoute       `json:"routes"`
	Unavailable []SwapUnavailable `json:"unavailable"`
}

// SwapBuildRequest is a validated POST /api/v1/swap/tx body plus the network.
// Fee is the user's network fee setting in XLM, as Send uses it.
type SwapBuildRequest struct {
	Network   string     `json:"-"`
	Account   string     `json:"account"`
	Source    string     `json:"source"`
	FromAsset string     `json:"fromAsset"`
	ToAsset   string     `json:"toAsset"`
	Amount    string     `json:"amount"`
	MinOut    string     `json:"minOut"`
	Fee       string     `json:"fee"`
	Paths     []SwapPath `json:"paths,omitempty"`
	// Slippage is the user's tolerance in percent, 0-10 (e.g. "0.5"), required;
	// only the LI.FI source reads it.
	Slippage string `json:"slippage"`
	// Timeout is the user's transaction timeout in seconds, 1-86400, required.
	Timeout int64 `json:"timeout"`
}

type SwapBuildResponse struct {
	XDR           string `json:"xdr"`
	AddsTrustline bool   `json:"addsTrustline"`
}

type SwapService interface {
	Quote(ctx context.Context, req SwapQuoteRequest) (SwapQuotesResponse, error)
	Build(ctx context.Context, req SwapBuildRequest) (SwapBuildResponse, error)
}
