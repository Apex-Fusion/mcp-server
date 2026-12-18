package wallet

import (
	"encoding/hex"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/blinklabs-io/gouroboros/ledger/common"

	"github.com/Apex-Fusion/mcp-server/hosted/internal/deployment"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/plutus"
)

func TestWalletLegacyDeregistration(t *testing.T) {
	// The audited address, datum, owner wallet and largest-extra-input case
	// come from registry-build.test.ts. Only the deposit is changed to test
	// that the response uses the spent coin amount, not the protocol floor.
	const registry = "addr1wxlp5z3fztdpsp6ha57dvx6khw82kqvgcxwu8s8rjykjcqghprf42"
	key := walletKeyOfFixture(t)
	nft := strings.Repeat("ab", 32)
	policy := deployment.LegacyRegistryPolicyID
	did := "did:vector:agent:" + policy + ":" + nft
	textData := func(s string) plutus.Data { return plutus.Bytes(hex.EncodeToString([]byte(s))) }
	makeDatum := func(owner string) string {
		raw, err := plutus.Encode(plutus.Constr(0, plutus.Constr(0, plutus.Bytes(owner)),
			textData("FixtureAgent"), textData("offline fixture agent"), plutus.List(textData("testing")),
			textData("custom"), textData(""), plutus.Int(1_750_000_000_000)))
		if err != nil {
			t.Fatal(err)
		}
		return hex.EncodeToString(raw)
	}
	small, large, record := strings.Repeat("a1", 32), strings.Repeat("a2", 32), strings.Repeat("cd", 32)
	rows := []walletFixtureOutput{
		{address: fixtureWallet, hash: small, coin: 3_000_000},
		{address: fixtureWallet, hash: large, coin: 900_000_000},
		{address: registry, hash: record, coin: 25_000_000, policy: policy, name: nft, quantity: "1", datum: makeDatum(key.String())},
	}
	args := fmt.Sprintf(`{"changeAddress":%q,"agent_id":%q}`, fixtureWallet, did)
	fixture := walletFixtureTransport{outputs: rows, hint: fmt.Sprintf(`[{"tx_hash":%q,"tx_index":0}]`, record)}
	text := callWalletTool(t, fixture, "deregister_agent", args)
	tx, wire := walletTransactionOf(t, text)
	want := fmt.Sprintf("# Unsigned Deregistration Built (Not Submitted)\n\n**Agent DID:** %s\n**Name:** FixtureAgent\n**Deposit returned on confirmation:** 25.000000 AP3X\n**Estimated Fee:** %.6f AP3X\n\n**Unsigned TX CBOR:**\n```\n%s\n```\n\nThe identity NFT is burned by this transaction; the deposit returns to the changeAddress as change. Sign it locally with vector_signer_sign { txCbor }, broadcast with vector_submit_transaction { signedTxCbor }, then confirm with vector_await_transaction { txHash }.",
		did, float64(tx.Fee().Int64())/1_000_000, wire)
	if text != want {
		t.Fatalf("deregistration Markdown does not match the TS tool: %s", text)
	}
	scripts := tx.WitnessSet.WsPlutusV3Scripts.Items()
	if len(scripts) != 1 || scripts[0].Hash().String() != policy || !slices.Equal(tx.RequiredSigners(), []common.Blake2b224{key}) || len(tx.Collateral()) == 0 {
		t.Fatal("wrong policy, required signer or collateral")
	}
	var inputs []string
	for _, in := range tx.Inputs() {
		inputs = append(inputs, in.Id().String())
	}
	if len(inputs) != 2 || !slices.Contains(inputs, record) || !slices.Contains(inputs, large) {
		t.Fatalf("must collect the record and largest pure extra input, got %v", inputs)
	}
	asset, _ := hex.DecodeString(nft)
	mint := tx.AssetMint()
	if mint == nil || len(mint.Policies()) != 1 {
		t.Fatal("the transaction must burn the legacy NFT")
	}
	if qty := mint.Asset(scripts[0].Hash(), asset); qty == nil || !qty.IsInt64() || qty.Int64() != -1 {
		t.Fatal("the transaction must burn the legacy NFT")
	}
	if redeemers := tx.WitnessSet.WsRedeemers; redeemers.Len() != 2 {
		t.Fatal("both the actual legacy spend and burn policies must execute")
	}
	outputs := tx.Outputs()
	if len(outputs) != 1 {
		t.Fatal("expected one owner change output")
	}
	for _, output := range outputs {
		if output.Address().String() != fixtureWallet || output.Assets() != nil || output.Amount().Uint64()+tx.Fee().Uint64() != 925_000_000 {
			t.Fatal("deregistration must return the deposit to its owner as change")
		}
	}

	rows[2].datum = makeDatum(strings.Repeat("00", 28))
	text = callWalletTool(t, fixture, "deregister_agent", args)
	if !strings.HasPrefix(text, "Failed to build agent deregistration: Ownership check failed:") || strings.Contains(text, "**Unsigned TX CBOR:**") {
		t.Fatalf("the non-owner could build a deregistration: %s", text)
	}
}
