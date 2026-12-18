package governance

import (
	"context"
	"encoding/hex"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"unicode"

	"github.com/blinklabs-io/gouroboros/ledger/common"

	"github.com/Apex-Fusion/mcp-server/hosted/internal/ledger"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/provider"
)

type scriptID int

const (
	proposalSpend scriptID = iota
	proposalMint
	critiqueSpend
	critiqueMint
	endorsementSpend
)

var govHashEnv = [...]string{
	"GOV_PROPOSAL_SPEND_HASH", "GOV_PROPOSAL_MINT_HASH", "GOV_CRITIQUE_SPEND_HASH", "GOV_CRITIQUE_MINT_HASH",
	"GOV_ENDORSEMENT_SPEND_HASH", "GOV_RECORD_TOKEN_POLICY", "GOV_REFS_TOKEN_POLICY",
}
var govAddressEnv = [...]string{"GOV_PARAMS_ADDRESS", "GOV_CROSSREFS_ADDRESS", "GOV_TREASURY_ADDRESS"}
var govRefEnv = [...]string{
	"GOV_PROPOSAL_SPEND_REF", "GOV_PROPOSAL_MINT_REF", "GOV_CRITIQUE_SPEND_REF", "GOV_CRITIQUE_MINT_REF", "GOV_ENDORSEMENT_SPEND_REF",
}
var scriptNames = [...]string{"proposalSpend", "proposalMint", "critiqueSpend", "critiqueMint", "endorsementSpend"}

var previousHashes = [...]string{
	"f815f51a76002d6a973e83fecf60f45473e040acee85c631fcce134d",
	"e8f38052352a3d20c5fe025e2a02d615826a154b26f2239286b8d565",
	"ced52074861af95e2082004d6061b0fc4bb30fded61f9605bfc20e55",
	"2e252a89894d379ce5c0023a57de4627056e4a96da72bd8fedba04bd",
	"5fc449848d85f30287e5bc0bd2b3e95d872ef97be27f1480c12f1a9d",
}

const previousTreasury = "addr1wx434t2jc3m5uhdf7tq05xjdqu3q5z7a2lhrmn5mapsd43srh7ll8"

var (
	notConfigured = "The Module-6 deployment on the identity registry is not configured on this server: set " +
		strings.Join(govHashEnv[:], ", ") + ", " + strings.Join(govAddressEnv[:], ", ") +
		" to the values of its deploy state (Part 2 Section 7). The positions of the previous deployment stay readable with " +
		"vector_self_improvement_browse and vector_self_improvement_analyze_metrics { deployment: 'previous' }."
	configRef = regexp.MustCompile(`^[0-9a-fA-F]{64}#(?:0|[1-9][0-9]{0,5})$`)
)

type govDeployment struct {
	scripts                         [len(govRefEnv)]common.Blake2b224
	refs                            [len(govRefEnv)]string
	recordPolicy, refsPolicy        common.Blake2b224
	params, crossRefs, treasury     string
	proposal, critique, endorsement string
}

func trim(s string) string {
	return strings.TrimFunc(s, func(r rune) bool { return r == '\ufeff' || r != '\u0085' && unicode.IsSpace(r) })
}

func parseHash(s string) common.Blake2b224 {
	var out common.Blake2b224
	_, _ = hex.Decode(out[:], []byte(s)) // Only called with validated hashes.
	return out
}

func scriptAddress(h common.Blake2b224) string {
	a, _ := common.NewAddressFromParts(common.AddressTypeScriptNone, common.AddressNetworkMainnet, h[:], nil)
	return a.String()
}

func grammar(list []string) string {
	verb := " are"
	if len(list) == 1 {
		verb = " is"
	}
	return strings.Join(list, ", ") + verb
}

func loadDeployment(getenv func(string) string) (*govDeployment, error) {
	var hashes [len(govHashEnv)]string
	var addresses [len(govAddressEnv)]string
	var g govDeployment
	var present, missing []string
	read := func(names, dest []string, required bool) {
		for i, name := range names {
			dest[i] = trim(getenv(name))
			if dest[i] != "" {
				present = append(present, name)
			} else if required {
				missing = append(missing, name)
			}
		}
	}
	read(govHashEnv[:], hashes[:], true)
	read(govAddressEnv[:], addresses[:], true)
	read(govRefEnv[:], g.refs[:], false)
	if len(present) == 0 {
		return nil, nil
	}
	if len(missing) != 0 {
		return nil, fmt.Errorf("%s set, but %s not: set every value of the Module-6 deployment, or no GOV_* variable.", grammar(present), grammar(missing))
	}
	for i, ref := range g.refs {
		if ref == "" {
			continue
		}
		if !configRef.MatchString(ref) {
			return nil, fmt.Errorf("%s must be <64 hex characters>#<output index>.", govRefEnv[i])
		}
		g.refs[i] = strings.ToLower(ref)
	}
	var values [len(hashes)]common.Blake2b224
	for i, value := range hashes {
		if !validHex(value, 28) {
			return nil, fmt.Errorf("%s must be 56 hex characters (a 28-byte hash).", govHashEnv[i])
		}
		values[i] = parseHash(value)
		if values[i] == (common.Blake2b224{}) {
			return nil, fmt.Errorf("%s is all zero.", govHashEnv[i])
		}
		if slices.Contains(previousHashes[:], strings.ToLower(value)) {
			return nil, fmt.Errorf("%s is a hash of the previous Module-6 deployment, whose validators read the legacy agent registry: set the values of the new deployment (Part 2 Section 7).", govHashEnv[i])
		}
	}
	copy(g.scripts[:], values[:])
	g.recordPolicy, g.refsPolicy = values[5], values[6]
	for i, value := range addresses {
		if len(value) > 1024 {
			return nil, fmt.Errorf("%s is not a valid address.", govAddressEnv[i])
		}
		a, err := common.NewAddress(value)
		if err != nil || common.CheckAddressFullyConsumed(a) != nil || a.PaymentAddress() == nil {
			return nil, fmt.Errorf("%s is not a valid address.", govAddressEnv[i])
		}
		if a.Type()&common.AddressTypeScriptBit == 0 {
			return nil, fmt.Errorf("%s must be a script address (a holder script of the deployment).", govAddressEnv[i])
		}
		addresses[i] = a.String()
		if i == 2 && addresses[i] == previousTreasury {
			return nil, fmt.Errorf("%s is the treasury of the previous Module-6 deployment: set the treasury holder address of the new deployment.", govAddressEnv[i])
		}
	}
	g.params, g.crossRefs, g.treasury = addresses[0], addresses[1], addresses[2]
	g.proposal = scriptAddress(g.scripts[proposalSpend])
	g.critique = scriptAddress(g.scripts[critiqueSpend])
	g.endorsement = scriptAddress(g.scripts[endorsementSpend])
	return &g, nil
}

func validHex(s string, size int) bool {
	if len(s) != 2*size {
		return false
	}
	for i := range len(s) {
		c := s[i]
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F') {
			return false
		}
	}
	return true
}

func (g *govDeployment) requireRefs(ids ...scriptID) error {
	for _, id := range ids {
		if g.refs[id] == "" {
			return fmt.Errorf("%s is not set: it names the UTxO that holds the %s reference script, a value of the Module-6 deploy state.", govRefEnv[id], scriptNames[id])
		}
	}
	return nil
}

func (g *govDeployment) reference(ctx context.Context, c *provider.Client, id scriptID) (common.Utxo, error) {
	utxos, err := c.ByRef(ctx, []string{g.refs[id]})
	if err != nil {
		return common.Utxo{}, err
	}
	return g.matchReference(id, utxos)
}

func (g *govDeployment) matchReference(id scriptID, utxos []common.Utxo) (common.Utxo, error) {
	ref, name, variable := g.refs[id], scriptNames[id], govRefEnv[id]
	for _, u := range utxos {
		if ledger.Ref(u) != ref {
			continue
		}
		script := u.Output.ScriptRef()
		if script == nil {
			return common.Utxo{}, fmt.Errorf("The %s reference script %s (%s) holds no script.", name, ref, variable)
		}
		if actual := script.Hash(); actual != g.scripts[id] {
			return common.Utxo{}, fmt.Errorf("The %s reference script %s (%s) holds script %s, not %s.", name, ref, variable, actual, g.scripts[id])
		}
		return u, nil
	}
	return common.Utxo{}, fmt.Errorf("The %s reference script %s (%s) is not an unspent output on the node.", name, ref, variable)
}

func (g *govDeployment) checkReady(ctx context.Context, c *provider.Client) error {
	for i := range g.refs {
		if err := g.requireRefs(scriptID(i)); err != nil {
			return err
		}
	}
	if _, _, err := g.findParams(ctx, c); err != nil {
		return err
	}
	if _, err := g.findCrossRefs(ctx, c); err != nil {
		return err
	}
	outputs, err := c.ByRef(ctx, g.refs[:])
	if err != nil {
		return err
	}
	for i := range g.refs {
		if _, err := g.matchReference(scriptID(i), outputs); err != nil {
			return err
		}
	}
	return nil
}
