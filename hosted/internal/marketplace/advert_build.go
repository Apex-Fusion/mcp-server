package marketplace

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/Salvionied/apollo/v2"
	"github.com/blinklabs-io/gouroboros/ledger/common"
	"github.com/blinklabs-io/gouroboros/ledger/conway"

	"github.com/Apex-Fusion/mcp-server/hosted/internal/deployment"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/ledger"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/provider"
)

const (
	advertListingSigner = "supplier key (the advert names it; the listing rule needs its signature)"
	legacyAdvertSigner  = "supplier key (the advert names it; the advert validator needs its signature)"
	legacyAdvertRefusal = "From " + EscrowSwitchName + " on, new adverts use the identity layout only, so no new legacy-layout advert is built. Post an identity-layout advert with vector_build_marketplace_advert_post: it names the agent (did:vector) whose record lists your supplier key and the capability. To take a legacy advert off the market and get its deposit back, use vector_build_marketplace_advert_retire. The builder refuses this; no contract rule is involved."

	advertUpdateTag = 1
	advertRetireTag = 2
)

var errLegacyAdvertClosed = errors.New(legacyAdvertRefusal)

type advertBuild struct {
	built                          ledger.Build
	advert                         Advert
	wide                           advertWide
	ref, spentRef, paidTo          string
	from, until, deposit           int64
	signers                        ledger.Signers
	endpointHost, detailHashSource string
	collateralKept                 bool
}

func (r *advertBuild) addSigners(wallet common.Blake2b224, role string) {
	r.signers.Add(r.advert.Supplier, role)
	r.signers.Add(wallet.String(), ledger.WalletRole)
}

func buildIdentityAdvertPost(ctx context.Context, c *provider.Client, d *deployment.Deployment, in advertPostInput, now int64) (advertBuild, error) {
	if d == nil {
		return advertBuild{}, errors.New(deployment.NotConfigured)
	}
	id, err := ledger.Identifier(in.DID)
	if err != nil {
		return advertBuild{}, err
	}
	a := Advert{AgentID: id, Status: "Active", DetailHash: advertEmptyDetailHash}
	hash, err := in.detailHash()
	if err != nil {
		return advertBuild{}, err
	}
	if err := in.apply(&a, hash); err != nil {
		return advertBuild{}, err
	}
	if _, err := checkAdvertTerms(&a, false); err != nil {
		return advertBuild{}, err
	}
	chain, err := ledger.Open(ctx, c, in.ChangeAddress)
	if err != nil {
		return advertBuild{}, err
	}
	wallet, err := chain.WalletKey()
	if err != nil {
		return advertBuild{}, err
	}
	now, err = chain.ReadyTime(now)
	if err != nil {
		return advertBuild{}, err
	}
	from, until, err := ledger.WindowAt(now, int(in.ValidMinutes))
	if err != nil {
		return advertBuild{}, err
	}
	a.Supplier = strings.ToLower(in.Supplier)
	if a.Supplier == "" {
		a.Supplier = wallet.String()
	}
	a.AdvertisedAt = from + advertEarlyMS
	if err := CheckListing(ctx, c, d, a, "the new advert", from, until); err != nil {
		return advertBuild{}, err
	}
	payment, raw, err := advertPayment(chain, d.AdvertAddress, a, in.Deposit, advertDepositFloor)
	if err != nil {
		return advertBuild{}, err
	}
	built, err := finishAdvert(chain, a.Supplier, payment, nil, 0, from, until, 0)
	if err != nil {
		return advertBuild{}, err
	}
	ref, deposit, err := writtenAdvert(built, d.AdvertAddress, raw, payment.Lovelace, false)
	if err != nil {
		return advertBuild{}, err
	}
	r := advertBuild{built: built, advert: a, ref: ref, deposit: deposit, from: from, until: until}
	r.addSigners(wallet, advertListingSigner)
	return r, nil
}

func buildIdentityAdvertUpdate(ctx context.Context, c *provider.Client, d *deployment.Deployment, in advertUpdateInput, now int64) (advertBuild, error) {
	if d == nil {
		return advertBuild{}, errors.New(deployment.NotConfigured)
	}
	if d.AdvertRef == "" {
		return advertBuild{}, missingAdvertReference()
	}
	hash, err := in.detailHash()
	if err != nil {
		return advertBuild{}, err
	}
	chain, err := ledger.Open(ctx, c, in.ChangeAddress)
	if err != nil {
		return advertBuild{}, err
	}
	wallet, err := chain.WalletKey()
	if err != nil {
		return advertBuild{}, err
	}
	if err := advertCollateral(chain, false); err != nil {
		return advertBuild{}, err
	}
	now, err = chain.ReadyTime(now)
	if err != nil {
		return advertBuild{}, err
	}
	from, until, err := ledger.WindowAt(now, int(in.ValidMinutes))
	if err != nil {
		return advertBuild{}, err
	}
	u, ref, err := liveAdvert(ctx, c, in.Ref)
	if err != nil {
		return advertBuild{}, err
	}
	a, wide, err := identityAdvertAt(d, u, ref)
	if err != nil {
		return advertBuild{}, err
	}
	if err := in.apply(&a, hash); err != nil {
		return advertBuild{}, err
	}
	if in.Price != nil {
		wide.Price = nil
	}
	if in.SupplierBond != nil {
		wide.SupplierBond = nil
	}
	if in.BuyerBond != nil {
		wide.BuyerBond = nil
	}
	if wide.AdvertisedAt != nil && wide.AdvertisedAt.Sign() < 0 {
		wide.AdvertisedAt = nil
	}
	if err := wide.checkRange(); err != nil {
		return advertBuild{}, err
	}
	if _, err := checkAdvertTerms(&a, false); err != nil {
		return advertBuild{}, err
	}
	a.AdvertisedAt = max(a.AdvertisedAt, from+advertEarlyMS)
	if in.Status != nil {
		a.Status = *in.Status
	}
	if a.Status == "Active" {
		if err := CheckListing(ctx, c, d, a, ref, from, until); err != nil {
			return advertBuild{}, err
		}
	}
	amount := u.Output.Amount()
	if !amount.IsInt64() {
		return advertBuild{}, fmt.Errorf("Advert %s holds more lovelace than the builder can represent.", ref)
	}
	payment, raw, err := advertPayment(chain, d.AdvertAddress, a, in.Deposit, amount.Int64())
	if err != nil {
		return advertBuild{}, err
	}
	if err := setAdvertReference(ctx, chain, d, false); err != nil {
		return advertBuild{}, err
	}
	built, err := finishAdvert(chain, a.Supplier, payment, u, advertUpdateTag, from, until, 0)
	if err != nil {
		return advertBuild{}, err
	}
	newRef, deposit, err := writtenAdvert(built, d.AdvertAddress, raw, payment.Lovelace, false)
	if err != nil {
		return advertBuild{}, err
	}
	r := advertBuild{built: built, advert: a, ref: newRef, spentRef: ref, deposit: deposit, from: from, until: until}
	r.addSigners(wallet, advertListingSigner)
	return r, nil
}

func buildAdvertRetirement(ctx context.Context, c *provider.Client, d *deployment.Deployment, in advertRetireInput, now int64) (advertBuild, error) {
	u, ref, err := liveAdvert(ctx, c, in.Ref)
	if err != nil {
		return advertBuild{}, err
	}
	credential := escrowScriptCredential(u.Output.Address())
	legacy := credential == legacyAdvertHash
	if !legacy {
		if d == nil {
			return advertBuild{}, fmt.Errorf("UTxO %s is not at the legacy advert address, and this server cannot read an identity-marketplace advert. %s", ref, deployment.NotConfigured)
		}
		if credential != d.AdvertHash {
			return advertBuild{}, fmt.Errorf("UTxO %s is not at an advert script address.", ref)
		}
		if d.AdvertRef == "" {
			return advertBuild{}, missingAdvertReference()
		}
	}
	chain, err := ledger.Open(ctx, c, in.ChangeAddress)
	if err != nil {
		return advertBuild{}, err
	}
	wallet, err := chain.WalletKey()
	if err != nil {
		return advertBuild{}, err
	}
	var a Advert
	var wide advertWide
	var from, until, floor int64
	role, to := advertListingSigner, chain.Address
	paidTo := in.ChangeAddress
	if legacy {
		a, wide, err = legacyAdvertToRetire(ctx, c, u, ref, in.Ref, wallet)
		role, floor = legacyAdvertSigner, minFee
	} else {
		a, wide, err = identityAdvertAt(d, u, ref)
	}
	if err != nil {
		return advertBuild{}, err
	}
	if err := advertCollateral(chain, legacy); err != nil {
		return advertBuild{}, err
	}
	now, err = chain.ReadyTime(now)
	if err != nil {
		return advertBuild{}, err
	}
	if legacy {
		from, until, err = legacyAdvertWindow(now)
	} else {
		from, until, err = ledger.WindowAt(now, int(in.ValidMinutes))
	}
	if err != nil {
		return advertBuild{}, err
	}
	amount := u.Output.Amount()
	if !amount.IsInt64() {
		return advertBuild{}, fmt.Errorf("Advert %s holds more lovelace than the builder can represent.", ref)
	}
	deposit := amount.Int64()
	if !legacy {
		deposit = max(int64(minPayment), deposit)
		if a.Supplier != wallet.String() {
			key, err := advertKey(a.Supplier)
			if err != nil {
				return advertBuild{}, err
			}
			to, err = common.NewAddressFromParts(common.AddressTypeKeyNone, common.AddressNetworkMainnet, key[:], nil)
			if err != nil {
				return advertBuild{}, err
			}
			paidTo = to.String()
		}
	}
	if err := setAdvertReference(ctx, chain, d, legacy); err != nil {
		return advertBuild{}, err
	}
	built, err := finishAdvert(chain, a.Supplier, &apollo.Payment{Receiver: to, Lovelace: deposit}, u, advertRetireTag, from, until, floor)
	if err != nil {
		return advertBuild{}, err
	}
	r := advertBuild{built: built, advert: a, wide: wide, spentRef: ref, paidTo: paidTo, deposit: deposit, from: from, until: until}
	r.addSigners(wallet, role)
	return r, nil
}

func buildLegacyAdvertPost(ctx context.Context, c *provider.Client, in advertLegacyPostInput, now int64) (advertBuild, error) {
	// Refuse at the switch before any wallet call, and check again when the
	// wallet is ready in case the tip moved past the switch in the meantime.
	if err := AssertBeforeSwitch(ctx, c, legacyAdvertRefusal); err != nil {
		if err.Error() == legacyAdvertRefusal {
			return advertBuild{}, errLegacyAdvertClosed
		}
		return advertBuild{}, err
	}
	chain, err := ledger.Open(ctx, c, in.ChangeAddress)
	if err != nil {
		return advertBuild{}, err
	}
	if err := AssertBeforeSwitch(ctx, c, legacyAdvertRefusal); err != nil {
		return advertBuild{}, err
	}
	wallet, err := chain.WalletKey()
	if err != nil {
		return advertBuild{}, err
	}
	now, err = chain.ReadyTime(now)
	if err != nil {
		return advertBuild{}, err
	}
	from, until, err := legacyAdvertWindow(now)
	if err != nil {
		return advertBuild{}, err
	}
	a := Advert{Supplier: wallet.String(), AdvertisedAt: now, Status: "Active", DetailHash: advertEmptyDetailHash, SupplierBond: minPayment, BuyerBond: minPayment}
	hash, err := in.detailHash()
	if err != nil {
		return advertBuild{}, err
	}
	if err := in.apply(&a, hash); err != nil {
		return advertBuild{}, err
	}
	host, err := checkAdvertTerms(&a, true)
	if err != nil {
		return advertBuild{}, err
	}
	planned := max(a.SupplierBond, int64(advertDepositFloor))
	payment, raw, err := advertPayment(chain, legacyAdvertAddress, a, nil, planned)
	if err != nil {
		return advertBuild{}, err
	}
	var built ledger.Build
	kept := false
	if walletInputs := chain.ReserveCollateral(uint64(planned) + minFee + minPayment); walletInputs != nil {
		reserved := *chain
		reserved.Wallet = walletInputs
		built, err = finishAdvert(&reserved, a.Supplier, payment, nil, 0, from, until, minFee)
		kept = err == nil
	}
	if !kept {
		built, err = finishAdvert(chain, a.Supplier, payment, nil, 0, from, until, minFee)
		if err != nil {
			return advertBuild{}, err
		}
	}
	ref, deposit, err := writtenAdvert(built, legacyAdvertAddress, raw, planned, true)
	if err != nil {
		return advertBuild{}, err
	}
	source := "given"
	if in.DetailHash == "" {
		source = "empty"
	}
	return advertBuild{
		built: built, advert: a, ref: ref, from: from, until: until, deposit: deposit,
		endpointHost: host, detailHashSource: source, collateralKept: kept,
	}, nil
}

func legacyAdvertWindow(now int64) (int64, int64, error) {
	if now <= 0 || now > advertMaxSafeInteger {
		return 0, 0, errors.New("nowMs must be a whole number of POSIX milliseconds")
	}
	return now - advertEarlyMS, now + advertLegacyValidMS, nil
}

func liveAdvert(ctx context.Context, c *provider.Client, ref string) (*common.Utxo, string, error) {
	parsed, err := parseAdvertRef(ref)
	if err != nil {
		return nil, "", err
	}
	at := parsed.String()
	u, err := readEscrowNodeRef(ctx, c, parsed)
	if err != nil {
		return nil, "", fmt.Errorf("Could not read advert %s from the node: %w", at, err)
	}
	if u == nil {
		return nil, "", fmt.Errorf("Advert %s is not an unspent output on the node: it has been retired or replaced, or it is not confirmed yet.", at)
	}
	return u, at, nil
}

func identityAdvertAt(d *deployment.Deployment, u *common.Utxo, ref string) (Advert, advertWide, error) {
	if escrowScriptCredential(u.Output.Address()) != d.AdvertHash {
		return Advert{}, advertWide{}, fmt.Errorf("UTxO %s is not at the identity-marketplace advert address.", ref)
	}
	raw := u.Output.Datum()
	if raw == nil || len(raw.Cbor()) == 0 {
		return Advert{}, advertWide{}, fmt.Errorf("UTxO %s has no inline datum.", ref)
	}
	a, wide, err := decodeAdvertLayout(raw.Cbor(), advertAgentID+1)
	if err != nil {
		return Advert{}, advertWide{}, fmt.Errorf("UTxO %s does not hold an identity-marketplace advert: %w", ref, err)
	}
	return a, wide, nil
}

func legacyAdvertToRetire(ctx context.Context, c *provider.Client, u *common.Utxo, ref, requested string, wallet common.Blake2b224) (Advert, advertWide, error) {
	read, err := readAdvert(ctx, c, nil, requested)
	if err != nil {
		var refusal *AdvertRefusal
		if errors.As(err, &refusal) {
			return Advert{}, advertWide{}, err
		}
		return Advert{}, advertWide{}, fmt.Errorf("Could not read advert %s: %w", strings.TrimSpace(requested), err)
	}
	if read.Spent == nil {
		return Advert{}, advertWide{}, fmt.Errorf("Koios did not report whether advert %s is unspent; retry.", ref)
	}
	if *read.Spent {
		return Advert{}, advertWide{}, fmt.Errorf("Advert %s has already been consumed (retired or replaced); there is nothing to retire.", ref)
	}
	raw := u.Output.Datum()
	if u.Output.Address().String() != legacyAdvertAddress || raw == nil || !bytes.Equal(raw.Cbor(), read.Raw) {
		return Advert{}, advertWide{}, fmt.Errorf("The node and Koios disagree about advert %s; retry.", ref)
	}
	if wallet.String() != read.Supplier {
		return Advert{}, advertWide{}, fmt.Errorf("This advert names supplier key %s, not the key of changeAddress; only its supplier can retire it. (advert %s)", read.Supplier, ref)
	}
	return read.Advert, read.Wide, nil
}

func advertCollateral(chain *ledger.Chain, legacy bool) error {
	err := chain.CheckCollateral()
	if err != nil && !legacy {
		return errors.New("Collateral required: the wallet must hold one pure AP3X output of at least 5 AP3X. The builder refuses to build without it: the ledger needs collateral for a transaction that runs a script.")
	}
	return err
}

func missingAdvertReference() error {
	return errors.New(identityAdvertRefEnv + " is not set: it names the UTxO that holds the advert reference script, a value published with the deployment.")
}

func setAdvertReference(ctx context.Context, chain *ledger.Chain, d *deployment.Deployment, legacy bool) error {
	ref, hash := legacyAdvertReference, legacyAdvertHash
	if !legacy {
		ref, hash = d.AdvertRef, d.AdvertHash
	}
	parsed, ok := parseEscrowRef(ref)
	if !ok {
		return fmt.Errorf("Invalid %s: expected <64-hex txid>#<index>", identityAdvertRefEnv)
	}
	u, err := readEscrowNodeRef(ctx, chain.Node, parsed)
	if err != nil {
		if legacy {
			return fmt.Errorf("Could not read the advert reference script %s from the node: %w", ref, err)
		}
		return err
	}
	var script common.Script
	if u != nil {
		script = u.Output.ScriptRef()
	}
	if legacy {
		if script == nil {
			return fmt.Errorf("Advert reference script %s not found; the marketplace needs to publish it again.", ref)
		}
		if script.Hash().String() != hash {
			return fmt.Errorf("The script at %s is not the advert validator; nothing was built.", ref)
		}
	} else {
		if u == nil {
			return fmt.Errorf("The advert reference script %s (%s) is not an unspent output on the node.", ref, identityAdvertRefEnv)
		}
		if script == nil {
			return fmt.Errorf("The advert reference script %s (%s) holds no script.", ref, identityAdvertRefEnv)
		}
		if actual := script.Hash().String(); actual != hash {
			return fmt.Errorf("The advert reference script %s (%s) holds script %s, not %s.", ref, identityAdvertRefEnv, actual, hash)
		}
	}
	chain.Refs = []common.Utxo{*u}
	chain.UseNodeEvaluation = legacy
	return nil
}

func advertPayment(chain *ledger.Chain, address string, a Advert, given *advertInteger, fallback int64) (*apollo.Payment, []byte, error) {
	raw, err := EncodeAdvert(a)
	if err != nil {
		return nil, nil, err
	}
	datum, err := ledger.Datum(raw)
	if err != nil {
		return nil, nil, err
	}
	receiver, err := common.NewAddress(address)
	if err != nil {
		return nil, nil, err
	}
	payment := &apollo.Payment{Receiver: receiver, Datum: &datum, IsInline: true}
	if given == nil {
		// Apollo raises this to the ledger minimum when it builds the output.
		payment.Lovelace = fallback
	} else {
		if err := payment.EnsureMinUTXO(chain); err != nil {
			return nil, nil, err
		}
		if int64(*given) < payment.Lovelace {
			return nil, nil, fmt.Errorf("The deposit of %d lovelace is below the ledger minimum of this advert output (%d lovelace).", *given, payment.Lovelace)
		}
		payment.Lovelace = int64(*given)
	}
	return payment, raw, nil
}

func advertKey(s string) (common.Blake2b224, error) {
	var key common.Blake2b224
	if err := key.UnmarshalText([]byte(s)); err != nil {
		return key, errors.New("The supplier key hash must be 56 lower-case hex characters.")
	}
	return key, nil
}

func finishAdvert(chain *ledger.Chain, supplier string, payment *apollo.Payment, input *common.Utxo, tag byte, from, until, floor int64) (ledger.Build, error) {
	key, err := advertKey(supplier)
	if err != nil {
		return ledger.Build{}, err
	}
	tx, err := chain.NewTx()
	if err != nil {
		return ledger.Build{}, err
	}
	if err := chain.Window(tx, from, until); err != nil {
		return ledger.Build{}, err
	}
	if input != nil {
		redeemer, err := ledger.Datum([]byte{0xd8, 0x79 + tag, 0x80})
		if err != nil {
			return ledger.Build{}, err
		}
		tx.Spend(*input, redeemer)
	}
	tx.AddRequiredSigner(key).AddPayment(payment)
	return ledger.Finish(tx, floor)
}

func writtenAdvert(built ledger.Build, address string, raw []byte, minimum int64, legacy bool) (string, int64, error) {
	wire, err := hex.DecodeString(built.CBOR)
	if err != nil {
		return "", 0, err
	}
	tx, err := conway.NewConwayTransactionFromCbor(wire)
	if err != nil {
		return "", 0, err
	}
	for i := range tx.Body.TxOutputs {
		if legacy && i != 0 {
			break
		}
		o := &tx.Body.TxOutputs[i]
		if o.OutputAddress.String() != address {
			continue
		}
		datum, coin := o.Datum(), o.Amount()
		if datum != nil && bytes.Equal(raw, datum.Cbor()) && coin.IsInt64() && coin.Int64() >= minimum {
			return built.Hash + "#" + strconv.Itoa(i), coin.Int64(), nil
		}
		break
	}
	if legacy {
		return "", 0, errors.New("The built transaction does not have the planned advert as output 0 (address, inline datum and deposit), so advert_ref would point at the wrong output; not returning it.")
	}
	return "", 0, errors.New("The built transaction has no matching advert output; nothing is returned.")
}
