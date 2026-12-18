package marketplace

import (
	"errors"

	"github.com/Salvionied/apollo/v2"
	"github.com/Salvionied/apollo/v2/backend"
	"github.com/blinklabs-io/gouroboros/ledger/babbage"
	"github.com/blinklabs-io/gouroboros/ledger/common"
)

const pointerRefundRefusal = "The escrow refunds to a pointer address, which these tools cannot pay; nothing was built."

// Keep the ledger's native value intact: apollo.Payment.Units limits each
// quantity to int64, but a live output can hold up to uint64 of an asset.
// The address, assets and datum are immutable. Only the output coin can grow.
type escrowPayout struct {
	output      babbage.BabbageTransactionOutput
	due         int64
	minimumRate int64
}

func plainEscrowPayout(to common.Address, due, floor int64) *escrowPayout {
	return &escrowPayout{output: apollo.NewBabbageOutputSimple(to, uint64(max(due, floor))), due: due}
}

func escrowBuyerPayout(e *Escrow, to common.Address, due, floor int64) (*escrowPayout, error) {
	if e.refundPointer {
		return nil, errors.New(pointerRefundRefusal)
	}
	if e.RefundAddress != "" {
		var err error
		to, err = common.NewAddress(e.RefundAddress)
		if err != nil {
			return nil, err
		}
	}
	p := plainEscrowPayout(to, due, floor)
	if len(e.RefundDatum) != 0 {
		var datum common.Datum
		if err := datum.UnmarshalCBOR(e.RefundDatum); err != nil {
			return nil, err
		}
		var err error
		p.output.DatumOption, err = apollo.NewDatumOptionInline(&datum)
		if err != nil {
			return nil, err
		}
	}
	return p, nil
}

func fullEscrowRefund(e *Escrow, to common.Address) (*escrowPayout, error) {
	p, err := escrowBuyerPayout(e, to, e.Live.Output.Amount().Int64(), 0)
	if err != nil {
		return nil, err
	}
	p.output.OutputAmount.Assets = e.Live.Output.Assets()
	return p, nil
}

func (p *escrowPayout) ClonePayment() (apollo.PaymentI, error) {
	copy := *p
	return &copy, nil
}

func (p *escrowPayout) ToTxOut() (common.TransactionOutput, error) {
	out := p.output
	return &out, nil
}

func (p *escrowPayout) ToValue() (apollo.Value, error) {
	return apollo.NewValue(p.output.OutputAmount.Amount, p.output.OutputAmount.Assets), nil
}

func (p *escrowPayout) EnsureMinUTXO(chain backend.ChainContext) error {
	params, err := chain.ProtocolParams()
	if err != nil {
		return err
	}
	rate := params.CoinsPerUtxoByteValue()
	if rate == p.minimumRate && rate > 0 {
		return nil
	}
	for {
		minimum, err := apollo.MinLovelacePostAlonzo(&p.output, rate)
		if err != nil {
			return err
		}
		if p.output.OutputAmount.Amount >= uint64(minimum) {
			p.minimumRate = rate
			return nil
		}
		// Raising the coin can widen its CBOR integer and change the minimum.
		p.output.OutputAmount.Amount = uint64(minimum)
	}
}

func (p *escrowPayout) lovelace() int64 { return int64(p.output.OutputAmount.Amount) }
func (p *escrowPayout) raised() bool    { return p.lovelace() > p.due }

func (p *escrowPayout) plainRaiseNote() string {
	if p.raised() && p.lovelace() > minPayment {
		return " (raised to the ledger minimum of the output)"
	}
	return raised(p.raised())
}
