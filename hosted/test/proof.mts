import assert from 'node:assert/strict';
import {
  CML, Data, createCostModels, toScriptRef, utxoToTransactionInput, utxoToTransactionOutput,
  type UTxO,
} from '@lucid-evolution/lucid';
import { fixtureProtocolParameters } from '../../packages/builder/test/fixtures/fixture-provider.ts';
import { UPLC } from '../../packages/builder/test/fixtures/uplc-node.fixture.ts';
import { deriveActivityTokenName, deriveCritiqueTokenName, deriveEndorsementTokenName, deriveProposalTokenName } from '../../packages/builder/src/vector/gov-codec.ts';
import { identifierFromSeed } from '../../packages/builder/src/vector/identity-chain.ts';
import { TOKEN_PREFIX } from '../../packages/builder/src/vector/jury-codec.ts';
import { loadConfig } from '../../packages/signer/test/reference/config.ts';
import { decodeTransaction, type DecodedTx } from '../../packages/signer/test/reference/decode.ts';
import { evaluate, type InputResolution, type PolicyDecision as SignerDecision, type ResolvedOutput, type SpendLimits } from '../../packages/signer/test/reference/policy.ts';
import { signTransaction } from '../../packages/signer/test/reference/sign.ts';

const pp = fixtureProtocolParameters();
const costModels = createCostModels(pp.costModels);
const costModelBytes = costModels.to_cbor_bytes();
const linear = CML.LinearFee.new(BigInt(pp.minFeeA), BigInt(pp.minFeeB), BigInt(pp.minFeeRefScriptCostPerByte));
const prices = CML.ExUnitPrices.new(CML.Rational.new(577n, 10_000n), CML.Rational.new(721n, 10_000_000n));
const slotMs = 1000;
const day = 86_400_000n;

function items<T>(list: { len(): number; get(i: number): T } | undefined): T[] {
  return list ? Array.from({ length: list.len() }, (_, i) => list.get(i)) : [];
}
const ref = (u: UTxO) => `${u.txHash}#${u.outputIndex}`;
const decodedRef = (i: { txHash: string; index: number }) => `${i.txHash}#${i.index}`;
const cmlRef = (i: CML.TransactionInput) => `${i.transaction_id().to_hex()}#${i.index()}`;
const credential = (u: UTxO) => CML.Address.from_bech32(u.address).payment_cred();
const keyOf = (u: UTxO) => credential(u)?.as_pub_key()?.to_hex() ?? null;
const cmp = (a: string, b: string) => a < b ? -1 : a > b ? 1 : 0;
const byOutRef = (a: UTxO, b: UTxO) => cmp(a.txHash, b.txHash) || a.outputIndex - b.outputIndex;
const byMeaning = <T,>(a: T[]) => a.sort((x, y) => cmp(JSON.stringify(x), JSON.stringify(y)));

type Balance = Map<string, bigint>;
function add(balance: Balance, unit: string, qty: bigint) {
  const next = (balance.get(unit) ?? 0n) + qty;
  if (next === 0n) balance.delete(unit);
  else balance.set(unit, next);
}
function addUtxo(balance: Balance, utxo: UTxO, sign = 1n) {
  for (const [unit, qty] of Object.entries(utxo.assets)) add(balance, unit, sign * qty);
}
function addOutput(balance: Balance, output: DecodedTx['outputs'][number], sign = 1n) {
  add(balance, 'lovelace', sign * output.lovelace);
  for (const { unit, quantity } of output.assets) add(balance, unit, sign * quantity);
}

function bodyMint(body: CML.TransactionBody) {
  const mint = body.mint();
  const policies = items(mint?.keys()).sort((a, b) => cmp(a.to_hex(), b.to_hex()));
  const assets: Balance = new Map();
  for (const policy of policies) {
    const names = mint!.get_assets(policy)!;
    for (const name of items(names.keys())) assets.set(policy.to_hex() + name.to_hex(), names.get(name)!);
  }
  return { policies: policies.map(p => p.to_hex()), assets };
}

function checkOutput(output: CML.TransactionOutput, what: string) {
  const amount = output.amount();
  assert.ok(amount.coin() >= CML.min_ada_required(output, pp.coinsPerUtxoByte), `${what} below minimum UTxO value`);
  assert.ok(amount.to_cbor_bytes().length <= pp.maxValSize, `${what} exceeds maximum value size`);
}

function checkCollateral(body: CML.TransactionBody, decoded: DecodedTx, collateral: UTxO[], changeAddress: string, phaseTwo: boolean) {
  if (phaseTwo) assert.ok(collateral.length > 0, 'Plutus transaction without collateral');
  assert.ok(collateral.length <= pp.maxCollateralInputs, 'too many collateral inputs');
  const total = body.total_collateral();
  const returned = decoded.collateralReturn;
  if (!collateral.length) {
    assert.ok(!returned && (total ?? 0n) === 0n, 'collateral return or charge without collateral');
    return;
  }
  const value: Balance = new Map();
  for (const u of collateral) {
    assert.ok(keyOf(u), `collateral ${ref(u)} is not key-locked`);
    addUtxo(value, u);
  }
  if (returned) {
    assert.equal(returned.address, changeAddress, 'collateral return is not to the wallet');
    checkOutput(body.collateral_return()!, 'collateral return');
    addOutput(value, returned, -1n);
  }
  const charge = value.get('lovelace') ?? 0n;
  value.delete('lovelace');
  assert.equal(value.size, 0, `collateral does not return all native assets: ${[...value.keys()]}`);
  assert.equal(total ?? charge, charge, 'incorrect total collateral');
  assert.ok(charge * 100n >= decoded.fee * BigInt(pp.collateralPercentage), 'collateral below protocol minimum');
}

function checkValidity(body: CML.TransactionBody, facts: any, zero: number) {
  const lower = body.validity_interval_start(), upper = body.ttl();
  if (lower !== undefined && upper !== undefined) assert.ok(lower < upper, 'empty validity interval');
  for (const [field, slot] of [['valid_from', lower], ['valid_to', upper]] as const) {
    if (!(field in facts)) continue;
    assert.ok(Number.isSafeInteger(facts[field]) && facts[field] >= zero, `invalid ${field} fact`);
    assert.equal(slot, BigInt(Math.floor((facts[field] - zero) / slotMs)), `${field} does not describe the body`);
  }
  return { lower: lower !== undefined, upper: upper !== undefined };
}

export const alreadySpent = 4_000_000n;
const claimLimits: SpendLimits = { perTxLovelace: 50_340_000n, dailyLovelace: 100_000_000n };
export const policyModes = ['resolved', 'unresolved'] as const;
type PolicyMode = typeof policyModes[number];
type PolicyRun = (limits: SpendLimits) => SignerDecision;
interface Boundary { at: boolean; belowPerTx: boolean; belowDaily: boolean }

function boundary(outflow: bigint, run: PolicyRun): Boundary {
  const exact = { perTxLovelace: outflow, dailyLovelace: alreadySpent + outflow };
  return {
    at: run(exact).allowed,
    belowPerTx: run({ ...exact, perTxLovelace: outflow - 1n }).allowed,
    belowDaily: run({ ...exact, dailyLovelace: exact.dailyLovelace - 1n }).allowed,
  };
}

type BudgetDecision = 'allowed' | 'per-tx' | 'daily';
export type SpendTrial = {
  name: string;
  limits: SpendLimits;
  defaults: boolean;
  legacyAllowed: boolean;
  outcome: BudgetDecision | 'unknown-collateral' | 'invalid-cap';
};

function atLimits(outflow: bigint, limits: SpendLimits): BudgetDecision {
  if (outflow > limits.perTxLovelace) return 'per-tx';
  if (alreadySpent + outflow > limits.dailyLovelace) return 'daily';
  return 'allowed';
}

function spendTrials(run: PolicyRun, defaultLimits: SpendLimits, legacy: bigint, conservative: bigint | null,
  reference: PolicyDecision | undefined, context: string): SpendTrial[] {
  const trials: SpendTrial[] = [];
  const tested = new Set<string>();
  function add(name: string, limits: SpendLimits, defaults = false) {
    const key = `${defaults}:${limits.perTxLovelace}:${limits.dailyLovelace}`;
    if (tested.has(key)) return;
    tested.add(key);
    const legacyAllowed = run(limits).allowed;
    assert.equal(legacyAllowed, atLimits(legacy, limits) === 'allowed', `${context} ${name}: 3.0.1 decision`);
    // A zero debit has no valid per-transaction cap one lovelace below it.
    // Check rejection of the negative configuration, not a spend decision.
    const outcome = limits.perTxLovelace < 0n ? 'invalid-cap'
      : conservative === null ? 'unknown-collateral' : atLimits(conservative, limits);
    assert.ok(outcome !== 'allowed' || legacyAllowed, `${context} ${name}: Go must not allow more than 3.0.1`);
    trials.push({ name, limits, defaults, legacyAllowed, outcome });
  }
  add('default', defaultLimits, true);
  add('50.34 AP3X', claimLimits);

  const nonBinding = 45_000_000_000_000_000n;
  function around(label: string, outflow: bigint | null | undefined) {
    if (outflow == null) return; // With no finite bound, exercise every legacy cap and require refusal.
    add(`${label} per-tx exact`, { perTxLovelace: outflow, dailyLovelace: nonBinding });
    add(`${label} per-tx minus one`, { perTxLovelace: outflow - 1n, dailyLovelace: nonBinding });
    add(`${label} daily exact`, { perTxLovelace: nonBinding, dailyLovelace: alreadySpent + outflow });
    add(`${label} daily minus one`, { perTxLovelace: nonBinding, dailyLovelace: alreadySpent + outflow - 1n });
  }
  around('3.0.1', legacy);
  around('conservative', conservative);
  // Use the same numerical caps on both builds, even if funding and fees
  // change the debit. Also check the Go build's own exact thresholds.
  around('TS builder 3.0.1', reference?.outflow);
  around('TS builder conservative', reference?.goOutflow);
  return trials;
}

type PolicyDecision = {
  rule: SignerDecision['rule'];
  outflow: bigint;
  goOutflow: bigint | null; // Only resolution can bound undeclared collateral.
  atDefault: boolean;
  at50_34: boolean;
  boundary: Boundary;
  trials: SpendTrial[];
};

type SignerEvidence = {
  inputLovelace: bigint;
  inputRefs: string[];
  validDebit: bigint;
  collateralDebit: bigint;
  collateralRefs: string[];
  feeFloor: bigint;
  outsideSponsorAndSigner: bigint;
};

type SignerPolicyProof = {
  keyHash: string;
  address: string;
  evidence: SignerEvidence;
} & Record<PolicyMode, PolicyDecision>;

export type BuildPolicyProof = {
  defaultLimits: SpendLimits;
  fee: bigint;
  sponsorInputLovelace: bigint;
  sponsorInputRefs: string[];
  sponsorReturn: bigint;
  signers: SignerPolicyProof[];
};

type PolicyComparison = { key: string; reference?: BuildPolicyProof };

function checkPolicy(body: CML.TransactionBody, decoded: DecodedTx, spent: UTxO[], collateral: UTxO[],
  changeAddress: string, wallet: string, required: ReadonlySet<string>, keys: Map<string, CML.PrivateKey>,
  checkClaim: boolean, comparison?: PolicyComparison) {
  const outputs = new Map<string, ResolvedOutput>();
  for (const u of [...spent, ...collateral]) outputs.set(ref(u), { address: u.address, paymentKeyHash: keyOf(u), lovelace: u.assets.lovelace });
  const defaultLimits = loadConfig({ VECTOR_SIGNER_PRIVATE_KEY: keys.get(wallet)!.to_bech32(), VECTOR_SIGNER_ADDRESS: changeAddress }).limits;
  const network = CML.Address.from_bech32(changeAddress).network_id();
  const sum = (rows: UTxO[]) => rows.reduce((n, u) => n + u.assets.lovelace, 0n);
  const sponsorInputs = spent.filter(u => outputs.get(ref(u))!.paymentKeyHash === wallet);
  const sponsorReturn = decoded.outputs.reduce((n, o) => o.address === changeAddress ? n + o.lovelace : n, 0n);
  const collateralTotal = body.total_collateral();
  // verifyBuild rejects certificates and proposals, so no deposits apply.
  const donation = body.donation() ?? 0n;
  const policy: BuildPolicyProof = { defaultLimits, fee: decoded.fee, sponsorInputLovelace: sum(sponsorInputs),
    sponsorInputRefs: sponsorInputs.map(ref), sponsorReturn, signers: [] };
  const reference = comparison?.reference;
  const keyHashes = [...required].sort();
  if (reference) {
    assert.deepEqual(reference.signers.map(s => s.keyHash), keyHashes, 'policy signer set differs from the reference');
    assert.deepEqual(policy.defaultLimits, reference.defaultLimits, 'policy checks use different default caps');
  }
  const paired: object[] = [];
  const findings: (() => void)[] = [];
  for (const [i, keyHash] of keyHashes.entries()) {
    const walletKey = keyHash === wallet;
    const address = walletKey ? changeAddress : CML.EnterpriseAddress.new(network,
      CML.Credential.new_pub_key(CML.Ed25519KeyHash.from_hex(keyHash))).to_address().to_bech32();
    const resolved: InputResolution = { resolved: true, signerKeyHash: keyHash, outputs };
    const ownSpent = walletKey ? sponsorInputs : spent.filter(u => outputs.get(ref(u))!.paymentKeyHash === keyHash);
    const ownCollateral = collateral.filter(u => outputs.get(ref(u))!.paymentKeyHash === keyHash);
    const inputLovelace = sum(ownSpent);
    let ownReturn = 0n, outsideSponsorAndSigner = 0n, reward = 0n;
    for (const o of decoded.outputs) {
      if (o.address === address) ownReturn += o.lovelace;
      else if (o.address !== changeAddress) outsideSponsorAndSigner += o.lovelace;
    }
    for (const w of decoded.withdrawals) if (w.keyHash === keyHash) reward += w.lovelace;
    const collateralReturn = decoded.collateralReturn?.address === address ? decoded.collateralReturn.lovelace : 0n;
    const evidence = {
      inputLovelace, inputRefs: ownSpent.map(ref), validDebit: inputLovelace + reward - ownReturn,
      collateralDebit: sum(ownCollateral) - collateralReturn, collateralRefs: ownCollateral.map(ref).sort(),
      feeFloor: ownSpent.length || ownCollateral.length ? decoded.fee : 0n, outsideSponsorAndSigner,
    };
    const assetMovements = decoded.outputs.flatMap(o => o.address === address ? [] : o.assets.map(a => ({ ...a, toAddress: o.address })));
    const expectedOwn = [evidence.validDebit, evidence.collateralDebit, evidence.feeFloor].reduce((n, risk) => n > risk ? n : risk, 0n);
    const expectedFallback = outsideSponsorAndSigner + (walletKey ? 0n : sponsorReturn) + decoded.fee;
    const successBound = expectedFallback + donation;
    const failureBound = (collateralTotal ?? 0n) + (decoded.collateralReturn?.lovelace ?? 0n) - collateralReturn;
    const offlineBound = collateral.length && collateralTotal === undefined ? null
      : successBound > failureBound ? successBound : failureBound;
    const verify = (mode: PolicyMode, expected: bigint, goOutflow: bigint | null, resolution?: InputResolution): PolicyDecision => {
      const run: PolicyRun = limits => evaluate(decoded, [address], limits, alreadySpent, resolution);
      const fixed = run(defaultLimits);
      const at50_34 = run(claimLimits);
      const rule = mode === 'resolved' ? 'own-inputs' : 'all-outputs';
      assert.equal(fixed.rule, rule);
      assert.equal(fixed.netOutflowLovelace, expected, `${keyHash} ${mode}: signer outflow`);
      assert.deepEqual(fixed.assetMovements, assetMovements, `${keyHash} ${mode}: signer asset movements`);
      const ownBoundary = boundary(expected, run);
      assert.deepEqual(ownBoundary, { at: true, belowPerTx: false, belowDaily: false },
        `${keyHash} ${mode}: signer cap boundary`);
      const context = `${comparison?.key ?? decoded.txHashHex}: ${keyHash} ${mode}`;
      const trials = spendTrials(run, defaultLimits, expected, goOutflow, reference?.signers[i][mode], context);
      const decision: PolicyDecision = { rule, outflow: expected, goOutflow, atDefault: fixed.allowed,
        at50_34: at50_34.allowed, boundary: ownBoundary, trials };
      if (reference) {
        const before = reference.signers[i];
        const previous = before[mode];
        const common = previous.outflow === expected ? ownBoundary : boundary(previous.outflow, run);
        if (previous.outflow !== expected || previous.atDefault !== decision.atDefault || previous.at50_34 !== decision.at50_34) {
          const note = {
            keyHash, mode, outflow: { ts: previous.outflow, go: expected },
            defaultAllowed: { ts: previous.atDefault, go: decision.atDefault },
            at50_34: { ts: previous.at50_34, go: decision.at50_34 },
            allowedAtTsBoundary: { cap: previous.outflow, ts: previous.boundary, go: common },
            fee: { ts: reference.fee, go: policy.fee },
            signer: { ts: before.evidence, go: evidence },
            sponsor: { ts: { inputs: reference.sponsorInputRefs, value: reference.sponsorInputLovelace, returned: reference.sponsorReturn },
              go: { inputs: policy.sponsorInputRefs, value: policy.sponsorInputLovelace, returned: policy.sponsorReturn } },
          };
          paired.push(note);
          findings.push(() => {
            const feeDelta = policy.fee - reference.fee;
            const delta = expected - previous.outflow;
            if (delta !== 0n && mode === 'unresolved') {
              // A co-signer counts the sponsor's change in fallback mode.
              // Fee and change trade off, so only different sponsor funding
              // can change this amount if the non-sponsor payouts agree.
              assert.equal(evidence.outsideSponsorAndSigner, before.evidence.outsideSponsorAndSigner, `${context}: different non-sponsor payouts`);
              assert.equal(delta, walletKey ? feeDelta : policy.sponsorInputLovelace - reference.sponsorInputLovelace,
                `${context}: outflow change does not match fee or sponsor input change`);
            } else if (delta !== 0n) {
              const validDelta = evidence.validDebit - before.evidence.validDebit;
              const inputDelta = evidence.inputLovelace - before.evidence.inputLovelace;
              const collateralDelta = evidence.collateralDebit - before.evidence.collateralDebit;
              const feeFloorDelta = evidence.feeFloor - before.evidence.feeFloor;
              const feeShare = walletKey ? feeDelta : 0n;
              assert.ok(validDelta === 0n || validDelta === feeShare || (inputDelta !== 0n && validDelta === inputDelta + feeShare),
                `${context}: successful debit changed without matching fee or spend evidence`);
              assert.ok(validDelta || collateralDelta || feeFloorDelta, `${context}: outflow changed without a change in spend, collateral or fee`);
            }
            assert.equal(decision.atDefault, previous.atDefault, `${context}: default policy decision changed`);
            assert.equal(decision.at50_34, previous.at50_34, `${context}: 50.34 AP3X cap decision changed`);
          });
        }
        assert.deepEqual(common, { at: expected <= previous.outflow, belowPerTx: expected < previous.outflow,
          belowDaily: expected < previous.outflow }, `${context}: decisions at the reference caps`);
      }
      if (checkClaim && walletKey) {
        findings.push(() => assert.equal(at50_34.allowed, true, `50 AP3X claim at the 50.34 AP3X cap (${mode}): ${at50_34.reason}`));
      }
      return decision;
    };
    policy.signers.push({ keyHash, address, evidence,
      resolved: verify('resolved', expectedOwn, expectedOwn, resolved),
      unresolved: verify('unresolved', expectedFallback, offlineBound) });
  }
  if (paired.length && process.env.VECTOR_COMPARE_COSTS) console.log(JSON.stringify({ policy: comparison!.key, defaultLimits, claimLimits, alreadySpent, changed: paired },
    (_key, value) => typeof value === 'bigint' ? value.toString() : value));
  for (const check of findings) check();
  return policy;
}

type ScriptUse = { tag: CML.RedeemerTag; index: number; script: CML.Script; input?: UTxO };
const pointer = (tag: CML.RedeemerTag, index: bigint | number) => `${tag}:${index}`;

function checkPlutus(tx: CML.Transaction, total: UTxO[], uses: ScriptUse[], zero: number) {
  const ws = tx.witness_set();
  const redeemers = ws.redeemers();
  const rows = items(redeemers?.to_flat_format());
  const plutus = uses.filter(use => use.script.language() !== undefined);
  const languages = [...new Set(plutus.map(use => use.script.language()!))].sort((a, b) => a - b);
  const langs = CML.LanguageList.new();
  for (const lang of languages) langs.add(lang);
  const datums = ws.plutus_datums() ?? CML.PlutusDataList.new();
  const integrity = redeemers || datums.len()
    ? CML.calc_script_data_hash(redeemers ?? CML.Redeemers.new_map_redeemer_key_to_redeemer_val(CML.MapRedeemerKeyToRedeemerVal.new()), datums, costModels, langs)
    : undefined;
  assert.equal(tx.body().script_data_hash()?.to_hex(), integrity?.to_hex(), 'incorrect script data hash');
  const declared = new Map(rows.map(r => [pointer(r.tag(), r.index()), r]));
  assert.equal(declared.size, rows.length, 'duplicate redeemer pointer');
  assert.deepEqual([...declared.keys()].sort(), plutus.map(u => pointer(u.tag, u.index)).sort(), 'redeemers do not cover the required Plutus scripts');
  if (!plutus.length) return declared;
  const result = UPLC.eval_phase_two_raw(tx.to_cbor_bytes(),
    total.map(u => utxoToTransactionInput(u).to_cbor_bytes()), total.map(u => utxoToTransactionOutput(u).to_cbor_bytes()),
    costModelBytes, pp.maxTxExSteps, pp.maxTxExMem, BigInt(zero), 0n, slotMs);
  assert.equal(result.length, declared.size);
  const seen = new Set<string>();
  let mem = 0n, cpu = 0n;
  for (const bytes of result) {
    const evaluated = CML.LegacyRedeemer.from_cbor_bytes(bytes);
    const key = pointer(evaluated.tag(), evaluated.index());
    const paid = declared.get(key)?.ex_units();
    assert.ok(paid && !seen.has(key), `unexpected UPLC result for ${key}`);
    seen.add(key);
    const used = evaluated.ex_units();
    assert.ok(paid.mem() >= used.mem() && paid.steps() >= used.steps(), `underpaid execution budget for ${key}`);
    mem += paid.mem(); cpu += paid.steps();
  }
  assert.ok(mem <= pp.maxTxExMem && cpu <= pp.maxTxExSteps, 'execution budget exceeds protocol maximum');
  return declared;
}

type Meaning = null | boolean | number | string | Meaning[];
function metadatum(data: CML.TransactionMetadatum): Meaning {
  const map = data.as_map();
  if (map) return ['map', byMeaning(items(map.keys()).map(k => [metadatum(k), items(map.get_all(k)).map(metadatum)]))];
  const list = data.as_list();
  if (list) return ['list', items(list).map(metadatum)];
  const bytes = data.as_bytes();
  if (bytes) return ['bytes', Buffer.from(bytes).toString('hex')];
  const integer = data.as_int();
  return integer ? ['integer', integer.to_str()] : ['text', data.as_text()!];
}

function normalize(state: UTxO[], history: UTxO[], changeAddress: string, facts: any, clockZero?: number) {
  const names = new Map<string, string>();
  const origins = new Map<string, string>();
  const seeds = [...state, ...history];
  const who = facts.endorser_did ?? facts.agent_did;
  const endorser = typeof who === 'string' ? who.replace(/^did:vector:/, '') : '';
  for (const u of seeds) {
    const origin = u.address === changeAddress && !u.datum && !u.datumHash && !u.scriptRef
      ? 'wallet' : `${u.address}#${u.outputIndex}`;
    origins.set(ref(u), origin);
    const id = identifierFromSeed(u);
    names.set(id, `@id:${origin}`);
    names.set(deriveActivityTokenName(id), `@activity:${origin}`);
    for (const [label, prefix] of Object.entries(TOKEN_PREFIX)) names.set(prefix + id.slice(0, 56), `@${label}:${origin}`);
    names.set(deriveProposalTokenName(u.txHash, u.outputIndex), `@proposal:${origin}`);
    names.set(deriveCritiqueTokenName(u.txHash, u.outputIndex), `@critique:${origin}`);
  }
  if (/^[0-9a-f]{64}$/.test(endorser)) {
    for (const u of seeds) names.set(deriveEndorsementTokenName(endorser, u), `@endorsement:${names.get(endorser) ?? endorser}:${origins.get(ref(u))}`);
  }
  const normalizedBytes = (hex: string) => names.get(hex) ?? hex;
  // The processes build at different times. Omit absolute clock values from
  // the Plutus data comparison, but prove the original bytes with CML and UPLC.
  // Compare ledger value quantities separately and exactly.
  const firstTime = clockZero === undefined ? null : BigInt(Math.max(clockZero, Date.UTC(2000, 0, 1)));
  const lastTime = firstTime === null ? 0n : firstTime + 100n * 365n * day;
  const visit = (data: Data): Meaning => {
    if (typeof data === 'string') return ['bytes', normalizedBytes(data)];
    if (typeof data === 'bigint') return firstTime !== null && data >= firstTime && data < lastTime
      ? ['time'] : ['integer', data.toString()];
    if (Array.isArray(data)) return ['array', data.map(visit)];
    if (data instanceof Map) return ['map', byMeaning([...data].map(([k, v]) => [visit(k), visit(v)]))];
    const [hash, index] = data.fields;
    if (data.index === 0 && data.fields.length === 2 && typeof hash === 'string' && typeof index === 'bigint') {
      const origin = origins.get(`${hash}#${index}`);
      if (origin !== undefined) return ['outref', origin];
    }
    return ['constructor', data.index, data.fields.map(visit)];
  };
  const assets = (value: Iterable<readonly [string, bigint]>) => byMeaning(Array.from(value, ([unit, amount]) => [
    unit === 'lovelace' ? unit : `${unit.slice(0, 56)}${normalizedBytes(unit.slice(56))}`, amount.toString(),
  ]));
  const datum = (inline: string | undefined | null, hash: string | undefined | null) => inline
    ? visit(Data.from(inline)) : hash ? ['datum hash', hash] : null;
  const script = (s: CML.Script | undefined) => s ? [s.kind(), s.hash().to_hex()] : null;
  const utxo = (u: UTxO) => ({ address: u.address, value: assets(Object.entries(u.assets)),
    datum: datum(u.datum, u.datumHash), script: script(u.scriptRef ? toScriptRef(u.scriptRef) : undefined) });
  return { assets, datum, script, utxo };
}

export async function verifyBuild(hex: string, facts: any, state: UTxO[], changeAddress: string, keys: Map<string, CML.PrivateKey>, zero: number,
  history: UTxO[] = [], comparison?: PolicyComparison) {
  const decoded = decodeTransaction(hex);
  assert.equal(decoded.txHashHex, facts.tx_hash);
  assert.equal(decoded.fee.toString(), facts.fee);
  assert.ok(decoded.isValid, 'builder marked the transaction invalid');
  assert.deepEqual(decoded.witnessKeyHashes, [], 'unsigned build already has key witnesses');
  const tx = CML.Transaction.from_cbor_hex(hex), body = tx.body(), ws = tx.witness_set();
  assert.equal(ws.bootstrap_witnesses()?.len() ?? 0, 0, 'unexpected bootstrap witnesses');
  // The hosted tools use eUTXO scripts for governance, not Conway certificates, votes or proposals.
  assert.equal(body.certs()?.len() ?? 0, 0, 'unexpected certificate');
  assert.equal(body.voting_procedures()?.keys().len() ?? 0, 0, 'unexpected ledger vote');
  assert.equal(body.proposal_procedures()?.len() ?? 0, 0, 'unexpected ledger proposal');
  const validity = checkValidity(body, facts, zero);
  const aux = tx.auxiliary_data();
  assert.equal(body.auxiliary_data_hash()?.to_hex(), aux && CML.hash_auxiliary_data(aux).to_hex(), 'incorrect auxiliary data hash');
  const ledger = new Map(state.map(u => [ref(u), u]));
  assert.equal(ledger.size, state.length, 'duplicate fixture UTxO');
  const resolveInputs = (refs: string[], kind: string) => {
    assert.equal(new Set(refs).size, refs.length, `duplicate ${kind} input`);
    return refs.map(key => {
      const u = ledger.get(key);
      assert.ok(u, `unresolved ${kind} input ${key}`);
      return u;
    });
  };
  const spent = resolveInputs(decoded.inputs.map(decodedRef), 'spent').sort(byOutRef);
  const references = resolveInputs(items(body.reference_inputs()).map(cmlRef), 'reference');
  const collateral = resolveInputs(decoded.collateralInputs.map(decodedRef), 'collateral');
  assert.ok(spent.length > 0, 'a transaction must spend an input');
  const { policies, assets: mint } = bodyMint(body);
  const total = [...new Map([...spent, ...references].map(u => [ref(u), u])).values()];
  const scripts = new Map<string, CML.Script>();
  const addScript = (s: CML.Script) => scripts.set(s.hash().to_hex(), s);
  let refBytes = 0;
  for (const u of total) {
    if (!u.scriptRef) continue;
    const s = toScriptRef(u.scriptRef);
    addScript(s);
    // Charge every distinct spent/reference output, even if no redeemer uses it.
    refBytes += s.as_native()?.to_cbor_bytes().length ?? s.as_plutus_v1()?.to_raw_bytes().length
      ?? s.as_plutus_v2()?.to_raw_bytes().length ?? s.as_plutus_v3()!.to_raw_bytes().length;
  }
  for (const s of items(ws.native_scripts())) addScript(CML.Script.new_native(s));
  for (const s of items(ws.plutus_v1_scripts())) addScript(CML.Script.new_plutus_v1(s));
  for (const s of items(ws.plutus_v2_scripts())) addScript(CML.Script.new_plutus_v2(s));
  for (const s of items(ws.plutus_v3_scripts())) addScript(CML.Script.new_plutus_v3(s));

  const walletAddress = CML.Address.from_bech32(changeAddress);
  const wallet = walletAddress.payment_cred()?.as_pub_key()?.to_hex();
  assert.ok(wallet, 'fixture wallet has no payment key');
  const required = new Set(items(body.required_signers()).map(h => h.to_hex()));
  const uses: ScriptUse[] = [];
  const useScript = (tag: CML.RedeemerTag, index: number, hash: string, input?: UTxO) => {
    const script = scripts.get(hash);
    assert.ok(script, `missing script ${hash} for ${pointer(tag, index)}`);
    uses.push({ tag, index, script, input });
  };
  for (const [index, u] of spent.entries()) {
    const c = credential(u), pub = c?.as_pub_key();
    if (pub) required.add(pub.to_hex());
    else {
      const hash = c?.as_script()?.to_hex();
      assert.ok(hash, `unrecognised credential for ${ref(u)}`);
      useScript(CML.RedeemerTag.Spend, index, hash, u);
    }
  }
  for (const u of collateral) {
    const hash = keyOf(u);
    assert.ok(hash, `collateral ${ref(u)} is not key-locked`);
    required.add(hash);
  }
  for (const [index, policy] of policies.entries()) useScript(CML.RedeemerTag.Mint, index, policy);
  const withdrawals = body.withdrawals();
  const rewardAccounts = items(withdrawals?.keys()).map(account => ({ account, bytes: account.to_address().to_raw_bytes() }));
  // Redeemer indices use ledger order, not the CBOR map's order: network,
  // script before key, then credential hash.
  rewardAccounts.sort((a, b) => (a.bytes[0] & 15) - (b.bytes[0] & 15) ||
    (b.bytes[0] >> 4) - (a.bytes[0] >> 4) || Buffer.compare(a.bytes, b.bytes));
  for (const [index, { account }] of rewardAccounts.entries()) {
    const c = account.payment(), pub = c.as_pub_key();
    if (pub) required.add(pub.to_hex());
    else useScript(CML.RedeemerTag.Reward, index, c.as_script()!.to_hex());
  }

  const declaredSigners: string[] = facts.required_signers.map((s: { key_hash: string }) => s.key_hash);
  assert.equal(new Set(declaredSigners).size, declaredSigners.length, 'duplicate advertised signer');
  const native = uses.flatMap(u => u.script.as_native() ?? []);
  const nativeKeys = new Set(native.flatMap(s => items(s.get_required_signers()).map(k => k.to_hex())));
  const nativeWorks = (hashes: string[]) => {
    if (!native.length) return true;
    const list = CML.Ed25519KeyHashList.new();
    for (const hash of hashes) list.add(CML.Ed25519KeyHash.from_hex(hash));
    return native.every(s => s.verify(body.validity_interval_start(), body.ttl(), list));
  };
  assert.ok(nativeWorks(declaredSigners), 'native script not satisfied by advertised signers');
  for (const hash of declaredSigners) {
    if (nativeKeys.has(hash) && !nativeWorks(declaredSigners.filter(h => h !== hash))) required.add(hash);
  }
  assert.ok(required.has(wallet), 'wallet key is not required by the transaction body or its inputs');
  assert.deepEqual(new Set(declaredSigners), required, 'incorrect advertised signer set');

  let signed = hex;
  const signingSteps: { keyHash: string; signed: string }[] = [];
  for (const hash of required) {
    const key = keys.get(hash);
    assert.ok(key, `fixture has no signing key ${hash}`);
    const result = signTransaction(signed, key.to_bech32());
    assert.equal(result.txHashHex, decoded.txHashHex);
    signed = result.signedCborHex;
    signingSteps.push({ keyHash: hash, signed });
  }
  const signedTx = CML.Transaction.from_cbor_hex(signed), signedWs = signedTx.witness_set();
  assert.equal(signedTx.body().to_cbor_hex(), body.to_cbor_hex(), 'signer changed the body bytes');
  assert.equal(signedTx.is_valid(), tx.is_valid(), 'signer changed is_valid');
  assert.equal(signedTx.auxiliary_data()?.to_cbor_hex(), aux?.to_cbor_hex(), 'signer changed the auxiliary data');
  const hashBytes = Buffer.from(decoded.txHashHex, 'hex');
  const signatureHashes = items(signedWs.vkeywitnesses()).map(w => {
    assert.ok(w.vkey().verify(hashBytes, w.ed25519_signature()), 'invalid verification key witness');
    return w.vkey().hash().to_hex();
  });
  assert.equal(signatureHashes.length, required.size);
  assert.deepEqual(new Set(signatureHashes), required, 'incorrect signed witness set');

  const minimum = CML.min_fee(signedTx, linear, prices, BigInt(refBytes));
  assert.ok(decoded.fee >= minimum, `fee ${decoded.fee} below signed minimum ${minimum}`);
  const size = signed.length / 2;
  assert.ok(size <= pp.maxTxSize, `signed size ${size} exceeds maximum transaction size`);
  const cost = { fee: Number(decoded.fee), minimum: Number(minimum), size, refBytes };
  const redeemers = checkPlutus(signedTx, total, uses, zero);
  checkCollateral(body, decoded, collateral, changeAddress, redeemers.size > 0);
  ws.set_vkeywitnesses(CML.VkeywitnessList.new());
  signedWs.set_vkeywitnesses(CML.VkeywitnessList.new());
  assert.equal(signedWs.to_canonical_cbor_hex(), ws.to_canonical_cbor_hex(), 'signer changed non-key witnesses');

  const balance: Balance = new Map(mint), walletNet: Balance = new Map();
  for (const u of spent) {
    addUtxo(balance, u);
    if (u.address === changeAddress) addUtxo(walletNet, u, -1n);
  }
  for (const w of decoded.withdrawals) add(balance, 'lovelace', w.lovelace);
  add(balance, 'lovelace', -decoded.fee - (body.donation() ?? 0n));
  add(walletNet, 'lovelace', decoded.fee);
  const outputs = items(body.outputs());
  for (const [i, o] of decoded.outputs.entries()) {
    checkOutput(outputs[i], `output ${i}`);
    assert.equal(outputs[i].address().network_id(), walletAddress.network_id(), `output ${i} is on another network`);
    addOutput(balance, o, -1n);
    if (o.address === changeAddress) addOutput(walletNet, o);
  }
  assert.deepEqual([...balance], [], 'inputs, withdrawals and mint do not balance outputs, burns and fee');
  if (typeof facts.buyer_address === 'string' && facts.buyer_lovelace !== undefined) {
    assert.ok(decoded.outputs.some(o => o.address === facts.buyer_address && o.lovelace.toString() === String(facts.buyer_lovelace)), 'no output matches the advertised buyer payout');
  }
  if (typeof facts.supplier_pkh === 'string' && facts.supplier_lovelace !== undefined) {
    assert.ok(outputs.some(o => o.address().payment_cred()?.as_pub_key()?.to_hex() === facts.supplier_pkh &&
      o.amount().coin().toString() === String(facts.supplier_lovelace)), 'no output matches the advertised supplier payout');
  }
  for (const [field, value] of Object.entries(facts)) {
    if (field.endsWith('_output_index') && value !== null) {
      assert.ok(typeof value === 'number' && Number.isSafeInteger(value) && outputs[value], `no output at ${field}=${value}`);
    }
    if (typeof value === 'string' && value.startsWith(`${decoded.txHashHex}#`)) {
      const index = Number(value.slice(decoded.txHashHex.length + 1));
      assert.ok(Number.isInteger(index) && outputs[index], `no output at ${field}=${value}`);
    }
  }
  const checkClaim = typeof facts.claim_token === 'string' && facts.claim_utxo !== undefined && facts.challenge_token === undefined && String(facts.stake_lovelace) === '50000000';
  if (checkClaim) {
    const unit = [...mint].find(([unit, qty]) => unit.slice(56) === facts.claim_token && qty === 1n)?.[0];
    assert.ok(unit, 'claim token was not minted');
    const index = decoded.outputs.findIndex(o => o.lovelace === 50_000_000n && o.assets.some(a => a.unit === unit && a.quantity === 1n));
    assert.ok(index >= 0, 'claim output does not hold the advertised stake and token');
    assert.equal(facts.claim_utxo, `${decoded.txHashHex}#${index}`);
  }
  const policy = checkPolicy(body, decoded, spent, collateral, changeAddress, wallet, required, keys, checkClaim, comparison);
  const norm = normalize(state, history, changeAddress, facts, validity.lower || validity.upper ? zero : undefined);
  const metadata = aux?.metadata();
  const effects = {
    validity, signers: [...required].sort(),
    policy: policy.signers.map(s => [s.keyHash, ...policyModes.map(mode => ({
      rule: s[mode].rule, atDefault: s[mode].atDefault, at50_34: s[mode].at50_34,
    }))]),
    spent: byMeaning(spent.filter(u => u.address !== changeAddress || u.datum || u.datumHash || u.scriptRef).map(norm.utxo)),
    references: byMeaning(references.map(norm.utxo)),
    mint: norm.assets(mint), walletNet: norm.assets(walletNet),
    withdrawals: byMeaning(decoded.withdrawals.map(w => [w.rewardAddress, w.lovelace.toString()])),
    donation: String(body.donation() ?? 0n),
    payouts: byMeaning(outputs.flatMap((o, i) => {
      const datum = o.datum(), script = o.script_ref(), decodedOutput = decoded.outputs[i];
      if (decodedOutput.address === changeAddress && !datum && !script) return [];
      return [{ address: decodedOutput.address, value: norm.assets([['lovelace', decodedOutput.lovelace], ...decodedOutput.assets.map(a => [a.unit, a.quantity] as const)]),
        datum: norm.datum(datum?.as_datum()?.to_cbor_hex(), datum?.as_hash()?.to_hex()), script: norm.script(script) }];
    })),
    redeemers: byMeaning(uses.map(({ tag, index, script, input }) => ({ tag, script: norm.script(script), input: input ? norm.utxo(input) : null,
      data: norm.datum(redeemers.get(pointer(tag, index))?.data().to_cbor_hex(), null) }))),
    metadata: byMeaning(items(metadata?.labels()).map(label => [label.toString(), items(metadata!.get_all(label)).map(metadatum)])),
  };
  return { hex, decoded, body, facts, signed, signingSteps, cost, effects, policy };
}
