import assert from 'node:assert/strict';
import { CML, credentialToAddress, type UTxO } from '@lucid-evolution/lucid';
import { encodeIdentityDatum, utf8Hex } from '../../packages/builder/src/vector/identity-codec.ts';
import { commitHash, decodeJuryDatum } from '../../packages/builder/src/vector/jury-codec.ts';
import { DOCUMENT_LABEL, documentFromMetadata, documentHash } from '../../packages/builder/src/vector/jury-document.ts';
import { REPUTATION_ADDRESS, decodeStakeDatum, decodeStakeParams, encodeStakeDatum, outRefText, stakeTokenUnit, type StakeDatum } from '../../packages/builder/src/vector/reputation-datum.ts';
import * as jury from '../../packages/builder/test/fixtures/jury-world.ts';
import * as stake from '../../packages/builder/test/fixtures/reputation-world.ts';
import type { Build, Scenarios } from './parity.mts';

function atUnit(state: UTxO[], unit: string): number {
  const at = state.findIndex(u => u.assets[unit] === 1n);
  assert.ok(at >= 0, `Missing fixture for ${unit}`);
  return at;
}

function checkBurn(b: Build, policy: string, token: string) {
  assert.equal(b.body.mint()?.get_assets(CML.ScriptHash.from_hex(policy))?.get(CML.AssetName.from_hex(token)), -1n);
}

async function withdrawClaim(s: Scenarios, now: number) {
  const { CLAIM_TOKEN, MODULE1, HOUR } = jury;
  const at = atUnit(s.state, MODULE1.claim.hash + CLAIM_TOKEN);
  const original = s.state[at];
  const claim = jury.claimUtxo(CLAIM_TOKEN, {
    claimerCredential: { type: 'VerificationKey', hash: s.signerHash }, submittedAt: now - 5 * HOUR,
  });
  s.state[at] = claim;
  try {
    const b = await s.build('module1_withdraw_claim', { claim: outRefText(claim) });
    checkBurn(b, MODULE1.claim.hash, CLAIM_TOKEN);
    assert.deepEqual(b.decoded.outputs[0], { address: s.changeAddress, lovelace: claim.assets.lovelace, assets: [] });
    assert.equal(b.facts.claim_token, CLAIM_TOKEN);
    assert.equal(b.facts.claim_input, outRefText(claim));
    assert.equal(b.facts.stake_lovelace, claim.assets.lovelace.toString());
    assert.equal(b.facts.payout_utxo, `${b.decoded.txHashHex}#0`);
    assert.equal(b.facts.challenge_deadline, now - HOUR);
    assert.ok(b.facts.valid_from > b.facts.challenge_deadline);
  } finally {
    s.state[at] = original;
  }
}

function juryDatumAt(out: UTxO | undefined, token: string) {
  assert.ok(out?.datum, 'Missing inline jury datum');
  assert.equal(out.address, jury.JURY.address);
  assert.equal(out.assets[jury.JURY.hash + token], 1n);
  return decodeJuryDatum(out.datum);
}

async function juryCases(s: Scenarios, now: number) {
  const { CASE_TOKEN, JUROR_ID, JUROR_TOKEN, JURY, DAY, HOUR, STRANGER } = jury;
  const recordAt = atUnit(s.state, jury.IDENTITY_HASH + JUROR_ID);
  const originalRecord = s.state[recordAt];
  s.state[recordAt] = { ...originalRecord, datum: encodeIdentityDatum(jury.agentRecord({}, STRANGER.publicKey)) };
  const juror = jury.jurorDatum({ owner: STRANGER.keyHash, registeredAt: now - 4 * DAY });
  const initial = jury.jurorOutput(juror);
  const jurorAt = s.state.length;
  const named = { juror: JUROR_TOKEN };
  const args = { ...named, case: CASE_TOKEN, vote: 'AuditorWins' as const, salt: '5a17'.repeat(16),
    record_text: JSON.stringify({ type: 'vector-jury-record/1', case: CASE_TOKEN, reason: 'The record does not support the claim.' }) };
  const recordBytes = Buffer.from(args.record_text);
  const recordHash = documentHash(recordBytes);
  const commitment = commitHash({ case: CASE_TOKEN, agent: JUROR_ID, vote: args.vote, salt: args.salt, recordHash });
  const ballot = { agent: JUROR_ID, juror: JUROR_TOKEN, commit: commitment, status: { type: 'Committed' as const } };
  const age = jury.NOW - now;
  s.state.push(initial);
  try {
    const topup = await s.build('jury_topup', { ...named, amount: 25.125 });
    const toppedUp = stake.outputsOf(topup.hex)[topup.facts.juror_output_index];
    assert.deepEqual(juryDatumAt(toppedUp, JUROR_TOKEN), { type: 'Juror', juror });
    assert.equal(toppedUp.assets.lovelace, initial.assets.lovelace + 25_125_000n);
    assert.equal(topup.facts.juror_lovelace, toppedUp.assets.lovelace.toString());

    const opened = jury.caseDatum({}, age + 105 * 60_000);
    s.state.push(jury.caseOutput(opened));
    const committed = await s.build('jury_commit', args);
    const commitOutputs = stake.outputsOf(committed.hex);
    const committedCase = juryDatumAt(commitOutputs[committed.facts.case_output_index], CASE_TOKEN);
    assert.ok(committedCase.type === 'Case');
    assert.deepEqual(committedCase.case.ballots, [ballot]);
    assert.deepEqual(juryDatumAt(commitOutputs[committed.facts.juror_output_index], JUROR_TOKEN), {
      type: 'Juror', juror: { ...juror, open: [{ case: CASE_TOKEN, revealEnd: opened.revealEnd }] },
    });
    assert.equal(committed.facts.commit, commitment);
    assert.equal(committed.facts.valid_to, opened.commitEnd);

    // Both servers use wall time. Seed the already-committed state in the reveal window.
    const revealWindow = jury.caseDatum({ ballots: [ballot] }, age + 3 * HOUR);
    s.state[jurorAt] = jury.jurorOutput({ ...juror, open: [{ case: CASE_TOKEN, revealEnd: revealWindow.revealEnd }] });
    s.state[jurorAt + 1] = jury.caseOutput(revealWindow);
    const revealed = await s.build('jury_reveal', args);
    const revealOutputs = stake.outputsOf(revealed.hex);
    const revealedCase = juryDatumAt(revealOutputs[revealed.facts.case_output_index], CASE_TOKEN);
    assert.ok(revealedCase.type === 'Case');
    assert.deepEqual(revealedCase.case.ballots, [{ ...ballot, commit: '', status: { type: 'Revealed', vote: args.vote } }]);
    const tally = { claimer: 0, auditor: 1, inconclusive: 0 };
    assert.deepEqual(revealedCase.case.tally, tally);
    assert.deepEqual(revealed.facts.tally, tally);
    assert.equal(revealed.facts.commit, commitment);
    assert.deepEqual(juryDatumAt(revealOutputs[revealed.facts.juror_output_index], JUROR_TOKEN), { type: 'Juror', juror });
    const meta = CML.Transaction.from_cbor_hex(revealed.hex).auxiliary_data()?.metadata()?.get(BigInt(DOCUMENT_LABEL));
    assert.ok(meta, 'Missing juror record metadata');
    const document = documentFromMetadata(JSON.parse(CML.decode_metadatum_to_json_str(meta, CML.MetadataJsonSchema.BasicConversions)));
    assert.equal(document.type, 'juror-record');
    assert.deepEqual(document.bytes, recordBytes);

    s.state.pop();
    s.state[jurorAt] = initial;
    const requested = await s.build('jury_exit', { ...named, step: 'request' }, ':request');
    const exitAfter = requested.facts.valid_to + JURY.params.exitNotice;
    const requestOut = stake.outputsOf(requested.hex)[requested.facts.juror_output_index];
    assert.deepEqual(juryDatumAt(requestOut, JUROR_TOKEN), { type: 'Juror', juror: { ...juror, exitAfter } });
    assert.equal(requested.facts.exit_after, exitAfter);
    assert.equal(requestOut.assets.lovelace, initial.assets.lovelace);

    s.state[jurorAt] = jury.jurorOutput({ ...juror, exitAfter: now - HOUR });
    const exited = await s.build('jury_exit', { ...named, step: 'exit' });
    checkBurn(exited, JURY.hash, JUROR_TOKEN);
    assert.equal(exited.facts.juror_output_index, null);
    assert.equal(exited.facts.juror_lovelace, initial.assets.lovelace.toString());
    assert.ok(exited.decoded.outputs.every(o => o.address === s.changeAddress), 'The bond returns to the wallet');
  } finally {
    s.state.length = jurorAt;
    s.state[recordAt] = originalRecord;
  }
}

async function reputationCases(s: Scenarios, now: number) {
  const unit = stakeTokenUnit(stake.AGENT_ID);
  const did = `did:vector:${stake.AGENT_ID}`;
  const original = s.state[atUnit(s.state, unit)];
  const datum = decodeStakeDatum(original.datum!);
  const cooldown = Number(decodeStakeParams(stake.PARAMS_UTXO.datum!).stakeCooldown);
  const check = (b: Build, previous: UTxO, next: UTxO, expected: StakeDatum, delta: bigint) => {
    assert.equal(next.address, REPUTATION_ADDRESS);
    assert.equal(next.assets[unit], 1n);
    assert.equal(next.assets.lovelace, previous.assets.lovelace + delta);
    assert.deepEqual(decodeStakeDatum(next.datum!), { ...expected, last_updated: b.facts.valid_to });
    assert.equal(b.facts.stake_amount, expected.stake_amount.toString());
    assert.equal(b.facts.stake_ref, outRefText(next));
    assert.equal(b.facts.previous_ref, outRefText(previous));
    assert.equal(b.facts.stake_id, outRefText(expected.stake_id));
    assert.equal(b.facts.ready_at, b.facts.valid_to + cooldown);
  };

  const added = 5_250_000n;
  const increased = await s.build('reputation_stake_increase', { did, stake_ref: outRefText(original), amount: 5.25 });
  const [larger] = s.apply(increased.hex);
  const largerDatum = { ...datum, stake_amount: datum.stake_amount + added };
  check(increased, original, larger, largerDatum, added);
  assert.equal(increased.facts.added_lovelace, added.toString());
  assert.equal(increased.facts.stake_lovelace, larger.assets.lovelace.toString());

  // Use the cooled stake for two independent actions. Neither spends the other's output.
  const cooledDatum = { ...largerDatum, last_updated: now - cooldown - jury.HOUR };
  const cooled = { ...larger, datum: encodeStakeDatum(cooledDatum) };
  s.state[atUnit(s.state, unit)] = cooled;
  const capabilities = [stake.CAPABILITIES[2], stake.CAPABILITIES[0]];
  const updated = await s.build('reputation_stake_update_capabilities', { did, stake_ref: outRefText(cooled), capabilities });
  check(updated, cooled, stake.outputsOf(updated.hex)[0], { ...cooledDatum, staked_capabilities: capabilities.map(utf8Hex) }, 0n);
  assert.deepEqual(updated.facts.capabilities, capabilities);
  assert.deepEqual(updated.facts.previous_capabilities, datum.staked_capabilities.map(c => Buffer.from(c, 'hex').toString('utf8')));

  // The current record no longer declares the old owner. Pay its new controller, not the wallet.
  const at = atUnit(s.state, stake.REAL_IDENTITY.identity.hash + stake.AGENT_ID);
  s.state[at] = { ...s.state[at], datum: encodeIdentityDatum(stake.agentRecord({}, stake.CONTROLLER.publicKey)) };
  const taken = 3_125_000n;
  const decreased = await s.build('reputation_stake_decrease', { did, stake_ref: outRefText(cooled), amount: 3.125 });
  const [remaining, payout] = stake.outputsOf(decreased.hex);
  check(decreased, cooled, remaining, { ...cooledDatum, stake_amount: cooledDatum.stake_amount - taken }, -taken);
  assert.equal(decreased.facts.taken_lovelace, taken.toString());
  assert.equal(decreased.facts.stake_lovelace, remaining.assets.lovelace.toString());
  assert.equal(decreased.facts.payee_reason, 'controller');
  assert.equal(decreased.facts.payee_key_hash, stake.CONTROLLER.keyHash);
  assert.equal(decreased.facts.payout_address, credentialToAddress('Mainnet', { type: 'Key', hash: stake.CONTROLLER.keyHash }));
  assert.equal(payout.address, decreased.facts.payout_address);
  assert.deepEqual(payout.assets, { lovelace: taken });
}

export async function mainnetCases(s: Scenarios) {
  const now = Math.floor(s.now / 1000) * 1000;
  await withdrawClaim(s, now);
  await juryCases(s, now);
  await reputationCases(s, now);
}
