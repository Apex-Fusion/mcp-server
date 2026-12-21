import assert from 'node:assert/strict';
import { spawn } from 'node:child_process';
import { once } from 'node:events';
import { existsSync, mkdtempSync, readFileSync, rmSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { createInterface } from 'node:readline';
import { test, type TestContext } from 'node:test';
import * as CML from '@anastasia-labs/cardano-multiplatform-lib-nodejs';
import { entropyToMnemonic } from 'bip39';
import { MnemonicKeySource } from '../reference/keysource.ts';

const legacy = '2025-03-26';
const mnemonic = entropyToMnemonic(Buffer.alloc(16)); // Public BIP39 test vector.
const malformed = 'transport-test-invalid-frame';

function changePayment(): string {
  const address = CML.Address.from_bech32(new MnemonicKeySource(mnemonic).load().address);
  const inputs = CML.TransactionInputList.new();
  inputs.add(CML.TransactionInput.new(CML.TransactionHash.from_hex('aa'.repeat(32)), 0n));
  const outputs = CML.TransactionOutputList.new();
  outputs.add(CML.TransactionOutput.new(address, CML.Value.from_coin(4000000n)));
  return CML.Transaction.new(CML.TransactionBody.new(inputs, outputs, 200000n), CML.TransactionWitnessSet.new(), true).to_cbor_hex();
}

const txCbor = changePayment();
const call = (id: number, method: string, params?: unknown) => ({ jsonrpc: '2.0', id, method, params });
const progress = (progressToken: string) => ({
  jsonrpc: '2.0', method: 'notifications/progress', params: { progressToken, progress: 1 },
});
const sign = (id: number, _meta?: Record<string, unknown>) =>
  call(id, 'tools/call', { name: 'vector_signer_sign', arguments: { txCbor }, _meta });

type Reply = {
  id: number;
  result?: { protocolVersion?: string; content?: { text: string }[] };
  error?: unknown;
};

function result(reply: Reply | Reply[], id: number) {
  assert.ok(!Array.isArray(reply), 'expected a single reply object');
  assert.equal(reply.id, id);
  assert.equal(reply.error, undefined);
  assert.ok(reply.result);
  return reply.result;
}

async function start(t: TestContext, version = legacy, negotiated = version) {
  const dir = mkdtempSync(join(tmpdir(), 'signer-stdio-'));
  const audit = join(dir, 'audit.json');
  const child = spawn(process.execPath, ['packages/signer/build/index.js'], {
    env: {
      SystemRoot: process.env.SystemRoot,
      VECTOR_SIGNER_MNEMONIC: mnemonic,
      VECTOR_SIGNER_AUDIT_LOG_PATH: audit,
      VECTOR_SIGNER_SPEND_LIMIT_PER_TX: '200000',
      VECTOR_SIGNER_SPEND_LIMIT_DAILY: '200000',
    },
    stdio: 'pipe',
  });
  const closed = once(child, 'close');
  void closed.catch(() => {}); // The wait and cleanup below observe any spawn error.
  // A refusal can close the pipe before a write finishes. Check the exit status instead.
  child.stdin.on('error', () => {});
  let stderr = '';
  child.stderr.setEncoding('utf8').on('data', (text: string) => { stderr += text; });
  const lines = createInterface({ input: child.stdout })[Symbol.asyncIterator]();
  t.after(async () => {
    child.kill();
    try {
      await closed;
    } finally {
      rmSync(dir, { recursive: true, force: true });
    }
  });

  const send = (message: unknown, suffix = '\n') => child.stdin.write(JSON.stringify(message) + suffix);
  const read = async (): Promise<Reply | Reply[]> => {
    const next = await lines.next();
    assert.ok(!next.done, 'signer closed stdout before its reply');
    return JSON.parse(next.value) as Reply | Reply[];
  };
  const expectExit = async (code: number) => {
    assert.ok((await lines.next()).done, 'signer sent an unexpected stdout frame');
    assert.equal((await closed)[0], code);
  };
  const expectRefusal = async () => {
    await expectExit(1);
    assert.ok(!existsSync(audit), 'a rejected frame reached the audit log');
    assert.ok(!stderr.includes(malformed), 'stderr exposed the rejected frame');
    assert.ok(!stderr.includes(mnemonic), 'stderr exposed the mnemonic');
  };

  send(call(1, 'initialize', { protocolVersion: version, capabilities: {}, clientInfo: { name: 'transport-smoke', version: '1' } }), ' \t\r\n');
  assert.equal(result(await read(), 1).protocolVersion, negotiated);
  send({ jsonrpc: '2.0', method: 'notifications/initialized' });
  return { child, audit, send, read, expectExit, expectRefusal };
}

test('legacy mixed batches reply only to calls and charge for one signature', { timeout: 8000 }, async t => {
  const signer = await start(t);
  signer.send([progress('first'), progress('second')]); // No reply to a notification-only batch.
  signer.send([progress('before'), sign(2), progress('after')], '\t \n');
  const signed = await signer.read();
  assert.ok(Array.isArray(signed), 'a batch with one call must still get an array');
  assert.equal(signed.length, 1);
  assert.match(result(signed[0], 2).content?.[0]?.text ?? '', /^# Signed\b/);

  signer.send([call(3, 'ping'), progress('middle'), call(4, 'ping')]);
  const replies = await signer.read();
  assert.ok(Array.isArray(replies));
  assert.deepEqual(replies.map(reply => reply.id).sort(), [3, 4]);
  assert.ok(replies.every(reply => reply.result && !reply.error));

  signer.send(call(5, 'ping'));
  result(await signer.read(), 5);
  signer.child.stdin.end();
  await signer.expectExit(0);
  const entries = JSON.parse(readFileSync(signer.audit, 'utf8')) as { decision: string; netOutflowLovelace: string }[];
  assert.deepEqual(entries.map(e => [e.decision, e.netOutflowLovelace]), [['signed', '200000']]);
});

for (const [version, negotiated] of [['2025-06-18', '2025-06-18'], ['2024-01-01', '2025-11-25']]) {
  test(`rejects a signing batch after negotiating ${negotiated}`, { timeout: 8000 }, async t => {
    const signer = await start(t, version, negotiated);
    signer.send(call(2, 'ping'));
    result(await signer.read(), 2);
    signer.send([sign(3), progress('not-processed')]);
    await signer.expectRefusal();
  });
}

for (const [name, line, eof] of [
  ['trailing data', JSON.stringify(sign(2)) + ' ' + malformed + '\n', false],
  ['a malformed batch member', JSON.stringify([sign(2), { ...call(3, 'ping'), jsonrpc: malformed }]) + '\n', false],
  ['duplicate call IDs', JSON.stringify([sign(2), call(2, 'ping')]) + '\n', false],
  ['a modern request in a legacy batch', JSON.stringify([sign(2, {
    'io.modelcontextprotocol/protocolVersion': '2026-07-28',
    'io.modelcontextprotocol/clientCapabilities': {},
  })]) + '\n', false],
  ['a missing newline at EOF', JSON.stringify(sign(2)), true],
] as const) {
  test(`rejects ${name} before dispatching any signing call`, { timeout: 8000 }, async t => {
    const signer = await start(t);
    if (eof) signer.child.stdin.end(line);
    else signer.child.stdin.write(line);
    await signer.expectRefusal();
  });
}

test('rejects an oversized line before it dispatches a valid signing prefix', { timeout: 8000 }, async t => {
  const signer = await start(t);
  const prefix = JSON.stringify(sign(2));
  const limit = 16 * 1024 * 1024; // SDK default frame cap, including the newline in this adapter.
  signer.child.stdin.write(prefix + ' '.repeat(limit - prefix.length));
  await signer.expectRefusal();
});
