package reputation

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"strconv"

	"github.com/Salvionied/apollo/v2"
	"github.com/blinklabs-io/gouroboros/ledger/babbage"
	"github.com/blinklabs-io/gouroboros/ledger/common"
	"github.com/blinklabs-io/gouroboros/ledger/conway"

	"github.com/Apex-Fusion/mcp-server/hosted/internal/deployment"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/identity"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/ledger"
	p "github.com/Apex-Fusion/mcp-server/hosted/internal/plutus"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/provider"
)

type buildRequest struct {
	ChangeAddress      string   `json:"changeAddress"`
	DID                string   `json:"did"`
	Capabilities       []string `json:"capabilities"`
	Owner              *string  `json:"owner_key_hash"`
	Amount             *float64 `json:"amount"`
	OpeningRef         string   `json:"opening_ref"`
	StakeRef           *string  `json:"stake_ref"`
	AllowSecondOpening bool     `json:"allow_second_opening"`
	ValidMinutes       int      `json:"valid_minutes"`
}

type builder struct {
	ctx     context.Context
	chain   *ledger.Chain
	records []identity.Entry
	refs    moduleRefs
	window
	now, amount     int64
	id, did, wallet string
}

func newBuilder(ctx context.Context, c *provider.Client, d *deployment.Deployment, a buildRequest, now int64, exit bool) (*builder, error) {
	if d == nil {
		return nil, errors.New(deployment.NotConfigured)
	}
	id, err := agentID(a.DID)
	if err != nil {
		return nil, err
	}
	if err := assertRegistry(d); err != nil {
		return nil, err
	}
	lo, hi, err := ledger.WindowAt(now, a.ValidMinutes)
	if err != nil {
		return nil, err
	}
	var amount int64
	if a.Amount != nil {
		amount, err = toLovelace(*a.Amount)
		if err != nil {
			return nil, err
		}
	}
	start, err := assertVectorMainnet(ctx, c)
	if err != nil {
		return nil, err
	}
	chain, err := ledger.Open(ctx, c, a.ChangeAddress)
	if err != nil {
		return nil, err
	}
	chain.StartMS = start
	key, err := chain.WalletKey()
	if err != nil {
		return nil, err
	}
	refs, err := readModuleReferences(ctx, c)
	if err != nil {
		return nil, err
	}
	var records []identity.Entry
	if exit {
		// Exits spend against the current record, including a tombstone. No
		// effective-status or ancestor check applies to this action.
		record, err := identity.Require(ctx, c, d, id, "record of the agent")
		if err != nil {
			return nil, err
		}
		records = []identity.Entry{record}
	} else {
		records, err = identity.WithAncestors(ctx, c, d, id, "record of the agent")
		if err != nil {
			return nil, err
		}
	}
	return &builder{ctx: ctx, chain: chain, records: records, refs: refs, window: window{lo, hi}, now: now, amount: amount, id: id, did: "did:vector:" + id, wallet: key.String()}, nil
}

type transactionPlan struct {
	payment, payout *apollo.Payment
	input           *stakeOutput
	redeemer        p.Data
	mint            bool
	signers         ledger.Signers
}

type builtOutput struct {
	ledger.Build
	ref      string
	lovelace int64
}

func inline(d p.Data) (*common.Datum, error) {
	raw, err := p.Encode(d)
	if err != nil {
		return nil, err
	}
	datum := &common.Datum{Data: d}
	datum.SetCbor(raw)
	return datum, nil
}

func stakePayment(d stakeDatum, lovelace int64, name []byte) (*apollo.Payment, error) {
	value, err := d.value()
	if err != nil {
		return nil, err
	}
	datum, err := inline(value)
	if err != nil {
		return nil, err
	}
	// The address is fixed by the deployment, not supplied by a caller.
	address, err := common.NewAddress(reputationAddress)
	if err != nil {
		return nil, err
	}
	payment := &apollo.Payment{Receiver: address, Lovelace: lovelace, IsInline: true, Datum: datum}
	if name != nil {
		payment.Units = []apollo.Unit{apollo.NewUnit(reputationPolicy, hex.EncodeToString(name), 1)}
	}
	return payment, nil
}

func (b *builder) assemble(chain *ledger.Chain, plan transactionPlan, token []byte) (builtOutput, error) {
	if plan.input != nil {
		if err := chain.CheckCollateral(); err != nil {
			return builtOutput{}, err
		}
		refs := make([]common.Utxo, 0, 3+len(b.records))
		refs = append(refs, b.refs.script, b.refs.params, b.refs.cross)
		for _, record := range b.records {
			refs = append(refs, record.UTxO)
		}
		chain.Refs = ledger.Dedup(refs)
	}
	tx, err := chain.NewTx()
	if err != nil {
		return builtOutput{}, err
	}
	if err := chain.Window(tx, b.lo, b.hi); err != nil {
		return builtOutput{}, err
	}
	if plan.input != nil {
		redeemer, err := inline(plan.redeemer)
		if err != nil {
			return builtOutput{}, err
		}
		tx.Spend(plan.input.utxo, *redeemer)
		if plan.mint {
			// CreateStake and MintStakeToken are both constructor 0, with no fields.
			tx.Issue(plan.payment.Units[0], *redeemer)
		}
	}
	for _, signer := range plan.signers {
		var hash common.Blake2b224
		if err := hash.UnmarshalText([]byte(signer.KeyHash)); err != nil {
			return builtOutput{}, err
		}
		tx.AddRequiredSigner(hash)
	}
	tx.AddPayment(plan.payment)
	if plan.payout != nil {
		tx.AddPayment(plan.payout)
	}
	built, err := ledger.Finish(tx, 0)
	if err != nil {
		return builtOutput{}, err
	}
	return findOutput(built, plan, token)
}

func findOutput(built ledger.Build, plan transactionPlan, token []byte) (builtOutput, error) {
	wire, err := hex.DecodeString(built.CBOR)
	if err != nil {
		return builtOutput{}, err
	}
	tx, err := conway.NewConwayTransactionFromCbor(wire)
	if err != nil {
		return builtOutput{}, err
	}
	outputs := tx.Outputs()
	for index, out := range outputs {
		if out.Address().String() != reputationAddress {
			continue
		}
		datum := out.Datum()
		if datum == nil || !bytes.Equal(datum.Cbor(), plan.payment.Datum.Cbor()) {
			continue
		}
		if token != nil {
			assets := out.Assets()
			if assets == nil {
				continue
			}
			quantity := assets.Asset(policyHash, token)
			if quantity == nil || !quantity.IsInt64() || quantity.Int64() != 1 {
				continue
			}
		} else if out.Assets() != nil {
			continue
		}
		if plan.payout != nil {
			if index != 0 || len(outputs) < 2 || outputs[1].Address().String() != plan.payout.Receiver.String() ||
				!outputs[1].Amount().IsInt64() || outputs[1].Amount().Int64() != plan.payout.Lovelace ||
				outputs[1].Assets() != nil || outputs[1].DatumHash() != nil {
				return builtOutput{}, errors.New("The built transaction does not have the planned stake payout at output 1; not returning it.")
			}
		}
		amount := out.Amount()
		if amount.IsInt64() && amount.Int64() >= plan.payment.Lovelace {
			return builtOutput{built, built.Hash + "#" + strconv.Itoa(index), amount.Int64()}, nil
		}
	}
	return builtOutput{}, errors.New("The built transaction does not have the planned output at the reputation address (address, inline datum and token); not returning it.")
}

func assertMeansForStake(chain *ledger.Chain, opening, stake int64) error {
	var spendable, kept int64
	for _, u := range chain.Wallet {
		value := u.Output.Amount()
		if !value.IsInt64() || value.Int64() > math.MaxInt64-spendable-kept {
			return errors.New("The wallet value is out of range; nothing was built.")
		}
		available := value.Int64()
		if u.Output.Assets() != nil {
			out, ok := u.Output.(*babbage.BabbageTransactionOutput)
			if !ok {
				return errors.New("The ledger minimum of a wallet output with tokens could not be read; nothing was built.")
			}
			minimum, err := apollo.MinLovelacePostAlonzo(out, chain.Params.CoinsPerUtxoByteValue())
			if err != nil {
				return err
			}
			keep := min(minimum, available)
			kept += keep
			available -= keep
		}
		spendable += available
	}
	if stake > math.MaxInt64-twoStepFeeAllowance-opening {
		return errors.New("The stake amount is out of range; nothing was built.")
	}
	needed := opening + stake + twoStepFeeAllowance
	if spendable < needed {
		besides := ""
		if kept > 0 {
			besides = ", besides " + ada(kept) + " that its outputs with tokens must keep"
		}
		return fmt.Errorf("The wallet can spend %s%s; a stake needs %s: the opening output of %s, the stake of %s and about %s of fees for the two steps. Nothing was built.", ada(spendable), besides, ada(needed), ada(opening), ada(stake), ada(twoStepFeeAllowance))
	}
	return nil
}

// The opening does not need collateral itself. Exclude the smallest suitable
// output when the rest may still pay the opening, fee and change.
func reserveCollateral(wallet []common.Utxo, lock int64) []common.Utxo {
	const minCollateral = 5_000_000
	const minFeeAndChange = 1_500_000
	var total, smallest int64
	var reserved int
	for i, u := range wallet {
		amount := u.Output.Amount().Int64() // Already checked by assertMeansForStake.
		total += amount
		if u.Output.Assets() == nil && amount >= minCollateral && (smallest == 0 || amount < smallest) {
			smallest, reserved = amount, i
		}
	}
	if smallest == 0 || total-smallest < lock+minFeeAndChange {
		return nil
	}
	without := make([]common.Utxo, 0, len(wallet)-1)
	chosen := wallet[reserved].Id
	for _, u := range wallet {
		if u.Id.Id() != chosen.Id() || u.Id.Index() != chosen.Index() {
			without = append(without, u)
		}
	}
	return without
}
