// Offline compatibility gate for the two actual HTTP servers. All endpoint
// settings are loopback. No environment, buyer traffic or keys are imported.
import assert from 'node:assert/strict';
import { createServer } from 'node:http';
import { mkdtempSync, readFileSync, rmSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join, resolve } from 'node:path';
import { CML, SLOT_CONFIG_NETWORK, credentialToAddress, type Provider, type UTxO } from '@lucid-evolution/lucid';
import type { Client } from '@modelcontextprotocol/sdk/client/index.js';
import { SNAPSHOT, baseArguments } from '../../packages/builder/test/fixtures/size-limits-world.ts';
import { FIXTURE_TOKEN_UNIT, FIXTURE_UTXOS, FOREIGN_ADDRESS } from '../../packages/builder/test/fixtures/fixture-provider.ts';
import { CONFIG_UTXO, CONTROLLER, DAY, DEPLOYMENT, LISTED, PARTY_KEY, REF_UTXOS } from '../../packages/builder/test/fixtures/identity-world.ts';
import { ADVERT_REF, AGENT_DID, DELEGATION_ID, PAYLOAD, VAULT_TX, advertUtxo, agentRecord, chainFake, delegateRecord, delegation, delegationUtxo, listedRow, liveVault, vaultUtxo } from '../../packages/builder/test/fixtures/escrow-identity.fixture.ts';
import { AGENT_RECORDS, CROSS_REFS_UTXO, GOV, GOV_REF_UTXOS, PROPOSER_ID, headUtxo, paramsUtxo } from '../../packages/builder/test/fixtures/gov-world.ts';
import * as jury from '../../packages/builder/test/fixtures/jury-world.ts';
import * as stake from '../../packages/builder/test/fixtures/reputation-world.ts';
import { MAINNET_VALUES } from '../../packages/builder/test/fixtures/ledger-read-world.ts';
import { plutusAddressToBech32 } from '../../packages/builder/src/vector/identity-codec.ts';
import { GOV_ENV, GOV_REF_ENV } from '../../packages/builder/src/vector/gov-deployment.ts';
import { identifierFromSeed } from '../../packages/builder/src/vector/identity-chain.ts';
import { decodeIdentityEscrowDatum } from '../../packages/builder/src/vector/marketplace-datum.ts';
import { uplcEvaluatingProvider } from '../../packages/builder/test/fixtures/uplc-node.fixture.ts';
import { decodeTransaction, type DecodedTx } from '../../packages/signer/test/reference/decode.ts';
import { deriveProposalTokenName, deriveCritiqueTokenName } from '../../packages/builder/src/vector/gov-codec.ts';
import { txHashOfUri } from '../../packages/builder/src/vector/jury-document.ts';
import { evaluate } from '../../packages/signer/test/reference/policy.ts';
import { SignerProof } from './signer-proof.mts';
import { identityConfig, listen, params, toNode, withBuilder } from './offline.mts';
import { verifyBuild, type BuildPolicyProof } from './proof.mts';
import { govCases } from './gov-cases.mts';
import { authorityCases } from './authority-cases.mts';
import { identityCases } from './identity-cases.mts';
import { marketCases } from './market-cases.mts';
import { mainnetCases } from './mainnet-cases.mts';

const zero = 1756485600000;
SLOT_CONFIG_NETWORK.Mainnet = { zeroTime: zero, zeroSlot: 0, slotLength: 1000 };
const signer = CML.PrivateKey.generate_ed25519();
const signerHash = signer.to_public().hash().to_hex();
const changeAddress = credentialToAddress('Mainnet', { type:'Key', hash:signerHash });
const wallet = FIXTURE_UTXOS.map(u => ({...u, address:changeAddress}));
const owner = {type:'PrincipalKey' as const, hash:signerHash, organisation:null};
const now = Date.now();
const state: UTxO[] = [...wallet, ...REF_UTXOS, CONFIG_UTXO, agentRecord(), delegateRecord(), advertUtxo(),
  delegationUtxo(delegation({delegator:owner,notBefore:now-DAY,notAfter:now+30*DAY})),vaultUtxo(liveVault({owner})),
  ...GOV_REF_UTXOS, ...AGENT_RECORDS, paramsUtxo(), CROSS_REFS_UTXO, {...headUtxo(),txHash:'ef'.repeat(32)}];
assert.equal(new Set(state.map(u=>`${u.txHash}#${u.outputIndex}`)).size,state.length,'ambiguous fixture outputs');
const env = identityConfig();
for (const [key, variable] of Object.entries(GOV_ENV)) env[variable] = GOV[key as keyof typeof GOV_ENV];
for (const [key, variable] of Object.entries(GOV_REF_ENV)) {
  const ref = GOV.refs[key as keyof typeof GOV_REF_ENV]!;
  env[variable] = `${ref.txHash}#${ref.outputIndex}`;
}
const koios = chainFake({live:state,listed:[listedRow()]});
const network: {slot?: number; koios?: typeof fetch} = {};
const spentOutputs: UTxO[] = [];
const phaseTwo: Provider = uplcEvaluatingProvider(state,0);
const submissions: string[] = [];
let failSubmit = false;
const upstream = createServer(async (req,res) => {
  const chunks: Buffer[] = [];
  for await (const b of req) chunks.push(b);
  const bytes = Buffer.concat(chunks);
  const url = new URL(req.url!, 'http://localhost');
  const respond = (value:unknown, status=200) => {res.writeHead(status,{'content-type':'application/json'});res.end(JSON.stringify(value));};
  if (url.pathname === '/submit') {
    assert.equal(req.headers['content-type'],'application/cbor');
    submissions.push(bytes.toString('hex'));
    if (failSubmit) return respond('BadInputsUTxO',400);
    return respond(decodeTransaction(bytes.toString('hex')).txHashHex);
  }
  const body = bytes.toString('utf8');
  if (url.pathname.endsWith('/tx_status')) return respond([{tx_hash: JSON.parse(body)._tx_hashes[0],num_confirmations:2}]);
  if (url.pathname.endsWith('/asset_utxos') || url.pathname.endsWith('/address_txs')) return respond([]);
  if (url.pathname.endsWith('/capabilities')) return respond([{capability_id:listedRow().capability_id,supplier_count:1}]);
  if (url.pathname.startsWith('/1.0/identifiers/')) return respond({didResolutionMetadata:{error:'notFound'},didDocument:null,didDocumentMetadata:{}},404);
  if (url.pathname !== '/') {
    const f = await (network.koios ?? koios.f)(url.href, {body});
    res.writeHead(f.status,{'content-type':'application/json'});res.end(await f.text());return;
  }
  const {id,method,params:args} = JSON.parse(body);
  let result: unknown;
  switch (method) {
    case 'queryNetwork/startTime': result = new Date(zero).toISOString();break;
    case 'queryNetwork/tip': result = {slot:network.slot ?? Math.floor((now-zero)/1000),id:'ab'.repeat(32)};break;
    case 'queryNetwork/blockHeight': result = 8000000;break;
    case 'queryLedgerState/protocolParameters': result = params;break;
    case 'queryLedgerState/utxo': result = state.filter(u => args.addresses?.includes(u.address) ||
      args.outputReferences?.some((r: any)=> r.transaction.id === u.txHash && r.index === u.outputIndex)).map(toNode);break;
    case 'queryLedgerState/rewardAccountSummaries': result = [{credential:args.scripts[0],rewards:{ada:{lovelace:5000}}}];break;
    case 'evaluateTransaction': {
      const tx = args.transaction.cbor;
      const rows = await phaseTwo.evaluateTx(tx,state);
      result = rows.map(r => ({validator:{purpose:r.redeemer_tag,index:r.redeemer_index},budget:{memory:r.ex_units.mem,cpu:r.ex_units.steps}}));break;
    }
    default: throw Error(`Unexpected RPC ${method}`);
  }
  respond({jsonrpc:'2.0',id,result});
});

// The first-party clients require this exact heading and raw hex fence, and
// parse the final JSON fence separately. The signer also checks byte identity.
const contract=JSON.parse(readFileSync(new URL('../contract/behavior.json',import.meta.url),'utf8'));
assert.equal(contract.version,1);
const fixtureKeys = new Map(Array.from({length:50},(_,i)=>{
  const n = i+1;
  const key=CML.PrivateKey.from_normal_bytes(Buffer.alloc(32,n));
  return [key.to_public().hash().to_hex(),key] as const;
}));
fixtureKeys.set(signerHash, signer);
const publicKey = Buffer.from(signer.to_public().to_raw_bytes()).toString('hex');
const exercised = new Set<string>();
const policies = new Map<string, BuildPolicyProof>();
function checkFields(value:Record<string,unknown>,fields:Record<string,string>){
  for(const [name,type] of Object.entries(fields)) {
    assert.equal(Array.isArray(value[name])?'array':typeof value[name],type,name);
  }
}

// A successful transaction removes all spending inputs. Reference inputs and
// collateral that was not spent remain available to the next step.
function apply(hex: string) {
  const spent = stake.spentBy(hex);
  for (const u of state) if (spent.has(`${u.txHash}#${u.outputIndex}`)) spentOutputs.push(u);
  const surviving = state.filter(u => !spent.has(`${u.txHash}#${u.outputIndex}`));
  assert.equal(state.length-surviving.length, spent.size, 'step consumes an unavailable input');
  const outputs = stake.outputsOf(hex);
  state.splice(0, state.length, ...surviving, ...outputs);
  return outputs;
}

export interface Build {
  hex: string;
  decoded: DecodedTx;
  body: CML.TransactionBody;
  facts: Record<string, any>;
  signed: string;
}

export interface Scenarios {
  state: UTxO[];
  readonly wallet: UTxO[];
  changeAddress: string;
  signerHash: string;
  now: number;
  network: typeof network;
  build(tool: string, args: Record<string, unknown>, variant?: string): Promise<Build>;
  apply(hex: string): UTxO[];
}

async function isolated(s: Scenarios, run: (s: Scenarios) => Promise<void>) {
  const before = state.slice();
  const previous = spentOutputs.length;
  try {
    await run(s);
  } finally {
    state.splice(0, state.length, ...before);
    spentOutputs.length = previous;
    delete network.slot;
    delete network.koios;
  }
}

// Preserve structure and primitive types, including nulls, nested fields and
// all decimal amounts. Hashes of new bodies and wall-clock values can differ.
function comparableFacts(value: unknown, refs: Map<string,string>, field = ''): unknown {
  if (Array.isArray(value)) return value.map(item => comparableFacts(item,refs,field));
  if (value !== null && typeof value === 'object') {
    return Object.fromEntries(Object.entries(value).map(([key,item]) => [key,comparableFacts(item,refs,key)]));
  }
  if (typeof value === 'number' && (Math.abs(value) >= 1e12 || field === 'seconds_left')) return { number:field };
  if (typeof value === 'string') {
    if (field === 'fee') return { decimal:field };
    if (value.startsWith('vector-tx:')) {
      const hash = txHashOfUri(value)!;
      if (refs.has(hash)) return 'vector-tx:' + refs.get(hash);
    }
    const ref = refs.get(value.slice(0,64));
    if (ref) return ref + value.slice(64);
  }
  return value;
}

async function extract(tool: string, text: string, address: string, key: string) {
  const hex = /^\n```\n([0-9a-f]+)\n```/.exec(text.split(contract.unsigned.heading)[1]??'')?.[1];
  assert.ok(hex, text.slice(0,650));
  const fence = text.lastIndexOf('```json\n');
  const legacy = tool === 'deregister_agent';
  assert.equal(fence < 0, legacy, `unexpected JSON fence on ${tool}`);
  const facts = legacy ? {} : JSON.parse(text.slice(fence+8,text.lastIndexOf('\n```')));
  const verified = {...facts};
  // The legacy registry predates response fences. Escrow Accept and Reclaim
  // state the fee in Markdown only. Check it against the actual signed body.
  if (legacy || tool === 'marketplace_accept' || tool === 'marketplace_reclaim') {
    const tx = decodeTransaction(hex);
    assert.ok(text.includes(`**Estimated ${legacy ? 'F' : 'f'}ee:** ${(Number(tx.fee)/1e6).toFixed(6)}`));
    verified.fee = tx.fee.toString();
    if (legacy) verified.tx_hash = tx.txHashHex;
  }
  if (legacy || tool === 'marketplace_post_advert') {
    assert.equal(address,changeAddress);
    verified.required_signers = [{key_hash:signerHash,roles:['wallet']}];
  }
  checkFields(verified,contract.unsigned.fields);
  for (const row of verified.required_signers) checkFields(row,contract.unsigned.signer);
  const reference = policies.get(key);
  const checked = await verifyBuild(hex, verified, state, address, fixtureKeys, zero, spentOutputs, {key,reference});
  // Resolve inputs before the scenario advances its loopback ledger.
  await signerProof.check(checked, fixtureKeys, `${reference ? 'Go' : 'TypeScript'} builder ${key}`);
  if (!reference) policies.set(key,checked.policy);
  return {...checked, facts};
}

function suite(client:Client) {
  const results = new Map<string,unknown>();
  const refs = new Map<string,string>();
  async function call(name:string,args:Record<string,unknown>,isError=false) {
    const answer=await client.callTool({name,arguments:args});
    const blocks=answer.content as Array<{type:string,text:string}>;
    assert.equal(blocks.length,1);assert.equal(blocks[0].type,'text');
    const {text}=blocks[0];assert.equal(answer.isError===true,isError,`${name}: ${text.slice(0,240)}`);
    return text;
  }
  async function build(tool:string,args:Record<string,unknown>,variant=''){
    const name=`vector_build_${tool}`;
    const text=await call(name,{changeAddress,...args});
    try {
      const key=`${name}:built${variant}`;
      assert.ok(!results.has(key),`duplicate build case: ${key}`);
      const b = await extract(tool,text,String(args.changeAddress ?? changeAddress),key);
      const {cost} = b;
      if(process.env.VECTOR_COMPARE_COSTS)console.log(JSON.stringify({key,...cost,collateral:String(b.body.total_collateral()??0)}));
      refs.set(b.decoded.txHashHex,key);
      if (tool === 'document_publish') assert.equal(txHashOfUri(b.facts.uri),b.decoded.txHashHex);
      if (tool === 'self_improvement_proposal_lock' || tool === 'self_improvement_critique') {
        const derive = tool === 'self_improvement_proposal_lock' ? deriveProposalTokenName : deriveCritiqueTokenName;
        refs.set(derive(b.decoded.txHashHex,b.facts.lock_output_index),key+':token');
      }
      results.set(key,{heading:text.split('\n')[0],facts:comparableFacts(b.facts,refs),effects:b.effects});
      exercised.add(name);
      return b;
    } catch(e){console.error(`Failed ${name}`);throw e;}
  }
  return {call,build,results,apply,state,network,changeAddress,signerHash,now,
    get wallet() { return state.filter(u => u.address === changeAddress); }};
}

async function exercise(client:Client,_pid:number,base:string) {
  const s = suite(client);
  const {call,build,results} = s;
  const inventory = (await client.listTools()).tools;
  assert.equal(inventory.length,87);
  assert.deepEqual(Object.fromEntries(inventory.map(({name,description,inputSchema})=>[name,{description,inputSchema}])),SNAPSHOT);
  assert.equal((await fetch(base+'/metrics')).status,404);
  assert.equal((await fetch(base+'/readyz')).status,404);
  // Invalid inputs must stop before an external call or a quota charge.
  for(const [name,{inputSchema}] of Object.entries(SNAPSHOT)) {
    const keys=Object.keys(inputSchema.properties??{});
    if (!keys.length) continue;
    const args=inputSchema.required?.length ? {} : {[keys[0]]:[]};
    results.set('schema:'+name,await call(name,args,true));
  }
  for(const vector of contract.calls) {
    assert.equal(await call(vector.name,vector.arguments,vector.isError),vector.text);
  }
  results.set('utf16',await call('vector_build_identity_register',{name:'x'.repeat(63)+'\u{10437}',valid_minutes:1.5},true));
  for(const [name,args] of Object.entries({
    vector_get_balance:{address:changeAddress},vector_get_utxos:{address:changeAddress},
    vector_marketplace_list_capabilities:{},vector_marketplace_list_suppliers:{},
    vector_marketplace_get_supplier:{advert_ref:ADVERT_REF},vector_resolve_did:{did:AGENT_DID},
    vector_get_transaction_history:{address:changeAddress},vector_get_agent_profile:{agent_id:AGENT_DID},
    vector_discover_agents:{},
    vector_build_identity_update:{changeAddress,did:AGENT_DID},
    vector_build_identity_recovery_complete:{changeAddress,did:AGENT_DID},
    vector_build_vault_close:{changeAddress,vault_refs:['fb'.repeat(32)+'#0']},
    vector_build_marketplace_post_advert:{...baseArguments('vector_build_marketplace_post_advert',undefined,{txCbor:''}),changeAddress},
  })) {
    const text=await call(name,args);
    const fence=text.lastIndexOf('```json\n');
    results.set(name,fence<0?text:[text.slice(0,fence),JSON.parse(text.slice(fence+8,text.lastIndexOf('\n```')))]);
  }
  const multi=await build('transaction',{outputs:[{address:FOREIGN_ADDRESS,lovelace:3000000,assets:{[FIXTURE_TOKEN_UNIT]:'17'}}],metadata:JSON.stringify({msg:['group payment']})});
  const {decoded}=multi;
  assert.deepEqual(decoded.outputs[0],{address:FOREIGN_ADDRESS,lovelace:3000000n,assets:[{unit:FIXTURE_TOKEN_UNIT,quantity:17n}]});
  assert.ok(decoded.outputs.slice(1).every(o=>o.address===changeAddress));
  assert.equal(decoded.outputs.flatMap(o=>o.assets).reduce((n,a)=>n+a.quantity,0n),500n);
  const input=decoded.inputs.reduce((n,i)=>n+wallet.find(w=>w.txHash===i.txHash&&w.outputIndex===i.index)!.assets.lovelace,0n);
  assert.equal(decoded.outputs.reduce((n,o)=>n+o.lovelace,decoded.fee),input);
  assert.ok(multi.body.auxiliary_data_hash());
  results.set('metadata',multi.body.auxiliary_data_hash()!.to_hex());
  const dry=await call('vector_dry_run',{txCbor:multi.hex});
  assert.match(dry,/^# Dry Run Result\n\nValid: Yes/);
  assert.ok(dry.includes(`(${decoded.fee} lovelace)`));
  await build('send_apex',{recipientAddress:FOREIGN_ADDRESS,amount:2.05});
  const tiny = await build('send_apex',{recipientAddress:FOREIGN_ADDRESS,amount:0.85},':minimum');
  assert.equal(tiny.decoded.outputs[0].lovelace,850000n);
  await build('send_tokens',{recipientAddress:FOREIGN_ADDRESS,amount:'17',policyId:FIXTURE_TOKEN_UNIT.slice(0,56),assetName:'TestToken'});
  await build('deploy_contract',{scriptType:'PlutusV2',scriptCbor:'49480100002221200101'});
  await build('interact_contract',{action:'lock',scriptType:'PlutusV2',scriptCbor:'49480100002221200101',datum:'d87980'});
  await build('document_publish',{type:'claim',text:'{"claim":"charged once"}'});
  for(const cap of [3000000n,4000000n]){
    const decision=evaluate(decoded,[changeAddress],{perTxLovelace:cap,dailyLovelace:10000000n},0n);
    assert.equal(decision.allowed,cap===4000000n);
  }
  const before=submissions.length;
  const submit=await call('vector_submit_transaction',{signedTxCbor:multi.signed});
  assert.ok(submit.includes(`Transaction Hash: ${decoded.txHashHex}`));
  const waited=await call('vector_await_transaction',{txHash:decoded.txHashHex,timeoutSeconds:1});
  assert.ok(waited.startsWith('# Transaction Confirmed'),waited);
  failSubmit=true;
  try {results.set('rejected',await call('vector_submit_transaction',{signedTxCbor:multi.signed}));}
  finally {failSubmit=false;}
  assert.deepEqual(submissions.slice(before),[multi.signed,multi.signed],'each explicit submit sends its exact bytes once');
  const registration=await build('identity_register',{controller:CONTROLLER.publicKey,name:'Tool Agent',keys:[{key:LISTED.publicKey,purposes:['authentication','transaction']}],parties:[{role:'Accountable',signer:'controller'},{role:'Provider',signer:PARTY_KEY.keyHash}]});
  assert.equal(registration.facts.did,`did:vector:${identifierFromSeed(wallet[0])}`);
  await build('identity_update',{did:AGENT_DID,name:'Updated'});
  const consent=await build('identity_update',{did:AGENT_DID,add_parties:[{role:'Responsible',signer:'module1'}]},':consent');
  assert.equal(consent.decoded.withdrawals[0].lovelace,5000n);
  await build('attestation_attest',{subject:AGENT_DID,issuer:LISTED.publicKey,att_type:'identity',digest:'cd'.repeat(32),issued_at:Math.floor(now/1000)*1000+1800000});
  await build('vault_open',{delegation:DELEGATION_ID,amount:40});
  const post=await build('marketplace_post_escrow',{advert_ref:ADVERT_REF,payload:PAYLOAD});
  const pay=await build('vault_pay',{vault_ref:`${VAULT_TX}#0`,advert_ref:ADVERT_REF,payload:PAYLOAD});
  const payload = 'truncated \ud800 message';
  const explicit = await build('marketplace_post_escrow',{advert_ref:ADVERT_REF,payload,deliver_by_ms:now+600000},':deadline');
  const vault = await build('vault_pay',{vault_ref:`${VAULT_TX}#0`,advert_ref:ADVERT_REF,payload,valid_minutes:5},':minutes');
  assert.equal(explicit.facts.payload,payload);
  assert.equal(explicit.facts.prompt_hash,vault.facts.prompt_hash);
  const deadline = (b: Build) => decodeIdentityEscrowDatum(b.body.outputs().get(0).datum()!.as_datum()!.to_cbor_hex()).deliver_by;
  assert.equal(deadline(explicit),now+600000);
  assert.equal(explicit.facts.deliver_by,deadline(explicit));
  assert.equal(vault.body.ttl()! - vault.body.validity_interval_start()!,360n); // one minute early plus five minutes to sign
  assert.equal(deadline(vault),vault.facts.valid_to+240000);
  for(const job of [post,pay]){
    assert.equal(job.facts.escrow_ref,`${job.decoded.txHashHex}#0`);
    assert.equal(job.decoded.outputs[0].address,DEPLOYMENT.escrow.address);
    const datum=decodeIdentityEscrowDatum(job.body.outputs().get(0).datum()!.as_datum()!.to_cbor_hex());
    results.set(job===post?'escrow':'vault escrow',[datum.buyer_pkh,datum.supplier_pkh,datum.agent_id,datum.prompt_hash,datum.request_spec_hash,datum.refund,job.decoded.outputs[0].lovelace]);
  }
  assert.equal(pay.decoded.outputs[1].address,DEPLOYMENT.vault.address);
  assert.equal(pay.decoded.outputs[0].lovelace+pay.decoded.outputs[1].lovelace,100000000n);
  for (const run of [identityCases,authorityCases,marketCases,govCases]) await isolated(s, run);
  await isolated(s, async () => {
    const lock=await build('self_improvement_proposal_lock',{agentDid:PROPOSER_ID,credentialKeyHash:CONTROLLER.keyHash,proposalType:'GeneralSuggestion',stakeApex:25,proposalHash:'ab'.repeat(32),storageUri:'ipfs://proposal'});
    assert.equal(lock.facts.step,1);
    const index=lock.facts.lock_output_index;
    assert.ok(apply(lock.hex)[index].datum);
    const proposal=await build('self_improvement_proposal_spend',{agentDid:PROPOSER_ID,lockTxHash:lock.facts.tx_hash,lockOutputIndex:index});
    assert.equal(proposal.decoded.mintedAssetCount,2);
  });
  return results;
}

// These scripts require the mainnet identity policy. Use public scripts
// and synthetic records. Never read the deployment from a live service.
async function mainnet(client:Client) {
  const s = suite(client);
  const {build,results} = s;
  const claim=await build('module1_claim',{agent:jury.CLAIMER_ID,claim_uri:'https://example.org/c',claim_hash:'ab'.repeat(32),claim_type:'certification',stake:50});
  const challenge=await build('module1_challenge',{agent:jury.AUDITOR_ID,claim:jury.CLAIM_TOKEN,evidence_uri:'https://example.org/e',evidence_hash:'cd'.repeat(32),stake:50});
  for (const b of [claim,challenge]) assert.equal(b.facts.stake_lovelace,'50000000');
  const juror=await build('jury_register',{agent:jury.JUROR_ID,prompt_text:'{"type":"vector-jury-prompt/1"}'});
  for(const [field,b] of [['claim_token',claim],['challenge_token',challenge],['juror_token',juror]] as const){
    const first=b.decoded.inputs[0];
    assert.equal(b.facts.seed,`${first.txHash}#${first.index}`);
    results.set(field,[b.facts.seed,b.facts[field]]);
  }
  assert.equal(challenge.facts.seed,'cc'.repeat(32)+'#0');
  await isolated(s, async () => {
    const open=await build('reputation_stake_open',{did:stake.AGENT_ID,capabilities:stake.CAPABILITIES.slice(0,2),amount:12});
    const opening=apply(open.hex).find(o=>`${o.txHash}#${o.outputIndex}`===open.facts.opening_ref);
    assert.ok(opening);
    const created=await build('reputation_stake',open.facts.step_2);
    assert.equal(created.decoded.mintedAssetCount,1);
    apply(created.hex);
    await mainnetCases(s);
  });
  return results;
}

function moduleEnvironment(dir:string) {
  assert.equal(jury.JURY_STAND_IN,false);
  const {params:p,ref}=jury.JURY;
  const manifest=join(dir,'jury.json');
  writeFileSync(manifest,JSON.stringify({
    format:'vector-module1-jury-deployment/1',network:'mainnet',params:{
      identity_hash:p.identityHash,m1_claim:p.m1Claim,m1_challenge:p.m1Challenge,treasury:plutusAddressToBech32(p.treasury),
      bond_min:Number(p.bondMin),slash:Number(p.slash),juror_floor:Number(p.jurorFloor),eligibility_delay:p.eligibilityDelay,
      exit_notice:p.exitNotice,commit_window:p.commitWindow,reveal_window:p.revealWindow,resolve_margin:p.resolveMargin,
      claim_period:p.claimPeriod,quorum:p.quorum,majority_num:p.majorityNum,majority_den:p.majorityDen,
    },params_cbor:jury.JURY.paramsCbor,script_hash:jury.JURY.hash,address:jury.JURY.address,reference_script:`${ref.txHash}#${ref.outputIndex}`,
  }));
  return {VECTOR_IDENTITY_LEGACY_ROOT:MAINNET_VALUES.legacyRoot,
    VECTOR_IDENTITY_CONFIG_SEED:`${MAINNET_VALUES.configSeed.txHash}#${MAINNET_VALUES.configSeed.outputIndex}`,
    VECTOR_IDENTITY_POLICY_ID:MAINNET_VALUES.identity,
    VECTOR_MODULE1_MANIFEST:resolve('packages/builder/test/fixtures/module1-mainnet-manifest.json'),VECTOR_JURY_MANIFESTS:manifest};
}

// With no identity, governance or jury settings, the same schemas stay
// discoverable. Compare all deployment-dependent refusals, including tips.
async function unconfigured(client:Client) {
  const {call,results}=suite(client);
  assert.equal((await client.listTools()).tools.length,87);
  for(const name of Object.keys(SNAPSHOT)){
    if(!/^vector_(?:build_(?:identity_|attestation_|delegation_|vault_|jury_|module1_|reputation_|self_improvement_|marketplace_advert_)|get_(?:attestation|delegation|vault|jury|reputation)|check_|list_attestations)/.test(name)) continue;
    const args=baseArguments(name,undefined,{txCbor:''});
    if('changeAddress' in args)args.changeAddress=changeAddress;
    if(name==='vector_build_module1_claim')args.claim_hash='ab'.repeat(32);
    if(name==='vector_build_module1_challenge')args.evidence_hash='ab'.repeat(32);
    const text=await call(name,args);
    assert.doesNotMatch(text,/\*\*Unsigned TX CBOR:/);
    results.set(name,text);
  }
  return results;
}

const dir=mkdtempSync(join(tmpdir(),'vector-manifests-'));
const signerProof = new SignerProof(dir);
try {
  const url=`http://127.0.0.1:${await listen(upstream)}`;
  signerProof.endpoint = url;
  async function compare(config:Record<string,string>,run:typeof exercise) {
    policies.clear();
    const ts=await withBuilder(undefined,url,config,run);
    console.log(`TypeScript: ${ts.size} ${run.name} results`);
    if (process.argv[2]) {
      const go=await withBuilder(process.argv[2],url,config,run);
      assert.deepEqual([...go.keys()].sort(),[...ts.keys()].sort());
      const failures=[];
      for(const [key,want] of ts){
        try {assert.deepEqual(go.get(key),want);}
        catch(e){failures.push(`${key}: ${String(e).slice(0,1000)}`);}
      }
      assert.equal(failures.length,0,failures.join('\n'));
      console.log(`Go: ${go.size} ${run.name} results match`);
    }
  }
  await compare(env,exercise);
  await compare({},unconfigured);
  state.splice(0,state.length,...jury.WALLET_UTXOS.map(u=>({...u,address:changeAddress})),...jury.MODULE1_UTXOS,jury.JURY_REF_UTXO,
    ...[jury.CLAIMER_ID,jury.AUDITOR_ID,jury.JUROR_ID].map(id=>jury.recordUtxo(id,jury.agentRecord({},publicKey))),
    jury.claimUtxo(jury.CLAIM_TOKEN,{submittedAt:now-3600000}),stake.recordOutput(stake.AGENT_ID,stake.agentRecord({},publicKey)),
    stake.REPUTATION_REF_UTXO,stake.PARAMS_UTXO,stake.CROSS_REFS_UTXO);
  await compare(moduleEnvironment(dir),mainnet);
  assert.deepEqual([...exercised].sort(), Object.keys(SNAPSHOT).filter(n=>n.startsWith('vector_build_')).sort());
  const { paths, signatures, refusals, invalidCaps, unknownCollateral, higherBound } = signerProof.counts;
  console.log(`${exercised.size} distinct builders completed with signed ledger checks`);
  const scope = process.argv[2] ? 'both builders' : 'TypeScript builder only';
  console.log(`Go signer (${scope}): ${signatures} byte-equal signature checks across ${paths} signer/mode paths.`);
  console.log(`${signatures + refusals} spend decisions: ${signatures} allowed and ${refusals} refused. ${invalidCaps} negative-cap startup refusals.`);
  console.log(`Additional refusals against 3.0.1: ${unknownCollateral} for unknown collateral and ${higherBound} for a higher bound.`);
} finally {
  upstream.close();
  rmSync(dir,{recursive:true,force:true});
}
