package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"math/big"
	"net/http"
	"strings"

	"github.com/stellar/go-stellar-sdk/strkey"

	"github.com/stellar/freighter-backend-v2/internal/api/httperror"
	response "github.com/stellar/freighter-backend-v2/internal/api/httpresponse"
	"github.com/stellar/freighter-backend-v2/internal/api/middleware"
	"github.com/stellar/freighter-backend-v2/internal/auth"
	"github.com/stellar/freighter-backend-v2/internal/logger"
	"github.com/stellar/freighter-backend-v2/internal/metrics"
	"github.com/stellar/freighter-backend-v2/internal/services/swap"
	"github.com/stellar/freighter-backend-v2/internal/types"
)

// maxStroops caps classic amounts, which are XDR Int64 stroops. Read-only.
var maxStroops = big.NewInt(math.MaxInt64)

type SwapHandler struct {
	svc types.SwapService
}

func NewSwapHandler(svc types.SwapService) *SwapHandler {
	return &SwapHandler{svc: svc}
}

// requireToken rejects requests without a Bearer token, even under permissive
// auth, to keep anonymous callers off a route where each quote spends LI.FI
// quota. It is not a quota guard: tokens are self-signed, so any client that
// speaks the auth protocol gets through. The auth middleware has already 401ed
// every Bearer token except a valid one or a correctly signed one from a
// device with a wrong clock. Delete once auth is strict.
func requireToken(r *http.Request) *httperror.HttpError {
	if !auth.HasBearerToken(r) {
		return httperror.Unauthorized("unauthorized", nil)
	}
	return nil
}

func swapBadRequest(msg string) *httperror.HttpError {
	return httperror.BadRequest(msg, errors.New(msg))
}

// Bounds on a swap request. A build body echoes the quoted route, and a
// LI.FI route is decoded from one Stellar transaction, so maxSwapElements
// (its paths and hops together, each an element of an array) must stay above
// what mainnet's transaction size limit lets a distribution hold, a few
// hundred hops; and maxSwapBodyBytes must hold that many fully populated
// hops.
const (
	maxSwapBodyBytes = 256 << 10
	maxSwapElements  = 1024
)

// decodeSwapBody bounds decoder work and the structs built, not the bytes
// held: the auth verifier has already read the whole body, within the
// server-wide limit, to hash it. Every path and hop is an array element, and
// json.Unmarshal builds one value per element whatever it is (a null is a
// zero value), so the body's array elements are counted before it is decoded
// and a body with too many is refused without building any of them.
func decodeSwapBody(w http.ResponseWriter, r *http.Request, dst any) *httperror.HttpError {
	// A declared length over the limit is refused without reading.
	if r.ContentLength > maxSwapBodyBytes {
		return httperror.RequestEntityTooLarge("Request body too large", nil)
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxSwapBodyBytes))
	if err != nil {
		if middleware.IsMaxBytesError(err) {
			return httperror.RequestEntityTooLarge("Request body too large", err)
		}
		return httperror.BadRequest("invalid request body", err)
	}
	n, err := countElements(body, maxSwapElements+1)
	if err != nil {
		return httperror.BadRequest("invalid request body", err)
	}
	if n > maxSwapElements {
		return swapBadRequest("too many paths or hops")
	}
	// json.Unmarshal, unlike Decoder.Decode, refuses trailing data.
	if err := json.Unmarshal(body, dst); err != nil {
		return httperror.BadRequest("invalid request body", err)
	}
	return nil
}

// countElements counts the elements of every array in b, stopping at limit.
// A token scan builds no values, so its cost is bounded by the body size.
// UseNumber keeps Token() from refusing a number json.Unmarshal would accept;
// any other error means the scan stopped early, so its count proves nothing.
func countElements(b []byte, limit int) (int, error) {
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	var inArray []bool // one entry per open container
	n := 0
	for n < limit {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			return n, nil
		}
		if err != nil {
			return n, err
		}
		d, isDelim := tok.(json.Delim)
		if isDelim && (d == ']' || d == '}') {
			inArray = inArray[:len(inArray)-1]
			continue
		}
		if len(inArray) > 0 && inArray[len(inArray)-1] {
			n++
		}
		if isDelim {
			inArray = append(inArray, d == '[')
		}
	}
	return n, nil
}

// unitsFor is the precision an amount is checked at here. A token's decimals
// are only known to the source, so its amount is checked at its own precision.
func unitsFor(a swap.Asset, amount string) int {
	if a.IsClassic() {
		return swap.ClassicDecimals
	}
	_, frac, _ := strings.Cut(amount, ".")
	return len(frac)
}

// validateSwapCommon checks the fields shared by both routes. Fixed messages
// only: ParseAsset errors echo user input.
func validateSwapCommon(network, account, from, to, amount string) *httperror.HttpError {
	if !isValidNetwork(network) {
		return swapBadRequest("invalid network")
	}
	if !strkey.IsValidEd25519PublicKey(account) {
		return swapBadRequest("invalid account")
	}
	fromAsset, err := swap.ParseAsset(from)
	if err != nil {
		return swapBadRequest("invalid fromAsset")
	}
	toAsset, err := swap.ParseAsset(to)
	if err != nil {
		return swapBadRequest("invalid toAsset")
	}
	// Compare contract IDs, not strings: "XLM" and the native contract ID are
	// the same asset.
	fromID, err := fromAsset.ContractID(network)
	if err != nil {
		return swapBadRequest("invalid fromAsset")
	}
	toID, err := toAsset.ContractID(network)
	if err != nil {
		return swapBadRequest("invalid toAsset")
	}
	if fromID == toID {
		return swapBadRequest("fromAsset and toAsset must differ")
	}
	units, err := swap.ParseUnits(amount, unitsFor(fromAsset, amount))
	if err != nil {
		return swapBadRequest("invalid amount")
	}
	if fromAsset.IsClassic() {
		if units.Cmp(maxStroops) > 0 {
			return swapBadRequest("invalid amount")
		}
	}
	return nil
}

// Quotes handles POST /api/v1/swap/quotes.
func (h *SwapHandler) Quotes(w http.ResponseWriter, r *http.Request) error {
	if herr := requireToken(r); herr != nil {
		return herr
	}
	var req types.SwapQuoteRequest
	if herr := decodeSwapBody(w, r, &req); herr != nil {
		return herr
	}
	req.Network = r.URL.Query().Get("network")
	if herr := validateSwapCommon(req.Network, req.Account, req.FromAsset, req.ToAsset, req.Amount); herr != nil {
		return herr
	}
	if req.Mode != types.SwapModeSend && req.Mode != types.SwapModeReceive {
		return swapBadRequest("invalid mode")
	}

	out, err := h.svc.Quote(r.Context(), req)
	if err != nil {
		logger.ErrorWithContext(r.Context(), "swap quote failed", "network", req.Network, "error", err)
		return mapSwapError(err, false)
	}
	w.Header().Set("Content-Type", "application/json")
	return response.OK(w, HttpResponse{Data: out})
}

// Build handles POST /api/v1/swap/tx.
func (h *SwapHandler) Build(w http.ResponseWriter, r *http.Request) error {
	if herr := requireToken(r); herr != nil {
		return herr
	}
	var req types.SwapBuildRequest
	if herr := decodeSwapBody(w, r, &req); herr != nil {
		return herr
	}
	req.Network = r.URL.Query().Get("network")
	if herr := validateSwapCommon(req.Network, req.Account, req.FromAsset, req.ToAsset, req.Amount); herr != nil {
		return herr
	}
	if !swap.IsSource(req.Source) {
		return swapBadRequest("invalid source")
	}
	// validateSwapCommon already parsed both assets.
	toAsset, _ := swap.ParseAsset(req.ToAsset)
	if _, err := swap.ParseUnits(req.MinOut, unitsFor(toAsset, req.MinOut)); err != nil {
		return swapBadRequest("invalid minOut")
	}
	fee, err := swap.ParseUnits(req.Fee, swap.ClassicDecimals)
	if err != nil || fee.Cmp(maxStroops) > 0 {
		return swapBadRequest("invalid fee")
	}

	if _, err = swap.SlippageFraction(req.Slippage); err != nil {
		return swapBadRequest("invalid slippage")
	}
	if req.Timeout < 1 || req.Timeout > swap.MaxTimeoutSeconds {
		return swapBadRequest("invalid timeout")
	}

	out, err := h.svc.Build(r.Context(), req)
	if err != nil {
		logger.ErrorWithContext(r.Context(), "swap build failed", "account", req.Account, "source", req.Source, "error", err)
		return mapSwapError(err, true)
	}
	w.Header().Set("Content-Type", "application/json")
	return response.OK(w, HttpResponse{Data: out})
}

func mapSwapError(err error, build bool) *httperror.HttpError {
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return httperror.ServiceUnavailable("swap temporarily unavailable", err)
	case errors.Is(err, context.Canceled):
		return httperror.ClientClosedRequest("client closed request", err)
	case errors.Is(err, swap.ErrAllSourcesFailed):
		return httperror.BadGateway("swap sources unavailable", err)
	case errors.Is(err, swap.ErrAccountNotFound):
		return httperror.BadRequest("account not found", err)
	case errors.Is(err, swap.ErrUnsupportedToken):
		return httperror.BadRequest("unsupported token", err)
	case errors.Is(err, swap.ErrBadRequest):
		return httperror.BadRequest("invalid swap request", err)
	case errors.Is(err, swap.ErrCheckFailed):
		return httperror.BadGateway("swap transaction check failed", err)
	case errors.Is(err, swap.ErrLifiMissingTx):
		return httperror.BadGateway("swap source returned no transaction", err)
	case errors.Is(err, swap.ErrQuoteMoved):
		return httperror.Conflict("quote_moved", err)
	case build && (errors.Is(err, swap.ErrNoRoute) || errors.Is(err, swap.ErrInsufficientBalance)):
		return httperror.Conflict("quote_moved", err)
	case errors.As(err, new(*metrics.UpstreamError)), errors.Is(err, swap.ErrRateLimited):
		return httperror.BadGateway("swap source unavailable", err)
	}
	return httperror.InternalServerError("swap failed", err)
}
