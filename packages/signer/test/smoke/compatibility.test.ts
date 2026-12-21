import assert from 'node:assert/strict';
import { spawnSync } from 'node:child_process';
import { existsSync, mkdtempSync, readFileSync, renameSync, rmSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { test } from 'node:test';
import { entropyToMnemonic } from 'bip39';
import * as CML from '@anastasia-labs/cardano-multiplatform-lib-nodejs';
import { Client } from '@modelcontextprotocol/sdk/client/index.js';
import { StdioClientTransport } from '@modelcontextprotocol/sdk/client/stdio.js';
import { InMemoryTransport } from '@modelcontextprotocol/sdk/inMemory.js';
import { McpServer } from '@modelcontextprotocol/sdk/server/mcp.js';
import { loadConfig } from '../reference/config.ts';
import { registerSignerTools } from '../reference/tools.ts';
import { signTransaction } from '../reference/sign.ts';

const info = { name: 'signer-compatibility', version: '1' };
const testWords = entropyToMnemonic(Buffer.alloc(16)); // public BIP39 test vector

function payment(address: string) {
  const inputs = CML.TransactionInputList.new();
  inputs.add(CML.TransactionInput.new(CML.TransactionHash.from_hex('aa'.repeat(32)), 0n));
  const outputs = CML.TransactionOutputList.new();
  outputs.add(CML.TransactionOutput.new(CML.Address.from_bech32(address), CML.Value.from_coin(4000000n)));
  return CML.Transaction.new(CML.TransactionBody.new(inputs, outputs, 200000n), CML.TransactionWitnessSet.new(), false).to_cbor_hex();
}

async function start(env: Record<string, string>) {
  const client = new Client(info);
  await client.connect(new StdioClientTransport({ command: process.execPath, args: ['packages/signer/build/index.js'], env, stderr: 'ignore' }));
  return client;
}

async function call(client: Client, tool: string, txCbor?: string) {
  const response = await client.callTool({ name: 'vector_signer_' + tool, arguments: txCbor === undefined ? {} : { txCbor } });
  assert.ok(!response.isError, `unexpected error from ${tool}`);
  return (response.content as Array<{ text: string }>)[0].text;
}

test('Lucid account derivation and extended keys sign the original body byte for byte, including is_valid=false', async t => {
  const dir = mkdtempSync(join(tmpdir(), 'signer-keys-'));
  t.after(() => rmSync(dir, { recursive: true, force: true }));
  for (const bytes of [16, 20, 24, 28, 32]) {
    const mnemonic = entropyToMnemonic(Buffer.alloc(bytes));
    const env = { VECTOR_SIGNER_MNEMONIC: mnemonic, VECTOR_SIGNER_ACCOUNT_INDEX: '7' };
    const { address, privateKeyBech32 } = loadConfig(env).keySource.load();
    const cbor = payment(address);
    const expected = signTransaction(cbor, privateKeyBech32).signedCborHex;
    const sources: Record<string, string>[] = [env];
    if (bytes === 32) sources.push({ VECTOR_SIGNER_PRIVATE_KEY: privateKeyBech32, VECTOR_SIGNER_ADDRESS: address });
    for (const source of sources) {
      const client = await start({ ...source, VECTOR_SIGNER_AUDIT_LOG_PATH: join(dir, 'audit.json') });
      try {
        assert.ok((await call(client, 'get_address')).startsWith(`Signer address: ${address}\n`));
        for (const input of [cbor.toUpperCase(), expected]) {
          const result = await call(client, 'sign', input);
          assert.equal(result.match(/```\n([0-9a-f]+)\n```/)?.[1], expected, result.slice(0, 140));
        }
      } finally { await client.close(); }
    }
  }
});

test('upgrade preserves tool contracts, change, daily budget and refusals across concurrent MCP clients', async t => {
  const dir = mkdtempSync(join(tmpdir(), 'signer-upgrade-'));
  const log = join(dir, 'spend.json');
  const env = { VECTOR_SIGNER_MNEMONIC: testWords, VECTOR_SIGNER_AUDIT_LOG_PATH: log, VECTOR_SIGNER_SPEND_LIMIT_DAILY: '400000' };
  const config = loadConfig(env);
  const cbor = payment(config.keySource.load().address);
  const reference = new McpServer(info);
  registerSignerTools(reference, config);
  const [left, right] = InMemoryTransport.createLinkedPair();
  const old = new Client(info);
  const clients = [old];
  t.after(async () => {
    await Promise.all(clients.map(c => c.close()));
    await reference.close();
    rmSync(dir, { recursive: true, force: true });
  });
  await reference.connect(right);
  await old.connect(left);
  const first = await call(old, 'sign', cbor);
  assert.match(first, /^# Signed/);
  const a = await start(env);
  clients.push(a);
  const b = await start(env);
  clients.push(b);
  const tools = async (client: Client) => (await client.listTools()).tools
    .map(({ name, description, inputSchema }) => ({ name, description, inputSchema })).sort((x, y) => x.name.localeCompare(y.name));
  assert.deepEqual(await tools(a), await tools(old));
  for (const tool of ['get_address', 'get_public_key', 'decode_transaction']) {
    const input = tool === 'decode_transaction' ? cbor : undefined;
    assert.equal(await call(a, tool, input), await call(old, tool, input));
  }
  const previous = await call(old, 'get_spend_limits');
  const current = await call(a, 'get_spend_limits');
  assert.equal(current.replace(/^Outflow rule: .+$/m, ''), previous.replace(/^Outflow rule: .+$/m, ''));
  assert.match(current, /Outflow rule: .*donations and deposits.*collateral exposure/);
  const attempts = await Promise.all([a, b].map(client => call(client, 'sign', cbor)));
  assert.equal(attempts.filter(s => s === first).length, 1);
  assert.equal(attempts.filter(s => s.startsWith('REFUSED.') && s.includes('remaining daily budget') && !s.includes('```')).length, 1);
  assert.match(await call(a, 'get_spend_limits'), /Committed today:\s+0\.400000 AP3X/);
  assert.deepEqual(JSON.parse(readFileSync(log, 'utf8')).map((e: { decision: string }) => e.decision), ['signed', 'signed', 'refused']);
  const saved = join(dir, 'saved.json');
  renameSync(log, saved);
  assert.match(await call(a, 'sign', cbor), /^REFUSED\..*audit log/);
  assert.ok(!existsSync(log), 'must not silently recreate a missing budget');
  renameSync(saved, log);
  assert.match(await call(a, 'sign', cbor), /^REFUSED\..*daily budget/);
  writeFileSync(log, '[');
  assert.match(await call(b, 'sign', cbor), /^REFUSED\..*audit log/);
  assert.equal(readFileSync(log, 'utf8'), '[');
});

test('implicit home log requires explicit first use or migration, even after npm removes the old log', async t => {
  const dir = mkdtempSync(join(tmpdir(), 'signer home '));
  t.after(() => rmSync(dir, { recursive: true, force: true }));
  const path = join(dir, 'vector-signer-audit-log.json');
  const env = { HOME: dir, USERPROFILE: dir, VECTOR_SIGNER_MNEMONIC: testWords, VECTOR_SIGNER_SPEND_LIMIT_DAILY: '200000' };
  const cli = (...args: string[]) => spawnSync(process.execPath, ['packages/signer/build/index.js', ...args], {
    env: { HOME: dir, USERPROFILE: dir, PATH: process.env.PATH, SystemRoot: process.env.SystemRoot }, encoding: 'utf8', timeout: 5000,
  });
  const cbor = payment(loadConfig(env).keySource.load().address);
  const fresh = await start(env);
  try {
    assert.match(await call(fresh, 'sign', cbor), /^REFUSED\..*migrate-audit/);
    assert.ok(!existsSync(path));
  } finally { await fresh.close(); }
  const source = join(dir, 'old audit.json');
  writeFileSync(source, 'not a log');
  assert.equal(cli('migrate-audit', source).status, 1);
  assert.ok(!existsSync(path));
  const old = new McpServer(info);
  registerSignerTools(old, loadConfig({ ...env, VECTOR_SIGNER_AUDIT_LOG_PATH: source + '.valid' }));
  const [left, right] = InMemoryTransport.createLinkedPair();
  const client = new Client(info);
  await old.connect(right);
  await client.connect(left);
  try { assert.match(await call(client, 'sign', cbor), /^# Signed/); }
  finally { await client.close(); await old.close(); }
  assert.equal(cli('migrate-audit', source + '.valid').status, 0);
  assert.equal(cli('init-audit').status, 1);
  assert.equal(cli('migrate-audit', source + '.valid').status, 1);
  assert.deepEqual(readFileSync(path), readFileSync(source + '.valid'));
  const upgraded = await start(env);
  try {
    assert.match(await call(upgraded, 'sign', cbor), /^REFUSED\..*daily budget/);
  } finally { await upgraded.close(); }
  const other = mkdtempSync(join(dir, 'fresh-'));
  const init = spawnSync(process.execPath, ['packages/signer/build/index.js', 'init-audit'], {
    env: { HOME: other, USERPROFILE: other, PATH: process.env.PATH, SystemRoot: process.env.SystemRoot }, timeout: 5000,
  });
  assert.equal(init.status, 0);
  const initialized = await start({ ...env, HOME: other, USERPROFILE: other });
  try { assert.match(await call(initialized, 'sign', cbor), /^# Signed/); }
  finally { await initialized.close(); }
});

test('prefixed and zero-padded legacy limits apply exactly to both caps', async t => {
  const dir = mkdtempSync(join(tmpdir(), 'signer-caps-'));
  t.after(() => rmSync(dir, { recursive: true, force: true }));
  const cbor = payment(loadConfig({ VECTOR_SIGNER_MNEMONIC: testWords }).keySource.load().address);
  for (const [base, prefix] of [[2, '0b'], [8, '0O'], [16, '0x'], [10, '00']] as const) {
    const n = prefix + (200000).toString(base);
    const env = {
      VECTOR_SIGNER_MNEMONIC: testWords, VECTOR_SIGNER_AUDIT_LOG_PATH: join(dir, `${base}.json`),
      VECTOR_SIGNER_SPEND_LIMIT_PER_TX: n, VECTOR_SIGNER_SPEND_LIMIT_DAILY: n,
    };
    assert.equal(loadConfig(env).limits.perTxLovelace, 200000n);
    const client = await start(env);
    try {
      assert.match(await call(client, 'sign', cbor), /^# Signed/);
      assert.match(await call(client, 'sign', cbor), /^REFUSED\..*daily budget/);
    } finally { await client.close(); }
    const lower = await start({ ...env, VECTOR_SIGNER_SPEND_LIMIT_PER_TX: prefix + (199999).toString(base) });
    try { assert.match(await call(lower, 'sign', cbor), /^REFUSED\..*per-transaction limit/); }
    finally { await lower.close(); }
  }
});
