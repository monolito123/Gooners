// Verifies the specification: every claim that can be computed is recomputed.
// Usage: npm run check            (all checks)
//        npm run check -- --fast  (skip Mermaid rendering, OpenAPI lint and PostgreSQL)
import { readFileSync, readdirSync, existsSync } from 'node:fs';
import { join, dirname, resolve, relative } from 'node:path';
import { fileURLToPath } from 'node:url';
import { spawnSync } from 'node:child_process';
import { createHmac, timingSafeEqual } from 'node:crypto';
import Ajv2020 from 'ajv/dist/2020.js';
import addFormats from 'ajv-formats';
import { eventProblems, isEvent, kinds } from './kind-schemas.mjs';
import YAML from 'yaml';
import {
  testKey, verifyEventStrict, unwrap, canonicalJson, verifyInclusion, statementLeafData,
  hexToBytes, bytesToHex, sha256, utf8ToBytes, nip19, nip44, fee, vouches,
} from './lib.mjs';
import { checkCategorical, contrast, fmt, resolveTokens, simulate, deltaE } from './color.mjs';

const here = dirname(fileURLToPath(import.meta.url));
const root = resolve(here, '..');
const repoRoot = resolve(root, '..');
const fast = process.argv.includes('--fast');

let failures = 0;
let passes = 0;
const section = (t) => console.log('\n' + t);
const ok = (m) => {
  passes++;
  console.log('  ok   ' + m);
};
const bad = (m) => {
  failures++;
  console.log('  FAIL ' + m);
};
const check = (cond, m) => (cond ? ok(m) : bad(m));

const docsDir = join(root, 'docs');
const integrationDir = join(root, 'integration');
const docFiles = [
  join(root, 'README.md'),
  ...readdirSync(docsDir).filter((f) => f.endsWith('.md')).sort().map((f) => join(docsDir, f)),
  ...(existsSync(integrationDir) ? readdirSync(integrationDir).filter((f) => f.endsWith('.md')).sort().map((f) => join(integrationDir, f)) : []),
  ...(existsSync(join(root, 'platform', 'README.md')) ? [join(root, 'platform', 'README.md')] : []),
];
const docs = docFiles.map((path) => ({ path, rel: relative(root, path), text: readFileSync(path, 'utf8') }));
const exDir = join(root, 'nostr', 'examples');
const examples = Object.fromEntries(readdirSync(exDir).filter((f) => f.endsWith('.json')).map((f) => [f, JSON.parse(readFileSync(join(exDir, f), 'utf8'))]));

const codeBlocks = (text, lang) => [...text.matchAll(new RegExp('```' + lang + '\\n([\\s\\S]*?)```', 'g'))].map((m) => m[1]);
function* walk(o) {
  if (o && typeof o === 'object') {
    yield o;
    for (const v of Object.values(o)) yield* walk(v);
  }
}

// ---------------------------------------------------------------- 1. JSON blocks
section('1. JSON code blocks parse');
const docJson = [];
for (const d of docs) {
  codeBlocks(d.text, 'json').forEach((src, i) => {
    try {
      docJson.push({ doc: d.rel, i, value: JSON.parse(src) });
    } catch (e) {
      bad(`${d.rel} json block #${i + 1}: ${e.message}`);
    }
  });
}
ok(`${docJson.length} JSON blocks parsed`);

// ---------------------------------------------------------------- 2. Nostr events
section('2. Nostr events (examples and documents)');
const exampleById = new Map();
for (const [file, value] of Object.entries(examples)) {
  for (const o of walk(value)) {
    if (!isEvent(o)) continue;
    const p = verifyEventStrict(o);
    p.length ? bad(`${file} event ${o.id.slice(0, 12)}…: ${p.join('; ')}`) : exampleById.set(o.id, o);
  }
}
ok(`${exampleById.size} example events have valid ids and BIP-340 signatures`);

let embedded = 0;
for (const { doc, value } of docJson) {
  for (const o of walk(value)) {
    if (!isEvent(o)) continue;
    embedded++;
    const p = verifyEventStrict(o);
    if (p.length) bad(`${doc}: embedded event ${String(o.id).slice(0, 12)}…: ${p.join('; ')}`);
    else if (!exampleById.has(o.id)) bad(`${doc}: embedded event ${o.id.slice(0, 12)}… is not in nostr/examples`);
    else if (JSON.stringify(exampleById.get(o.id)) !== JSON.stringify(o)) bad(`${doc}: embedded event ${o.id.slice(0, 12)}… differs from the example file`);
  }
}
ok(`${embedded} events embedded in documents verified and identical to nostr/examples`);

// Every 64-hex value next to an event-id-like key in the docs must be a known example event.
const knownIds = new Set(exampleById.keys());
for (const d of docs) {
  for (const m of d.text.matchAll(/"(?:nostr_event_id|receipt_event_id|journal_event_id|root_event_id)":\s*"([0-9a-f]{64})"/g)) {
    if (!knownIds.has(m[1])) bad(`${d.rel}: ${m[0].slice(0, 40)}… references an unknown event`);
  }
}

// Gift wraps: unwrap with the deterministic test key of the named recipient.
const keyOf = (role) => testKey(role);
for (const [file, value] of Object.entries(examples)) {
  if (!value.wrap) continue;
  const recipient = keyOf(value.recipient);
  const { inner, problems } = unwrap(value.wrap, recipient.sk);
  problems.length ? bad(`${file}: ${problems.join('; ')}`) : ok(`${file}: wrap → seal → inner verified for ${value.recipient}`);
  if (value.inner && inner.id !== value.inner.id) bad(`${file}: unwrapped inner event differs from "inner"`);
}

// Message keys (03 §4.6): the device key named beside one really vouches for it.
{
  const tagged = [...exampleById.values()].filter((e) => e.kind === 27710).map((e) => [e.tags.find((t) => t[0] === 'device'), e.pubkey]).map(([t, pubkey]) => [t[1], { pubkey, expires_at: t[2], sig: t[3] }]);
  const written = docJson.flatMap(({ value }) => [...walk(value)]).filter((o) => o?.message_key).map((o) => [o.device_npub ? nip19.decode(o.device_npub).data : testKey('merchant-device-android').pk, o.message_key]);
  const good = [...tagged, ...written].filter(([device, key]) => vouches(device, key)).length;
  check(tagged.length === 2 && written.length > 0 && good === tagged.length + written.length, `${good} message keys in the examples and the documents are vouched for by their phone's device key`);
}

// JSON Schemas per kind.
let validated = 0;
for (const ev of exampleById.values()) {
  if (!kinds.includes(String(ev.kind))) continue;
  for (const p of eventProblems(ev)) bad(`kind ${ev.kind} ${ev.id.slice(0, 12)}…: ${p}`);
  validated++;
}
const kindsWithExamples = new Set([...exampleById.values()].map((e) => String(e.kind)));
for (const k of kinds) if (!kindsWithExamples.has(k)) bad(`schema for kind ${k} has no example`);
ok(`${validated} events validated against their kind schema; contents are canonical JSON`);

// The kind registry in 03 must list exactly the kinds that have schemas.
const reg = docs.find((d) => d.rel.endsWith('03-nostr-layer.md')).text;
const registryKinds = [...reg.matchAll(/^\| \*\*(\d+)\*\* \|/gm)].map((m) => m[1]).sort();
check(JSON.stringify(registryKinds) === JSON.stringify(kinds), `kind registry in 03 §2.1 matches the ${registryKinds.length} schemas`);

// ---------------------------------------------------------------- 3. Settlement and transparency
section('3. Settlement statement, Merkle proofs, transparency chain');
const statement = examples['7713-settlement-statement.json'];
const sc = JSON.parse(statement.content);
const sum = (k) => sc.lines.reduce((a, l) => a + l[k], 0);
const adjusted = (...types) => sc.adjustments.filter((a) => types.includes(a.type)).reduce((n, a) => n + a.amount, 0);
check(sc.totals.gross === sum('amount') && sc.totals.fees === sum('fee') && sc.totals.net === sc.totals.gross - sc.totals.fees - sc.totals.refunds - sc.totals.chargebacks, `statement totals match lines (gross ${sc.totals.gross}, fees ${sc.totals.fees}, net ${sc.totals.net})`);
check(sc.totals.refunds === adjusted('refund', 'reversal', 'med_return') && sc.totals.chargebacks === adjusted('chargeback') - adjusted('chargeback_reversed'), `statement totals match adjustments (refunds ${sc.totals.refunds}, chargebacks ${sc.totals.chargebacks})`);
{
  const adj = examples['7712-adjustment.json'];
  const ac = JSON.parse(adj.content);
  const listed = sc.adjustments.find((a) => a.receipt_event_id === adj.tags.find((t) => t[3] === 'receipt')[1]);
  check(listed && listed.type === ac.type && listed.amount === ac.amount.value, 'the statement lists the signed adjustment (7712), by the receipt it changes');
}
const { statement_commitment, transparency, ...body } = sc;
check(bytesToHex(sha256(utf8ToBytes(canonicalJson(body)))) === statement_commitment, 'statement_commitment = SHA-256(canonical body)');
const rootEv = examples['7715-transparency-root.json'];
const rootContent = JSON.parse(rootEv.content);
check(transparency.root_event_id === rootEv.id, 'statement points at the 7715 root event');
check(
  verifyInclusion(statementLeafData(transparency.leaf_salt, statement_commitment), transparency.leaf_index, transparency.tree_size, transparency.audit_path.map(hexToBytes), rootContent.root),
  'statement leaf is included in the transparency root',
);
const proof = examples['proof-receipt-0.json'];
check(sc.lines[0].receipt_event_id === proof.receipt_event_id && proof.statement_inclusion.root === sc.receipts_root, 'proof refers to the statement');
check(verifyInclusion(hexToBytes(proof.receipt_event_id), proof.statement_inclusion.leaf_index, proof.statement_inclusion.tree_size, proof.statement_inclusion.audit_path.map(hexToBytes), sc.receipts_root), 'receipt is included in receipts_root');
check(!verifyInclusion(hexToBytes(sc.lines[1].receipt_event_id), 0, proof.statement_inclusion.tree_size, proof.statement_inclusion.audit_path.map(hexToBytes), sc.receipts_root), 'a different receipt does not verify with that proof');
const prevRoot = examples['7715-transparency-root-2026-10-28.json'];
check(rootContent.prev === prevRoot.id && rootEv.tags.some((t) => t[0] === 'e' && t[1] === prevRoot.id && t[3] === 'prev'), 'root chain: 2026-10-29 → 2026-10-28');
const K = Object.fromEntries(examples['keys.json'].keys.map((k) => [k.role, k.pubkey]));
const head = examples['7716-audit-head.json'];
const headBefore = examples['7716-audit-head-first.json'];
check(JSON.parse(head.content).prev === headBefore.id && head.tags.some((t) => t[0] === 'e' && t[1] === headBefore.id && t[3] === 'prev'), 'audit heads: each names the one before');
check(statement.pubkey === K['platform-receipts'] && [rootEv, head].every((e) => e.pubkey === K['platform-transparency']), 'statement, root and audit head signed by the published platform keys');
{
  const { inner, seal, wrap } = examples['14-merchant-notice.json'];
  const shown = docJson.find((j) => j.doc.endsWith('03-nostr-layer.md') && j.value.kind === 14)?.value;
  check(JSON.stringify(shown) === JSON.stringify(inner) && seal.pubkey === K['platform-inbox'], 'the message to a merchant in 03 §5 is the example, sealed by the platform inbox key');
  check([seal, wrap].every((e) => inner.created_at - e.created_at > 0 && inner.created_at - e.created_at < 48 * 3600) && seal.created_at !== wrap.created_at, 'its seal and its wrap carry dates of their own, up to two days back (NIP-59)');
}
const devAuth = examples['17710-device-authorization.json'];
const authorized = devAuth.tags.filter((t) => t[0] === 'device').map((t) => t[1]);
for (const f of ['7710-payment-request.json', '37710-payment-link.json']) {
  check(authorized.includes(examples[f].pubkey) && examples[f].tags.some((t) => t[0] === 'merchant' && t[1] === devAuth.pubkey), `${f} signed by a device the merchant root authorized`);
}
const journal = examples['7714-terminal-journal.json'].inner;
const receipt = examples['7711-receipt.json'];
check(receipt.tags.some((t) => t[0] === 'e' && t[1] === journal.id && t[3] === 'journal') && authorized.includes(journal.pubkey), 'receipt references the device-signed journal entry');
const nip98 = examples['27235-nip98-login.json'];
check(nip98.event.tags.find((t) => t[0] === 'payload')[1] === bytesToHex(sha256(utf8ToBytes(nip98.request_body))), 'NIP-98 payload tag = SHA-256(request body)');
check(JSON.parse(Buffer.from(nip98.authorization_header.slice(6), 'base64').toString()).id === nip98.event.id, 'NIP-98 Authorization header decodes to the event');
const loginDoc = docJson.find((j) => j.value.dpop_jwk && j.value.device_id);
check(loginDoc && JSON.stringify(loginDoc.value) === nip98.request_body, 'NIP-98 login body in 02 §3.2 is the signed body');
const header = docs.find((d) => d.rel.endsWith('02-api-reference.md')).text.match(/Authorization: Nostr ([A-Za-z0-9+/=]+)/)[1];
check(nip98.authorization_header.slice(6).startsWith(header), 'NIP-98 header in 02 §3.2 is a prefix of the real header');
{
  const s = examples['27235-step-up.json'];
  const tag = (name) => s.event.tags.find((t) => t[0] === name)?.[1];
  const doc = docs.find((d) => d.rel.endsWith('02-api-reference.md')).text;
  const [, key, shown] = doc.match(/Idempotency-Key: (\S+)\nStep-Up: (Nostr [A-Za-z0-9+/=]+)/) || [];
  check(tag('payload') === bytesToHex(sha256(utf8ToBytes(s.request_body))) && tag('idempotency-key') === s.idempotency_key && authorized.includes(s.event.pubkey)
    && JSON.stringify(JSON.parse(Buffer.from(s.step_up_header.slice(6), 'base64').toString())) === JSON.stringify(s.event), 'the step-up is signed by a listed phone, over its request and its Idempotency-Key');
  check(shown === s.step_up_header && key === s.idempotency_key && doc.includes(s.request_body), 'the step-up in 02 §3.2 is the example');
}

// ---------------------------------------------------------------- 4. Payments arithmetic
section('4. Pix BR Codes, webhook vector, fees, routing');
const crc16 = (s) => {
  let c = 0xffff;
  for (const ch of Buffer.from(s, 'utf8')) {
    c ^= ch << 8;
    for (let i = 0; i < 8; i++) c = c & 0x8000 ? ((c << 1) ^ 0x1021) & 0xffff : (c << 1) & 0xffff;
  }
  return c.toString(16).toUpperCase().padStart(4, '0');
};
const allText = docs.map((d) => d.text).join('\n') + JSON.stringify(examples);
const brCodes = new Set([...allText.matchAll(/000201[0-9A-Za-z.\/ *_-]*?6304([0-9A-F]{4})/g)].map((m) => m[0]));
for (const code of brCodes) check(crc16(code.slice(0, -4)) === code.slice(-4), `Pix BR Code CRC16 ${code.slice(-4)} valid (${code.length} chars)`);
check(brCodes.size > 0, 'found Pix BR Codes to check');

// The integration guide's verifiers (10 §4), run against the same vector: valid, tampered,
// stale and mid-rotation deliveries.
{
  const vector = docJson.map((j) => j.value.webhook_test_vector).find(Boolean);
  const guide = docs.find((d) => d.rel.endsWith('10-integration-guide.md'))?.text || '';
  const js = /```js\n([\s\S]*?export function verifyWebhook[\s\S]*?)```/.exec(guide)?.[1];
  const py = /```python\n([\s\S]*?def verify_webhook[\s\S]*?)```/.exec(guide)?.[1];
  if (js) {
    const { verifyWebhook } = await import('data:text/javascript,' + encodeURIComponent(js));
    const h = { 'webhook-id': vector.webhook_id, 'webhook-timestamp': vector.timestamp, 'webhook-signature': vector.signature };
    const now = Number(vector.timestamp);
    check(verifyWebhook(vector.secret, h, vector.body, now) && !verifyWebhook(vector.secret, h, vector.body + ' ', now)
      && !verifyWebhook(vector.secret, h, vector.body, now + 301) && verifyWebhook(vector.secret, { ...h, 'webhook-signature': 'v1,AAAA ' + vector.signature }, vector.body, now),
    '10 §4: the JavaScript verifier accepts the vector and refuses a tampered body and a stale timestamp; any signature passes during a rotation');
  } else bad('10 §4: no JavaScript verifier found');
  if (py) {
    const run = spawnSync('python3', ['-I', '-c', `${py}\nimport json, sys\nv = json.loads(sys.argv[1])\nh = {'webhook-id': v['webhook_id'], 'webhook-timestamp': v['timestamp'], 'webhook-signature': v['signature']}\nb = v['body'].encode()\nn = int(v['timestamp'])\nok = verify_webhook(v['secret'], h, b, n) and not verify_webhook(v['secret'], h, b + b' ', n) and not verify_webhook(v['secret'], h, b, n + 301) and verify_webhook(v['secret'], dict(h, **{'webhook-signature': 'v1,AAAA ' + v['signature']}), b, n)\nprint('ok' if ok else 'fail')`, JSON.stringify(vector)], { encoding: 'utf8' });
    if (run.error) console.log('  skip 10 §4 Python verifier: python3 not installed');
    else check(run.stdout.trim() === 'ok', '10 §4: the Python verifier behaves the same' + (run.stdout.trim() === 'ok' ? '' : ': ' + (run.stderr || run.stdout)));
  } else bad('10 §4: no Python verifier found');
  const signed = docJson.map((j) => j.value.webhook_test_vector_v2a).find(Boolean);
  const jsSigned = /```js\n([\s\S]*?export function verifySignedWebhook[\s\S]*?)```/.exec(guide.slice(guide.indexOf('### Checking a v2a signature')))?.[1];
  if (signed && jsSigned) {
    const { verifySignedWebhook } = await import('data:text/javascript,' + encodeURIComponent(jsSigned));
    const h = { 'webhook-id': signed.webhook_id, 'webhook-timestamp': signed.timestamp, 'webhook-signature': signed.signature };
    const now = Number(signed.timestamp), key = [signed.public_key], old = 'whpk_' + Buffer.alloc(32, 1).toString('base64');
    check(verifySignedWebhook(signed.endpoint_id, key, h, signed.body, now) && verifySignedWebhook(signed.endpoint_id, [old, ...key], { ...h, 'webhook-signature': `v1,AAAA v2a,${'A'.repeat(86)}== ${signed.signature}` }, signed.body, now)
      && !verifySignedWebhook('we_another', key, h, signed.body, now) && !verifySignedWebhook(signed.endpoint_id, key, h, signed.body + ' ', now) && !verifySignedWebhook(signed.endpoint_id, [old], h, signed.body, now)
      && !verifySignedWebhook(signed.endpoint_id, key, h, signed.body, now + 301),
    '10 §4: the v2a verifier accepts its vector, and refuses another endpoint\'s event, another key, a tampered body and a stale timestamp');
  } else bad('02 §10.1 and 10 §4: no v2a vector, or no verifier for it');
}

for (const { doc, value } of docJson) {
  const v = value.webhook_test_vector;
  if (!v) continue;
  const mac = createHmac('sha256', Buffer.from(v.secret.slice(6), 'base64')).update(`${v.webhook_id}.${v.timestamp}.${v.body}`).digest();
  const given = Buffer.from(v.signature.split(',')[1], 'base64');
  check(given.length === mac.length && timingSafeEqual(given, mac), `${doc}: Standard Webhooks v1 signature verifies`);
  const httpBlock = docs.find((d) => d.rel === doc).text;
  check(httpBlock.includes(v.body) && httpBlock.includes(v.signature) && httpBlock.includes(`webhook-timestamp: ${v.timestamp}`), `${doc}: HTTP example uses the same body, timestamp and signature`);
}

// Instant settlement pricing (07 §1.3): fee = round_half_up(A × ((1 + r)^(d/252) − 1)).
const advance = (a, r, d) => Math.floor(a * (Math.pow(1 + r, d / 252) - 1) + 0.5);
const TIER = { A: 0.165, B: 0.18, C: 0.21 };
const quote = docJson.find((j) => j.value.object === 'payout_quote')?.value;
if (!quote) bad('payout quote example not found');
else {
  const r = TIER[quote.risk_tier];
  for (const line of quote.funding.advance_detail) check(line.fee === advance(line.amount, r, line.business_days), `quote: fee ${line.fee} for ${line.amount} over ${line.business_days} DU at tier ${quote.risk_tier}`);
  const feeTotal = quote.funding.advance_detail.reduce((a, l) => a + l.fee, 0);
  check(quote.fee_total === feeTotal && quote.net_to_destination === quote.amount - feeTotal, 'quote: fee_total and net_to_destination add up');
  check(quote.funding.from_available + quote.funding.advanced === quote.amount, 'quote: available + advanced = amount');
  check(quote.effective_monthly_rate_bps === Math.round((Math.pow(1 + r, 21 / 252) - 1) * 10000), 'quote: effective monthly rate');
  const payout = docJson.find((j) => j.value.object === 'payout')?.value;
  check(payout && payout.amount === quote.net_to_destination, 'payout amount = quote net_to_destination');
}
const d04 = docs.find((d) => d.rel.endsWith('04-serverless-backend.md')).text;
const releaseFee = advance(12576, TIER.A, 21);
check(d04.includes(`\`revenue.advance_fees\` ${releaseFee}`) && d04.includes(`\`merchant_wallet.m\` ${12576 - releaseFee}`), `ledger example uses the tier A advance fee (${releaseFee})`);
const d07 = docs.find((d) => d.rel.endsWith('07-enhancements.md')).text;
const brl = (c) => 'R$ ' + Math.floor(c / 100).toLocaleString('pt-BR') + ',' + String(c % 100).padStart(2, '0');
for (const [a, tier, d] of [[12576, 'A', 21], [61200, 'B', 1], [154580, 'B', 21], [100000, 'A', 1]]) {
  const f = advance(a, TIER[tier], d);
  check(d07.includes(`| ${brl(a)} | ${d} | ${tier} | ${brl(f)} |`), `07 §1.3 row: ${brl(a)} over ${d} DU, tier ${tier} → ${brl(f)}`);
}

// Routing example (01 §6.3): E = p × margin − (1 − p) × per-attempt fee.
const d01 = docs.find((d) => d.rel.endsWith('01-acquiring-engine.md')).text;
const mdr = 638, ic = 320;
for (const [p, fees, token, attempt] of [[0.93, 23, 2, 3], [0.9, 23, 0, 3], [0.91, 75, 0, 5]]) {
  const margin = mdr - ic - fees - token;
  const e = (p * margin - (1 - p) * attempt) / 100;
  check(d01.includes(`R$ ${(margin / 100).toFixed(2)} |`) && d01.includes(`R$ ${e.toFixed(4)}`), `01 §6.3: p=${p} → margin R$ ${(margin / 100).toFixed(2)}, E R$ ${e.toFixed(4)}`);
}
// Card capture journal (04 §3.4) balances with the stated fees.
check(12990 - Math.round(12990 * 0.016) - (Math.round(12990 * 0.001) + 3) === 12766 && 12990 - fee(12990, 319) === 12576, 'card_capture amounts follow from MDR 3.19%, interchange 1.60%, scheme 0.10% + R$ 0,03');

// ---------------------------------------------------------------- 4b. API payloads vs OpenAPI
section('4b. API payloads in 02 validate against openapi.yaml');
const openapi = YAML.parse(readFileSync(join(root, 'api', 'openapi.yaml'), 'utf8'));
check(new RegExp(openapi.components.parameters.StepUp.schema.pattern).test(examples['27235-step-up.json'].step_up_header), "the step-up's header is as the contract says");
const oas = new Ajv2020({ strict: false, allErrors: true });
addFormats(oas);
oas.addSchema({ $id: 'oas', components: openapi.components });
const schemaFor = (v) => {
  const byObject = {
    payment_intent: 'PaymentIntent', refund: 'Refund', payment_method: 'PaymentMethod', dispute: 'Dispute', account: 'Account',
    transfer: 'Transfer', payout_quote: 'PayoutQuote', payout: 'Payout', merchant: 'Merchant', device: 'Device', settlement: 'Settlement', risk_review: 'RiskReview',
    conversion: 'Conversion', crypto_withdrawal: 'CryptoWithdrawal', international_payout: 'InternationalPayout', investment_order: 'InvestmentOrder', portfolio: 'Portfolio',
    compliance_case: 'ComplianceCase', travel_rule_message: 'TravelRuleMessage', address_screening: 'AddressScreening', webhook_secret: 'RotatedSecret', day_summary: 'DaySummary', period_summary: 'PeriodSummary', webhook_endpoint: 'WebhookEndpoint',
  };
  if (v.object && byObject[v.object]) return byObject[v.object];
  if ('access_token' in v) return 'AccessToken';
  if ('session_token' in v) return 'Session';
  if ('type' in v && 'title' in v && 'status' in v && 'code' in v) return 'Problem';
  if ('ledger_version' in v) return 'Balance';
  if ('statement_inclusion' in v && !('root' in v.statement_inclusion)) return 'InclusionProof';
  if ('sred' in v) return 'TerminalAuthorizationRequest';
  if ('authorization_code' in v && 'status' in v) return 'TerminalAuthorizationResult';
  if ('legal' in v && 'root_npub' in v) return 'MerchantCreate';
  if (v.type === 'card' && v.card?.number) return 'PaymentMethodCreate';
  if ('payment_method_types' in v && !('id' in v)) return 'PaymentIntentCreate';
  if (('three_ds' in v || v.payment_method_type === 'crypto') && !('id' in v)) return 'PaymentIntentConfirm';
  if ('ivms101' in v && 'originator_vasp' in v) return 'TravelRuleInbound';
  if ('address' in v && 'network' in v && !('id' in v)) return 'CryptoWithdrawalCreate';
  if ('beneficiary' in v && !('id' in v)) return 'InternationalPayoutCreate';
  if ('side' in v && 'asset' in v && !('id' in v) && !('address' in v)) return 'ConversionCreate';
  if (('accepted' === v.status || 'rejected' === v.status) && 'reference' in v && !('object' in v)) return 'TravelRuleAnswer';
  if ('profile' in v && 'answers' in v) return 'InvestorProfile';
  if ('ticker' in v && 'lot' in v && 'market_open' in v) return 'InstrumentQuote';
  if ('receive' in v && 'currency' in v) return 'InternationalAccount';
  return null;
};
let apiChecked = 0;
for (const { doc, i, value } of docJson.filter((j) => j.doc.endsWith('02-api-reference.md'))) {
  const name = schemaFor(value);
  if (!name) continue;
  const validate = oas.getSchema('oas#/components/schemas/' + name);
  apiChecked++;
  if (!validate(value)) bad(`${doc} block #${i + 1} (${name}): ${oas.errorsText(validate.errors)}`);
}
check(apiChecked >= 20, `${apiChecked} request and response examples matched to an OpenAPI schema and validated`);
// The summaries' examples add up the way the platform computes them.
for (const { value } of docJson.filter((j) => j.doc.endsWith('02-api-reference.md'))) {
  if (value.object !== 'day_summary' && value.object !== 'period_summary') continue;
  const sum = (a) => a.reduce((x, y) => x + y, 0);
  const buckets = value.object === 'day_summary' ? value.hourly : value.daily.map((d) => d.gross);
  const pct = (now, before) => Math.round(((now - before) * 1000) / before) / 10;
  const cmp = value.last_week ?? value.previous;
  check(sum(buckets) === value.gross && sum(value.by_method.map((m) => m.gross)) === value.gross && sum(value.by_method.map((m) => m.sales)) === value.sales
    && value.net === value.gross - value.refunded - value.fees && value.average_ticket === Math.floor(value.gross / value.sales)
    && cmp.change_pct === pct(value.gross, cmp.gross) && (value.object === 'day_summary' || sum(cmp.daily) === cmp.gross),
  `02 ${value.object} example: buckets, methods, net, average ticket and change add up`);
}

// Every route the platform serves is in the contract, and every operation the contract offers
// is served, unless the contract marks it planned (x-goonerspay-availability). Path parameter
// names may differ ({id} and {terminal_id} are the same route).
{
  const source = readFileSync(join(root, 'platform', 'internal', 'api', 'server.go'), 'utf8');
  const named = Object.fromEntries([...source.matchAll(/const (\w+) = ("[A-Z]+ \/[^"]*")/g)].map((m) => [m[1], m[2]]));
  const server = source.replace(/\b(route|open)\((\w+),/g, (call, fn, name) => (named[name] ? `${fn}(${named[name]},` : call));
  const norm = (m, p) => `${m} ${p.replace(/\{[^}]+\}/g, '{}')}`;
  const served = new Set([...server.matchAll(/(?:route|open)\("([A-Z]+) (\/[^"]*)"/g)].map((m) => norm(m[1], m[2])));
  const offered = new Set();
  const planned = new Set();
  for (const [p, ops] of Object.entries(openapi.paths)) {
    for (const [m, op] of Object.entries(ops)) {
      if (!['get', 'post', 'put', 'patch', 'delete'].includes(m)) continue;
      (op['x-goonerspay-availability'] === 'planned' ? planned : offered).add(norm(m.toUpperCase(), p));
    }
  }
  const undocumented = [...served].filter((r) => !offered.has(r));
  const unserved = [...offered].filter((r) => !served.has(r));
  const plannedServed = [...planned].filter((r) => served.has(r));
  check(!undocumented.length, `${served.size} routes served by the platform are in openapi.yaml${undocumented.length ? '; not documented: ' + undocumented.join(', ') : ''}`);
  check(!unserved.length, `${offered.size} operations openapi.yaml offers are served${unserved.length ? '; not served: ' + unserved.join(', ') : ''} (${planned.size} marked planned)`);
  check(!plannedServed.length, `no operation marked planned is already served${plannedServed.length ? ': ' + plannedServed.join(', ') : ''}`);

  // docs/11 says where the project stands: its totals are the rows under them, and the API's
  // figures are the contract's.
  const status = docs.find((d) => d.rel === join('docs', '11-status.md')).text;
  const [summary, rows] = status.split('\n## 3. Every feature\n');
  const states = ['Built', 'Partly', 'To build', 'Waiting', 'Later'];
  const counted = Object.fromEntries(states.map((s) => [s, 0]));
  const odd = [];
  for (const line of rows.split('\n').filter((l) => l.startsWith('| ') && !l.startsWith('| Feature |'))) {
    const state = line.split('|').map((c) => c.trim())[3];
    state in counted ? counted[state]++ : odd.push(line.slice(0, 60));
  }
  const said = Object.fromEntries([...summary.matchAll(/^\| \*\*([^*]+)\*\* \| (\d+) \|/gm)].map((m) => [m[1], Number(m[2])]));
  const total = Object.values(counted).reduce((a, b) => a + b, 0);
  const wrong = [...states.filter((s) => said[s] !== counted[s]).map((s) => `${s}: says ${said[s]}, has ${counted[s]}`), ...(said.Total === total ? [] : [`Total: says ${said.Total}, has ${total}`]), ...odd.map((l) => 'no state: ' + l)];
  check(!wrong.length, `docs/11: the totals match its ${total} features${wrong.length ? '; ' + wrong.join('; ') : ''}`);
  const api = /has (\d+) operations\. (\d+) are built and exercised by tests; (\d+) are marked planned/.exec(summary);
  check(api && Number(api[1]) === offered.size + planned.size && Number(api[2]) === offered.size && Number(api[3]) === planned.size,
    `docs/11: the API's figures are the contract's (${offered.size + planned.size} operations, ${offered.size} built, ${planned.size} planned)`);
}
{
  const r = spawnSync(process.execPath, [join(here, 'gen-postman.mjs'), '--check'], { encoding: 'utf8' });
  check(r.status === 0, 'the Postman collection is generated from the current openapi.yaml' + (r.status ? ': ' + r.stderr.trim() : ''));
}

// ---------------------------------------------------------------- 5. Design tokens
section('5. Design tokens: contrast and colour-vision tables');
const tokens = JSON.parse(readFileSync(join(root, 'design', 'tokens.json'), 'utf8'));
const tok = resolveTokens(tokens);
for (const p of tokens.$extensions['goonerspay.contrastPairs']) {
  const c = contrast(tok(p.theme, p.fg), tok(p.theme, p.bg));
  if (c < p.min) bad(`${p.theme} ${p.fg} on ${p.bg}: ${fmt(c)} < ${p.min}`);
}
ok(`${tokens.$extensions['goonerspay.contrastPairs'].length} token pairs meet their WCAG minimum`);
// Chart identity hues: a categorical palette per theme, held to the data-visualization method
// (docs/06 §8): lightness band, chroma, colour-vision and normal-vision distance, contrast.
for (const p of tokens.$extensions['goonerspay.chartPalettes']) {
  const hexes = p.roles.map((r) => tok(p.theme, r));
  const r = checkCategorical(hexes, { mode: p.mode, surface: tok(p.theme, p.surface), pairs: p.pairs, relief: p.relief });
  check(r.fails.length === 0, `${p.theme} chart palette (${p.roles.length} hues, ${p.pairs} pairs): colour-vision ΔE ${r.cvd.toFixed(1)}, normal ΔE ${r.normal.toFixed(1)}${r.fails.length ? ': ' + r.fails.join('; ') : ''}`);
}
{
  // The platforms' generated tokens (Kotlin, Swift, CSS) match tokens.json (docs/06 §8).
  const gen = spawnSync(process.execPath, [join(root, 'tools', 'gen-tokens.mjs'), '--check'], { encoding: 'utf8' });
  check(gen.status === 0, 'the Android, iOS and console tokens are generated from tokens.json' + (gen.status === 0 ? '' : ': ' + gen.stderr.trim()));
}
for (const p of tokens.$extensions['goonerspay.rejected']) if (contrast(p.fg, p.bg) >= p.min) bad(`rejected pair ${p.fg}/${p.bg} actually passes`);
let rows = 0;
for (const d of docs) {
  for (const m of d.text.matchAll(/\| `(#[0-9A-F]{6})` \| `(#[0-9A-F]{6})` \| ([0-9.]+):1 \|/g)) {
    rows++;
    if (fmt(contrast(m[1], m[2])) !== m[3]) bad(`${d.rel}: ${m[1]} on ${m[2]} is ${fmt(contrast(m[1], m[2]))}:1, document says ${m[3]}:1`);
  }
  for (const m of d.text.matchAll(/\(([0-9]+\.[0-9]{2}):1, fails WCAG AA\)/g)) {
    if (fmt(contrast('#FFFFFF', '#10B981')) !== m[1]) bad(`${d.rel}: white on mint quoted as ${m[1]}:1`);
  }
}
check(rows >= 27, `${rows} contrast ratios in the documents match the computed values`);
const d06 = docs.find((d) => d.rel.endsWith('06-design-system.md')).text;
for (const m of d06.matchAll(/`(#[0-9A-F]{6})` vs [a-z]+ `(#[0-9A-F]{6})`[^|]*\| ([0-9.]+) \| \**([0-9.]+)\** \| ([0-9.]+) \| ([0-9.]+):1 \|/g)) {
  const [, a, b, n, deu, pro, lc] = m;
  const want = [deltaE(a, b), deltaE(simulate(a, 'deutan'), simulate(b, 'deutan')), deltaE(simulate(a, 'protan'), simulate(b, 'protan'))].map((x) => x.toFixed(1));
  check(JSON.stringify([n, deu, pro]) === JSON.stringify(want) && fmt(contrast(a, b)) === lc, `CVD row ${a} vs ${b}: ΔE ${want.join(' / ')}, luminance ${fmt(contrast(a, b))}:1`);
}

// ---------------------------------------------------------------- 6. Identifiers and keys
section('6. Identifiers, npubs, links and anchors');
const ULID = /^[0-9A-HJKMNP-TV-Z]{26}$/;
const idRe = /\b(pi|plink|pm_card|acc|po|pq|psch|dp|mer|dev|st|re|tr|jr|evt|ten|req|rcpt|3ds|file|sess)_([0-9A-Za-z]+)\b/g;
const idSources = [...docs.map((d) => [d.rel, d.text]), ['api/openapi.yaml', readFileSync(join(root, 'api', 'openapi.yaml'), 'utf8')], ['nostr/examples', JSON.stringify(examples)]];
let ids = 0;
for (const [name, text] of idSources) {
  for (const m of text.matchAll(idRe)) {
    if (m[2] === 'live' || m[2] === 'secret') continue; // session-token and client-secret prefixes, not IDs
    ids++;
    if (!ULID.test(m[2])) bad(`${name}: ${m[0]} is not a prefixed ULID (26 Crockford base32 characters)`);
  }
}
ok(`${ids} prefixed IDs checked`);
let npubs = 0;
for (const [name, text] of idSources) {
  for (const m of text.matchAll(/\bnpub1[02-9ac-hj-np-z]+\b/g)) {
    npubs++;
    try {
      const dec = nip19.decode(m[0]);
      if (dec.type !== 'npub') bad(`${name}: ${m[0]} is not an npub`);
      else if (!Object.values(K).includes(dec.data)) bad(`${name}: ${m[0].slice(0, 16)}… is not one of the published test keys`);
    } catch (e) {
      bad(`${name}: invalid npub ${m[0].slice(0, 16)}… (${e.message})`);
    }
  }
}
ok(`${npubs} npubs decode and belong to the published test keys`);

// GitHub-style heading anchors.
const slug = (h) =>
  h
    .replace(/`([^`]*)`/g, '$1')
    .replace(/\[([^\]]*)\]\([^)]*\)/g, '$1')
    .trim()
    .toLowerCase()
    .replace(/[^\p{L}\p{M}\p{N}\p{Pc} -]/gu, '')
    .replace(/ /g, '-');
const anchorsOf = (text) => {
  const seen = {};
  const out = new Set();
  for (const m of text.replace(/```[\s\S]*?```/g, '').matchAll(/^#{1,6} (.+)$/gm)) {
    let s = slug(m[1]);
    if (s in seen) s = `${s}-${++seen[s]}`;
    else seen[s] = 0;
    out.add(s);
  }
  return out;
};
let links = 0;
for (const d of docs) {
  const prose = d.text.replace(/```[\s\S]*?```/g, '');
  for (const m of prose.matchAll(/\]\(([^)\s]+)\)/g)) {
    const href = m[1];
    if (/^(https?:|mailto:)/.test(href)) continue;
    links++;
    const [file, anchor] = href.split('#');
    const target = file ? resolve(dirname(d.path), file) : d.path;
    if (!existsSync(target)) {
      bad(`${d.rel}: broken link ${href}`);
      continue;
    }
    if (anchor && target.endsWith('.md') && !anchorsOf(readFileSync(target, 'utf8')).has(anchor)) bad(`${d.rel}: missing anchor ${href}`);
  }
}
ok(`${links} relative links and anchors checked`);
check(relative(repoRoot, root) === 'payments', 'spec lives in <repo>/payments');

// The ledger migration shipped with the platform is the DDL of docs/04 §3.2.
const migration = join(root, 'platform', 'internal', 'db', 'migrations', '0001_ledger.sql');
if (existsSync(migration)) {
  const ddl = d04.match(/```sql\n([\s\S]*?)```/)[1];
  const body = readFileSync(migration, 'utf8').split('\n').filter((l) => !l.startsWith('-- 0001') && !l.startsWith('-- PostgreSQL-compatible')).join('\n').trim();
  check(body === ddl.trim(), 'platform migration 0001_ledger.sql equals the DDL in docs/04 §3.2');
}

// ---------------------------------------------------------------- 6b. Mobile conformance vectors
// The vectors the Android and iOS apps test against are generated by the Go platform; a third
// implementation (noble-curves, nostr-tools) checks them here.
const vecFile = join(root, 'mobile', 'conformance', 'vectors.json');
if (existsSync(vecFile)) {
  section('6b. Mobile conformance vectors (generated in Go, checked in JavaScript)');
  const vec = JSON.parse(readFileSync(vecFile, 'utf8'));
  const { schnorr } = await import('@noble/curves/secp256k1.js');
  check(vec.bip340.every((x) => bytesToHex(schnorr.sign(hexToBytes(x.message), hexToBytes(x.secret), hexToBytes(x.aux))) === x.signature
    && bytesToHex(schnorr.getPublicKey(hexToBytes(x.secret))) === x.pubkey), `${vec.bip340.length} BIP-340 signatures reproduce byte for byte`);
  check(vec.test_keys.every((k) => bytesToHex(sha256(utf8ToBytes('goonerspay-spec/test-key/' + k.role))) === k.secret
    && nip19.npubEncode(k.pubkey) === k.npub && nip19.nsecEncode(hexToBytes(k.secret)) === k.nsec), 'test keys, npubs and nsecs');
  const ser = (e) => JSON.stringify([0, e.pubkey, e.created_at, e.kind, e.tags, e.content]);
  check(vec.events.every((x) => ser(x.event) === x.serialization && bytesToHex(sha256(utf8ToBytes(x.serialization))) === x.event.id
    && schnorr.verify(hexToBytes(x.event.sig), hexToBytes(x.event.id), hexToBytes(x.event.pubkey))), `${vec.events.length} NIP-01 serializations (escaping edge cases) and signatures`);
  const nip98 = JSON.parse(Buffer.from(vec.nip98.authorization_header.slice(6), 'base64').toString());
  check(nip98.id === vec.nip98.event.id && verifyEventStrict(nip98).length === 0 && nip98.tags.find((t) => t[0] === 'payload')[1] === bytesToHex(sha256(utf8ToBytes(vec.nip98.body))), 'NIP-98 login vector');
  {
    const e = JSON.parse(Buffer.from(vec.step_up.header.slice(6), 'base64').toString());
    const tags = [['u', vec.step_up.url], ['method', vec.step_up.method], ['payload', bytesToHex(sha256(utf8ToBytes(vec.step_up.body)))], ['idempotency-key', vec.step_up.idempotency_key]];
    check(verifyEventStrict(e).length === 0 && JSON.stringify(e) === JSON.stringify(vec.step_up.event) && JSON.stringify(e.tags) === JSON.stringify(tags) && e.id === examples['27235-step-up.json'].event.id,
      'step-up vector: the request and its Idempotency-Key, signed as in the example of 02 §3.2');
  }
  check(verifyEventStrict(vec.device_list.event).length === 0, 'kind 17710 device list vector');
  {
    // What the shop's phones say to each other (03 §4.6), encrypted by a third hand.
    const { standard, pair, valid, invalid, not_a_key: notKeys } = vec.nip44;
    const { getConversationKey: shared } = nip44.v2.utils;
    const refused = (f) => { try { f(); return false; } catch { return true; } };
    const key = shared(hexToBytes(pair.secret_a), pair.public_b);
    const same = (k, x) => nip44.v2.encrypt(x.plaintext, k, hexToBytes(x.nonce)) === x.payload && nip44.v2.decrypt(x.payload, k) === x.plaintext;
    const first = shared(hexToBytes(standard.secret_a), bytesToHex(schnorr.getPublicKey(hexToBytes(standard.secret_b))));
    check(bytesToHex(first) === standard.conversation_key && same(first, standard) && bytesToHex(key) === pair.conversation_key && bytesToHex(shared(hexToBytes(pair.secret_b), pair.public_a)) === pair.conversation_key
      && valid.every((x) => same(key, x)), `${valid.length + 1} NIP-44 texts, the standard's own example among them, encrypt and open the same way`);
    const opened = Object.entries(invalid).filter(([, payload]) => !refused(() => nip44.v2.decrypt(payload, key))).map(([why]) => why);
    check(!opened.length && notKeys.every((k) => refused(() => shared(hexToBytes(pair.secret_a), k))), `${Object.keys(invalid).length} NIP-44 payloads and ${notKeys.length} keys are refused` + opened.map((w) => `\n  opened: ${w}`).join(''));
    check(vec.message_keys.every((k) => vouches(testKey(k.device_role).pk, k.message_key)), `${vec.message_keys.length} message keys are vouched for by their device keys`);
    const wrong = vec.remote_charges.flatMap((m) => {
      const { inner, problems } = unwrap(m.wrap, testKey('message-' + m.to).sk);
      return [...problems, ...eventProblems(m.event), ...(JSON.stringify(inner) === JSON.stringify(m.event) && inner.content === canonicalJson(m.says) ? [] : ['the wrap holds another event'])].map((p) => `${m.name}: ${p}`);
    });
    check(!wrong.length, `${vec.remote_charges.length} messages about a card sale on another phone open, and fit their schema` + wrong.map((p) => `\n  ${p}`).join(''));
    check([['27710-remote-charge.json', 0], ['27710-remote-charge-status.json', 1]].every(([file, i]) => JSON.stringify([examples[file].inner, examples[file].wrap]) === JSON.stringify([vec.remote_charges[i].event, vec.remote_charges[i].wrap])),
      'the signed examples of 03 §4.6 are made the same way in Go');
  }
  {
    // The owner's copy of the root key (03 §4.1): both apps read these, and write the last one again.
    const { decrypt } = await import('nostr-tools/nip49');
    const { secret, cases } = JSON.parse(readFileSync(join(root, 'mobile', 'conformance', 'ncryptsec.json'), 'utf8'));
    const wrong = cases.filter((c) => { try { return bytesToHex(decrypt(c.ncryptsec, c.password)) !== secret; } catch { return true; } });
    check(!wrong.length, `${cases.length} copies of a key under a password (NIP-49) open with nostr-tools` + wrong.map((c) => `\n  ${c.about}`).join(''));
  }
  check(vec.canonical_json.every((c) => canonicalJson(JSON.parse(c.json)) === c.canonical), `${vec.canonical_json.length} canonical JSON vectors match JavaScript's canonicalJson`);
  {
    const entries = vec.journal.entries;
    const chained = entries.every((e, i) =>
      verifyEventStrict(e.event).length === 0 && e.event.kind === 7714 && e.event.content === canonicalJson(e.fields) &&
      JSON.parse(e.event.content).prev === (i === 0 ? null : entries[i - 1].event.id) && e.event.pubkey === testKey(vec.journal.device_role).pk);
    check(chained, 'kind 7714 journal vector: canonical content, signatures and the prev chain');
    const wrong = entries.map((e) => eventProblems(e.event)).filter((p) => p.length);
    check(!wrong.length, `its ${entries.length} entries fit the journal's schema` + wrong.map((p) => `\n  ${p.join('; ')}`).join(''));
  }
  {
    // What a shop signs for everybody, built here a third time from what the API says of it (03 §4.5).
    const { device_role: phone, root_role: owner, links, profiles } = vec.public_events;
    const root = testKey(owner).pk;
    const link = ({ id, title, url, amount: value, currency, single_use: once, expires_at: end }) => ({ kind: once ? 7710 : 37710,
      tags: [...(once ? [] : [['d', url.split('/').pop()], ['title', title], ['price', (value / 100).toFixed(2), currency]]), ['merchant', root], ...(end ? [['expiration', String(Date.parse(end) / 1000)]] : [])],
      content: { v: 1, amount: { value, currency, exponent: 2 }, methods: ['pix'], checkout_url: url, ...(once ? { request_id: id, description: title, expires_at: end } : { title }) } });
    const profile = (p) => ({ kind: 17711, tags: [['v', '1'], ...p.receipts.relays.map((r) => ['relay', r])], content: p });
    const made = [...links.map((x) => [x.event, link(x.link), phone]), ...profiles.map((x) => [x.event, profile(x.profile), owner])];
    const wrong = made.map(([ev, want, role]) => (ev.kind === want.kind && ev.content === canonicalJson(want.content) && JSON.stringify(ev.tags) === JSON.stringify(want.tags) && ev.pubkey === testKey(role).pk ? eventProblems(ev) : [`kind ${ev.kind}, "${want.content.title ?? want.content.description ?? want.content.display_name}" is built otherwise`]));
    check(!wrong.flat().length, `${links.length} payment links and requests and ${profiles.length} shop profiles, as phones sign them, fit their schemas` + wrong.flat().map((p) => `\n  ${p}`).join(''));
    check([['37710-payment-link.json', links[0]], ['7710-payment-request.json', links[1]], ['17711-merchant-profile.json', profiles[0]]].every(([file, { event }]) => examples[file].content === event.content
      && JSON.stringify(examples[file].tags) === JSON.stringify(event.tags)), 'the signed examples of 03 §4.5 are built the same way');
    const shown = codeBlocks(docs.find((d) => d.rel.endsWith('02-api-reference.md')).text, 'json').find((b) => b.includes('"object": "public_profile"'));
    const { profile: said, published } = JSON.parse(shown);
    const out = examples['17711-merchant-profile.json'];
    check(canonicalJson(said) === out.content && published.event_id === out.id && Date.parse(published.at) === out.created_at * 1000, '02 §8.11 shows the profile of the signed example');
  }
  const j = vec.jwk_thumbprint.jwk;
  check(Buffer.from(sha256(utf8ToBytes(`{"crv":"${j.crv}","kty":"${j.kty}","x":"${j.x}","y":"${j.y}"}`))).toString('base64url') === vec.jwk_thumbprint.thumbprint, 'JWK thumbprint (RFC 7638)');
  const { createDecipheriv } = await import('node:crypto');
  const blob = Buffer.from(vec.dev_card.ciphertext_base64, 'base64');
  const dc = createDecipheriv('aes-256-gcm', Buffer.from(vec.dev_card.key, 'hex'), blob.subarray(0, 12));
  dc.setAAD(Buffer.from(vec.dev_card.ksn));
  dc.setAuthTag(blob.subarray(blob.length - 16));
  check(Buffer.concat([dc.update(blob.subarray(12, blob.length - 16)), dc.final()]).toString() === vec.dev_card.plaintext, 'sandbox card blob decrypts');
  check(vec.brcode.every((b) => crc16(b.code.slice(0, -4)) === b.code.slice(-4)), 'BR Code CRCs');
  // A static code from its parts, a third time (the phones make them without a connection).
  const field = (id, value) => id + String(value.length).padStart(2, '0') + value;
  const staticCode = (c) => {
    const head = field('00', '01') + field('26', field('00', 'br.gov.bcb.pix') + field('01', c.key) + (c.description && field('02', c.description))) + field('52', '0000') + field('53', '986')
      + (c.centavos ? field('54', (c.centavos / 100).toFixed(2)) : '') + field('58', 'BR') + field('59', c.merchant_name) + field('60', c.merchant_city) + field('62', field('05', c.txid)) + '6304';
    return head + crc16(head);
  };
  check(vec.static_codes.every((c) => staticCode(c) === c.code), `${vec.static_codes.length} static Pix codes, the Banco Central's own example among them, rebuild from their parts`);
  // The on-device fraud model (07 §3.3), a third time: heaviest signals first, a noisy OR in
  // integer thousandths truncated at every step.
  const dr = vec.device_risk;
  const deviceScore = (signals) => {
    const known = [...new Set(signals.filter((s) => s in dr.weights))].sort((a, b) => dr.weights[b] - dr.weights[a] || (a < b ? -1 : a > b ? 1 : 0));
    let clean = 1000;
    for (const s of known) clean = Math.trunc((clean * (1000 - dr.weights[s])) / 1000);
    return [1000 - clean, known.slice(0, dr.max_signals)];
  };
  check(dr.cases.every((c) => { const [m, sent] = deviceScore(c.signals); return m === c.score_milli && JSON.stringify(sent) === JSON.stringify(c.sent); }),
    `${dr.cases.length} device risk vectors (model ${dr.model}) match JavaScript's scoring`);
  const signalDocs = d07;
  check(Object.keys(dr.weights).every((s) => signalDocs.includes('`' + s + '`')), 'every device signal code is documented in 07 §3.3');
}

// ---------------------------------------------------------------- 6f. Browser scripts and a dispute's words
// Nothing builds the scripts the consoles serve, so a syntax error would show only in a browser.
const webDirs = [join(root, 'platform', 'internal', 'console', 'static'), join(root, 'platform', 'internal', 'backoffice', 'static')].filter(existsSync);
if (webDirs.length) {
  section('6f. Browser scripts');
  const scripts = webDirs.flatMap((dir) => readdirSync(dir, { recursive: true }).filter((f) => f.endsWith('.js')).map((f) => join(dir, f)));
  const broken = scripts.map((f) => [f, spawnSync(process.execPath, ['--input-type=module', '--check'], { input: readFileSync(f), encoding: 'utf8' })]).filter(([, r]) => r.status !== 0);
  check(!broken.length, `the ${scripts.length} scripts of the web consoles and the receipt page parse as modules` + broken.map(([f, r]) => `\n${relative(root, f)}: ${r.stderr.trim()}`).join(''));
  // evidence.js puts a disputed sale in words for the partner and for the operators.
  const ev = await import(join(webDirs[0], 'evidence.js'));
  const dispute = YAML.parse(readFileSync(join(root, 'api', 'openapi.yaml'), 'utf8')).components.schemas;
  const covers = (table, codes) => JSON.stringify(Object.keys(table).sort()) === JSON.stringify([...codes].sort());
  check(covers(ev.STATUS, dispute.DisputeStatus.enum) && covers(ev.CATEGORY, dispute.Dispute.properties.category.enum) && covers(ev.RECOMMENDATION, dispute.Dispute.properties.recommendation.enum),
    "a dispute's statuses, reasons and recommendations each have their words in the consoles, and no others");
}

// ---------------------------------------------------------------- 6g. Signed requests
// What takes money out of a merchant is signed by the partner's server (02 §1.7). One example, made in
// Go with the key RFC 9421 prints for tests: the reference, the guide's code and the web console agree.
if (existsSync(vecFile) && webDirs.length) {
  section('6g. HTTP Message Signatures (RFC 9421)');
  const s = JSON.parse(readFileSync(vecFile, 'utf8')).http_signature;
  const { createPrivateKey, createPublicKey, generateKeyPairSync, verify } = await import('node:crypto');
  const value = (headers) => Buffer.from(/^sig1=:([A-Za-z0-9+/=]+):$/.exec(headers.Signature)[1], 'base64');
  const request = { method: s.method, url: s.url, body: s.body, idempotencyKey: s.idempotency_key };
  check(verify(null, Buffer.from(s.base), createPublicKey(createPrivateKey(s.private_key)), value(s.headers)), 'the example verifies with the key of RFC 9421 B.1.4');
  const reference = docs.find((d) => d.rel.endsWith('02-api-reference.md')).text;
  const shown = codeBlocks(reference, 'http').find((b) => b.includes('Signature-Input:')) || '';
  check(shown.startsWith(`${s.method} ${new URL(s.url).pathname} HTTP/1.1\nHost: ${new URL(s.url).host}\n`) && shown.trimEnd().endsWith(`\n\n${s.body}`) && shown.includes(`\nIdempotency-Key: ${s.idempotency_key}\n`)
    && Object.entries(s.headers).every(([k, v]) => shown.includes(`\n${k}: ${v}\n`)) && codeBlocks(reference, 'text').includes(s.base + '\n'), '02 §1.7 shows it, header by header, and the text it signs');
  const guide = codeBlocks(docs.find((d) => d.rel.endsWith('10-integration-guide.md')).text, 'js').find((b) => b.includes('export function signatureHeaders'));
  if (guide) {
    const { signatureHeaders } = await import('data:text/javascript,' + encodeURIComponent(guide));
    check(JSON.stringify(signatureHeaders(s.private_key, request, s.created)) === JSON.stringify(Object.fromEntries(['Content-Digest', 'Signature-Input', 'Signature'].map((k) => [k, s.headers[k]]))), '10 §5: the JavaScript signer makes the same headers');
    const p256 = generateKeyPairSync('ec', { namedCurve: 'P-256' });
    const h = signatureHeaders(p256.privateKey.export({ type: 'pkcs8', format: 'pem' }), request, s.created);
    const signed = s.base.replaceAll(s.key_id, /keyid="(sig_[0-9a-f]{32})"/.exec(h['Signature-Input'])[1]);
    check(verify('sha256', Buffer.from(signed), { key: p256.publicKey, dsaEncoding: 'ieee-p1363' }, value(h)), '10 §5: and an ECDSA P-256 key signs too');
  } else bad('10 §5: no JavaScript signer found');
  const web = await import(join(webDirs[0], 'signing.js'));
  const { host, pathname } = new URL(s.url);
  const sent = { method: s.method, authority: host, path: pathname, body: s.body, idempotencyKey: s.idempotency_key };
  const covers = await web.signatureBase(sent, s.key_id, s.created);
  check(covers.base === s.base && covers.digest === s.headers['Content-Digest'] && `sig1=${covers.params}` === s.headers['Signature-Input']
    && await web.keyId(createPublicKey(s.private_key).export({ type: 'spki', format: 'der' })) === s.key_id, "the web console's signing.js covers the same text and names keys the same way");
  const pair = await crypto.subtle.generateKey({ name: 'ECDSA', namedCurve: 'P-256' }, false, ['sign', 'verify']);
  const spki = Buffer.from(await crypto.subtle.exportKey('spki', pair.publicKey));
  const own = { id: await web.keyId(spki), privateKey: pair.privateKey };
  const h = await web.sign(own, sent, s.created * 1000);
  check(createPublicKey(web.pem(spki)).equals(createPublicKey({ key: spki, format: 'der', type: 'spki' }))
    && verify('sha256', Buffer.from((await web.signatureBase(sent, own.id, s.created)).base), { key: createPublicKey(web.pem(spki)), dsaEncoding: 'ieee-p1363' }, value(h)), "a browser's key signs, and its public half exports as PEM");
}

// ---------------------------------------------------------------- 6h. What the builds download
// Each build stops at a file that is not the recorded one (05 §4.1). Here: that nothing is left out of the records.
const workflowDir = join(root, '..', '.github', 'workflows');
if (existsSync(workflowDir) && existsSync(join(root, 'mobile'))) {
  section('6h. What the builds download');
  const text = (...path) => readFileSync(join(root, ...path), 'utf8');
  const borrowed = readdirSync(workflowDir).filter((f) => f.startsWith('payments-')).flatMap((f) => [...readFileSync(join(workflowDir, f), 'utf8').matchAll(/uses: (.+)$/gm)].map((m) => `${f}: ${m[1]}`));
  const loose = borrowed.filter((u) => !/@[0-9a-f]{40} # v\d/.test(u));
  check(borrowed.length > 0 && !loose.length, `the ${borrowed.length} steps CI borrows are pinned to commits` + loose.map((u) => '\n' + u).join(''));
  const images = [...text('platform', 'Dockerfile').matchAll(/^FROM (\S+)/gm)].map((m) => m[1]).filter((i) => /[/:]/.test(i));
  check(images.length === 2 && images.every((i) => /:[^@]+@sha256:[0-9a-f]{64}$/.test(i)), "the platform's base images are pinned by digest");
  const pins = JSON.parse(text('mobile', 'ios', 'Package.resolved')).pins;
  const packages = [...text('mobile', 'ios', 'Package.swift').matchAll(/\.package\(url: "([^"]+)", (\w+): "([^"]+)"\)/g)];
  check(packages.length > 0 && packages.every(([, url, how, version]) => how === 'exact' && pins.some((p) => p.location === url && p.state.version === version)) && pins.every((p) => /^[0-9a-f]{40}$/.test(p.state.revision)),
    'every Swift package is an exact version, recorded with its commit');
  const toml = text('mobile', 'android', 'gradle', 'libs.versions.toml');
  const versions = Object.fromEntries([...toml.matchAll(/^(\w+) = "([^"]+)"$/gm)].map((m) => [m[1], m[2]]));
  const hashes = text('mobile', 'android', 'gradle', 'verification-metadata.xml');
  const libraries = [...toml.matchAll(/module = "([^:"]+):([^"]+)", version\.ref = "(\w+)"/g)].map(([, group, name, ref]) => `<component group="${group}" name="${name}" version="${versions[ref]}">`);
  const unrecorded = libraries.filter((l) => !hashes.includes(l));
  check(libraries.length > 0 && !unrecorded.length && hashes.includes('<verify-metadata>true</verify-metadata>') && [...hashes.matchAll(/<artifact name="[^"]+">\s*(\S+)/g)].every((m) => m[1] === '<sha256'),
    `the ${libraries.length} Android libraries we name have their hashes recorded` + unrecorded.map((l) => '\n' + l).join(''));
}

// ---------------------------------------------------------------- 6d. Web console formats and charts
// format.js holds the console's amount parsers and its sales chart model: the same rules and
// cases as Money.parseReais and Today in the Kotlin and Swift cores (TodayTest, TodayTests).
const consoleFormat = join(root, 'platform', 'internal', 'console', 'static', 'format.js');
if (existsSync(consoleFormat)) {
  section('6d. Web console formats and charts (same cases as the app cores)');
  const f = await import(consoleFormat);
  const reais = { '150': 15000, '150,5': 15050, '150,05': 15005, ' 0,99 ': 99, '1.234,56': 123456, '1.234.567': 123456700 };
  check(Object.entries(reais).every(([k, v]) => f.parseReais(k) === v) && ['', ',50', '1,234', '12.34', '1.23,00', 'abc', '-5', '1,2,3', '12345678901'].every((k) => f.parseReais(k) === null),
    'parseReais takes what people type and refuses "12.34" (never read as R$ 1.234 or R$ 12,34), as both apps do');
  const qty = { '0,5': '0.5', '1.234,56': '1234.56', '0.001': '0.001', '1.5': '1.5', '100.00': '100.00', '1.000.000': '1000000' };
  check(Object.entries(qty).every(([k, v]) => f.parseQuantity(k) === v) && ['1.000', '12.345', '', '-1', '1,2,3'].every((k) => f.parseQuantity(k) === null),
    'parseQuantity refuses an amount that could be a thousand or one ("1.000")');
  const shares = { '150': 150, ' 1 ': 1, '1.000': 1000, '1.000.000': 1000000 };
  check(Object.entries(shares).every(([k, v]) => f.parseShares(k) === v) && ['', '0', '-1', '1,5', '1.5', '10.00', '1.000.001', '99999999999999999999', 'dez'].every((k) => f.parseShares(k) === null),
    'parseShares takes "1.000" for a thousand, since nobody buys a part of a share, and refuses what is no whole number');
  const keys = [['cpf', '529.982.247-25', '52998224725'], ['cnpj', '00.000.000/e08g-12', '00000000E08G12'], ['email', ' Loja@example.com ', 'Loja@example.com'], ['phone', '(11) 98765-4321', '+5511987654321'],
    ['phone', '11 3333-4444', '+551133334444'], ['phone', '55 11 98765-4321', '+5511987654321'], ['phone', '+1 212 555-0100', '+12125550100'], ['phone', ' ', '']];
  check(keys.every(([type, typed, key]) => f.typedKey(type, typed) === key), 'typedKey reads a Pix key as people type it: with punctuation, and a phone without +55');
  const compact = { 0: 'R$ 0', 90000: 'R$ 900', 99950: 'R$ 1 mil', 149999: 'R$ 1,5 mil', 250000: 'R$ 2,5 mil', 1000000: 'R$ 10 mil', 1234000: 'R$ 12 mil',
    99999999: 'R$ 1 mi', 125000000: 'R$ 1,3 mi', 1500000000: 'R$ 15 mi' };
  check(Object.entries(compact).every(([k, v]) => f.compact(Number(k)) === v), 'compact axis labels match the app cores');
  const same = (a, b) => JSON.stringify(a) === JSON.stringify(b);
  // What a merchant reads for each ledger entry: one table in the console and one in each core.
  const words = (file, block, pair) => {
    const table = readFileSync(join(root, ...file.split('/')), 'utf8').match(block)?.[1] ?? '';
    return Object.fromEntries([...table.matchAll(pair)].map((m) => [m[1], m[2]]).sort(([a], [b]) => (a < b ? -1 : 1)));
  };
  const web = words('platform/internal/console/static/app.js', /const ENTRY = \{([\s\S]*?)\n\};/, /(\w+): '([^']*)'/g);
  const kt = words('mobile/android/core/src/main/kotlin/br/com/gooners/pay/core/wording/Wording.kt', /val entries = mapOf\(([\s\S]*?)\n {4}\)/, /"(\w+)" to "([^"]*)"/g);
  const swift = words('mobile/ios/Sources/GoonersPayKit/Wording.swift', /let entries: \[String: String\] = \[([\s\S]*?)\n {4}\]/, /"(\w+)": "([^"]*)"/g);
  check(Object.keys(web).length >= 30 && same(web, kt) && same(web, swift),
    `the console and both apps use the same words for ${Object.keys(web).length} kinds of ledger entry` +
    (same(web, kt) && same(web, swift) ? '' : `; console and Android differ: ${!same(web, kt)}, console and iOS: ${!same(web, swift)}`));
  {
    const [w, k, s] = [
      words('platform/internal/console/static/app.js', /const ADJUSTMENT = \{([\s\S]*?)\n\};/, /(\w+): '([^']*)'/g),
      words('mobile/android/core/src/main/kotlin/br/com/gooners/pay/core/wording/Wording.kt', /val adjustments = mapOf\(([\s\S]*?)\n {4}\)/, /"(\w+)" to "([^"]*)"/g),
      words('mobile/ios/Sources/GoonersPayKit/Wording.swift', /let adjustments: \[String: String\] = \[([\s\S]*?)\n {4}\]/, /"(\w+)": "([^"]*)"/g),
    ];
    const content = (file) => JSON.parse(readFileSync(join(root, 'nostr', 'schemas', file), 'utf8')).$defs.content.properties;
    const types = [...content('kind-7713.settlement-statement.schema.json').adjustments.items.properties.type.enum].sort();
    check(same(w, k) && same(w, s) && same(Object.keys(w), types), 'the console and both apps have the same words for every adjustment a statement can list');
    const claim = words('platform/internal/console/static/claim/claim.js', /const CHANGES = \{([\s\S]*?)\n\};/, /(\w+): '([^']*)'/g);
    check(same(Object.keys(claim), types) && same([...content('kind-7712.adjustment.schema.json').type.enum].sort(), types), 'each of them has a signed note (kind 7712), and the receipt page has words for it');
  }
  {
    // A standing payout: its sentence, as the platform writes it to the merchant, and why it sent nothing or ended.
    const standing = JSON.parse(readFileSync(vecFile, 'utf8')).payout_schedules;
    check(standing.every((c) => f.standingWords(c.schedule) === c.words), `the console says what ${standing.length} standing payouts do in the platform's words`);
    const tables = (name) => [
      words('platform/internal/console/static/format.js', new RegExp(`const ${name.toUpperCase()} = \\{([\\s\\S]*?)\\n\\};`), /(\w+): '([^']*)'/g),
      words('mobile/android/core/src/main/kotlin/br/com/gooners/pay/core/wording/Wording.kt', new RegExp(`val ${name} = mapOf\\(([\\s\\S]*?)\\n {4}\\)`), /"(\w+)" to "([^"]*)"/g),
      words('mobile/ios/Sources/GoonersPayKit/Wording.swift', new RegExp(`let ${name}: \\[String: String\\] = \\[([\\s\\S]*?)\\n {4}\\]`), /"(\w+)": "([^"]*)"/g),
    ];
    const [skipped, ended] = [tables('skipped'), tables('ended')];
    const codes = (schema) => [...openapi.components.schemas[schema].enum].sort();
    check([skipped, ended].every(([w, k, s]) => same(w, k) && same(w, s)) && same(Object.keys(skipped[0]), codes('PayoutSkipped'))
      && same([...Object.keys(ended[0]), 'canceled', 'replaced'].sort(), codes('PayoutScheduleEnd')),
    'the console and both apps have the same words for why a standing payout sent nothing, and for each way it ends unasked');
  }
  {
    // What a merchant owes: one sentence, with the amount in the middle.
    const parts = f.owes(37000).split('R$\u00a0370,00');
    const sources = ['mobile/android/core/src/main/kotlin/br/com/gooners/pay/core/wording/Wording.kt', 'mobile/ios/Sources/GoonersPayKit/Wording.swift'].map((file) => readFileSync(join(root, ...file.split('/')), 'utf8'));
    check(parts.length === 2 && sources.every((src) => parts.every((part) => src.includes(part))), 'the console and both apps say what a merchant owes in the same words');
  }
  {
    // Payment links and the shop's public name: how a link stands, every sentence of the console's page, and its refusals.
    const console_ = ['app.js', 'format.js'].map((file) => readFileSync(join(root, 'platform', 'internal', 'console', 'static', file), 'utf8')).join('\n');
    const apps = ['mobile/android/core/src/main/kotlin/br/com/gooners/pay/core/wording/Wording.kt', 'mobile/ios/Sources/GoonersPayKit/Wording.swift'].map((file) => readFileSync(join(root, ...file.split('/')), 'utf8'));
    const states = Object.fromEntries([...(console_.match(/const LINK = \{(.*)\};/)?.[1] ?? '').matchAll(/(\w+): \['([^']*)'/g)].map((m) => [m[1], m[2]]));
    const table = (src, block, pair) => Object.fromEntries([...(src.match(block)?.[1] ?? '').matchAll(pair)].map((m) => [m[1], m[2]]));
    check(same(Object.keys(states), openapi.components.schemas.PaymentLinkStatus.enum) && same(states, table(apps[0], /val links = mapOf\((.*)\)/, /"(\w+)" to "([^"]*)"/g))
      && same(states, table(apps[1], /let links = \[(.*)\]/, /"(\w+)": "([^"]*)"/g)), 'the console and both apps have the same word for every state of a payment link');
    const sentences = ['O cliente abre o endereço em qualquer celular, vê a loja e o valor, e paga com Pix. O preço não muda depois: para outro preço, faça outro link.', 'Nenhum pagamento ainda', '. Pague com Pix em ',
      'Aponte a câmera do celular e pague com Pix.', 'Mande só a quem vai pagar: o link vale uma vez, e o endereço não dá para adivinhar.', 'Encerrar este link? O cliente não consegue mais pagar por ele.',
      'Encerrar este link? Ninguém mais começa a pagar por ele. Um link encerrado não volta.', 'O endereço continua no ar e diz ao cliente que não recebe mais.', 'Os endereços começam com ',
      '. Quem já tem um endereço continua pagando por ele se o nome mudar.', 'O primeiro link dá à loja um nome tirado do nome dela. Se preferir, escolha antes.',
      'Os links novos já saem com ele. Uma loja pode ter até cinco nomes, e nenhum passa para outra.', 'O perfil público da loja está no ar no Nostr, assinado pelo dono.', 'O perfil público da loja no Nostr ainda diz o que valia antes.'];
    const refusals = ['Já há muitos links com este título.', 'Falta dizer o que está sendo pago.', 'Este nome já é de outra loja.', 'Este nome não pode mais ser usado.', 'Esta loja já teve cinco nomes.', 'Este nome não serve.', 'Este nome é reservado.']
      .map((first) => `${first} ${console_.split(`['${first}', '`)[1]?.split("'")[0]}`);
    const odd = [...sentences.filter((x) => !console_.includes(x)), ...[...sentences, ...refusals].filter((x) => !apps.every((src) => src.includes(x)))];
    check(odd.length === 0, `the console and both apps say the same of links and public names, in ${sentences.length + refusals.length} sentences${odd.length ? `; not everywhere: ${odd.join(' | ')}` : ''}`);
  }
  {
    // The three suitability questions: each line is a name, the question and its three answers.
    const questions = (file, block) => (readFileSync(join(root, ...file.split('/')), 'utf8').match(block)?.[1] ?? '').trim().split('\n')
      .map((line) => [line.match(/\w+/)?.[0], [...line.matchAll(/(["'])(.*?)\1/g)].map((m) => m[2]).filter((w) => !/^[a-z]+$/.test(w))]);
    const [w, k, s] = [
      questions('platform/internal/console/static/app.js', /const SUITABILITY = \{([\s\S]*?)\n\};/),
      questions('mobile/android/core/src/main/kotlin/br/com/gooners/pay/core/wording/Wording.kt', /val suitability = listOf\(([\s\S]*?)\n {4}\)/),
      questions('mobile/ios/Sources/GoonersPayKit/Wording.swift', /let suitability: [^=]*= \[([\s\S]*?)\n {4}\]/),
    ];
    const asked = Object.keys(openapi.components.schemas.SuitabilityAnswers.properties);
    check(same(w, k) && same(w, s) && same(w.map(([name]) => name).sort(), asked.sort()) && w.every(([, words]) => words.length === 4),
      'the console and both apps ask the same three suitability questions, those of the API, with the same answers');
  }
  check(same(f.phoneState({ id: 'dev_1', status: 'active' }), ['Vende', 'ok', '']) && Object.entries({ root_key: 'retirado pelo dono', device: 'parado por outro aparelho da loja', partner: 'parado pelo parceiro', operator: 'parado pela operação da goonersPAY' })
    .every(([by, words]) => same(f.phoneState({ id: 'dev_1', status: 'revoked', revoked_by: by, revoked_by_device: by === 'device' ? 'dev_2' : null }), ['Parado', '', words]))
    && same(f.phoneState({ id: 'dev_1', status: 'revoked', revoked_by: 'device', revoked_by_device: 'dev_1' }), ['Parado', '', 'saiu pelo próprio app']) && same(f.phoneState({ id: 'dev_1', status: 'revoked' }), ['Parado', '', ''])
    && same(openapi.components.schemas.StoppedBy.enum, ['root_key', 'device', 'partner', 'operator']), 'a phone that stopped says who stopped it, for every answer the contract allows');
  {
    // Why somebody stops a phone goes to the audit trail as it is written on the screen.
    const reasons = (file, block, one) => [...(readFileSync(join(root, ...file.split('/')), 'utf8').match(block)?.[1] ?? '').matchAll(one)].map((m) => m[1]);
    const w = reasons('platform/internal/console/static/app.js', /const why = select\(\[(\['perdido.*)\]\);/, /\['([^']+)', '[^']+'\]/g);
    check(w.length === 3 && same(w, reasons('mobile/android/core/src/main/kotlin/br/com/gooners/pay/core/wording/Wording.kt', /val STOP_REASONS = listOf\((.*)\)/, /"([^"]+)"/g))
      && same(w, reasons('mobile/ios/Sources/GoonersPayKit/Wording.swift', /let stopReasons = \[(.*)\]/, /"([^"]+)"/g)), 'the console and both apps offer the same reasons to stop a phone');
  }
  check(same(f.ticks(0), [0, 10000]) && same(f.ticks(50), [0, 100]) && same(f.ticks(12000), [0, 5000, 10000, 15000]) && same(f.ticks(1000000), [0, 500000, 1000000])
    && same(f.ticks(1200000), [0, 500000, 1000000, 1500000]) && same(f.axis(24), [0, 6, 12, 18, 23]) && same(f.axis(7), [0, 1, 2, 3, 4, 5, 6]) && same(f.axis(30), [0, 6, 12, 18, 24, 29]),
  'axis ticks and labels match the app cores');
  check(same(f.shares([10000, 2000]), [83, 17]) && same(f.shares([1, 1, 1]), [34, 33, 33]) && same(f.shares([0, 0]), [0, 0]) && f.change(50) === '+50%' && f.change(-12.5) === '−12,5%'
    && f.change(0) === '0%' && f.change(null) === null && f.versus('2026-10-30', true) === 'vs. sexta passada até agora' && f.versus('2026-11-01', false) === 'vs. domingo passado',
  'shares, changes and weekdays match the app cores');
  const ex = (section) => docJson.find((j) => j.doc.endsWith('02-api-reference.md') && j.value.object === section)?.value;
  const day = f.dayView(ex('day_summary'), true);
  const period = f.periodView(ex('period_summary'), '2026-11-06');
  check(day.title === 'Hoje' && day.change === '+50%' && day.compareName === 'sexta passada' && day.compare.length === 24 && same(day.ticks, [0, 5000, 10000])
    && day.labels[11] === '11h' && day.spoken[23] === '23h às 0h' && same(day.axis, [0, 6, 12, 18, 23]), 'the day example draws as both apps draw it');
  check(period.title === 'Últimos 7 dias' && period.range === '31/10 a 06/11' && period.change === '+12,4%' && period.versus === 'vs. os 7 dias anteriores até agora'
    && period.spoken[0] === 'sábado, 31/10' && same(period.byMethod.map((m) => m.method), ['credit', 'debit', 'pix']) && period.shares.reduce((a, b) => a + b, 0) === 100
    && same(period.ticks, [0, 50000, 100000, 150000]) && period.compare.length === 7, 'the period example draws as both apps draw it');
  const { cash: _, ...older } = ex('day_summary');
  check(same(day.cash, { sales: 3, gross: 4250 }) && same(period.cash, { sales: 9, gross: 13400 }) && same(f.dayView(older, true).cash, { sales: 0, gross: 0 }) && f.salesCount(1) === '1 venda' && f.salesCount(3) === '3 vendas',
    'cash is read apart from the totals, and is none from a platform that does not count it');
}

// ---------------------------------------------------------------- 6c. Web console verifier
// The console verifies statements in the browser with its own BIP-340 and RFC 6962 code
// (platform/internal/console/static/verify.js); it is held to the signed examples here.
const consoleVerify = join(root, 'platform', 'internal', 'console', 'static', 'verify.js');
if (existsSync(consoleVerify)) {
  section('6c. Web console verifier (browser code, run in Node)');
  const cv = await import(consoleVerify);
  const st = examples['7713-settlement-statement.json'];
  const rt = examples['7715-transparency-root.json'];
  const mid = JSON.parse(st.content).merchant_id;
  const keys = [K['platform-receipts'], K['platform-transparency']];
  const good = await cv.verifyStatement(st, rt, mid, keys);
  check(good.check.ok, 'the console verifies the example statement against the published root and keys');
  const forged = { ...st, content: st.content.replace(/"gross":\d+/, '"gross":1') };
  check(!(await cv.verifyStatement(forged, rt, mid, keys)).check.ok, 'the console rejects a statement with altered totals');
  const unlisted = { ...st, content: st.content.replace(/"adjustments":\[[^\]]*\]/, '"adjustments":[]') };
  check(!(await cv.verifyStatement(unlisted, rt, mid, keys)).check.totalsAddUp, 'the console rejects a refund that no adjustment lists');
  check(!(await cv.verifyStatement(st, rt, mid, [K['platform-receipts']])).check.ok, 'the console rejects a root signed by a key not on the list');
  check(!(await cv.verifyStatement(st, rt, 'mer_someone_else', keys)).check.ok, "the console rejects another merchant's statement");
  check(await cv.receiptIncluded(good.statement, examples['proof-receipt-0.json']), 'the console proves a receipt is in the statement');
  const events = Object.values(examples).filter((e) => e && typeof e.sig === 'string');
  const verified = await Promise.all(events.map((e) => cv.verifyEvent(e)));
  check(verified.every(Boolean), `the console's BIP-340 code verifies all ${events.length} example events`);
}

// ---------------------------------------------------------------- 6e. Receipt claim page
// The page a receipt's QR opens (platform/internal/console/static/claim/nostr.js) signs the
// relay's NIP-42 challenge and opens the gift wrap with its own BIP-340, NIP-44 v2 and NIP-59
// code; it is held here to the signed example and to nostr-tools.
const claimCrypto = join(root, 'platform', 'internal', 'console', 'static', 'claim', 'nostr.js');
if (existsSync(claimCrypto)) {
  section('6e. Receipt claim page (browser code, run in Node)');
  const cn = await import(claimCrypto);
  const pure = await import('nostr-tools/pure');
  const nt44 = await import('nostr-tools/nip44');
  const ex = examples['1059-receipt-giftwrap.json'];
  const k = ex.claim_url.split('#k=')[1];
  const opened = await cn.unwrap(ex.wrap, k, K['platform-receipts']).catch((e) => ({ error: e.message }));
  check(!opened.error && opened.seal.id === ex.seal.id && opened.inner.kind === 7711 && opened.inner.pubkey === K['platform-receipts'],
    'the claim page opens the example gift wrap with its claim key: wrap, seal and receipt signatures, signed by the receipts key' + (opened.error ? ': ' + opened.error : ''));
  const refused = async (wrap, signer) => cn.unwrap(wrap, k, signer).then(() => false, () => true);
  check(await refused({ ...ex.wrap, content: ex.wrap.content.slice(0, 40) + (ex.wrap.content[40] === 'A' ? 'B' : 'A') + ex.wrap.content.slice(41) }, K['platform-receipts']) &&
    await refused(ex.wrap, K['platform-transparency']), 'it refuses an altered wrap and a receipt sealed by another key');
  const sk = pure.generateSecretKey();
  const peer = pure.generateSecretKey();
  const hexOf = (b) => Buffer.from(b).toString('hex');
  const ev = await cn.signEvent({ kind: 22242, created_at: 1700000000, tags: [['relay', 'wss://relay.example'], ['challenge', 'c1']], content: '' }, hexOf(sk));
  check(cn.publicKey(hexOf(sk)) === pure.getPublicKey(sk) && pure.verifyEvent({ ...ev }), "its NIP-42 AUTH event is signed as nostr-tools expects (BIP-340, NIP-01 id)");
  const ckOurs = await cn.conversationKey(hexOf(sk), pure.getPublicKey(peer));
  const ckTheirs = nt44.v2.utils.getConversationKey(sk, pure.getPublicKey(peer));
  let interop = hexOf(ckOurs) === hexOf(ckTheirs);
  for (const msg of ['a', 'recibo ✓ R$ 12,90', 'x'.repeat(300), 'y'.repeat(65535)]) {
    interop &&= (await cn.nip44Decrypt(nt44.v2.encrypt(msg, ckTheirs), ckOurs)) === msg && nt44.v2.decrypt(await cn.nip44Encrypt(msg, ckOurs), ckTheirs) === msg;
  }
  check(interop, 'its NIP-44 v2 conversation keys and encryption interoperate with nostr-tools both ways (1 to 65,535 bytes)');
  const nip98 = await import('nostr-tools/nip98');
  const note = { receipt: opened.inner?.id };
  const signed = await nip98.unpackEventFromToken(await cn.httpAuth('https://r.example/c/opened', 'POST', JSON.stringify(note), k));
  check(await nip98.validateEvent(signed, 'https://r.example/c/opened', 'post', note).catch(() => false) && signed.pubkey === cn.publicKey(k),
    "it signs its note that the receipt was opened as nostr-tools expects (NIP-98: address, method and body)");
}

// ---------------------------------------------------------------- 7. External tools
if (!fast) {
  section('7. OpenAPI lint, Mermaid rendering, ledger SQL');
  const sub = (cmd, args) => spawnSync(cmd, args, { cwd: here, encoding: 'utf8' });
  const lint = sub('npx', ['--no-install', 'redocly', 'lint', '../api/openapi.yaml', '--config', 'redocly.yaml', '--format', 'stylish']);
  lint.status === 0 ? ok('openapi.yaml lints clean (Redocly)') : bad('openapi.yaml lint failed:\n' + (lint.stdout + lint.stderr).trim().split('\n').slice(-25).join('\n'));
  const mer = sub('node', ['check-mermaid.mjs']);
  mer.status === 0 ? ok(mer.stdout.trim().split('\n').pop()) : bad('Mermaid: ' + (mer.stdout + mer.stderr).trim());
  const led = sub('node', ['check-ledger.mjs']);
  if (led.status === 2) console.log('  skip ledger SQL (PostgreSQL not installed)');
  else led.status === 0 ? ok('ledger DDL, postings and invariants L1–L5 (PostgreSQL)') : bad('ledger:\n' + led.stdout);
}

console.log(`\n${passes} passed, ${failures} failed`);
process.exit(failures ? 1 : 0);
