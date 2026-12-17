// Run from the repo root with Node 22: node --import tsx hosted/test/compare.mts [go-binary]
// Only loopback HTTP and disposable keys. The two processes get the same ledger state.
import assert from 'node:assert/strict';
import { spawn } from 'node:child_process';
import { once } from 'node:events';
import { readFileSync } from 'node:fs';
import { createServer, type Server } from 'node:http';
import { resolve } from 'node:path';
import { CML, SLOT_CONFIG_NETWORK, createCostModels, credentialToAddress, type UTxO } from '@lucid-evolution/lucid';
import { Client } from '@modelcontextprotocol/sdk/client/index.js';
import { StreamableHTTPClientTransport } from '@modelcontextprotocol/sdk/client/streamableHttp.js';
import { CONFIG_SEED, DEPLOYMENT, LEGACY_IDS, REF_UTXOS } from '../../packages/builder/test/fixtures/identity-world.ts';
import { FIXTURE_UTXOS, fixtureProtocolParameters } from '../../packages/builder/test/fixtures/fixture-provider.ts';
import { CHAIN_TXS, CLAIM_TX, ESCROW_REF, POST_TX, SUBMIT_TX, chainFake, escrowUtxo, identityEscrow, submitted, supplierEnterprise } from '../../packages/builder/test/fixtures/escrow-identity.fixture.ts';
import { uplcEvaluatingProvider } from '../../packages/builder/test/fixtures/uplc-node.fixture.ts';
import { encodeVaultDatum, plutusAddressFromBech32 } from '../../packages/builder/src/vector/identity-codec.ts';
import { allowlistRoot } from '../../packages/builder/src/vector/identity-rules.ts';
import { signTransaction } from '../../packages/signer/src/sign.ts';

const key = CML.PrivateKey.generate_ed25519();
const buyer = key.to_public().hash().to_hex();
const address = credentialToAddress('Mainnet', { type: 'Key', hash: buyer });
const wallet = FIXTURE_UTXOS.map(u => ({ ...u, address }));
const vault = DEPLOYMENT.vault.address;
const returned = encodeVaultDatum({ type: 'Returned', owner: { type: 'PrincipalKey', hash: buyer, organisation: null } });
const zero = 1756485600000;
SLOT_CONFIG_NETWORK.Mainnet = { zeroTime: zero, zeroSlot: 0, slotLength: 1000 };
const now = Date.now();
const posted = identityEscrow(now - 120000, { buyer_pkh: buyer, refund: { address: plutusAddressFromBech32(vault), datum: returned } });
const live = escrowUtxo(SUBMIT_TX, submitted(posted, now - 60000));
const reference = REF_UTXOS.find(u => u.outputIndex === 4)!;
const foreign = { ...wallet[0], address: supplierEnterprise, txHash: 'ff'.repeat(32) };
const nodeOutputs = [...wallet, foreign, live, reference];
const phaseTwo = uplcEvaluatingProvider(nodeOutputs, 0);
const koios = chainFake({ live: [live], spent: [escrowUtxo(POST_TX, posted), escrowUtxo(CLAIM_TX, { ...posted, state: 'Claimed' })], txs: CHAIN_TXS });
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
const upstream = createServer(async (req, res) => {
  let body = '';
  for await (const chunk of req) body += chunk;
  const request = JSON.parse(body);
  res.setHeader('Content-Type', 'application/json');
  if (req.url!.startsWith('/api/v1/')) {
    const out = await koios.f('http://localhost' + req.url, { body });
    res.statusCode = out.status;
    res.end(await out.text());
    return;
  }
  let result;
  switch (request.method) {
    case 'queryNetwork/startTime': result = new Date(zero).toISOString(); break;
    case 'queryLedgerState/protocolParameters': result = params; break;
    case 'queryLedgerState/utxo': {
      const { addresses, outputReferences } = request.params;
      result = nodeOutputs.filter(u => addresses?.includes(u.address) || outputReferences?.some((r: any) => r.transaction.id === u.txHash && r.index === u.outputIndex)).map(toNode);
      break;
    }
    default: throw new Error(`Unexpected RPC: ${request.method}`);
  }
  res.end(JSON.stringify({ jsonrpc: '2.0', id: request.id, result }));
});
async function listen(s: Server) {
  s.listen(0, '127.0.0.1'); await once(s, 'listening');
  const addr = s.address(); assert.ok(addr && typeof addr !== 'string');
  return addr.port;
}

// The original signer and Aiken evaluator are independent of the Go transaction library.
async function checkAccept(text: string) {
  const hex = /\*\*Unsigned TX CBOR:\*\*\n```\n([0-9a-f]+)\n```/.exec(text)?.[1];
  assert.ok(hex, text.slice(0, 620));
  const facts = JSON.parse(text.split('```json\n').at(-1)!.split('\n```')[0]);
  const signed = signTransaction(hex, key.to_bech32());
  assert.equal(signed.txHashHex, facts.tx_hash);
  const tx = CML.Transaction.from_cbor_hex(signed.signedCborHex);
  const body = tx.body();
  assert.equal(tx.witness_set().vkeywitnesses()!.len(), 1);
  assert.equal(body.reference_inputs()!.len(), 1);
  const ref = body.reference_inputs()!.get(0);
  assert.equal(ref.transaction_id().to_hex(), reference.txHash);
  assert.equal(Number(ref.index()), reference.outputIndex);
  assert.ok(body.collateral_inputs()!.len() > 0);
  const langs = CML.LanguageList.new();
  langs.add(CML.Language.PlutusV3);
  const redeemers = tx.witness_set().redeemers()!;
  const integrity = CML.calc_script_data_hash(redeemers, CML.PlutusDataList.new(), createCostModels(pp.costModels), langs);
  assert.equal(body.script_data_hash()!.to_hex(), integrity!.to_hex(), 'incorrect script data hash');
  assert.equal(body.required_signers()!.len(), 1);
  assert.equal(body.required_signers()!.get(0).to_hex(), buyer);
  assert.deepEqual(facts.required_signers, [{ key_hash: buyer, roles: ['buyer', 'wallet (inputs, fee and collateral)'] }]);
  assert.equal(facts.escrow_ref, ESCROW_REF);
  assert.equal(facts.buyer_address, vault);
  assert.equal(facts.layout, 'identity');
  const fee = body.fee();
  assert.ok(fee >= 500000n);
  const linear = CML.LinearFee.new(BigInt(pp.minFeeA), BigInt(pp.minFeeB), BigInt(pp.minFeeRefScriptCostPerByte));
  const prices = CML.ExUnitPrices.new(CML.Rational.new(577n, 10000n), CML.Rational.new(721n, 10000000n));
  assert.ok(fee >= CML.min_fee(tx, linear, prices, BigInt(reference.scriptRef!.script.length / 2)), 'underpaid signed fee');
  assert.ok(text.includes(`**Estimated fee:** ${(Number(fee)/1e6).toFixed(6)}`));
  const supplier = body.outputs().get(0), refund = body.outputs().get(1);
  assert.equal(supplier.address().to_bech32(), supplierEnterprise);
  assert.equal(supplier.amount().coin(), 3000000n);
  assert.equal(refund.address().to_bech32(), vault);
  assert.equal(refund.datum()?.as_datum()?.to_cbor_hex(), returned);
  assert.equal(refund.amount().coin().toString(), facts.buyer_lovelace);
  assert.ok(refund.amount().coin() >= 1000000n);
  assert.equal(body.ttl(), BigInt(Math.floor((now + 540000 - zero)/1000)));
  const budget = await phaseTwo.evaluateTx(hex, nodeOutputs);
  assert.equal(budget.length, 1);
  assert.equal(budget[0].redeemer_tag, 'spend');
  const ex = redeemers.to_flat_format().get(0).ex_units();
  assert.ok(ex.mem() >= BigInt(budget[0].ex_units.mem) && ex.steps() >= BigInt(budget[0].ex_units.steps), 'underpaid execution budget');
  return { fee: Number(fee), refund: facts.buyer_lovelace, script: DEPLOYMENT.escrow.hash, units: budget[0].ex_units };
}

async function run(binary: string | undefined, url: string) {
  const slot = createServer(); const port = await listen(slot);
  slot.close(); await once(slot, 'close');
  const child = spawn(binary ? resolve(binary) : process.execPath, binary ? [] : ['packages/builder/build/index.js'], { env: {
    PATH: process.env.PATH, PORT: String(port), VECTOR_OGMIOS_URL: url, VECTOR_KOIOS_URL: url, VECTOR_SUBMIT_URL: url,
    VECTOR_RATE_LIMIT_PER_MINUTE: '5000', VECTOR_IDENTITY_LEGACY_ROOT: allowlistRoot(LEGACY_IDS),
    VECTOR_IDENTITY_CONFIG_SEED: `${CONFIG_SEED.txHash}#${CONFIG_SEED.outputIndex}`, VECTOR_IDENTITY_POLICY_ID: DEPLOYMENT.identity.hash,
    VECTOR_IDENTITY_ESCROW_REF_UTXO: `${reference.txHash}#${reference.outputIndex}`,
  }, stdio: ['ignore','ignore','pipe'] });
  const closed = once(child, 'exit');
  const client = new Client({name:'offline-compare', version:'1'});
  const base = `http://127.0.0.1:${port}`;
  try {
    const ready = new Promise<void>((ok, fail) => {
      const timer = setTimeout(() => fail(Error('server did not start')), 12000);
      child.stderr.on('data', line => {
        if (String(line).includes('listening on port')) { clearTimeout(timer); ok(); }
        else if (/error|panic/i.test(String(line))) process.stderr.write(line);
      });
      child.once('exit', code => { clearTimeout(timer); fail(Error(`server exited with ${code}`)); });
    });
    await ready;
    await client.connect(new StreamableHTTPClientTransport(new URL(`${base}/mcp`)));
    const snapshot = JSON.parse(readFileSync('hosted/contract/tool-schemas.snapshot.json', 'utf8'));
    const { tools } = await client.listTools();
    for (const name of ['vector_get_utxos', 'vector_build_marketplace_accept']) {
      const tool = tools.find(t => t.name === name)!;
      assert.deepEqual({ description: tool.description, inputSchema: tool.inputSchema }, snapshot[name]);
    }
    async function ask(name: string, args: Record<string,unknown>) {
      const result = await client.callTool({name,arguments:args});
      const item = (result.content as {type:string,text:string}[])[0];
      assert.equal(item.type, 'text'); assert.ok(!result.isError,item.text);
      return item.text;
    }
    const read = () => ask('vector_get_utxos', {address});
    const accept = (changeAddress=address) => ask('vector_build_marketplace_accept', {changeAddress,escrow_ref:ESCROW_REF});
    const listing = await read();
    assert.match(listing, /Total: 3 UTxO\(s\)/); assert.match(listing, /10\.000000 AP3X \+ 1 token\(s\)/);
    const refused = await accept(supplierEnterprise);
    assert.match(refused, /^Failed to build accept: This escrow was posted by another key; you are not the buyer/);
    const accepted = await checkAccept(await accept());
    console.log(binary ? 'Go' : 'TypeScript', accepted);
    const proc = () => readFileSync(`/proc/${child.pid}/stat`,'utf8').split(' ');
    const cpu = () => { const fields = proc(); return Number(fields[13])+Number(fields[14]); };
    const rss = () => Number(/VmRSS:\s+(\d+)/.exec(readFileSync(`/proc/${child.pid}/status`,'utf8'))![1]);
    for (const [kind,count,parallel,op] of [['read',60,1,read],['burst',48,6,read],['accept',10,1,()=>accept()]] as const) {
      const samples: number[] = [];
      const start = cpu();
      for (let i=0;i<count;i+=parallel) await Promise.all(Array.from({length:parallel},async()=>{
        const t=performance.now(); const response=await op(); samples.push(performance.now()-t);
        assert.ok(response.startsWith(kind==='accept'?'# Unsigned Accept Built':'# UTxOs for'),response.slice(0,300));
      }));
      samples.sort((x,y)=>x-y);
      console.log(JSON.stringify({kind,count,parallel,rssKiB:rss(),cpuTicks:cpu()-start, p50_ms:samples[Math.ceil(.50*count)-1],p95_ms:samples[Math.ceil(.95*count)-1]}));
    }
    return {listing,refused,refund:accepted.refund,script:accepted.script};
  } finally {
    await client.close().catch(()=>{}); child.kill(); await closed;
  }
}
try {
  const url = `http://127.0.0.1:${await listen(upstream)}`;
  const baseline = await run(undefined,url);
  if (process.argv[2]) assert.deepEqual(await run(process.argv[2],url),baseline);
} finally { upstream.close(); }
