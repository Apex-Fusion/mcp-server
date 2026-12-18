import assert from 'node:assert/strict';
import { CML, type UTxO } from '@lucid-evolution/lucid';
import { HIRE_ACTION } from '../../packages/builder/src/vector/delegation-build.ts';
import { identifierFromSeed } from '../../packages/builder/src/vector/identity-chain.ts';
import { decodeAttestationDatum, decodeDelegationDatum, encodeAttestationDatum, utf8Hex, type AttestationDatum } from '../../packages/builder/src/vector/identity-codec.ts';
import { DELEGATE_DID, DELEGATE_ID, DELEGATE_KEY, ESCROW, PRINCIPAL_KEY, delegateRecord } from '../../packages/builder/test/fixtures/cosign-world.ts';
import { AGENT_ID, DELEGATION_ID, delegation, delegationUtxo, liveVault, vaultUtxo } from '../../packages/builder/test/fixtures/escrow-identity.fixture.ts';
import { CONTROLLER, DAY, DEPLOYMENT, LISTED, testKey } from '../../packages/builder/test/fixtures/identity-world.ts';
import type { Build as Built, Scenarios } from './parity.mts';

const ref = (u: UTxO) => `${u.txHash}#${u.outputIndex}`;
const spends = (b: Built, u: UTxO) => b.decoded.inputs.some(i => i.txHash === u.txHash && i.index === u.outputIndex);

function signers(b: Built, ...expected: string[]) {
  const list = b.body.required_signers();
  assert.ok(list);
  assert.deepEqual(Array.from({ length: list.len() }, (_, i) => list.get(i).to_hex()).sort(), expected.sort());
}

function mint(b: Built, policy: string, id: string, quantity: bigint) {
  assert.equal(b.body.mint()?.get_assets(CML.ScriptHash.from_hex(policy))?.get(CML.AssetName.from_hex(id)), quantity);
}

function applyOutput(s: Scenarios, b: Built, index: number, address: string, unit: string) {
  const out = s.apply(b.hex).find(u => u.outputIndex === index);
  assert.ok(out?.datum && out.address === address, 'the reported output must hold an inline datum at the contract');
  assert.equal(out.assets[unit], 1n);
  return out;
}

function payout(s: Scenarios, b: Built, ...released: UTxO[]) {
  for (const u of released) assert.ok(spends(b, u), `did not release ${ref(u)}`);
  assert.ok(b.decoded.outputs.every(o => o.address === s.changeAddress));
  const walletIn = s.state.reduce((total, u) => u.address === s.changeAddress && spends(b, u) ? total + u.assets.lovelace : total, 0n);
  const walletOut = b.decoded.outputs.reduce((total, o) => total + o.lovelace, 0n);
  assert.equal(walletOut + b.decoded.fee - walletIn, released.reduce((total, u) => total + u.assets.lovelace, 0n));
}

const attestation = DEPLOYMENT.attestation;
function attestationUtxo(id: string, outputIndex: number, datum: AttestationDatum): UTxO {
  return { txHash: 'aa'.repeat(32), outputIndex, address: attestation.address,
    assets: { lovelace: 6_000_000n, [attestation.hash + id]: 1n }, datum: encodeAttestationDatum(datum) };
}

function keptAttestation(s: Scenarios, b: Built, input: UTxO, id: string, expected: AttestationDatum) {
  assert.ok(spends(b, input), 'the attestation update must spend the preceding output');
  assert.equal(b.facts.attestation, id);
  const out = applyOutput(s, b, b.facts.attestation_output_index, attestation.address, attestation.hash + id);
  assert.deepEqual(out.assets, input.assets);
  assert.equal(b.facts.attestation_lovelace, input.assets.lovelace.toString());
  assert.deepEqual(decodeAttestationDatum(out.datum!), expected);
  return out;
}

export async function authorityCases(s: Scenarios) {
  const { state, now, build } = s;
  state.push(delegateRecord());
  const base = state.slice();
  const second = Math.floor(now / 1000) * 1000;
  const id = 'e7'.repeat(32);
  const prior: AttestationDatum = {
    subject: DELEGATE_ID, issuer: LISTED.publicKey, issuerId: AGENT_ID, attType: 0, format: null, profile: null, digest: 'd1'.repeat(32), locator: null,
    envelopeSig: null, issuedAt: second - DAY, validFrom: null, validUntil: null, solicited: false, links: [],
    status: { type: 'AttActive' }, contested: { uri: utf8Hex('https://subject.example/first'), sha256: '01'.repeat(32) },
  };
  const active = attestationUtxo(id, 7, prior);
  state.push(active);
  const revoke = await build('attestation_revoke', { attestation: id, by: 'controller', reason: 4 });
  signers(revoke, CONTROLLER.keyHash);
  const revokedAt = revoke.facts.valid_from;
  assert.equal(revoke.facts.revoked_at, revokedAt);
  assert.equal(revoke.facts.withdrawable_from, revokedAt + 90 * DAY);
  const revoked: AttestationDatum = { ...prior, status: { type: 'AttRevoked', at: revokedAt, reason: 4 } };
  const revokedOutput = keptAttestation(s, revoke, active, id, revoked);

  const uri = 'https://subject.example/reply';
  const sha256 = 'ab'.repeat(32);
  const contest = await build('attestation_contest', { attestation: id, uri, sha256: sha256.toUpperCase() });
  signers(contest, testKey(10).keyHash);
  assert.deepEqual([contest.facts.contested_uri, contest.facts.contested_sha256], [uri, sha256]);
  keptAttestation(s, contest, revokedOutput, id, { ...revoked, contested: { uri: utf8Hex(uri), sha256 } });

  // Use a historical output for withdrawal. A new revocation cannot release its deposit for 90 days.
  const oldId = 'e8'.repeat(32);
  const oldAt = second - 91 * DAY;
  const old = attestationUtxo(oldId, 8, { ...prior, issuerId: null, issuedAt: second - 120 * DAY, status: { type: 'AttRevoked', at: oldAt, reason: 4 } });
  state.splice(0, state.length, ...base, old);
  const withdraw = await build('attestation_withdraw', { attestation: oldId, by: 'issuer' });
  signers(withdraw, LISTED.keyHash);
  mint(withdraw, attestation.hash, oldId, -1n);
  payout(s, withdraw, old);
  assert.deepEqual([withdraw.facts.attestation, withdraw.facts.released_lovelace, withdraw.facts.withdrawable_from], [oldId, '6000000', oldAt + 90 * DAY]);

  state.splice(0, state.length, ...base);
  const principal = { type: 'PrincipalKey' as const, hash: PRINCIPAL_KEY.keyHash, organisation: null };
  const root = delegation({ delegator: principal, notBefore: second - DAY, notAfter: second + 30 * DAY, remaining: 2 });
  const parent = delegationUtxo(root);
  const parentIndex = state.findIndex(u => ref(u) === ref(parent));
  assert.ok(parentIndex >= 0, 'the parent delegation fixture is missing');
  state[parentIndex] = parent;
  const owner = { type: 'Agent' as const, id: root.delegate };
  const notBefore = second - DAY / 2;
  const notAfter = second + 7 * DAY;
  const delegate = await build('delegation_delegate', {
    parent: DELEGATION_ID, delegate: DELEGATE_DID, delegate_key: DELEGATE_KEY.publicKey,
    actions: [HIRE_ACTION], resources: [ESCROW], not_before: notBefore, not_after: notAfter, remaining: 1,
    value_limit: { per_tx: 7, total: 18, period_ms: DAY },
  });
  signers(delegate, root.delegateKey, DELEGATE_KEY.keyHash);
  const seed = s.wallet.find(u => ref(u) === delegate.facts.seed);
  assert.ok(seed && spends(delegate, seed), 'the sponsor supplies the delegation seed');
  const childId = identifierFromSeed(seed);
  assert.equal(delegate.facts.delegation, childId);
  const script = DEPLOYMENT.delegation;
  mint(delegate, script.hash, childId, 1n);
  const child = applyOutput(s, delegate, delegate.facts.delegation_output_index, script.address, script.hash + childId);
  assert.deepEqual(decodeDelegationDatum(child.datum!), {
    delegator: owner, parent: DELEGATION_ID, delegate: DELEGATE_ID, delegateKey: DELEGATE_KEY.keyHash,
    actions: [utf8Hex(HIRE_ACTION)], resources: [utf8Hex(ESCROW)], notBefore, notAfter, depth: 2, remaining: 1,
    purpose: null, value: { perTx: 7_000_000n, total: 18_000_000n, periodMs: DAY },
  });

  const live = vaultUtxo(liveVault({ owner, delegation: childId }), 30_000_000n, 1);
  const returned = vaultUtxo({ type: 'Returned', owner: principal }, 2_000_000n, 2);
  state.push(live, returned);
  const end = await build('delegation_undelegate', { delegation: childId, signer: PRINCIPAL_KEY.publicKey });
  signers(end, PRINCIPAL_KEY.keyHash);
  mint(end, script.hash, childId, -1n);
  payout(s, end, child);
  assert.deepEqual([end.facts.delegation, end.facts.authority_link, end.facts.released_lovelace], [childId, 1, child.assets.lovelace.toString()]);
  assert.ok(!spends(end, parent), 'ending the child must not consume the parent');
  s.apply(end.hex);

  const close = await build('vault_close', { vault_refs: [ref(live), ref(returned)] });
  signers(close, CONTROLLER.keyHash, PRINCIPAL_KEY.keyHash);
  payout(s, close, live, returned);
  assert.deepEqual(close.facts.vaults, [
    { vault_ref: ref(live), kind: 'Live', lovelace: '30000000' },
    { vault_ref: ref(returned), kind: 'Returned', lovelace: '2000000' },
  ]);
  assert.equal(close.facts.total_lovelace, '32000000');
}
