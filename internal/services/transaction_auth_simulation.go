// ABOUTME: Reads the Soroban auth a transaction carries for one account.
// ABOUTME: Builds the same transaction with its auth removed, to simulate what the contract asks for.
package services

import (
	"fmt"

	"github.com/stellar/go-stellar-sdk/xdr"
)

// transactionAuth is the auth a transaction carries for one account.
type transactionAuth struct {
	// TransactionXDR is the transaction with its auth removed.
	TransactionXDR string
	// SourceAccount is the account that source account credentials stand for.
	SourceAccount string
	// Authorized are the call trees the transaction carries for the account.
	Authorized []authorizedTree
}

// newTransactionAuth reads the auth a transaction carries for accountAddress.
// It returns nil when the transaction carries none,
// ErrAuthEntryTooLarge when the trees have more calls than maxAuthEntryCalls,
// and ErrAuthEntryDelegate when the account signs an entry as a delegate.
func newTransactionAuth(transactionXDR, accountAddress string) (*transactionAuth, error) {
	var envelope xdr.TransactionEnvelope
	if err := xdr.SafeUnmarshalBase64(transactionXDR, &envelope); err != nil {
		return nil, fmt.Errorf("decoding the transaction: %w", err)
	}
	switch envelope.Type {
	case xdr.EnvelopeTypeEnvelopeTypeTx, xdr.EnvelopeTypeEnvelopeTypeTxV0, xdr.EnvelopeTypeEnvelopeTypeTxFeeBump:
	default:
		return nil, fmt.Errorf("unknown envelope type %d", envelope.Type)
	}

	// A contract call is the only operation of its transaction.
	operations := envelope.Operations()
	if len(operations) != 1 {
		return nil, nil
	}
	invoke := operations[0].Body.InvokeHostFunctionOp
	if operations[0].Body.Type != xdr.OperationTypeInvokeHostFunction || invoke == nil {
		return nil, nil
	}

	source := envelope.SourceAccount()
	if operations[0].SourceAccount != nil {
		source = *operations[0].SourceAccount
	}
	sourceAccount := source.ToAccountId().Address()

	var authorized []authorizedTree
	calls := 0
	for i := range invoke.Auth {
		if isDelegate(invoke.Auth[i].Credentials, accountAddress) {
			return nil, ErrAuthEntryDelegate
		}
		address, ok := credentialsAddress(invoke.Auth[i].Credentials, sourceAccount)
		if !ok || address != accountAddress {
			continue
		}
		calls += countCalls(invoke.Auth[i].RootInvocation, maxAuthEntryCalls+1-calls)
		if calls > maxAuthEntryCalls {
			return nil, ErrAuthEntryTooLarge
		}
		entryIndex := i
		authorized = append(authorized, authorizedTree{EntryIndex: &entryIndex, Invocation: invoke.Auth[i].RootInvocation})
	}
	if len(authorized) == 0 {
		return nil, nil
	}

	// The envelope shares the operation, so this removes the auth from it.
	invoke.Auth = nil
	stripped, err := xdr.MarshalBase64(envelope)
	if err != nil {
		return nil, fmt.Errorf("encoding the transaction: %w", err)
	}
	return &transactionAuth{TransactionXDR: stripped, SourceAccount: sourceAccount, Authorized: authorized}, nil
}
