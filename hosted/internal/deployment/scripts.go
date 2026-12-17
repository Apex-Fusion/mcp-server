package deployment

import (
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"fmt"

	"github.com/blinklabs-io/gouroboros/ledger/common"
	"github.com/blinklabs-io/plutigo/data"
	"github.com/blinklabs-io/plutigo/syn"
	"github.com/fxamacker/cbor/v2"
)

//go:generate sh gen-scripts.sh

//go:embed identity-scripts.json
var blueprintScripts []byte

type blueprint map[string]string

type appliedScript struct {
	hash    common.ScriptHash
	address string
	cbor    common.PlutusV3Script
}

func (s appliedScript) param() data.PlutusData {
	return &data.ByteString{Inner: s.hash[:]}
}

func deriveScripts(d *Deployment, root, seed data.PlutusData) error {
	var scripts blueprint
	if err := json.Unmarshal(blueprintScripts, &scripts); err != nil {
		return fmt.Errorf("read identity blueprint: %w", err)
	}

	holder, err := scripts.deploy("config_holder")
	if err != nil {
		return err
	}
	holderParam := holder.param()
	seal, err := scripts.deploy("config_seal", seed, holderParam)
	if err != nil {
		return err
	}
	legacy, _ := hex.DecodeString(LegacyRegistryPolicyID)
	identity, err := scripts.deploy("identity", &data.ByteString{Inner: legacy}, root, seal.param(), holderParam)
	if err != nil {
		return err
	}
	identityParam := identity.param()
	attestation, err := scripts.deploy("attestation", identityParam)
	if err != nil {
		return err
	}
	delegation, err := scripts.deploy("delegation", identityParam)
	if err != nil {
		return err
	}
	escrow, err := scripts.deploy("escrow", identityParam)
	if err != nil {
		return err
	}
	vault, err := scripts.deploy("vault", identityParam, delegation.param(), escrow.param())
	if err != nil {
		return err
	}
	advert, err := scripts.deploy("advert")
	if err != nil {
		return err
	}

	d.ConfigHolderHash, d.ConfigHolderAddress, d.ConfigHolderScript = holder.hash.String(), holder.address, holder.cbor
	d.ConfigSealHash, d.ConfigSealAddress, d.ConfigSealScript = seal.hash.String(), seal.address, seal.cbor
	d.IdentityHash, d.IdentityAddress, d.IdentityScript = identity.hash.String(), identity.address, identity.cbor
	d.AttestationHash, d.AttestationAddress, d.AttestationScript = attestation.hash.String(), attestation.address, attestation.cbor
	d.DelegationHash, d.DelegationAddress, d.DelegationScript = delegation.hash.String(), delegation.address, delegation.cbor
	d.EscrowHash, d.EscrowAddress, d.EscrowScript = escrow.hash.String(), escrow.address, escrow.cbor
	d.VaultHash, d.VaultAddress, d.VaultScript = vault.hash.String(), vault.address, vault.cbor
	d.AdvertHash, d.AdvertAddress, d.AdvertScript = advert.hash.String(), advert.address, advert.cbor
	return nil
}

func (b blueprint) deploy(name string, params ...data.PlutusData) (appliedScript, error) {
	if b[name] == "" {
		return appliedScript{}, fmt.Errorf("identity blueprint has no script %s", name)
	}
	script, err := applyParams(b[name], params)
	if err != nil {
		return appliedScript{}, fmt.Errorf("apply identity blueprint %s: %w", name, err)
	}
	hash := script.Hash()
	addr, err := common.NewAddressFromParts(common.AddressTypeScriptNone, common.AddressNetworkMainnet, hash[:], nil)
	if err != nil {
		return appliedScript{}, fmt.Errorf("derive identity blueprint %s address: %w", name, err)
	}
	return appliedScript{hash: hash, address: addr.String(), cbor: script}, nil
}

func applyParams(code string, params []data.PlutusData) (common.PlutusV3Script, error) {
	script, err := hex.DecodeString(code)
	if err != nil || len(params) == 0 {
		return script, err
	}
	var flat []byte
	if err := cbor.Unmarshal(script, &flat); err != nil {
		return nil, err
	}
	program, err := syn.DecodeDeBruijn(flat)
	if err != nil {
		return nil, err
	}
	// Aiken wraps the program with left-associated applications of Data constants.
	for _, param := range params {
		program.Term = &syn.Apply[syn.DeBruijn]{
			Function: program.Term,
			Argument: &syn.Constant{Con: &syn.Data{Inner: param}},
		}
	}
	flat, err = syn.Encode(program)
	if err != nil {
		return nil, err
	}
	return cbor.Marshal(flat)
}
