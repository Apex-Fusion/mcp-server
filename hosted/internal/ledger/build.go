package ledger

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/Salvionied/apollo/v2"
	"github.com/Salvionied/apollo/v2/backend"
	"github.com/blinklabs-io/gouroboros/cbor"
	"github.com/blinklabs-io/gouroboros/ledger/babbage"
	"github.com/blinklabs-io/gouroboros/ledger/common"
	"github.com/blinklabs-io/gouroboros/ledger/shelley"

	"github.com/Apex-Fusion/mcp-server/hosted/internal/provider"
)

// Chain is an address-only view for one build. Repeated fee estimates and
// evaluations must see the same wallet, reference inputs and parameters.
// Apollo's submission and signing paths are deliberately unavailable here.
type Chain struct {
	ctx                      context.Context
	Node                     *provider.Client
	Params                   backend.ProtocolParameters
	prices                   common.ExUnitPrice
	liveClock                bool
	StartMS                  int64
	Address                  common.Address
	Wallet                   []common.Utxo
	Refs                     []common.Utxo
	UseNodeEvaluation        bool
	FallbackToNodeEvaluation bool
}

func Open(ctx context.Context, node *provider.Client, changeAddress string) (*Chain, error) {
	if len(changeAddress) > 1024 {
		return nil, fmt.Errorf("Invalid change address: The text has %d characters, and an address has at most 1024. It starts with: %.40s", len(changeAddress), changeAddress)
	}
	addr, err := common.NewAddress(changeAddress)
	if err != nil || common.CheckAddressFullyConsumed(addr) != nil {
		return nil, fmt.Errorf("Invalid change address: No address type matched for: %s", changeAddress)
	}
	params, prices, err := node.BuildParameters(ctx)
	if err != nil {
		return nil, err
	}
	wallet, err := node.UTxOs(ctx, changeAddress)
	if err != nil {
		return nil, err
	}
	if len(wallet) == 0 {
		return nil, fmt.Errorf("No UTxOs found at %s - the wallet is empty or the address is wrong", changeAddress)
	}
	selected := addr.String()
	for _, u := range wallet {
		if u.Output.Address().String() != selected {
			return nil, errors.New("The node returned an output at a different wallet address.")
		}
	}
	// Keep JSON-only native scripts in balance reads, but do not spend
	// an output when the node cannot establish the script's byte cost.
	wallet = slices.DeleteFunc(wallet, provider.UnverifiedScriptBytes)
	if len(wallet) == 0 {
		return nil, errors.New("No wallet input has verifiable script bytes for fee calculation.")
	}
	return &Chain{ctx: ctx, Node: node, Params: params, prices: prices, Address: addr, Wallet: wallet}, nil
}

func (c *Chain) WalletKey() (common.Blake2b224, error) {
	if c.Address.PaymentAddress() == nil || c.Address.Type()&common.AddressTypeScriptBit != 0 {
		return common.Blake2b224{}, errors.New("Address must have a verification key payment credential, not a script credential.")
	}
	return c.Address.PaymentKeyHash(), nil
}

func (c *Chain) CheckCollateral() error {
	for _, u := range c.Wallet {
		if UsableCollateral(c, u) {
			return nil
		}
	}
	return errors.New("Collateral required: the wallet must hold one pure AP3X output of at least 5 AP3X. The builder refuses to build without it: the ledger needs collateral for a transaction that runs a script.")
}

func (c *Chain) ProtocolParams() (backend.ProtocolParameters, error) { return c.Params, nil }
func (c *Chain) NetworkId() uint8                                    { return uint8(c.Address.NetworkId()) }
func (c *Chain) MaxTxFee() (uint64, error)                           { return backend.ComputeMaxTxFee(c.Params) }
func (c *Chain) GenesisParams() (backend.GenesisParameters, error) {
	return backend.GenesisParameters{}, backend.ErrUnsupported
}
func (c *Chain) CurrentEpoch() (uint64, error) { return 0, backend.ErrUnsupported }
func (c *Chain) Tip() (uint64, error)          { return 0, backend.ErrUnsupported }
func (c *Chain) SubmitTx([]byte) (common.Blake2b256, error) {
	return common.Blake2b256{}, backend.ErrUnsupported
}
func (c *Chain) Utxos(addr common.Address) ([]common.Utxo, error) {
	if addr.String() != c.Address.String() {
		return nil, errors.New("address is not the selected wallet")
	}
	return c.Wallet, nil
}
func (c *Chain) UtxoByRef(hash common.Blake2b256, index uint32) (*common.Utxo, error) {
	for i, u := range c.Refs {
		if u.Id.Id() == hash && u.Id.Index() == index {
			return &c.Refs[i], nil
		}
	}
	return nil, fmt.Errorf("missing reference input %s#%d", hash, index)
}
func (c *Chain) ScriptCbor(hash common.Blake2b224) ([]byte, error) {
	for _, u := range c.Refs {
		if s := u.Output.ScriptRef(); s != nil && s.Hash() == hash {
			return s.RawScriptBytes(), nil
		}
	}
	return nil, fmt.Errorf("missing reference script %s", hash)
}

// EvaluationError retains the exact body that failed so a validator index
// can be matched to its input. It is never written to the service log.
type EvaluationError struct {
	Draft []byte
	cause error
}

func (e *EvaluationError) Error() string { return e.cause.Error() }
func (e *EvaluationError) Unwrap() error { return e.cause }

func (c *Chain) EvaluateTx(tx []byte, inputs []common.Utxo) (map[common.RedeemerKey]common.ExUnits, error) {
	if !c.UseNodeEvaluation {
		result, err := Evaluate(c.ctx, tx, slices.Concat(inputs, c.Refs), c.Params, c.StartMS)
		if err == nil || !c.FallbackToNodeEvaluation || c.ctx.Err() != nil {
			return result, err
		}
		c.UseNodeEvaluation = true
	}
	result, err := c.Node.Evaluate(c.ctx, tx)
	if err != nil {
		return nil, &EvaluationError{Draft: tx, cause: err}
	}
	return result, nil
}

func (c *Chain) NewTx() (*Tx, error) {
	a := apollo.New(c).WithContext(c.ctx).SetWallet(apollo.NewExternalWallet(c.Address)).
		SetChangeAddress(c.Address).AddLoadedUTxOs(c.Wallet...).SetCollateralAmount(collateralAmount)
	for _, u := range c.Refs {
		if _, err := a.AddReferenceInput(u.Id.Id().String(), int(u.Id.Index())); err != nil {
			return nil, err
		}
	}
	return &Tx{Apollo: a.DisableExecutionUnitsEstimation(), chain: c}, nil
}

// ReadyTime samples the wall clock only after the wallet and chain clock
// are ready. A supplied timestamp denotes a replay at a fixed time.
func (c *Chain) ReadyTime(now int64) (int64, error) {
	return c.readyTime(now, false)
}

// EscrowTime leaves clock error rendering to the escrow adapter.
func (c *Chain) EscrowTime(now int64) (int64, error) {
	return c.readyTime(now, true)
}

func (c *Chain) readyTime(now int64, escrow bool) (int64, error) {
	if now != 0 {
		return now, nil
	}
	if err := c.loadClock(escrow); err != nil {
		return 0, err
	}
	c.liveClock = true
	return time.Now().UnixMilli(), nil
}

// Window converts the millisecond bounds to Vector's one-second slots, not
// Cardano mainnet's epoch schedule.
func (c *Chain) Window(tx *Tx, from, until int64) error {
	return c.setWindow(tx, from, until, false)
}

func (c *Chain) EscrowWindow(tx *Tx, from, until int64) error {
	return c.setWindow(tx, from, until, true)
}

func (c *Chain) loadClock(escrow bool) error {
	start := c.StartMS
	var err error
	if start == 0 {
		start, err = c.Node.SystemStart(c.ctx)
	}
	if err != nil {
		if !escrow {
			return fmt.Errorf("Could not read the chain clock from the node: %w", err)
		}
		return err
	}
	if !escrow && start%1000 != 0 {
		return fmt.Errorf("The chain's slot zero time (%d ms) is not a whole number of seconds, so the validity window cannot be placed on slot boundaries; nothing was built.", start)
	}
	c.StartMS = start
	return nil
}

func (c *Chain) setWindow(tx *Tx, from, until int64, escrow bool) error {
	if err := c.loadClock(escrow); err != nil {
		return err
	}
	start := c.StartMS
	if escrow && start%1000 != 0 {
		return fmt.Errorf("The chain's slot zero time (%d ms) is not a whole number of seconds, so the validity range cannot be placed on slot boundaries the way Accept and Reclaim need; nothing was built.", start)
	}
	if from < start || until <= from {
		return errors.New("Invalid transaction validity range.")
	}
	tx.SetValidityStart((from - start) / 1000).SetTtl((until - start) / 1000)
	return nil
}

type Build struct {
	CBOR    string
	Hash    string
	Fee     int64
	Inputs  []shelley.ShelleyTransactionInput
	Outputs []babbage.BabbageTransactionOutput
}

// Finish evaluates the actual unsigned transaction, not a signed draft. A fee
// change can alter coin selection, spending indexes and even the script path.
func Finish(plan *Tx, floor int64) (Build, error) {
	for range 5 {
		tx, err := plan.complete(floor)
		if err != nil {
			return Build{}, err
		}
		wire, err := plan.finalWire(tx, floor)
		if err != nil {
			return Build{}, err
		}
		if tx.GetTx().WitnessSet.WsRedeemers.Len() > 0 {
			done, err := plan.measure(tx, wire)
			if err != nil {
				return Build{}, err
			}
			if !done {
				continue
			}
		}
		body, err := cbor.Encode(&tx.GetTx().Body)
		if err != nil {
			return Build{}, err
		}
		result := tx.GetTx()
		if plan.chain.liveClock && result.Body.Ttl != 0 && time.Now().UnixMilli() >= plan.chain.StartMS+int64(result.Body.Ttl)*1000 {
			return Build{}, errors.New("The transaction expired while it was being built. Build the transaction again.")
		}
		return Build{
			CBOR: hex.EncodeToString(wire), Hash: common.Blake2b256Hash(body).String(), Fee: int64(result.Body.TxFee),
			Inputs: result.Body.TxInputs.Items(), Outputs: result.Body.TxOutputs,
		}, nil
	}
	return Build{}, errors.New("execution budget did not converge")
}
