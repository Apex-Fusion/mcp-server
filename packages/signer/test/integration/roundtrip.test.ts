// Opt-in. Requires a funded Vector testnet wallet at the path in
// VECTOR_SIGNER_MNEMONIC_FILE. Builds a real unsigned transaction keylessly,
// has the signer decode and sign it, and verifies the witness. Never submits.
//
// Excluded from CI (no test:integration:signer step there) because it needs a
// funded wallet. Run explicitly: see README "Testing" section.
// Only the test builder contacts testnet. Exercise the actual signer over stdio.
import { describe, test, before, after } from 'node:test';
import assert from 'node:assert/strict';
import { Client } from '@modelcontextprotocol/sdk/client/index.js';
import { StdioClientTransport } from '@modelcontextprotocol/sdk/client/stdio.js';
import { Lucid } from '@lucid-evolution/lucid';
import { OgmiosProvider } from '@apexfusion/vector-mcp-shared/provider';
import * as CML from '@anastasia-labs/cardano-multiplatform-lib-nodejs';
import { decodeTransaction } from '../reference/decode.ts';

const FOREIGN = 'addr1wx434t2jc3m5uhdf7tq05xjdqu3q5z7a2lhrmn5mapsd43srh7ll8';

let unsignedCbor: string;
const client = new Client({ name: 'testnet-roundtrip', version: '1' });

async function call(tool: string, args: Record<string, string> = {}) {
  const result = await client.callTool({ name: 'vector_signer_' + tool, arguments: args });
  assert.ok(!result.isError);
  return (result.content as Array<{text: string}>)[0].text;
}

after(() => client.close());

before(async () => {
  const path = process.env.VECTOR_SIGNER_MNEMONIC_FILE;
  assert.ok(path, 'set VECTOR_SIGNER_MNEMONIC_FILE to a funded testnet wallet');
  const env: Record<string, string> = { VECTOR_SIGNER_MNEMONIC_FILE: path };
  for (const name of ['VECTOR_SIGNER_ACCOUNT_INDEX', 'VECTOR_SIGNER_SPEND_LIMIT_PER_TX', 'VECTOR_SIGNER_SPEND_LIMIT_DAILY', 'VECTOR_SIGNER_AUDIT_LOG_PATH']) {
    if (process.env[name] !== undefined) env[name] = process.env[name]!;
  }
  await client.connect(new StdioClientTransport({ command: process.execPath, args: ['packages/signer/build/index.js'], env }));
  const address = /^Signer address: (addr1[0-9a-z]+)$/m.exec(await call('get_address'))?.[1];
  assert.ok(address);

  const lucid = await Lucid(
    new OgmiosProvider({
      ogmiosUrl: 'https://ogmios.vector.testnet.apexfusion.org',
      submitUrl: 'https://submit.vector.testnet.apexfusion.org/api/submit/tx',
      koiosUrl: 'https://v2.koios.vector.testnet.apexfusion.org/',
    }),
    'Mainnet'
  );
  const utxos = await lucid.utxosAt(address);
  assert.ok(utxos.length > 0, `wallet ${address} has no UTxOs - fund it`);

  // Build with NO key, exactly as the hosted builder will.
  lucid.selectWallet.fromAddress(address, utxos);
  unsignedCbor = (await lucid.newTx().pay.ToAddress(FOREIGN, { lovelace: 3_000_000n }).complete()).toCBOR();
});

describe('signer round trip against Vector testnet', () => {
  test('the keyless build produced a decodable transaction', () => {
    assert.ok(decodeTransaction(unsignedCbor).outputs.length >= 1);
  });

  test('net outflow is the payment plus the fee, with change excluded', async () => {
    const tx = decodeTransaction(unsignedCbor);
    const preview = await call('decode_transaction', { txCbor: unsignedCbor });
    assert.ok(preview.includes(`Net outflow: ${(Number(3_000_000n + tx.fee) / 1_000_000).toFixed(6)} AP3X`));
    assert.match(preview, /would be ALLOWED/);
  });

  test('policy allows it and signing attaches a verifying witness', async () => {
    const tx = decodeTransaction(unsignedCbor);
    const result = await call('sign', { txCbor: unsignedCbor });
    const signedCborHex = /```\n([0-9a-f]+)\n```/.exec(result)?.[1];
    assert.ok(signedCborHex);
    const txHashHex = CML.hash_transaction(CML.Transaction.from_cbor_hex(signedCborHex).body()).to_hex();
    const w = CML.Transaction.from_cbor_hex(signedCborHex).witness_set().vkeywitnesses()!.get(0);
    assert.equal(w.vkey().verify(CML.TransactionHash.from_hex(txHashHex).to_raw_bytes(), w.ed25519_signature()), true);
    assert.equal(txHashHex, tx.txHashHex, 'signing must not alter the body');
  });
});
