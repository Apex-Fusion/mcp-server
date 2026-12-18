package identity

import (
	"encoding/hex"
	"fmt"
	"slices"
	"strings"
	"testing"
)

func TestEffectiveIdentityAncestry(t *testing.T) {
	child := goldenRecord(t, fullGolden)
	root := child
	root.Lineage, root.Status, root.SubagentEpoch = Lineage{Type: "Root"}, Status{Type: "Active"}, child.Lineage.ParentEpoch
	lo := child.Status.Holds[1].Until
	hi := lo + 60_000
	parentID := child.Lineage.Parent
	suspended := root
	suspended.Status = Status{Type: "Suspended", Holds: []Hold{{By: child.Status.Holds[0].By, Until: lo + 1}}}
	uncovered := root
	uncovered.Parties = []Party{{Role: "Accountable", NotBefore: lo, NotAfter: new(hi - 1)}}
	bumped := root
	bumped.SubagentEpoch++

	for _, tc := range []struct {
		name   string
		parent Record
		lo     int64
		want   string
	}{
		{"hold expires at start of the window", root, lo, "Active"},
		{"hold lasts into the window", root, lo - 1, "Suspended"},
		{"ancestor has a hold", suspended, lo, "Suspended"},
		{"ancestor lacks full-window coverage", uncovered, lo, "Suspended"},
		{"epoch invalidates descendant", bumped, lo, "Revoked"},
		{"ancestor is revoked", goldenRecord(t, revokedGolden), lo, "Revoked"},
		{"ancestor is retired despite a child hold", goldenRecord(t, retiredGolden), lo - 1, "Retired"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := Effective(child, map[string]Record{parentID: tc.parent}, tc.lo, hi)
			if err != nil || got != tc.want {
				t.Fatalf("Effective = %q, %v; want %s", got, err, tc.want)
			}
		})
	}
	if _, err := Effective(child, nil, lo, hi); err == nil || !strings.Contains(err.Error(), parentID+" is missing") {
		t.Fatalf("missing ancestor was not refused: %v", err)
	}
	terminal := Tombstone(child, Status{Type: "Retired", At: lo})
	if got, err := Effective(terminal, nil, lo, hi); err != nil || got != "Retired" {
		t.Fatalf("tombstone depends on missing ancestor: %s, %v", got, err)
	}
	ancestors := make(map[string]Record)
	last := root
	for depth := 1; depth <= MaxDepth+1; depth++ {
		id := fmt.Sprintf("%064x", depth)
		ancestors[id] = last
		last.Lineage = Lineage{Type: "Subagent", Parent: id, ParentEpoch: last.SubagentEpoch}
		status, err := Effective(last, ancestors, lo, hi)
		if depth <= MaxDepth && (err != nil || status != "Active") || depth > MaxDepth && (err == nil || !strings.Contains(err.Error(), "deeper than 4")) {
			t.Fatalf("Effective at depth %d = %q, %v", depth, status, err)
		}
	}
}

func TestIdentityTombstoneMatchesAikenOutput(t *testing.T) {
	live := goldenRecord(t, fullGolden)
	revoked := goldenRecord(t, revokedGolden)
	live.Lineage, live.Name, live.SubagentEpoch = revoked.Lineage, revoked.Name, revoked.SubagentEpoch
	out := Tombstone(live, revoked.Status)
	if problems := Problems(out, ""); len(problems) != 0 {
		t.Fatalf("invalid tombstone: %v", problems)
	}
	encoded, err := Encode(out)
	if err != nil || hex.EncodeToString(encoded) != revokedGolden {
		t.Fatalf("tombstone = %x, %v; want %s", encoded, err, revokedGolden)
	}
	if len(live.Keys) != 2 || len(live.Parties) != 3 || live.PendingRecovery == nil || live.Status.Type != "Suspended" {
		t.Fatal("the tombstone changed the source record")
	}
}

func TestIdentityKeysPartiesAndHolds(t *testing.T) {
	r := goldenRecord(t, fullGolden)
	m1 := r.Parties[2].Signer
	if got := Problems(r, m1.Hash); len(got) != 0 {
		t.Fatalf("public record rejected: %v", got)
	}
	if got := Problems(r, ""); len(got) != 1 || !strings.Contains(got[0], "with the hash of the configuration record") {
		t.Fatalf("unsealed Module-1 party accepted: %v", got)
	}
	const edHash = "313318dd5b51b0376278ee8f2ad38cdf9466d483e60c312428964faf"
	const p256Hash = "be23e19fa783ca46c7d0f403b1fd80529f8aee84ff97ef192bb549d7"
	if !ActiveKey(r, edHash, PurposeTransaction) || !ActiveKey(r, p256Hash, PurposeAssertion) {
		t.Fatal("the listed public keys do not match their expected hashes and purposes")
	}
	r.Keys[1].Purposes |= PurposeTransaction
	if ActiveKey(r, p256Hash, PurposeTransaction) {
		t.Fatal("a P-256 key is not a transaction signer")
	}

	lo, hi := int64(fixtureCreated), int64(fixtureCreated+60_000)
	guardian := Party{Role: "Guardian", Rights: RightRecover, NotBefore: lo, NotAfter: new(hi)}
	r.Parties = append(r.Parties, guardian)
	if !EligibleGuardian(guardian, lo, hi) || !GuardianBound(r, hi) || GuardianBound(r, hi+1) {
		t.Fatal("the guardian's not_after boundary is wrong")
	}
	guardian.NotBefore = lo + 1
	if EligibleGuardian(guardian, lo, hi) {
		t.Fatal("a future guardian cannot sign for the whole window")
	}

	key := r.Parties[0].Signer
	removed := Signer{Type: "KeyHash", Hash: strings.Repeat("aa", 28)}
	controller := Signer{Type: "ControllerSet"}
	input := []Hold{{By: key, Until: lo}, {By: removed, Until: hi}, {By: m1, Until: hi}, {By: controller, Until: hi}, {By: key, Until: hi}}
	want := []Hold{input[2], input[4]}
	if got := KeptHolds(input, r.Parties[:2], lo, controller); !slices.Equal(got, want) {
		t.Fatalf("kept holds = %+v, want %+v", got, want)
	}
}

func TestAdoptionAllowlistGolden(t *testing.T) {
	// The five identifiers are the public identity-world.ts test allowlist.
	ids := []string{strings.Repeat("44", 32), strings.Repeat("11", 32), strings.Repeat("55", 32), strings.Repeat("33", 32), strings.Repeat("22", 32)}
	const root = "1897d84a2d199a303f0f822cd3789415cf55aec2e842de5a354ef5ee7112b25f"
	if got := AllowlistRoot(ids); got != root {
		t.Fatalf("allowlist root = %q; want %s", got, root)
	}
	want := []string{"c928d9e81f437facd6dc91c65366400c1628dc239c7407b3352c768d53e59b5c"}
	proof, err := AllowlistProof(ids, ids[4])
	if err != nil || !slices.Equal(proof, want) || !VerifyAllowlistProof(root, ids[4], proof) {
		t.Fatalf("allowlist proof for the promoted leaf = %v, %v; want %v", proof, err, want)
	}
	if VerifyAllowlistProof(root, ids[0], proof) || VerifyAllowlistProof(strings.ToUpper(root), ids[4], proof) {
		t.Fatal("an unrelated leaf or non-canonical root verified")
	}
	if AllowlistRoot(append(ids, ids[0])) != "" {
		t.Fatal("a duplicate identifier produced a root")
	}
	if _, err := AllowlistProof(ids, strings.Repeat("aa", 32)); err == nil || !strings.Contains(err.Error(), "not on the adoption allowlist") {
		t.Fatalf("a missing identifier was not refused: %v", err)
	}
}
