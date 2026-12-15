// ABOUTME: Unit tests for building a transaction to simulate from an auth entry.
// ABOUTME: Covers decoding, the entry checks, and listing the calls a simulation did not use.
package services

import (
	"testing"

	"github.com/stellar/go-stellar-sdk/network"
	"github.com/stellar/go-stellar-sdk/strkey"
	"github.com/stellar/go-stellar-sdk/xdr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/stellar/freighter-backend-v2/internal/types"
	"github.com/stellar/freighter-backend-v2/internal/utils"
)

const (
	authEntrySigner   = "GBTYAFHGNZSTE4VBWZYAGB3SRGJEPTI5I4Y22KZ4JTVAN56LESB6JZOF"
	authEntryOther    = "GA5ZSEJYB37JRC5AVCIA5MOP4RHTM335X2KGX3IHOJAPP5RE34K4KZVN"
	authEntryContract = "CDLZFC3SYJYDZT7K67VZ75HPJVIEUVNIXF47ZG2FB2RMQQVU2HHGCYSC"
)

func authEntryInvocation(t *testing.T, functionName string, subInvocations ...xdr.SorobanAuthorizedInvocation) xdr.SorobanAuthorizedInvocation {
	t.Helper()
	contract, err := utils.ScAddressFromContractString(authEntryContract)
	require.NoError(t, err)
	signer, err := utils.ScAddressFromAccountString(authEntrySigner)
	require.NoError(t, err)
	return xdr.SorobanAuthorizedInvocation{
		Function: xdr.SorobanAuthorizedFunction{
			Type: xdr.SorobanAuthorizedFunctionTypeSorobanAuthorizedFunctionTypeContractFn,
			ContractFn: &xdr.InvokeContractArgs{
				ContractAddress: *contract,
				FunctionName:    xdr.ScSymbol(functionName),
				Args:            []xdr.ScVal{{Type: xdr.ScValTypeScvAddress, Address: signer}},
			},
		},
		SubInvocations: subInvocations,
	}
}

func authEntryPreimage(t *testing.T, passphrase string, invocation xdr.SorobanAuthorizedInvocation) string {
	t.Helper()
	preimage := xdr.HashIdPreimage{
		Type: xdr.EnvelopeTypeEnvelopeTypeSorobanAuthorization,
		SorobanAuthorization: &xdr.HashIdPreimageSorobanAuthorization{
			NetworkId:                 xdr.Hash(network.ID(passphrase)),
			Nonce:                     7,
			SignatureExpirationLedger: 100,
			Invocation:                invocation,
		},
	}
	encoded, err := xdr.MarshalBase64(preimage)
	require.NoError(t, err)
	return encoded
}

func authEntryPreimageWithAddress(t *testing.T, passphrase, address string, invocation xdr.SorobanAuthorizedInvocation) string {
	t.Helper()
	scAddress, err := utils.ScAddressFromString(address)
	require.NoError(t, err)
	preimage := xdr.HashIdPreimage{
		Type: xdr.EnvelopeTypeEnvelopeTypeSorobanAuthorizationWithAddress,
		SorobanAuthorizationWithAddress: &xdr.HashIdPreimageSorobanAuthorizationWithAddress{
			NetworkId:  xdr.Hash(network.ID(passphrase)),
			Address:    *scAddress,
			Invocation: invocation,
		},
	}
	encoded, err := xdr.MarshalBase64(preimage)
	require.NoError(t, err)
	return encoded
}

func recordedAuthEntry(t *testing.T, address string, invocation xdr.SorobanAuthorizedInvocation) xdr.SorobanAuthorizationEntry {
	t.Helper()
	scAddress, err := utils.ScAddressFromString(address)
	require.NoError(t, err)
	return xdr.SorobanAuthorizationEntry{
		Credentials: xdr.SorobanCredentials{
			Type:    xdr.SorobanCredentialsTypeSorobanCredentialsAddress,
			Address: &xdr.SorobanAddressCredentials{Address: *scAddress, Signature: xdr.ScVal{Type: xdr.ScValTypeScvVoid}},
		},
		RootInvocation: invocation,
	}
}

func TestNewAuthEntryTransaction(t *testing.T) {
	t.Parallel()

	t.Run("builds a transaction that makes the root call with no auth", func(t *testing.T) {
		t.Parallel()
		invocation := authEntryInvocation(t, "swap", authEntryInvocation(t, "transfer"))
		got, err := newAuthEntryTransaction(authEntryPreimage(t, network.TestNetworkPassphrase, invocation), authEntrySigner, types.TESTNET)
		require.NoError(t, err)
		assert.Equal(t, invocation, got.Invocation)

		var envelope xdr.TransactionEnvelope
		require.NoError(t, xdr.SafeUnmarshalBase64(got.TransactionXDR, &envelope))
		assert.Equal(t, authEntrySimulationSource, envelope.SourceAccount().ToAccountId().Address())
		require.Len(t, envelope.Operations(), 1)
		op := envelope.Operations()[0].Body.MustInvokeHostFunctionOp()
		assert.Empty(t, op.Auth)
		assert.Equal(t, *invocation.Function.ContractFn, op.HostFunction.MustInvokeContract())
		assert.Empty(t, envelope.Signatures())
	})

	t.Run("builds a contract creation for an entry that allows one", func(t *testing.T) {
		t.Parallel()
		signer, err := utils.ScAddressFromAccountString(authEntrySigner)
		require.NoError(t, err)
		createArgs := xdr.CreateContractArgs{
			ContractIdPreimage: xdr.ContractIdPreimage{
				Type:        xdr.ContractIdPreimageTypeContractIdPreimageFromAddress,
				FromAddress: &xdr.ContractIdPreimageFromAddress{Address: *signer},
			},
			Executable: xdr.ContractExecutable{Type: xdr.ContractExecutableTypeContractExecutableWasm, WasmHash: &xdr.Hash{1}},
		}
		createArgsV2 := xdr.CreateContractArgsV2{ContractIdPreimage: createArgs.ContractIdPreimage, Executable: createArgs.Executable}

		cases := map[string]struct {
			function xdr.SorobanAuthorizedFunction
			check    func(t *testing.T, hostFunction xdr.HostFunction)
		}{
			"create contract": {
				function: xdr.SorobanAuthorizedFunction{Type: xdr.SorobanAuthorizedFunctionTypeSorobanAuthorizedFunctionTypeCreateContractHostFn, CreateContractHostFn: &createArgs},
				check: func(t *testing.T, hostFunction xdr.HostFunction) {
					assert.Equal(t, createArgs, hostFunction.MustCreateContract())
				},
			},
			"create contract v2": {
				function: xdr.SorobanAuthorizedFunction{Type: xdr.SorobanAuthorizedFunctionTypeSorobanAuthorizedFunctionTypeCreateContractV2HostFn, CreateContractV2HostFn: &createArgsV2},
				check: func(t *testing.T, hostFunction xdr.HostFunction) {
					assert.Equal(t, createArgsV2, hostFunction.MustCreateContractV2())
				},
			},
		}
		for name, tc := range cases {
			preimage := authEntryPreimage(t, network.TestNetworkPassphrase, xdr.SorobanAuthorizedInvocation{Function: tc.function})
			got, err := newAuthEntryTransaction(preimage, authEntrySigner, types.TESTNET)
			require.NoError(t, err, name)
			var envelope xdr.TransactionEnvelope
			require.NoError(t, xdr.SafeUnmarshalBase64(got.TransactionXDR, &envelope), name)
			tc.check(t, envelope.Operations()[0].Body.MustInvokeHostFunctionOp().HostFunction)
		}
	})

	t.Run("accepts an entry that names the account", func(t *testing.T) {
		t.Parallel()
		invocation := authEntryInvocation(t, "swap")
		_, err := newAuthEntryTransaction(authEntryPreimageWithAddress(t, network.TestNetworkPassphrase, authEntrySigner, invocation), authEntrySigner, types.TESTNET)
		require.NoError(t, err)
	})

	t.Run("rejects an entry that names another address", func(t *testing.T) {
		t.Parallel()
		invocation := authEntryInvocation(t, "swap")
		_, err := newAuthEntryTransaction(authEntryPreimageWithAddress(t, network.TestNetworkPassphrase, authEntryOther, invocation), authEntrySigner, types.TESTNET)
		require.ErrorIs(t, err, ErrAuthEntryAddressMismatch)
	})

	t.Run("rejects an entry for another network", func(t *testing.T) {
		t.Parallel()
		invocation := authEntryInvocation(t, "swap")
		_, err := newAuthEntryTransaction(authEntryPreimage(t, network.PublicNetworkPassphrase, invocation), authEntrySigner, types.TESTNET)
		require.ErrorIs(t, err, ErrAuthEntryNetworkMismatch)
	})

	t.Run("accepts an entry at the call limit and rejects one above it", func(t *testing.T) {
		t.Parallel()
		subCalls := make([]xdr.SorobanAuthorizedInvocation, maxAuthEntryCalls-1)
		for i := range subCalls {
			subCalls[i] = authEntryInvocation(t, "transfer")
		}
		_, err := newAuthEntryTransaction(authEntryPreimage(t, network.TestNetworkPassphrase, authEntryInvocation(t, "swap", subCalls...)), authEntrySigner, types.TESTNET)
		require.NoError(t, err)

		// One more call, nested.
		subCalls[0] = authEntryInvocation(t, "transfer", authEntryInvocation(t, "inner"))
		_, err = newAuthEntryTransaction(authEntryPreimage(t, network.TestNetworkPassphrase, authEntryInvocation(t, "swap", subCalls...)), authEntrySigner, types.TESTNET)
		require.ErrorIs(t, err, ErrAuthEntryTooLarge)
	})

	t.Run("rejects values that are not an auth entry preimage", func(t *testing.T) {
		t.Parallel()
		otherPreimage, err := xdr.MarshalBase64(xdr.HashIdPreimage{
			Type:        xdr.EnvelopeTypeEnvelopeTypeOpId,
			OperationId: &xdr.HashIdPreimageOperationId{SourceAccount: xdr.MustAddress(authEntrySigner)},
		})
		require.NoError(t, err)
		for name, value := range map[string]string{
			"not base64":       "not base64!",
			"not XDR":          "AAAA",
			"another preimage": otherPreimage,
		} {
			_, err := newAuthEntryTransaction(value, authEntrySigner, types.TESTNET)
			require.ErrorIs(t, err, ErrInvalidAuthEntryXDR, name)
		}
	})
}

func TestCallsNotPreviewed(t *testing.T) {
	t.Parallel()
	entryInvocation := authEntryInvocation(t, "swap", authEntryInvocation(t, "pull", authEntryInvocation(t, "inner")), authEntryInvocation(t, "claim"))
	call := func(function string, path ...int) types.CallNotPreviewed {
		if path == nil {
			path = []int{}
		}
		return types.CallNotPreviewed{ContractID: authEntryContract, Function: function, Path: path}
	}

	cases := map[string]struct {
		entry    *xdr.SorobanAuthorizedInvocation
		recorded []xdr.SorobanAuthorizationEntry
		want     []types.CallNotPreviewed
		wantErr  error
	}{
		"the same tree for the account": {
			recorded: []xdr.SorobanAuthorizationEntry{recordedAuthEntry(t, authEntrySigner, entryInvocation)},
			want:     []types.CallNotPreviewed{},
		},
		"other addresses are ignored": {
			recorded: []xdr.SorobanAuthorizationEntry{
				recordedAuthEntry(t, authEntryOther, authEntryInvocation(t, "other")),
				recordedAuthEntry(t, authEntrySigner, entryInvocation),
			},
			want: []types.CallNotPreviewed{},
		},
		"a sub-call the simulation did not use is listed with its sub-calls": {
			recorded: []xdr.SorobanAuthorizationEntry{recordedAuthEntry(t, authEntrySigner, authEntryInvocation(t, "swap", authEntryInvocation(t, "claim")))},
			want:     []types.CallNotPreviewed{call("pull", 0), call("inner", 0, 0)},
		},
		"a nested sub-call the simulation did not use": {
			recorded: []xdr.SorobanAuthorizationEntry{recordedAuthEntry(t, authEntrySigner, authEntryInvocation(t, "swap", authEntryInvocation(t, "pull"), authEntryInvocation(t, "claim")))},
			want:     []types.CallNotPreviewed{call("inner", 0, 0)},
		},
		"nothing recorded for the account lists every call": {
			recorded: []xdr.SorobanAuthorizationEntry{recordedAuthEntry(t, authEntryOther, entryInvocation)},
			want:     []types.CallNotPreviewed{call("swap"), call("pull", 0), call("inner", 0, 0), call("claim", 1)},
		},
		"source account credentials do not count": {
			recorded: []xdr.SorobanAuthorizationEntry{{
				Credentials:    xdr.SorobanCredentials{Type: xdr.SorobanCredentialsTypeSorobanCredentialsSourceAccount},
				RootInvocation: entryInvocation,
			}},
			want: []types.CallNotPreviewed{call("swap"), call("pull", 0), call("inner", 0, 0), call("claim", 1)},
		},
		"a repeated sub-call is matched once per use": {
			entry:    ptr(authEntryInvocation(t, "swap", authEntryInvocation(t, "pull"), authEntryInvocation(t, "pull"))),
			recorded: []xdr.SorobanAuthorizationEntry{recordedAuthEntry(t, authEntrySigner, authEntryInvocation(t, "swap", authEntryInvocation(t, "pull")))},
			want:     []types.CallNotPreviewed{call("pull", 1)},
		},
		"repeated sub-calls with different sub-calls are matched in order": {
			entry: ptr(authEntryInvocation(t, "swap", authEntryInvocation(t, "pull", authEntryInvocation(t, "inner")), authEntryInvocation(t, "pull"))),
			recorded: []xdr.SorobanAuthorizationEntry{
				recordedAuthEntry(t, authEntrySigner, authEntryInvocation(t, "swap", authEntryInvocation(t, "pull"))),
			},
			want: []types.CallNotPreviewed{call("inner", 0, 0), call("pull", 1)},
		},
		"a later repeated sub-call cannot use what the first one allows": {
			entry: ptr(authEntryInvocation(t, "swap", authEntryInvocation(t, "pull"), authEntryInvocation(t, "pull", authEntryInvocation(t, "inner")))),
			recorded: []xdr.SorobanAuthorizationEntry{
				recordedAuthEntry(t, authEntrySigner, authEntryInvocation(t, "swap", authEntryInvocation(t, "pull", authEntryInvocation(t, "inner")))),
			},
			wantErr: ErrAuthEntryInsufficient,
		},
		"the simulation used a sub-call the entry does not allow": {
			recorded: []xdr.SorobanAuthorizationEntry{
				recordedAuthEntry(t, authEntrySigner, authEntryInvocation(t, "swap", authEntryInvocation(t, "pull"), authEntryInvocation(t, "burn"))),
			},
			wantErr: ErrAuthEntryInsufficient,
		},
		"the simulation used a sub-call more often than the entry allows": {
			recorded: []xdr.SorobanAuthorizationEntry{
				recordedAuthEntry(t, authEntrySigner, authEntryInvocation(t, "swap", authEntryInvocation(t, "claim"), authEntryInvocation(t, "claim"))),
			},
			wantErr: ErrAuthEntryInsufficient,
		},
		"the simulation used a nested sub-call the entry does not allow": {
			recorded: []xdr.SorobanAuthorizationEntry{
				recordedAuthEntry(t, authEntrySigner, authEntryInvocation(t, "swap", authEntryInvocation(t, "claim", authEntryInvocation(t, "inner")))),
			},
			wantErr: ErrAuthEntryInsufficient,
		},
		"a different root call recorded for the account": {
			recorded: []xdr.SorobanAuthorizationEntry{recordedAuthEntry(t, authEntrySigner, authEntryInvocation(t, "other"))},
			wantErr:  ErrAuthEntryInsufficient,
		},
		"a second tree recorded for the account": {
			recorded: []xdr.SorobanAuthorizationEntry{
				recordedAuthEntry(t, authEntrySigner, entryInvocation),
				recordedAuthEntry(t, authEntrySigner, entryInvocation),
			},
			wantErr: ErrAuthEntryInsufficient,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			entry := entryInvocation
			if tc.entry != nil {
				entry = *tc.entry
			}
			got, err := callsNotPreviewed(tc.recorded, authEntrySigner, "", []authorizedTree{{Invocation: entry}})
			if tc.wantErr != nil {
				require.ErrorIs(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}

	t.Run("credentials of every address kind name the account", func(t *testing.T) {
		t.Parallel()
		signer, err := utils.ScAddressFromString(authEntrySigner)
		require.NoError(t, err)
		credentials := xdr.SorobanAddressCredentials{Address: *signer, Signature: xdr.ScVal{Type: xdr.ScValTypeScvVoid}}
		for name, recordedCredentials := range map[string]xdr.SorobanCredentials{
			"address v2":             {Type: xdr.SorobanCredentialsTypeSorobanCredentialsAddressV2, AddressV2: &credentials},
			"address with delegates": {Type: xdr.SorobanCredentialsTypeSorobanCredentialsAddressWithDelegates, AddressWithDelegates: &xdr.SorobanAddressCredentialsWithDelegates{AddressCredentials: credentials}},
		} {
			got, err := callsNotPreviewed([]xdr.SorobanAuthorizationEntry{{Credentials: recordedCredentials, RootInvocation: entryInvocation}}, authEntrySigner, "", []authorizedTree{{Invocation: entryInvocation}})
			require.NoError(t, err, name)
			assert.Empty(t, got, name)
		}
	})
}

func TestCallsNotPreviewed_Transaction(t *testing.T) {
	t.Parallel()
	swap := authEntryInvocation(t, "swap", authEntryInvocation(t, "pull"), authEntryInvocation(t, "claim"))
	claim := authEntryInvocation(t, "claim")
	call := func(entryIndex int, function string, path ...int) types.CallNotPreviewed {
		if path == nil {
			path = []int{}
		}
		return types.CallNotPreviewed{AuthEntryIndex: &entryIndex, ContractID: authEntryContract, Function: function, Path: path}
	}
	tree := func(entryIndex int, invocation xdr.SorobanAuthorizedInvocation) authorizedTree {
		return authorizedTree{EntryIndex: &entryIndex, Invocation: invocation}
	}

	cases := map[string]struct {
		authorized []authorizedTree
		recorded   []xdr.SorobanAuthorizationEntry
		want       []types.CallNotPreviewed
		wantErr    error
	}{
		"each tree is matched to its own recorded tree": {
			authorized: []authorizedTree{tree(0, swap), tree(2, claim)},
			recorded: []xdr.SorobanAuthorizationEntry{
				recordedAuthEntry(t, authEntrySigner, claim),
				recordedAuthEntry(t, authEntrySigner, authEntryInvocation(t, "swap", authEntryInvocation(t, "pull"))),
			},
			want: []types.CallNotPreviewed{call(0, "claim", 1)},
		},
		"a tree the simulation did not use is listed whole, with its entry index": {
			authorized: []authorizedTree{tree(0, swap), tree(2, claim)},
			recorded:   []xdr.SorobanAuthorizationEntry{recordedAuthEntry(t, authEntrySigner, swap)},
			want:       []types.CallNotPreviewed{call(2, "claim")},
		},
		"the same tree twice is used once per recorded tree": {
			authorized: []authorizedTree{tree(0, claim), tree(1, claim)},
			recorded:   []xdr.SorobanAuthorizationEntry{recordedAuthEntry(t, authEntrySigner, claim)},
			want:       []types.CallNotPreviewed{call(1, "claim")},
		},
		"source account credentials are the source account's": {
			authorized: []authorizedTree{tree(0, swap)},
			recorded:   []xdr.SorobanAuthorizationEntry{sourceAccountAuthEntry(authEntryInvocation(t, "swap", authEntryInvocation(t, "pull")))},
			want:       []types.CallNotPreviewed{call(0, "claim", 1)},
		},
		"a recorded tree no authorized tree starts with": {
			authorized: []authorizedTree{tree(0, swap)},
			recorded:   []xdr.SorobanAuthorizationEntry{recordedAuthEntry(t, authEntrySigner, swap), recordedAuthEntry(t, authEntrySigner, claim)},
			wantErr:    ErrAuthEntryInsufficient,
		},
		"a recorded sub-call no authorized tree allows": {
			authorized: []authorizedTree{tree(0, claim)},
			recorded:   []xdr.SorobanAuthorizationEntry{recordedAuthEntry(t, authEntrySigner, authEntryInvocation(t, "claim", authEntryInvocation(t, "pull")))},
			wantErr:    ErrAuthEntryInsufficient,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			got, err := callsNotPreviewed(tc.recorded, authEntrySigner, authEntrySigner, tc.authorized)
			if tc.wantErr != nil {
				require.ErrorIs(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}

	t.Run("source account credentials of another source are ignored", func(t *testing.T) {
		t.Parallel()
		got, err := callsNotPreviewed([]xdr.SorobanAuthorizationEntry{sourceAccountAuthEntry(claim)}, authEntrySigner, authEntryOther, []authorizedTree{tree(0, claim)})
		require.NoError(t, err)
		assert.Equal(t, []types.CallNotPreviewed{call(0, "claim")}, got)
	})
}

func ptr[T any](value T) *T { return &value }

func scAddressVal(t *testing.T, address string) xdr.ScVal {
	t.Helper()
	scAddress, err := utils.ScAddressFromString(address)
	require.NoError(t, err)
	return xdr.ScVal{Type: xdr.ScValTypeScvAddress, Address: scAddress}
}

func scI128Val(hi int64, lo uint64) xdr.ScVal {
	return xdr.ScVal{Type: xdr.ScValTypeScvI128, I128: &xdr.Int128Parts{Hi: xdr.Int64(hi), Lo: xdr.Uint64(lo)}}
}

func scU32Val(value uint32) xdr.ScVal {
	converted := xdr.Uint32(value)
	return xdr.ScVal{Type: xdr.ScValTypeScvU32, U32: &converted}
}

func TestNewCallNotPreviewed(t *testing.T) {
	t.Parallel()
	signer, other, pool := scAddressVal(t, authEntrySigner), scAddressVal(t, authEntryOther), scAddressVal(t, authEntryContract)
	amount := scI128Val(0, 5000000000)
	expiration := uint32(700)
	contractCall := func(function string, args ...xdr.ScVal) xdr.SorobanAuthorizedFunction {
		contract, err := utils.ScAddressFromContractString(authEntryContract)
		require.NoError(t, err)
		return xdr.SorobanAuthorizedFunction{
			Type:       xdr.SorobanAuthorizedFunctionTypeSorobanAuthorizedFunctionTypeContractFn,
			ContractFn: &xdr.InvokeContractArgs{ContractAddress: *contract, FunctionName: xdr.ScSymbol(function), Args: args},
		}
	}
	effect := func(effect types.CallEffect) *types.CallEffect {
		effect.TokenID = authEntryContract
		return &effect
	}

	cases := map[string]struct {
		function xdr.SorobanAuthorizedFunction
		want     *types.CallEffect
	}{
		"transfer": {
			function: contractCall("transfer", signer, pool, amount),
			want:     effect(types.CallEffect{Type: types.CallEffectTransfer, From: authEntrySigner, To: authEntryContract, Amount: "5000000000"}),
		},
		"transfer_from": {
			function: contractCall("transfer_from", signer, other, pool, amount),
			want:     effect(types.CallEffect{Type: types.CallEffectTransfer, Spender: authEntrySigner, From: authEntryOther, To: authEntryContract, Amount: "5000000000"}),
		},
		"approve": {
			function: contractCall("approve", signer, pool, amount, scU32Val(expiration)),
			want:     effect(types.CallEffect{Type: types.CallEffectApprove, From: authEntrySigner, Spender: authEntryContract, Amount: "5000000000", ExpirationLedger: &expiration}),
		},
		"burn": {
			function: contractCall("burn", signer, amount),
			want:     effect(types.CallEffect{Type: types.CallEffectBurn, From: authEntrySigner, Amount: "5000000000"}),
		},
		"burn_from": {
			function: contractCall("burn_from", signer, other, amount),
			want:     effect(types.CallEffect{Type: types.CallEffectBurn, Spender: authEntrySigner, From: authEntryOther, Amount: "5000000000"}),
		},
		"an amount above 64 bits": {
			function: contractCall("burn", signer, scI128Val(1, 0)),
			want:     effect(types.CallEffect{Type: types.CallEffectBurn, From: authEntrySigner, Amount: "18446744073709551616"}),
		},
		"another function has no effect":             {function: contractCall("claim", signer)},
		"transfer with a missing argument":           {function: contractCall("transfer", signer, pool)},
		"transfer with an extra argument":            {function: contractCall("transfer", signer, pool, amount, amount)},
		"transfer with a non-address sender":         {function: contractCall("transfer", amount, pool, amount)},
		"transfer with a non-i128 amount":            {function: contractCall("transfer", signer, pool, scU32Val(5))},
		"transfer with a negative amount":            {function: contractCall("transfer", signer, pool, scI128Val(-1, 0))},
		"approve with a non-u32 expiration":          {function: contractCall("approve", signer, pool, amount, amount)},
		"approve with a missing expiration argument": {function: contractCall("approve", signer, pool, amount)},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			got, err := newCallNotPreviewed(tc.function, []int{2})
			require.NoError(t, err)
			assert.Equal(t, authEntryContract, got.ContractID)
			assert.Equal(t, string(tc.function.ContractFn.FunctionName), got.Function)
			assert.Equal(t, []int{2}, got.Path)
			assert.Equal(t, tc.want, got.Effect)
		})
	}

	t.Run("a contract creation", func(t *testing.T) {
		t.Parallel()
		got, err := newCallNotPreviewed(xdr.SorobanAuthorizedFunction{
			Type:                 xdr.SorobanAuthorizedFunctionTypeSorobanAuthorizedFunctionTypeCreateContractHostFn,
			CreateContractHostFn: &xdr.CreateContractArgs{},
		}, []int{})
		require.NoError(t, err)
		assert.Equal(t, types.CallNotPreviewed{Path: []int{}, Effect: &types.CallEffect{Type: types.CallEffectCreateContract}}, got)
	})
}

// tokenTransferInvocation is a standard token transfer on contractID.
func tokenTransferInvocation(t *testing.T, contractID string, subInvocations ...xdr.SorobanAuthorizedInvocation) xdr.SorobanAuthorizedInvocation {
	t.Helper()
	contract, err := utils.ScAddressFromContractString(contractID)
	require.NoError(t, err)
	return xdr.SorobanAuthorizedInvocation{
		Function: xdr.SorobanAuthorizedFunction{
			Type: xdr.SorobanAuthorizedFunctionTypeSorobanAuthorizedFunctionTypeContractFn,
			ContractFn: &xdr.InvokeContractArgs{
				ContractAddress: *contract,
				FunctionName:    "transfer",
				Args:            []xdr.ScVal{scAddressVal(t, authEntrySigner), scAddressVal(t, authEntryOther), scI128Val(0, 5000000000)},
			},
		},
		SubInvocations: subInvocations,
	}
}

func TestTokenContractIDs(t *testing.T) {
	t.Parallel()
	contractID := func(fill byte) string {
		raw := make([]byte, 32)
		raw[0] = fill
		encoded, err := strkey.Encode(strkey.VersionByteContract, raw)
		require.NoError(t, err)
		return encoded
	}
	tokenA, tokenB := contractID(1), contractID(2)
	creation := xdr.SorobanAuthorizedInvocation{Function: xdr.SorobanAuthorizedFunction{
		Type:                 xdr.SorobanAuthorizedFunctionTypeSorobanAuthorizedFunctionTypeCreateContractHostFn,
		CreateContractHostFn: &xdr.CreateContractArgs{},
	}}

	got := tokenContractIDs([]authorizedTree{
		// "swap" and the nested "transfer" here do not have the standard arguments.
		{Invocation: authEntryInvocation(t, "swap", tokenTransferInvocation(t, tokenA, tokenTransferInvocation(t, tokenB)), authEntryInvocation(t, "transfer"))},
		{Invocation: tokenTransferInvocation(t, tokenA)},
		{Invocation: creation},
	})
	assert.Equal(t, []string{tokenA, tokenB}, got)

	assert.Equal(t, []string{}, tokenContractIDs(nil))
}
