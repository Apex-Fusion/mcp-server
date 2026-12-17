import assert from 'node:assert/strict';
import { CML, calculateMinLovelaceFromUTxO } from '@lucid-evolution/lucid';
import type { UTxO } from '@lucid-evolution/lucid';
import { AGENT_DID, AGENT_ID, CAPABILITY, DELEGATE_ID, keyAddress } from '../../packages/builder/test/fixtures/escrow-identity.fixture.ts';
import {
  CONTROLLER, CONTROLLER_ACCOUNTABLE, DAY, DEPLOYMENT, GUARDIAN_A, GUARDIAN_B, LEGACY_IDS, LISTED, NEW_CONTROLLER, OTHER, PARTY_KEY, testKey,
} from '../../packages/builder/test/fixtures/identity-world.ts';
import { legacyAgentDatum } from '../../packages/builder/test/fixtures/legacy-datum.ts';
import { LEGACY_OWNER_OUTPUT_LOVELACE } from '../../packages/builder/src/vector/identity-build.ts';
import { didOf, isRecordOutput } from '../../packages/builder/src/vector/identity-chain.ts';
import { decodeIdentityDatum, encodeIdentityDatum, utf8Hex } from '../../packages/builder/src/vector/identity-codec.ts';
import type { IdentityDatum, Party, Status } from '../../packages/builder/src/vector/identity-codec.ts';
import { allowlistProof, tombstone } from '../../packages/builder/src/vector/identity-rules.ts';
import { LEGACY_REGISTRY_DEPOSIT, LEGACY_REGISTRY_POLICY_ID, legacyDid, legacyRegistryAddress } from '../../packages/builder/src/vector/legacy-registry.ts';
import { pp } from './offline.mts';
import type { Build, Scenarios } from './parity.mts';

interface RecordStep {
  utxo: UTxO;
  datum: IdentityDatum;
  facts: Build['facts'];
  fee: bigint;
}

function readRecord(outputs: UTxO[], id: string) {
  const utxo = outputs.find(u => isRecordOutput(u, DEPLOYMENT, id));
  assert.ok(utxo?.datum, `Missing record output for ${didOf(id)}`);
  return { utxo, datum: decodeIdentityDatum(utxo.datum) };
}

function minted(build: Build, policy: string, id: string) {
  return build.body.mint()?.get_assets(CML.ScriptHash.from_hex(policy))?.get(CML.AssetName.from_hex(id));
}

const legacyName = 'Legacy Agent';
const legacyEndpoint = 'https://legacy.example';
function legacyOutput(id: string, owner: string, txHash: string): UTxO {
  return {
    txHash, outputIndex: 0, address: legacyRegistryAddress(),
    assets: { lovelace: LEGACY_REGISTRY_DEPOSIT, [`${LEGACY_REGISTRY_POLICY_ID}${id}`]: 1n },
    datum: legacyAgentDatum(owner, legacyName, 'A legacy agent', [CAPABILITY], 'custom', legacyEndpoint),
  };
}

export async function identityCases(s: Scenarios) {
  const baseline = s.state.slice();
  const restore = (rows = baseline) => s.state.splice(0, s.state.length, ...rows);
  const original = readRecord(baseline, AGENT_ID);
  const agentIndex = baseline.indexOf(original.utxo);
  const seed = (datum: IdentityDatum) => { s.state[agentIndex] = { ...original.utxo, datum: encodeIdentityDatum(datum) }; };
  const balance = () => s.state.reduce((sum, u) => u.address === s.changeAddress ? sum + u.assets.lovelace : sum, 0n);
  const step = async (tool: string, args: Record<string, unknown> = {}): Promise<RecordStep> => {
    const build = await s.build(`identity_${tool}`, { did: AGENT_DID, ...args });
    return { ...readRecord(s.apply(build.hex), AGENT_ID), facts: build.facts, fee: build.decoded.fee };
  };
  function checkRefund(result: RecordStep, before: bigint, deposit: bigint) {
    const minimum = calculateMinLovelaceFromUTxO(pp.coinsPerUtxoByte, {
      ...result.utxo, assets: { ...result.utxo.assets, lovelace: 0n },
    });
    assert.equal(result.utxo.assets.lovelace, minimum);
    assert.ok(minimum < deposit);
    assert.equal(balance() - before + result.fee, deposit - minimum);
    assert.equal(result.facts.returned_lovelace, String(deposit - minimum));
  }

  const partySigner = { type: 'KeyHash' as const, hash: PARTY_KEY.keyHash };
  const guardian = (hash: string): Party => ({ ...CONTROLLER_ACCOUNTABLE, role: 'Guardian', signer: { type: 'KeyHash', hash }, rights: 4 });
  const guarded: IdentityDatum = {
    ...original.datum, subagentEpoch: 2, guardianThreshold: 2,
    parties: [CONTROLLER_ACCOUNTABLE, guardian(GUARDIAN_A.keyHash), guardian(GUARDIAN_B.keyHash), { ...CONTROLLER_ACCOUNTABLE, signer: partySigner }],
  };
  seed(guarded);
  const bumped = await step('end_subagents');
  assert.deepEqual(bumped.datum, { ...guarded, subagentEpoch: 3 });
  const guardians = [GUARDIAN_A.keyHash, 2];
  const started = await step('recovery_start', { new_controller: NEW_CONTROLLER.publicKey, guardians });
  assert.deepEqual(started.datum, {
    ...bumped.datum, pendingRecovery: { newController: NEW_CONTROLLER.publicKey, effectiveAfter: started.facts.valid_to + 7 * DAY },
  });
  assert.deepEqual(started.facts.guardians, [1, 2]);

  // Take two paths from the same pending recovery.
  const pending = s.state.slice();
  const cancelled = await step('recovery_cancel', { guardians });
  assert.deepEqual(cancelled.datum, bumped.datum);
  restore(pending);
  const suspended = await step('suspend', { actor: { role: 'Accountable', signer: PARTY_KEY.keyHash }, reason: 'securityInvestigation', days: 3 });
  assert.deepEqual(suspended.datum.status, {
    type: 'Suspended', holds: [{ by: partySigner, reason: 68, since: suspended.facts.valid_from, until: suspended.facts.valid_from + 3 * DAY }],
  });
  const rotated = await step('change_controller', { new_controller: OTHER.publicKey });
  assert.deepEqual(rotated.datum, { ...suspended.datum, controller: OTHER.publicKey, pendingRecovery: null, subagentEpoch: 4 });
  const lifted = await step('unsuspend', { author: PARTY_KEY.keyHash });
  assert.deepEqual(lifted.datum, { ...rotated.datum, status: { type: 'Active' } });

  const invalidFrom = s.now - DAY;
  const successor = didOf(DELEGATE_ID);
  const revoked = await step('revoke', { actor: { party_index: 3 }, reason: 'keyCompromise', invalid_from: invalidFrom });
  const revocation: Status = { type: 'Revoked', by: partySigner, reason: 1, at: revoked.facts.valid_from, invalidFrom, successor: null };
  assert.deepEqual(revoked.datum, tombstone(lifted.datum, revocation));
  const named = await step('set_successor', { successor });
  assert.deepEqual(named.datum, { ...revoked.datum, status: { ...revocation, successor: DELEGATE_ID } });
  const beforeReclaim = balance();
  const reclaimed = await step('reclaim');
  assert.deepEqual(reclaimed.datum, named.datum);
  checkRefund(reclaimed, beforeReclaim, named.utxo.assets.lovelace);

  restore();
  // Seed a recovery whose delay has already passed; keep both server clocks unchanged.
  seed({ ...guarded, pendingRecovery: { newController: NEW_CONTROLLER.publicKey, effectiveAfter: s.now - DAY } });
  const completed = await step('recovery_complete');
  assert.deepEqual(completed.datum, { ...guarded, controller: NEW_CONTROLLER.publicKey, subagentEpoch: 3 });
  assert.deepEqual(completed.facts.required_signers.map((row: { key_hash: string }) => row.key_hash), [s.signerHash]);
  const beforeRetire = balance();
  const retired = await step('retire', { successor, take_deposit: true });
  assert.deepEqual(retired.datum, tombstone(completed.datum, { type: 'Retired', at: retired.facts.valid_from, successor: DELEGATE_ID }));
  checkRefund(retired, beforeRetire, completed.utxo.assets.lovelace);

  restore();
  const legacyOwner = testKey(8);
  const [adoptId, deregisterId] = LEGACY_IDS;
  s.state.push(legacyOutput(adoptId, legacyOwner.keyHash, '1e'.repeat(32)));
  const adopted = await s.build('identity_adopt', {
    did: legacyDid(adoptId), controller: CONTROLLER.publicKey, proof: allowlistProof(LEGACY_IDS, adoptId),
    keys: [{ key: LISTED.publicKey, purposes: ['authentication', 'transaction'] }], parties: [{ role: 'Accountable', signer: 'controller' }],
  });
  assert.equal(adopted.facts.did, didOf(adoptId));
  assert.equal(adopted.facts.proof_from, 'given');
  assert.equal(minted(adopted, LEGACY_REGISTRY_POLICY_ID, adoptId), -1n);
  assert.equal(minted(adopted, DEPLOYMENT.identity.hash, adoptId), 1n);
  assert.deepEqual(adopted.decoded.outputs[adopted.facts.owner_output_index], {
    address: keyAddress(legacyOwner.keyHash), lovelace: LEGACY_OWNER_OUTPUT_LOVELACE, assets: [],
  });
  const { datum } = readRecord(s.apply(adopted.hex), adoptId);
  assert.deepEqual([datum.controller, datum.lineage, datum.status, datum.name, datum.endpoint, datum.capabilities], [
    CONTROLLER.publicKey, { type: 'Root' }, { type: 'Active' }, utf8Hex(legacyName), utf8Hex(legacyEndpoint), [utf8Hex(CAPABILITY)],
  ]);

  restore();
  s.state.push(legacyOutput(deregisterId, s.signerHash, '1f'.repeat(32)));
  const beforeDeregister = balance();
  const deregistered = await s.build('deregister_agent', { agent_id: legacyDid(deregisterId) });
  assert.equal(minted(deregistered, LEGACY_REGISTRY_POLICY_ID, deregisterId), -1n);
  assert.ok(s.apply(deregistered.hex).every(u => u.address === s.changeAddress));
  assert.equal(balance() - beforeDeregister + deregistered.decoded.fee, LEGACY_REGISTRY_DEPOSIT);
}
