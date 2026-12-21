# Vector MCP Signer

Local signing companion for the Vector MCP server. **Holds your key; has no network access unless
you turn on one read-only input lookup (`VECTOR_SIGNER_OGMIOS_URL`).**

The hosted builder is keyless: it constructs unsigned transactions but cannot sign. This
package signs them locally, so your key never reaches a shared server or your model
provider.

## Install with npx

Use Node.js 22 or later. You do not need Go, a compiler, or a separate download.
The npm package includes native executables for Linux, macOS, and Windows on x64
and ARM64, Linux on ARMv7, and Windows on x86. The launcher uses the executable
for your copy of Node.js.

**Already have a key?** Skip `keygen`. Follow [Upgrade from 3.0.x](#upgrade-from-30x)
before installing an update.

**1. Generate your key.** Run this once, in your own terminal:

```bash
npx -y @apexfusion/vector-mcp-signer keygen
```

> **Never run `keygen` through an AI assistant's shell tool.** Its output goes back into the
> conversation, so the only copy of your key would reach your model provider.

It makes a fresh Ed25519 key that controls one address and nothing else, and prints it with
that address (a mainnet enterprise address: payment key only, no stake key):

```text
# Paste these two lines into the signer's env in your MCP client config. Keep the key private.
VECTOR_SIGNER_PRIVATE_KEY=ed25519_sk1…
VECTOR_SIGNER_ADDRESS=addr1v…

# Send this address (only this) to whoever funds your key: addr1v…
```

**The key line is the only copy.** `keygen` prints it once, to your terminal, and stores
nothing: no file, no log, no mnemonic that could rebuild it. Lose it and whatever sits at that
address is gone, so save it in your password manager before you close the terminal. The address
is public. The key is not: it goes in step 2 and nowhere else (not a chat, a ticket or a prompt).

**2. Register the signer in your MCP client** (Claude Desktop's `claude_desktop_config.json`,
for example). Paste the two values from step 1 into `env`, and set a path for the audit log:

```json
{
  "mcpServers": {
    "vector-signer": {
      "command": "npx",
      "args": ["-y", "@apexfusion/vector-mcp-signer"],
      "env": {
        "VECTOR_SIGNER_PRIVATE_KEY": "ed25519_sk1…",
        "VECTOR_SIGNER_ADDRESS": "addr1v…",
        "VECTOR_SIGNER_AUDIT_LOG_PATH": "C:/Users/you/vector-signer-audit-log.json"
      }
    }
  }
}
```

Replace the audit log path with a file in a folder that already exists. Use forward slashes
even on Windows (backslashes would need doubling in JSON); on Linux or macOS use an absolute
path in your home folder instead. Keep the file outside the npm installation
and cache. With an explicit path the signer can create a new file on first
use. If you use the default path instead, run `npx -y @apexfusion/vector-mcp-signer init-audit`
once for a **new wallet only**. The command does not need a key.

Restart the client, then ask your agent to call `vector_signer_get_address` (it should return
the address `keygen` printed) and `vector_signer_get_spend_limits` (its `Audit log:` line shows
the path in use).

**3. Fund the address.** Send the address, and only the address, to whoever funds your key.

`keygen` is the quickest way to a dedicated key with a small blast radius. If you would rather
use a mnemonic you already hold, see [Configuration](#configuration).

## Upgrade from 3.0.x

1. Ask the old signer for `vector_signer_get_address` and
   `vector_signer_get_spend_limits`. Note the address, `Audit log:` path and
   `Committed today:` amount. Stop all signers that use this wallet.
2. **Before updating npm or running the new `npx` command**, save a private
   copy of the log outside the npm cache and `node_modules`. npm can remove
   files from the old default location during installation.
3. If `VECTOR_SIGNER_AUDIT_LOG_PATH` already names a stable file, keep that
   file and setting. Otherwise, leave the setting unset and run the command
   below to copy the saved log into your home directory. The command validates
   the JSON, does not need a key, and never overwrites an existing log.

   ```bash
   npx -y @apexfusion/vector-mcp-signer migrate-audit /absolute/path/to/saved-log.json
   ```

4. Use the same key and log in every client. Check the address, log path and
   committed amount again before signing. Do not run both versions at once.
   If a log is lost, restore the complete history. Do not initialize an empty
   log to replace it. If multiple logs contain spend for the same wallet,
   reconcile today's entries before switching.

## Local signing and network access

The Go signer reads and writes MCP messages over stdio. It opens no listening
port. It does not submit transactions. The four read-only tools have no signing
key. Only `vector_signer_sign` can produce a signature.

With `VECTOR_SIGNER_OGMIOS_URL` set, a preview or signing decision can send
one `queryLedgerState/utxo` request. It contains output references, not the
key or the transaction. Without this setting the signer works offline.
`npx` itself can still use the npm registry to install or update the package.
Use a pinned, trusted version or a verified local binary for an offline setup.

Both launch methods use the same log. The signer holds a lock while it
checks the budget, signs and records a decision. Keep the log, `.lock`
and `.watermark` files together on a local filesystem. Include the spend
marker with backups and migrations if present. A missing or stale log can
stop signing. Do not delete the side files during recovery.

## Configuration

Pick one key source:

| Variable | Notes |
|---|---|
| `VECTOR_SIGNER_MNEMONIC_FILE` | Path to a file containing your mnemonic. Use `chmod 600`. Recommended. |
| `VECTOR_SIGNER_MNEMONIC` | The mnemonic inline. Convenient, but ends up in your shell history and process environment. |
| `VECTOR_SIGNER_PRIVATE_KEY` + `VECTOR_SIGNER_ADDRESS` | `ed25519_sk` or `ed25519e_sk` and its mainnet `addr1` address. The signer checks the payment key against the address before startup. |

If more than one is set, the signer checks them in this order: `VECTOR_SIGNER_PRIVATE_KEY` +
`VECTOR_SIGNER_ADDRESS`, then `VECTOR_SIGNER_MNEMONIC`, then `VECTOR_SIGNER_MNEMONIC_FILE`.
Unset the ones you are not using: a leftover `VECTOR_SIGNER_MNEMONIC` in your shell profile
silently wins over a `VECTOR_SIGNER_MNEMONIC_FILE` you just configured.

Optional:

| Variable | Default | Notes |
|---|---|---|
| `VECTOR_SIGNER_ACCOUNT_INDEX` | `0` | HD account index, for mnemonic sources |
| `VECTOR_SIGNER_SPEND_LIMIT_PER_TX` | `100000000` (100 AP3X) | Refuses any transaction whose net outflow exceeds this |
| `VECTOR_SIGNER_SPEND_LIMIT_DAILY` | `500000000` (500 AP3X) | Refuses once today's signed total would exceed this |
| `VECTOR_SIGNER_AUDIT_LOG_PATH` | *(see note below)* | Local record of every decision |
| `VECTOR_SIGNER_OGMIOS_URL` | *(unset)* | HTTP(S) URL of a trusted Ogmios endpoint. Use the final URL, without credentials or redirects. |
| `VECTOR_SIGNER_ALLOW_FALLBACK` | `false` | Allow the bounded offline rule if a configured lookup fails or an input is missing. |
| `VECTOR_SIGNER_USE_ENV_PROXY` | `false` | Allow `HTTP_PROXY`, `HTTPS_PROXY` and `NO_PROXY` for this lookup. Trust the proxy before enabling this option. |
| `NODE_EXTRA_CA_CERTS` | *(unset)* | Add a PEM file of trusted CA certificates for Ogmios. Certificate and hostname checks stay on. |

Use `true` or `false` (or `1` or `0`) for the two switches. Set limits in
whole lovelace. Unprefixed numbers are decimal even with leading zeros.
`0x`, `0o` and `0b` select hexadecimal, octal and binary.

**`VECTOR_SIGNER_AUDIT_LOG_PATH`:** use an absolute path in an existing private
directory. The default is `vector-signer-audit-log.json` in your home
directory for both `npx` and the native executable. With no explicit path,
the signer requires a migrated or initialized log before signing. It cannot
recover old spend from a deleted npm cache. The log must be a regular file
of at most 32 MiB. Back it up before archiving old entries. Keep every entry
for the current UTC day.

## Tools

| Tool | Purpose |
|---|---|
| `vector_signer_get_address` | Your address. Pass it to the builder as `changeAddress`. |
| `vector_signer_get_public_key` | Your Ed25519 public key and its key hash (blake2b-224). Not secret; use them where an identity record must name your key. |
| `vector_signer_decode_transaction` | Show what a transaction would move, **without signing**. Also shows the witnesses it already carries. |
| `vector_signer_sign` | Policy-check and sign. Accepts an unsigned transaction or one that other keys signed first: their witnesses stay byte for byte and in their order, and your key gets exactly one witness. Returns signed CBOR. |
| `vector_signer_get_spend_limits` | Limits, today's committed total, the outflow rule in use, recent decisions. |

No tool accepts key material as a parameter; that is asserted by the smoke test.

## What "net outflow" means

Spend limits apply to **net outflow**. The signer counts it with one of two rules, and every
result says which rule counted it, and for the fallback why.

**Own-inputs rule** (needs `VECTOR_SIGNER_OGMIOS_URL`, and every spent input and collateral input
found unspent). An input is *own* when the payment credential of the output it spends is your key
hash. Then:

```text
net outflow = max( 0,
                   own spent inputs + own withdrawals + own explicit refunds - outputs to your address,
                   own collateral inputs - the collateral return when it goes to your address,
                   the whole fee, when your key funds any spent or collateral input )
```

The second and third terms are the two outcomes one signature covers: `is_valid` is outside the
signed body, so a node can take the collateral instead of the inputs when a script fails. The
fee share is conservative: when your key funds any input, the whole fee counts, even if another
party pays it. In a multi-party transaction, the value the other parties fund does not count.
Value at a script address that your signature unlocks is not an own input: the script's rules
decide where it goes.

**Offline rule:** count each output that does not return to your address,
the fee, treasury donations and explicit certificate and proposal deposits.
Compare this sum with the possible collateral loss. Use the larger amount.
When the total collateral is declared, the offline rule also counts a
collateral return to another address as a possible loss. Without a bound on
collateral or a required deposit, the signer refuses. Use input resolution
to establish the debit instead.

The offline rule applies when no endpoint is configured. It also bounds
the debit when a certificate refunds your key and the refund amount is
uncertain. A failed or incomplete lookup stops signing by default. Set
`VECTOR_SIGNER_ALLOW_FALLBACK=true` only to permit the same bounded offline
calculation. It never permits an unbounded loss.

Under both rules an output counts as returned only when it goes to your configured address
exactly. An output to your own wallet at a *different* derivation index counts as outflow. That
over-counts, which refuses too much rather than too little.

**Trust.** The own-inputs rule trusts the Ogmios endpoint. An endpoint that lies about who holds an
input can make the signer count less than the signature gives away. Point
`VECTOR_SIGNER_OGMIOS_URL` only at an endpoint you trust, best your own node.

## Known limitations

- **Native assets are recorded and reported, but not limited.** Spend limits apply to
  lovelace. A transaction moving ~2 AP3X plus a valuable NFT passes the lovelace check.
  Asset movements appear in `decode_transaction` output and the audit log so they are
  visible, but they are not yet a policy input.
- **The audit log records intent to spend, at signing time.** The signer never submits and cannot
  observe whether a submit succeeded, so a failed submit still counts against the daily
  budget. Conservative by design.
- **An audit record is mandatory.** If the log cannot be written, the signer
  withholds the signature and reports the failure. Check the directory, free
  space, and permissions. A withheld signature can still count in this process.
- **Keys are not encrypted at rest by the signer.** Protect the environment,
  client configuration and mnemonic files. This is not a hardware wallet.
- **Prompt injection is a residual risk.** Policy refuses out-of-limit
  transactions, but an injected agent can still cause any transaction *within* policy.
  Recipient allowlisting is the next lever.

## Running it

To run without Node.js, use the executable for your system. Replace `command`
with its absolute path, remove `args`, and keep the same `env`. For example,
to build it from source with Go 1.26.10 or later, run from the repo root:

```bash
mkdir -p build
go -C packages/signer build -mod=readonly -trimpath -o ../../build/vector-mcp-signer .
./build/vector-mcp-signer
```

For the existing Node entry point, run:

```bash
npm run build -w @apexfusion/vector-mcp-signer
node packages/signer/build/index.js
```

Or registered directly in an MCP client (Claude Desktop's `claude_desktop_config.json`, for
example):

```json
{
  "mcpServers": {
    "vector-signer": {
      "command": "node",
      "args": ["/path/to/mcp-server/packages/signer/build/index.js"],
      "env": {
        "VECTOR_SIGNER_MNEMONIC_FILE": "/path/to/mnemonic.txt"
      }
    }
  }
}
```

In both examples, set the key source and audit path first. Register the signer
alongside the builder. The same signer works with either hosted builder or a
self-hosted one.

## Testing

Use the repo root with Node 22, Go 1.26.10 or later and `npm ci`.

```bash
go -C packages/signer test -mod=readonly ./...
npm run test:smoke:signer
mkdir -p build
npm pack -w @apexfusion/vector-mcp-signer --pack-destination "$PWD/build"
node packages/signer/test/packed.mjs build/apexfusion-vector-mcp-signer-3.1.0.tgz
go -C packages/signer test -mod=readonly -count=1 -tags signer_archive -run '^TestOfflineBinary$' .
```

Pack releases on a Linux host. The pack step builds all eight targets and
includes their third-party notices. The archive check runs the same `npx`
commands from a clean cache against a loopback registry. The last command
exercises the native Linux build with socket creation prohibited. The
TypeScript signer under `test/reference` is not part of the release.

```bash
export VECTOR_SIGNER_MNEMONIC_FILE=/absolute/path/to/testnet-mnemonic.txt
export VECTOR_SIGNER_AUDIT_LOG_PATH=/absolute/path/to/testnet-audit.json
export NODE_OPTIONS=--max-old-space-size=12288
npm run test:integration:signer
```

Use only a **dedicated, funded Vector testnet** wallet for this optional test.
The test builds against live chain data. It signs through the local MCP client
and uses the configured spend budget and audit log. It never submits. CI does
not run this test.
