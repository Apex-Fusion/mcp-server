#!/bin/sh
# Extract the unapplied scripts from the pinned blueprint: agents-marketplace
# contracts/identity-marketplace/plutus.json at commit 1643583.
set -eu
cd "$(dirname "$0")"

scripts=$(jq -eS '
  {
    advert: [],
    attestation: ["identity_hash"],
    config_holder: [],
    config_seal: ["seed", "config_holder"],
    delegation: ["identity_hash"],
    escrow: ["identity_hash"],
    identity: ["legacy_hash", "legacy_root", "config_policy", "config_holder"],
    vault: ["identity_hash", "delegation_hash", "escrow_hash"]
  } as $params
  | if .preamble.plutusVersion != "v3" then error("expected a Plutus V3 blueprint") else . end
  | [.validators[] | {
      key: (.title | split(".")[1]),
      value: {compiledCode, hash, params: [.parameters[]?.title]}
    }]
  | group_by(.key)
  | map(unique | if length != 1 then error("validator purposes disagree: \(.[0].key)") else .[0] end)
  | from_entries
  | if keys != ($params | keys) then error("unexpected set of identity validators") else . end
  | with_entries(
      if .value.params != $params[.key] then error("unexpected parameters for \(.key)")
      else .value = .value.compiledCode end
    )
' identity-marketplace.plutus.json)
printf '%s\n' "$scripts" > identity-scripts.json
