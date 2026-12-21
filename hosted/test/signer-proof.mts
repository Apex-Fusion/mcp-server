import assert from 'node:assert/strict';
import { join } from 'node:path';
import { CML } from '@lucid-evolution/lucid';
import { Client } from '@modelcontextprotocol/sdk/client/index.js';
import { StdioClientTransport } from '@modelcontextprotocol/sdk/client/stdio.js';
import type { verifyBuild } from './proof.mts';

// The old signer is an independent CML reference, never a fallback. Pass each
// builder's original bytes through the real stdio CLI, including all co-signers.
export class SignerProof {
  private readonly clients = new Map<string, Client>();
  constructor(private readonly dir: string) {}
  endpoint = '';
  count = 0;

  async check(build: Awaited<ReturnType<typeof verifyBuild>>, keys: Map<string, CML.PrivateKey>) {
    const witnesses = CML.Transaction.from_cbor_hex(build.signed).witness_set().vkeywitnesses()!;
    for (const mode of ['resolved', 'unresolved'] as const) {
      let txCbor = build.hex;
      for (let i = 0; i < witnesses.len(); i++) {
        const hash = witnesses.get(i).vkey().hash().to_hex();
        const signer = build.policy.signers.find(s => s.keyHash === hash)!;
        const id = `${mode}-${signer.address}`;
        let client = this.clients.get(id);
        if (!client) {
          client = new Client({ name: 'offline-signer-proof', version: '1' });
          this.clients.set(id, client);
          // The proof checks the exact outflow independently, including values
          // above the normal caps. These disposable keys never reach a node.
          await client.connect(new StdioClientTransport({
            command: process.execPath, args: ['packages/signer/build/index.js'], stderr: 'ignore',
            env: {
              VECTOR_SIGNER_PRIVATE_KEY: keys.get(hash)!.to_bech32(), VECTOR_SIGNER_ADDRESS: signer.address,
              VECTOR_SIGNER_AUDIT_LOG_PATH: join(this.dir, `${id}.json`),
              VECTOR_SIGNER_OGMIOS_URL: mode === 'resolved' ? this.endpoint : '',
              VECTOR_SIGNER_SPEND_LIMIT_PER_TX: '45000000000000000', VECTOR_SIGNER_SPEND_LIMIT_DAILY: '45000000000000000000',
            },
          }));
        }
        const result = await client.callTool({ name: 'vector_signer_sign', arguments: { txCbor } });
        const text = (result.content as Array<{ text: string }>)[0].text;
        const n = signer[mode].outflow;
        const amount = `${n / 1000000n}.${String(n % 1000000n).padStart(6, '0')}`;
        assert.ok(text.startsWith(`# Signed\n\nHash: ${build.decoded.txHashHex}\nNet outflow: ${amount} AP3X (`), text.slice(0, 400));
        assert.ok(text.includes(mode === 'resolved' ? 'own inputs (resolved through Ogmios)' : '(fallback rule)'), text.slice(0, 400));
        const signed = /Signed CBOR:\n```\n([0-9a-f]+)\n```/.exec(text);
        assert.ok(signed);
        txCbor = signed[1];
        this.count++;
      }
      // verifyBuild already checked each CML signature, ledger fee and script
      // integrity. Byte equality proves those checks apply to this result too.
      assert.equal(txCbor, build.signed, `Go and CML signed bytes differ for ${build.decoded.txHashHex}`);
    }
  }

  async close() {
    await Promise.all([...this.clients.values()].map(c => c.close()));
  }
}
