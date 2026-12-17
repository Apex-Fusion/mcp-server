// packages/builder/src/vector/build.ts
//
// Keyless transaction building - the core of the non-custodial split's
// builder side. Every function here takes an already-initialized Lucid
// instance whose wallet was selected with selectWallet.fromAddress (no key
// material anywhere in this package) and returns UNSIGNED CBOR. Signing
// happens on the user's local signer; submission via vector_submit_transaction.
import {
  Lucid, fromText, Data, applyDoubleCborEncoding, validatorToAddress,
  validatorToScriptHash,
} from '@lucid-evolution/lucid';
import type { LucidEvolution, Provider, SpendingValidator, TxBuilder, TxSignBuilder } from '@lucid-evolution/lucid';
import { lovelaceToAda, apexToLovelace } from '@apexfusion/vector-mcp-shared/tx';
import { CborGuardError, assertCborHexDepth } from '@apexfusion/vector-mcp-shared/cbor-depth';
import { addressDetails, assertDatumInput, assertScriptInput } from './guarded-decode.js';
import { readTransactionFee } from './tx-fee.js';
import type {
  TxOutput, VectorUnsignedBuildResult, VectorBuildDeployResult, VectorBuildInteractResult,
} from '@apexfusion/vector-mcp-shared/types';

/**
 * Initialize Lucid for keyless building: validate the change address, fetch
 * its UTxOs, and select an address-only wallet (spike-proven: PR-4 spike (a)).
 * Validation happens BEFORE any provider call so a bad address fails fast
 * and cheap.
 */
export async function lucidForAddress(provider: Provider, changeAddress: string): Promise<LucidEvolution> {
  try {
    addressDetails(changeAddress);
  } catch (err) {
    throw new Error(`Invalid change address: ${err instanceof Error ? err.message : String(err)}`);
  }
  const lucid = await Lucid(provider, 'Mainnet');
  const utxos = await lucid.utxosAt(changeAddress);
  if (utxos.length === 0) {
    throw new Error(`No UTxOs found at ${changeAddress} - the wallet is empty or the address is wrong`);
  }
  lucid.selectWallet.fromAddress(changeAddress, utxos);
  return lucid;
}

export function toBuildResult(completed: TxSignBuilder): VectorUnsignedBuildResult {
  const txJson = (completed as any).toJSON?.() ?? {};
  const fee = String(txJson?.body?.fee ?? '0');
  return {
    txCbor: completed.toCBOR(),
    txHash: completed.toHash(),
    fee,
    feeAda: lovelaceToAda(fee),
  };
}

/**
 * The fee that a transaction declares in its body, in lovelace: what vector_dry_run reports for a transaction it is given. The fee is
 * read from the bytes (tx-fee.ts) and no decoder library reads the transaction. The bytes are checked first: a transaction that is
 * nested deeper than 64 levels, or is not well-formed CBOR, is refused. A transaction whose fee can be read goes to the evaluation of
 * the node, and the node judges the rest of it. Throws a readable error when the bytes are refused or hold no fee.
 */
export function declaredFee(txCbor: string): string {
  try {
    assertCborHexDepth(txCbor, { what: 'txCbor', kind: 'transaction' });
    const fee = readTransactionFee(Buffer.from(txCbor, 'hex'));
    if (fee !== undefined) return fee.toString();
  } catch (err) {
    if (err instanceof CborGuardError && err.reason === 'depth') throw new Error(`${err.message} It cannot be evaluated.`);
  }
  throw new Error('txCbor does not decode as a transaction (expected the hex CBOR of a built transaction), so it cannot be evaluated.');
}

function requireValidRecipient(address: string): void {
  try {
    addressDetails(address);
  } catch (err) {
    throw new Error(`Invalid recipient address: ${err instanceof Error ? err.message : String(err)}`);
  }
}

/** The most levels of lists and maps in transaction metadata. The library that writes the metadata refuses a list in 63 lists. */
const MAX_METADATA_LEVELS = 63;

/** The most characters of one text of metadata. Lucid refuses a longer text. */
const MAX_METADATA_TEXT_CHARS = 64;

/** The most bytes of a transaction on Vector (the protocol parameter `max_tx_size`). */
const MAX_TRANSACTION_BYTES = 16_384;

/** A number of metadata is a whole number between minus this value and this value. The library that writes the metadata takes no other. */
const METADATA_NUMBER_BOUND = 2 ** 64;

/**
 * The metadata that the JSON text `json` gives. This function reads each value one time before Lucid gets the metadata: Lucid reads the
 * values below each list and each map again, and it repeats the metadata in a refusal. The function refuses metadata that no
 * transaction can hold: a value that is not a text of at most MAX_METADATA_TEXT_CHARS characters, a number, a list or a map (the rule of
 * Lucid), a number that is not whole or not between -METADATA_NUMBER_BOUND and METADATA_NUMBER_BOUND, more than MAX_METADATA_LEVELS
 * levels of lists and maps, and metadata of more than MAX_TRANSACTION_BYTES bytes (a value needs one byte or more, and a text needs one
 * more for each character).
 */
function metadataOf(json: string): Parameters<TxBuilder['attachMetadata']>[1] {
  const metadata: unknown = JSON.parse(json);
  let bytes = 0;
  const open: Array<{ items: unknown[]; level: number }> = [];
  const read = (value: unknown, level: number): void => {
    if (typeof value === 'string') {
      if (value.length > MAX_METADATA_TEXT_CHARS) {
        throw new Error(`The metadata has a text of ${value.length} characters, and a text of metadata has at most ${MAX_METADATA_TEXT_CHARS}.`);
      }
      bytes += value.length;
    } else if (typeof value === 'object' && value !== null) {
      if (level >= MAX_METADATA_LEVELS) throw new Error(`The metadata has more than ${MAX_METADATA_LEVELS} levels of lists and maps.`);
      open.push({ items: Array.isArray(value) ? value : Object.entries(value).flat(), level: level + 1 });
    } else if (typeof value !== 'number') {
      throw new Error(`The metadata has the value ${String(value)}, and a value of metadata is a text, a number, a list or a map.`);
    } else if (!Number.isInteger(value) || Math.abs(value) >= METADATA_NUMBER_BOUND) {
      throw new Error(`The metadata has the number ${value}, and a number of metadata is a whole number between -2^64 and 2^64.`);
    }
    bytes += 1;
    if (bytes > MAX_TRANSACTION_BYTES) {
      throw new Error(`The metadata needs more than ${MAX_TRANSACTION_BYTES} bytes, and a transaction has at most ${MAX_TRANSACTION_BYTES}.`);
    }
  };
  read(metadata, 0);
  for (let next = open.pop(); next !== undefined; next = open.pop()) {
    for (const item of next.items) read(item, next.level);
  }
  return metadata as Parameters<TxBuilder['attachMetadata']>[1];
}

interface PaymentBuild extends VectorUnsignedBuildResult {
  paidApex: string;
}

// Lucid can raise a payment to the minimum for its output. Read the actual
// payments in request order, not the change that Lucid appends after them.
function paymentResult(tx: TxSignBuilder, count: number): PaymentBuild {
  const outputs = tx.toTransaction().body().outputs();
  let total = 0n;
  for (let i = 0; i < count; i++) total += outputs.get(i).amount().coin();
  const paidApex = `${total / 1_000_000n}.${(total % 1_000_000n).toString().padStart(6, '0')}`;
  return { ...toBuildResult(tx), paidApex };
}

function paymentAssets(lovelace: number, extra?: Record<string, string>): Record<string, bigint> {
  const assets: Record<string, bigint> = { lovelace: BigInt(lovelace) };
  if (extra) {
    for (const [unit, qty] of Object.entries(extra)) {
      const amount = BigInt(qty);
      if (unit === 'lovelace' && amount !== assets.lovelace) throw new Error('The output lovelace amount conflicts with assets.lovelace');
      assets[unit] = amount;
    }
  }
  return assets;
}

export async function buildSendApex(
  lucid: LucidEvolution,
  p: { recipientAddress: string; amountApex: number; metadataJson?: string },
): Promise<PaymentBuild> {
  requireValidRecipient(p.recipientAddress);
  if (typeof p.amountApex !== 'number' || !Number.isFinite(p.amountApex) || p.amountApex <= 0) {
    throw new Error('Amount must be a positive number');
  }
  const lovelace = apexToLovelace(p.amountApex);
  let tx = lucid.newTx().pay.ToAddress(p.recipientAddress, { lovelace });
  if (p.metadataJson) {
    tx = tx.attachMetadata(674, metadataOf(p.metadataJson));
  }
  return paymentResult(await tx.complete(), 1);
}

export async function buildSendTokens(
  lucid: LucidEvolution,
  p: { recipientAddress: string; policyId: string; assetName: string; amount: string; apexAmount?: number },
): Promise<VectorUnsignedBuildResult> {
  requireValidRecipient(p.recipientAddress);
  if (!/^[0-9a-fA-F]{56}$/.test(p.policyId)) {
    throw new Error('Invalid policy id: expected 56 hex characters');
  }
  if (!p.amount || isNaN(Number(p.amount)) || Number(p.amount) <= 0) {
    throw new Error('Amount must be a positive number');
  }
  let assetNameHex = p.assetName;
  if (p.assetName && !/^[0-9a-fA-F]+$/.test(p.assetName)) {
    assetNameHex = fromText(p.assetName);
  }
  const unit = `${p.policyId}${assetNameHex}`;
  const outputLovelace = p.apexAmount ? apexToLovelace(p.apexAmount) : 2_000_000n;
  const tx = lucid.newTx().pay.ToAddress(p.recipientAddress, {
    lovelace: outputLovelace,
    [unit]: BigInt(p.amount),
  });
  return toBuildResult(await tx.complete());
}

export async function buildMultiOutput(
  lucid: LucidEvolution,
  p: { outputs: TxOutput[]; metadataJson?: string },
): Promise<PaymentBuild> {
  if (!p.outputs || p.outputs.length === 0) {
    throw new Error('At least one output is required');
  }
  for (const o of p.outputs) requireValidRecipient(o.address);
  let tx = lucid.newTx();
  for (const output of p.outputs) {
    tx = tx.pay.ToAddress(output.address, paymentAssets(output.lovelace, output.assets));
  }
  if (p.metadataJson) {
    tx = tx.attachMetadata(674, metadataOf(p.metadataJson));
  }
  return paymentResult(await tx.complete(), p.outputs.length);
}

export async function buildDeployContract(
  lucid: LucidEvolution,
  p: { scriptCbor: string; scriptType: 'PlutusV1' | 'PlutusV2' | 'PlutusV3'; initialDatum?: string; lovelaceAmount?: number },
): Promise<VectorBuildDeployResult> {
  assertScriptInput(p.scriptCbor);
  const validator: SpendingValidator = {
    type: p.scriptType,
    script: applyDoubleCborEncoding(p.scriptCbor),
  };
  const scriptAddress = validatorToAddress('Mainnet', validator);
  const scriptHash = validatorToScriptHash(validator);
  if (p.initialDatum !== undefined) assertDatumInput(p.initialDatum, 'initialDatum');
  const datum = p.initialDatum ?? Data.void();
  const lovelace = BigInt(p.lovelaceAmount ?? 2_000_000);
  const tx = lucid.newTx()
    .pay.ToAddressWithData(scriptAddress, { kind: 'inline', value: datum }, { lovelace });
  return { ...toBuildResult(await tx.complete()), scriptAddress, scriptHash, scriptType: p.scriptType };
}

export async function buildInteractContract(
  lucid: LucidEvolution,
  p: {
    scriptCbor: string; scriptType: 'PlutusV1' | 'PlutusV2' | 'PlutusV3'; action: 'lock' | 'spend';
    changeAddress: string; redeemer?: string; datum?: string; lovelaceAmount?: number;
    utxoRef?: { txHash: string; outputIndex: number }; assets?: Record<string, string>;
  },
): Promise<VectorBuildInteractResult> {
  assertScriptInput(p.scriptCbor);
  const validator: SpendingValidator = {
    type: p.scriptType,
    script: applyDoubleCborEncoding(p.scriptCbor),
  };
  const scriptAddress = validatorToAddress('Mainnet', validator);

  if (p.action === 'lock') {
    // '' must NOT silently become void - ?? lets a caller bug fail loudly downstream
    if (p.datum !== undefined) assertDatumInput(p.datum, 'datum');
    const datumData = p.datum ?? Data.void();
    const outputAssets = paymentAssets(p.lovelaceAmount ?? 2_000_000, p.assets);
    const tx = lucid.newTx()
      .pay.ToAddressWithData(scriptAddress, { kind: 'inline', value: datumData }, outputAssets);
    return { ...toBuildResult(await tx.complete()), scriptAddress, action: 'lock' };
  } else if (p.action === 'spend') {
    // SPEND: collect from the script back to the wallet.
    // no utxoRef: sweep ALL UTxOs at the script address - old tool's documented
    // semantic ("otherwise spends all UTxOs at script address"), preserved here
    // for behavior parity; this is not a gap, do not "fix" it.
    const scriptUtxos = p.utxoRef
      ? await lucid.utxosByOutRef([p.utxoRef])
      : await lucid.utxosAt(scriptAddress);
    if (!scriptUtxos || scriptUtxos.length === 0) {
      throw new Error(`No UTxOs found at script address ${scriptAddress}`);
    }
    if (p.utxoRef && scriptUtxos.some((u) => u.address !== scriptAddress)) {
      throw new Error(`UTxO ${p.utxoRef.txHash}#${p.utxoRef.outputIndex} is not at script address ${scriptAddress}`);
    }
    if (p.redeemer !== undefined) assertDatumInput(p.redeemer, 'redeemer');
    const redeemerData = p.redeemer ?? Data.void();
    let completed;
    try {
      completed = await lucid.newTx()
        .collectFrom(scriptUtxos, redeemerData)
        .attach.SpendingValidator(validator)
        .addSigner(p.changeAddress)
        .complete();
    } catch {
      // Retry without the native UPLC evaluator - falls back to the provider's
      // evaluateTx (network); mirrors the pre-split behaviour for chain quirks.
      completed = await lucid.newTx()
        .collectFrom(scriptUtxos, redeemerData)
        .attach.SpendingValidator(validator)
        .addSigner(p.changeAddress)
        .complete({ localUPLCEval: false });
    }
    return { ...toBuildResult(completed), scriptAddress, action: 'spend' };
  } else {
    throw new Error(`Invalid action: ${String(p.action)} - expected 'lock' or 'spend'`);
  }
}
