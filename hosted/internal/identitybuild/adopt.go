package identitybuild

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/Salvionied/apollo/v2"
	"github.com/blinklabs-io/gouroboros/ledger/common"
	dp "github.com/blinklabs-io/plutigo/data"

	"github.com/Apex-Fusion/mcp-server/hosted/internal/deployment"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/identity"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/ledger"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/outbound"
	p "github.com/Apex-Fusion/mcp-server/hosted/internal/plutus"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/render"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/wallet"
)

const (
	legacyOwnerPayment = 10_000_000
	allowlistLimit     = 1 << 20
)

var allowlistID = regexp.MustCompile(`^[a-fA-F0-9]{64}$`)

func legacyDID(id string) string {
	return "did:vector:agent:" + deployment.LegacyRegistryPolicyID + ":" + id
}

type adoptInput struct {
	newInput
	DID   string    `json:"did"`
	Proof *[]string `json:"proof"`
}

type legacyEntry struct {
	utxo    common.Utxo
	record  identity.LegacyRecord
	witness *common.Datum
}

type adoptResult struct {
	createResult
	legacy       legacyEntry
	proof        []string
	proofFrom    string
	profileFrom  map[string]string
	ownerIndex   int
	ownerAddress string
}

func (b *builder) legacyRecord(id string) (legacyEntry, error) {
	scriptHash, err := hex.DecodeString(deployment.LegacyRegistryPolicyID)
	if err != nil {
		return legacyEntry{}, err
	}
	address, err := common.NewAddressFromParts(common.AddressTypeScriptNone, common.AddressNetworkMainnet, scriptHash, nil)
	if err != nil {
		return legacyEntry{}, err
	}
	utxo, err := ledger.FindToken(b.ctx, b.node, address.String(), deployment.LegacyRegistryPolicyID, id)
	if err != nil {
		return legacyEntry{}, err
	}
	if utxo == nil {
		return legacyEntry{}, b.missingLegacy(id, address.String())
	}
	where := fmt.Sprintf("The legacy record of %s (%s)", legacyDID(id), ledger.Ref(*utxo))
	var raw []byte
	var datumHash *common.Blake2b256
	switch {
	case utxo.Output.Datum() != nil:
		raw = utxo.Output.Datum().Cbor()
	case utxo.Output.DatumHash() != nil:
		datumHash = utxo.Output.DatumHash()
		raw, err = b.legacyDatumByHash(datumHash)
		if err != nil {
			return legacyEntry{}, err
		}
	default:
		return legacyEntry{}, fmt.Errorf("%s has no datum, so it cannot adopt (Part 2 Section 9.1).", where)
	}
	record, err := identity.DecodeLegacy(raw)
	if err != nil {
		return legacyEntry{}, fmt.Errorf("%s has a datum that does not decode as a legacy record (%w), so it cannot adopt (Part 2 Section 9.1).", where, err)
	}
	if record.Owner.Type == "Script" {
		return legacyEntry{}, fmt.Errorf("%s is owned by the script %s. Adoption needs the signature of the owner key, so a record with a script owner cannot adopt (Part 2 Section 9.1).", where, record.Owner.Hash)
	}
	legacy := legacyEntry{utxo: *utxo, record: record}
	if datumHash != nil {
		if common.Blake2b256Hash(raw) != *datumHash {
			return legacyEntry{}, fmt.Errorf("The datum of the hash %s does not match its hash.", datumHash)
		}
		witness, err := ledger.Datum(raw)
		if err != nil {
			return legacyEntry{}, err
		}
		legacy.witness = &witness
	}
	return legacy, nil
}

func (b *builder) legacyDatumByHash(hash *common.Blake2b256) ([]byte, error) {
	var rows []struct {
		Bytes string `json:"bytes"`
	}
	if err := b.node.Koios(b.ctx, "datum_info", map[string][]string{"_datum_hashes": {hash.String()}}, &rows); err != nil || len(rows) == 0 || rows[0].Bytes == "" {
		return nil, fmt.Errorf("Datum not found for hash: %s. Datum lookups require Koios indexer.", hash)
	}
	return hex.DecodeString(rows[0].Bytes)
}

func (b *builder) missingLegacy(id, address string) error {
	found, err := identity.Find(b.ctx, b.node, b.deployment, id)
	if err != nil {
		return err
	}
	if found != nil {
		return fmt.Errorf("%s is already in the identity registry as %s; there is nothing to adopt.", legacyDID(id), did(id))
	}
	outputs, err := b.node.UTxOs(b.ctx, address)
	if err != nil {
		return err
	}
	var policy common.Blake2b224
	if err := policy.UnmarshalText([]byte(deployment.LegacyRegistryPolicyID)); err != nil {
		return err
	}
	name, err := hex.DecodeString(id)
	if err != nil {
		return err
	}
	for _, output := range outputs {
		if output.Output.Assets() == nil || output.Output.Address().String() != address {
			continue
		}
		if qty := output.Output.Assets().Asset(policy, name); qty != nil && qty.Sign() > 0 {
			return fmt.Errorf("The legacy token of %s shares the output %s with another legacy token. The legacy script never spends such an output, so the record can neither adopt nor deregister (Part 2 Section 9.4).", legacyDID(id), ledger.Ref(output))
		}
	}
	return fmt.Errorf("No legacy record holds the token of %s: it was never registered, or it has been deregistered.", legacyDID(id))
}

func (b *builder) adoptionProof(id string, given *[]string) ([]string, string, error) {
	d := b.deployment
	if given != nil {
		proof := make([]string, len(*given))
		for i, node := range *given {
			proof[i] = strings.ToLower(node)
		}
		if !identity.VerifyAllowlistProof(d.LegacyRoot, id, proof) {
			return nil, "", fmt.Errorf("The proof does not show that %s is on the adoption allowlist: it does not lead to the deployment's root %s.", id, d.LegacyRoot)
		}
		return proof, "given", nil
	}
	if d.AllowlistURL == "" {
		return nil, "", errors.New("This server has no allowlist URL (VECTOR_IDENTITY_ALLOWLIST_URL), so it cannot compute the proof: pass `proof`, the Merkle proof of the identifier from the published allowlist.")
	}
	// The URL is public deployment metadata. Never reflect URL credentials if the server is misconfigured.
	label := d.AllowlistURL
	if u, err := url.Parse(label); err == nil && u.User != nil {
		u.User = nil
		label = u.String()
	}
	ids, err := b.readAllowlist(d.AllowlistURL, label)
	if err != nil {
		return nil, "", err
	}
	if !slices.Contains(ids, id) {
		return nil, "", fmt.Errorf("%s is not on the adoption allowlist: only legacy records minted before the cutoff slot can adopt (Part 2 Section 9.1).", legacyDID(id))
	}
	proof, err := identity.AllowlistProof(ids, id)
	if err != nil {
		return nil, "", fmt.Errorf("The adoption allowlist at %s gives no proof: %w.", label, err)
	}
	if !identity.VerifyAllowlistProof(d.LegacyRoot, id, proof) {
		return nil, "", fmt.Errorf("The allowlist at %s does not give the deployment's root %s, so it is not the published list.", label, d.LegacyRoot)
	}
	if proof == nil {
		proof = []string{}
	}
	return proof, "allowlist", nil
}

func (b *builder) readAllowlist(endpoint, label string) ([]string, error) {
	refuse := func(problem string) ([]string, error) {
		return nil, fmt.Errorf("The adoption allowlist at %s %s. Pass the proof instead.", label, problem)
	}
	status, raw, err := outbound.Do(b.ctx, http.MethodGet, endpoint, http.Header{"Accept": {"application/json"}}, nil, allowlistLimit, 20*time.Second)
	if err != nil {
		return refuse("could not be read (" + allowlistReadError(err, label) + ")")
	}
	if status != http.StatusOK {
		return refuse(fmt.Sprintf("answered HTTP %d", status))
	}
	const invalid = "is not a JSON list of identifiers (64 hex characters each)"
	var ids []string
	if err := json.Unmarshal(raw, &ids); err != nil {
		var syntax *json.SyntaxError
		if errors.As(err, &syntax) {
			return refuse("is not JSON")
		}
		return refuse(invalid)
	}
	if ids == nil {
		return refuse(invalid)
	}
	for i, id := range ids {
		if !allowlistID.MatchString(id) {
			return refuse(invalid)
		}
		ids[i] = strings.ToLower(id)
	}
	return ids, nil
}

func allowlistReadError(err error, label string) string {
	switch {
	case errors.Is(err, outbound.ErrMalformedURL):
		return "safeFetch: malformed URL"
	case errors.Is(err, outbound.ErrScheme):
		return "safeFetch: only https URLs are allowed"
	case errors.Is(err, outbound.ErrCredentials):
		return "safeFetch: credentials in URLs are not allowed"
	case errors.Is(err, outbound.ErrRedirect):
		return "safeFetch: redirect refused (redirects are not followed)"
	case errors.Is(err, outbound.ErrTooLarge):
		return fmt.Sprintf("safeFetch: response exceeds the %d byte cap", allowlistLimit)
	case errors.Is(err, outbound.ErrPrivateAddress), errors.Is(err, outbound.ErrNotResolved):
		if u, parseErr := url.Parse(label); parseErr == nil {
			if errors.Is(err, outbound.ErrPrivateAddress) {
				return "safeFetch: " + u.Hostname() + " resolves to a private or reserved address; refused"
			}
			return "safeFetch: " + u.Hostname() + " does not resolve"
		}
	}
	return err.Error()
}

var profileOrder = [...]string{"name", "description", "framework", "endpoint", "capabilities"}

func adoptedProfile(legacy identity.LegacyRecord, input profileInput) (identity.Record, map[string]string, error) {
	record := identity.Record{
		Lineage: identity.Lineage{Type: "Root"}, Name: legacy.Name, Description: legacy.Description,
		Framework: legacy.Framework, Endpoint: legacy.Endpoint, Capabilities: legacy.Capabilities,
	}
	from := make(map[string]string, len(profileOrder))
	var missing []string
	limits := [...]int{64, 256, 64, 256}
	for i, field := range input.stringsOf(&record) {
		from[field.name] = "given"
		if field.input != nil {
			continue
		}
		from[field.name] = "legacy"
		n := len(*field.value) / 2
		if i == 0 && (n == 0 || n > limits[i]) {
			missing = append(missing, fmt.Sprintf("name (1 to 64 bytes; the legacy name has %d)", n))
		} else if n > limits[i] {
			missing = append(missing, fmt.Sprintf("%s (up to %d bytes; the legacy %s has %d)", field.name, limits[i], field.name, n))
		}
	}
	from["capabilities"] = "given"
	if input.Capabilities == nil {
		from["capabilities"] = "legacy"
		if caps := legacy.Capabilities; len(caps) > 16 || slices.ContainsFunc(caps, func(c string) bool { return len(c) < 2 || len(c) > 128 }) || duplicate(caps) {
			missing = append(missing, "capabilities (up to 16 capabilities of 1 to 64 bytes without duplicates; the legacy list has "+plural(len(caps), "item", "items")+")")
		}
	}
	if len(missing) != 0 {
		return identity.Record{}, nil, fmt.Errorf("The legacy record has fields that break the limits of the identity registry (did:vector method specification, Section 5); give a new value for each: %s.", strings.Join(missing, "; "))
	}
	input.apply(&record)
	return record, from, nil
}

func duplicate(values []string) bool {
	for i, value := range values {
		if slices.Contains(values[:i], value) {
			return true
		}
	}
	return false
}

func (b *builder) buildAdopt(in adoptInput) (adoptResult, error) {
	if err := b.open(in.buildInput); err != nil {
		return adoptResult{}, err
	}
	parties, err := b.setupNew(in.newInput)
	if err != nil {
		return adoptResult{}, err
	}
	id, err := adoptionID(in.DID)
	if err != nil {
		return adoptResult{}, err
	}
	requested, err := creationDeposit(in.Deposit)
	if err != nil {
		return adoptResult{}, err
	}
	legacy, err := b.legacyRecord(id)
	if err != nil {
		return adoptResult{}, err
	}
	proof, proofFrom, err := b.adoptionProof(id, in.Proof)
	if err != nil {
		return adoptResult{}, err
	}
	record, profileFrom, err := adoptedProfile(legacy.record, in.profileInput)
	if err != nil {
		return adoptResult{}, err
	}
	ownerHash := legacy.record.Owner.Hash
	var signers ledger.Signers
	signers.Add(ownerHash, "legacy owner")
	if err := b.newRecord(&record, in.newInput, parties, &signers); err != nil {
		return adoptResult{}, err
	}
	owner := b.chain.Address
	if b.walletHash != ownerHash {
		key, err := hex.DecodeString(ownerHash)
		if err != nil {
			return adoptResult{}, err
		}
		owner, err = common.NewAddressFromParts(common.AddressTypeKeyNone, common.AddressNetworkMainnet, key, nil)
		if err != nil {
			return adoptResult{}, err
		}
	}
	payment, err := b.recordPayment(record, id, requested)
	if err != nil {
		return adoptResult{}, err
	}
	ref, err := b.identityReference()
	if err != nil {
		return adoptResult{}, err
	}
	nodes := make([]dp.PlutusData, len(proof))
	for i, node := range proof {
		nodes[i] = p.Bytes(node)
	}
	mint, err := datumOf(p.Constr(1, p.List(nodes...)))
	if err != nil {
		return adoptResult{}, err
	}
	legacyAction, err := datumOf(p.Constr(1)) // Deregister and Burn use the same nullary constructor.
	if err != nil {
		return adoptResult{}, err
	}
	tx, err := b.transaction([]common.Utxo{ref}, false, containsModule1(record.Parties))
	if err != nil {
		return adoptResult{}, err
	}
	tx.AttachScript(wallet.LegacyRegistryScript()).AddDatum(legacy.witness)
	tx.Spend(legacy.utxo, legacyAction)
	tx.Issue(apollo.NewUnit(deployment.LegacyRegistryPolicyID, id, -1), legacyAction)
	tx.Issue(payment.Units[0], mint)
	tx.AddPayment(payment).PayToAddress(owner, legacyOwnerPayment)
	built, outputs, err := b.finish(tx, &signers)
	if err != nil {
		return adoptResult{}, err
	}
	index, deposit, err := recordOutput(outputs, payment)
	if err != nil {
		return adoptResult{}, err
	}
	ownerAddress := owner.String()
	ownerIndex := slices.IndexFunc(outputs, func(output common.TransactionOutput) bool {
		return output.Address().String() == ownerAddress && output.Assets() == nil && output.Amount().Int64() == legacyOwnerPayment
	})
	if ownerIndex < 0 {
		return adoptResult{}, fmt.Errorf("The built transaction has no output of %s AP3X to %s; nothing is returned.", render.Units(legacyOwnerPayment), ownerAddress)
	}
	return adoptResult{
		createResult: createResult{builtResult: builtResult{built, signers}, id: id, index: index, deposit: deposit, record: record},
		legacy:       legacy, proof: proof, proofFrom: proofFrom, profileFrom: profileFrom, ownerIndex: ownerIndex, ownerAddress: ownerAddress,
	}, nil
}
