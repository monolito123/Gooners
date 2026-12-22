// The receipt claim page (docs/03 §3.2). The QR on the terminal opens /c#k=<claim key>; the
// key stays in the fragment, which the browser never sends anywhere. The page asks the
// platform's NIP-05 file which key signs receipts and which relays carry them, authenticates
// to each relay as the claim key (NIP-42), opens the gift wraps and the seals, checks every
// signature, and shows the receipt and what went back of the sale since. No account, no app,
// no cookies. It tells the platform that the receipt was opened, and nothing else.

import { httpAuth, publicKey, signEvent, unwrap } from './nostr.js';

const $ = (id) => document.getElementById(id);
const el = (tag, attrs = {}, ...children) => {
  const n = document.createElement(tag);
  for (const [k, v] of Object.entries(attrs)) {
    if (k === 'class') n.className = v;
    else if (k.startsWith('on')) n.addEventListener(k.slice(2), v);
    else n.setAttribute(k, v);
  }
  for (const c of children) if (c != null) n.append(c);
  return n;
};

function fail(title, text) {
  const s = $('status');
  s.className = 'card error';
  s.replaceChildren(el('h2', {}, title), el('p', { class: 'muted' }, text));
}

/** Hands over the gift wraps one relay holds for the claim key, and those it gets while the page is open. */
function listen(url, secret, claimPub, onWrap) {
  let ws;
  try {
    ws = new WebSocket(url);
  } catch {
    return;
  }
  const sub = 'claim-' + Math.random().toString(36).slice(2, 10);
  const req = () => ws.send(JSON.stringify(['REQ', sub, { kinds: [1059], '#p': [claimPub] }]));
  let authPending = false;
  ws.onopen = req;
  ws.onmessage = async (m) => {
    let f;
    try {
      f = JSON.parse(m.data);
    } catch {
      return;
    }
    if (f[0] === 'AUTH' && typeof f[1] === 'string') {
      authPending = true;
      const ev = await signEvent({ kind: 22242, created_at: Math.floor(Date.now() / 1000), tags: [['relay', url], ['challenge', f[1]]], content: '' }, secret);
      ws.send(JSON.stringify(['AUTH', ev]));
    } else if (f[0] === 'OK' && authPending) {
      authPending = false;
      if (f[2] === true) req();
    } else if (f[0] === 'EVENT' && f[1] === sub) {
      onWrap(f[2]);
    }
    // CLOSED (auth-required) needs no answer: the relay's AUTH does.
  };
}

const money = (a) =>
  new Intl.NumberFormat('pt-BR', { style: 'currency', currency: a.currency || 'BRL' }).format(Number(a.value) / 10 ** (a.exponent ?? 2));
const when = (iso) =>
  new Intl.DateTimeFormat('pt-BR', { dateStyle: 'short', timeStyle: 'short', timeZone: 'America/Sao_Paulo' }).format(new Date(iso));
const cnpj = (d) => (/^\d{14}$/.test(d) ? d.replace(/^(\d{2})(\d{3})(\d{3})(\d{4})(\d{2})$/, '$1.$2.$3/$4-$5') : d);
const brands = { visa: 'Visa', mastercard: 'Mastercard', elo: 'Elo', amex: 'American Express', hipercard: 'Hipercard' };

// What each adjustment is to the customer.
const CHANGES = {
  refund: 'Estorno',
  reversal: 'Venda cancelada',
  med_return: 'Devolução do Pix (MED)',
  chargeback: 'Contestação: valor devolvido ao banco do cartão',
  chargeback_reversed: 'Contestação encerrada a favor da loja',
};

/** What the customer paid in the end, after everything that went back. */
function left(amount, changes) {
  const value = changes.reduce((n, a) => n + (a.type === 'chargeback_reversed' ? 1 : -1) * Number(a.amount.value), Number(amount.value));
  return { ...amount, value: Math.max(value, 0) };
}

function methodLine(m = {}, inst = {}) {
  if (m.type === 'pix') return 'Pix';
  if (m.type === 'crypto') return 'Cripto' + (m.asset ? ` (${m.asset})` : '');
  const parts = [brands[m.brand] || m.application_label || 'Cartão'];
  if (m.funding === 'credit') parts.push('crédito');
  if (m.funding === 'debit') parts.push('débito');
  if (m.last4) parts.push('•••• ' + m.last4);
  if (inst.count > 1) parts.push(`em ${inst.count}x`);
  return parts.join(' ');
}

function render(receipt, adjustments) {
  const c = JSON.parse(receipt.content);
  const changes = adjustments.map((a) => JSON.parse(a.content)).sort((a, b) => Date.parse(a.processed_at) - Date.parse(b.processed_at));
  const auth = c.authorization || {};
  const method = c.method || {};
  const rows = [
    ['Data', when(c.paid_at || auth.approved_at || receipt.created_at * 1000)],
    ['Autorização', auth.code],
    ['NSU', auth.stan],
    ['Terminal', auth.terminal_id],
    ['Aplicação', method.application_label],
    ['AID', method.aid],
    ['ID do Pix', method.end_to_end_id],
    ['Rede', method.network],
    ['Transação', method.txid],
    ['Pagamento', c.payment_intent_id],
  ].filter(([, v]) => v);
  const download = () => {
    const signed = adjustments.length ? [receipt, ...adjustments] : receipt;
    const blob = new Blob([JSON.stringify(signed, null, 2)], { type: 'application/json' });
    const a = el('a', { href: URL.createObjectURL(blob), download: `comprovante-${c.receipt_id || receipt.id.slice(0, 12)}.json` });
    a.click();
    setTimeout(() => URL.revokeObjectURL(a.href), 1000);
  };
  const merchant = c.merchant || {};
  $('receipt').replaceChildren(...[
    el('h1', {}, merchant.name || 'Comprovante'),
    el('p', { class: 'merchant' }, [merchant.cnpj && 'CNPJ ' + cnpj(merchant.cnpj), merchant.address].filter(Boolean).join(' · ') || 'Comprovante de pagamento'),
    el('p', { class: 'amount' }, money(c.amount || {})),
    el('p', { class: 'method' }, methodLine(c.method, c.installments)),
    changes.length ? el('div', { class: 'changes' },
      el('ul', {}, ...changes.map((a) => el('li', {},
        el('span', {}, CHANGES[a.type] || 'Alteração', el('span', { class: 'muted small' }, when(a.processed_at))),
        el('span', { class: 'value' }, money(a.amount))))),
      el('p', { class: 'left' }, el('span', {}, 'Valor final'), el('span', { class: 'value' }, money(left(c.amount, changes))))) : null,
    el('dl', {}, ...rows.flatMap(([k, v]) => [el('dt', {}, k), el('dd', {}, String(v))])),
    el('div', { class: 'verified' },
      el('span', { class: 'tick', 'aria-hidden': 'true' }, '✓'),
      el('div', {},
        el('div', {}, 'Assinado pela goonersPAY'),
        el('div', { class: 'muted small' }, `receipts@${location.host}`),
        el('div', { class: 'mono muted' }, receipt.id))),
    el('p', { class: 'fiscal' }, c.fiscal_note || 'Comprovante de pagamento. Não é documento fiscal.'),
    el('div', { class: 'actions' },
      el('button', { class: 'primary', type: 'button', onclick: () => window.print() }, 'Imprimir ou salvar em PDF'),
      el('button', { type: 'button', onclick: download }, 'Baixar comprovante assinado')),
  ].filter(Boolean));
  $('status').hidden = true;
  $('receipt').hidden = false;
  document.title = `${money(c.amount || {})} · ${merchant.name || 'Comprovante'}`;
}

/** Tells the platform, signed with the link's key, that the receipt was opened: evidence if the sale is disputed. */
async function opened(receipt, secret) {
  const url = location.origin + location.pathname.replace(/\/$/, '') + '/opened';
  const body = JSON.stringify({ receipt: receipt.id });
  try {
    await fetch(url, { method: 'POST', body, keepalive: true, headers: { Authorization: await httpAuth(url, 'POST', body, secret) } });
  } catch {} // the customer has the receipt all the same
}

async function main() {
  const m = /(?:^#|&)k=([0-9a-fA-F]{64})(?:&|$)/.exec(location.hash);
  if (!m) {
    fail('Link incompleto', 'Este endereço não traz a chave do comprovante. Abra o link completo do QR code da compra.');
    return;
  }
  const secret = m[1].toLowerCase();
  let claimPub;
  try {
    claimPub = publicKey(secret);
  } catch {
    fail('Link inválido', 'A chave deste link não é válida. Confira o QR code da compra.');
    return;
  }
  let signer, relays;
  try {
    const info = await (await fetch('/.well-known/nostr.json?name=receipts', { cache: 'no-store' })).json();
    signer = info.names && info.names.receipts;
    relays = (info.relays && info.relays[signer]) || [];
  } catch {}
  if (!signer || !relays.length) {
    fail('Comprovantes indisponíveis', 'Não foi possível consultar a goonersPAY agora. Tente de novo em instantes.');
    return;
  }
  // A relay that lags, or lies, does not keep the others' receipt from showing.
  let receipt;
  let altered = false;
  const adjustments = new Map();
  const onWrap = async (wrap) => {
    let inner;
    try {
      ({ inner } = await unwrap(wrap, secret, signer));
    } catch {
      altered = true;
      return;
    }
    if (inner.kind === 7711 && !receipt) {
      receipt = inner;
      opened(receipt, secret);
    } else if (inner.kind === 7711) return;
    else if (inner.kind === 7712 && !adjustments.has(inner.id)) adjustments.set(inner.id, inner);
    else return;
    if (receipt) render(receipt, [...adjustments.values()].filter((a) => a.tags.some((t) => t[0] === 'e' && t[1] === receipt.id && t[3] === 'receipt')));
  };
  relays.forEach((url) => listen(url, secret, claimPub, onWrap));
  // A receipt of seconds ago may still be on its way: the page goes on listening.
  setTimeout(() => {
    if (receipt) return;
    if (altered) fail('Comprovante inválido', 'As assinaturas deste comprovante não conferem. Não o use como prova de pagamento.');
    else fail('Comprovante não encontrado', 'Ele pode levar alguns segundos para chegar: deixe esta página aberta ou tente de novo em instantes. O comprovante fica disponível por 90 dias.');
  }, 8000);
}

main();
