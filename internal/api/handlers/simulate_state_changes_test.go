// ABOUTME: Unit tests for the simulate-state-changes handler.
// ABOUTME: Drives the handler with MockWalletBackendService to assert status, body shape, and error mapping.
package handlers

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stellar/go-stellar-sdk/xdr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/stellar/freighter-backend-v2/internal/api/httperror"
	"github.com/stellar/freighter-backend-v2/internal/metrics"
	"github.com/stellar/freighter-backend-v2/internal/types"
	"github.com/stellar/freighter-backend-v2/internal/utils"
)

func simulateRequest(target, body string) *http.Request {
	return httptest.NewRequest(http.MethodPost, target, strings.NewReader(body))
}

func TestSimulateStateChanges_Handler(t *testing.T) {
	t.Parallel()

	t.Run("happy path 200 forwards the XDR and network", func(t *testing.T) {
		t.Parallel()
		opIndex := int32(0)
		authEntryIndex := 1
		var gotXDR, gotAccount, gotNetwork string
		mockSvc := &utils.MockWalletBackendService{
			PreviewTransactionFunc: func(_ context.Context, transactionXDR, accountAddress, network string) (*types.TransactionPreview, error) {
				gotXDR, gotAccount, gotNetwork = transactionXDR, accountAddress, network
				return &types.TransactionPreview{
					LatestLedger: 123,
					StateChanges: []types.SimulatedStateChange{
						&types.SimulatedBalanceChange{
							SimulatedStateChangeBase: types.SimulatedStateChangeBase{Variant: "BalanceChange", Type: "BALANCE", Reason: "DEBIT", AccountAddress: "GSENDER", OperationIndex: &opIndex},
							TokenID:                  "CUSDC", Amount: "5000000",
						},
					},
					Tokens:            []types.SimulatedToken{},
					CallsCompared:     true,
					CallsNotPreviewed: []types.CallNotPreviewed{{AuthEntryIndex: &authEntryIndex, ContractID: "CPOOL", Function: "claim", Path: []int{0}}},
				}, nil
			},
		}
		rr := httptest.NewRecorder()
		err := NewSimulateStateChangesHandler(mockSvc).SimulateStateChanges(rr, simulateRequest("/x?network=TESTNET", `{"transaction_xdr":"AAAA","account_address":"GBTYAFHGNZSTE4VBWZYAGB3SRGJEPTI5I4Y22KZ4JTVAN56LESB6JZOF"}`))
		require.NoError(t, err)
		assert.Equal(t, http.StatusOK, rr.Code)
		assert.Equal(t, "AAAA", gotXDR)
		assert.Equal(t, "GBTYAFHGNZSTE4VBWZYAGB3SRGJEPTI5I4Y22KZ4JTVAN56LESB6JZOF", gotAccount)
		assert.Equal(t, types.TESTNET, gotNetwork)
		assert.JSONEq(t, `{"data": {
			"latest_ledger": 123,
			"state_changes": [{"variant": "BalanceChange", "type": "BALANCE", "reason": "DEBIT", "account_address": "GSENDER", "operation_index": 0, "token_id": "CUSDC", "amount": "5000000"}],
			"tokens": [],
			"calls_compared": true,
			"calls_not_previewed": [{"auth_entry_index": 1, "contract_id": "CPOOL", "function": "claim", "path": [0]}]
		}}`, rr.Body.String())
	})

	t.Run("a muxed account_address is resolved to its base account", func(t *testing.T) {
		t.Parallel()
		var base xdr.MuxedAccount
		require.NoError(t, base.SetAddress("GBTYAFHGNZSTE4VBWZYAGB3SRGJEPTI5I4Y22KZ4JTVAN56LESB6JZOF"))
		muxed := xdr.MuxedAccount{
			Type:     xdr.CryptoKeyTypeKeyTypeMuxedEd25519,
			Med25519: &xdr.MuxedAccountMed25519{Id: 7, Ed25519: *base.Ed25519},
		}
		var gotAccount string
		mockSvc := &utils.MockWalletBackendService{
			PreviewTransactionFunc: func(_ context.Context, _, accountAddress, _ string) (*types.TransactionPreview, error) {
				gotAccount = accountAddress
				return &types.TransactionPreview{StateChanges: []types.SimulatedStateChange{}, Tokens: []types.SimulatedToken{}}, nil
			},
		}
		body := `{"transaction_xdr":"AAAA","account_address":"` + muxed.Address() + `"}`
		err := NewSimulateStateChangesHandler(mockSvc).SimulateStateChanges(httptest.NewRecorder(), simulateRequest("/x?network=PUBLIC", body))
		require.NoError(t, err)
		assert.Equal(t, "GBTYAFHGNZSTE4VBWZYAGB3SRGJEPTI5I4Y22KZ4JTVAN56LESB6JZOF", gotAccount)
	})

	t.Run("a contract account_address is accepted as is", func(t *testing.T) {
		t.Parallel()
		const contract = "CBIELTK6YBZJU5UP2WWQEUCYKLPU6AUNZ2BQ4WWFEIE3USCIHMXQDAMA"
		var gotAccount string
		mockSvc := &utils.MockWalletBackendService{
			PreviewTransactionFunc: func(_ context.Context, _, accountAddress, _ string) (*types.TransactionPreview, error) {
				gotAccount = accountAddress
				return &types.TransactionPreview{StateChanges: []types.SimulatedStateChange{}, Tokens: []types.SimulatedToken{}}, nil
			},
		}
		body := `{"transaction_xdr":"AAAA","account_address":"` + contract + `"}`
		err := NewSimulateStateChangesHandler(mockSvc).SimulateStateChanges(httptest.NewRecorder(), simulateRequest("/x?network=PUBLIC", body))
		require.NoError(t, err)
		assert.Equal(t, contract, gotAccount)
	})

	t.Run("auth_entry_xdr goes to the auth entry preview", func(t *testing.T) {
		t.Parallel()
		var gotEntry, gotAccount, gotNetwork string
		mockSvc := &utils.MockWalletBackendService{
			PreviewTransactionFunc: func(context.Context, string, string, string) (*types.TransactionPreview, error) {
				t.Error("the transaction preview must not be called")
				return nil, nil
			},
			PreviewAuthEntryFunc: func(_ context.Context, authEntryXDR, accountAddress, network string) (*types.TransactionPreview, error) {
				gotEntry, gotAccount, gotNetwork = authEntryXDR, accountAddress, network
				expiration := uint32(700)
				return &types.TransactionPreview{
					LatestLedger: 9, StateChanges: []types.SimulatedStateChange{}, Tokens: []types.SimulatedToken{}, CallsCompared: true,
					CallsNotPreviewed: []types.CallNotPreviewed{
						{ContractID: "CTOKEN", Function: "approve", Path: []int{0, 1}, Effect: &types.CallEffect{
							Type: types.CallEffectApprove, TokenID: "CTOKEN", From: "GFROM", Spender: "CSPENDER", Amount: "5", ExpirationLedger: &expiration,
						}},
						{ContractID: "CPOOL", Function: "claim", Path: []int{}},
					},
				}, nil
			},
		}
		rr := httptest.NewRecorder()
		err := NewSimulateStateChangesHandler(mockSvc).SimulateStateChanges(rr, simulateRequest("/x?network=TESTNET", `{"auth_entry_xdr":"BBBB","account_address":"GBTYAFHGNZSTE4VBWZYAGB3SRGJEPTI5I4Y22KZ4JTVAN56LESB6JZOF"}`))
		require.NoError(t, err)
		assert.Equal(t, http.StatusOK, rr.Code)
		assert.Equal(t, "BBBB", gotEntry)
		assert.Equal(t, "GBTYAFHGNZSTE4VBWZYAGB3SRGJEPTI5I4Y22KZ4JTVAN56LESB6JZOF", gotAccount)
		assert.Equal(t, types.TESTNET, gotNetwork)
		assert.JSONEq(t, `{"data": {"latest_ledger": 9, "state_changes": [], "tokens": [], "calls_compared": true, "calls_not_previewed": [
			{"contract_id": "CTOKEN", "function": "approve", "path": [0, 1], "effect": {
				"type": "APPROVE", "token_id": "CTOKEN", "from": "GFROM", "spender": "CSPENDER", "amount": "5", "expiration_ledger": 700
			}},
			{"contract_id": "CPOOL", "function": "claim", "path": []}
		]}}`, rr.Body.String())
	})

	t.Run("an auth entry the preview covers has an empty calls_not_previewed", func(t *testing.T) {
		t.Parallel()
		mockSvc := &utils.MockWalletBackendService{
			PreviewAuthEntryResult: &types.TransactionPreview{
				LatestLedger: 9, StateChanges: []types.SimulatedStateChange{}, Tokens: []types.SimulatedToken{}, CallsCompared: true,
				CallsNotPreviewed: []types.CallNotPreviewed{},
			},
		}
		rr := httptest.NewRecorder()
		err := NewSimulateStateChangesHandler(mockSvc).SimulateStateChanges(rr, simulateRequest("/x?network=TESTNET", `{"auth_entry_xdr":"BBBB","account_address":"GBTYAFHGNZSTE4VBWZYAGB3SRGJEPTI5I4Y22KZ4JTVAN56LESB6JZOF"}`))
		require.NoError(t, err)
		assert.JSONEq(t, `{"data": {"latest_ledger": 9, "state_changes": [], "tokens": [], "calls_compared": true, "calls_not_previewed": []}}`, rr.Body.String())
	})

	t.Run("an unusable auth entry is a 400 with its code", func(t *testing.T) {
		t.Parallel()
		mockSvc := &utils.MockWalletBackendService{
			PreviewAuthEntryFunc: func(context.Context, string, string, string) (*types.TransactionPreview, error) {
				return nil, &types.SimulationRejectedError{Code: types.SimulationCodeInvalidAuthEntryXDR, Message: "cannot read"}
			},
		}
		err := NewSimulateStateChangesHandler(mockSvc).SimulateStateChanges(httptest.NewRecorder(), simulateRequest("/x?network=PUBLIC", `{"auth_entry_xdr":"BBBB","account_address":"GBTYAFHGNZSTE4VBWZYAGB3SRGJEPTI5I4Y22KZ4JTVAN56LESB6JZOF"}`))
		var herr *httperror.HttpError
		require.True(t, errors.As(err, &herr), "expected HttpError, got %v", err)
		assert.Equal(t, http.StatusBadRequest, herr.StatusCode)
		assert.Equal(t, types.SimulationCodeInvalidAuthEntryXDR, herr.Extras["code"])
	})

	badRequests := []struct {
		name, target, body string
	}{
		{"missing network", "/x", `{"transaction_xdr":"AAAA","account_address":"GBTYAFHGNZSTE4VBWZYAGB3SRGJEPTI5I4Y22KZ4JTVAN56LESB6JZOF"}`},
		{"unsupported network", "/x?network=FUTURENET", `{"transaction_xdr":"AAAA","account_address":"GBTYAFHGNZSTE4VBWZYAGB3SRGJEPTI5I4Y22KZ4JTVAN56LESB6JZOF"}`},
		{"malformed JSON", "/x?network=PUBLIC", `{`},
		{"missing transaction_xdr", "/x?network=PUBLIC", `{"account_address":"GBTYAFHGNZSTE4VBWZYAGB3SRGJEPTI5I4Y22KZ4JTVAN56LESB6JZOF"}`},
		{"empty transaction_xdr", "/x?network=PUBLIC", `{"transaction_xdr":"","account_address":"GBTYAFHGNZSTE4VBWZYAGB3SRGJEPTI5I4Y22KZ4JTVAN56LESB6JZOF"}`},
		{"both transaction_xdr and auth_entry_xdr", "/x?network=PUBLIC", `{"transaction_xdr":"AAAA","auth_entry_xdr":"BBBB","account_address":"GBTYAFHGNZSTE4VBWZYAGB3SRGJEPTI5I4Y22KZ4JTVAN56LESB6JZOF"}`},
		{"auth_entry_xdr without account_address", "/x?network=PUBLIC", `{"auth_entry_xdr":"BBBB"}`},
		{"missing account_address", "/x?network=PUBLIC", `{"transaction_xdr":"AAAA"}`},
		{"invalid account_address", "/x?network=PUBLIC", `{"transaction_xdr":"AAAA","account_address":"GNOTANADDRESS"}`},
	}
	for _, tc := range badRequests {
		t.Run(tc.name+" is a 400 without calling the service", func(t *testing.T) {
			t.Parallel()
			mockSvc := &utils.MockWalletBackendService{
				PreviewTransactionFunc: func(context.Context, string, string, string) (*types.TransactionPreview, error) {
					t.Error("service must not be called")
					return nil, nil
				},
				PreviewAuthEntryFunc: func(context.Context, string, string, string) (*types.TransactionPreview, error) {
					t.Error("service must not be called")
					return nil, nil
				},
			}
			err := NewSimulateStateChangesHandler(mockSvc).SimulateStateChanges(httptest.NewRecorder(), simulateRequest(tc.target, tc.body))
			var herr *httperror.HttpError
			require.True(t, errors.As(err, &herr), "expected HttpError, got %v", err)
			assert.Equal(t, http.StatusBadRequest, herr.StatusCode)
		})
	}

	t.Run("malformed JSON does not echo the decoder error", func(t *testing.T) {
		t.Parallel()
		err := NewSimulateStateChangesHandler(&utils.MockWalletBackendService{}).SimulateStateChanges(httptest.NewRecorder(), simulateRequest("/x?network=PUBLIC", `{`))
		var herr *httperror.HttpError
		require.True(t, errors.As(err, &herr), "expected HttpError, got %v", err)
		assert.Equal(t, "invalid JSON", herr.Message)
	})

	t.Run("data after the JSON object", func(t *testing.T) {
		t.Parallel()
		const valid = `{"transaction_xdr":"AAAA","account_address":"GBTYAFHGNZSTE4VBWZYAGB3SRGJEPTI5I4Y22KZ4JTVAN56LESB6JZOF"}`
		result := &types.TransactionPreview{StateChanges: []types.SimulatedStateChange{}, Tokens: []types.SimulatedToken{}}
		for name, tc := range map[string]struct {
			body   string
			status int
		}{
			"whitespace within the limit is accepted": {valid + "\n  ", http.StatusOK},
			"whitespace past the limit is a 413":      {valid + strings.Repeat(" ", 8192), http.StatusRequestEntityTooLarge},
			"a second value is a 400":                 {valid + `{}`, http.StatusBadRequest},
		} {
			rr := httptest.NewRecorder()
			req := simulateRequest("/x?network=PUBLIC", tc.body)
			req.Body = http.MaxBytesReader(rr, req.Body, 1024)
			err := NewSimulateStateChangesHandler(&utils.MockWalletBackendService{PreviewTransactionResult: result}).SimulateStateChanges(rr, req)
			if tc.status == http.StatusOK {
				require.NoError(t, err, name)
				continue
			}
			var herr *httperror.HttpError
			require.True(t, errors.As(err, &herr), "%s: expected HttpError, got %v", name, err)
			assert.Equal(t, tc.status, herr.StatusCode, name)
		}
	})

	rejections := []struct {
		code   string
		status int
	}{
		{types.SimulationCodeInvalidTransactionXDR, http.StatusBadRequest},
		{types.SimulationCodeUnsupportedTransaction, http.StatusUnprocessableEntity},
		{types.SimulationCodeSimulationFailed, http.StatusUnprocessableEntity},
		{types.SimulationCodeAuthEntryInsufficient, http.StatusUnprocessableEntity},
	}
	for _, tc := range rejections {
		t.Run(tc.code+" carries its code in extras", func(t *testing.T) {
			t.Parallel()
			mockSvc := &utils.MockWalletBackendService{
				PreviewTransactionError: &types.SimulationRejectedError{Code: tc.code, Message: "cannot preview"},
			}
			err := NewSimulateStateChangesHandler(mockSvc).SimulateStateChanges(httptest.NewRecorder(), simulateRequest("/x?network=PUBLIC", `{"transaction_xdr":"AAAA","account_address":"GBTYAFHGNZSTE4VBWZYAGB3SRGJEPTI5I4Y22KZ4JTVAN56LESB6JZOF"}`))
			var herr *httperror.HttpError
			require.True(t, errors.As(err, &herr), "expected HttpError, got %v", err)
			assert.Equal(t, tc.status, herr.StatusCode)
			assert.Equal(t, "cannot preview", herr.Message)
			assert.Equal(t, tc.code, herr.Extras["code"])
		})
	}

	upstream := []struct {
		name   string
		err    error
		status int
	}{
		{"timeout", context.DeadlineExceeded, http.StatusGatewayTimeout},
		{"upstream error", &metrics.UpstreamError{Kind: "graphql_error", Err: errors.New("boom")}, http.StatusBadGateway},
		{"unknown error", errors.New("boom"), http.StatusInternalServerError},
	}
	for _, tc := range upstream {
		t.Run(tc.name+" maps through translateServiceError", func(t *testing.T) {
			t.Parallel()
			mockSvc := &utils.MockWalletBackendService{PreviewTransactionError: tc.err}
			err := NewSimulateStateChangesHandler(mockSvc).SimulateStateChanges(httptest.NewRecorder(), simulateRequest("/x?network=PUBLIC", `{"transaction_xdr":"AAAA","account_address":"GBTYAFHGNZSTE4VBWZYAGB3SRGJEPTI5I4Y22KZ4JTVAN56LESB6JZOF"}`))
			var herr *httperror.HttpError
			require.True(t, errors.As(err, &herr), "expected HttpError, got %v", err)
			assert.Equal(t, tc.status, herr.StatusCode)
			assert.Nil(t, herr.Extras)
		})
	}
}
