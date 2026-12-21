// Run on the output of npm pack. Serve only this tarball to a clean npx cache,
// so an existing workspace link or registry release cannot satisfy the smoke.
import assert from 'node:assert/strict';
import { execFile } from 'node:child_process';
import { createHash } from 'node:crypto';
import { createReadStream, mkdtempSync, readFileSync, rmSync } from 'node:fs';
import { createServer } from 'node:http';
import { once } from 'node:events';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { promisify } from 'node:util';
import { Client } from '@modelcontextprotocol/sdk/client/index.js';
import { StdioClientTransport } from '@modelcontextprotocol/sdk/client/stdio.js';
import * as CML from '@anastasia-labs/cardano-multiplatform-lib-nodejs';

const archive = process.argv[2];
const manifest = JSON.parse(readFileSync(new URL('../package.json', import.meta.url), 'utf8'));
const { name, version } = manifest;
const sha = createHash('sha512');
for await (const chunk of createReadStream(archive)) sha.update(chunk);
const integrity = 'sha512-' + sha.digest('base64');
const cwd = mkdtempSync(join(tmpdir(), 'vector npx '));
const registry = createServer((req, res) => {
  const path = decodeURIComponent(req.url);
  if (req.method === 'GET' && path === '/' + name) {
    const dist = { tarball: `${url}/signer.tgz`, integrity };
    res.setHeader('Content-Type', 'application/json');
    res.end(JSON.stringify({ name, 'dist-tags': { latest: version }, versions: { [version]: { ...manifest, dist } } }));
  } else if (req.method === 'GET' && path === '/signer.tgz') {
    createReadStream(archive).pipe(res);
  } else {
    res.writeHead(404).end();
  }
});
registry.listen(0, '127.0.0.1');
await once(registry, 'listening');
const url = `http://127.0.0.1:${registry.address().port}`;
const env = {
  PATH: process.env.PATH, HOME: cwd, npm_config_cache: join(cwd, 'cache'), npm_config_registry: url,
  npm_config_audit: 'false', npm_config_ignore_scripts: 'true', npm_config_fetch_retries: '0',
};
const client = new Client({ name: 'npx-smoke', version: '1' });
try {
  const { stdout } = await promisify(execFile)('npx', ['-y', name, 'keygen'], { cwd, env });
  const key = /^VECTOR_SIGNER_PRIVATE_KEY=(ed25519_sk1[0-9a-z]+)$/m.exec(stdout)?.[1];
  const address = /^VECTOR_SIGNER_ADDRESS=(addr1[0-9a-z]+)$/m.exec(stdout)?.[1];
  assert.ok(key && address, 'keygen did not return a key and an address');
  await client.connect(new StdioClientTransport({ command: 'npx', args: ['-y', name], cwd, env: {
    ...env, VECTOR_SIGNER_PRIVATE_KEY: key, VECTOR_SIGNER_ADDRESS: address,
  } }));
  assert.deepEqual(client.getServerVersion(), { name: 'vector-mcp-signer', version });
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
  const limits = await call('get_spend_limits');
  assert.match(limits, /Committed today:\s+0\.180000 AP3X/);
  const path = /^Audit log: (.+)$/m.exec(limits)?.[1];
  assert.ok(path?.startsWith(env.npm_config_cache));
  assert.match(path, /[/\\]_npx[/\\][^/\\]+[/\\]node_modules[/\\]vector-signer-audit-log\.json$/);
  assert.equal(JSON.parse(readFileSync(path, 'utf8'))[0].txHash, CML.hash_transaction(body).to_hex());
  console.log(`${name}@${version}: npx keygen, all five tools, verified signature and default audit path passed`);
} finally {
  await client.close();
  registry.close();
  rmSync(cwd, { recursive: true, force: true });
}
