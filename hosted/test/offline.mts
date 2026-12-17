// Launch the packaged services with no inherited provider URLs or credentials.
import assert from 'node:assert/strict';
import { spawn } from 'node:child_process';
import { once } from 'node:events';
import { createServer, type Server } from 'node:http';
import { resolve } from 'node:path';
import { Client } from '@modelcontextprotocol/sdk/client/index.js';
import { StreamableHTTPClientTransport } from '@modelcontextprotocol/sdk/client/streamableHttp.js';
import type { UTxO } from '@lucid-evolution/lucid';
import { fixtureProtocolParameters } from '../../packages/builder/test/fixtures/fixture-provider.ts';
import { CONFIG_SEED, DEPLOYMENT, LEGACY_IDS } from '../../packages/builder/test/fixtures/identity-world.ts';
import { allowlistRoot } from '../../packages/builder/src/vector/identity-rules.ts';
import { REF_ENV } from '../../packages/builder/src/vector/identity-deployment.ts';

const pp = fixtureProtocolParameters();
const params = {
  version: { major: 10, minor: 0 }, minFeeCoefficient: pp.minFeeA, minFeeConstant: { ada: { lovelace: pp.minFeeB } },
  maxTransactionSize: { bytes: pp.maxTxSize }, maxValueSize: { bytes: pp.maxValSize },
  stakeCredentialDeposit: { ada: { lovelace: Number(pp.keyDeposit) } }, stakePoolDeposit: { ada: { lovelace: Number(pp.poolDeposit) } },
  minUtxoDepositCoefficient: Number(pp.coinsPerUtxoByte), scriptExecutionPrices: { memory: '577/10000', cpu: '721/10000000' },
  maxExecutionUnitsPerTransaction: { memory: Number(pp.maxTxExMem), cpu: Number(pp.maxTxExSteps) },
  maxCollateralInputs: pp.maxCollateralInputs, collateralPercentage: pp.collateralPercentage,
  minFeeReferenceScripts: { base: pp.minFeeRefScriptCostPerByte, range: 25600, multiplier: '6/5' },
  plutusCostModels: { 'plutus:v1': pp.costModels.PlutusV1, 'plutus:v2': pp.costModels.PlutusV2, 'plutus:v3': pp.costModels.PlutusV3 },
};
function toNode(u: UTxO) {
  const value: Record<string, Record<string, number>> = { ada: { lovelace: Number(u.assets.lovelace) } };
  for (const [asset, amount] of Object.entries(u.assets)) {
    if (asset !== 'lovelace') (value[asset.slice(0,56)] ??= {})[asset.slice(56)] = Number(amount);
  }
  return { transaction: { id: u.txHash }, index: u.outputIndex, address: u.address, value, datum: u.datum,
    script: u.scriptRef ? { language: 'plutus:v3', cbor: u.scriptRef.script } : undefined };
}
async function listen(s: Server) {
  s.listen(0, '127.0.0.1'); await once(s, 'listening');
  const addr = s.address(); assert.ok(addr && typeof addr !== 'string');
  return addr.port;
}
export { pp, params, toNode, listen };

export function identityConfig(): Record<string,string> {
  const env: Record<string,string> = {
    VECTOR_IDENTITY_LEGACY_ROOT: allowlistRoot(LEGACY_IDS),
    VECTOR_IDENTITY_CONFIG_SEED: `${CONFIG_SEED.txHash}#${CONFIG_SEED.outputIndex}`,
    VECTOR_IDENTITY_POLICY_ID: DEPLOYMENT.identity.hash,
  };
  for (const [name, variable] of Object.entries(REF_ENV)) {
    const ref = DEPLOYMENT.refs[name as keyof typeof DEPLOYMENT.refs]!;
    env[variable] = `${ref.txHash}#${ref.outputIndex}`;
  }
  return env;
}

export async function withBuilder<T>(binary: string | undefined, url: string, env: Record<string, string>,
  check: (client: Client, pid: number, base: string) => Promise<T>): Promise<T> {
  const holder = createServer();
  const port = await listen(holder);
  holder.close(); await once(holder, 'close');
  const child = spawn(binary ? resolve(binary) : process.execPath, binary ? [] : ['packages/builder/build/index.js'], { env: {
    PATH: process.env.PATH, PORT: String(port), VECTOR_OGMIOS_URL: url, VECTOR_KOIOS_URL: url,
    VECTOR_SUBMIT_URL: url + '/submit', VECTOR_MARKETPLACE_INDEXER_URL: url, VECTOR_IDENTITY_GATEWAY_URL: url,
    VECTOR_BLOCKFROST_URL: url, VECTOR_METRICS_ADDR: '127.0.0.1:0', VECTOR_RATE_LIMIT_PER_MINUTE: '5000', ...env,
  }, stdio: ['ignore','ignore','pipe'] });
  const closed = once(child, 'exit');
  const client = new Client({name:'offline-compare', version:'1'});
  const base = `http://127.0.0.1:${port}`;
  try {
    await new Promise<void>((ok, fail) => {
      const timer = setTimeout(() => fail(Error('server did not start')), 12000);
      child.stderr.on('data', line => {
        if (String(line).includes('listening on port')) { clearTimeout(timer); ok(); }
        else if (/error|panic/i.test(String(line))) process.stderr.write(line);
      });
      child.once('exit', code => { clearTimeout(timer); fail(Error(`server exited with ${code}`)); });
      child.once('error', err => { clearTimeout(timer); fail(err); });
    });
    await client.connect(new StreamableHTTPClientTransport(new URL(`${base}/mcp`)));
    return await check(client, child.pid!, base);
  } finally {
    await client.close().catch(()=>{});
    child.kill();
    const timer = setTimeout(() => child.kill('SIGKILL'), 5000);
    try { const [,signal] = await closed; assert.notEqual(signal, 'SIGKILL', 'builder did not drain'); }
    finally { clearTimeout(timer); }
  }
}
