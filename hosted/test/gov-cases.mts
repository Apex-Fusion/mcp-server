import assert from 'node:assert/strict';
import type { OutRef } from '@lucid-evolution/lucid';
import { decodeCritiqueDatum, decodeEndorsementDatum, deriveCritiqueTokenName, deriveEndorsementTokenName } from '../../packages/builder/src/vector/gov-codec.ts';
import { WALLET_ROLE } from '../../packages/builder/src/vector/identity-chain.ts';
import { utf8Hex } from '../../packages/builder/src/vector/identity-codec.ts';
import { chainFake } from '../../packages/builder/test/fixtures/escrow-identity.fixture.ts';
import { CRITIC_CONTROLLER, CRITIC_ID, ENDORSER_CONTROLLER, ENDORSER_ID, GOV, PROPOSER_ID, proposalUtxo } from '../../packages/builder/test/fixtures/gov-world.ts';
import { CONTROLLER, DAY } from '../../packages/builder/test/fixtures/identity-world.ts';
import type { Scenarios } from './parity.mts';

const refOf = ({ txHash, outputIndex }: OutRef) => `${txHash}#${outputIndex}`;

export async function govCases(s: Scenarios) {
  const seed = { txHash: '5e'.repeat(32), outputIndex: 2 };
  const proposal = proposalUtxo(seed, {
    proposerDid: PROPOSER_ID, proposerCredential: { type: 'VerificationKey', hash: CONTROLLER.keyHash },
    proposalHash: 'ab'.repeat(32), proposalType: { type: 'GeneralSuggestion' }, storageUri: utf8Hex('ipfs://proposal'),
    stakeAmount: 25_000_000n, submittedAt: Math.floor(s.now / 1000) * 1000 - DAY, reviewWindow: 7 * DAY,
    priority: 'Standard', amendmentCount: 0, incorporatedCritiques: [], state: { type: 'Open' },
  }, { txHash: 'f1'.repeat(32), outputIndex: 1 });
  s.state.push(proposal);

  const proposalRefs = [refOf(seed), refOf(proposal)];
  const walletSigner = { key_hash: s.signerHash, roles: [WALLET_ROLE] };
  const critiqueHash = 'cd'.repeat(32);
  const storageUri = 'ipfs://critique';
  const previousKoios = s.network.koios;
  // The critique names the seed; the endorsement names the current output.
  s.network.koios = chainFake({ live: s.state, txs: { [proposal.txHash]: [[refOf(seed), GOV.proposalAddress]] } }).f;
  try {
    for (const { tool, id, keyHash, address, stakeApex, target } of [
      { tool: 'critique', id: CRITIC_ID, keyHash: CRITIC_CONTROLLER.keyHash, address: GOV.critiqueAddress, stakeApex: 10, target: seed },
      { tool: 'endorse', id: ENDORSER_ID, keyHash: ENDORSER_CONTROLLER.keyHash, address: GOV.endorsementAddress, stakeApex: 5, target: proposal },
    ]) {
      const isCritique = tool === 'critique';
      const agentDid = `did:vector:${id}`;
      const buildTool = `self_improvement_${tool}`;
      const lock = await s.build(buildTool, {
        agentDid, credentialKeyHash: keyHash.toUpperCase(), stakeApex,
        proposalTxHash: target.txHash, proposalOutputIndex: target.outputIndex,
        ...(isCritique ? { critiqueType: 'Opposing', critiqueHash, storageUri } : {}),
      });
      assert.equal(lock.facts.credential_key_hash, keyHash);
      assert.deepEqual([lock.facts.seed, lock.facts.proposal], proposalRefs);
      assert.deepEqual(lock.facts.required_signers, [walletSigner]);

      const locked = s.apply(lock.hex).find(u => u.outputIndex === lock.facts.lock_output_index);
      assert.ok(locked?.datum, `${tool} lock output must have an inline datum`);
      const { txHash: lockTxHash, outputIndex: lockOutputIndex } = locked;
      assert.equal(lock.facts.lock_tx_hash, lockTxHash);
      const stakeAmount = BigInt(stakeApex) * 1_000_000n;
      const lovelace = stakeAmount + 2_000_000n;
      assert.equal(locked.address, address);
      assert.deepEqual(locked.assets, { lovelace });
      const credential = { type: 'VerificationKey', hash: keyHash };
      const decode = isCritique ? decodeCritiqueDatum : decodeEndorsementDatum;
      const expectedDatum = (at: number) => isCritique ? {
        criticDid: id, criticCredential: credential, proposalRef: seed, stakeAmount,
        critiqueHash, storageUri: utf8Hex(storageUri), critiqueType: { type: 'Opposing' }, submittedAt: at, incorporated: false,
      } : { endorserDid: id, endorserCredential: credential, proposalRef: seed, stakeAmount, createdAt: at };
      assert.deepEqual(decode(locked.datum), expectedDatum(lock.facts.valid_from));

      const creation = await s.build(`${buildTool}_spend`, { agentDid, lockTxHash, lockOutputIndex });
      const role = isCritique ? 'critic' : 'endorser';
      assert.deepEqual(creation.facts.required_signers, [
        { key_hash: keyHash, roles: [`${role} credential (controller key of ${agentDid})`] }, walletSigner,
      ]);
      assert.ok(creation.decoded.inputs.some(i => i.txHash === lockTxHash && i.index === lockOutputIndex), `${tool} must spend its lock`);
      const tokenName = isCritique ? deriveCritiqueTokenName(lockTxHash, lockOutputIndex) : deriveEndorsementTokenName(id, seed);
      const unit = `${GOV.critiqueMint}${tokenName}`;
      const position = s.apply(creation.hex).find(u => u.assets[unit] === 1n);
      assert.ok(position?.datum, `${tool} position must hold its token and an inline datum`);
      assert.equal(position.address, address);
      assert.deepEqual(position.assets, { lovelace, [unit]: 1n });
      assert.deepEqual(decode(position.datum), expectedDatum(creation.facts.valid_from));
      assert.equal(creation.facts.token_name, tokenName);
      assert.equal(creation.facts.position, refOf(position));
      assert.deepEqual([creation.facts.seed, creation.facts.proposal], proposalRefs);
    }
  } finally {
    if (previousKoios === undefined) delete s.network.koios;
    else s.network.koios = previousKoios;
  }
}
