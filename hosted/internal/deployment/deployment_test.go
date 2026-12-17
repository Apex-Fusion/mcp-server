package deployment

import (
	"strings"
	"testing"
)

func TestLoadMatchesPinnedDeployment(t *testing.T) {
	cases := []struct {
		name, root, seed            string
		hashes                      [8]string
		escrowAddress, vaultAddress string
	}{
		{
			name: "aiken-cli",
			root: "\ufeff  " + strings.Repeat("A1", 32) + "\n",
			seed: strings.Repeat("5D", 32) + "#2",
			// aiken v1.1.21 blueprint apply and hash, as pinned by identity-scripts.test.ts.
			hashes: [8]string{
				"288fea77a0f674c6080aadd8ed3ca42cd5a920bf1f00c0d3e63306e4",
				"a22bb45073479e4187abc4a317d12186ab161eb5934b5d51a19608e8",
				"94ded084a666c1d11a46a6e43486678a0c9634f24295b21d9d69543a",
				"450d730378e7cb5df673e4499d432d4f4e2c244e9a406a8d496ea896",
				"21076c62d5fd941f1f09b04f20ddfa23d6fd43664420583d19d23113",
				"c3117c002e7741229fed3180c71c6deecf094722b605f65ddd0f5901",
				"c450e870a3030f029780df1c18429690803140cd5483b7108e0a163a",
				"f36e366e06d4480651aa0e1064578f0bfe275af96dfcaaabe5efe26c",
			},
		},
		{
			name: "published-mainnet",
			root: "e4b6b17ce4a8f83aa17d3181ea140d2bd76c0cfa8a7c44ad69543800b4a0df01",
			seed: "6c9856c70b1101f1a4e9ceb373188608013416eff48c51f5bb62706a65d41a2a#0",
			// The published values in ledger-read-world.ts and ledger-read-mainnet.json.
			hashes: [8]string{
				2: "d958b823faaa76977d0a07bd9622e87d8e2c85f6692f7f8e8db77762",
				3: "f07c644e042ead094cc501f443e03a8955dc1f4d0dcd5b387863e042",
				4: "bdc16990b844a8860f28c51bb0e6a469c84bebcd57db699ce204785a",
				5: "bdd86d9ac1e6f2ef6bcf81c14522f86ada1b438ca7ae0c90c8459deb",
				6: "bd45078144effb5011f161d8bb433f2ee360da458644fca9b818097a",
			},
			escrowAddress: "addr1wx7asmv6c8n09mmte7quz3fzlp4d5x6r3jn6urysepzem6cdcfuk3",
			vaultAddress:  "addr1wx752pupgnhlk5q379sa3w6r8uhwxcx6gkryfl9fhqvqj7szd46s8",
		},
	}
	const allowlist = "HTTPS:id.example/allowlist.json"
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d, err := Load(func(name string) string {
				switch name {
				case rootEnv:
					return tc.root
				case seedEnv:
					return tc.seed
				case policyEnv:
					return strings.ToUpper(tc.hashes[2])
				case allowlistEnv:
					return allowlist
				case "VECTOR_IDENTITY_ESCROW_REF_UTXO":
					return " " + strings.Repeat("AB", 32) + "#17 "
				}
				return ""
			})
			if err != nil {
				t.Fatal(err)
			}
			if d == nil {
				t.Fatal("missing deployment")
			}
			hashes := [...]string{d.ConfigHolderHash, d.ConfigSealHash, d.IdentityHash, d.AttestationHash, d.DelegationHash, d.EscrowHash, d.VaultHash, d.AdvertHash}
			names := [...]string{"config_holder", "config_seal", "identity", "attestation", "delegation", "escrow", "vault", "advert"}
			for i, want := range tc.hashes {
				if want != "" && hashes[i] != want {
					t.Errorf("%s hash = %s, want %s", names[i], hashes[i], want)
				}
			}
			if tc.escrowAddress != "" && d.EscrowAddress != tc.escrowAddress {
				t.Errorf("escrow address = %s, want %s", d.EscrowAddress, tc.escrowAddress)
			}
			if tc.vaultAddress != "" && d.VaultAddress != tc.vaultAddress {
				t.Errorf("vault address = %s, want %s", d.VaultAddress, tc.vaultAddress)
			}
			if want := strings.Repeat("ab", 32) + "#17"; d.EscrowRef != want {
				t.Errorf("escrow reference = %s, want %s", d.EscrowRef, want)
			}
			if d.AllowlistURL != allowlist {
				t.Errorf("allowlist URL = %s, want %s", d.AllowlistURL, allowlist)
			}
		})
	}
}

func TestLoadRejectsInvalidConfiguration(t *testing.T) {
	if d, err := Load(func(string) string { return " \t" }); d != nil || err != nil {
		t.Fatalf("blank configuration: got %v, %v; want nil, nil", d, err)
	}
	cases := []struct {
		name, key, value, want string
	}{
		{"missing seed", seedEnv, "", seedEnv + " is not"},
		{"non-hex root", rootEnv, strings.Repeat("zz", 32), rootEnv + " must be 64 hex"},
		{"leading zero seed index", seedEnv, strings.Repeat("ab", 32) + "#01", seedEnv + " must be <64 hex"},
		{"oversized reference index", "VECTOR_IDENTITY_VAULT_REF_UTXO", strings.Repeat("ab", 32) + "#1000000", "VECTOR_IDENTITY_VAULT_REF_UTXO must be"},
		{"non-HTTPS allowlist", allowlistEnv, "http://id.example/list.json", allowlistEnv + " must be an https URL"},
		{"allowlist port out of range", allowlistEnv, "https://id.example:65536/", allowlistEnv + " must be an https URL"},
		{"malformed policy", policyEnv, "ff", policyEnv + " must be 56 hex"},
		{"wrong policy", policyEnv, strings.Repeat("ff", 28), "give the identity policy 94ded084a666"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d, err := Load(func(name string) string {
				if name == tc.key {
					return tc.value
				}
				switch name {
				case rootEnv:
					return strings.Repeat("a1", 32)
				case seedEnv:
					return strings.Repeat("5d", 32) + "#2"
				}
				return ""
			})
			if d != nil || err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("Load = (%v, %v), want error containing %q", d, err, tc.want)
			}
		})
	}
}
