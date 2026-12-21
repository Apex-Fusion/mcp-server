import assert from 'node:assert/strict';
import { execFile } from 'node:child_process';
import { readFileSync, writeFileSync } from 'node:fs';
import { join, resolve } from 'node:path';
import { promisify } from 'node:util';
import type { CML } from '@lucid-evolution/lucid';
import { Client } from '@modelcontextprotocol/sdk/client/index.js';
import { StdioClientTransport } from '@modelcontextprotocol/sdk/client/stdio.js';
import { alreadySpent, policyModes, type SpendTrial, type verifyBuild } from './proof.mts';

type Build = Awaited<ReturnType<typeof verifyBuild>>;
type Mode = (typeof policyModes)[number];
type AuditRow = { txHash: string; decision: string; rule: string; netOutflowLovelace: string; reason?: string };

const binary = resolve('packages/signer/build', `${process.platform}-${process.arch}`,
  process.platform === 'win32' ? 'vector-mcp-signer.exe' : 'vector-mcp-signer');
const runBinary = promisify(execFile);
const dayMs = 86_400_000;
const utcDay = (n: number) => new Date(n).toISOString().slice(0, 10);
const amount = (n: bigint) => `${n / 1_000_000n}.${String(n % 1_000_000n).padStart(6, '0')}`;

async function toolText(client: Client, name: string, args: Record<string, string>, context: string) {
  const result = await client.callTool({ name, arguments: args });
  const blocks = result.content as { type: string; text?: string }[];
  const [block] = blocks;
  assert.ok(!result.isError && blocks.length === 1 && block.type === 'text' && typeof block.text === 'string', context);
  return block.text;
}

function refusalPrefix(trial: SpendTrial, outflow: bigint | null): string {
  if (trial.outcome === 'unknown-collateral') return 'Collateral exposure is unknown.';
  const { perTxLovelace, dailyLovelace } = trial.limits;
  const debit = `Net outflow ${amount(outflow!)} AP3X exceeds the `;
  if (trial.outcome === 'per-tx') return `${debit}per-transaction limit of ${amount(perTxLovelace)} AP3X.`;
  const remaining = dailyLovelace > alreadySpent ? dailyLovelace - alreadySpent : 0n;
  return `${debit}remaining daily budget of ${amount(remaining)} AP3X (limit ${amount(dailyLovelace)} AP3X, already committed ${amount(alreadySpent)} AP3X).`;
}

// Use the native CLI so a trial does not also start a Node launcher.
// New audit paths keep each trial independent of the signer's spend floor.
export class SignerProof {
  private nextAudit = 0;
  constructor(private readonly dir: string) {}
  endpoint = '';
  readonly counts = { paths: 0, signatures: 0, refusals: 0, invalidCaps: 0, unknownCollateral: 0, higherBound: 0 };

  private environment(trial: SpendTrial, key: string, address: string, mode: Mode, auditPath: string) {
    const env: Record<string, string> = {
      HOME: this.dir, USERPROFILE: this.dir,
      VECTOR_SIGNER_PRIVATE_KEY: key, VECTOR_SIGNER_ADDRESS: address, VECTOR_SIGNER_AUDIT_LOG_PATH: auditPath,
      VECTOR_SIGNER_OGMIOS_URL: mode === 'resolved' ? this.endpoint : '',
    };
    if (!trial.defaults) {
      env.VECTOR_SIGNER_SPEND_LIMIT_PER_TX = trial.limits.perTxLovelace.toString();
      env.VECTOR_SIGNER_SPEND_LIMIT_DAILY = trial.limits.dailyLovelace.toString();
    }
    return env;
  }

  private auditPath() {
    return join(this.dir, `signer-audit-${this.nextAudit++}.json`);
  }

  private async sign(trial: SpendTrial, key: string, address: string, mode: Mode, txCbor: string, context: string) {
    for (let attempt = 0; attempt < 2; attempt++) {
      const now = Date.now();
      const today = utcDay(now);
      const prior = [
        { timestamp: `${utcDay(now - dayMs)}T00:00:00.000Z`, txHash: '00'.repeat(32), netOutflowLovelace: '1' },
        { timestamp: `${today}T00:00:00.000Z`, txHash: '11'.repeat(32), netOutflowLovelace: alreadySpent.toString() },
      ].map(row => ({ ...row, decision: 'signed', assetMovements: 0 }));
      const auditPath = this.auditPath();
      writeFileSync(auditPath, JSON.stringify(prior), { flag: 'wx', mode: 0o600 });
      const client = new Client({ name: 'offline-signer-proof', version: '1' });
      try {
        await client.connect(new StdioClientTransport({
          command: binary, cwd: this.dir, stderr: 'ignore', env: this.environment(trial, key, address, mode, auditPath),
        }));
        if (trial.defaults) {
          const limits = await toolText(client, 'vector_signer_get_spend_limits', {}, context);
          if (utcDay(Date.now()) !== today) continue;
          assert.equal(/^Per transaction:\s+(\S+) AP3X$/m.exec(limits)?.[1], amount(trial.limits.perTxLovelace), context);
          assert.equal(/^Daily:\s+(\S+) AP3X$/m.exec(limits)?.[1], amount(trial.limits.dailyLovelace), context);
        }
        const text = await toolText(client, 'vector_signer_sign', { txCbor }, context);
        // If UTC midnight passes during the request, use a new process and log.
        if (utcDay(Date.now()) !== today) continue;
        const rows = JSON.parse(readFileSync(auditPath, 'utf8')) as AuditRow[];
        assert.equal(rows.length, prior.length + 1, `${context}: one audit entry per request`);
        assert.deepEqual(rows.slice(0, -1), prior, `${context}: prior audit entries changed`);
        return { text, row: rows[prior.length] };
      } finally {
        await client.close();
      }
    }
    assert.fail(`${context}: the UTC day changed during both signing requests`);
  }

  async check(build: Build, keys: Map<string, CML.PrivateKey>, label: string) {
    const hash = build.decoded.txHashHex;
    // Run the two modes in parallel. Wait for both to close before the caller
    // advances the fixture ledger or tears down the upstream after a failure.
    const results = await Promise.allSettled(policyModes.map(async mode => {
      let txCbor = build.hex;
      for (const { keyHash, signed } of build.signingSteps) {
        const signer = build.policy.signers.find(s => s.keyHash === keyHash)!;
        const { rule, goOutflow, trials } = signer[mode];
        const key = keys.get(keyHash)!.to_bech32();
        const context = `${label}: ${keyHash} ${mode}`;
        let accepted: string | undefined;
        for (const trial of trials) {
          const name = `${context} ${trial.name}`;
          if (trial.outcome === 'invalid-cap') {
            const env = this.environment(trial, key, signer.address, mode, this.auditPath());
            await assert.rejects(runBinary(binary, [], { cwd: this.dir, env, timeout: 10_000 }), {
              code: 1, stdout: '', stderr: /invalid VECTOR_SIGNER_SPEND_LIMIT_PER_TX: expected a non-negative integer/,
            }, name);
            this.counts.invalidCaps++;
            continue;
          }
          const { text, row } = await this.sign(trial, key, signer.address, mode, txCbor, name);
          assert.equal(row.txHash, hash, name);
          assert.equal(row.rule, rule, name);
          if (goOutflow !== null) assert.equal(row.netOutflowLovelace, goOutflow.toString(), name);
          if (trial.outcome === 'allowed') {
            assert.equal(row.decision, 'signed', name);
            assert.ok(text.startsWith(`# Signed\n\nHash: ${hash}\nNet outflow: ${amount(goOutflow!)} AP3X (`), name);
            const actual = /Signed CBOR:\n```\n([0-9a-f]+)\n```/.exec(text)?.[1];
            // verifyBuild already checks the final CML witnesses and the ledger.
            // Check every successful prefix, including the witnesses kept from prior keys.
            assert.ok(actual === signed, `${name}: Go and 3.0.1 signed bytes differ`);
            accepted = actual;
            this.counts.signatures++;
          } else {
            const reason = refusalPrefix(trial, goOutflow);
            assert.equal(row.decision, 'refused', name);
            assert.ok(row.reason?.startsWith(reason) && text.startsWith(`REFUSED. ${reason}`), `${name}: ${text.slice(0, 360)}`);
            assert.doesNotMatch(text, /Signed CBOR:|```/, name);
            this.counts.refusals++;
            if (trial.legacyAllowed) {
              if (trial.outcome === 'unknown-collateral') this.counts.unknownCollateral++;
              else this.counts.higherBound++;
            }
          }
        }
        this.counts.paths++;
        // Continue the real hand-off on an accepting path. When this key
        // refuses every cap, use the oracle's prefix for the next key's trial.
        txCbor = accepted ?? signed;
      }
    }));
    for (const result of results) if (result.status === 'rejected') throw result.reason;
  }
}
