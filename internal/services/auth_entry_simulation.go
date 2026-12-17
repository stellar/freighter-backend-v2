// ABOUTME: Builds a transaction to simulate from an auth entry a wallet is asked to sign.
// ABOUTME: Lists the calls the entry allows that the simulation did not use.
package services

import (
	"bytes"
	"errors"
	"fmt"
	"slices"

	"github.com/stellar/go-stellar-sdk/amount"
	"github.com/stellar/go-stellar-sdk/network"
	"github.com/stellar/go-stellar-sdk/txnbuild"
	"github.com/stellar/go-stellar-sdk/xdr"

	"github.com/stellar/freighter-backend-v2/internal/types"
)

// authEntrySimulationSource is the source account of the built transaction.
// It is never the signer, so the signer's auth is recorded as its own entry.
// Simulation does not need the source account to exist.
const authEntrySimulationSource = "GAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAWHF"

// Reasons an auth entry cannot be turned into a transaction.
var (
	// ErrInvalidAuthEntryXDR: the value is not an auth entry preimage.
	ErrInvalidAuthEntryXDR = errors.New("invalid auth entry XDR")
	// ErrAuthEntryNetworkMismatch: the entry is for another network.
	ErrAuthEntryNetworkMismatch = errors.New("auth entry is for a different network")
	// ErrAuthEntryAddressMismatch: the entry names another address.
	ErrAuthEntryAddressMismatch = errors.New("auth entry is for a different address")
)

// maxAuthEntryCalls caps the calls in an entry, which bounds the response size.
const maxAuthEntryCalls = 100

// ErrAuthEntryTooLarge: the entry has more calls than maxAuthEntryCalls.
var ErrAuthEntryTooLarge = errors.New("auth entry has too many calls")

// ErrAuthEntryDelegate: the account signs an entry as a delegate of another
// address, so the entry's calls are not compared.
var ErrAuthEntryDelegate = errors.New("auth entry is signed as a delegate")

// ErrAuthEntryInsufficient: the simulated call needs an authorization from the
// account that the entry does not include.
var ErrAuthEntryInsufficient = errors.New("auth entry does not cover the simulated call")

// authEntryTransaction is an auth entry in a form that can be simulated.
type authEntryTransaction struct {
	// TransactionXDR makes the entry's root call with no auth attached.
	TransactionXDR string
	// Invocation is the call tree the entry allows.
	Invocation xdr.SorobanAuthorizedInvocation
}

// newAuthEntryTransaction decodes the preimage a wallet is asked to sign and
// builds a transaction that makes the entry's root call.
func newAuthEntryTransaction(authEntryXDR, accountAddress, networkName string) (*authEntryTransaction, error) {
	var preimage xdr.HashIdPreimage
	if err := xdr.SafeUnmarshalBase64(authEntryXDR, &preimage); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidAuthEntryXDR, err)
	}

	var (
		networkID  xdr.Hash
		invocation xdr.SorobanAuthorizedInvocation
	)
	if auth, ok := preimage.GetSorobanAuthorization(); ok {
		networkID, invocation = auth.NetworkId, auth.Invocation
	} else if auth, ok := preimage.GetSorobanAuthorizationWithAddress(); ok {
		networkID, invocation = auth.NetworkId, auth.Invocation
		address, err := auth.Address.String()
		if err != nil {
			return nil, fmt.Errorf("%w: reading the address: %w", ErrInvalidAuthEntryXDR, err)
		}
		if address != accountAddress {
			return nil, ErrAuthEntryAddressMismatch
		}
	} else {
		return nil, fmt.Errorf("%w: not a Soroban authorization", ErrInvalidAuthEntryXDR)
	}

	passphrase, err := networkPassphrase(networkName)
	if err != nil {
		return nil, err
	}
	if networkID != xdr.Hash(network.ID(passphrase)) {
		return nil, ErrAuthEntryNetworkMismatch
	}

	if countCalls(invocation, maxAuthEntryCalls+1) > maxAuthEntryCalls {
		return nil, ErrAuthEntryTooLarge
	}

	hostFunction, err := hostFunctionFromAuthorizedFunction(invocation.Function)
	if err != nil {
		return nil, err
	}
	tx, err := txnbuild.NewTransaction(txnbuild.TransactionParams{
		SourceAccount:        &txnbuild.SimpleAccount{AccountID: authEntrySimulationSource},
		IncrementSequenceNum: true,
		Operations:           []txnbuild.Operation{&txnbuild.InvokeHostFunction{HostFunction: hostFunction}},
		BaseFee:              txnbuild.MinBaseFee,
		Preconditions:        txnbuild.Preconditions{TimeBounds: txnbuild.NewInfiniteTimeout()},
	})
	if err != nil {
		return nil, fmt.Errorf("building the transaction: %w", err)
	}
	transactionXDR, err := tx.Base64()
	if err != nil {
		return nil, fmt.Errorf("encoding the transaction: %w", err)
	}
	return &authEntryTransaction{TransactionXDR: transactionXDR, Invocation: invocation}, nil
}

// countCalls counts the calls in a tree, stopping at limit.
func countCalls(invocation xdr.SorobanAuthorizedInvocation, limit int) int {
	count := 1
	for _, sub := range invocation.SubInvocations {
		if count >= limit {
			break
		}
		count += countCalls(sub, limit-count)
	}
	return count
}

// hostFunctionFromAuthorizedFunction returns the host function for a call.
func hostFunctionFromAuthorizedFunction(function xdr.SorobanAuthorizedFunction) (xdr.HostFunction, error) {
	if args, ok := function.GetContractFn(); ok {
		return xdr.HostFunction{Type: xdr.HostFunctionTypeHostFunctionTypeInvokeContract, InvokeContract: &args}, nil
	}
	if args, ok := function.GetCreateContractHostFn(); ok {
		return xdr.HostFunction{Type: xdr.HostFunctionTypeHostFunctionTypeCreateContract, CreateContract: &args}, nil
	}
	if args, ok := function.GetCreateContractV2HostFn(); ok {
		return xdr.HostFunction{Type: xdr.HostFunctionTypeHostFunctionTypeCreateContractV2, CreateContractV2: &args}, nil
	}
	return xdr.HostFunction{}, fmt.Errorf("%w: unknown authorized function type %d", ErrInvalidAuthEntryXDR, function.Type)
}

// authorizedTree is one call tree an account is asked to allow.
type authorizedTree struct {
	// EntryIndex is the entry's index in the operation's auth, or nil for an
	// entry that is not part of a transaction.
	EntryIndex *int
	Invocation xdr.SorobanAuthorizedInvocation
}

// callsNotPreviewed returns the calls in authorized that the simulation did
// not use for accountAddress, tree by tree and depth first. The result is
// never nil. sourceAccount is the account that source account credentials
// stand for, or "" when they do not count. It returns ErrAuthEntryInsufficient
// when the simulation used a call the trees lack.
func callsNotPreviewed(recorded []xdr.SorobanAuthorizationEntry, accountAddress, sourceAccount string, authorized []authorizedTree) ([]types.CallNotPreviewed, error) {
	// Each recorded tree is matched to the first unused tree with the same root
	// call. One authorized tree covers one recorded tree.
	roots := make([][]byte, len(authorized))
	for j := range authorized {
		root, err := authorized[j].Invocation.Function.MarshalBinary()
		if err != nil {
			return nil, fmt.Errorf("encoding an authorized function: %w", err)
		}
		roots[j] = root
	}
	used := make([]*xdr.SorobanAuthorizedInvocation, len(authorized))
	for i := range recorded {
		address, ok := credentialsAddress(recorded[i].Credentials, sourceAccount)
		if !ok || address != accountAddress {
			continue
		}
		root, err := recorded[i].RootInvocation.Function.MarshalBinary()
		if err != nil {
			return nil, fmt.Errorf("encoding a recorded function: %w", err)
		}
		matched := false
		for j := range authorized {
			if used[j] == nil && bytes.Equal(roots[j], root) {
				used[j], matched = &recorded[i].RootInvocation, true
				break
			}
		}
		if !matched {
			return nil, ErrAuthEntryInsufficient
		}
	}

	calls := []types.CallNotPreviewed{}
	for j := range authorized {
		var err error
		calls, err = appendCallsNotPreviewed(calls, authorized[j].EntryIndex, authorized[j].Invocation, used[j], []int{})
		if err != nil {
			return nil, err
		}
	}
	return calls, nil
}

// appendCallsNotPreviewed walks one call of the entry. used is the recorded
// call matched with it, or nil. Each recorded sub-call is matched to the first
// unused sub-call of the entry that makes the same call, as the network does.
func appendCallsNotPreviewed(calls []types.CallNotPreviewed, entryIndex *int, entry xdr.SorobanAuthorizedInvocation, used *xdr.SorobanAuthorizedInvocation, path []int) ([]types.CallNotPreviewed, error) {
	if used == nil {
		call, err := newCallNotPreviewed(entry.Function, path)
		if err != nil {
			return nil, err
		}
		call.AuthEntryIndex = entryIndex
		calls = append(calls, call)
	}

	matched := make([]*xdr.SorobanAuthorizedInvocation, len(entry.SubInvocations))
	if used != nil {
		unused := make(map[string][]int, len(entry.SubInvocations))
		for i, sub := range entry.SubInvocations {
			key, err := sub.Function.MarshalBinary()
			if err != nil {
				return nil, fmt.Errorf("encoding an authorized function: %w", err)
			}
			unused[string(key)] = append(unused[string(key)], i)
		}
		for i := range used.SubInvocations {
			key, err := used.SubInvocations[i].Function.MarshalBinary()
			if err != nil {
				return nil, fmt.Errorf("encoding a recorded function: %w", err)
			}
			candidates := unused[string(key)]
			if len(candidates) == 0 {
				return nil, ErrAuthEntryInsufficient
			}
			matched[candidates[0]] = &used.SubInvocations[i]
			unused[string(key)] = candidates[1:]
		}
	}

	for i, sub := range entry.SubInvocations {
		var err error
		calls, err = appendCallsNotPreviewed(calls, entryIndex, sub, matched[i], append(slices.Clone(path), i))
		if err != nil {
			return nil, err
		}
	}
	return calls, nil
}

// tokenContractIDs returns the contracts the trees call with a standard token
// function, without repeats.
func tokenContractIDs(trees []authorizedTree) []string {
	ids := []string{}
	var walk func(invocation xdr.SorobanAuthorizedInvocation)
	walk = func(invocation xdr.SorobanAuthorizedInvocation) {
		if args, ok := invocation.Function.GetContractFn(); ok && args.ContractAddress.Type == xdr.ScAddressTypeScAddressTypeContract {
			contractID, err := args.ContractAddress.String()
			if err == nil && tokenCallEffect(contractID, string(args.FunctionName), args.Args) != nil && !slices.Contains(ids, contractID) {
				ids = append(ids, contractID)
			}
		}
		for _, sub := range invocation.SubInvocations {
			walk(sub)
		}
	}
	for i := range trees {
		walk(trees[i].Invocation)
	}
	return ids
}

// credentialsAddress returns the address an entry is for. Source account
// credentials are for sourceAccount, or for no address when it is "".
func credentialsAddress(credentials xdr.SorobanCredentials, sourceAccount string) (string, bool) {
	if credentials.Type == xdr.SorobanCredentialsTypeSorobanCredentialsSourceAccount {
		return sourceAccount, sourceAccount != ""
	}
	var scAddress xdr.ScAddress
	if address, ok := credentials.GetAddress(); ok {
		scAddress = address.Address
	} else if address, ok := credentials.GetAddressV2(); ok {
		scAddress = address.Address
	} else if address, ok := credentials.GetAddressWithDelegates(); ok {
		scAddress = address.AddressCredentials.Address
	} else {
		return "", false
	}
	address, err := scAddress.String()
	return address, err == nil
}

// isDelegate reports whether address signs an entry as a delegate of the
// entry's own address.
func isDelegate(credentials xdr.SorobanCredentials, address string) bool {
	withDelegates, ok := credentials.GetAddressWithDelegates()
	return ok && hasDelegate(withDelegates.Delegates, address)
}

func hasDelegate(delegates []xdr.SorobanDelegateSignature, address string) bool {
	for i := range delegates {
		if delegate, err := delegates[i].Address.String(); err == nil && delegate == address {
			return true
		}
		if hasDelegate(delegates[i].NestedDelegates, address) {
			return true
		}
	}
	return false
}

// newCallNotPreviewed describes one call of an entry.
func newCallNotPreviewed(function xdr.SorobanAuthorizedFunction, path []int) (types.CallNotPreviewed, error) {
	call := types.CallNotPreviewed{Path: path}
	args, ok := function.GetContractFn()
	if !ok {
		call.Effect = &types.CallEffect{Type: types.CallEffectCreateContract}
		return call, nil
	}
	contractID, err := args.ContractAddress.String()
	if err != nil {
		return types.CallNotPreviewed{}, fmt.Errorf("reading a contract address: %w", err)
	}
	call.ContractID = contractID
	call.Function = string(args.FunctionName)
	call.Effect = tokenCallEffect(contractID, call.Function, args.Args)
	return call, nil
}

// tokenCallEffect reads a call as a standard token function, or returns nil
// when its name or arguments are not the standard ones.
func tokenCallEffect(contractID, function string, args []xdr.ScVal) *types.CallEffect {
	effect := &types.CallEffect{TokenID: contractID}
	var ok bool
	switch function {
	case "transfer":
		effect.Type = types.CallEffectTransfer
		ok = len(args) == 3 && scAddress(args[0], &effect.From) && scAddress(args[1], &effect.To) && scAmount(args[2], &effect.Amount)
	case "transfer_from":
		effect.Type = types.CallEffectTransfer
		ok = len(args) == 4 && scAddress(args[0], &effect.Spender) && scAddress(args[1], &effect.From) && scAddress(args[2], &effect.To) && scAmount(args[3], &effect.Amount)
	case "approve":
		effect.Type = types.CallEffectApprove
		ok = len(args) == 4 && scAddress(args[0], &effect.From) && scAddress(args[1], &effect.Spender) && scAmount(args[2], &effect.Amount) && scU32(args[3], &effect.ExpirationLedger)
	case "burn":
		effect.Type = types.CallEffectBurn
		ok = len(args) == 2 && scAddress(args[0], &effect.From) && scAmount(args[1], &effect.Amount)
	case "burn_from":
		effect.Type = types.CallEffectBurn
		ok = len(args) == 3 && scAddress(args[0], &effect.Spender) && scAddress(args[1], &effect.From) && scAmount(args[2], &effect.Amount)
	}
	if !ok {
		return nil
	}
	return effect
}

func scAddress(value xdr.ScVal, dest *string) bool {
	address, ok := value.GetAddress()
	if !ok {
		return false
	}
	encoded, err := address.String()
	if err != nil {
		return false
	}
	*dest = encoded
	return true
}

// scAmount reads a token amount, which is never negative.
func scAmount(value xdr.ScVal, dest *string) bool {
	parts, ok := value.GetI128()
	if !ok || parts.Hi < 0 {
		return false
	}
	*dest = amount.String128Raw(parts)
	return true
}

func scU32(value xdr.ScVal, dest **uint32) bool {
	u32, ok := value.GetU32()
	if !ok {
		return false
	}
	converted := uint32(u32)
	*dest = &converted
	return true
}

func networkPassphrase(networkName string) (string, error) {
	switch networkName {
	case types.PUBLIC:
		return network.PublicNetworkPassphrase, nil
	case types.TESTNET:
		return network.TestNetworkPassphrase, nil
	default:
		return "", fmt.Errorf("unknown network %q", networkName)
	}
}
