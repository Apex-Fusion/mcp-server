package reputation

import (
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"

	"github.com/Apex-Fusion/mcp-server/hosted/internal/identity"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/ledger"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/render"
)

const (
	transactionPurpose  = 8
	openingAmount       = 2_000_000
	twoStepFeeAllowance = 1_500_000
	maxListedOpenings   = 5
)

type window struct{ lo, hi int64 }

func assertActive(records []identity.Entry, w window) error {
	self := records[0]
	did := "did:vector:" + self.ID
	status, err := identity.Effective(self.Record, identity.ByID(records[1:]), w.lo, w.hi)
	if err != nil {
		return fmt.Errorf("The status of %s cannot be found: %s. Nothing was built.", did, err)
	}
	if status != "Active" {
		return fmt.Errorf("%s is %s over the validity window %s to %s. This action needs a record whose effective status is Active over the whole window: no hold in force, an Accountable Party that covers the window, and Active parents for a subagent (a smaller valid_minutes keeps the window short when a party ends soon). Nothing was built.", did, status, isoOrRaw(w.lo), isoOrRaw(w.hi))
	}
	return nil
}

func isDeclared(r identity.Record, owner string) bool {
	return owner == identity.KeyHash(r.Controller) || identity.ActiveKey(r, owner, transactionPurpose)
}

func assertDeclaredOwner(r identity.Record, owner, did string) error {
	if !isDeclared(r, owner) {
		return fmt.Errorf("The owner key %s is not a declared key of %s: it is neither the controller key nor a key that the record lists with the transaction purpose. Pass owner_key_hash with the controller key or with a key that the record lists with the transaction purpose. Nothing was built.", owner, did)
	}
	return nil
}

func capabilityList(capabilities []string) string {
	if len(capabilities) == 0 {
		return "(none)"
	}
	text := capabilitiesText(capabilities)
	for i := range text {
		text[i] = render.Cell(text[i], 64)
	}
	return strings.Join(text, ", ")
}

func missingCapabilities(requested, listed []string) []string {
	var missing []string
	for _, cap := range requested {
		if !slices.Contains(listed, cap) {
			missing = append(missing, cap)
		}
	}
	return missing
}

func stakedCapabilities(requested, listed []string, did string) ([]string, error) {
	if len(requested) == 0 {
		return nil, errors.New("Name at least one capability to stake on.")
	}
	caps := make([]string, 0, len(requested))
	for _, c := range requested {
		if c == "" {
			return nil, errors.New("Each capability must be non-empty text.")
		}
		hexCap := hex.EncodeToString([]byte(c))
		if slices.Contains(caps, hexCap) {
			return nil, fmt.Errorf("Capability %s is named twice.", render.Cell(c, 80))
		}
		caps = append(caps, hexCap)
	}
	if missing := missingCapabilities(caps, listed); len(missing) != 0 {
		return nil, fmt.Errorf("Capability %s is not in the record of %s, which lists: %s. The validator accepts only capabilities that the record lists, byte for byte.", capabilityList(missing), did, capabilityList(listed))
	}
	return caps, nil
}

func stakeSigners(controller, did, owner string) ledger.Signers {
	var keys ledger.Signers
	keys.Add(controller, "controller of "+did+" (the validator reads controller_signed)")
	if owner != "" {
		keys.Add(owner, "owner of the stake (the validator reads owner_credential)")
	}
	return keys
}

func payeeOf(record identity.Record, owner string) (hash, reason string) {
	if isDeclared(record, owner) {
		return owner, "owner"
	}
	return identity.KeyHash(record.Controller), "controller"
}

func isoOrRaw(ms int64) string {
	// JavaScript's Date only represents timestamps within this interval.
	if ms < -8_640_000_000_000_000 || ms > 8_640_000_000_000_000 {
		return strconv.FormatInt(ms, 10)
	}
	return render.ISO(ms)
}

func readyAt(updated int64, params stakeParams) (int64, error) {
	if params.cooldown > math.MaxInt64-updated-999 {
		return 0, errors.New("The module's stake cooldown is out of range; nothing was built.")
	}
	return updated + params.cooldown, nil
}

func hours(ms int64) string {
	return strconv.FormatFloat(float64(ms)/3_600_000, 'f', -1, 64)
}

func cooldownWindow(now int64, w window, d stakeDatum, params stakeParams) (window, error) {
	ready, err := readyAt(d.updated, params)
	if err != nil {
		return w, err
	}
	firstSlot := (ready + 999) / 1000 * 1000
	if firstSlot > now-now%1000 {
		return w, fmt.Errorf("Too early: the stake changed at %s and its cooldown of %s h (stake_cooldown) ends at %s (%s). Build again after that time.", isoOrRaw(d.updated), hours(params.cooldown), isoOrRaw(ready), isoOrRaw(firstSlot))
	}
	w.lo = max(w.lo, firstSlot)
	return w, nil
}

func shownOpenings(openings []stakeOutput, r identity.Record) ([]stakeOutput, int) {
	n := min(len(openings), maxListedOpenings)
	shown := make([]stakeOutput, 0, n)
	for _, preferred := range [...]bool{true, false} {
		for _, o := range openings {
			if len(shown) == n {
				return shown, len(openings) - n
			}
			if isDeclared(r, o.datum.owner) == preferred {
				shown = append(shown, o)
			}
		}
	}
	return shown, len(openings) - n
}

func openingList(openings []stakeOutput, r identity.Record) string {
	shown, more := shownOpenings(openings, r)
	var list strings.Builder
	for i, o := range shown {
		if i != 0 {
			list.WriteString(", ")
		}
		fmt.Fprintf(&list, "%s (%s, owner %s)", o.ref, ada(o.utxo.Output.Amount().Int64()), o.datum.owner)
	}
	if more > 0 {
		fmt.Fprintf(&list, " and %d more", more)
	}
	return list.String()
}

func assertNoStake(held agentFunds, did string, r identity.Record) error {
	if len(held.stakes) == 0 {
		return nil
	}
	var openings string
	if count := len(held.openings); count > 0 {
		subject := "An opening output that names the agent is"
		if count > 1 {
			subject = fmt.Sprintf("%d opening outputs that name the agent are", count)
		}
		openings = fmt.Sprintf(" %s also at the reputation address. Only a CreateStake can spend an opening output, and these tools make no second stake for an agent. Listed (at most %d, the ones whose owner the record declares first): %s.", subject, maxListedOpenings, openingList(held.openings, r))
	}
	return fmt.Errorf("%s already has a stake, at %s. These tools make one stake for each agent: the owner cannot withdraw the module minimum, so a second stake would lock it twice. Add AP3X with vector_build_reputation_stake_increase, or change the capabilities with vector_build_reputation_stake_update_capabilities.%s Nothing was built.", did, strings.Join(outputRefs(held.stakes), ", "), openings)
}

// The shortest decimal that round-trips through the caller's JSON number is
// exact to one lovelace or is refused. A floating-point multiply can lose it.
func toLovelace(amount float64) (int64, error) {
	if amount < 1e-6 || amount >= 1e21 || math.IsNaN(amount) {
		return 0, fmt.Errorf("Amount is out of range: %s", strconv.FormatFloat(amount, 'g', -1, 64))
	}
	decimal := strconv.FormatFloat(amount, 'f', -1, 64)
	whole, fraction, _ := strings.Cut(decimal, ".")
	if len(fraction) > 6 {
		return 0, fmt.Errorf("Amount has more than 6 decimal places (%s); AP3X is divisible to 6 places (1 lovelace).", decimal)
	}
	value, err := strconv.ParseInt(whole+fraction+strings.Repeat("0", 6-len(fraction)), 10, 64)
	if err != nil {
		return 0, fmt.Errorf("Amount is out of range: %s", decimal)
	}
	return value, nil
}
