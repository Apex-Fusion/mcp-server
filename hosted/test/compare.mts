// Run from the repo root with Node 22: node --import tsx hosted/test/compare.mts [go-binary]
// Only loopback HTTP and disposable keys. The two processes get the same ledger state.
import assert from 'node:assert/strict';
import { execFileSync } from 'node:child_process';
import { readFileSync } from 'node:fs';
import { createServer } from 'node:http';
import { setTimeout as delay } from 'node:timers/promises';
import { CML, SLOT_CONFIG_NETWORK, createCostModels, credentialToAddress } from '@lucid-evolution/lucid';
import { DEPLOYMENT, REF_UTXOS } from '../../packages/builder/test/fixtures/identity-world.ts';
import { FIXTURE_UTXOS } from '../../packages/builder/test/fixtures/fixture-provider.ts';
import { pp, params, toNode, listen, identityConfig, withBuilder } from './offline.mts';
import { CHAIN_TXS, CLAIM_TX, ESCROW_REF, POST_TX, SUBMIT_TX, chainFake, escrowUtxo, identityEscrow, submitted, supplierEnterprise } from '../../packages/builder/test/fixtures/escrow-identity.fixture.ts';
import { uplcEvaluatingProvider } from '../../packages/builder/test/fixtures/uplc-node.fixture.ts';
import { encodeVaultDatum, plutusAddressFromBech32 } from '../../packages/builder/src/vector/identity-codec.ts';
import { signTransaction } from '../../packages/signer/test/reference/sign.ts';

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

function processSample(pid: number) {
  const path = `/proc/${pid}`;
  const ticks = () => {
    const stat = readFileSync(`${path}/stat`, 'utf8');
    const fields = stat.slice(stat.lastIndexOf(')') + 2).split(' ');
    return Number(fields[11]) + Number(fields[12]);
  };
  const status = () => {
    const text = readFileSync(`${path}/status`, 'utf8');
    const rssKiB = memoryKiB(text, 'VmRSS');
    return { rssKiB, peakKiB: Math.max(rssKiB, memoryKiB(text, 'VmHWM')) };
  };
  // smaps_rollup totals the actual resident pages. Sample only after the
  // timed workload, when no request can leave temporary allocations in flight.
  const idleRss = async () => {
    await delay(350);
    const samples = [];
    for (let i = 0; i < 5; i++) {
      samples.push(memoryKiB(readFileSync(`${path}/smaps_rollup`, 'utf8'), 'Rss'));
      if (i < 4) await delay(75);
    }
    samples.sort((a, b) => a - b);
    return { steadyRssKiB: samples[2], idleRssRangeKiB: [samples[0], samples[4]] };
  };
  return { ticks, status, idleRss };
}

function memoryKiB(text: string, field: string) {
  const match = new RegExp(`^${field}:\\s+(\\d+)\\s+kB$`, 'm').exec(text);
  assert.ok(match, `missing /proc field ${field}`);
  return Number(match[1]);
}

const clockTicksPerSecond = Number(execFileSync('getconf', ['CLK_TCK'], { encoding: 'utf8' }).trim());
assert.ok(Number.isInteger(clockTicksPerSecond) && clockTicksPerSecond > 0);
const cpuMs = (ticks: number) => 1000 * ticks / clockTicksPerSecond;

async function run(binary: string | undefined, url: string) {
  return withBuilder(binary, url, identityConfig(), async (client, pid) => {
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
    const send = () => ask('vector_build_send_apex', {changeAddress:address,recipientAddress:supplierEnterprise,amount:2.05});
    const accept = (changeAddress=address) => ask('vector_build_marketplace_accept', {changeAddress,escrow_ref:ESCROW_REF});
    const listing = await read();
    assert.match(listing, /Total: 3 UTxO\(s\)/); assert.match(listing, /10\.000000 AP3X \+ 1 token\(s\)/);
    const refused = await accept(supplierEnterprise);
    assert.match(refused, /^Failed to build accept: This escrow was posted by another key; you are not the buyer/);
    const accepted = await checkAccept(await accept());
    console.log(binary ? 'Go' : 'TypeScript', accepted);
    const proc = processSample(pid);
    const headings = {read:'# UTxOs for',burst:'# UTxOs for',transfer:'# Unsigned Transaction Built',accept:'# Unsigned Accept Built'};
    const groups=[];
    for (const [kind,count,parallel,op] of [['read',60,1,read],['burst',48,6,read],['transfer',24,1,send],['accept',10,1,()=>accept()]] as const) {
      const samples: number[] = [];
      const start = proc.ticks();
      for (let i=0;i<count;i+=parallel) await Promise.all(Array.from({length:parallel},async()=>{
        const t=performance.now(); const response=await op(); samples.push(performance.now()-t);
        assert.ok(response.startsWith(headings[kind]),response.slice(0,300));
      }));
      samples.sort((x,y)=>x-y);
      const cpuTicks = proc.ticks() - start;
      const metric = { kind, count, parallel, ...proc.status(), cpuTicks, cpu_ms: cpuMs(cpuTicks),
        p50_ms: samples[Math.ceil(.50*count)-1], p95_ms: samples[Math.ceil(.95*count)-1] };
      groups.push(metric);
      console.log(JSON.stringify(metric));
    }
    const cpuTicks = groups.reduce((total, g) => total + g.cpuTicks, 0);
    const calls = groups.reduce((total, g) => total + g.count, 0);
    const peakGroupCpuTicks = Math.max(...groups.map(g => g.cpuTicks));
    const idle = await proc.idleRss();
    const peakRssKiB = Math.max(...groups.map(g => g.peakKiB), proc.status().peakKiB, idle.idleRssRangeKiB[1]);
    console.log(JSON.stringify({ summary: binary ? 'Go' : 'TypeScript', ...idle, peakRssKiB,
      cpuTicks, cpu_ms: cpuMs(cpuTicks), cpuPerCall_ms: cpuMs(cpuTicks) / calls, peakGroupCpu_ms: cpuMs(peakGroupCpuTicks) }));
    return { groups, cpuTicks, steadyRssKiB: idle.steadyRssKiB, result: { listing, refused, refund: accepted.refund, script: accepted.script } };
  });
}
try {
  const url = `http://127.0.0.1:${await listen(upstream)}`;
  const baseline = await run(undefined,url);
  if (process.argv[2]) {
    const go=await run(process.argv[2],url);
    assert.deepEqual(go.result,baseline.result);
    // Use a quiet, matched host for review. Shared CI records the timings
    // but never decides a release from a contended worker.
    if (process.argv.includes('--gate')) {
      for (const [i,before] of baseline.groups.entries()) {
        const after=go.groups[i];
        assert.equal(after.count,before.count);
        assert.ok(after.p95_ms<=before.p95_ms,`${after.kind} p95 increased from ${before.p95_ms} to ${after.p95_ms} ms`);
      }
      assert.ok(go.cpuTicks<baseline.cpuTicks,'CPU time per completed call did not fall');
      assert.ok(go.steadyRssKiB < baseline.steadyRssKiB, 'steady resident memory did not fall');
      console.log('Release comparison passed: no p95 regression, lower CPU and resident memory.');
    }
  }
} finally { upstream.close(); }
