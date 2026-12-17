// Package identitybuild builds unsigned Vector identity registry transactions.
package identitybuild

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"

	"github.com/Salvionied/apollo/v2"
	"github.com/blinklabs-io/gouroboros/ledger/common"
	"github.com/blinklabs-io/gouroboros/ledger/conway"
	dp "github.com/blinklabs-io/plutigo/data"

	"github.com/Apex-Fusion/mcp-server/hosted/internal/deployment"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/identity"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/ledger"
	p "github.com/Apex-Fusion/mcp-server/hosted/internal/plutus"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/provider"
)

const (
	minRecord = 10_000_000
	dayMS     = 86_400_000
	weekMS    = 7 * dayMS
	monthMS   = 30 * dayMS
	maxDepth  = 4
)

type validity struct{ lo, hi int64 }

type builder struct {
	ctx        context.Context
	node       *provider.Client
	deployment *deployment.Deployment
	now        int64
	chain      *ledger.Chain
	window     validity
	walletHash string
	config     common.Utxo
	m1         string
}

func (b *builder) open(args buildInput) error {
	chain, err := ledger.Open(b.ctx, b.node, args.ChangeAddress)
	if err != nil {
		return err
	}
	wallet, err := chain.WalletKey()
	if err != nil {
		return err
	}
	if err := chain.CheckCollateral(); err != nil {
		return errors.New("Collateral required: the wallet must hold one pure AP3X output of at least 5 AP3X. The builder refuses to build without it: the ledger needs collateral for a transaction that runs a script.")
	}
	now, err := chain.ReadyTime(b.now)
	if err != nil {
		return err
	}
	lo, hi, err := ledger.WindowAt(now, int(args.ValidMinutes))
	if err != nil {
		return err
	}
	b.chain, b.window, b.walletHash = chain, validity{lo, hi}, wallet.String()
	return nil
}

func (b *builder) requireConfig() error {
	if b.m1 != "" {
		return nil
	}
	utxo, m1, err := identity.Config(b.ctx, b.node, b.deployment)
	if err != nil {
		return err
	}
	b.config, b.m1 = utxo, m1
	return nil
}

func (b *builder) reference(name, variable, ref, expected string) (common.Utxo, error) {
	if ref == "" {
		return common.Utxo{}, fmt.Errorf("%s is not set: it names the UTxO that holds the %s reference script, a value published with the deployment.", variable, name)
	}
	outputs, err := b.node.ByRef(b.ctx, []string{ref})
	if err != nil {
		return common.Utxo{}, err
	}
	label := fmt.Sprintf("The %s reference script %s (%s)", name, ref, variable)
	for _, u := range outputs {
		if ledger.Ref(u) != ref {
			continue
		}
		script := u.Output.ScriptRef()
		if script == nil {
			return common.Utxo{}, fmt.Errorf("%s holds no script.", label)
		}
		if hash := script.Hash().String(); hash != expected {
			return common.Utxo{}, fmt.Errorf("%s holds script %s, not %s.", label, hash, expected)
		}
		return u, nil
	}
	return common.Utxo{}, fmt.Errorf("%s is not an unspent output on the node.", label)
}

func (b *builder) identityReference() (common.Utxo, error) {
	d := b.deployment
	return b.reference("identity", "VECTOR_IDENTITY_REF_UTXO", d.IdentityRef, d.IdentityHash)
}

type consent struct {
	address  common.Address
	amount   uint64
	redeemer common.Datum
}

// A zero balance still needs a withdrawal with the consent redeemer.
func (b *builder) module1Consent() (common.Utxo, consent, error) {
	if b.m1 == "" {
		return common.Utxo{}, consent{}, errors.New("Module-1 consent needs the configuration record.")
	}
	ref, err := b.reference("module1", "VECTOR_IDENTITY_MODULE1_REF_UTXO", b.deployment.Module1Ref, b.m1)
	if err != nil {
		return common.Utxo{}, consent{}, err
	}
	hash, err := hex.DecodeString(b.m1)
	if err != nil {
		return common.Utxo{}, consent{}, err
	}
	address, err := common.NewAddressFromParts(common.AddressTypeNoneScript, common.AddressNetworkMainnet, nil, hash)
	if err != nil {
		return common.Utxo{}, consent{}, err
	}
	amount, err := b.node.Reward(b.ctx, address.String())
	if errors.Is(err, provider.ErrUnregistered) {
		return common.Utxo{}, consent{}, fmt.Errorf("Module-1's stake credential (%s) is not registered on the ledger, so the withdrawal by which Module-1 consents cannot be built: the stake credential must be registered first. Nothing was built.", address)
	}
	if err != nil {
		return common.Utxo{}, consent{}, fmt.Errorf("Could not read the reward account of Module-1's stake credential (%s), which its consent must withdraw in full: %w", address, err)
	}
	redeemer, err := datumOf(p.Constr(0))
	return ref, consent{address, uint64(amount), redeemer}, err
}

func (b *builder) transaction(refs []common.Utxo, config, appoint bool) (*ledger.Tx, error) {
	var approval consent
	if appoint {
		ref, m1, err := b.module1Consent()
		if err != nil {
			return nil, err
		}
		approval = m1
		refs = append(refs, b.config, ref)
	} else if config {
		refs = append(refs, b.config)
	}
	b.chain.Refs = ledger.Dedup(refs)
	tx, err := b.chain.NewTx()
	if err != nil {
		return nil, err
	}
	if err := b.chain.Window(tx, b.window.lo, b.window.hi); err != nil {
		return nil, err
	}
	if appoint {
		tx.Withdraw(approval.address, approval.amount, approval.redeemer)
	}
	return tx, nil
}

func (b *builder) finish(tx *ledger.Tx, signers *ledger.Signers) (ledger.Build, []common.TransactionOutput, error) {
	for _, signer := range *signers {
		var hash common.Blake2b224
		if err := hash.UnmarshalText([]byte(signer.KeyHash)); err != nil {
			return ledger.Build{}, nil, err
		}
		tx.AddRequiredSigner(hash)
	}
	built, err := ledger.Finish(tx, 0)
	if err != nil {
		return ledger.Build{}, nil, err
	}
	signers.Add(b.walletHash, ledger.WalletRole)
	wire, err := hex.DecodeString(built.CBOR)
	if err != nil {
		return ledger.Build{}, nil, err
	}
	finished, err := conway.NewConwayTransactionFromCbor(wire)
	if err != nil {
		return ledger.Build{}, nil, err
	}
	return built, finished.Outputs(), nil
}

func addKey(signers *ledger.Signers, public, role string) {
	signers.Add(identity.KeyHash(public), role)
}

func addSigner(signers *ledger.Signers, signer identity.Signer, controller, role string) {
	switch signer.Type {
	case "KeyHash":
		signers.Add(signer.Hash, role)
	case "ControllerSet":
		addKey(signers, controller, role+" (the controller)")
	}
}

func datumOf(d dp.PlutusData) (common.Datum, error) {
	var datum common.Datum
	raw, err := p.Encode(d)
	if err != nil {
		return datum, err
	}
	datum.Data = d
	datum.SetCbor(raw)
	return datum, nil
}

func (b *builder) recordPayment(record identity.Record, id string, requested int64) (*apollo.Payment, error) {
	address, err := common.NewAddress(b.deployment.IdentityAddress)
	if err != nil {
		return nil, err
	}
	raw, err := identity.Encode(record)
	if err != nil {
		return nil, err
	}
	datum, err := ledger.Datum(raw)
	if err != nil {
		return nil, err
	}
	payment := &apollo.Payment{
		Receiver: address, Lovelace: requested, IsInline: true, Datum: &datum,
		Units: []apollo.Unit{apollo.NewUnit(b.deployment.IdentityHash, id, 1)},
	}
	if err := payment.EnsureMinUTXO(b.chain); err != nil {
		return nil, err
	}
	return payment, nil
}

func recordOutput(outputs []common.TransactionOutput, payment *apollo.Payment) (int, int64, error) {
	unit := payment.Units[0]
	var policy common.Blake2b224
	if err := policy.UnmarshalText([]byte(unit.PolicyId)); err != nil {
		return 0, 0, err
	}
	name, err := hex.DecodeString(unit.Name)
	if err != nil {
		return 0, 0, err
	}
	address := payment.Receiver.String()
	for i, output := range outputs {
		if output.Assets() == nil || output.Address().String() != address {
			continue
		}
		qty := output.Assets().Asset(policy, name)
		if qty != nil && qty.Sign() > 0 {
			return i, output.Amount().Int64(), nil
		}
	}
	return 0, 0, errors.New("The built transaction has no output that holds the record token; nothing is returned.")
}

func refuseInvalid(record identity.Record, m1 string) error {
	if problems := identity.Problems(record, m1); len(problems) != 0 {
		return fmt.Errorf("The new record would not be a valid record: %s.", strings.Join(problems, "; "))
	}
	return nil
}

func did(id string) string { return "did:vector:" + id }
