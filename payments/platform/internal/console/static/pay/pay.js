// The page behind a payment link (docs/02 §4.8). It asks the platform for a Pix charge, shows its
// code, and follows it until it is paid or over. No account and no cookies: which payment this tab
// began stays in the tab, so that it finds it again when the customer comes back from the bank's app.

import { qr } from './qr.js';

const card = document.getElementById('pay');
const begun = card.innerHTML; // the button, as the server drew it
const address = location.pathname.replace(/\/+$/, '') + '/payments';
const EVERY = 3000; // ms between two questions while the code can be paid

const el = (tag, attrs = {}, ...children) => {
  const n = document.createElement(tag);
  for (const [k, v] of Object.entries(attrs)) {
    if (k.startsWith('on')) n.addEventListener(k.slice(2), v);
    else n.setAttribute(k, v);
  }
  n.append(...children.filter((c) => c != null));
  return n;
};
const muted = (text) => el('p', { class: 'muted' }, text);
const brl = (n) => (n / 100).toLocaleString('pt-BR', { style: 'currency', currency: 'BRL' });

const tab = {
  get id() { try { return sessionStorage.getItem(address); } catch { return null; } },
  set id(v) { try { if (v) sessionStorage.setItem(address, v); else sessionStorage.removeItem(address); } catch { /* the page works without it */ } },
};

/** Shows something else in the card, and has a screen reader say it. */
let drawn = '';
function show(key, ...parts) {
  if (key === drawn) return;
  drawn = key;
  card.replaceChildren(...parts);
  card.tabIndex = -1;
  card.focus({ preventScroll: true });
}

/** One request; status 0 when no answer came. */
async function ask(method, path = '') {
  try {
    const r = await fetch(address + path, { method, cache: 'no-store', signal: AbortSignal.timeout?.(20000) });
    return { status: r.status, body: await r.json(), wait: Number(r.headers.get('Retry-After')) || 0 };
  } catch {
    return { status: 0 };
  }
}

const again = (label) => el('button', { type: 'button', class: 'primary wide', onclick: begin }, label);

async function begin() {
  show('opening', muted('Gerando o código Pix…'));
  const { status, body, wait } = await ask('POST');
  if (status === 200) {
    follow(body);
  } else if (status === 404 || status === 409) {
    location.reload(); // the server says why: paid, closed or over
  } else if (status === 429) {
    show('busy', el('h2', {}, 'Muita gente está pagando agora'), muted(`Nada foi cobrado. Tente de novo ${wait > 60 ? `em ${Math.ceil(wait / 60)} minutos` : 'daqui a um minuto'}.`), again('Tentar de novo'));
  } else {
    show('failed', el('h2', {}, 'O código não saiu'), muted('Não conseguimos falar com o banco agora. Nada foi cobrado.'), again('Tentar de novo'));
  }
}

let code = '', ends = 0, next = 0, asking = false, receiptTries = 0;

/** Draws a payment as the platform says it stands, and says when to ask again. */
function follow(p) {
  tab.id = p.id;
  clearTimeout(next);
  const later = (ms) => { next = setTimeout(look, ms); };
  switch (p.status) {
    case 'opening':
      show('opening', muted('Gerando o código Pix…'));
      return later(1500);
    case 'open':
      ends = performance.now() + (p.expires_in || 0) * 1000;
      code = p.br_code;
      if (p.expires_in > 0) showCode();
      else show('checking', el('h2', {}, 'O tempo deste código acabou'), muted('Estamos conferindo com o banco se ele foi pago. Isso leva até dois minutos.'));
      return later(EVERY);
    case 'paid':
      paid(p);
      if (!p.receipt_url && ++receiptTries < 20) later(EVERY); // the receipt is signed a moment later
      return undefined;
    default:
      tab.id = null;
      if (code) show('over', el('h2', {}, 'Este código não pode mais ser pago'), muted('Se você acabou de pagar, o dinheiro volta sozinho para a sua conta.'), again('Gerar outro código'));
      else show('failed', el('h2', {}, 'O código não saiu'), muted('Nada foi cobrado.'), again('Tentar de novo'));
      return undefined;
  }
}

async function look() {
  clearTimeout(next);
  if (asking || document.hidden) return; // asked again when the customer is back
  asking = true;
  const { status, body, wait } = await ask('GET', '/' + encodeURIComponent(tab.id ?? ''));
  asking = false;
  if (status === 200) return follow(body);
  if (status === 404) { // not of this link
    tab.id = null;
    return restart();
  }
  next = setTimeout(look, Math.max(wait * 1000, 3 * EVERY));
  return undefined;
}

function showCode() {
  if (drawn === 'code:' + code) return;
  const copy = el('button', { type: 'button', class: 'primary wide', onclick: async () => {
    try {
      await navigator.clipboard.writeText(code);
      copy.textContent = 'Código copiado ✓';
      setTimeout(() => { copy.textContent = 'Copiar código Pix'; }, 4000);
    } catch {
      copy.textContent = 'Toque no código abaixo e copie';
    }
  } }, 'Copiar código Pix');
  show('code:' + code, el('div', { class: 'code' },
    copy, qr(code),
    el('p', { class: 'mono text', tabindex: '0', 'aria-label': 'Pix copia e cola' }, code),
    el('ol', { class: 'how' },
      el('li', {}, 'Copie o código, ou leia o QR Code com outro aparelho.'),
      el('li', {}, 'No aplicativo do seu banco, escolha Pix copia e cola.'),
      el('li', {}, 'Confira o valor e pague. Esta página avisa quando o pagamento chegar.')),
    el('p', { class: 'left', id: 'left', 'aria-live': 'off' }, left())));
}

function left() {
  const s = Math.max(0, Math.round((ends - performance.now()) / 1000));
  return s >= 120 ? `O código vale por mais ${Math.floor(s / 60)} minutos.` : `O código vale por mais ${s} segundos.`;
}
setInterval(() => {
  const n = document.getElementById('left');
  if (n) n.textContent = left();
}, 1000);

function paid(p) {
  show('paid:' + (p.receipt_url || ''), el('h2', {}, el('span', { class: 'tick', 'aria-hidden': 'true' }, '✓ '), 'Pagamento recebido'),
    muted(`${brl(p.amount)} por Pix. A loja já foi avisada.`),
    p.receipt_url ? el('p', { class: 'actions' }, el('a', { class: 'button primary', href: p.receipt_url }, 'Ver comprovante')) : null);
}

function restart() {
  drawn = '';
  card.innerHTML = begun;
  document.getElementById('start')?.addEventListener('click', begin);
}

document.addEventListener('visibilitychange', () => { if (!document.hidden && tab.id && drawn !== 'opening') look(); });
restart();
if (tab.id) look();
