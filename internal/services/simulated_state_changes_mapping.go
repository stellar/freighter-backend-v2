// ABOUTME: Maps wallet-backend SDK simulated state changes into freighter snake_case REST types.
// ABOUTME: mapSimulatedStateChange is a type switch over the 19 SDK simulated variants.
package services

import (
	"cmp"
	"slices"

	wbtypes "github.com/stellar/wallet-backend/pkg/wbclient/types"

	"github.com/stellar/freighter-backend-v2/internal/types"
)

// mapTransactionPreview copies an SDK simulation result into the REST
// shape, keeping only what a sign view shows for accountAddress. It drops the
// fee row (the only row with no operation index), rows on other accounts, and
// tokens no remaining row references. Rows are sorted by operation index and
// keep their order within an operation. The result slices are always non-nil
// so they encode as []. The result has no calls not previewed.
func mapTransactionPreview(r *wbtypes.SimulatedStateChanges, accountAddress string) *types.TransactionPreview {
	kept := make([]wbtypes.SimulatedStateChangeNode, 0, len(r.StateChanges))
	for _, sc := range r.StateChanges {
		if sc == nil || sc.GetOperationIndex() == nil || sc.GetAccountAddress() != accountAddress {
			continue
		}
		kept = append(kept, sc)
	}
	// wallet-backend does not order rows by operation.
	slices.SortStableFunc(kept, func(a, b wbtypes.SimulatedStateChangeNode) int {
		return cmp.Compare(*a.GetOperationIndex(), *b.GetOperationIndex())
	})

	stateChanges := make([]types.SimulatedStateChange, 0, len(kept))
	usedTokens := make(map[string]struct{})
	for _, sc := range kept {
		mapped := mapSimulatedStateChange(sc)
		if tokenID := simulatedTokenID(mapped); tokenID != "" {
			usedTokens[tokenID] = struct{}{}
		}
		stateChanges = append(stateChanges, mapped)
	}
	return &types.TransactionPreview{
		LatestLedger:      r.LatestLedger,
		StateChanges:      stateChanges,
		Tokens:            mapSimulatedTokens(r, usedTokens),
		CallsCompared:     true,
		CallsNotPreviewed: []types.CallNotPreviewed{},
	}
}

// mapSimulatedTokens copies the tokens of an SDK simulation result that are in
// used. The result is never nil.
func mapSimulatedTokens(r *wbtypes.SimulatedStateChanges, used map[string]struct{}) []types.SimulatedToken {
	tokens := make([]types.SimulatedToken, 0, len(used))
	for _, t := range r.Tokens {
		if _, ok := used[t.TokenID]; !ok {
			continue
		}
		tokens = append(tokens, types.SimulatedToken{
			TokenID: t.TokenID, Code: t.Code, Issuer: t.Issuer, Name: t.Name, Symbol: t.Symbol, Decimals: t.Decimals,
		})
	}
	return tokens
}

// setCallsNotPreviewed sets the calls on preview and adds the tokens they
// reference, from the simulation result r, to the preview's tokens.
func setCallsNotPreviewed(preview *types.TransactionPreview, calls []types.CallNotPreviewed, r *wbtypes.SimulatedStateChanges) {
	preview.CallsNotPreviewed = calls

	listed := make(map[string]struct{}, len(preview.Tokens))
	for _, t := range preview.Tokens {
		listed[t.TokenID] = struct{}{}
	}
	missing := make(map[string]struct{})
	for _, call := range calls {
		if call.Effect == nil || call.Effect.TokenID == "" {
			continue
		}
		if _, ok := listed[call.Effect.TokenID]; !ok {
			missing[call.Effect.TokenID] = struct{}{}
		}
	}
	preview.Tokens = append(preview.Tokens, mapSimulatedTokens(r, missing)...)
}

// simulatedTokenID returns the token a mapped state change references, or ""
// when it references none.
func simulatedTokenID(sc types.SimulatedStateChange) string {
	var tokenID *string
	switch v := sc.(type) {
	case *types.SimulatedBalanceChange:
		return v.TokenID
	case *types.SimulatedAllowanceChange:
		return v.TokenID
	case *types.SimulatedTrustlineAddedChange:
		tokenID = v.TokenID
	case *types.SimulatedTrustlineUpdatedChange:
		tokenID = v.TokenID
	case *types.SimulatedTrustlineRemovedChange:
		tokenID = v.TokenID
	case *types.SimulatedBalanceAuthorizationChange:
		tokenID = v.TokenID
	}
	if tokenID == nil {
		return ""
	}
	return *tokenID
}

// mapSimulatedStateChange dispatches an SDK simulated state change to the
// matching freighter variant. Variant names match mapStateChange. A type this
// service does not know is returned as an "Unknown" row with the base fields,
// so the preview still says something changes.
func mapSimulatedStateChange(n wbtypes.SimulatedStateChangeNode) types.SimulatedStateChange {
	base := types.SimulatedStateChangeBase{
		Type:           string(n.GetCategory()),
		Reason:         string(n.GetReason()),
		AccountAddress: n.GetAccountAddress(),
		OperationIndex: n.GetOperationIndex(),
	}
	switch sc := n.(type) {
	case *wbtypes.SimulatedBalanceChange:
		base.Variant = "BalanceChange"
		return &types.SimulatedBalanceChange{SimulatedStateChangeBase: base, TokenID: sc.TokenID, Amount: sc.Amount, ToMuxedID: sc.ToMuxedID}
	case *wbtypes.SimulatedAccountCreatedChange:
		base.Variant = "AccountCreatedChange"
		return &types.SimulatedAccountCreatedChange{SimulatedStateChangeBase: base, CreatorAddress: sc.CreatorAddress}
	case *wbtypes.SimulatedAccountMergedChange:
		base.Variant = "AccountMergedChange"
		return &types.SimulatedAccountMergedChange{SimulatedStateChangeBase: base, DestinationAddress: sc.DestinationAddress}
	case *wbtypes.SimulatedSignerAddedChange:
		base.Variant = "SignerAddedChange"
		return &types.SimulatedSignerAddedChange{SimulatedStateChangeBase: base, SignerAddress: sc.SignerAddress, NewWeight: sc.NewWeight}
	case *wbtypes.SimulatedSignerUpdatedChange:
		base.Variant = "SignerUpdatedChange"
		return &types.SimulatedSignerUpdatedChange{SimulatedStateChangeBase: base, SignerAddress: sc.SignerAddress, OldWeight: sc.OldWeight, NewWeight: sc.NewWeight}
	case *wbtypes.SimulatedSignerRemovedChange:
		base.Variant = "SignerRemovedChange"
		return &types.SimulatedSignerRemovedChange{SimulatedStateChangeBase: base, SignerAddress: sc.SignerAddress, OldWeight: sc.OldWeight}
	case *wbtypes.SimulatedThresholdChange:
		base.Variant = "ThresholdChange"
		return &types.SimulatedThresholdChange{SimulatedStateChangeBase: base, Threshold: string(sc.Threshold), OldThreshold: sc.OldThreshold, NewThreshold: sc.NewThreshold}
	case *wbtypes.SimulatedAccountFlagsChange:
		base.Variant = "AccountFlagsChange"
		return &types.SimulatedAccountFlagsChange{SimulatedStateChangeBase: base, Flags: enumStrings(sc.Flags)}
	case *wbtypes.SimulatedHomeDomainSetChange:
		base.Variant = "HomeDomainSetChange"
		return &types.SimulatedHomeDomainSetChange{SimulatedStateChangeBase: base, HomeDomain: sc.HomeDomain}
	case *wbtypes.SimulatedHomeDomainUpdatedChange:
		base.Variant = "HomeDomainUpdatedChange"
		return &types.SimulatedHomeDomainUpdatedChange{SimulatedStateChangeBase: base, OldHomeDomain: sc.OldHomeDomain, NewHomeDomain: sc.NewHomeDomain}
	case *wbtypes.SimulatedHomeDomainClearedChange:
		base.Variant = "HomeDomainClearedChange"
		return &types.SimulatedHomeDomainClearedChange{SimulatedStateChangeBase: base, OldHomeDomain: sc.OldHomeDomain}
	case *wbtypes.SimulatedDataEntryAddedChange:
		base.Variant = "DataEntryAddedChange"
		return &types.SimulatedDataEntryAddedChange{SimulatedStateChangeBase: base, Name: sc.Name, Value: sc.Value}
	case *wbtypes.SimulatedDataEntryUpdatedChange:
		base.Variant = "DataEntryUpdatedChange"
		return &types.SimulatedDataEntryUpdatedChange{SimulatedStateChangeBase: base, Name: sc.Name, OldValue: sc.OldValue, NewValue: sc.NewValue}
	case *wbtypes.SimulatedDataEntryRemovedChange:
		base.Variant = "DataEntryRemovedChange"
		return &types.SimulatedDataEntryRemovedChange{SimulatedStateChangeBase: base, Name: sc.Name, OldValue: sc.OldValue}
	case *wbtypes.SimulatedAllowanceChange:
		base.Variant = "AllowanceChange"
		return &types.SimulatedAllowanceChange{SimulatedStateChangeBase: base, TokenID: sc.TokenID, Spender: sc.Spender, Amount: sc.Amount, ExpirationLedger: sc.ExpirationLedger}
	case *wbtypes.SimulatedTrustlineAddedChange:
		base.Variant = "TrustlineAddedChange"
		return &types.SimulatedTrustlineAddedChange{SimulatedStateChangeBase: base, TokenID: sc.TokenID, LiquidityPoolID: sc.LiquidityPoolID, Limit: sc.Limit}
	case *wbtypes.SimulatedTrustlineUpdatedChange:
		base.Variant = "TrustlineUpdatedChange"
		return &types.SimulatedTrustlineUpdatedChange{SimulatedStateChangeBase: base, TokenID: sc.TokenID, LiquidityPoolID: sc.LiquidityPoolID, OldLimit: sc.OldLimit, NewLimit: sc.NewLimit}
	case *wbtypes.SimulatedTrustlineRemovedChange:
		base.Variant = "TrustlineRemovedChange"
		return &types.SimulatedTrustlineRemovedChange{SimulatedStateChangeBase: base, TokenID: sc.TokenID, LiquidityPoolID: sc.LiquidityPoolID}
	case *wbtypes.SimulatedBalanceAuthorizationChange:
		base.Variant = "BalanceAuthorizationChange"
		return &types.SimulatedBalanceAuthorizationChange{SimulatedStateChangeBase: base, TokenID: sc.TokenID, LiquidityPoolID: sc.LiquidityPoolID, Flags: enumStrings(sc.Flags)}
	default:
		base.Variant = types.SimulatedVariantUnknown
		return &base
	}
}
