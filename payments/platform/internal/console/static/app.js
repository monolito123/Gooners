// goonersPAY web console. Signs in with a partner API key, kept in this page's memory only
// (a reload asks for it again), and calls the API on this same origin. Every function of the
// API has a screen; the money screens follow docs/06: one number first, prices before
// commitment, one primary action per card, calm errors that say what happened, what it means
// for the money and what to do next.
import * as verify from './verify.js';
import { icon } from './icons.js';
import { salesChart, methodMix } from './chart.js';
import * as dispute from './evidence.js';
import * as signing from './signing.js';
import { qr } from './qr.js';
import { chartFamily, dayView, linkMessage, linkPaid, linkState, methodName, owes, parseQuantity, parseReais, parseShares, periodView, phoneState, salesCount, standingEnd, standingRun, standingWords, statusOf, taxId, typedKey } from './format.js';

// ---------------------------------------------------------------- state and API

const S = { key: '', env: '', merchants: load('gp.merchants', []), merchant: load('gp.merchant', null), flash: null, link: null, timers: [], signer: null, ahead: 0 };

function load(k, d) {
  try {
    return JSON.parse(localStorage.getItem(k)) ?? d;
  } catch {
    return d;
  }
}
function save(k, v) {
  try {
    localStorage.setItem(k, JSON.stringify(v));
  } catch {
    /* private mode: the console still works, it just forgets */
  }
}

class ApiError extends Error {
  constructor(status, body) {
    super((body && (body.detail || body.title)) || `HTTP ${status}`);
    this.status = status;
    this.body = body;
  }
}

// A request whose answer never came may have been carried out. Sent again, it keeps its
// Idempotency-Key, so the platform answers it instead of paying a second time (docs/02 §1.4).
const unanswered = new Map();

// What sends money out goes signed by this browser's key, once the platform knows it (docs/02 §1.7).
const SIGNED = /^\/v1\/(payouts|payout-schedules|crypto\/withdrawals|international\/payouts|transfers|merchants\/[^/]+\/enrollment-codes)$/;
async function signature(request) {
  if (!S.signer && signing.possible()) {
    const own = await signing.load().catch(() => null);
    if (own && (await api('GET', '/v1/signing-keys')).data.some((k) => k.id === own.id && !k.revoked)) S.signer = own;
  }
  return S.signer ? signing.sign(S.signer, request, Date.now() + S.ahead) : {};
}

async function api(method, path, body) {
  const headers = { Authorization: 'Bearer ' + S.key };
  const file = body instanceof File;
  const sent = body === undefined || file ? body : JSON.stringify(body);
  const request = `${method} ${path} ${file ? [body.name, body.size, body.lastModified].join() : sent}`;
  if (body !== undefined) headers['Content-Type'] = file ? body.type : 'application/json';
  if (method === 'POST') {
    headers['Idempotency-Key'] = unanswered.get(request) ?? crypto.randomUUID();
    unanswered.set(request, headers['Idempotency-Key']);
    if (SIGNED.test(path)) Object.assign(headers, await signature({ method, authority: location.host, path, body: sent, idempotencyKey: headers['Idempotency-Key'] }));
  }
  let r;
  let text;
  try {
    r = await fetch(path, { method, headers, body: sent });
    S.ahead = Date.parse(r.headers.get('Date')) - Date.now() || 0; // a signature names the platform's time, not this computer's
    if (r.ok && r.headers.has('Content-Disposition')) return await r.blob(); // a document
    text = await r.text();
  } catch {
    throw new ApiError(0, { title: 'Sem resposta' });
  }
  if (r.status < 500 && !(r.status === 409 && text.includes('idempotency_in_progress'))) unanswered.delete(request);
  let data = null;
  try {
    data = text ? JSON.parse(text) : null;
  } catch {
    data = { detail: text };
  }
  if (data?.code === 'signature_required') S.signer = null; // its key may have been revoked: look again next time
  if (!r.ok) throw new ApiError(r.status, data);
  return data;
}

// Why money may not leave a merchant whose root key was reported stolen or just replaced (docs/03
// §4.4), or one of whose phones was stopped from another one (§4.2).
const frozenWhy = ({ reason, until }) => (reason === 'device_stopped' ? `Um celular da loja parou outro; saques, transferências e envios voltam quando o dono confirmar no app, ou em ${when(until)}. As vendas continuam.`
  : until ? `A chave raiz foi trocada; saques, transferências e envios voltam em ${when(until)}. As vendas continuam.`
    : 'A chave raiz está sendo trocada pela operação da goonersPAY. As vendas continuam.');

/** What happened, what it means for the money, what to do next. */
function explain(e) {
  const d = (e.body && e.body.detail) || e.message || '';
  switch (e.status) {
    case 0: return ['A plataforma não respondeu.', 'O pedido pode ter sido feito. Confira a rede e tente de novo: o mesmo pedido não é feito duas vezes.'];
    case 401: return ['A chave de API foi recusada.', 'Nada mudou. Confira a chave e entre de novo.'];
    case 403:
      if (e.body && e.body.code === 'signature_required') return ['Falta a assinatura de uma chave registrada.', 'Nada foi feito. A chave deste navegador se cria e se confere em Chaves de assinatura.'];
      if (e.body && e.body.code === 'address_refused') return ['Endereço recusado pela verificação de sanções.', 'Nada foi enviado. A tentativa fica registrada para a equipe de compliance.'];
      return ['Esta chave não tem permissão para isso.', `Peça uma chave com o escopo ${d}.`];
    case 404:
      if (e.body && e.body.code === 'investor_profile_missing') return ['Falta o perfil de investidor.', 'Nada foi pedido. Responda as três perguntas antes de investir.'];
      return ['Não encontrado.', d || 'Confira o identificador.'];
    case 409:
      if (e.body && e.body.code === 'market_closed') return ['A B3 está fechada.', `Nada foi pedido. ${opens((/ at (\S+Z)$/.exec(d) || [])[1])}`];
      if (e.body && e.body.code === 'investor_profile_unsuitable') return ['Seu perfil é conservador.', 'Nada foi comprado: ações, FIIs, ETFs e BDRs podem perder valor. Se isso mudou, responda o questionário de novo.'];
      if (e.body && e.body.code === 'payouts_frozen') return ['As saídas de dinheiro deste lojista estão paradas.', 'Nada saiu. ' + frozenWhy({ reason: / was stopped$/.test(d) ? 'device_stopped' : '', until: (/until (\S+Z)/.exec(d) || [])[1] })];
      if (e.body && e.body.code === 'cancel_window_closed') return ['Esta venda não pode mais ser cancelada.', 'O cancelamento só vale no dia da venda. Faça um estorno: o cliente recebe o dinheiro de volta do mesmo jeito.'];
      if (e.body && e.body.code === 'already_paid') return ['O cliente já tinha pago.', 'A venda está concluída. Se for o caso, faça um estorno.'];
      if (e.body && e.body.code === 'merchant_not_active') return ['Este lojista não pode receber nem sacar agora.', 'Nada foi feito. A situação dele está em Lojistas.'];
      if (/ was already paid$/.test(d)) return ['O cliente já tinha pago.', 'O link já acabou, e a venda está em Pagamentos.'];
      if (/too many links with this title/.test(d)) return ['Já há muitos links com este título.', 'Nada foi feito. Escreva outro.'];
      if (/the name \S+ is taken/.test(d)) return ['Este nome já é de outra loja.', 'Nada mudou. Escolha outro.'];
      if (/the name \S+ was withdrawn/.test(d)) return ['Este nome não pode mais ser usado.', 'Nada mudou. A operação da goonersPAY o retirou; escolha outro.'];
      if (/a shop has at most \d+ names/.test(d)) return ['Esta loja já teve cinco nomes.', 'Nada mudou. Ela pode voltar a um que já foi dela.'];
      if (/request a new quote/.test(d)) return ['Esta cotação não vale mais.', 'Nada saiu. O saldo ou os recebíveis mudaram desde então: peça outra.'];
      if (/payout has already ended/.test(d)) return ['Este saque programado já tinha parado.', 'Nada mudou. Atualize a página para ver o que vale agora.'];
      if (/a dispute takes \d+ files/.test(d)) return ['Já são cinco documentos.', 'Apague um para juntar outro.'];
      if (e.body && e.body.code === 'idempotency_in_progress') return ['O pedido anterior ainda está sendo feito.', 'Espere um instante e tente de novo: ele não é feito duas vezes.'];
      return ['Não foi possível agora.', d];
    case 413: return ['O documento é grande demais.', 'Nada foi guardado. Cada documento pode ter até 4 MB.'];
    case 410: return ['Expirou.', 'Peça uma nova cotação; o preço anterior não vale mais.'];
    case 422:
      if (e.body && e.body.code === 'travel_rule_rejected') return ['A instituição de destino recusou a transferência.', 'Nada foi enviado. Confira com o destinatário o nome e a conta informados. ' + d];
      if (e.body && e.body.code === 'refund_failed') return ['O estorno foi recusado.', 'O cliente não recebeu nada, e o valor voltou para o saldo do lojista. Combine com o cliente outra forma de devolver.'];
      if (/ held, \d+ to sell/.test(d)) return ['O lojista não tem tantas na carteira.', 'Nada foi vendido. Confira as posições abaixo.'];
      if (/ owes \d+/.test(d)) return ['Nada saiu.', owes(Number(/ owes (\d+)/.exec(d)[1]))];
      if ((e.body && e.body.code === 'insufficient_funds') || /insufficient funds|holds less than/.test(d)) return ['Saldo insuficiente.', 'Nada foi cobrado. Use um valor menor ou receba antes.'];
      if (/destination\.key /.test(d)) return ['A chave Pix não confere com o tipo escolhido.', 'Nada saiu. Confira o tipo e a chave.'];
      if (/a file is a PDF/.test(d)) return ['Este tipo de documento não serve.', 'Nada foi guardado. Mande um PDF, um JPEG ou um PNG.'];
      if (/the answer is empty/.test(d)) return ['A defesa está vazia.', 'Nada foi enviado. Explique a venda ou junte um documento.'];
      if (e.body && e.body.code === 'unlisted_instrument') return ['Não encontramos este código.', 'Nada foi pedido. Os códigos da B3 têm quatro letras ou números e a classe, como PETR4, B3SA3 ou BOVA11.'];
      if (/ trades at least /.test(d)) return ['Quantia pequena demais.', `Nada foi cobrado. O mínimo na corretora é ${d.split(' trades at least ')[1].replace(' and ', ' e ').replace(/(\d)\.(\d)/g, '$1,$2')}.`];
      if (/: title says what/.test(d)) return ['Falta dizer o que está sendo pago.', 'Nada foi feito. Escreva um título de até 80 letras.'];
      if (/ above the limit of \d+ centavos/.test(d)) return ['Valor alto demais.', `Nada foi feito. O máximo por pagamento é ${brl(Number(/limit of (\d+)/.exec(d)[1]))}.`];
      if (/: name has \d+ to/.test(d)) return ['Este nome não serve.', 'Nada mudou. Use de 3 a 30 letras minúsculas sem acento, números e hífens.'];
      if (/ is kept free,/.test(d)) return ['Este nome é reservado.', 'Nada mudou. Um cliente o tomaria por outra empresa; escolha outro.'];
      return ['Algo no pedido não confere.', d];
    case 503:
      if (e.body && e.body.code === 'not_configured') return ['A plataforma ainda não oferece isto.', 'Nada foi feito. ' + d];
      return ['Um parceiro não respondeu.', 'Nenhum dinheiro saiu. Tente de novo em instantes. ' + d];
    default: return ['A plataforma não concluiu o pedido.', `Tente de novo: o mesmo pedido não é feito duas vezes. ${d} (HTTP ${e.status})`];
  }
}

// ---------------------------------------------------------------- DOM helpers

function h(tag, props, ...kids) {
  const el = document.createElement(tag);
  for (const [k, v] of Object.entries(props || {})) {
    if (v === undefined || v === null || v === false) continue;
    if (k.startsWith('on')) el.addEventListener(k.slice(2), v);
    else if (k === 'class') el.className = v;
    else if (k === 'value') el.value = v;
    else el.setAttribute(k, v === true ? '' : v);
  }
  for (const c of kids.flat(Infinity)) {
    if (c === null || c === undefined || c === false) continue;
    el.append(c instanceof Node ? c : document.createTextNode(String(c)));
  }
  return el;
}
const card = (title, ...kids) => h('section', { class: 'card' }, title ? h('h2', {}, title) : null, ...kids);
const field = (label, input) => h('div', {}, h('label', { for: input.id }, label), input);
let uid = 0;
const input = (props) => h('input', { id: 'f' + ++uid, ...props });
const select = (options, { value, ...props } = {}) => h('select', { id: 'f' + ++uid, ...props }, options.map(([v, l]) => h('option', { value: v, selected: v === value }, l)));
const kv = (pairs) => h('dl', { class: 'kv' }, pairs.filter(([, v]) => v !== undefined && v !== null && v !== '').map(([k, v]) => [h('dt', {}, k), h('dd', {}, v)]));
const badge = (text, tone) => h('span', { class: 'badge ' + (tone || '') }, text);

const brlFmt = new Intl.NumberFormat('pt-BR', { style: 'currency', currency: 'BRL' });
const brl = (c) => brlFmt.format((c || 0) / 100);
const dayText = (iso) => iso.split('-').reverse().join('/'); // 2026-10-29 → 29/10/2026
const when = (iso) => new Date(iso).toLocaleString('pt-BR', { timeZone: 'America/Sao_Paulo' }); // a merchant's day is Brasília's
const signed = (c) => (c < 0 ? '−' : c > 0 ? '+' : '') + brl(Math.abs(c));

const badAmount = () => flash('error', 'Valor inválido.', 'Digite em reais com vírgula nos centavos, por exemplo 1.234,56.');
const badQuantity = () => flash('error', 'Quantia inválida.', 'Use vírgula para os decimais, por exemplo 0,5 ou 1.234,56.');
const badShares = () => flash('error', 'Quantidade inválida.', 'Use um número inteiro, de 1 a 1.000.000.');
const amountFmt = (s, code) => `${s} ${code}`;
const price = (s) => 'R$ ' + Number(s).toLocaleString('pt-BR', { minimumFractionDigits: 2, maximumFractionDigits: Number(s) >= 100 ? 2 : 4 });
function relDay(iso) {
  const d = new Date(iso + 'T12:00:00');
  const today = new Date();
  today.setHours(12, 0, 0, 0);
  const days = Math.round((d - today) / 86400000);
  if (days === 0) return 'hoje';
  if (days === 1) return 'amanhã';
  return d.toLocaleDateString('pt-BR', { day: '2-digit', month: '2-digit' });
}

function copyButton(text, label = 'Copiar') {
  return h('button', { type: 'button', onclick: async (ev) => {
    try {
      await navigator.clipboard.writeText(text);
      ev.target.textContent = 'Copiado ✓';
    } catch {
      ev.target.textContent = 'Selecione e copie';
    }
  } }, label);
}

function flash(kind, title, detail) {
  S.flash = { kind, title, detail };
  const slot = document.getElementById('flash');
  if (slot) slot.replaceChildren(banner());
}
function banner() {
  if (!S.flash) return '';
  const f = S.flash;
  S.flash = null;
  return h('div', { class: 'banner ' + f.kind, role: f.kind === 'error' ? 'alert' : 'status' }, h('strong', {}, f.title), ' ', f.detail || '');
}

/** Runs an action with its button disabled; shows the outcome as a calm banner. */
async function act(btn, fn, ok) {
  if (btn) btn.disabled = true;
  document.getElementById('flash')?.replaceChildren(); // what was said about the request before
  try {
    const r = await fn();
    if (ok) flash('success', ok, '');
    return r;
  } catch (e) {
    if (!(e instanceof ApiError)) throw e;
    const [t, d] = explain(e);
    flash('error', t, d);
    return undefined;
  } finally {
    if (btn) btn.disabled = false;
  }
}

/** Redraws the page, then says what happened: a message shown before would go with the old page. */
async function rerender(kind, title, detail) {
  await render();
  flash(kind, title, detail || '');
}

function countdown(expiresAt, el, onEnd, ended = 'Cotação expirada: peça outra') {
  const tick = () => {
    const s = Math.max(0, Math.round((new Date(expiresAt) - Date.now()) / 1000));
    el.textContent = s > 120 ? `Válida por ${Math.ceil(s / 60)} min` : s > 0 ? `Válida por ${s} s` : ended;
    if (s === 0) {
      clearInterval(t);
      onEnd && onEnd();
    }
  };
  const t = setInterval(tick, 1000);
  S.timers.push(t);
  tick();
}

function needMerchant() {
  return card('Escolha um lojista', h('p', { class: 'muted' }, 'Esta tela trabalha com um lojista de cada vez.'),
    h('a', { class: 'button primary', href: '#/merchants' }, 'Escolher ou cadastrar lojista'));
}

// ---------------------------------------------------------------- views

const views = {};
const nav = [
  ['Dinheiro', [['overview', 'Visão geral'], ['charge', 'Cobrar'], ['links', 'Links de pagamento'], ['payments', 'Pagamentos e estornos'], ['payouts', 'Sacar por Pix'], ['statements', 'Extratos verificados']]],
  ['Ativos', [['crypto', 'Cripto'], ['international', 'Contas internacionais'], ['investments', 'Investimentos B3']]],
  ['Operação', [['merchants', 'Lojistas'], ['devices', 'Terminais e aparelhos'], ['disputes', 'Contestações'], ['risk', 'Análise de risco'], ['compliance', 'Compliance'], ['signing', 'Chaves de assinatura'], ['webhooks', 'Webhooks'], ['transparency', 'Raiz pública']]],
];

views.overview = async () => {
  if (!S.merchant) return onboarding();
  const m = S.merchant;
  const [bal, day, entries, holdings] = await Promise.all([
    api('GET', `/v1/accounts/${m.account_id}/balance`),
    // The day's summary is a newer endpoint: an older platform simply shows no sales card.
    api('GET', `/v1/merchants/${m.id}/summary`).catch(() => null),
    api('GET', `/v1/accounts/${m.account_id}/entries?limit=8`),
    api('GET', `/v1/holdings?merchant_id=${m.id}`).catch(() => ({ data: [] })),
  ]);
  const pending = bal.pending_by_date || [];
  return [
    h('div', { class: 'grid' },
      card('Disponível agora', h('div', { class: 'hero money pos' }, brl(bal.available)),
        bal.owed ? h('p', {}, badge('Em aberto', 'warn'), ' ', owes(bal.owed)) : null,
        h('p', { class: 'muted' }, `Atualizado ${new Date(bal.as_of).toLocaleTimeString('pt-BR')}`),
        h('div', { class: 'actions' }, h('a', { class: 'button primary', href: '#/payouts' }, icon('payouts', 18), 'Sacar por Pix'))),
      card('A receber', h('div', { class: 'big money' }, brl(bal.pending)),
        pending.length ? h('ul', { class: 'small' }, pending.slice(0, 5).map((d) => h('li', {}, `${relDay(d.date)}: ${brl(d.amount)}`))) : h('p', { class: 'muted' }, 'Nada a receber.'),
        bal.held ? h('p', { class: 'small' }, badge('Retido para análise', 'warn'), ' ', brl(bal.held)) : null,
        bal.reserved ? h('div', { class: 'small' }, h('p', {}, `Reserva de garantia: ${brl(bal.reserved)}. `, h('span', { class: 'muted' }, 'Cobre contestações e volta para o saldo:')),
          h('ul', {}, (bal.reserved_by_date || []).slice(0, 3).map((d) => h('li', {}, `${relDay(d.date)}: ${brl(d.amount)}`)))) : null),
      card('Outros ativos', holdings.data.length
        ? h('ul', {}, holdings.data.map((x) => h('li', {}, amountFmt(x.amount, x.asset), x.value_brl != null ? h('span', { class: 'muted' }, ` ≈ ${brl(x.value_brl)}`) : '')))
        : h('p', { class: 'muted' }, 'Só reais por enquanto.'),
        h('div', { class: 'actions' }, h('a', { class: 'button', href: '#/crypto' }, 'Cripto'), h('a', { class: 'button', href: '#/international' }, 'Internacional'), h('a', { class: 'button', href: '#/investments' }, 'B3')))),
    day ? salesSection(m, day) : null,
    h('div', { class: 'grid' },
      day ? h('section', { class: 'card' }, h('div', { class: 'card-head' }, h('h2', {}, 'Últimas vendas'), h('a', { href: '#/payments' }, 'Ver todas')), recentSales(day.recent)) : null,
      h('section', { class: 'card' }, h('div', { class: 'card-head' }, h('h2', {}, 'Movimentações recentes'), h('a', { href: '#/statements' }, 'Extratos')), entriesTable(entries.data || []))),
  ];
};

const statusChip = (st) => badge(...statusOf(st));
const brasiliaToday = () => new Date().toLocaleDateString('sv-SE', { timeZone: 'America/Sao_Paulo' });
const PERIODS = [['1', 'Hoje'], ['7', '7 dias'], ['30', '30 dias']];

/**
 * Sales over the chosen period: the filter row above it scopes the figures, the chart and the
 * method mix together (docs/06 §6). Switching keeps the frame at reduced opacity while the next
 * period loads, so nothing jumps.
 */
function salesSection(m, day) {
  let period = PERIODS.some(([k]) => k === load('gp.period', '1')) ? load('gp.period', '1') : '1';
  const body = h('div', { class: 'sales-body' });
  const buttons = PERIODS.map(([k, label]) => h('button', { type: 'button', class: 'seg-button', 'aria-pressed': String(k === period), onclick: () => choose(k) }, label));
  const filter = h('div', { class: 'filter-row', role: 'group', 'aria-label': 'Período' }, buttons);
  const paint = (view, unit) => {
    const dir = view.changeSign > 0 ? 'up' : view.changeSign < 0 ? 'down' : 'flat';
    const delta = view.change
      ? h('span', { class: 'delta ' + dir }, dir === 'flat' ? null : icon(dir, 16), view.change, h('span', { class: 'muted' }, ' ' + view.versus))
      : h('span', { class: 'muted small' }, `Sem vendas ${/passado$/.test(view.compareName) ? 'no' : /passada$/.test(view.compareName) ? 'na' : 'nos'} ${view.compareName} para comparar`);
    // replaceChildren, unlike h(), would print a null as the word "null": absent parts are dropped.
    body.replaceChildren(...[
      h('div', { class: 'card-head' }, h('h2', { id: 'day-h' }, view.title), h('span', { class: 'muted small' }, view.range)),
      h('div', { class: 'kpis' },
        h('div', { class: 'kpi lead' }, h('div', { class: 'label' }, 'Vendido'), h('div', { class: 'value money' }, brl(view.gross)), delta),
        h('div', { class: 'kpi' }, h('div', { class: 'label' }, 'Você recebe'), h('div', { class: 'value money pos' }, brl(view.net)),
          h('span', { class: 'muted small' }, view.fees ? `${brl(view.fees)} de taxas` : 'Sem taxas')),
        h('div', { class: 'kpi' }, h('div', { class: 'label' }, 'Vendas'), h('div', { class: 'value' }, String(view.sales)),
          view.refunded ? h('span', { class: 'muted small' }, `${brl(view.refunded)} estornados`) : null),
        h('div', { class: 'kpi' }, h('div', { class: 'label' }, 'Ticket médio'), h('div', { class: 'value money' }, brl(view.averageTicket)))),
      view.sales || view.compare.some((v) => v > 0)
        ? h('div', { class: 'day-charts' },
          h('div', {}, h('div', { class: 'overline' }, unit === 'hora' ? 'Por hora' : 'Por dia'), salesChart(view, { brl, unit })),
          view.sales ? h('div', {}, h('div', { class: 'overline' }, 'Como pagaram'), methodMix(view, { brl, methodName, family: chartFamily })) : null)
        : h('p', { class: 'muted' }, view.empty),
      view.cash.sales ? h('p', { class: 'cash' }, icon('money', 20), h('span', {}, h('strong', { class: 'money' }, brl(view.cash.gross)), ` em dinheiro (${salesCount(view.cash.sales)}), `,
        h('span', { class: 'muted' }, 'pelo que os celulares anotaram. Fora dos totais acima.'))) : null,
      view.waitingCount ? h('a', { class: 'waiting', href: '#/payments' }, icon('clock', 20),
        h('span', {}, h('strong', {}, `${view.waitingCount} ${view.waitingCount === 1 ? 'cobrança aguardando' : 'cobranças aguardando'}`), ` · ${brl(view.waitingAmount)}`)) : null,
    ].filter(Boolean));
  };
  const choose = async (k) => {
    period = k;
    save('gp.period', k);
    buttons.forEach((b, i) => b.setAttribute('aria-pressed', String(PERIODS[i][0] === k)));
    if (k === '1') return paint(dayView(day, day.date === brasiliaToday()), 'hora');
    body.classList.add('refetching');
    const from = new Date(Date.now() - (Number(k) - 1) * 86400000).toLocaleDateString('sv-SE', { timeZone: 'America/Sao_Paulo' });
    try {
      const p = await api('GET', `/v1/merchants/${m.id}/summary/period?from=${from}&to=${brasiliaToday()}`);
      if (period === k) paint(periodView(p, brasiliaToday()), 'dia');
    } catch (e) {
      if (!(e instanceof ApiError)) throw e;
      const [t, d] = explain(e);
      body.replaceChildren(h('div', { class: 'banner error', role: 'alert' }, h('strong', {}, t), ' ', d));
    } finally {
      body.classList.remove('refetching');
    }
  };
  choose(period);
  return [filter, h('section', { class: 'card wide', 'aria-labelledby': 'day-h' }, body)];
}

function recentSales(rows) {
  if (!rows.length) return h('p', { class: 'muted' }, 'As vendas do dia aparecem aqui.');
  return h('ul', { class: 'sales' }, rows.map((p) => h('li', {},
    h('span', { class: 'dot', 'aria-hidden': 'true' }, h('span', { class: 'seg-' + chartFamily(p.method) })),
    h('div', { class: 'what' }, h('div', {}, p.card || methodName(p.method)),
      h('div', { class: 'muted small' }, [new Date(p.created_at).toLocaleTimeString('pt-BR', { hour: '2-digit', minute: '2-digit', timeZone: 'America/Sao_Paulo' }), p.card ? methodName(p.method) : null].filter(Boolean).join(' · '))),
    h('div', { class: 'end' }, h('span', { class: 'money' }, brl(p.amount)), statusChip(p.status)))));
}

// The ledger's journal types in the words a merchant uses; anything new falls back to its code.
const ENTRY = {
  card_capture: 'Venda no cartão', card_capture_reversal: 'Venda no cartão desfeita', pix_received: 'Pix recebido', refund: 'Estorno', refund_returned: 'Estorno devolvido', pix_refund_send: 'Estorno por Pix',
  pix_refund_confirm: 'Estorno por Pix confirmado', pix_refund_returned: 'Estorno por Pix devolvido', pix_med_return: 'Devolução Pix (MED)', chargeback: 'Contestação',
  chargeback_won: 'Contestação ganha', payout_send: 'Saque por Pix', payout_confirm: 'Saque confirmado', payout_returned: 'Saque devolvido', scheme_settlement: 'Liquidação da bandeira',
  crypto_settle: 'Pagamento em cripto', crypto_deposit: 'Depósito em cripto', crypto_sale: 'Venda de cripto', crypto_withdrawal: 'Envio de cripto',
  crypto_withdrawal_reversed: 'Envio de cripto devolvido', conversion: 'Conversão', conversion_reversed: 'Devolução de conversão', fx_credit: 'Recebido do exterior', international_payout: 'Pagamento no exterior',
  international_payout_reversed: 'Pagamento no exterior devolvido', investment_buy: 'Compra na B3', investment_reversed: 'Devolução de compra na B3', investment_settlement: 'Liquidação na B3',
  instant_release: 'Venda liberada na hora', scheduled_release: 'Venda liberada na data', transfer: 'Transferência', reserve_release: 'Reserva de garantia devolvida',
  shortfall_recovery: 'Valor em aberto quitado', suspense_allocation: 'Acerto de conciliação',
};

// What a daily statement calls money of a sale that went back, or came back (docs/03 §6.2).
const ADJUSTMENT = {
  refund: 'Estorno', reversal: 'Venda cancelada', med_return: 'Devolução Pix (MED)', chargeback: 'Contestação', chargeback_reversed: 'Contestação ganha',
};

function entriesTable(rows) {
  if (!rows.length) return h('p', { class: 'muted' }, 'Ainda não há movimentações.');
  return h('div', { class: 'table-wrap' }, h('table', {},
    h('thead', {}, h('tr', {}, h('th', {}, 'Quando'), h('th', {}, 'O quê'), h('th', { class: 'num' }, 'Valor'))),
    h('tbody', {}, rows.map((e) => h('tr', {},
      h('td', {}, when(e.posted_at)),
      h('td', {}, ENTRY[e.type] || String(e.type).replaceAll('_', ' ')),
      h('td', { class: 'num ' + (e.direction === 'credit' ? 'pos' : '') }, (e.direction === 'credit' ? '+' : '−') + brl(e.amount)))))));
}

function progress(done, total) {
  const bar = h('span');
  bar.style.width = `${Math.round((100 * done) / total)}%`;
  return h('div', { class: 'progress', role: 'progressbar', 'aria-valuenow': done, 'aria-valuemin': 0, 'aria-valuemax': total }, bar);
}

function onboarding() {
  // A short list of what is left keeps the setup moving (the open tasks pull for completion).
  const steps = [
    ['Cadastre o primeiro lojista', S.merchants.length > 0, '#/merchants'],
    ['Crie um terminal ou pareie um celular', !!load('gp.did.terminal', false), '#/devices'],
    ['Faça a primeira cobrança', !!load('gp.did.charge', false), '#/charge'],
    ['Receba os eventos por webhook', !!load('gp.did.webhook', false), '#/webhooks'],
  ];
  const done = steps.filter((s) => s[1]).length;
  return card('Comece por aqui',
    progress(done, steps.length),
    h('p', { class: 'muted' }, `${done} de ${steps.length} passos`),
    h('ol', { class: 'steps' }, steps.map(([t, ok, href]) => h('li', { class: ok ? 'done' : '' }, ok ? t : h('a', { href }, t)))));
}

views.merchants = async () => {
  const open = input({ placeholder: 'mer_…' });
  // The tenant's merchants from the platform; the ones this browser used, when the key cannot list them.
  const listed = await api('GET', '/v1/merchants?limit=100').then((l) => l.data).catch(() => null);
  const known = listed ?? S.merchants;
  const status = { active: ['ativo', 'ok'], kyb_in_review: ['em análise', 'warn'], action_required: ['pendência', 'warn'], restricted: ['restrito', 'bad'], closed: ['encerrado', ''] };
  const list = card('Seus lojistas', known.length
    ? h('ul', { class: 'merchant-list' }, known.map((m) => h('li', {}, h('button', { type: 'button', onclick: () => choose(m) }, m.trade_name || m.id),
      h('span', { class: 'muted small mono' }, ' ', m.id, ' '), m.status && status[m.status] ? badge(...status[m.status]) : null, m.payouts_frozen ? [' ', badge('saques parados', 'bad'), h('span', { class: 'muted small' }, ' ', frozenWhy(m.payouts_frozen))] : null,
      S.merchant?.id === m.id ? badge('em uso', 'info') : null)))
    : h('p', { class: 'muted' }, 'Nenhum ainda. Cadastre um abaixo ou abra pelo ID.'),
    h('div', { class: 'row' }, field('Abrir pelo ID', open), h('div', {}, h('button', { type: 'button', onclick: async (ev) => {
      const m = await act(ev.target, () => api('GET', `/v1/merchants/${open.value.trim()}`));
      if (m) choose(m);
    } }, 'Abrir'))));
  const f = {
    doc: input({ placeholder: '12.345.678/0001-95', autocapitalize: 'characters', autocomplete: 'off' }), legal: input({}), trade: input({}),
    mcc: input({ value: '5812', inputmode: 'numeric' }), city: input({ value: 'São Paulo' }),
    tier: select([['A', 'A (menor risco)'], ['B', 'B'], ['C', 'C']]), instant: select([['true', 'Sim'], ['false', 'Não']]),
  };
  const create = card('Cadastrar lojista',
    h('div', { class: 'row' }, field('CNPJ', f.doc), field('Razão social', f.legal), field('Nome fantasia', f.trade)),
    h('div', { class: 'row' }, field('MCC', f.mcc), field('Cidade', f.city), field('Faixa de risco', f.tier), field('Receber na hora', f.instant)),
    h('div', { class: 'actions' }, h('button', { class: 'primary', type: 'button', onclick: async (ev) => {
      const m = await act(ev.target, () => api('POST', '/v1/merchants', {
        legal: { document: { type: 'cnpj', number: taxId(f.doc.value) }, legal_name: f.legal.value, trade_name: f.trade.value, mcc: f.mcc.value, city: f.city.value },
        plan: { credit_bps: 319, debit_bps: 137, installment_bps: 499, pix_bps: 0, tier: f.tier.value, instant: f.instant.value === 'true' },
      }), 'Lojista cadastrado.');
      if (m) choose(m);
    } }, 'Cadastrar')));
  return [list, create];
};

function choose(m) {
  const slim = { id: m.id, account_id: m.account_id, trade_name: m.trade_name || m.legal?.trade_name || m.id };
  S.merchant = slim;
  S.merchants = [slim, ...S.merchants.filter((x) => x.id !== slim.id)].slice(0, 20);
  save('gp.merchant', slim);
  save('gp.merchants', S.merchants);
  location.hash = '#/overview';
  render();
}

/** The shop's phones: which sell for it, and which no longer do. A lost one stops here. */
function phonesCard(phones) {
  const why = select([['perdido ou roubado', 'Perdido ou roubado'], ['quem usava saiu da loja', 'Quem usava saiu da loja'], ['trocado por outro', 'Trocado por outro']]);
  const name = (d) => d.label || d.model || d.platform;
  const stop = (d) => async (ev) => {
    if (!confirm(`Parar ${name(d)}? Na mesma hora ele deixa de vender, de estornar e de sacar.`)) return;
    if (await act(ev.target, () => api('POST', `/v1/merchants/${S.merchant.id}/devices/${d.id}/revoke`, { reason: why.value }))) {
      await render();
      flash('success', `${name(d)} parou.`, 'Ele não vende, não estorna e não saca mais. Se aparecer, o dono o adiciona de novo pelo app.');
    }
  };
  return card('Celulares da loja', h('p', { class: 'muted' }, 'Um celular perdido ou roubado para aqui, na hora. O dono e os outros celulares da loja também podem pará-lo pelo app.'),
    phones.some((d) => d.status === 'active') ? h('div', { class: 'row' }, field('Motivo para parar um celular', why)) : null,
    h('table', {},
      h('thead', {}, h('tr', {}, ['Celular', 'Estado', ''].map((t) => h('th', {}, t)))),
      h('tbody', {}, phones.map((d) => {
        const [word, tone, by] = phoneState(d);
        const line = (...text) => h('div', { class: 'muted small' }, ...text);
        return h('tr', {}, h('td', {}, name(d), d.terminal_id ? line('Terminal ', h('span', { class: 'mono' }, d.terminal_id)) : null, line(d.last_seen_at ? `Último acesso ${when(d.last_seen_at)}` : 'Nunca entrou')),
          h('td', {}, badge(word, tone), by ? line(`${by}${d.revoked_at ? `, em ${when(d.revoked_at)}` : ''}`) : null),
          h('td', {}, d.status === 'active' ? h('button', { class: 'danger', type: 'button', onclick: stop(d) }, 'Parar') : null));
      }))));
}

views.devices = async () => {
  if (!S.merchant) return needMerchant();
  const phones = (await api('GET', `/v1/merchants/${S.merchant.id}/devices`)).data;
  const out = h('div', { class: 'stack' });
  const type = select([['mpoc_cots', 'Celular (MPoC / Tap to Pay)'], ['pos', 'Maquininha (POS)']]);
  const revokeId = input({ placeholder: 'T…' });
  const reason = input({ placeholder: 'aparelho perdido' });
  return [
    phones.length ? phonesCard(phones) : null,
    card('Parear um celular', h('p', { class: 'muted' }, 'Gere um código de uso único (15 minutos) e digite-o no app goonersPAY do novo aparelho.'),
      h('div', { class: 'actions' }, h('button', { class: 'primary', type: 'button', onclick: async (ev) => {
        const c = await act(ev.target, () => api('POST', `/v1/merchants/${S.merchant.id}/enrollment-codes`));
        if (c) {
          save('gp.did.terminal', true);
          out.replaceChildren(h('p', { class: 'hero mono' }, c.code), qr(c.code), h('p', { class: 'muted' }, `Vale até ${new Date(c.expires_at).toLocaleTimeString('pt-BR')}`));
        }
      } }, 'Gerar código')), out),
    card('Registrar terminal', field('Tipo', type), h('div', { class: 'actions' }, h('button', { type: 'button', onclick: async (ev) => {
      const t = await act(ev.target, () => api('POST', '/v1/terminals', { merchant_id: S.merchant.id, type: type.value }), 'Terminal registrado.');
      if (t) {
        save('gp.did.terminal', true);
        flash('success', 'Terminal registrado:', t.terminal_id);
      }
    } }, 'Registrar'))),
    card('Revogar terminal', h('p', { class: 'muted' }, 'Revogar é definitivo: o terminal não autoriza mais nenhuma venda. Se for o de um celular, o celular para junto.'),
      h('div', { class: 'row' }, field('Terminal', revokeId), field('Motivo', reason)),
      h('div', { class: 'actions' }, h('button', { class: 'danger', type: 'button', onclick: (ev) => act(ev.target, () => api('POST', `/v1/terminals/${revokeId.value.trim()}/revoke`, { reason: reason.value }), 'Terminal revogado.') }, 'Revogar'))),
  ];
};

/** A code to print and put where customers see it: what the page says above and below it. */
function poster(code, how, ...lines) {
  return h('div', { class: 'poster' }, h('div', { class: 'poster-shop' }, S.merchant.trade_name), lines.map((l) => h('div', { class: 'poster-how' }, l)), qr(code), h('div', { class: 'poster-how' }, how));
}
function printPoster() {
  const page = document.documentElement;
  page.classList.add('poster-only');
  addEventListener('afterprint', () => page.classList.remove('poster-only'), { once: true });
  globalThis.print();
}

/** The code for a shop's counter: any customer pays it, and types the amount. */
function counterCode(c) {
  return card('Código Pix do balcão',
    h('p', { class: 'muted' }, 'Imprima e deixe no caixa. O cliente digita o valor no app do banco, e cada Pix vira uma venda, aqui e nos celulares. Confira o valor antes de entregar: quem paga escolhe quanto.'),
    poster(c.br_code, 'Leia o código no app do seu banco e digite o valor.', 'Pague com Pix'),
    h('div', { class: 'actions' }, h('button', { type: 'button', onclick: printPoster }, 'Imprimir'), copyButton(c.br_code, 'Copiar Pix copia e cola')));
}

views.charge = async () => {
  if (!S.merchant) return needMerchant();
  const counter = await api('GET', `/v1/merchants/${S.merchant.id}/pix-code`).catch(() => null); // no Pix here, or a shop that cannot sell
  const amount = input({ inputmode: 'decimal', placeholder: '129,90', autofocus: true });
  const method = select([['pix', 'Pix'], ['USDT/tron', 'USDT (Tron)'], ['USDT/ethereum', 'USDT (Ethereum)'], ['USDC/polygon', 'USDC (Polygon)'], ['BTC/bitcoin', 'Bitcoin'], ['ETH/ethereum', 'Ether']]);
  // Cripto: who pays, when the customer agrees to say (the travel rule's originator; docs/09 §6.6).
  const payerName = input({ placeholder: 'opcional', autocomplete: 'off' });
  const payerDoc = input({ placeholder: 'opcional', autocapitalize: 'characters', autocomplete: 'off' });
  const payerRow = h('div', { class: 'row', hidden: true }, field('Nome do cliente', payerName), field('CPF ou CNPJ do cliente', payerDoc));
  method.addEventListener('change', () => { payerRow.hidden = method.value === 'pix'; });
  const out = h('div', { class: 'stack' });
  const cents = () => parseReais(amount.value);
  return [card('Nova cobrança',
    h('div', { class: 'row' }, field('Valor (R$)', amount), field('Forma', method)), payerRow,
    h('div', { class: 'actions' }, h('button', { class: 'primary', type: 'button', onclick: async (ev) => {
      const n = cents();
      if (!(n > 0)) return badAmount();
      const isPix = method.value === 'pix';
      const [asset, network] = method.value.split('/');
      const pi = await act(ev.target, async () => {
        const created = await api('POST', '/v1/payment-intents', { merchant_id: S.merchant.id, amount: n, channel: isPix ? 'pix' : 'crypto' });
        const confirm = isPix ? { payment_method_type: 'pix' } : { payment_method_type: 'crypto', asset, network };
        const doc = taxId(payerDoc.value);
        if (!isPix && payerName.value.trim() && doc) confirm.payer = { type: doc.length === 14 ? 'legal' : 'natural', name: payerName.value.trim(), document: doc, country: 'BR' };
        return api('POST', `/v1/payment-intents/${created.id}/confirm`, confirm);
      });
      if (pi) {
        save('gp.did.charge', true);
        showCharge(out, pi);
      }
    } }, 'Cobrar')), out), counter && counterCode(counter)];
};

/** One payment link: the code and the address to give to customers, and how to end it. */
function linkCard(l) {
  const [word, tone] = linkState(l);
  const open = l.status === 'open';
  const close = async (ev) => {
    if (!confirm(l.single_use ? 'Encerrar este link? O cliente não consegue mais pagar por ele.' : 'Encerrar este link? Ninguém mais começa a pagar por ele. Um link encerrado não volta.')) return;
    if (await act(ev.target, () => api('POST', `/v1/payment-links/${l.id}/close`))) await rerender('success', 'Link encerrado.', 'O endereço continua no ar e diz ao cliente que não recebe mais.');
  };
  return card(l.title, h('p', {}, badge(word, tone), ' ', linkPaid(l), l.expires_at && open ? h('span', { class: 'muted' }, ` Vale até ${when(l.expires_at)}.`) : null),
    open ? [poster(l.url, 'Aponte a câmera do celular e pague com Pix.', l.title, brl(l.amount)),
      h('p', { class: 'small mono' }, l.url),
      l.single_use ? h('p', { class: 'muted' }, 'Mande só a quem vai pagar: o link vale uma vez, e o endereço não dá para adivinhar.') : null] : null,
    h('div', { class: 'actions' }, open ? [copyButton(linkMessage(S.merchant.trade_name, l), 'Copiar mensagem'), copyButton(l.url, 'Copiar endereço'), h('button', { type: 'button', onclick: printPoster }, 'Imprimir')] : null,
      l.payments.last_payment_intent_id ? h('a', { class: 'button', href: '#/payments' }, 'Ver pagamentos') : null,
      open ? h('button', { class: 'danger', type: 'button', onclick: close }, 'Encerrar') : null));
}

/** The name the addresses of a shop's links begin with (docs/02 §8.11). */
function publicNameCard(p) {
  const name = input({ value: p.name, placeholder: 'minha-loja', autocapitalize: 'none', autocomplete: 'off', spellcheck: 'false' });
  return card('Nome público', h('p', { class: 'muted' }, p.name ? ['Os endereços começam com ', h('span', { class: 'mono' }, p.links_url + '/'), '. Quem já tem um endereço continua pagando por ele se o nome mudar.']
    : 'O primeiro link dá à loja um nome tirado do nome dela. Se preferir, escolha antes.'),
  h('div', { class: 'row' }, field('Nome', name)),
  h('div', { class: 'actions' }, h('button', { type: 'button', onclick: async (ev) => {
    if (name.value.trim() === (p.name ?? '')) return;
    if (await act(ev.target, () => api('PUT', `/v1/merchants/${S.merchant.id}/public-profile`, { name: name.value.trim() }))) await rerender('success', 'Nome mudado.', 'Os links novos já saem com ele. Uma loja pode ter até cinco nomes, e nenhum passa para outra.');
  } }, p.name ? 'Mudar nome' : 'Escolher nome')),
  p.published ? h('p', { class: 'small muted' }, p.published.current ? 'O perfil público da loja está no ar no Nostr, assinado pelo dono.' : 'O perfil público da loja no Nostr ainda diz o que valia antes. O dono assina o novo pelo app.') : null);
}

views.links = async () => {
  if (!S.merchant) return needMerchant();
  const path = `/v1/payment-links?merchant_id=${S.merchant.id}&limit=20`;
  // The name needs a key that may change the merchant; the links do not.
  const [first, name] = await Promise.all([api('GET', path), api('GET', `/v1/merchants/${S.merchant.id}/public-profile`).catch(() => null)]);
  const title = input({ maxlength: 80, placeholder: 'Assinatura de dezembro', autocomplete: 'off' });
  const amount = input({ inputmode: 'decimal', placeholder: '45,00' });
  const once = select([['', 'Qualquer cliente, quantas vezes quiser'], ['1', 'Um cliente só, uma vez']]);
  const until = input({ type: 'date', min: brasiliaToday() });
  const shown = h('div', { class: 'stack' });
  const rows = h('tbody');
  const more = h('button', { type: 'button', onclick: (ev) => act(ev.target, async () => add(await api('GET', `${path}&starting_after=${encodeURIComponent(more.value)}`))) }, 'Carregar mais');
  const show = (l) => {
    shown.replaceChildren(linkCard(l));
    shown.scrollIntoView({ block: 'start', behavior: 'smooth' });
  };
  const add = (page) => {
    rows.append(...page.data.map((l) => {
      const [word, tone] = linkState(l);
      return h('tr', {}, h('td', {}, l.title, h('div', { class: 'muted small' }, `${brl(l.amount)} · ${moment(l.created_at)}`)), h('td', {}, badge(word, tone), h('div', { class: 'muted small' }, linkPaid(l))),
        h('td', {}, h('button', { type: 'button', onclick: () => show(l) }, 'Abrir')));
    }));
    more.value = page.next_cursor ?? '';
    more.hidden = !page.has_more;
  };
  add(first);
  if (S.link) shown.replaceChildren(linkCard(S.link)); // the one just made
  S.link = null;
  return [card('Novo link', h('p', { class: 'muted' }, 'O cliente abre o endereço em qualquer celular, vê a loja e o valor, e paga com Pix. O preço não muda depois: para outro preço, faça outro link.'),
    h('div', { class: 'row' }, field('O que está sendo pago', title), field('Valor (R$)', amount)),
    h('div', { class: 'row' }, field('Quem paga', once), field('Vale até o fim do dia (opcional)', until)),
    h('div', { class: 'actions' }, h('button', { class: 'primary', type: 'button', onclick: async (ev) => {
      const n = parseReais(amount.value);
      if (!n) return badAmount();
      const l = await act(ev.target, () => api('POST', '/v1/payment-links', { merchant_id: S.merchant.id, title: title.value, amount: n, ...(once.value ? { single_use: true } : {}), ...(until.value ? { expires_at: `${until.value}T23:59:59-03:00` } : {}) }));
      if (!l) return;
      S.link = l;
      await rerender('success', 'Link pronto.', 'Copie a mensagem e mande ao cliente, ou imprima o código.');
    } }, 'Criar link'))),
  shown,
  card('Links da loja', first.data.length ? h('div', { class: 'table-wrap' }, h('table', {}, h('thead', {}, h('tr', {}, h('th', {}, 'Link'), h('th', {}, 'Situação'), h('th', {}))), rows)) : h('p', { class: 'muted' }, 'Nenhum link ainda.'),
    h('div', { class: 'actions' }, more)),
  name && publicNameCard(name)];
};

// Why a payment was canceled: the reason of whoever did it, or the platform's own.
const CANCELED = {
  requested_by_customer: 'Pedido do cliente', duplicate: 'Cobrança repetida', fraudulent: 'Suspeita de fraude', abandoned: 'Cobrança abandonada',
  expired: 'Expirou sem pagamento', compliance: 'Verificação de segurança',
};
// Pix that arrived after the payment had ended go back to whoever sent them.
const LATE = { pending: 'em devolução ao cliente', returned: 'devolvido ao cliente', failed: 'o banco não conseguiu devolver; a operação da goonersPAY está cuidando' };
const lateText = (p) => `${brl(p.amount)} (${p.cause === 'paid_twice' ? 'pago de novo' : 'pago depois do cancelamento'}): ${LATE[p.status]}`;

// Where a crypto payment stands once the transfer was seen (docs/02 §11.1).
const CRYPTO_STEP = {
  confirming: ['Aguardando a rede', 'O pagamento apareceu e a rede ainda não o confirmou; em Bitcoin isso pode passar de uma hora. Entregue o produto só depois da confirmação. O fim do prazo não cancela mais a cobrança: acompanhe em Pagamentos.'],
  selling: ['Pago, em conversão', 'As moedas chegaram e estão sendo vendidas por reais. O valor entra assim que a venda terminar; acompanhe em Pagamentos.'],
  held: ['Em verificação', 'O pagamento chegou e passa por uma verificação de segurança. O valor entra assim que ela terminar; acompanhe em Pagamentos.'],
};
const CRYPTO_STATE = {
  confirming: 'a rede ainda não confirmou', selling: 'em conversão para reais', held: 'em verificação de segurança', blocked: 'recusado pela verificação de segurança',
  late: 'chegou depois do prazo; a operação da goonersPAY está cuidando',
};

function showCharge(out, pi) {
  const a = pi.next_action || {};
  const status = h('p', { 'aria-live': 'polite' }, badge('Aguardando o pagamento', 'warn'));
  const body = [h('p', { class: 'hero money' }, brl(pi.amount)), status];
  if (a.type === 'pix_qr') {
    const timer = h('span', { class: 'muted' });
    countdown(a.expires_at, timer, null, 'O prazo acabou: conferindo com o banco se alguém pagou…');
    body.push(qr(a.br_code), h('p', {}, timer), h('p', { class: 'small mono' }, a.br_code), copyButton(a.br_code, 'Copiar Pix copia e cola'));
  }
  if (a.type === 'crypto_transfer') {
    const timer = h('span', { class: 'muted' });
    countdown(a.expires_at, timer, null, 'O prazo acabou: conferindo se o pagamento chegou…');
    body.push(qr(a.uri || a.address), kv([['Envie exatamente', `${a.amount} ${a.asset}`], ['Rede', a.network], ['Endereço', a.address], ['Memo', a.memo], ['Cotação', `${price(a.price)} por ${a.asset}`]]),
      h('p', {}, timer), copyButton(a.address, 'Copiar endereço'));
    if (S.env !== 'production') {
      body.push(h('div', { class: 'actions' }, h('button', { type: 'button', onclick: (ev) => act(ev.target, () => api('POST', `/v1/sandbox/crypto/payments/${pi.id}`)) }, 'Simular pagamento (sandbox)'),
        h('button', { type: 'button', onclick: (ev) => act(ev.target, () => api('POST', `/v1/sandbox/crypto/payments/${pi.id}`, { from: a.network === 'ethereum' || a.network === 'polygon' ? '0x0000000000000000000000000000000000000bad' : 'TSanctionedTestAddressForSandbox12' })) },
          'Simular remetente sancionado')));
    }
  }
  out.replaceChildren(card(null, ...body));
  // Once the customer paid, or it is over, there is nothing left to pay: only the amount and what is known stay.
  let open = true;
  const say = (...words) => {
    status.replaceChildren(...words);
    if (open) out.replaceChildren(card(null, body[0], status));
    open = false;
  };
  const end = (...words) => {
    clearInterval(poll);
    say(...words);
  };
  const poll = setInterval(async () => {
    try {
      const now = await api('GET', `/v1/payment-intents/${pi.id}`);
      if (now.status === 'captured') {
        end(badge('Pago ✓', 'ok'), ' ', now.receipt ? 'Recibo emitido.' : '');
      } else if (now.status === 'canceled' || now.status === 'failed') {
        end(badge('Não concluído', 'bad'), now.cancellation_reason === 'expired' ? ' A cobrança expirou sem pagamento.' : ' A cobrança foi cancelada; nenhum valor entrou.');
      } else if (now.status === 'processing' && pi.channel === 'crypto') {
        const [label, text] = CRYPTO_STEP[now.latest_attempt?.status] || CRYPTO_STEP.confirming;
        say(badge(label, 'warn'), ' ', text);
      }
    } catch {
      /* keep polling */
    }
  }, 2000);
  S.timers.push(poll);
}

views.payments = async () => {
  const id = input({ placeholder: 'pi_…' });
  const f = {
    status: select([['', 'Todas as situações'], ['captured', 'Pagas'], ['requires_action', 'Aguardando'], ['partially_refunded', 'Estorno parcial'], ['refunded', 'Estornadas'], ['failed', 'Recusadas'], ['canceled', 'Canceladas']]),
    method: select([['', 'Todas as formas'], ['credit', 'Crédito'], ['debit', 'Débito'], ['pix', 'Pix'], ['crypto', 'Cripto']]),
    from: input({ type: 'date' }), to: input({ type: 'date' }),
  };
  const out = h('div', { class: 'stack' });
  const rows = h('tbody');
  const note = h('p', { class: 'muted small' });
  let cursor = null;
  const more = h('button', { type: 'button', hidden: true, onclick: (ev) => act(ev.target, () => page(true)) }, 'Carregar mais');
  const query = (after) => {
    const q = new URLSearchParams({ limit: '20' });
    if (S.merchant) q.set('merchant_id', S.merchant.id);
    for (const k of ['status', 'method', 'from', 'to']) if (f[k].value) q.set(k, f[k].value);
    if (after) q.set('starting_after', after);
    return '/v1/payment-intents?' + q;
  };
  const how = (pi) => {
    const c = pi.latest_attempt?.card;
    if (c) return `${c.brand} •••• ${c.last4}`;
    return { pix: 'Pix', crypto: 'Cripto', card_present: 'Cartão' }[pi.channel] || pi.channel;
  };
  const page = async (append) => {
    const l = await api('GET', query(append ? cursor : null));
    if (!append) rows.replaceChildren();
    rows.append(...l.data.map((pi) => h('tr', {},
      h('td', {}, new Date(pi.created_at).toLocaleString('pt-BR', { timeZone: 'America/Sao_Paulo', day: '2-digit', month: '2-digit', hour: '2-digit', minute: '2-digit' })),
      h('td', {}, how(pi)), h('td', {}, statusChip(pi.status)), h('td', { class: 'num money' }, brl(pi.amount)),
      h('td', { class: 'num' }, h('button', { type: 'button', class: 'small', onclick: () => show(pi) }, 'Abrir')))));
    cursor = l.next_cursor;
    more.hidden = !l.has_more;
    note.textContent = rows.children.length ? '' : 'Nenhum pagamento com esses filtros.';
    return true;
  };
  const show = (pi) => {
    const refund = input({ inputmode: 'decimal', placeholder: 'valor (vazio: total)' });
    const refundable = pi.amount_captured > pi.amount_refunded && pi.status !== 'canceled';
    const cancelable = ['requires_payment_method', 'requires_action', 'captured'].includes(pi.status);
    out.replaceChildren(card(`Pagamento ${pi.id}`,
      kv([['Situação', statusOf(pi.status)[0]], ['Valor', brl(pi.amount)], ['Capturado', brl(pi.amount_captured)], ['Estornado', brl(pi.amount_refunded)], ['Forma', how(pi)],
        ['Pagamento em cripto', pi.channel === 'crypto' ? CRYPTO_STATE[pi.latest_attempt?.status] : null], ['Motivo do cancelamento', CANCELED[pi.cancellation_reason]], ['Código Pix', pi.latest_attempt?.static_code ? `do balcão ou feito sem conexão: ${pi.latest_attempt.txid}` : null], ['Pix fora de hora', pi.late_payments?.map(lateText).join('; ')],
        ['Lojista', pi.merchant_id], ['Criado', when(pi.created_at)], ['Recibo (Nostr)', pi.receipt?.nostr_event_id]]),
      h('details', {}, h('summary', {}, 'Detalhes técnicos'), h('pre', { class: 'mono small' }, JSON.stringify(pi, null, 2))),
      refundable && h('div', { class: 'row' }, field('Estornar (R$)', refund)),
      (refundable || cancelable) && h('div', { class: 'actions' },
        refundable && h('button', { type: 'button', onclick: async (ev) => {
          const v = refund.value.trim() ? parseReais(refund.value) : undefined;
          if (v === null || v === 0) return badAmount();
          if (await act(ev.target, () => api('POST', '/v1/refunds', { payment_intent_id: pi.id, amount: v }), 'Estorno enviado.')) show(await api('GET', `/v1/payment-intents/${pi.id}`));
        } }, 'Estornar'),
        cancelable && h('button', { class: 'danger', type: 'button', onclick: async (ev) => {
          const r = await act(ev.target, () => api('POST', `/v1/payment-intents/${pi.id}/cancel`), 'Pagamento cancelado.');
          if (r) show(r);
        } }, 'Cancelar pagamento'))));
    out.scrollIntoView?.({ behavior: 'smooth', block: 'start' });
  };
  await page(false);
  return [
    card(S.merchant ? `Pagamentos de ${S.merchant.trade_name}` : 'Pagamentos',
      h('div', { class: 'row' }, field('Situação', f.status), field('Forma', f.method), field('De', f.from), field('Até', f.to),
        h('div', {}, h('button', { class: 'primary', type: 'button', onclick: (ev) => act(ev.target, () => page(false)) }, 'Filtrar'))),
      h('div', { class: 'table-wrap' }, h('table', {}, h('thead', {}, h('tr', {}, h('th', {}, 'Quando'), h('th', {}, 'Forma'), h('th', {}, 'Situação'),
        h('th', { class: 'num' }, 'Valor'), h('th', {}))), rows)), note, h('div', { class: 'actions' }, more)),
    out,
    card('Buscar pelo ID', h('div', { class: 'row' }, field('ID', id), h('div', {}, h('button', { type: 'button', onclick: async (ev) => {
      const pi = await act(ev.target, () => api('GET', `/v1/payment-intents/${id.value.trim()}`));
      if (pi) show(pi);
    } }, 'Buscar')))),
  ];
};

/** Where a payout goes: the two fields, and the Pix key they hold as the API takes it. */
function pixKey(now) {
  const type = select([['cnpj', 'CNPJ'], ['cpf', 'CPF'], ['email', 'E-mail'], ['phone', 'Telefone'], ['evp', 'Aleatória']], { value: now?.key_type ?? 'cnpj' });
  const key = input({ value: now?.key });
  return { fields: [field('Tipo de chave', type), field('Chave Pix', key)],
    value: () => ({ type: 'pix', key_type: type.value, key: typedKey(type.value, key.value) }) };
}

/** The merchant's standing payout (docs/02 §7.3): what it does and what became of its last date, or the form for one. */
function standingCard(p) {
  const active = p?.status === 'active';
  const now = active ? p : { frequency: 'daily', time: '18:00' };
  const reais = (c) => (c ? (c / 100).toFixed(2).replace('.', ',') : undefined);
  const frequency = select([['daily', 'Todo dia'], ['weekly', 'Toda semana'], ['monthly', 'Todo mês']], { value: now.frequency });
  const weekday = select(['segunda-feira', 'terça-feira', 'quarta-feira', 'quinta-feira', 'sexta-feira', 'sábado', 'domingo'].map((d, i) => [i + 1, d]), { value: now.weekday ?? 5 });
  const day = input({ type: 'number', min: 1, max: 31, required: true, value: now.day ?? 1 });
  const time = input({ type: 'time', required: true, value: now.time });
  const keep = input({ inputmode: 'decimal', placeholder: '0,00', value: reais(now.keep) });
  const minimum = input({ inputmode: 'decimal', placeholder: '1,00', value: reais(now.minimum) });
  const to = pixKey(now.destination);
  const on = { weekly: field('Dia da semana', weekday), monthly: field('Dia do mês', day) };
  const pick = () => Object.entries(on).forEach(([k, el]) => { el.hidden = frequency.value !== k; });
  frequency.addEventListener('change', pick);
  pick();
  const out = h('div', { 'aria-live': 'polite' });
  const check = () => {
    const amount = (x, none) => (x.value.trim() ? parseReais(x.value) : none);
    const body = { account_id: S.merchant.account_id, frequency: frequency.value, ...(frequency.value === 'weekly' ? { weekday: Number(weekday.value) } : {}),
      ...(frequency.value === 'monthly' ? { day: Number(day.value) } : {}), time: time.value, keep: amount(keep, 0), minimum: amount(minimum, 100), destination: to.value() };
    if (body.keep === null || !body.minimum) return badAmount();
    if (!day.checkValidity() || !time.value || !body.destination.key) return flash('error', 'Falta algo.', 'Diga o dia, a hora e a chave Pix.');
    out.replaceChildren(h('h3', {}, 'Confira antes de confirmar'), h('p', {}, sentence(standingWords(body))),
      h('p', { class: 'muted' }, `Vale até alguém parar ou trocar.${active ? ' Ele toma o lugar do atual.' : ''}`),
      h('div', { class: 'actions' }, h('button', { class: 'primary', type: 'button', onclick: async (ev) => {
        const made = await act(ev.target, () => api('POST', '/v1/payout-schedules', body));
        if (made) await rerender('success', 'Saque programado.', `O próximo é em ${when(made.next_payout_at)}.`);
      } }, 'Confirmar'), h('button', { type: 'button', onclick: () => out.replaceChildren() }, 'Voltar')));
  };
  const change = (open) => { form.hidden = !open; acts.hidden = open; };
  const form = h('div', { class: 'stack', hidden: active }, h('div', { class: 'row' }, field('Quando', frequency), on.weekly, on.monthly, field('Hora de Brasília', time)),
    h('div', { class: 'row' }, field('Deixar no saldo (R$)', keep), field('Só a partir de (R$)', minimum), to.fields),
    h('div', { class: 'actions' }, h('button', { type: 'button', onclick: check }, 'Conferir'), active && h('button', { type: 'button', onclick: () => change(false) }, 'Fechar')), out);
  const acts = h('div', { class: 'actions' }, h('button', { type: 'button', onclick: () => change(true) }, 'Mudar'), h('button', { type: 'button', onclick: async (ev) => {
    if (!confirm('Parar o saque programado? O dinheiro fica no saldo.')) return;
    if (await act(ev.target, () => api('POST', `/v1/payout-schedules/${p.id}/cancel`))) await rerender('success', 'Saque programado parado.', 'O dinheiro fica no saldo.');
  } }, 'Parar'));
  const last = p?.last_run ? h('p', { class: 'muted' }, standingRun(p.last_run, when)) : null;
  return card('Saque programado',
    active ? [h('p', {}, h('strong', {}, sentence(standingWords(p)))), h('p', {}, `Próximo: ${when(p.next_payout_at)}.`), last, acts]
      : [standingEnd(p) ? [h('p', {}, badge('Parou', 'bad'), ' ', standingEnd(p)), last] : null,
        h('p', { class: 'muted' }, 'No dia e na hora escolhidos, o que estiver disponível sai sozinho por Pix. Nada é antecipado, então não há tarifa.')],
    form);
}
const sentence = (s) => s[0].toUpperCase() + s.slice(1) + '.';

views.payouts = async () => {
  if (!S.merchant) return needMerchant();
  const amount = input({ inputmode: 'decimal', placeholder: '150,00' });
  const to = pixKey();
  const out = h('div');
  const standing = (await api('GET', `/v1/payout-schedules?limit=1&merchant_id=${S.merchant.id}`)).data[0];
  return [card('Sacar por Pix', h('p', { class: 'muted' }, 'Você vê a tarifa e o valor que chega antes de confirmar.'),
    h('div', { class: 'row' }, field('Valor (R$)', amount), to.fields),
    h('div', { class: 'actions' }, h('button', { class: 'primary', type: 'button', onclick: async (ev) => {
      const n = parseReais(amount.value);
      if (!n) return badAmount();
      const q = await act(ev.target, () => api('POST', '/v1/payouts/quotes', { account_id: S.merchant.account_id, amount: n,
        destination: to.value() }));
      if (!q) return;
      const timer = h('span', { class: 'muted' });
      out.replaceChildren(card('Confira antes de confirmar', kv([['Saque', brl(q.amount)], ['Tarifa', brl(q.fee_total)],
        ...(q.funding?.reserved ? [['Fica na reserva de garantia', brl(q.funding.reserved)]] : []), ['Chega na conta', brl(q.net_to_destination)]]), h('p', {}, timer),
        h('div', { class: 'actions' }, h('button', { class: 'primary', type: 'button', onclick: async (ev2) => {
          const p = await act(ev2.target, () => api('POST', '/v1/payouts', { quote_id: q.id }));
          if (p) {
            follow(out, p, `/v1/payouts/${p.id}`, { done: 'Saque pago', back: 'O valor voltou para o saldo.',
              rows: (x) => [['Valor', brl(x.amount)], ['O banco disse', x.failure_detail], ['Identificador do Pix', x.end_to_end_id]] });
          }
        } }, 'Confirmar saque'), h('button', { type: 'button', onclick: () => out.replaceChildren() }, 'Desistir'))));
      if (q.expires_at) countdown(q.expires_at, timer);
    } }, 'Simular saque'))), out, standingCard(standing)];
};

views.statements = async () => {
  if (!S.merchant) return needMerchant();
  const keys = input({ placeholder: 'chaves publicadas da plataforma (hex), separadas por vírgula; vazio no sandbox' });
  const out = h('div', { class: 'stack' });
  const list = await api('GET', `/v1/settlements?merchant_id=${S.merchant.id}`);
  const rows = list.data || [];
  return [card('Extratos diários', h('p', { class: 'muted' }, 'Cada extrato é assinado pela goonersPAY e conferido aqui, no seu navegador, contra a raiz pública do dia. Nada do que a API diz além dos eventos assinados é levado em conta.'),
    field('Chaves da plataforma', keys),
    rows.length ? h('div', { class: 'table-wrap' }, h('table', {}, h('thead', {}, h('tr', {}, h('th', {}, 'Dia'), h('th', { class: 'num' }, 'Vendas'), h('th', { class: 'num' }, 'Líquido'), h('th', {}))),
      h('tbody', {}, rows.map((s) => h('tr', {}, h('td', {}, dayText(s.date)), h('td', { class: 'num' }, s.transaction_count), h('td', { class: 'num' }, brl(s.net)),
        h('td', {}, h('button', { type: 'button', onclick: async (ev) => {
          const r = await act(ev.target, async () => {
            const [st, root] = await Promise.all([api('GET', `/v1/settlements/${s.id}/statement`), fetch(`/v1/transparency/${s.date}`).then((x) => x.json())]);
            const pk = keys.value.split(',').map((k) => k.trim()).filter((k) => k.length === 64);
            return { s, st, ...(await verify.verifyStatement(st, root.event, S.merchant.id, pk)) };
          });
          if (r) out.replaceChildren(statementView(r));
        } }, 'Conferir')))))))
      : h('p', { class: 'muted' }, 'O extrato de um dia sai depois da 1h do dia seguinte.')), out];
};

function statementView({ s, statement, check, signers }) {
  const items = [['Assinado pela goonersPAY', check.statementSigned], ['É deste lojista', check.forThisMerchant], ['Totais batem com as vendas e as devoluções', check.totalsAddUp],
    ['Resumo (hash) confere', check.commitmentMatches], ['Raiz pública do dia assinada', check.rootSigned], ['Incluído na raiz pública', check.inPublicRoot]];
  return card(`Extrato de ${dayText(statement.date)}`,
    h('p', {}, check.ok ? badge('Conferido ✓', 'ok') : badge('Não conferiu', 'bad'), ' ', check.ok ? 'Este extrato está na raiz pública do dia.' : 'Não use este extrato; fale com o suporte.'),
    h('ul', {}, items.map(([t, ok]) => h('li', { class: 'check' }, h('span', { class: 'mark ' + (ok ? 'pos' : 'neg') }, ok ? '✓' : '✗'), t))),
    kv([['Bruto', brl(statement.totals.gross)], ['Tarifas', signed(-statement.totals.fees)],
      ...(statement.totals.refunds ? [['Devolvido a clientes', signed(-statement.totals.refunds)]] : []),
      ...(statement.totals.chargebacks ? [['Contestações', signed(-statement.totals.chargebacks)]] : []),
      ['Líquido', brl(statement.totals.net)], ['Assinatura do extrato', signers.statement], ['Assinatura da raiz', signers.root]]),
    h('h3', {}, 'Vendas'), h('div', { class: 'table-wrap' }, h('table', {}, h('tbody', {}, statement.lines.map((l) => {
      const cell = h('td', {});
      cell.append(h('button', { type: 'button', onclick: async (ev) => {
        const p = await act(ev.target, () => api('GET', `/v1/settlements/${s.id}/proofs/${l.receipt_event_id}`));
        if (p) cell.replaceChildren((await verify.receiptIncluded(statement, p)) ? badge('Recibo incluído ✓', 'ok') : badge('Prova não confere', 'bad'));
      } }, 'Provar recibo'));
      return h('tr', {}, h('td', { class: 'num' }, brl(l.amount)), h('td', { class: 'num muted' }, l.settles === 'canceled' ? 'cancelada' : `tarifa ${brl(l.fee)}`), cell);
    })))),
    (statement.adjustments ?? []).length ? [h('h3', {}, 'Devoluções e contestações'), h('div', { class: 'table-wrap' }, h('table', {}, h('tbody', {}, statement.adjustments.map((a) => h('tr', {},
      h('td', {}, ADJUSTMENT[a.type] || a.type.replaceAll('_', ' ')), h('td', { class: 'muted' }, dayText(a.date)),
      h('td', { class: 'num' }, signed(verify.adjustmentEffect(a))))))))] : null);
}

views.disputes = async () => {
  const status = select([['', 'Todas'], ...Object.entries(dispute.STATUS).map(([k, [label]]) => [k, label])]);
  const list = h('div', { class: 'stack' });
  const more = h('button', { type: 'button', hidden: true, onclick: (ev) => act(ev.target, () => page(true)) }, 'Carregar mais');
  let after = '';
  const page = async (next) => {
    const q = new URLSearchParams(status.value ? { status: status.value } : {});
    if (next) q.set('starting_after', after);
    const l = await api('GET', `/v1/disputes?${q}`);
    const cards = l.data.map((d) => disputeCard(d, () => page()));
    if (next) list.append(...cards);
    else list.replaceChildren(...(cards.length ? cards : [h('p', { class: 'muted' }, 'Nenhuma contestação.')]));
    after = l.next_cursor || '';
    more.hidden = !l.has_more;
  };
  status.addEventListener('change', () => act(null, () => page()));
  await page();
  return [card('Contestações (chargebacks)', h('p', { class: 'muted' }, 'O cliente contestou a compra no banco dele. O valor sai do saldo até a decisão: responda dentro do prazo. O que já tinha sido devolvido a ele a plataforma contesta sozinha.'),
    field('Situação', status)), list, h('div', { class: 'actions' }, more)];
};

/** One dispute: what the customer says, what the platform holds, and the shop's answer. */
function disputeCard(d, reload) {
  const [s, tone] = dispute.STATUS[d.status] || [d.status, ''];
  const open = d.status === 'evidence_required';
  const [what, why] = dispute.RECOMMENDATION[d.recommendation] || ['', ''];
  const proof = (d.evidence && !open ? d.evidence : d).auto_evidence;
  const blocks = dispute.evidence(proof, { brl, when });
  return card(`${brl(d.amount)} · ${dispute.CATEGORY[d.category] || d.category}`, h('p', {}, badge(s, tone)),
    kv([['Prazo', open ? when(d.evidence_due_at) : ''], ['Contestação', d.id], ['Caso na bandeira', `${d.scheme} ${d.network_case_id}, motivo ${d.reason_code}`], ['Lojista', d.merchant_id], ['Pagamento', d.payment_intent_id],
      ['Defendido', d.represented_amount === undefined ? '' : brl(d.represented_amount)], ['Defesa enviada à bandeira', d.filed_at && when(d.filed_at)], ['Voltou ao saldo', d.recovered_amount ? brl(d.recovered_amount) : '']]),
    open ? h('p', {}, h('strong', {}, what, '.'), ' ', why) : null,
    blocks.length ? h('details', {}, h('summary', {}, open ? 'Provas que a plataforma já tem' : 'Provas da plataforma'), blocks.map(([title, rows]) => [h('h3', {}, title), kv(rows)])) : null,
    open ? disputeAnswer(d, reload) : [d.evidence?.explanation ? [h('h3', {}, 'Defesa'), h('p', {}, d.evidence.explanation)] : null, disputeFiles(d, false)]);
}

/** A dispute's documents, to read and, while it has no answer, to take back. */
function disputeFiles(d, open) {
  const box = h('div');
  const draw = () => box.replaceChildren(d.files.length ? h('div', { class: 'table-wrap' }, h('table', {}, h('tbody', {}, d.files.map((f, i) => {
    const path = `/v1/disputes/${d.id}/files/${f.id}`;
    return h('tr', {}, h('td', {}, `Documento ${i + 1} (${f.content_type.split('/')[1].toUpperCase()}, ${Math.ceil(f.size / 1024)} KB)`), h('td', {}, f.deleted ? h('span', { class: 'muted' }, 'apagado depois do prazo de guarda') : [
      h('button', { type: 'button', onclick: async (ev) => {
        const doc = await act(ev.target, () => api('GET', path));
        if (!doc) return;
        const url = URL.createObjectURL(doc);
        h('a', { href: url, download: `documento-${i + 1}.${f.content_type.split('/')[1]}` }).click();
        setTimeout(() => URL.revokeObjectURL(url), 60_000);
      } }, 'Baixar'), ' ',
      open ? h('button', { type: 'button', onclick: async (ev) => {
        if (await act(ev.target, async () => (await api('DELETE', path)) ?? true, 'Documento apagado.')) {
          d.files.splice(d.files.indexOf(f), 1);
          draw();
        }
      } }, 'Apagar') : null]));
  })))) : open ? h('p', { class: 'muted' }, 'Nenhum documento ainda.') : '');
  draw();
  return Object.assign(box, { draw });
}

function disputeAnswer(d, reload) {
  const text = h('textarea', { id: 'f' + ++uid, maxlength: '4000', placeholder: 'Explique a venda: o que o cliente comprou, quando recebeu, o que foi combinado…', value: d.evidence?.explanation || '' });
  const files = disputeFiles(d, true);
  const add = input({ type: 'file', accept: 'application/pdf,image/jpeg,image/png' });
  add.addEventListener('change', async () => {
    const f = add.files[0];
    if (!f) return;
    add.disabled = true;
    const kept = await act(null, () => api('POST', `/v1/disputes/${d.id}/files`, f), 'Documento guardado. Ele vai com a defesa.');
    add.disabled = false;
    add.value = '';
    if (kept) d.files.push(kept);
    files.draw();
  });
  const send = (submit, ok) => async (ev) => {
    if (await act(ev.target, () => api('POST', `/v1/disputes/${d.id}/evidence`, { explanation: text.value, submit }), ok) && submit) await reload();
  };
  return h('div', { class: 'stack' }, h('h3', {}, 'Defesa'), field('Explicação', text), files, field('Juntar documento (PDF, JPEG ou PNG, até 4 MB; cinco no máximo)', add),
    h('p', { class: 'muted' }, 'As provas da plataforma vão junto. Uma defesa salva e não enviada vai sozinha, como estiver, no fim do prazo.'),
    h('div', { class: 'actions' }, h('button', { class: 'primary', type: 'button', onclick: send(true, 'Defesa enviada.') }, 'Enviar defesa'),
      h('button', { type: 'button', onclick: send(false, 'Defesa salva, ainda não enviada.') }, 'Salvar sem enviar'),
      h('button', { class: 'danger', type: 'button', onclick: async (ev) => {
        if (!confirm('Aceitar encerra o caso: o valor fica com o cliente. O que ele já tinha recebido de volta continua contestado. Aceitar?')) return;
        if (await act(ev.target, () => api('POST', `/v1/disputes/${d.id}/accept`), 'Contestação aceita.')) await reload();
      } }, 'Aceitar')));
}

views.risk = async () => {
  const status = select([['open', 'Abertas'], ['released', 'Liberadas'], ['fraud', 'Fraude confirmada']]);
  const out = h('div');
  const load_ = async () => {
    const l = await api('GET', `/v1/risk/reviews?status=${status.value}`);
    out.replaceChildren(l.data.length ? h('div', { class: 'stack' }, l.data.map((r) => {
      const note = input({ placeholder: 'o que você verificou (obrigatório)' });
      return card(`${r.action === 'decline_freeze' ? 'Terminal congelado' : 'Venda retida'} · ${brl(r.amount)}`,
        kv([['Lojista', r.merchant_id], ['Terminal', r.terminal_id], ['Pagamento', r.payment_intent_id], ['Celular', `${r.device.level} ${r.device.signals.join(', ')}`],
          ['Plataforma', `${r.server.level} ${r.server.signals.join(', ')}`], ['Quando', when(r.created_at)]]),
        r.status === 'open' ? [field('Nota', note), h('div', { class: 'actions' },
          h('button', { class: 'primary', type: 'button', onclick: async (ev) => (await act(ev.target, () => api('POST', `/v1/risk/reviews/${r.id}/resolve`, { resolution: 'release', note: note.value }), 'Liberado.')) && load_() }, 'Liberar (venda legítima)'),
          h('button', { class: 'danger', type: 'button', onclick: async (ev) => (await act(ev.target, () => api('POST', `/v1/risk/reviews/${r.id}/resolve`, { resolution: 'fraud', note: note.value }), 'Fraude registrada.')) && load_() }, 'Confirmar fraude'))]
          : kv([['Decisão', r.status], ['Por', r.reviewed_by], ['Nota', r.note]]));
    })) : h('p', { class: 'muted' }, 'Nada para analisar.'));
  };
  status.addEventListener('change', load_);
  await load_();
  return card('Análise de risco', h('p', { class: 'muted' }, 'Vendas que o escudo antifraude aprovou mas reteve, e terminais que ele congelou.'), field('Mostrar', status), out);
};

// ---- what became of something asked of a bank, of an exchange or of the broker (docs/09 §2.1)

const FAILED = {
  refused: 'A instituição não aceitou o pedido.', not_received: 'O pedido não chegou à instituição.', network_fee: 'A taxa da rede está alta demais agora; tente mais tarde.',
  returned: 'O banco no exterior devolveu o pagamento.', canceled: 'A operação da goonersPAY encerrou o pedido.',
};
const failedText = (x, back) => `${FAILED[x.failure_reason] || ''} ${back}`.trim();
const WAITING = 'A resposta da instituição ainda não chegou. A quantia fica reservada, e a plataforma confere a cada minuto. Não peça de novo.';

/** Shows how a request ended, or keeps asking until that is known. say: done, partial and back (what a partial or no execution means for the money), note(x) and rows(x). */
function follow(out, first, path, say) {
  const show = (x) => {
    const [label, tone, text] = x.status === 'processing' ? ['Em processamento', 'warn', WAITING] : x.status === 'failed' ? ['Não foi feito', 'bad', failedText(x, say.back)]
      : [say.done, 'ok', x.partial ? say.partial : say.note && say.note(x)];
    out.replaceChildren(card(null, h('p', { 'aria-live': 'polite' }, badge(label, tone), ' ', text || ''), kv([...say.rows(x), ['Identificador', x.id]])));
    return x.status !== 'processing';
  };
  if (show(first)) return;
  const poll = setInterval(async () => {
    try {
      if (show(await api('GET', path))) clearInterval(poll);
    } catch {
      /* keep asking */
    }
  }, 5000);
  S.timers.push(poll);
}

// ---- conversions (crypto and foreign currency share the quote → confirm flow)

function conversionForm(assetsList, title, note) {
  const side = select([['buy', 'Comprar (reais → ativo)'], ['sell', 'Vender (ativo → reais)']]);
  const asset = select(assetsList.map((a) => [a, a]));
  const amount = input({ inputmode: 'decimal', placeholder: 'em reais para comprar; no ativo para vender' });
  const out = h('div');
  return card(title, note ? h('p', { class: 'muted' }, note) : null,
    h('div', { class: 'row' }, field('Operação', side), field('Ativo', asset), field('Quantia', amount)),
    h('div', { class: 'actions' }, h('button', { class: 'primary', type: 'button', onclick: async (ev) => {
      const body = { merchant_id: S.merchant.id, side: side.value, asset: asset.value };
      if (side.value === 'buy') {
        body.brl_amount = parseReais(amount.value);
        if (!body.brl_amount) return badAmount();
      } else {
        body.amount = parseQuantity(amount.value);
        if (!body.amount || !(Number(body.amount) > 0)) return badQuantity();
      }
      const q = await act(ev.target, () => api('POST', '/v1/conversions', body));
      if (!q) return;
      const timer = h('span', { class: 'muted' });
      const confirm = h('button', { class: 'primary', type: 'button', onclick: async (ev2) => {
        const x = await act(ev2.target, () => api('POST', `/v1/conversions/${q.id}/execute`));
        if (x) {
          follow(out, x, `/v1/conversions/${q.id}`, {
            done: 'Conversão concluída', partial: 'Só esta parte foi negociada; o resto voltou para o saldo.', back: 'A quantia voltou para o saldo.',
            rows: (r) => [['Ativo', `${r.amount} ${r.asset}`], [q.side === 'buy' ? 'Sai da conta' : 'Entra na conta', r.status === 'failed' ? null : brl(r.total)]],
          });
        }
      } }, 'Confirmar');
      out.replaceChildren(card('Confira antes de confirmar', kv([
        [q.side === 'buy' ? 'Você recebe' : 'Você vende', `${q.amount} ${q.asset}`], ['Preço', price(q.price)], ['Valor', brl(q.brl_units)], ['Tarifa', brl(q.fee)],
        ['IOF', q.tax ? brl(q.tax) : null], [q.side === 'buy' ? 'Sai da conta' : 'Entra na conta', brl(q.total)], ['Onde', q.venue]]),
        h('p', {}, timer), h('div', { class: 'actions' }, confirm, h('button', { type: 'button', onclick: () => out.replaceChildren() }, 'Desistir'))));
      countdown(q.expires_at, timer, () => { confirm.disabled = true; });
    } }, 'Cotar')), out);
}

views.crypto = async () => {
  if (!S.merchant) return needMerchant();
  const [markets, holdings] = await Promise.all([api('GET', '/v1/crypto/markets'), api('GET', `/v1/holdings?merchant_id=${S.merchant.id}`)]);
  const w = { asset: select([['BTC', 'BTC'], ['ETH', 'ETH'], ['USDT', 'USDT'], ['USDC', 'USDC']]), network: select([['bitcoin', 'bitcoin'], ['ethereum', 'ethereum'], ['tron', 'tron'], ['polygon', 'polygon'], ['solana', 'solana']]),
    address: input({}), memo: input({ placeholder: 'opcional' }), amount: input({ inputmode: 'decimal' }),
    kind: select([['wallet', 'Carteira sem corretora (autocustódia)'], ['exchange', 'Conta em outra corretora']]),
    owner: select([['self', 'O próprio lojista'], ['third', 'Outra pessoa ou empresa']]), ownerName: input({}), ownerDoc: input({ placeholder: 'CPF ou CNPJ', autocapitalize: 'characters', autocomplete: 'off' }),
    vaspName: input({ placeholder: 'razão social da corretora' }), vaspLEI: input({ placeholder: 'opcional, 20 caracteres' }), vaspCountry: input({ value: 'BR', maxlength: 2 }) };
  const ownerRow = h('div', { class: 'row', hidden: true }, field('Nome do titular', w.ownerName), field('Documento do titular', w.ownerDoc));
  const vaspRow = h('div', { class: 'row', hidden: true }, field('Corretora de destino', w.vaspName), field('LEI da corretora', w.vaspLEI), field('País', w.vaspCountry));
  w.owner.addEventListener('change', () => { ownerRow.hidden = w.owner.value === 'self'; });
  w.kind.addEventListener('change', () => { vaspRow.hidden = w.kind.value !== 'exchange'; });
  const sent = h('div');
  const withdrawal = () => {
    const body = { merchant_id: S.merchant.id, asset: w.asset.value, network: w.network.value, address: w.address.value.trim(), memo: w.memo.value.trim(),
      amount: parseQuantity(w.amount.value), destination_type: w.kind.value };
    if (w.owner.value === 'third') {
      const doc = taxId(w.ownerDoc.value);
      body.beneficiary = { type: doc.length === 14 ? 'legal' : 'natural', name: w.ownerName.value.trim(), document: doc || undefined, country: 'BR' };
    }
    if (w.kind.value === 'exchange') body.beneficiary_vasp = { name: w.vaspName.value.trim(), lei: w.vaspLEI.value.trim() || undefined, country: w.vaspCountry.value.trim().toUpperCase() };
    return api('POST', '/v1/crypto/withdrawals', body);
  };
  return [
    card('Mercados', h('p', { class: 'muted' }, 'O melhor preço entre as corretoras conectadas, em reais.'), h('div', { class: 'table-wrap' }, h('table', {},
      h('thead', {}, h('tr', {}, h('th', {}, 'Ativo'), h('th', { class: 'num' }, 'Vender a'), h('th', { class: 'num' }, 'Comprar a'), h('th', {}, 'Redes'))),
      h('tbody', {}, markets.data.map((m) => h('tr', {}, h('td', {}, `${m.asset} · ${m.name}`), h('td', { class: 'num' }, m.bid ? price(m.bid) : '—', h('br'), h('span', { class: 'muted small' }, m.bid_venue || '')),
        h('td', { class: 'num' }, m.ask ? price(m.ask) : '—', h('br'), h('span', { class: 'muted small' }, m.ask_venue || '')), h('td', {}, m.networks.join(', ')))))))),
    card('Saldos', holdings.data.filter((x) => x.kind === 'crypto').length ? h('ul', {}, holdings.data.filter((x) => x.kind === 'crypto').map((x) => h('li', {}, `${x.amount} ${x.asset}`, x.value_brl != null ? h('span', { class: 'muted' }, ` ≈ ${brl(x.value_brl)}`) : '')))
      : h('p', { class: 'muted' }, 'Sem cripto ainda.')),
    conversionForm(['BTC', 'ETH', 'USDT', 'USDC'], 'Comprar ou vender cripto', 'Preço firme por 30 segundos; se o mercado andar mais de 1% antes da confirmação, a operação é recusada e nada é cobrado.'),
    card('Enviar cripto', h('p', { class: 'muted' }, 'Envio para fora da plataforma é definitivo. Confira a rede e o endereço; a taxa da rede é descontada do seu saldo. Todo endereço passa pela verificação de sanções, e a identificação de quem envia e de quem recebe segue com a transferência (regra de viagem).'),
      h('div', { class: 'row' }, field('Ativo', w.asset), field('Rede', w.network), field('Quantia', w.amount)), h('div', { class: 'row' }, field('Endereço', w.address), field('Memo/tag', w.memo), field('Destino', w.kind)),
      vaspRow, h('div', { class: 'row' }, field('Titular do destino', w.owner)), ownerRow,
      h('div', { class: 'actions' }, h('button', { class: 'danger', type: 'button', onclick: async (ev) => {
        if (!(Number(parseQuantity(w.amount.value)) > 0)) return badQuantity();
        const r = await act(ev.target, withdrawal);
        if (r) {
          follow(sent, r, `/v1/crypto/withdrawals/${r.id}`, {
            done: 'Enviado', back: 'A quantia e a taxa da rede voltaram para o saldo.',
            note: (x) => (x.travel_rule ? (x.travel_rule.status === 'accepted' ? 'A corretora de destino aceitou os dados da regra de viagem.' : 'A declaração do titular ficou registrada.') : ''),
            rows: (x) => [['Quantia', `${x.amount} ${x.asset}`], ['Rede', x.network], ['Endereço', x.address], ['Transação', x.txid]],
          });
        }
      } }, 'Enviar')), sent),
  ];
};

views.international = async () => {
  if (!S.merchant) return needMerchant();
  const accts = await api('GET', `/v1/international/accounts?merchant_id=${S.merchant.id}`);
  const p = { currency: select([['USD', 'USD'], ['EUR', 'EUR'], ['GBP', 'GBP']]), amount: input({ inputmode: 'decimal' }), reference: input({ maxlength: 35 }),
    name: input({}), type: select([['business', 'Empresa'], ['private', 'Pessoa']]), country: input({ maxlength: 2, placeholder: 'US' }),
    iban: input({ placeholder: 'EUR/GBP' }), bic: input({}), routing: input({ placeholder: 'ABA (USD)' }), account: input({}), sort: input({ placeholder: 'GBP' }) };
  const credit = { currency: select([['USD', 'USD'], ['EUR', 'EUR'], ['GBP', 'GBP']]), amount: input({ value: '100.00' }) };
  const sent = h('div');
  return [
    h('div', { class: 'grid' }, accts.data.map((a) => card(`Conta em ${a.currency}`, h('div', { class: 'hero money' }, `${a.amount} ${a.currency}`),
      h('h3', {}, 'Para receber do exterior'), kv([['Titular', a.receive.holder], ['Banco', a.receive.bank], ['IBAN', a.receive.iban], ['BIC/SWIFT', a.receive.bic], ['Routing (ABA)', a.receive.routing_number],
        ['Conta', a.receive.account_number], ['Sort code', a.receive.sort_code], ['Referência (obrigatória)', a.receive.reference]]), copyButton(a.receive.reference, 'Copiar referência')))),
    conversionForm(['USD', 'EUR', 'GBP'], 'Converter reais e moedas', 'A cotação mostra o IOF à parte: 3,5% quando reais vão para a conta no exterior, 0,38% quando a moeda volta para reais.'),
    card('Pagar no exterior', h('div', { class: 'row' }, field('Moeda', p.currency), field('Valor', p.amount), field('Referência', p.reference)),
      h('div', { class: 'row' }, field('Beneficiário', p.name), field('Tipo', p.type), field('País', p.country)),
      h('div', { class: 'row' }, field('IBAN', p.iban), field('BIC', p.bic), field('Routing', p.routing), field('Conta', p.account), field('Sort code', p.sort)),
      h('div', { class: 'actions' }, h('button', { class: 'primary', type: 'button', onclick: async (ev) => {
        if (!(Number(parseQuantity(p.amount.value)) > 0)) return badQuantity();
        const r = await act(ev.target, () => api('POST', '/v1/international/payouts', {
          merchant_id: S.merchant.id, currency: p.currency.value, amount: parseQuantity(p.amount.value), reference: p.reference.value,
          beneficiary: { name: p.name.value, type: p.type.value, country: p.country.value.toUpperCase(), iban: p.iban.value, bic: p.bic.value, routing_number: p.routing.value, account_number: p.account.value, sort_code: p.sort.value },
        }));
        if (r) {
          follow(sent, r, `/v1/international/payouts/${r.id}`, {
            done: 'Pagamento enviado', back: 'O valor e a tarifa voltaram para o saldo.', note: () => 'Se o banco no exterior devolver o pagamento, o valor e a tarifa voltam para o saldo.',
            rows: (x) => [['Beneficiário', x.beneficiary.name], ['Valor', `${x.amount} ${x.currency}`], ['Tarifa', `${x.fee} ${x.currency}`], ['Referência', x.reference]],
          });
        }
      } }, 'Enviar pagamento')), sent),
    S.env !== 'production' ? card('Sandbox: receber do exterior', h('div', { class: 'row' }, field('Moeda', credit.currency), field('Valor', credit.amount)),
      h('div', { class: 'actions' }, h('button', { type: 'button', onclick: async (ev) => (await act(ev.target, () => api('POST', '/v1/sandbox/international/credits', { merchant_id: S.merchant.id, currency: credit.currency.value, amount: parseQuantity(credit.amount.value) || credit.amount.value, payer: 'Cliente no exterior' }))) && rerender('success', 'Crédito recebido.') }, 'Simular crédito'))) : null,
  ];
};

/** What became of an order at the broker, as a message. */
function orderText(x) {
  const back = x.side === 'buy' ? 'ao saldo' : 'à carteira';
  if (x.status === 'processing') return ['info', 'Ordem em processamento.', WAITING];
  if (x.status === 'failed') return ['error', 'A ordem não foi executada.', failedText(x, `${x.side === 'buy' ? 'O valor voltou' : 'As ações voltaram'} ${back}.`)];
  return ['success', 'Ordem executada.', x.partial ? `Só uma parte foi negociada: ${x.quantity} ${x.ticker}. O resto voltou ${back}.` : ''];
}
const orderBadge = (x) => (x.status === 'processing' ? badge('em processamento', 'warn')
  : x.status === 'failed' ? [badge('não executada', 'bad'), h('br'), h('span', { class: 'muted small' }, FAILED[x.failure_reason] || '')]
    : [x.status === 'settled' ? badge('liquidada', 'ok') : badge(`liquida ${relDay(x.settles_on)}`, 'warn'), x.partial ? [' ', badge('parcial', 'info')] : null]);

/** "03/11, 10:00", in Brasília. */
const moment = (iso) => new Date(iso).toLocaleString('pt-BR', { timeZone: 'America/Sao_Paulo', day: '2-digit', month: '2-digit', hour: '2-digit', minute: '2-digit' });
/** When B3 opens next, as a sentence. */
const opens = (at) => (at ? `Ela abre em ${moment(at)}.` : 'Tente no próximo pregão.');

// The suitability questions (Resolução CVM 30) and their answers, 0 to 2. The apps ask the same (tools/check.mjs).
const SUITABILITY = {
  horizon: ['Por quanto tempo o dinheiro pode ficar investido?', 'Menos de 1 ano', '1 a 3 anos', 'Mais de 3 anos'],
  tolerance: ['Quanto de perda você aceita?', 'Não aceito perder', 'Aceito alguma perda', 'Aceito grandes oscilações'],
  experience: ['Experiência com renda variável', 'Nenhuma', 'Alguma', 'Ampla'],
};

/** What an order comes to at the last price, before anybody commits to it. */
function estimateText(q) {
  const e = q.estimate;
  const about = `${q.ticker} · ${q.name}: ${price(q.last)}, preço de ${moment(q.at)}. São ${brl(e.gross)}, mais as taxas da B3 (${brl(e.fees)}): `;
  const what = e.side === 'buy' ? `sai da conta cerca de ${brl(e.total)}. Até a corretora responder, ${brl(e.set_aside)} ficam reservados.`
    : `entra na conta cerca de ${brl(e.total)} (${relDay(e.settles_on)}).`;
  return `${about}${what} ${q.market_open ? 'A ordem é feita pelo preço do momento.' : `A B3 está fechada. ${opens(q.opens_at)}`}`;
}

views.investments = async () => {
  if (!S.merchant) return needMerchant();
  const prof = await api('GET', `/v1/investments/profile?merchant_id=${S.merchant.id}`).catch(() => null);
  const wallet = h('div');
  let poll = null;
  const loadWallet = async () => {
    const pf = await api('GET', `/v1/investments/positions?merchant_id=${S.merchant.id}`);
    wallet.replaceChildren(card('Carteira', pf.positions.length ? h('div', { class: 'table-wrap' }, h('table', {}, h('thead', {}, h('tr', {}, h('th', {}, 'Ativo'), h('th', { class: 'num' }, 'Qtd.'), h('th', { class: 'num' }, 'Custo'), h('th', { class: 'num' }, 'Valor'), h('th', { class: 'num' }, 'Resultado'))),
      h('tbody', {}, pf.positions.map((p) => h('tr', {}, h('td', {}, p.ticker, h('br'), h('span', { class: 'muted small' }, p.name || '')), h('td', { class: 'num' }, p.quantity), h('td', { class: 'num' }, brl(p.cost)),
        h('td', { class: 'num' }, p.value != null ? brl(p.value) : '—'), h('td', { class: 'num ' + ((p.result || 0) >= 0 ? 'pos' : 'neg') }, p.result != null ? brl(p.result) : '—'))))))
      : h('p', { class: 'muted' }, 'Sem posições.'),
      pf.orders.length ? [h('h3', {}, 'Ordens'), h('div', { class: 'table-wrap' }, h('table', {}, h('tbody', {}, pf.orders.map((x) => h('tr', {}, h('td', {}, `${x.side === 'buy' ? 'Compra' : 'Venda'} ${x.quantity} ${x.ticker}`),
        h('td', { class: 'num' }, x.status === 'failed' || !x.total ? '—' : brl(x.total)), h('td', {}, orderBadge(x)))))))] : null));
    // An order the broker has not answered for is looked at again until it has.
    const open = pf.orders.some((x) => x.status === 'processing');
    if (open && !poll) S.timers.push(poll = setInterval(() => loadWallet().catch(() => {}), 5000));
    if (!open) poll = clearInterval(poll);
    return pf.available;
  };
  if (!(await loadWallet())) return [card('Investimentos', h('p', { class: 'muted' }, 'A plataforma ainda não tem uma corretora: não há preços nem ordens na B3.')), wallet];
  const answers = Object.fromEntries(Object.entries(SUITABILITY).map(([name, [, ...options]]) => {
    const sel = select(options.map((o, i) => [String(i), o]), { name });
    sel.value = String(prof?.answers?.[name] ?? 0); // the answers on file, so a change starts from them
    return [name, sel];
  }));
  const o = { ticker: input({ placeholder: 'PETR4, BOVA11, HGLG11…', autocapitalize: 'characters' }), side: select([['buy', 'Comprar'], ['sell', 'Vender']]), qty: input({ inputmode: 'numeric', value: '100' }) };
  const quoteOut = h('div', { class: 'small muted', 'aria-live': 'polite' });
  const asked = () => ({ ticker: o.ticker.value.trim().toUpperCase(), side: o.side.value, quantity: parseShares(o.qty.value) });
  return [
    card('Perfil de investidor', prof ? h('p', {}, 'Seu perfil: ', badge(prof.profile, prof.profile === 'conservador' ? 'warn' : 'ok')) : h('p', { class: 'muted' }, 'Responda para investir (Resolução CVM 30).'),
      h('div', { class: 'row' }, Object.entries(SUITABILITY).map(([name, [question]]) => field(question, answers[name]))),
      h('div', { class: 'actions' }, h('button', { type: 'button', onclick: async (ev) => (await act(ev.target, () => api('PUT', '/v1/investments/profile', { merchant_id: S.merchant.id,
        answers: { horizon: +answers.horizon.value, tolerance: +answers.tolerance.value, experience: +answers.experience.value } }))) && rerender('success', 'Perfil salvo.') }, 'Salvar perfil'))),
    card('Ordem na B3', h('p', { class: 'muted' }, 'Ações e units negociam em lotes de 100; o que sobrar vai ao mercado fracionário (ex.: PETR4F). FIIs, ETFs e BDRs negociam a partir de 1. A compra sai da conta agora; a venda entra em D+2.'),
      h('div', { class: 'row' }, field('Ticker', o.ticker), field('Operação', o.side), field('Quantidade', o.qty)), quoteOut,
      h('div', { class: 'actions' },
        h('button', { type: 'button', onclick: async (ev) => {
          const { ticker, side, quantity } = asked();
          if (!quantity) return badShares();
          const x = await act(ev.target, () => api('GET', `/v1/investments/quotes/${encodeURIComponent(ticker)}?side=${side}&quantity=${quantity}`));
          if (x) quoteOut.textContent = estimateText(x);
        } }, 'Cotar'),
        h('button', { class: 'primary', type: 'button', onclick: async (ev) => {
          if (!asked().quantity) return badShares();
          const x = await act(ev.target, () => api('POST', '/v1/investments/orders', { merchant_id: S.merchant.id, ...asked() }));
          if (!x) return;
          flash(...orderText(x));
          o.ticker.value = quoteOut.textContent = '';
          loadWallet().catch(() => {});
        } }, 'Enviar ordem'))),
    wallet,
  ];
};

// ---- compliance: held deposits, travel-rule reviews, the travel-rule record, screenings (docs/09 §6)

const caseReason = {
  sanctions_hit: 'Remetente em lista de sanções', screening_failed: 'Verificação de sanções não concluída',
  originator_missing: 'Depósito sem dados de quem enviou', beneficiary_mismatch: 'Beneficiário informado não é o lojista',
  name_match: 'Nome em lista de sanções',
};
const caseHint = {
  sanctions_hit: 'Confira a correspondência. Se confirmada, bloqueie: o valor fica indisponível, não é devolvido, e a comunicação ao MJSP e ao COAF segue o runbook §4.12.',
  screening_failed: 'A verificação não respondeu. A plataforma tenta de novo sozinha a cada 10 minutos; libere à mão só depois de verificar os remetentes.',
  originator_missing: 'Nenhuma instituição enviou os dados de quem pagou e o cliente não se identificou. Pergunte ao lojista quem pagou, ou registre por que não é preciso.',
  beneficiary_mismatch: 'A instituição de origem informou um beneficiário com documento diferente do lojista. Confirme com o lojista antes de encerrar.',
  name_match: 'Um nome informado (quem pagou, quem recebe ou a instituição) coincide com um nome da lista. Homônimos são comuns: compare documento e data de nascimento com a entrada da lista antes de decidir.',
};
const caseStatus = { open: ['Aberto', 'warn'], released: ['Liberado', 'ok'], blocked: ['Bloqueado', 'bad'], closed: ['Encerrado', ''] };
const travelStatus = { accepted: 'Aceita', rejected: 'Recusada', unreachable: 'Sem resposta', self_declared: 'Declaração do titular', received: 'Recebida, aguardando o depósito', matched: 'Recebida e ligada ao depósito', refused: 'Recusada por nós' };

views.compliance = async () => {
  const status = select([['open', 'Abertos'], ['released', 'Liberados'], ['blocked', 'Bloqueados'], ['closed', 'Encerrados'], ['all', 'Todos']]);
  const cases = h('div');
  const loadCases = async () => {
    const l = await api('GET', `/v1/compliance/cases?status=${status.value}`);
    cases.replaceChildren(l.data.length ? h('div', { class: 'stack' }, l.data.map((c) => {
      const note = input({ placeholder: 'o que você verificou e por quê (obrigatório)' });
      const decide = (action, ok) => async (ev) => (await act(ev.target, () => api('POST', `/v1/compliance/cases/${c.id}/decision`, { action, note: note.value }), ok)) && loadCases();
      const [label, tone] = caseStatus[c.status] || [c.status, ''];
      const d = c.detail || {};
      return card(`${caseReason[c.reason] || c.reason}${c.amount ? ' · ' + amountFmt(c.amount, c.asset) : ''}`,
        h('p', {}, badge(label, tone), ' ', c.holds_funds ? 'Valor retido até a decisão.' : 'Revisão: nada foi retido.'),
        c.status === 'open' && caseHint[c.reason] ? h('p', { class: 'muted' }, caseHint[c.reason]) : null,
        kv([['Caso', c.id], ['Lojista', c.merchant_id], ['Pagamento', c.payment_intent_id], ['Transação', d.txid], ['Rede', d.network],
          ['Remetentes', (d.senders || []).join(', ')], ['Correspondências', (d.matches || []).join('; ')], ['Erros', (d.errors || []).join('; ')],
          ['Aberto em', when(c.created_at)]]),
        c.status === 'open' ? [field('Nota', note), h('div', { class: 'actions' }, c.holds_funds ? [
          h('button', { class: 'primary', type: 'button', onclick: decide('release', 'Liberado: o pagamento segue.') }, 'Liberar (falso positivo ou verificado)'),
          h('button', { class: 'danger', type: 'button', onclick: decide('block', 'Bloqueado: o valor fica indisponível. Comunique o MJSP e o COAF (runbook §4.12).') }, 'Bloquear (manter indisponível)'),
        ] : h('button', { class: 'primary', type: 'button', onclick: decide('close', 'Revisão encerrada.') }, 'Encerrar revisão'))]
          : kv([['Decisão', label], ['Por', c.decided_by], ['Nota', c.decision_note], ['Em', c.decided_at && when(c.decided_at)]]));
    })) : h('p', { class: 'muted' }, 'Nenhum caso aqui.'));
  };
  status.addEventListener('change', loadCases);

  const direction = select([['', 'Enviadas e recebidas'], ['outbound', 'Enviadas (saques)'], ['inbound', 'Recebidas (depósitos)']]);
  const travel = h('div');
  const loadTravel = async () => {
    const l = await api('GET', `/v1/travel-rule/messages${direction.value ? '?direction=' + direction.value : ''}`);
    travel.replaceChildren(l.data.length ? h('div', { class: 'table-wrap' }, h('table', {},
      h('thead', {}, h('tr', {}, h('th', {}, 'Quando'), h('th', {}, 'Sentido'), h('th', {}, 'Situação'), h('th', { class: 'num' }, 'Quantia'), h('th', {}, 'Contraparte'))),
      h('tbody', {}, l.data.map((m) => h('tr', {}, h('td', {}, when(m.created_at)), h('td', {}, m.direction === 'outbound' ? 'Enviada' : 'Recebida'),
        h('td', {}, travelStatus[m.status] || m.status, m.reason ? h('br') : null, m.reason ? h('span', { class: 'muted small' }, m.reason) : null),
        h('td', { class: 'num' }, amountFmt(m.amount, m.asset)),
        h('td', {}, m.counterparty && m.counterparty.vasp ? m.counterparty.vasp.name : 'Carteira sem corretora'))))))
      : h('p', { class: 'muted' }, 'Nenhuma mensagem ainda.'));
  };
  direction.addEventListener('change', loadTravel);

  const result = select([['', 'Todas'], ['hit', 'Correspondências'], ['error', 'Não concluídas'], ['clear', 'Sem correspondência']]);
  const screenings = h('div');
  const loadScreenings = async () => {
    const l = await api('GET', `/v1/compliance/screenings?limit=50${result.value ? '&result=' + result.value : ''}`);
    screenings.replaceChildren(l.data.length ? h('div', { class: 'table-wrap' }, h('table', {},
      h('thead', {}, h('tr', {}, h('th', {}, 'Quando'), h('th', {}, 'Para'), h('th', {}, 'Resultado'), h('th', {}, 'Endereço'))),
      h('tbody', {}, l.data.map((x) => h('tr', {}, h('td', {}, when(x.created_at)), h('td', {}, x.purpose === 'withdrawal' ? 'Saque' : 'Remetente de depósito'),
        h('td', {}, badge({ clear: 'Sem correspondência', hit: 'Correspondência', error: 'Não concluída' }[x.result], { clear: 'ok', hit: 'bad', error: 'warn' }[x.result])),
        h('td', { class: 'mono small' }, `${x.network}: ${x.address}`))))))
      : h('p', { class: 'muted' }, 'Nenhuma verificação ainda.'));
  };
  result.addEventListener('change', loadScreenings);
  await Promise.all([loadCases(), loadTravel(), loadScreenings()]);
  return [
    card('Casos de compliance', h('p', { class: 'muted' }, 'Depósitos retidos porque quem enviou está em lista de sanções ou não pôde ser verificado, e revisões da regra de viagem. Cada decisão pede uma nota e fica registrada. Não informe o cliente do motivo.'),
      field('Mostrar', status), cases),
    card('Regra de viagem', h('p', { class: 'muted' }, 'A identificação de quem envia e de quem recebe que acompanhou cada saque, e a que outras instituições enviaram com depósitos.'),
      field('Mostrar', direction), travel),
    card('Verificações de sanções', h('p', { class: 'muted' }, 'Todo endereço de saque e todo remetente de depósito, verificados contra as listas.'), field('Mostrar', result), screenings),
  ];
};

views.signing = async () => {
  const [{ data: keys, signature_required: required }, own] = await Promise.all([api('GET', '/v1/signing-keys'), signing.possible() ? signing.load().catch(() => null) : null]);
  const known = own && keys.find((k) => k.id === own.id);
  const state = (k) => (k.revoked ? badge('revogada', 'bad') : badge('registrada', 'ok'));
  const make = async (ev) => {
    ev.target.disabled = true;
    try {
      await signing.create();
      await rerender('success', 'Chave criada.', 'Falta a goonersPAY registrá-la.');
    } catch {
      await rerender('error', 'Este navegador não guardou a chave.', 'Nada mudou. Abra o console em uma janela comum, não anônima.');
    }
  };
  const forget = async () => {
    if (!confirm('Apagar a chave deste navegador? Ele deixa de assinar saques e envios, e outra chave terá de ser registrada.')) return;
    await signing.forget();
    S.signer = null;
    await rerender('success', 'Chave apagada deste navegador.', known && !known.revoked ? 'Peça à goonersPAY que a revogue também.' : '');
  };
  const text = own && signing.pem(own.spki);
  return [
    card('Chave deste navegador', h('p', { class: 'muted' }, 'Uma chave de API que vaza não tira dinheiro: saques, envios, transferências e códigos para parear um celular vão também assinados. A chave que assina nasce neste navegador e não sai dele.'),
      !signing.possible() ? h('p', {}, 'Este navegador não consegue guardar uma chave. Abra o console por HTTPS.') : null,
      own ? [kv([['Código', h('span', { class: 'mono' }, own.id)], ['Situação', known ? state(known) : badge('falta registrar', 'warn')]]),
        known ? null : [h('p', {}, 'Mande a chave pública abaixo à goonersPAY. Quem atende confere o código com você antes de registrá-la.'), h('pre', { class: 'mono small' }, text)],
        known?.revoked ? h('p', {}, 'Ela não vale mais. Apague-a e crie outra.') : null,
        h('div', { class: 'actions' }, known ? null : copyButton(text, 'Copiar chave pública'), h('button', { class: 'danger', type: 'button', onclick: forget }, 'Apagar deste navegador'))]
        : signing.possible() ? h('div', { class: 'actions' }, h('button', { class: 'primary', type: 'button', onclick: make }, 'Criar chave')) : null),
    card('Chaves registradas', h('p', { class: 'muted' }, required ? 'O que tira dinheiro dos lojistas só passa assinado por uma destas. Se não reconhecer alguma, avise a goonersPAY na hora.'
      : 'Neste ambiente de teste, saques e envios passam sem assinatura enquanto não houver uma chave registrada.'),
      keys.length ? h('div', { class: 'table-wrap' }, h('table', {}, h('thead', {}, h('tr', {}, h('th', {}, 'Chave'), h('th', {}, 'Desde'), h('th', {}, 'Situação'))),
        h('tbody', {}, keys.map((k) => h('tr', {}, h('td', {}, k.name, h('div', { class: 'muted small mono' }, k.id)), h('td', {}, when(k.created_at)), h('td', {}, state(k)))))))
        : h('p', {}, 'Nenhuma ainda.')),
  ];
};

views.webhooks = async () => {
  const url = input({ placeholder: 'https://seu-sistema.example/webhooks/goonerspay' });
  const out = h('div');
  const rid = input({ placeholder: 'we_…' });
  const since = input({ type: 'datetime-local' });
  return [card('Novo endpoint', h('p', { class: 'muted' }, 'Os eventos chegam assinados (Standard Webhooks). O segredo aparece uma única vez.'), field('URL', url),
    h('div', { class: 'actions' }, h('button', { class: 'primary', type: 'button', onclick: async (ev) => {
      const w = await act(ev.target, () => api('POST', '/v1/webhook-endpoints', { url: url.value.trim(), events: ['*'] }), 'Endpoint criado.');
      if (w) {
        save('gp.did.webhook', true);
        out.replaceChildren(kv([['ID', w.id], ['Segredo', w.secret]]), copyButton(w.secret, 'Copiar segredo'));
      }
    } }, 'Criar')), out),
  card('Reenviar eventos', h('div', { class: 'row' }, field('Endpoint', rid), field('Desde', since)),
    h('div', { class: 'actions' }, h('button', { type: 'button', onclick: async (ev) => {
      const r = await act(ev.target, () => api('POST', `/v1/webhook-endpoints/${rid.value.trim()}/replay`, { since: new Date(since.value).toISOString(), until: new Date().toISOString() }));
      if (r) flash('success', 'Reenvio agendado:', `${r.replayed} eventos.`);
    } }, 'Reenviar')))];
};

views.transparency = async () => {
  const d = new Date(Date.now() - 86400000);
  const date = input({ type: 'date', value: d.toISOString().slice(0, 10) });
  const out = h('div');
  return [card('Raiz pública do dia', h('p', { class: 'muted' }, 'A raiz de transparência (kind 7715) é pública: qualquer pessoa confere a assinatura.'), field('Dia', date),
    h('div', { class: 'actions' }, h('button', { class: 'primary', type: 'button', onclick: async (ev) => {
      const r = await act(ev.target, () => api('GET', `/v1/transparency/${date.value}`));
      if (r) out.replaceChildren(kv([['Raiz', r.root], ['Folhas', r.tree_size], ['Evento', r.event.id], ['Anterior', r.prev_event_id], ['Assinatura', (await verify.verifyEvent(r.event)) ? '✓ confere' : '✗ não confere']]));
    } }, 'Buscar')), out)];
};

// ---------------------------------------------------------------- shell

function loginView() {
  const key = input({ type: 'password', autocomplete: 'off', placeholder: 'sk_test_… ou sk_live_…', autofocus: true });
  const err = h('div', { id: 'flash' }, banner());
  const go = async (ev) => {
    ev.preventDefault();
    S.key = key.value.trim();
    const ok = await act(ev.submitter || null, async () => {
      // Any authenticated read proves the key; the disputes list needs no merchant.
      await api('GET', '/v1/disputes?limit=1');
      return true;
    });
    if (ok) {
      S.env = S.key.startsWith('sk_live_') ? 'production' : 'sandbox';
      render();
    } else S.key = '';
  };
  return h('div', { class: 'login' }, h('div', { class: 'brand' }, 'gooners', h('b', {}, 'PAY')), h('p', { class: 'muted' }, 'Console do parceiro'), err,
    h('form', { onsubmit: go }, field('Chave de API', key), h('p', { class: 'small muted' }, 'A chave fica só na memória desta aba e some ao recarregar.'),
      h('div', { class: 'actions' }, h('button', { class: 'primary', type: 'submit' }, 'Entrar'))));
}

const brand = () => h('div', { class: 'brand' }, h('span', { class: 'mark', 'aria-hidden': 'true' }, 'g'), h('span', {}, 'gooners', h('b', {}, 'PAY')));

// Dark, light, or sunlight (black on white for a bright room, docs/06 §3); the system decides
// until the merchant picks one.
const THEMES = [['dark', 'escuro'], ['light', 'claro'], ['sunlight', 'sol forte']];
function currentTheme() {
  return document.documentElement.dataset.theme || (matchMedia('(prefers-color-scheme: light)').matches ? 'light' : 'dark');
}
function themeToggle(route) {
  const label = () => `Tema: ${THEMES.find(([k]) => k === currentTheme())[1]}`;
  const text = h('span', {}, label());
  return h('a', { href: '#/' + route, 'aria-live': 'polite', onclick: (e) => {
    e.preventDefault();
    const i = THEMES.findIndex(([k]) => k === currentTheme());
    document.documentElement.dataset.theme = THEMES[(i + 1) % THEMES.length][0];
    save('gp.theme', document.documentElement.dataset.theme);
    text.textContent = label();
  } }, icon('theme'), text);
}

async function render() {
  S.timers.forEach((t) => clearInterval(t));
  S.timers = [];
  const app = document.getElementById('app');
  if (!S.key) {
    app.replaceChildren(loginView());
    return;
  }
  const route = (location.hash.replace(/^#\//, '') || 'overview').split('?')[0];
  const view = views[route] || views.overview;
  const side = h('nav', { class: 'side', 'aria-label': 'Seções' }, brand(),
    nav.map(([group, items]) => [h('div', { class: 'group' }, group),
      items.map(([id, label]) => h('a', { href: '#/' + id, 'aria-current': id === route ? 'page' : null }, icon(id), label))]),
    h('div', { class: 'group' }, 'Conta'),
    themeToggle(route),
    h('a', { href: '#/', onclick: (e) => {
      e.preventDefault();
      S.key = '';
      S.signer = null;
      render();
    } }, icon('logout'), 'Sair'));
  const title = nav.flatMap(([, items]) => items).find(([id]) => id === route)?.[1] || 'Visão geral';
  const main = h('main', { id: 'main', tabindex: '-1' },
    h('header', { class: 'top' }, h('button', { class: 'menu-toggle', type: 'button', 'aria-label': 'Menu', onclick: () => side.classList.toggle('open') }, icon('menu')), h('h1', {}, title),
      h('div', { class: 'who' }, S.env === 'sandbox' ? badge('sandbox', 'warn') : null,
        S.merchant ? h('a', { class: 'button', href: '#/merchants' }, S.merchant.trade_name) : h('a', { class: 'button primary', href: '#/merchants' }, 'Escolher lojista'))),
    h('div', { id: 'flash' }, banner()), h('p', { class: 'loading' }, 'Carregando…'));
  app.replaceChildren(h('div', { class: 'shell' }, side, main));
  try {
    const content = await view();
    main.lastChild.replaceWith(h('div', { class: 'stack' }, content));
  } catch (e) {
    if (!(e instanceof ApiError)) throw e;
    const [t, d] = explain(e);
    main.lastChild.replaceWith(h('div', { class: 'banner error', role: 'alert' }, h('strong', {}, t), ' ', d));
    if (e.status === 401) S.key = '';
  }
  side.classList.remove('open');
}

const theme = load('gp.theme', null);
if (theme) document.documentElement.dataset.theme = theme;
addEventListener('hashchange', render);
render();
