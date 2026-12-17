// ABOUTME: HTTP handler for POST /api/v1/simulate-state-changes, the preview of an unsubmitted transaction or auth entry.
// ABOUTME: Validates the request and maps the "cannot preview" codes to 4xx responses.
package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/stellar/go-stellar-sdk/xdr"

	"github.com/stellar/freighter-backend-v2/internal/api/httperror"
	response "github.com/stellar/freighter-backend-v2/internal/api/httpresponse"
	"github.com/stellar/freighter-backend-v2/internal/api/middleware"
	"github.com/stellar/freighter-backend-v2/internal/types"
	"github.com/stellar/freighter-backend-v2/internal/utils"
)

// SimulateStateChangesContextTimeout caps each preview request. A preview that
// arrives later than this is no longer useful to the sign view.
const SimulateStateChangesContextTimeout = 3 * time.Second

type SimulateStateChangesHandler struct {
	WalletBackendService types.WalletBackendService
}

func NewSimulateStateChangesHandler(walletBackendService types.WalletBackendService) *SimulateStateChangesHandler {
	return &SimulateStateChangesHandler{WalletBackendService: walletBackendService}
}

// SimulateStateChangesRequest carries what to preview and the account asked to
// sign. Exactly one of TransactionXDR and AuthEntryXDR is set. AuthEntryXDR is
// the preimage a wallet signs for an auth entry. Only state changes on the
// account are returned. A muxed (M...) address is treated as its base account.
type SimulateStateChangesRequest struct {
	TransactionXDR string `json:"transaction_xdr"`
	AuthEntryXDR   string `json:"auth_entry_xdr"`
	AccountAddress string `json:"account_address"`
}

// SimulateStateChanges returns the state changes an unsubmitted transaction,
// or the call an auth entry allows, would produce on one account. A request
// that cannot be previewed is a 4xx whose extras.code says why.
func (h *SimulateStateChangesHandler) SimulateStateChanges(w http.ResponseWriter, r *http.Request) error {
	ctx, cancel := context.WithTimeout(r.Context(), SimulateStateChangesContextTimeout)
	defer cancel()

	network := r.URL.Query().Get("network")
	if !isValidWalletBackendNetwork(network) {
		return httperror.BadRequest(fmt.Sprintf("invalid network: must be %s or %s", types.PUBLIC, types.TESTNET), errors.New("invalid network"))
	}

	var req SimulateStateChangesRequest
	if err := decodeJSONBody(r.Body, &req); err != nil {
		if middleware.IsMaxBytesError(err) {
			return httperror.RequestEntityTooLarge("Request body too large", err)
		}
		return httperror.BadRequest("invalid JSON", err)
	}
	if (req.TransactionXDR == "") == (req.AuthEntryXDR == "") {
		errStr := "exactly one of transaction_xdr and auth_entry_xdr must be set"
		return httperror.BadRequest(errStr, errors.New(errStr))
	}

	accountAddress, ok := baseAccountAddress(req.AccountAddress)
	if !ok {
		errStr := "account_address must be a valid account or contract address"
		return httperror.BadRequest(errStr, errors.New(errStr))
	}

	var result any
	var err error
	if req.AuthEntryXDR != "" {
		result, err = h.WalletBackendService.PreviewAuthEntry(ctx, req.AuthEntryXDR, accountAddress, network)
	} else {
		result, err = h.WalletBackendService.PreviewTransaction(ctx, req.TransactionXDR, accountAddress, network)
	}
	if err != nil {
		var rejected *types.SimulationRejectedError
		if errors.As(err, &rejected) {
			return simulationRejectedHTTPError(rejected)
		}
		return translateServiceError(r.Context(), err, "simulated state changes", "", network)
	}

	w.Header().Set("Content-Type", "application/json")
	return response.OK(w, HttpResponse{Data: result})
}

// decodeJSONBody decodes a body that holds one JSON value and nothing else. It
// reads to the end of the body, so the body size limit applies to all of it.
func decodeJSONBody(body io.Reader, dest any) error {
	decoder := json.NewDecoder(body)
	if err := decoder.Decode(dest); err != nil {
		return err
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		if err == nil {
			err = errors.New("unexpected data after the JSON value")
		}
		return err
	}
	return nil
}

// baseAccountAddress returns the address state changes are recorded under:
// G... and C... addresses as given, and a muxed M... address as its base G...
// account. It reports false for anything else.
func baseAccountAddress(address string) (string, bool) {
	if utils.IsValidAccount(address) {
		return address, true
	}
	var muxed xdr.MuxedAccount
	if err := muxed.SetAddress(address); err != nil {
		return "", false
	}
	return muxed.ToAccountId().Address(), true
}

// simulationRejectedHTTPError maps a request that cannot be previewed to 400
// (the XDR cannot be used) or 422 (it can be read but not previewed).
func simulationRejectedHTTPError(rejected *types.SimulationRejectedError) *httperror.HttpError {
	status := http.StatusUnprocessableEntity
	switch rejected.Code {
	case types.SimulationCodeInvalidTransactionXDR, types.SimulationCodeInvalidAuthEntryXDR:
		status = http.StatusBadRequest
	}
	return httperror.NewHttpError(rejected.Message, rejected, status, map[string]interface{}{"code": rejected.Code})
}
