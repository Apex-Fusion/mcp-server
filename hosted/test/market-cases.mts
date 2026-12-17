import assert from 'node:assert/strict';
import type { UTxO } from '@lucid-evolution/lucid';
import { ADVERT_ADDRESS, ESCROW_SWITCH_SLOT } from '../../packages/builder/src/vector/marketplace-constants.ts';
import { decodeAnyAdvertDatum, type AdvertDatum, type IdentityEscrowDatum } from '../../packages/builder/src/vector/marketplace-datum.ts';
import { decodeVaultDatum, encodeVaultDatum, plutusAddressFromBech32 } from '../../packages/builder/src/vector/identity-codec.ts';
import { DEPLOYMENT, OWN_ADDRESS } from '../../packages/builder/test/fixtures/identity-world.ts';
import { FIXTURE_TOKEN_UNIT } from '../../packages/builder/test/fixtures/fixture-provider.ts';
import {
  AGENT_DID, AGENT_ID, CHAIN_TXS, CLAIM_TX, ESCROW_LOCK, ESCROW_REF, IDENTITY_ADVERT, OWN_PKH, POST_TX, SUBMIT_TX,
  agentRecord, chainFake, escrowUtxo, identityEscrow, keyAddress, submitted, supplierEnterprise,
} from '../../packages/builder/test/fixtures/escrow-identity.fixture.ts';
import type { Build, Scenarios } from './parity.mts';

type AdvertTerms = Omit<AdvertDatum, 'advertised_at'> & { agent_id?: string };

function assertSpend(b: Build, u: UTxO) {
  assert.ok(b.decoded.inputs.some(i => i.txHash === u.txHash && i.index === u.outputIndex), `must spend ${u.txHash}#${u.outputIndex}`);
}

function payoutIndex(b: Build, address: string, lovelace: bigint) {
  const i = b.decoded.outputs.findIndex(o => o.address === address && o.lovelace === lovelace);
  assert.ok(i >= 0, `missing ${lovelace} lovelace payout to ${address}`);
  return i;
}

function assertAdvert(b: Build, address: string, deposit: bigint, expected: AdvertTerms) {
  const i = payoutIndex(b, address, deposit);
  const { layout, datum } = decodeAnyAdvertDatum(b.body.outputs().get(i).datum()!.as_datum()!.to_cbor_hex());
  const { advertised_at, ...terms } = datum;
  assert.deepEqual(terms, expected);
  assert.deepEqual(
    [b.facts.layout, b.facts.advert_ref, b.facts.deposit_lovelace, b.facts.advertised_at, b.facts.detail_hash],
    [layout, `${b.decoded.txHashHex}#${i}`, String(deposit), advertised_at, expected.detail_hash],
  );
  if (expected.agent_id) assert.deepEqual([b.facts.did, b.facts.agent_id, b.facts.status], [AGENT_DID, AGENT_ID, expected.status]);
}

async function spend(
  s: Scenarios, tool: 'accept' | 'reclaim' | 'refund_revoked' | 'release', post: IdentityEscrowDatum,
  submittedAt?: number, assets?: UTxO['assets'],
) {
  const previous = s.network.koios;
  const live = submittedAt === undefined ? escrowUtxo(POST_TX, post, assets && { assets }) : escrowUtxo(SUBMIT_TX, submitted(post, submittedAt));
  s.state.push(live);
  if (submittedAt !== undefined) {
    s.network.koios = chainFake({
      live: s.state,
      spent: [escrowUtxo(POST_TX, post), escrowUtxo(CLAIM_TX, { ...post, state: 'Claimed' })],
      txs: CHAIN_TXS,
    }).f;
  }
  try {
    const b = await s.build(`marketplace_${tool}`, { escrow_ref: ESCROW_REF });
    assertSpend(b, live);
    assert.deepEqual([b.facts.escrow_ref, b.facts.agent_did], [ESCROW_REF, AGENT_DID]);
    if (tool !== 'refund_revoked') assert.equal(b.facts.layout, 'identity');
    return b;
  } finally {
    s.state.pop();
    if (previous === undefined) delete s.network.koios;
    else s.network.koios = previous;
  }
}

export async function marketCases(s: Scenarios) {
  const { state, now, signerHash, changeAddress } = s;
  const { advertised_at, agent_id, supplier_pkh, status, ...defaults } = IDENTITY_ADVERT;
  const terms = { ...defaults, max_processing_ms: 180_000 };
  const args = {
    ...terms, price_lovelace: Number(terms.price_lovelace), supplier_bond_lovelace: Number(terms.supplier_bond_lovelace),
    buyer_bond_lovelace: Number(terms.buyer_bond_lovelace), detail_hash: '',
  };
  const deposit = 3_500_000n;
  const endpoint_url = `${terms.endpoint_url}/${'a'.repeat(64)}`;
  const manifest = { detail_uri: 'https://agent.example/manifest.json', detail_hash: 'ab'.repeat(32) };
  const offer = { ...terms, ...manifest, endpoint_url, agent_id, supplier_pkh, status };
  const posted = await s.build('marketplace_advert_post', {
    ...args, ...manifest, endpoint_url, did: AGENT_DID, supplier_key_hash: supplier_pkh, deposit_lovelace: Number(deposit),
  });
  assertAdvert(posted, DEPLOYMENT.advert.address, deposit, offer);

  const old = s.apply(posted.hex).find(u => u.address === DEPLOYMENT.advert.address);
  assert.ok(old);
  const updated = await s.build('marketplace_advert_update', { advert_ref: posted.facts.advert_ref, price_lovelace: 2_500_000, detail_uri: '' });
  assertSpend(updated, old);
  assert.equal(updated.facts.spent_ref, posted.facts.advert_ref);
  assertAdvert(updated, old.address, deposit, { ...offer, price_lovelace: 2_500_000n, detail_uri: '', detail_hash: terms.detail_hash });

  const live = s.apply(updated.hex).find(u => u.address === old.address);
  assert.ok(live);
  const retired = await s.build('marketplace_advert_retire', { advert_ref: updated.facts.advert_ref });
  assertSpend(retired, live);
  payoutIndex(retired, supplierEnterprise, deposit);
  assert.deepEqual([retired.facts.did, retired.facts.spent_ref, retired.facts.advert_ref, retired.facts.paid_to], [AGENT_DID, updated.facts.advert_ref, null, supplierEnterprise]);
  assert.ok(retired.decoded.outputs.every(o => o.address !== old.address), 'retirement must not write another advert');
  s.apply(retired.hex);

  const submitAt = now - 60_000;
  const returned = { type: 'Returned', owner: { type: 'PrincipalKey', hash: signerHash, organisation: null } } as const;
  const vaultAddress = DEPLOYMENT.vault.address;
  const accept = await spend(s, 'accept', identityEscrow(submitAt - 180_000, {
    buyer_pkh: signerHash, buyer_bond_lovelace: 1_500_000n,
    refund: { address: plutusAddressFromBech32(vaultAddress), datum: encodeVaultDatum(returned) },
  }), submitAt);
  payoutIndex(accept, supplierEnterprise, 3_000_000n);
  const bond = accept.body.outputs().get(payoutIndex(accept, vaultAddress, 1_500_000n));
  assert.deepEqual(decodeVaultDatum(bond.datum()!.as_datum()!.to_cbor_hex()), returned);
  assert.deepEqual([accept.facts.supplier_lovelace, accept.facts.buyer_lovelace, accept.facts.buyer_address], ['3000000', '1500000', vaultAddress]);

  const reclaim = await spend(s, 'reclaim', identityEscrow(now - 3_600_000), undefined, { lovelace: ESCROW_LOCK, [FIXTURE_TOKEN_UNIT]: 5n });
  const full = reclaim.decoded.outputs[payoutIndex(reclaim, OWN_ADDRESS, ESCROW_LOCK)];
  assert.deepEqual(full.assets, [{ unit: FIXTURE_TOKEN_UNIT, quantity: 5n }]);
  assert.deepEqual([reclaim.facts.full_refund, reclaim.facts.buyer_address, reclaim.facts.buyer_lovelace], [true, OWN_ADDRESS, String(ESCROW_LOCK)]);

  const releaseAt = now - 1_200_000;
  const release = await spend(s, 'release', identityEscrow(releaseAt - 180_000, { supplier_pkh: signerHash }), releaseAt);
  payoutIndex(release, changeAddress, 4_000_000n);
  assert.equal(release.facts.supplier_lovelace, '4000000');

  // A revocation effective at Submit qualifies. Without a refund address, pay the buyer's enterprise address.
  const recordIndex = state.findIndex(u => u.assets[`${DEPLOYMENT.identity.hash}${AGENT_ID}`] === 1n);
  assert.ok(recordIndex >= 0, 'missing identity record fixture');
  const active = state[recordIndex];
  const revoked = agentRecord({
    keys: [], parties: [], description: '', framework: '', endpoint: '', capabilities: [],
    status: { type: 'Revoked', by: { type: 'ControllerSet' }, reason: 1, at: submitAt + 1_000, invalidFrom: submitAt, successor: null },
  });
  state[recordIndex] = { ...active, datum: revoked.datum };
  const refund = await spend(s, 'refund_revoked', identityEscrow(submitAt - 180_000, { refund: null }), submitAt);
  const buyer = keyAddress(OWN_PKH);
  payoutIndex(refund, buyer, ESCROW_LOCK);
  assert.deepEqual([refund.facts.record_status, refund.facts.buyer_address, refund.facts.buyer_lovelace], ['Revoked', buyer, String(ESCROW_LOCK)]);
  state[recordIndex] = active;

  s.network.slot = ESCROW_SWITCH_SLOT - 1;
  const legacy = await s.build('marketplace_post_advert', { ...args, supplier_bond_lovelace: 3_000_000 });
  assertAdvert(legacy, ADVERT_ADDRESS, 3_000_000n, { ...terms, supplier_pkh: signerHash, status, supplier_bond_lovelace: 3_000_000n });
  assert.equal(legacy.facts.detail_hash_source, 'empty');
}
