// Run on the output of npm pack. Serve only this tarball to a clean npx cache,
// so an existing workspace link or registry release cannot satisfy the smoke.
import assert from 'node:assert/strict';
import { execFile } from 'node:child_process';
import { createHash } from 'node:crypto';
import { createReadStream, existsSync, mkdirSync, mkdtempSync, readFileSync, realpathSync, rmSync, writeFileSync } from 'node:fs';
import { createServer } from 'node:http';
import { once } from 'node:events';
import { tmpdir } from 'node:os';
import { basename, delimiter, dirname, join, resolve } from 'node:path';
import { promisify } from 'node:util';
import { Client } from '@modelcontextprotocol/sdk/client/index.js';
import { StdioClientTransport } from '@modelcontextprotocol/sdk/client/stdio.js';
import * as CML from '@anastasia-labs/cardano-multiplatform-lib-nodejs';
import { inspectArchive } from './packed-archive.mjs';

function findNpxCli() {
  const nodeDir = dirname(process.execPath);
  const npmExec = process.env.npm_execpath;
  const windows = process.platform === 'win32';
  const cli = join('node_modules', 'npm', 'bin', 'npx-cli.js');
  for (const path of [
    npmExec && join(dirname(npmExec), 'npx-cli.js'),
    join(nodeDir, windows ? cli : join('..', 'lib', cli)),
  ]) {
    if (path && existsSync(path)) return path;
  }
  for (const dir of (process.env.PATH ?? '').split(delimiter)) {
    if (!dir) continue;
    const path = join(dir, windows ? cli : 'npx');
    if (existsSync(path)) {
      const real = realpathSync(path);
      if (basename(real) === 'npx-cli.js') return real;
    }
  }
  throw new Error('Cannot find npm’s npx-cli.js beside Node or on PATH');
}

assert.equal(process.argv.length, 3, 'Usage: node packages/signer/test/packed.mjs <signer.tgz>');
const archive = resolve(process.argv[2]);
const cwd = mkdtempSync(join(tmpdir(), 'vector npx '));
let registry;
let client;
try {
  const manifest = inspectArchive(archive, join(cwd, 'inspect'));
  const { name, version } = manifest;
  const sha = createHash('sha512');
  for await (const chunk of createReadStream(archive)) sha.update(chunk);
  const integrity = 'sha512-' + sha.digest('base64');
  let downloads = 0;
  registry = createServer((req, res) => {
    const path = decodeURIComponent(req.url);
    if (req.method === 'GET' && path === '/' + name) {
      const dist = { tarball: `${url}/signer.tgz`, integrity };
      res.setHeader('Content-Type', 'application/json');
      res.end(JSON.stringify({ name, 'dist-tags': { latest: version }, versions: { [version]: { ...manifest, dist } } }));
    } else if (req.method === 'GET' && path === '/signer.tgz') {
      res.once('finish', () => { downloads++; });
      createReadStream(archive).pipe(res);
    } else {
      res.writeHead(404).end();
    }
  });
  registry.listen(0, '127.0.0.1');
  await once(registry, 'listening');
  const url = `http://127.0.0.1:${registry.address().port}`;
  const npxCli = findNpxCli();
  const npxArgs = [npxCli, '-y', name];
  const env = {
    PATH: process.env.PATH, HOME: cwd, USERPROFILE: cwd, npm_config_registry: url,
    npm_config_prefix: join(cwd, 'global'),
    npm_config_userconfig: join(cwd, 'user.npmrc'), npm_config_globalconfig: join(cwd, 'global.npmrc'),
    npm_config_audit: 'false', npm_config_ignore_scripts: 'true', npm_config_fetch_retries: '0',
  };
  mkdirSync(env.npm_config_prefix);
  if (process.platform === 'win32') {
    for (const name of ['SystemRoot', 'ComSpec', 'PATHEXT', 'TEMP', 'TMP']) {
      if (process.env[name]) env[name] = process.env[name];
    }
  }
  const firstEnv = { ...env, npm_config_cache: join(cwd, 'cache-first') };
  const { stdout } = await promisify(execFile)(process.execPath, [...npxArgs, 'keygen'], { cwd, env: firstEnv });
  assert.ok(downloads > 0, 'keygen must use the tarball from this registry');
  const key = /^VECTOR_SIGNER_PRIVATE_KEY=(ed25519_sk1[0-9a-z]+)$/m.exec(stdout)?.[1];
  const address = /^VECTOR_SIGNER_ADDRESS=(addr1[0-9a-z]+)$/m.exec(stdout)?.[1];
  assert.ok(key && address, 'keygen did not return a key and an address');

  const logPath = join(cwd, 'vector-signer-audit-log.json');
  const priorEntry = {
    timestamp: new Date().toISOString(),
    txHash: 'aa'.repeat(32), decision: 'signed', netOutflowLovelace: '10000', assetMovements: 0,
  };
  writeFileSync(logPath, JSON.stringify([priorEntry]), { mode: 0o600, flag: 'wx' });

  async function connect(env) {
    client = new Client({ name: 'npx-smoke', version: '1' });
    await client.connect(new StdioClientTransport({ command: process.execPath, args: npxArgs, cwd, env: {
      ...env, VECTOR_SIGNER_PRIVATE_KEY: key, VECTOR_SIGNER_ADDRESS: address,
    } }));
    assert.deepEqual(client.getServerVersion(), { name: 'vector-mcp-signer', version });
  }
  await connect(firstEnv);
  const names = (await client.listTools()).tools.map(t => t.name).sort();
  assert.deepEqual(names, ['decode_transaction', 'get_address', 'get_public_key', 'get_spend_limits', 'sign'].map(n => 'vector_signer_' + n));
  async function call(method, args = {}) {
    const result = await client.callTool({ name: `vector_signer_${method}`, arguments: args });
    assert.ok(!result.isError && !result.content[0].text.includes(key));
    return result.content[0].text;
  }
  assert.ok((await call('get_address')).startsWith(`Signer address: ${address}\n`));
  const pub = CML.PrivateKey.from_bech32(key).to_public();
  assert.ok((await call('get_public_key')).includes(pub.hash().to_hex()));
  const inputs = CML.TransactionInputList.new();
  inputs.add(CML.TransactionInput.new(CML.TransactionHash.from_hex('bb'.repeat(32)), 0n));
  const outputs = CML.TransactionOutputList.new();
  outputs.add(CML.TransactionOutput.new(CML.Address.from_bech32(address), CML.Value.from_coin(2000000n)));
  const body = CML.TransactionBody.new(inputs, outputs, 180000n);
  const txCbor = CML.Transaction.new(body, CML.TransactionWitnessSet.new(), true).to_cbor_hex();
  assert.match(await call('decode_transaction', { txCbor }), /would be ALLOWED/);
  const signed = /```\n([0-9a-f]+)\n```/.exec(await call('sign', { txCbor }))?.[1];
  assert.ok(signed);
  const witness = CML.Transaction.from_cbor_hex(signed).witness_set().vkeywitnesses().get(0);
  assert.ok(pub.verify(CML.hash_transaction(body).to_raw_bytes(), witness.ed25519_signature()));
  const entries = JSON.parse(readFileSync(logPath, 'utf8'));
  assert.equal(entries.length, 2);
  assert.deepEqual(entries[0], priorEntry);
  assert.equal(entries.at(-1).txHash, CML.hash_transaction(body).to_hex());
  assert.equal(entries[1].decision, 'signed');
  assert.equal(entries[1].netOutflowLovelace, '180000');
  async function checkCommittedBudget() {
    // A second installation can straddle midnight. Check the amount for
    // the day of the read, and require both audit entries to survive.
    let day = new Date().toISOString().slice(0, 10);
    let limits = await call('get_spend_limits');
    const after = new Date().toISOString().slice(0, 10);
    if (day !== after) {
      day = after;
      limits = await call('get_spend_limits');
    }
    assert.deepEqual(JSON.parse(readFileSync(logPath, 'utf8')), entries);
    const total = entries.filter(r => r.timestamp.startsWith(day)).reduce((n, r) => n + BigInt(r.netOutflowLovelace), 0n);
    assert.equal(/^Committed today:\s+(\S+) AP3X$/m.exec(limits)?.[1], `0.${String(total).padStart(6, '0')}`);
    assert.equal(/^Audit log: (.+)$/m.exec(limits)?.[1], logPath);
  }
  await checkCommittedBudget();

  await client.close();
  // A different cache forces npx to launch from a separate installation.
  const previousDownloads = downloads;
  await connect({ ...env, npm_config_cache: join(cwd, 'cache-second') });
  assert.ok(downloads > previousDownloads, 'the fresh cache must fetch the same tarball');
  await checkCommittedBudget();
  console.log(`${name}@${version}: release archive, npx keygen, all five tools, verified signature and shared home budget passed`);
} finally {
  try {
    await client?.close();
  } finally {
    registry?.close();
    rmSync(cwd, { recursive: true, force: true });
  }
}
