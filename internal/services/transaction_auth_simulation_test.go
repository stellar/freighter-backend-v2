// ABOUTME: Unit tests for reading the auth a transaction carries for one account.
// ABOUTME: Covers which entries count, the source account rule, and the transaction with its auth removed.
package services

import (
	"testing"

	"github.com/stellar/go-stellar-sdk/txnbuild"
	"github.com/stellar/go-stellar-sdk/xdr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/stellar/freighter-backend-v2/internal/utils"
)

func sourceAccountAuthEntry(invocation xdr.SorobanAuthorizedInvocation) xdr.SorobanAuthorizationEntry {
	return xdr.SorobanAuthorizationEntry{
		Credentials:    xdr.SorobanCredentials{Type: xdr.SorobanCredentialsTypeSorobanCredentialsSourceAccount},
		RootInvocation: invocation,
	}
}

// authTransaction builds a contract call from source that carries auth.
// operationSource is the operation's own source account, or "".
func authTransaction(t *testing.T, source, operationSource string, auth ...xdr.SorobanAuthorizationEntry) *txnbuild.Transaction {
	t.Helper()
	hostFunction, err := hostFunctionFromAuthorizedFunction(authEntryInvocation(t, "swap").Function)
	require.NoError(t, err)
	tx, err := txnbuild.NewTransaction(txnbuild.TransactionParams{
		SourceAccount:        &txnbuild.SimpleAccount{AccountID: source},
		IncrementSequenceNum: true,
		Operations:           []txnbuild.Operation{&txnbuild.InvokeHostFunction{HostFunction: hostFunction, Auth: auth, SourceAccount: operationSource}},
		BaseFee:              txnbuild.MinBaseFee,
		Preconditions:        txnbuild.Preconditions{TimeBounds: txnbuild.NewInfiniteTimeout()},
	})
	require.NoError(t, err)
	return tx
}

func authTransactionXDR(t *testing.T, source, operationSource string, auth ...xdr.SorobanAuthorizationEntry) string {
	t.Helper()
	encoded, err := authTransaction(t, source, operationSource, auth...).Base64()
	require.NoError(t, err)
	return encoded
}

// operationAuth returns the auth of the only operation of a transaction.
func operationAuth(t *testing.T, transactionXDR string) []xdr.SorobanAuthorizationEntry {
	t.Helper()
	var envelope xdr.TransactionEnvelope
	require.NoError(t, xdr.SafeUnmarshalBase64(transactionXDR, &envelope))
	require.Len(t, envelope.Operations(), 1)
	return envelope.Operations()[0].Body.MustInvokeHostFunctionOp().Auth
}

func TestNewTransactionAuth(t *testing.T) {
	t.Parallel()
	swap := authEntryInvocation(t, "swap", authEntryInvocation(t, "transfer"))
	claim := authEntryInvocation(t, "claim")

	t.Run("keeps the account's trees with their index and removes all auth", func(t *testing.T) {
		t.Parallel()
		transactionXDR := authTransactionXDR(t, authEntryOther, "",
			recordedAuthEntry(t, authEntryOther, claim),
			recordedAuthEntry(t, authEntrySigner, swap),
			sourceAccountAuthEntry(claim),
			recordedAuthEntry(t, authEntrySigner, claim),
		)
		got, err := newTransactionAuth(transactionXDR, authEntrySigner)
		require.NoError(t, err)
		require.NotNil(t, got)
		assert.Equal(t, authEntryOther, got.SourceAccount)
		assert.Equal(t, []authorizedTree{{EntryIndex: ptr(1), Invocation: swap}, {EntryIndex: ptr(3), Invocation: claim}}, got.Authorized)
		assert.Empty(t, operationAuth(t, got.TransactionXDR))
		assert.Len(t, operationAuth(t, transactionXDR), 4, "the given transaction is not changed")
	})

	sourceCases := map[string]struct {
		source, operationSource string
		wantSource              string
	}{
		"source account credentials are for the transaction source":          {source: authEntrySigner, wantSource: authEntrySigner},
		"source account credentials are for the operation source when set":   {source: authEntryOther, operationSource: authEntrySigner, wantSource: authEntrySigner},
		"source account credentials of another source are not the account's": {source: authEntryOther, wantSource: ""},
	}
	for name, tc := range sourceCases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			got, err := newTransactionAuth(authTransactionXDR(t, tc.source, tc.operationSource, sourceAccountAuthEntry(swap)), authEntrySigner)
			require.NoError(t, err)
			if tc.wantSource == "" {
				assert.Nil(t, got)
				return
			}
			require.NotNil(t, got)
			assert.Equal(t, tc.wantSource, got.SourceAccount)
			assert.Equal(t, []authorizedTree{{EntryIndex: ptr(0), Invocation: swap}}, got.Authorized)
		})
	}

	t.Run("a muxed source is its base account", func(t *testing.T) {
		t.Parallel()
		var base xdr.MuxedAccount
		require.NoError(t, base.SetAddress(authEntrySigner))
		muxed := xdr.MuxedAccount{Type: xdr.CryptoKeyTypeKeyTypeMuxedEd25519, Med25519: &xdr.MuxedAccountMed25519{Id: 7, Ed25519: *base.Ed25519}}
		got, err := newTransactionAuth(authTransactionXDR(t, muxed.Address(), "", sourceAccountAuthEntry(swap)), authEntrySigner)
		require.NoError(t, err)
		require.NotNil(t, got)
		assert.Equal(t, authEntrySigner, got.SourceAccount)
	})

	t.Run("a fee bump is read through to its inner transaction", func(t *testing.T) {
		t.Parallel()
		inner := authTransaction(t, authEntrySigner, "", sourceAccountAuthEntry(swap))
		feeBump, err := txnbuild.NewFeeBumpTransaction(txnbuild.FeeBumpTransactionParams{Inner: inner, FeeAccount: authEntryOther, BaseFee: txnbuild.MinBaseFee})
		require.NoError(t, err)
		feeBumpXDR, err := feeBump.Base64()
		require.NoError(t, err)

		got, err := newTransactionAuth(feeBumpXDR, authEntrySigner)
		require.NoError(t, err)
		require.NotNil(t, got)
		assert.Equal(t, authEntrySigner, got.SourceAccount, "not the fee account")
		var envelope xdr.TransactionEnvelope
		require.NoError(t, xdr.SafeUnmarshalBase64(got.TransactionXDR, &envelope))
		assert.Equal(t, xdr.EnvelopeTypeEnvelopeTypeTxFeeBump, envelope.Type)
		assert.Empty(t, operationAuth(t, got.TransactionXDR))
	})

	t.Run("a transaction with nothing to compare returns nil", func(t *testing.T) {
		t.Parallel()
		payment, err := txnbuild.NewTransaction(txnbuild.TransactionParams{
			SourceAccount:        &txnbuild.SimpleAccount{AccountID: authEntrySigner},
			IncrementSequenceNum: true,
			Operations:           []txnbuild.Operation{&txnbuild.Payment{Destination: authEntryOther, Amount: "1", Asset: txnbuild.NativeAsset{}}},
			BaseFee:              txnbuild.MinBaseFee,
			Preconditions:        txnbuild.Preconditions{TimeBounds: txnbuild.NewInfiniteTimeout()},
		})
		require.NoError(t, err)
		paymentXDR, err := payment.Base64()
		require.NoError(t, err)

		for name, transactionXDR := range map[string]string{
			"a classic transaction":           paymentXDR,
			"a contract call with no auth":    authTransactionXDR(t, authEntrySigner, ""),
			"auth for another address only":   authTransactionXDR(t, authEntryOther, "", recordedAuthEntry(t, authEntryOther, swap)),
			"auth for another source account": authTransactionXDR(t, authEntryOther, "", sourceAccountAuthEntry(swap)),
		} {
			got, err := newTransactionAuth(transactionXDR, authEntrySigner)
			require.NoError(t, err, name)
			assert.Nil(t, got, name)
		}
	})

	t.Run("an entry the account signs as a delegate is not compared", func(t *testing.T) {
		t.Parallel()
		signer, err := utils.ScAddressFromString(authEntrySigner)
		require.NoError(t, err)
		delegate := xdr.SorobanDelegateSignature{Address: *signer, Signature: xdr.ScVal{Type: xdr.ScValTypeScvVoid}}
		other, err := utils.ScAddressFromString(authEntryOther)
		require.NoError(t, err)
		nested := xdr.SorobanDelegateSignature{Address: *other, Signature: xdr.ScVal{Type: xdr.ScValTypeScvVoid}, NestedDelegates: []xdr.SorobanDelegateSignature{delegate}}
		for name, delegates := range map[string][]xdr.SorobanDelegateSignature{"delegate": {delegate}, "nested delegate": {nested}} {
			entry := xdr.SorobanAuthorizationEntry{
				Credentials: xdr.SorobanCredentials{
					Type: xdr.SorobanCredentialsTypeSorobanCredentialsAddressWithDelegates,
					AddressWithDelegates: &xdr.SorobanAddressCredentialsWithDelegates{
						AddressCredentials: xdr.SorobanAddressCredentials{Address: *other, Signature: xdr.ScVal{Type: xdr.ScValTypeScvVoid}},
						Delegates:          delegates,
					},
				},
				RootInvocation: swap,
			}
			_, err := newTransactionAuth(authTransactionXDR(t, authEntryOther, "", entry), authEntrySigner)
			require.ErrorIs(t, err, ErrAuthEntryDelegate, name)
		}
	})

	t.Run("accepts trees at the call limit and rejects more", func(t *testing.T) {
		t.Parallel()
		subCalls := make([]xdr.SorobanAuthorizedInvocation, maxAuthEntryCalls-2)
		for i := range subCalls {
			subCalls[i] = authEntryInvocation(t, "transfer")
		}
		large := recordedAuthEntry(t, authEntrySigner, authEntryInvocation(t, "swap", subCalls...))
		_, err := newTransactionAuth(authTransactionXDR(t, authEntryOther, "", large, recordedAuthEntry(t, authEntrySigner, claim)), authEntrySigner)
		require.NoError(t, err)

		// The limit is on the account's trees together.
		_, err = newTransactionAuth(authTransactionXDR(t, authEntryOther, "", large, recordedAuthEntry(t, authEntrySigner, swap)), authEntrySigner)
		require.ErrorIs(t, err, ErrAuthEntryTooLarge)

		// Other addresses' trees do not count.
		_, err = newTransactionAuth(authTransactionXDR(t, authEntryOther, "", large, recordedAuthEntry(t, authEntryOther, swap)), authEntrySigner)
		require.NoError(t, err)
	})

	t.Run("a value that is not a transaction is an error", func(t *testing.T) {
		t.Parallel()
		for _, value := range []string{"not base64!", "AAAA"} {
			got, err := newTransactionAuth(value, authEntrySigner)
			require.Error(t, err, value)
			assert.Nil(t, got, value)
		}
	})
}
