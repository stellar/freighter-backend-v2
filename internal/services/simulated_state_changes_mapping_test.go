// ABOUTME: Unit tests for the wbclient -> freighter mapping of simulated state changes.
// ABOUTME: Covers all 19 simulated variants and the result envelope.
package services

import (
	"encoding/json"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	wbtypes "github.com/stellar/wallet-backend/pkg/wbclient/types"

	"github.com/stellar/freighter-backend-v2/internal/types"
)

func TestMapSimulatedStateChange_AllVariants(t *testing.T) {
	t.Parallel()
	opIndex := int32(1)
	base := wbtypes.BaseSimulatedStateChangeFields{
		Category: wbtypes.StateChangeCategoryBalance, Reason: wbtypes.StateChangeReasonDebit,
		AccountAddress: "GACCOUNT", OperationIndex: &opIndex,
	}
	variantBase := func(v string) types.SimulatedStateChangeBase {
		return types.SimulatedStateChangeBase{Variant: v, Type: "BALANCE", Reason: "DEBIT", AccountAddress: "GACCOUNT", OperationIndex: &opIndex}
	}
	token, pool, muxed := "CTOKEN", "POOL", "42"

	cases := []struct {
		name string
		in   wbtypes.SimulatedStateChangeNode
		want types.SimulatedStateChange
	}{
		{
			"BalanceChange",
			&wbtypes.SimulatedBalanceChange{BaseSimulatedStateChangeFields: base, TokenID: token, Amount: "10", ToMuxedID: &muxed},
			&types.SimulatedBalanceChange{SimulatedStateChangeBase: variantBase("BalanceChange"), TokenID: token, Amount: "10", ToMuxedID: &muxed},
		},
		{
			"AccountCreatedChange",
			&wbtypes.SimulatedAccountCreatedChange{BaseSimulatedStateChangeFields: base, CreatorAddress: "GFUNDER"},
			&types.SimulatedAccountCreatedChange{SimulatedStateChangeBase: variantBase("AccountCreatedChange"), CreatorAddress: "GFUNDER"},
		},
		{
			"AccountMergedChange",
			&wbtypes.SimulatedAccountMergedChange{BaseSimulatedStateChangeFields: base, DestinationAddress: "GDEST"},
			&types.SimulatedAccountMergedChange{SimulatedStateChangeBase: variantBase("AccountMergedChange"), DestinationAddress: "GDEST"},
		},
		{
			"SignerAddedChange",
			&wbtypes.SimulatedSignerAddedChange{BaseSimulatedStateChangeFields: base, SignerAddress: "GSIGNER", NewWeight: 2},
			&types.SimulatedSignerAddedChange{SimulatedStateChangeBase: variantBase("SignerAddedChange"), SignerAddress: "GSIGNER", NewWeight: 2},
		},
		{
			"SignerUpdatedChange",
			&wbtypes.SimulatedSignerUpdatedChange{BaseSimulatedStateChangeFields: base, SignerAddress: "GSIGNER", OldWeight: 1, NewWeight: 2},
			&types.SimulatedSignerUpdatedChange{SimulatedStateChangeBase: variantBase("SignerUpdatedChange"), SignerAddress: "GSIGNER", OldWeight: 1, NewWeight: 2},
		},
		{
			"SignerRemovedChange",
			&wbtypes.SimulatedSignerRemovedChange{BaseSimulatedStateChangeFields: base, SignerAddress: "GSIGNER", OldWeight: 1},
			&types.SimulatedSignerRemovedChange{SimulatedStateChangeBase: variantBase("SignerRemovedChange"), SignerAddress: "GSIGNER", OldWeight: 1},
		},
		{
			"ThresholdChange",
			&wbtypes.SimulatedThresholdChange{BaseSimulatedStateChangeFields: base, Threshold: wbtypes.ThresholdLevel("MEDIUM"), OldThreshold: 1, NewThreshold: 2},
			&types.SimulatedThresholdChange{SimulatedStateChangeBase: variantBase("ThresholdChange"), Threshold: "MEDIUM", OldThreshold: 1, NewThreshold: 2},
		},
		{
			"AccountFlagsChange",
			&wbtypes.SimulatedAccountFlagsChange{BaseSimulatedStateChangeFields: base, Flags: []wbtypes.AccountFlag{wbtypes.AccountFlagAuthRequired}},
			&types.SimulatedAccountFlagsChange{SimulatedStateChangeBase: variantBase("AccountFlagsChange"), Flags: []string{"AUTH_REQUIRED"}},
		},
		{
			"HomeDomainSetChange",
			&wbtypes.SimulatedHomeDomainSetChange{BaseSimulatedStateChangeFields: base, HomeDomain: "a.com"},
			&types.SimulatedHomeDomainSetChange{SimulatedStateChangeBase: variantBase("HomeDomainSetChange"), HomeDomain: "a.com"},
		},
		{
			"HomeDomainUpdatedChange",
			&wbtypes.SimulatedHomeDomainUpdatedChange{BaseSimulatedStateChangeFields: base, OldHomeDomain: "a.com", NewHomeDomain: "b.com"},
			&types.SimulatedHomeDomainUpdatedChange{SimulatedStateChangeBase: variantBase("HomeDomainUpdatedChange"), OldHomeDomain: "a.com", NewHomeDomain: "b.com"},
		},
		{
			"HomeDomainClearedChange",
			&wbtypes.SimulatedHomeDomainClearedChange{BaseSimulatedStateChangeFields: base, OldHomeDomain: "a.com"},
			&types.SimulatedHomeDomainClearedChange{SimulatedStateChangeBase: variantBase("HomeDomainClearedChange"), OldHomeDomain: "a.com"},
		},
		{
			"DataEntryAddedChange",
			&wbtypes.SimulatedDataEntryAddedChange{BaseSimulatedStateChangeFields: base, Name: "k", Value: "dg=="},
			&types.SimulatedDataEntryAddedChange{SimulatedStateChangeBase: variantBase("DataEntryAddedChange"), Name: "k", Value: "dg=="},
		},
		{
			"DataEntryUpdatedChange",
			&wbtypes.SimulatedDataEntryUpdatedChange{BaseSimulatedStateChangeFields: base, Name: "k", OldValue: "YQ==", NewValue: "Yg=="},
			&types.SimulatedDataEntryUpdatedChange{SimulatedStateChangeBase: variantBase("DataEntryUpdatedChange"), Name: "k", OldValue: "YQ==", NewValue: "Yg=="},
		},
		{
			"DataEntryRemovedChange",
			&wbtypes.SimulatedDataEntryRemovedChange{BaseSimulatedStateChangeFields: base, Name: "k", OldValue: "YQ=="},
			&types.SimulatedDataEntryRemovedChange{SimulatedStateChangeBase: variantBase("DataEntryRemovedChange"), Name: "k", OldValue: "YQ=="},
		},
		{
			"AllowanceChange",
			&wbtypes.SimulatedAllowanceChange{BaseSimulatedStateChangeFields: base, TokenID: token, Spender: "GSPENDER", Amount: "5", ExpirationLedger: 99},
			&types.SimulatedAllowanceChange{SimulatedStateChangeBase: variantBase("AllowanceChange"), TokenID: token, Spender: "GSPENDER", Amount: "5", ExpirationLedger: 99},
		},
		{
			"TrustlineAddedChange",
			&wbtypes.SimulatedTrustlineAddedChange{BaseSimulatedStateChangeFields: base, TokenID: &token, Limit: "100"},
			&types.SimulatedTrustlineAddedChange{SimulatedStateChangeBase: variantBase("TrustlineAddedChange"), TokenID: &token, Limit: "100"},
		},
		{
			"TrustlineUpdatedChange",
			&wbtypes.SimulatedTrustlineUpdatedChange{BaseSimulatedStateChangeFields: base, LiquidityPoolID: &pool, OldLimit: "100", NewLimit: "200"},
			&types.SimulatedTrustlineUpdatedChange{SimulatedStateChangeBase: variantBase("TrustlineUpdatedChange"), LiquidityPoolID: &pool, OldLimit: "100", NewLimit: "200"},
		},
		{
			"TrustlineRemovedChange",
			&wbtypes.SimulatedTrustlineRemovedChange{BaseSimulatedStateChangeFields: base, TokenID: &token},
			&types.SimulatedTrustlineRemovedChange{SimulatedStateChangeBase: variantBase("TrustlineRemovedChange"), TokenID: &token},
		},
		{
			"BalanceAuthorizationChange",
			&wbtypes.SimulatedBalanceAuthorizationChange{BaseSimulatedStateChangeFields: base, TokenID: &token, Flags: []wbtypes.TrustlineFlag{"AUTHORIZED"}},
			&types.SimulatedBalanceAuthorizationChange{SimulatedStateChangeBase: variantBase("BalanceAuthorizationChange"), TokenID: &token, Flags: []string{"AUTHORIZED"}},
		},
	}
	require.Len(t, cases, 19, "one case per simulated variant")

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tc.want, mapSimulatedStateChange(tc.in))
		})
	}
}

func TestMapTransactionPreview_Envelope(t *testing.T) {
	t.Parallel()
	code := "USDC"

	t.Run("copies ledger, state changes and tokens", func(t *testing.T) {
		t.Parallel()
		opIndex := int32(0)
		got := mapTransactionPreview(&wbtypes.SimulatedStateChanges{
			LatestLedger: 7,
			StateChanges: []wbtypes.SimulatedStateChangeNode{
				&wbtypes.SimulatedBalanceChange{BaseSimulatedStateChangeFields: wbtypes.BaseSimulatedStateChangeFields{AccountAddress: "GFEE"}, TokenID: "CXLM", Amount: "100"},
				nil,
				&wbtypes.SimulatedBalanceChange{BaseSimulatedStateChangeFields: wbtypes.BaseSimulatedStateChangeFields{AccountAddress: "GSENDER", OperationIndex: &opIndex}, TokenID: "CUSDC", Amount: "5"},
			},
			Tokens: []wbtypes.SimulatedTokenMetadata{{TokenID: "CUSDC", Code: &code, Decimals: 7}},
		}, "GSENDER")
		assert.Equal(t, uint32(7), got.LatestLedger)
		require.Len(t, got.StateChanges, 1, "the fee row and nil entries are skipped")
		debit, ok := got.StateChanges[0].(*types.SimulatedBalanceChange)
		require.True(t, ok)
		assert.Equal(t, "GSENDER", debit.AccountAddress)
		require.NotNil(t, debit.OperationIndex)
		assert.Equal(t, []types.SimulatedToken{{TokenID: "CUSDC", Code: &code, Decimals: 7}}, got.Tokens)
	})

	t.Run("a result with only the fee row maps to no state changes", func(t *testing.T) {
		t.Parallel()
		got := mapTransactionPreview(&wbtypes.SimulatedStateChanges{
			StateChanges: []wbtypes.SimulatedStateChangeNode{
				&wbtypes.SimulatedBalanceChange{BaseSimulatedStateChangeFields: wbtypes.BaseSimulatedStateChangeFields{AccountAddress: "GFEE"}, TokenID: "CXLM", Amount: "100"},
			},
		}, "GFEE")
		assert.NotNil(t, got.StateChanges)
		assert.Empty(t, got.StateChanges)
	})

	t.Run("a type this service does not know is an Unknown row with the base fields", func(t *testing.T) {
		t.Parallel()
		opIndex := int32(1)
		got := mapTransactionPreview(&wbtypes.SimulatedStateChanges{
			StateChanges: []wbtypes.SimulatedStateChangeNode{
				&futureSimulatedChange{BaseSimulatedStateChangeFields: wbtypes.BaseSimulatedStateChangeFields{
					Category: "BALANCE", Reason: "DEBIT", AccountAddress: "GSIGNER", OperationIndex: &opIndex,
				}},
			},
		}, "GSIGNER")
		require.Len(t, got.StateChanges, 1)
		assert.Equal(t, &types.SimulatedStateChangeBase{
			Variant: types.SimulatedVariantUnknown, Type: "BALANCE", Reason: "DEBIT", AccountAddress: "GSIGNER", OperationIndex: &opIndex,
		}, got.StateChanges[0])

		encoded, err := json.Marshal(got.StateChanges[0])
		require.NoError(t, err)
		assert.JSONEq(t, `{"variant": "Unknown", "type": "BALANCE", "reason": "DEBIT", "account_address": "GSIGNER", "operation_index": 1}`, string(encoded))
	})

	t.Run("sorts rows by operation and keeps their order within one", func(t *testing.T) {
		t.Parallel()
		row := func(opIndex int32, amount string) *wbtypes.SimulatedBalanceChange {
			return &wbtypes.SimulatedBalanceChange{
				BaseSimulatedStateChangeFields: wbtypes.BaseSimulatedStateChangeFields{AccountAddress: "GSIGNER", OperationIndex: &opIndex},
				TokenID:                        "CUSDC", Amount: amount,
			}
		}
		source := []wbtypes.SimulatedStateChangeNode{row(2, "a"), row(0, "b"), row(1, "c"), row(0, "d"), row(2, "e")}
		got := mapTransactionPreview(&wbtypes.SimulatedStateChanges{StateChanges: source}, "GSIGNER")

		var order []string
		for _, stateChange := range got.StateChanges {
			balance, ok := stateChange.(*types.SimulatedBalanceChange)
			require.True(t, ok)
			order = append(order, fmt.Sprintf("%d%s", *balance.OperationIndex, balance.Amount))
		}
		assert.Equal(t, []string{"0b", "0d", "1c", "2a", "2e"}, order)
		assert.Equal(t, "a", source[0].(*wbtypes.SimulatedBalanceChange).Amount, "the input is not reordered")
	})

	t.Run("keeps only rows on the requested account and the tokens they use", func(t *testing.T) {
		t.Parallel()
		opIndex := int32(0)
		usdc, eurc := "CUSDC", "CEURC"
		row := func(account, tokenID string) *wbtypes.SimulatedBalanceChange {
			return &wbtypes.SimulatedBalanceChange{
				BaseSimulatedStateChangeFields: wbtypes.BaseSimulatedStateChangeFields{AccountAddress: account, OperationIndex: &opIndex},
				TokenID:                        tokenID, Amount: "1",
			}
		}
		got := mapTransactionPreview(&wbtypes.SimulatedStateChanges{
			StateChanges: []wbtypes.SimulatedStateChangeNode{
				row("GSIGNER", "CUSDC"),
				row("CPOOL", "CUSDC"),
				row("CPOOL", "CEURC"),
				&wbtypes.SimulatedTrustlineAddedChange{
					BaseSimulatedStateChangeFields: wbtypes.BaseSimulatedStateChangeFields{AccountAddress: "GOTHER", OperationIndex: &opIndex},
					TokenID:                        &eurc,
				},
			},
			Tokens: []wbtypes.SimulatedTokenMetadata{{TokenID: "CUSDC", Code: &usdc, Decimals: 7}, {TokenID: "CEURC", Code: &eurc, Decimals: 7}},
		}, "GSIGNER")
		require.Len(t, got.StateChanges, 1)
		kept, ok := got.StateChanges[0].(*types.SimulatedBalanceChange)
		require.True(t, ok)
		assert.Equal(t, "GSIGNER", kept.AccountAddress)
		assert.Equal(t, []types.SimulatedToken{{TokenID: "CUSDC", Code: &usdc, Decimals: 7}}, got.Tokens)
	})

	t.Run("keeps the token of a pointer-typed token row", func(t *testing.T) {
		t.Parallel()
		opIndex := int32(0)
		eurc := "CEURC"
		got := mapTransactionPreview(&wbtypes.SimulatedStateChanges{
			StateChanges: []wbtypes.SimulatedStateChangeNode{
				&wbtypes.SimulatedTrustlineAddedChange{
					BaseSimulatedStateChangeFields: wbtypes.BaseSimulatedStateChangeFields{AccountAddress: "GSIGNER", OperationIndex: &opIndex},
					TokenID:                        &eurc,
				},
			},
			Tokens: []wbtypes.SimulatedTokenMetadata{{TokenID: "CEURC", Code: &eurc, Decimals: 7}},
		}, "GSIGNER")
		require.Len(t, got.StateChanges, 1)
		assert.Equal(t, []types.SimulatedToken{{TokenID: "CEURC", Code: &eurc, Decimals: 7}}, got.Tokens)
	})

	t.Run("empty result encodes as empty slices, not nil", func(t *testing.T) {
		t.Parallel()
		got := mapTransactionPreview(&wbtypes.SimulatedStateChanges{}, "GSIGNER")
		assert.NotNil(t, got.StateChanges)
		assert.Empty(t, got.StateChanges)
		assert.NotNil(t, got.Tokens)
		assert.Empty(t, got.Tokens)
	})
}

// futureSimulatedChange stands in for a state change type the mapper has no
// case for.
type futureSimulatedChange struct {
	wbtypes.BaseSimulatedStateChangeFields
}

func TestSetCallsNotPreviewed(t *testing.T) {
	t.Parallel()
	usdc, eurc := "USDC", "EURC"
	result := &wbtypes.SimulatedStateChanges{Tokens: []wbtypes.SimulatedTokenMetadata{
		{TokenID: "CUSDC", Code: &usdc, Decimals: 7},
		{TokenID: "CEURC", Code: &eurc, Decimals: 6},
		{TokenID: "CUNUSED", Decimals: 2},
	}}
	preview := &types.TransactionPreview{Tokens: []types.SimulatedToken{{TokenID: "CUSDC", Code: &usdc, Decimals: 7}}}
	calls := []types.CallNotPreviewed{
		{ContractID: "CUSDC", Function: "transfer", Effect: &types.CallEffect{Type: types.CallEffectTransfer, TokenID: "CUSDC"}},
		{ContractID: "CEURC", Function: "approve", Effect: &types.CallEffect{Type: types.CallEffectApprove, TokenID: "CEURC"}},
		{ContractID: "CEURC", Function: "burn", Effect: &types.CallEffect{Type: types.CallEffectBurn, TokenID: "CEURC"}},
		{ContractID: "CNOTINDEXED", Function: "transfer", Effect: &types.CallEffect{Type: types.CallEffectTransfer, TokenID: "CNOTINDEXED"}},
		{ContractID: "CUNUSED", Function: "claim"},
		{Effect: &types.CallEffect{Type: types.CallEffectCreateContract}},
	}

	setCallsNotPreviewed(preview, calls, result)

	assert.Equal(t, calls, preview.CallsNotPreviewed)
	assert.Equal(t, []types.SimulatedToken{
		{TokenID: "CUSDC", Code: &usdc, Decimals: 7},
		{TokenID: "CEURC", Code: &eurc, Decimals: 6},
	}, preview.Tokens, "each referenced token is listed once, and no other token")
}
