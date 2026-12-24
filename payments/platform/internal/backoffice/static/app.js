// goonersPAY back-office: the operator commands in a browser (integration/operations-runbook.md).
// The operator signs in at the company's SSO through the server; the session is a cookie this
// page cannot read (HttpOnly), and a 401 brings the sign-in back. Every change asks for a
// reason, kept in the audit trail with the operator's verified e-mail, as the commands do.
// Calm errors say what happened and what to do next (docs/06).
import { icon } from './icons.js';
import * as dispute from './evidence.js';
import { phoneState, standingEnd, standingRun, standingWords } from './format.js';

// ---------------------------------------------------------------- state and API

const S = { me: null, tenants: [], tenant: load('gp.ops.tenant', ''), flash: null };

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
    /* private mode: the back-office still works, it just forgets */
  }
}

class ApiError extends Error {
  constructor(status, body) {
    super((body && (body.detail || body.title)) || `HTTP ${status}`);
    this.status = status;
    this.body = body;
  }
}

async function api(method, path, body) {
  const headers = { Accept: 'application/json' };
  if (body !== undefined) headers['Content-Type'] = 'application/json';
  let r;
  try {
    r = await fetch('/ops/api/' + path, { method, headers, credentials: 'same-origin', body: body === undefined ? undefined : JSON.stringify(body) });
  } catch {
    throw new ApiError(0, { title: 'Sem conexão' });
  }
  const text = await r.text();
  let data = null;
  try {
    data = text ? JSON.parse(text) : null;
  } catch {
    data = { detail: text };
  }
  if (r.status === 401) S.me = null;
  if (!r.ok) throw new ApiError(r.status, data);
  return data;
}

const tenantPath = (rest) => `tenants/${encodeURIComponent(S.tenant)}/${rest}`;

/** What happened, and what to do next. */
function explain(e) {
  const d = (e.body && e.body.detail) || e.message || '';
  switch (e.status) {
    case 0: return ['Sem conexão com a plataforma.', 'Nada foi alterado. Confira a rede e tente de novo.'];
    case 401: return ['A sessão terminou.', 'Nada foi alterado. Entre de novo pelo SSO.'];
    case 403: return ['Pedido recusado.', d];
    // Every 404 here is an identifier this partner does not have; the server's words add nothing.
    case 404: return ['Não encontrado.', 'Nada foi alterado. Confira o identificador e o parceiro escolhido.'];
    case 409:
      if (/ sig_\w+ was registered before/.test(d)) return ['Esta chave já foi registrada.', 'Nada foi alterado. Uma chave revogada não volta: o parceiro cria outro par e manda a pública nova.'];
      if (/ the merchant still has /.test(d)) return ['O lojista ainda tem algo aqui.', `Nada foi alterado. Antes de encerrar, falta resolver: ${d.split(' the merchant still has ')[1].split('; ').map(stillWords).join('; ')}.`];
      return ['Não foi possível agora.', d];
    case 422:
      if (/ the public key: this is a private key/.test(d)) return ['Esta é a chave privada.', 'Nada foi registrado. Ela não pode sair do parceiro: peça que ele crie outro par e mande só a pública.'];
      if (/ the public key: /.test(d)) return ['Isto não é uma chave pública que a plataforma aceite.', 'Nada foi registrado. Ela começa com -----BEGIN PUBLIC KEY----- e é Ed25519 ou ECDSA P-256.'];
      return ['Algo no pedido não confere.', d];
    case 503: return ['Um serviço de que a plataforma precisa não respondeu.', 'Nada foi alterado. ' + d];
    default: return ['A plataforma não concluiu o pedido.', `Nada foi alterado. ${d} (HTTP ${e.status})`];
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
let uid = 0;
const input = (props) => h('input', { id: 'f' + ++uid, ...props });
const select = (options, props) => h('select', { id: 'f' + ++uid, ...props }, options.map(([v, l]) => h('option', { value: v }, l)));
const field = (label, control) => h('div', {}, h('label', { for: control.id }, label), control);
const kv = (pairs) => h('dl', { class: 'kv' }, pairs.filter(([, v]) => v !== undefined && v !== null && v !== '' && !(Array.isArray(v) && !v.length))
  .map(([k, v]) => [h('dt', {}, k), h('dd', {}, v)]));
const badge = (text, tone) => h('span', { class: 'badge ' + (tone || '') }, text);
const mono = (text) => h('span', { class: 'mono' }, text);
const muted = (...text) => h('p', { class: 'muted' }, ...text);
// On a phone a table turns into one block per row, each cell under its column's name (ops.css).
function stacked(table) {
  if (!table || !table.tHead) return table;
  table.classList.add('stacked');
  const names = [...table.tHead.rows[0].cells].map((c) => c.textContent.trim());
  for (const body of table.tBodies) for (const r of body.rows) [...r.cells].forEach((c, i) => { if (names[i] && !c.hasAttribute('colspan')) c.dataset.label = names[i]; });
  return table;
}
const pct = (bps) => `${((bps || 0) / 100).toLocaleString('pt-BR', { maximumFractionDigits: 2 })}%`;
const when = (iso) => (iso ? new Date(iso).toLocaleString('pt-BR', { timeZone: 'America/Sao_Paulo' }) : '');
// What keeps a merchant from being closed (payments.StillHere), each as "what: how many".
const stillHere = {
  'payments under way': 'vendas em andamento', 'crypto received and not settled': 'pagamentos em cripto ainda não liquidados', 'refunds under way': 'estornos em andamento',
  'Pix on their way back': 'devoluções de Pix em andamento', 'payouts under way': 'saques em andamento', 'conversions under way': 'conversões em andamento',
  'crypto withdrawals and payments abroad under way': 'saques de cripto e pagamentos ao exterior em andamento', 'orders at B3 not settled': 'ordens na B3 ainda não liquidadas',
  'open disputes': 'contestações abertas',
};
const stillAccount = { merchant_wallet: 'na carteira', merchant_payable: 'a receber', merchant_reserve: 'na reserva' };
function stillWords(item) {
  const [, what, n] = /^(.*): (-?\d+)/.exec(item) || [null, item, ''];
  const account = /^in the account liability\.(\w+)\.\w+(?:\.(\w+))?$/.exec(what), share = /^shares of (\w+)$/.exec(what);
  if (account) return stillAccount[account[1]] ? `${brl(Number(n))} ${stillAccount[account[1]]}` : `saldo em ${account[2]}`;
  return share ? `${n} ${share[1]} na B3` : `${stillHere[what] || what}: ${n}`;
}

const brl = (c) => new Intl.NumberFormat('pt-BR', { style: 'currency', currency: 'BRL' }).format((c || 0) / 100);
const merchantLink = (id) => (id ? h('a', { href: `#/merchant/${encodeURIComponent(id)}` }, id) : '');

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
    return r ?? true;
  } catch (e) {
    if (!(e instanceof ApiError)) throw e;
    if (e.status === 401) return render();
    const [t, d] = explain(e);
    flash('error', t, d);
    return undefined;
  } finally {
    if (btn) btn.disabled = false;
  }
}

/** A reason field: every change asks why, and the answer goes to the audit trail. */
function reasonField(label = 'Motivo (fica na trilha de auditoria)', placeholder = 'o que você verificou e por quê') {
  const el = input({ placeholder, maxlength: '2000', autocomplete: 'off' });
  return { el, field: field(label, el), value: () => el.value.trim() };
}
function needReason(r) {
  if (r.value()) return true;
  flash('error', 'Falta o motivo.', 'Toda mudança pede um motivo, guardado na trilha de auditoria com o seu e-mail.');
  r.el.focus();
  return false;
}

function pager(next, more) {
  return more ? h('div', { class: 'actions' }, h('button', { type: 'button', onclick: (e) => next(e.target) }, 'Carregar mais')) : null;
}

/** Draws the screen again with what changed, then says what happened. */
async function rerender(title, detail) {
  await render();
  flash('success', title, detail || '');
}

// ---------------------------------------------------------------- words

const merchantStatus = {
  kyb_in_review: ['KYB em análise', 'warn'], action_required: ['Aguardando o parceiro', 'warn'], active: ['Ativo', 'ok'],
  restricted: ['Restrito', 'bad'], closed: ['Encerrado', ''],
};
// The automatic check's result, apart from the merchant's status (which stays kyb_in_review until a person decides).
const kybOutcome = { approved: ['Sem apontamentos', 'ok'], review: ['Com apontamentos', 'warn'], rejected: ['Recusado na verificação', 'bad'] };
const kybFinding = {
  high_risk_mcc: 'Atividade (MCC) de alto risco', identity_check_required: 'Pessoa física: identidade e prova de vida a verificar',
  registration_suspended: 'CNPJ suspenso na Receita Federal', registration_inactive: 'CNPJ baixado, inapto ou nulo',
  legal_name_mismatch: 'A razão social declarada não é a do registro', city_mismatch: 'A cidade declarada não é a do registro',
  recently_opened: 'Empresa aberta há menos de 180 dias', representative_not_registered: 'Representante fora do quadro societário',
  not_registered: 'CNPJ fora do registro aberto: número errado ou empresa nova', names_not_screened: 'Nomes não verificados em listas de sanções',
  sanctions_screening: 'Nome em lista de sanções', possible_sanctions_match: 'Nome parecido com um de lista de sanções',
};
const companyStatus = { active: 'Ativa', suspended: 'Suspensa', unfit: 'Inapta', closed: 'Baixada', null: 'Nula' };
// Where a merchant may go, and what the button says (runbook §4.1–§4.3).
const transition = {
  kyb_in_review: { active: ['Aprovar o KYB e ativar', 'primary'], closed: ['Recusar o KYB e encerrar', 'danger'] },
  active: { restricted: ['Restringir', 'danger'], closed: ['Encerrar', 'danger'] },
  restricted: { active: ['Reativar', 'primary'], closed: ['Encerrar', 'danger'] },
};
const transitionDone = { active: 'Lojista ativo: já pode vender.', restricted: 'Lojista restrito: novas vendas e saques param; o saldo fica retido.', closed: 'Lojista encerrado; os terminais foram revogados.' };

// Why a merchant is advanced less than its plan allows (docs/07 §1.4), and what to look at.
const lowerReason = {
  dispute_ratio: ['Disputas perto do limite da bandeira', 'Veja as disputas do mês: um produto com defeito se resolve com reembolsos; um padrão pede restrição.'],
  fraud_spike: ['Aumento repentino de fraude confirmada', 'Veja os cartões e os terminais das vendas contestadas antes de liberar.'],
  ticket_shift: ['A venda típica mudou de valor', 'Pergunte ao lojista o que passou a vender; confira se o MCC ainda serve.'],
  journal_fork: ['Um terminal assinou dois históricos', 'O terminal foi revogado. Descubra se houve cópia da chave, um backup restaurado ou uma falha do aparelho (runbook §4.14).'],
  kyb_change: ['O cadastro na Receita Federal mudou', 'Compare com o cadastro: novos sócios pedem uma nova verificação de KYB.'],
};
const lowerDetail = (r) => {
  const d = r.detail || {};
  switch (r.reason) {
    case 'dispute_ratio': return `${d.disputes} disputas em ${d.sales} vendas (${pct(d.ratio_bps)}; o programa ${programme[d.programme] || d.programme} começa em ${pct(d.threshold_bps)})`;
    case 'fraud_spike': return `${d.last_7_days} fraudes em 7 dias, ${d.previous_28_days} nos 28 anteriores`;
    case 'ticket_shift': return `mediana de ${brl(d.median_last_7_days)} em 7 dias; antes, ${brl(d.median_30_days_before)}`;
    case 'journal_fork': return `aparelho ${d.device_id}`;
    case 'kyb_change': return Object.entries(d).map(([k, v]) => `${{ status: 'situação', legal_name: 'razão social', cnae: 'atividade', partners: 'sócios' }[k] || k}: ${v.from || '—'} → ${v.to || '—'}`).join('; ');
    default: return '';
  }
};
// Replacing a root key (docs/03 §4.4, runbook §4.15): two operators, one enrollment code.
const rebindCause = { lost: 'Perdida', compromised: 'Comprometida' };
const rebindStatus = { requested: ['Aguardando outro operador', 'warn'], approved: ['Aprovada: falta o aparelho novo', 'info'], completed: ['Concluída', 'ok'], rejected: ['Recusada', ''] };
const frozenWhy = { root_key_compromised: 'chave raiz comprometida', root_key_changed: 'chave raiz trocada', device_stopped: 'um aparelho da loja parou outro, e o dono ainda não confirmou' };
// The kill switch (docs/05 §2.4, runbook §4.16).
const blockEffect = { no_card: ['Sem cartão', 'warn'], update: ['Precisa atualizar', 'bad'] };
const product = (c) => ({ android: 'App Android', ios: 'App iPhone', '': 'Não informou' }[c] ?? `Leitor ${c}`);
const versionRange = (b) => (b.from && b.to ? (b.from === b.to ? `versão ${b.to}` : `versões ${b.from} a ${b.to}`) : b.to ? `até a versão ${b.to}` : b.from ? `da versão ${b.from} em diante` : 'todas as versões');
const phones = (n) => (n === 1 ? '1 aparelho' : `${n} aparelhos`);
const programme = { visa_vamp: 'Visa VAMP', mastercard_ecm: 'Mastercard ECM', elo: 'Elo' };
const watchLevel = { ok: ['Dentro', 'ok'], watch: ['Perto do limite', 'warn'], over: ['Acima do limite', 'bad'] };
const caseKind = { deposit_screening: 'Depósito retido', travel_rule: 'Regra de viagem', merchant_kyb: 'KYB de lojista' };
const caseReason = {
  sanctions_hit: 'Nome ou endereço em lista de sanções', screening_failed: 'Verificação de sanções não concluída',
  originator_missing: 'Depósito sem dados de quem enviou', beneficiary_mismatch: 'Beneficiário informado não é o lojista',
  name_match: 'Nome parecido com um de lista de sanções',
};
const caseHint = {
  sanctions_hit: 'Confira a correspondência com a entrada da lista. Se confirmada, bloqueie: o valor fica indisponível, não é devolvido, e a comunicação ao MJSP e ao COAF segue o runbook §4.12.',
  screening_failed: 'A verificação não respondeu. A plataforma tenta de novo a cada 10 minutos; libere à mão só depois de verificar os remetentes, e diga como na nota.',
  originator_missing: 'Pergunte ao lojista quem pagou, ou registre por que não é preciso.',
  beneficiary_mismatch: 'A instituição de origem informou outro beneficiário. Confirme com o lojista antes de encerrar.',
  name_match: 'Homônimos são comuns: compare documento, data e local de nascimento e país com a entrada da lista. Liberar ou encerrar libera esse nome para essa entrada neste parceiro; uma correspondência exata nunca é liberada.',
  // A merchant's KYB holds nothing: a confirmed match is a refused merchant, not a frozen deposit.
  kyb_sanctions_hit: 'Confira a correspondência com a entrada da lista. Se confirmada, recuse o KYB do lojista e decida se cabe uma comunicação ao COAF (runbook §4.1, §4.11). Encerre o caso dizendo o que você comparou e concluiu.',
};
const caseStatus = { open: ['Aberto', 'warn'], released: ['Liberado', 'ok'], blocked: ['Bloqueado', 'bad'], closed: ['Encerrado', ''] };

const riskAction = { allow_hold: 'Venda aprovada com o dinheiro retido', step_up_hold: 'Senha pedida e dinheiro retido', decline_freeze: 'Venda recusada e terminal congelado' };
const riskStatus = { open: ['Aberta', 'warn'], released: ['Liberada', 'ok'], fraud: ['Fraude', 'bad'] };
const level = { low: ['baixo', 'ok'], medium: ['médio', 'warn'], high: ['alto', 'bad'] };
const reconKind = {
  unmatched_sale: 'Venda liquidada sem aprovação', settled_after_reversal: 'Liquidada depois do desfazimento', duplicate_settlement: 'Liquidação em dobro',
  amount_mismatch: 'Valor diferente', brand_mismatch: 'Bandeira diferente', inconsistent_line: 'Linha incoerente', unmatched_refund: 'Estorno não enviado por nós',
  unmatched_chargeback: 'Chargeback sem aviso', unexpected_reversal: 'Reversão inesperada', unsettled_capture: 'Captura sem liquidação',
  unidentified_pix: 'Pix sem dono conhecido', not_at_psp: 'Pix que o PSP não lista', replay_failed: 'Reprocessamento falhou',
  pix_not_returned: 'Pix fora de hora que o banco não devolveu',
  custody_mismatch: 'Custódia diferente do razão', unapplied_crypto_deposit: 'Depósito cripto sem cobrança', unapplied_fx_credit: 'Crédito do exterior sem lojista', custody_unreadable: 'Saldos ilegíveis na corretora ou no banco no exterior',
};
const reconRun = { card_settlement: 'Liquidação de cartões', pix_daily: 'Pix do dia', custody: 'Custódia' };

function tenantName(id) {
  if (!id) return 'Todos os parceiros';
  if (S.me && id === S.me.platform_tenant) return 'Plataforma (operações próprias)';
  const t = S.tenants.find((x) => x.tenant_id === id);
  return `Parceiro ${id.slice(0, 8)}…` + (t ? ` · ${t.merchants} ${t.merchants === 1 ? 'lojista' : 'lojistas'}` : '');
}

// ---------------------------------------------------------------- views

const views = {};
const nav = [
  ['Trabalho', [['queue', 'Fila de trabalho', 'overview'], ['merchants', 'Lojistas e KYB', 'merchants'], ['compliance', 'Compliance', 'compliance'],
    ['disputes', 'Contestações', 'disputes'], ['risk', 'Revisões de fraude', 'risk'], ['recon', 'Conciliação', 'payments']]],
  ['Acesso', [['access', 'Chaves e terminais', 'devices'], ['versions', 'Versões do app', 'settings']]],
  ['Controle', [['audit', 'Trilha de auditoria', 'statements']]],
];
const perTenant = new Set(['merchants', 'merchant', 'compliance', 'disputes', 'dispute', 'risk', 'recon', 'access']);
// A screen of one thing, under the list it belongs to: its place in the menu, and its title.
const detailOf = { merchant: ['merchants', 'Lojista'], dispute: ['disputes', 'Contestação'] };

views.queue = async () => {
  const total = (k) => S.tenants.reduce((n, t) => n + t[k], 0);
  const kpi = (label, n, lead) => h('div', { class: 'kpi' + (lead ? ' lead' : '') }, h('div', { class: 'label' }, label), h('div', { class: 'value' }, n));
  const cell = (t, k, view) => h('td', { class: 'num' }, t[k] ? h('a', { class: 'count', href: `#/${view}?t=${t.tenant_id}` }, t[k]) : h('span', { class: 'count zero' }, '0'));
  return [
    card('Esperando uma decisão',
      h('div', { class: 'kpis' }, kpi('KYB em análise', total('kyb_in_review'), true), kpi('Casos de compliance', total('open_cases')),
        kpi('Defesas a enviar', total('disputes_to_file')), kpi('Contestações sem defesa', total('disputes_unanswered')), kpi('Revisões de fraude', total('open_risk_reviews')), kpi('Níveis de risco reduzidos', total('open_downgrades')), kpi('Exceções de conciliação', total('open_recon_exceptions')), kpi('Trocas de chave raiz', total('open_root_rebinds')))),
    card('Por parceiro', muted('Cada número leva à tela que resolve. A plataforma guarda os depósitos que nenhuma cobrança reconhece e a conciliação de custódia.'),
      h('div', { class: 'table-wrap' }, h('table', {},
        h('thead', {}, h('tr', {}, h('th', {}, 'Parceiro'), h('th', { class: 'num' }, 'KYB'), h('th', { class: 'num' }, 'Compliance'), h('th', { class: 'num' }, 'Defesas a enviar'), h('th', { class: 'num' }, 'Sem defesa'), h('th', { class: 'num' }, 'Fraude'), h('th', { class: 'num' }, 'Nível reduzido'), h('th', { class: 'num' }, 'Conciliação'), h('th', { class: 'num' }, 'Chave raiz'))),
        h('tbody', {}, S.tenants.map((t) => h('tr', {}, h('td', {}, h('a', { href: `#/merchants?t=${t.tenant_id}` }, tenantName(t.tenant_id)), h('br'), mono(t.tenant_id)),
          cell(t, 'kyb_in_review', 'merchants'), cell(t, 'open_cases', 'compliance'), cell(t, 'disputes_to_file', 'disputes/to_file'), cell(t, 'disputes_unanswered', 'disputes/unanswered'), cell(t, 'open_risk_reviews', 'risk'), cell(t, 'open_downgrades', 'risk'), cell(t, 'open_recon_exceptions', 'recon'), cell(t, 'open_root_rebinds', 'access'))))))),
  ];
};

views.merchants = async () => {
  const status = select([['kyb_in_review', 'Em análise de KYB'], ['action_required', 'Aguardando o parceiro'], ['active', 'Ativos'], ['restricted', 'Restritos'], ['closed', 'Encerrados'], ['', 'Todos']]);
  status.value = load('gp.ops.merchants', 'kyb_in_review');
  const list = h('div');
  let after = '';
  const more = h('div');
  const fetchPage = async (btn) => {
    const l = await act(btn, () => api('GET', tenantPath(`merchants?status=${status.value}${after ? '&starting_after=' + after : ''}`)));
    if (!l) return;
    if (!after && !l.data.length) list.replaceChildren(muted('Nenhum lojista aqui.'));
    list.append(...l.data.map((m) => {
      const [s, tone] = merchantStatus[m.status] || [m.status, ''];
      const k = m.kyb && kybOutcome[m.kyb.outcome];
      return h('div', { class: 'list-item' }, h('div', { class: 'what' }, h('a', { href: `#/merchant/${encodeURIComponent(m.id)}` }, m.trade_name), h('div', { class: 'muted small' }, `${m.legal_name} · ${m.city} · MCC ${m.mcc}`)),
        h('div', {}, badge(s, tone), ' ', k ? badge(k[0], k[1]) : null), h('div', { class: 'muted small' }, when(m.created_at)));
    }));
    after = l.data.length ? l.data[l.data.length - 1].id : after;
    more.replaceChildren(pager(fetchPage, l.has_more) || '');
  };
  status.addEventListener('change', () => {
    save('gp.ops.merchants', status.value);
    after = '';
    list.replaceChildren();
    fetchPage();
  });
  await fetchPage();
  // Who complains about a payment page knows its address and nothing else.
  const address = input({ type: 'text', autocomplete: 'off', placeholder: 'https://…/l/cafe-aurora/…' });
  const find = async (e) => {
    e.preventDefault();
    const name = publicNameIn(address.value);
    const n = await act(e.submitter, () => api('GET', `public-names/${encodeURIComponent(name)}`));
    if (n) location.hash = `#/merchant/${encodeURIComponent(n.merchant_id)}?t=${n.tenant_id}`;
  };
  return [card('Lojistas', muted('Em produção, todo lojista novo espera aqui até o KYB: a Receita Federal, os representantes e as listas de sanções (runbook §4.1).'),
    field('Mostrar', status), list, more),
  card('De quem é este link de pagamento?', muted('Alguém reclamou de uma página: cole o endereço dela, ou só o nome da loja que aparece nele (runbook §4.22).'),
    h('form', { class: 'decision', onsubmit: find }, field('Endereço ou nome', address), h('div', { class: 'actions' }, h('button', { type: 'submit' }, 'Achar a loja'))))];
};

/** The shop's name in the address of a payment page, which may also be typed alone. */
function publicNameIn(text) {
  const t = text.trim();
  const m = /\/l\/([^/?#]+)/.exec(t);
  return (m ? m[1] : t).toLowerCase();
}

views.merchant = async (id) => {
  const d = await api('GET', tenantPath(`merchants/${encodeURIComponent(id)}`));
  const m = d.merchant;
  const [s, tone] = merchantStatus[m.status] || [m.status, ''];
  const back = h('a', { class: 'back', href: '#/merchants' }, '← Lojistas');
  const out = [back, card(m.trade_name, kv([['Lojista', mono(m.id)], ['Razão social', m.legal_name], ['Cidade', m.city], ['MCC', m.mcc], ['Situação', badge(s, tone)],
    ['Motivo', m.status_reason], ['Cadastro', when(m.created_at)]]))];

  const k = d.kyb;
  if (!k) {
    out.push(card('KYB', muted(m.status === 'kyb_in_review' ? 'Ainda sem resultado: a verificação roda em até um minuto depois do cadastro, e de novo a cada dez minutos se o registro não responder.' : 'Este lojista não passou pela verificação de KYB.')));
  } else {
    const [o, otone] = kybOutcome[k.outcome] || [k.outcome, ''];
    const c = k.company;
    out.push(card('KYB', h('p', {}, badge(o, otone), ' ', h('span', { class: 'muted' }, `verificado em ${when(k.checked_at)}${k.registry ? ' · ' + k.registry : ''}`)),
      k.findings && k.findings.length ? h('ul', { class: 'findings' }, k.findings.map((f) => h('li', {}, badge(f.public ? 'parceiro vê' : 'interno', f.public ? '' : 'info'),
        h('div', {}, h('strong', {}, kybFinding[f.code] || f.code), h('div', { class: 'muted small' }, f.detail))))) : muted('Nenhum apontamento: registro, representantes e nomes conferem.'),
      c ? [h('h3', {}, 'Na Receita Federal'), kv([['CNPJ', mono(c.cnpj)], ['Razão social', c.legal_name], ['Nome fantasia', c.trade_name],
        ['Situação', `${companyStatus[c.status] || c.status}${c.status_since ? ' desde ' + c.status_since : ''}`], ['Abertura', c.opened],
        ['Atividade', c.cnae ? `${c.cnae}${c.cnae_description ? ' · ' + c.cnae_description : ''}` : ''], ['Natureza jurídica', c.legal_nature],
        ['Cidade', c.city ? `${c.city}${c.state ? '/' + c.state : ''}` : ''], ['MEI', c.mei ? 'sim' : '']]),
      c.partners && c.partners.length ? h('div', { class: 'table-wrap' }, h('table', {}, h('thead', {}, h('tr', {}, h('th', {}, 'Sócio ou administrador'), h('th', {}, 'Documento'), h('th', {}, 'Qualificação'))),
        h('tbody', {}, c.partners.map((p) => h('tr', {}, h('td', {}, p.name), h('td', { class: 'mono' }, p.document || ''), h('td', {}, p.role || '')))))) : null] : null));
  }

  const rk = d.risk;
  if (rk) {
    const tierPick = select(['A', 'B', 'C', 'D'].map((x) => [x, `Nível ${x}`]));
    tierPick.value = rk.plan_tier;
    const why = reasonField();
    const clear = (x) => {
      const note = reasonField('Nota (obrigatória)', 'o que você verificou');
      const [label, hint] = lowerReason[x.reason] || [x.reason, ''];
      return h('li', {}, badge('−1 nível', 'warn'), h('div', {}, h('strong', {}, label), h('div', { class: 'small' }, lowerDetail(x)), h('div', { class: 'muted small' }, `${hint} Desde ${when(x.since)}.`),
        h('div', { class: 'decision' }, note.field, h('div', { class: 'actions' }, h('button', { type: 'button', onclick: async (e) => {
          if (!needReason(note)) return;
          if (await act(e.target, () => api('POST', tenantPath(`merchants/${encodeURIComponent(m.id)}/downgrades/${x.reason}/clear`), { note: note.value() }))) rerender('Motivo encerrado.', 'Só um fato novo o abre de novo.');
        } }, 'Resolvido: devolver o nível')))));
    };
    out.push(card('Risco e antecipações', h('p', {}, badge(`Nível ${rk.risk_tier}`, rk.reasons.length ? 'warn' : 'ok'), ' ', h('span', { class: 'muted' }, rk.reasons.length ? `o plano é nível ${rk.plan_tier}` : 'o do plano')),
      kv([['Vendas em 30 dias', brl(rk.volume_30d)], ['Limite de antecipação', brl(rk.exposure_limit)], ['Em uso', brl(rk.exposure)], ['Reserva por antecipação', rk.reserve_bps ? pct(rk.reserve_bps) : ''],
        ['Em reserva', rk.reserved ? brl(rk.reserved) : ''], ['Volta à carteira', rk.reserved_by_date.map((x) => `${x.date.split('-').reverse().join('/')}: ${brl(x.amount)}`).join(' · ')], ['O lojista deve', rk.owed ? brl(rk.owed) : '']]),
      rk.reasons.length ? h('ul', { class: 'findings' }, rk.reasons.map(clear)) : null,
      rk.monitoring.length ? [h('h3', {}, 'Programas das bandeiras'), h('div', { class: 'table-wrap' }, h('table', {}, h('thead', {}, h('tr', {}, h('th', {}, 'Programa'), h('th', { class: 'num' }, 'Disputas'), h('th', { class: 'num' }, 'Vendas'), h('th', { class: 'num' }, 'Taxa'), h('th', {}, ''))),
        h('tbody', {}, rk.monitoring.map((x) => h('tr', {}, h('td', {}, programme[x.programme] || x.programme, h('div', { class: 'muted small' }, x.day.split('-').reverse().join('/'))), h('td', { class: 'num' }, x.disputes), h('td', { class: 'num' }, x.sales),
          h('td', { class: 'num' }, `${pct(x.ratio_bps)} de ${pct(x.threshold_bps)}`), h('td', {}, badge(...(watchLevel[x.level] || [x.level, ''])))))))) ] : null,
      m.status === 'active' || m.status === 'restricted' ? h('div', { class: 'decision' }, field('Nível do plano', tierPick), why.field, h('div', { class: 'actions' }, h('button', { type: 'button', onclick: async (e) => {
        if (!needReason(why)) return;
        if (await act(e.target, () => api('POST', tenantPath(`merchants/${encodeURIComponent(m.id)}/tier`), { tier: tierPick.value, reason: why.value() }))) rerender(`Plano no nível ${tierPick.value}.`, 'Vale para as próximas vendas e saques.');
      } }, 'Mudar o nível do plano'))) : null));
  }

  if (d.payout_schedule) out.push(standingCard(d.payout_schedule));
  if (d.public_names && d.public_names.length) out.push(namesCard(m, d.public_names));
  if (d.root) out.push(rootCard(m, d.root));

  const next = d.next_statuses || [];
  if (next.length || m.status === 'kyb_in_review') {
    const why = reasonField();
    const buttons = next.map((to) => {
      const [label, cls] = (transition[m.status] || {})[to] || [to, ''];
      return h('button', { type: 'button', class: cls, onclick: async (e) => {
        if (!needReason(why)) return;
        if (to !== 'active' && !confirm(`${label}: ${m.trade_name}?`)) return;
        if (await act(e.target, () => api('POST', tenantPath(`merchants/${encodeURIComponent(m.id)}/status`), { status: to, reason: why.value() }))) rerender(transitionDone[to]);
      } }, label);
    });
    if (m.status === 'kyb_in_review') {
      buttons.push(h('button', { type: 'button', onclick: async (e) => {
        if (!needReason(why)) return;
        await act(e.target, () => api('POST', tenantPath(`merchants/${encodeURIComponent(m.id)}/kyb-recheck`), { reason: why.value() }), 'Verificação pedida: roda de novo em até um minuto.');
      } }, 'Verificar de novo'));
    }
    out.push(card('Decidir', m.status === 'kyb_in_review'
      ? muted('Aprove só depois de resolver cada apontamento e os ', h('a', { href: '#/compliance' }, 'casos de compliance'), ' do lojista. O parceiro recebe merchant.kyb.approved ou merchant.kyb.rejected.')
      : muted('Restringir suspende as vendas e os saques e retém o saldo; encerrar é definitivo e só é possível quando nada mais resta aqui: saldo, cripto, moeda estrangeira, ações, contestação aberta ou algo em andamento (runbook §4.2, §4.3).'),
    h('div', { class: 'decision' }, why.field, h('div', { class: 'actions' }, buttons))));
  }
  return out;
};

/** The merchant's standing payout, for who calls because they did not set it up (runbook §4.4, §4.5). */
function standingCard(p) {
  const words = standingWords(p);
  const active = p.status === 'active';
  const why = reasonField('Motivo para parar (fica na trilha de auditoria)', 'o dono ligou do número do cadastro e não conhece a chave Pix');
  return card('Saque programado', h('p', {}, badge(...(active ? ['Ativo', 'ok'] : ['Encerrado', ''])), ' ', words[0].toUpperCase() + words.slice(1) + '.'),
    !active && standingEnd(p) ? h('p', {}, standingEnd(p)) : null, p.last_run ? muted(standingRun(p.last_run, when)) : null,
    kv([['Próximo', p.next_payout_at && when(p.next_payout_at)], ['Programado por', mono(p.created_by)], ['Desde', when(p.created_at)], ['Encerrado em', p.ended_at && when(p.ended_at)], ['Identificador', mono(p.id)]]),
    active ? h('div', { class: 'decision' }, why.field, h('div', { class: 'actions' }, h('button', { type: 'button', class: 'danger', onclick: async (e) => {
      if (!needReason(why)) return;
      if (await act(e.target, () => api('POST', tenantPath(`payout-schedules/${encodeURIComponent(p.id)}/cancel`), { reason: why.value() }))) rerender('Saque programado parado.', 'O dinheiro fica no saldo do lojista, e ele recebe um aviso.');
    } }, 'Parar'))) : null);
}

/** The names in the addresses of a merchant's payment pages. One that passes for somebody else is taken away. */
function namesCard(m, names) {
  const why = reasonField('Motivo para retirar um nome (fica na trilha de auditoria)', 'de quem é o nome, quem reclamou e como você confirmou');
  const withdraw = (n) => async (e) => {
    if (!needReason(why)) return;
    if (!confirm(`Retirar o nome ${n.name} de ${m.trade_name}? Todo endereço com ele para na mesma hora, também os impressos, e ninguém o recebe de novo.`)) return;
    if (await act(e.target, () => api('POST', `public-names/${encodeURIComponent(n.name)}/withdraw`, { reason: why.value() }))) rerender('Nome retirado.', n.replaced_at ? 'Os endereços com ele não abrem mais.' : 'Os endereços com ele não abrem mais. Os links da loja seguem com um nome neutro, e ela pode escolher outro.');
  };
  const state = (n) => (n.withdrawn_at ? badge('Retirado', 'warn') : n.replaced_at ? badge('Anterior, ainda abre', '') : badge('Atual', 'ok'));
  return card('Nome público', muted('Começa o endereço dos links de pagamento da loja. Um nome nunca passa para outra loja. Retire o que se passa por outra pessoa ou empresa (runbook §4.22).'),
    h('div', { class: 'table-wrap' }, h('table', {}, h('thead', {}, h('tr', {}, h('th', {}, 'Nome'), h('th', {}, 'Situação'), h('th', {}, 'Desde'), h('th', {}, ''))),
      h('tbody', {}, names.map((n) => h('tr', {}, h('td', { class: 'mono' }, n.name), h('td', {}, state(n)), h('td', { class: 'muted small' }, when(n.since)),
        h('td', {}, n.withdrawn_at ? null : h('button', { type: 'button', class: 'danger', onclick: withdraw(n) }, 'Retirar'))))))),
    names.some((n) => !n.withdrawn_at) ? why.field : null);
}

/** A merchant's root key: the phones it authorizes, and replacing it when it is lost or stolen. */
function rootCard(m, root) {
  const at = tenantPath(`merchants/${encodeURIComponent(m.id)}/root-rebinds`);
  const open = root.rebinds.find((r) => r.status === 'requested' || r.status === 'approved');
  const f = root.payouts_frozen;
  // A lost or stolen phone: stopped by its ID, whoever holds the root key (runbook §4.4).
  const why = reasonField('Motivo para parar um aparelho (fica na trilha de auditoria)', 'perdido ou roubado: quem avisou, e como você confirmou que é da loja');
  const stop = (x) => async (e) => {
    if (!needReason(why)) return;
    if (!confirm(`Parar ${x.label || x.model || x.platform} (${x.id})? Ele deixa de vender, de estornar e de sacar na mesma hora.`)) return;
    if (await act(e.target, () => api('POST', tenantPath(`devices/${encodeURIComponent(x.id)}/revoke`), { reason: why.value() }))) rerender('Aparelho parado.', 'Ele não vende, não estorna e não saca mais. Se aparecer, o dono o adiciona de novo pelo app.');
  };
  const state = (x) => {
    const [word, tone, by] = phoneState(x);
    return [badge(word, tone), by ? h('div', { class: 'muted small' }, `${by}${x.revoked_at ? `, em ${when(x.revoked_at)}` : ''}`) : null];
  };
  const kids = [
    f ? h('p', {}, badge('Saídas de dinheiro paradas', 'bad'), ' ', h('span', { class: 'muted' }, `${frozenWhy[f.reason] || f.reason}${f.until ? `, até ${when(f.until)}` : ', até a decisão'}`)) : null,
    kv([['Chave raiz', root.npub ? mono(root.npub) : (open ? 'removida: a nova vem com o próximo aparelho' : 'nenhuma ainda: vem com o primeiro aparelho')]]),
    root.devices.some((x) => x.status === 'active') ? why.field : null,
    root.devices.length ? h('div', { class: 'table-wrap' }, h('table', {}, h('thead', {}, h('tr', {}, h('th', {}, 'Aparelho'), h('th', {}, 'Terminal'), h('th', {}, 'Cadastro'), h('th', {}, 'Último acesso'), h('th', {}, 'Estado'), h('th', {}, ''))),
      h('tbody', {}, root.devices.map((x) => h('tr', {}, h('td', {}, x.label || x.model || x.platform, h('div', { class: 'mono small muted' }, x.id), h('div', { class: 'mono small muted' }, x.device_npub)), h('td', { class: 'mono' }, x.terminal_id || ''),
        h('td', {}, when(x.created_at)), h('td', {}, x.last_seen_at ? when(x.last_seen_at) : 'nunca'), h('td', {}, state(x)),
        h('td', {}, x.status === 'active' ? h('button', { type: 'button', class: 'danger small', onclick: stop(x) }, 'Parar') : null)))))) : muted('Nenhum aparelho cadastrado.'),
  ];
  if (open) {
    kids.push(rebindCard(open));
  } else if (root.npub && m.status !== 'closed') {
    const cause = select([['lost', 'Perdida: ninguém mais a tem'], ['compromised', 'Comprometida: outra pessoa pode ter']]);
    const how = reasonField('Como o representante legal foi identificado de novo', 'prova de vida 8812, RG conferido, código no celular do cadastro');
    kids.push(h('div', { class: 'decision' }, h('h3', {}, 'Trocar a chave raiz'),
      muted('Quem troca a chave raiz passa a mandar nos aparelhos do lojista. Identifique o representante legal como no KYB; outro operador precisa aprovar (runbook §4.15). Se a chave foi comprometida, as saídas de dinheiro param já.'),
      field('O que aconteceu com a chave', cause), how.field, h('div', { class: 'actions' }, h('button', { type: 'button', class: 'danger', onclick: async (e) => {
        if (!needReason(how)) return;
        if (await act(e.target, () => api('POST', at, { cause: cause.value, verification: how.value() }))) {
          rerender('Troca pedida.', cause.value === 'compromised' ? 'As saídas de dinheiro pararam. Chame outro operador para decidir agora.' : 'Chame outro operador para decidir.');
        }
      } }, 'Pedir a troca'))));
  }
  const past = root.rebinds.filter((r) => r !== open);
  if (past.length) {
    kids.push(h('h3', {}, 'Trocas anteriores'), past.map((r) => h('div', { class: 'list-item' }, h('div', { class: 'what' }, badge(...(rebindStatus[r.status] || [r.status, ''])), ' ', `${rebindCause[r.cause] || r.cause} · pedida por ${r.requested_by}, decidida por ${r.decided_by}`,
      h('div', { class: 'muted small' }, r.decision_note)), h('div', { class: 'muted small' }, when(r.completed_at || r.decided_at)))));
  }
  return card('Chave raiz e aparelhos', kids);
}

/** A replacement in progress: the other operator's decision, then the code for the new phone. */
function rebindCard(r) {
  const path = tenantPath(`root-rebinds/${encodeURIComponent(r.id)}`);
  const mine = r.requested_by.toLowerCase() === S.me.email.toLowerCase();
  const facts = kv([['Troca', mono(r.id)], ['Motivo', rebindCause[r.cause] || r.cause], ['Identificação', r.verification], ['Pedida por', `${r.requested_by}, ${when(r.requested_at)}`],
    ['Aprovada por', r.decided_by ? `${r.decided_by}, ${when(r.decided_at)}` : ''], ['Nota', r.decision_note]]);
  const status = h('p', {}, badge(...(rebindStatus[r.status] || [r.status, ''])));
  if (r.status === 'approved') {
    const code = h('div', { 'aria-live': 'polite' });
    return h('div', { class: 'decision' }, h('h3', {}, 'Troca da chave raiz'), status, facts,
      muted('Entregue o código só ao representante que você identificou, nunca por e-mail ou por quem ligou. O app do aparelho novo cria a chave nova ao digitá-lo; um código novo cancela o anterior.'), code,
      h('div', { class: 'actions' }, h('button', { type: 'button', class: 'primary', onclick: async (e) => {
        const c = await act(e.target, () => api('POST', `${path}/code`, {}));
        if (c) code.replaceChildren(h('p', { class: 'code' }, c.code), muted(`Vale uma vez, até ${when(c.expires_at)}. Ele não aparece de novo.`));
      } }, 'Gerar o código do aparelho novo')));
  }
  const note = reasonField('Nota (obrigatória: o que você conferiu)', 'liguei para o número do KYB; o dono confirmou');
  const decide = (decision, title, detail) => async (e) => {
    if (!needReason(note)) return;
    if (decision === 'approve' && r.cause === 'compromised' && !confirm('Aprovar revoga agora todos os aparelhos do lojista, até ele cadastrar o novo. Continuar?')) return;
    if (await act(e.target, () => api('POST', `${path}/decision`, { decision, note: note.value() }))) rerender(title, detail);
  };
  return h('div', { class: 'decision' }, h('h3', {}, 'Troca da chave raiz'), status, facts,
    muted(mine ? 'Você pediu esta troca: outro operador precisa aprovar. Você pode retirá-la.'
      : r.cause === 'compromised' ? 'Aprovar remove a chave antiga e revoga todos os aparelhos. Recusar libera as saídas de dinheiro, salvo a espera de uma troca anterior.'
        : 'Aprovar deixa os aparelhos atuais vendendo até o novo listar os que ficam. Fale com o representante por um contato do KYB, não pelo que ele deu agora.'),
    note.field, h('div', { class: 'actions' },
      mine ? null : h('button', { type: 'button', class: 'danger', onclick: decide('approve', 'Troca aprovada.', 'Gere o código quando o representante estiver com o aparelho novo na mão.') }, 'Aprovar a troca'),
      h('button', { type: 'button', onclick: decide('reject', mine ? 'Pedido retirado.' : 'Troca recusada.', 'Nada mudou na chave do lojista.') }, mine ? 'Retirar o pedido' : 'Recusar')));
}

views.compliance = async () => {
  const status = select([['open', 'Abertos'], ['released', 'Liberados'], ['blocked', 'Bloqueados'], ['closed', 'Encerrados'], ['all', 'Todos']]);
  const list = h('div', { class: 'stack' });
  const loadCases = async () => {
    const l = await act(null, () => api('GET', tenantPath(`cases?status=${status.value}`)));
    if (!l) return;
    list.replaceChildren(...(l.data.length ? l.data.map(caseCard(loadCases)) : [muted('Nenhum caso aqui.')]));
  };
  status.addEventListener('change', loadCases);
  await loadCases();
  return [card('Casos de compliance', muted('Depósitos retidos por sanções ou por verificação não concluída, revisões da regra de viagem e nomes de lojistas em listas. Cada decisão pede uma nota e fica registrada. Nunca informe o cliente nem o lojista do motivo (Lei 9.613/1998, art. 11).'),
    field('Mostrar', status)), list];
};

const caseCard = (reload) => (c) => {
  const d = c.detail || {};
  const [label, tone] = caseStatus[c.status] || [c.status, ''];
  const note = reasonField('Nota (obrigatória: o que você comparou e concluiu)', 'documento, data de nascimento, país, programa da lista…');
  const decide = (action, ok) => async (e) => {
    if (!needReason(note)) return;
    if (action === 'block' && !confirm('Bloquear mantém o valor indisponível para sempre na plataforma. Continuar?')) return;
    if (await act(e.target, () => api('POST', tenantPath(`cases/${encodeURIComponent(c.id)}/decision`), { action, note: note.value() }), ok)) reload();
  };
  const possible = (d.possible || []).map((p) => `${p.name} ≈ ${p.entry}`);
  const hint = (c.kind === 'merchant_kyb' && caseHint['kyb_' + c.reason]) || caseHint[c.reason];
  return card(`${caseReason[c.reason] || c.reason}${c.amount ? ' · ' + c.amount + ' ' + c.asset : ''}`,
    h('p', {}, badge(label, tone), ' ', badge(caseKind[c.kind] || c.kind, 'info'), ' ', c.holds_funds ? 'Valor retido até a decisão.' : 'Revisão: nada foi retido.'),
    c.status === 'open' && hint ? muted(hint) : null,
    kv([['Caso', mono(c.id)], ['Lojista', merchantLink(c.merchant_id)], ['Pagamento', c.payment_intent_id], ['Transação', d.txid], ['Rede', d.network],
      ['Remetentes', (d.senders || []).join(', ')], ['Correspondências', (d.matches || []).join('; ')], ['Parecidos', possible.join('; ')],
      ['Erros', (d.errors || []).join('; ')], ['Aberto em', when(c.created_at)]]),
    c.status === 'open'
      ? h('div', { class: 'decision' }, note.field, h('div', { class: 'actions' }, c.holds_funds ? [
        h('button', { class: 'primary', type: 'button', onclick: decide('release', 'Liberado: o pagamento segue.') }, 'Liberar (falso positivo ou verificado)'),
        h('button', { class: 'danger', type: 'button', onclick: decide('block', 'Bloqueado: o valor fica indisponível. Comunique o MJSP e o COAF hoje (runbook §4.12).') }, 'Bloquear'),
      ] : h('button', { class: 'primary', type: 'button', onclick: decide('close', 'Revisão encerrada.') }, 'Encerrar revisão')))
      : kv([['Decisão', label], ['Por', c.decided_by], ['Nota', c.decision_note], ['Em', when(c.decided_at)]]));
};

// Chargebacks (runbook §4.6): the answers to file with the sponsor first.
const disputeViews = {
  to_file: ['A enviar ao patrocinador', 'Nenhuma defesa a enviar.'], unanswered: ['Esperando a loja', 'Nenhuma contestação espera a loja.'],
  filed: ['Enviadas, esperando a bandeira', 'Nenhuma defesa espera a bandeira.'], closed: ['Encerradas', 'Nenhuma contestação encerrada.'],
};
/** Where a dispute stands for whoever files the answers: one not filed yet is not with the scheme. */
const standing = (d) => (d.status === 'represented' && !d.filed_at ? ['A enviar', 'warn'] : dispute.STATUS[d.status] || [d.status, '']);
const late = (d) => d.status === 'evidence_required' && new Date(d.evidence_due_at) - Date.now() < 2 * 864e5;

views.disputes = async (which) => {
  const show = select(Object.entries(disputeViews).map(([k, [label]]) => [k, label]));
  show.value = disputeViews[which] ? which : load('gp.ops.disputes', 'to_file');
  const list = h('div');
  const more = h('div');
  let after = '';
  const fetchPage = async (btn) => {
    const l = await act(btn, () => api('GET', tenantPath(`disputes?view=${show.value}${after ? '&starting_after=' + after : ''}`)));
    if (!l) return;
    if (!after && !l.data.length) list.replaceChildren(muted(disputeViews[show.value][1]));
    list.append(...l.data.map((d) => {
      const [s, tone] = standing(d);
      const part = d.represented_amount !== null && d.represented_amount < d.amount ? `, contestados ${brl(d.represented_amount)}` : '';
      return h('div', { class: 'list-item' }, h('div', { class: 'what' }, h('a', { href: `#/dispute/${encodeURIComponent(d.id)}` }, `${brl(d.amount)} · ${d.merchant}`),
        h('div', { class: 'small' }, `${dispute.CATEGORY[d.category] || d.category}${part}`), h('div', { class: 'muted small' }, `${d.scheme} ${d.network_case_id} · motivo ${d.reason_code}`)),
      h('div', {}, badge(s, tone), late(d) ? [' ', badge('Prazo curto', 'bad')] : null),
      h('div', { class: 'muted small' }, d.filed_at ? `Enviada em ${when(d.filed_at)}` : d.submitted_at ? `Respondida em ${when(d.submitted_at)}` : `Prazo da loja: ${when(d.evidence_due_at)}`));
    }));
    after = l.data.length ? l.data[l.data.length - 1].id : after;
    more.replaceChildren(pager(fetchPage, l.has_more) || '');
  };
  show.addEventListener('change', () => {
    save('gp.ops.disputes', show.value);
    after = '';
    list.replaceChildren();
    fetchPage();
  });
  await fetchPage();
  return card('Contestações (chargebacks)', muted('A loja responde até o prazo, e cada resposta precisa ser enviada ao patrocinador no mesmo dia: abra a contestação, imprima ou baixe a defesa e anote o protocolo (runbook §4.6).'), field('Mostrar', show), list, more);
};

views.dispute = async (id) => {
  const path = tenantPath(`disputes/${encodeURIComponent(id)}`);
  const d = await api('GET', path);
  const [s, tone] = standing(d);
  const m = d.merchant;
  const answer = d.evidence;
  const sent = d.represented_amount !== undefined;
  const out = [h('a', { class: 'back', href: '#/disputes' }, '← Contestações'),
    card(`${brl(d.amount)} · ${m.trade_name}`, h('p', { class: 'no-print' }, badge(s, tone), late(d) ? [' ', badge('Prazo curto', 'bad')] : null),
      kv([['Caso na bandeira', `${d.scheme} ${d.network_case_id}`], ['O cliente', dispute.CATEGORY[d.category] || d.category], ['Motivo', d.reason_code], ['Contestação', mono(d.id)], ['Pagamento', mono(d.payment_intent_id)],
        ['Venda', `${brl(d.sale.amount)}${d.sale.installments > 1 ? ` em ${d.sale.installments} vezes` : ''}, ${when(d.sale.captured_at)}`], ['Cartão', [d.sale.brand, d.sale.last4 && `final ${d.sale.last4}`].filter(Boolean).join(', ')],
        ['Prazo da loja', when(d.evidence_due_at)], ['Contestado por nós', sent ? brl(d.represented_amount) : ''], ['Voltou à loja', d.recovered_amount ? brl(d.recovered_amount) : ''],
        ['Enviada em', d.filed_at && `${when(d.filed_at)}, por ${d.filed_by}`], ['Protocolo do patrocinador', d.filed_reference]])),
    card('Loja', kv([['Lojista', merchantLink(d.merchant_id)], ['Razão social', m.legal_name], ['CNPJ', mono(m.cnpj)], ['Cidade', m.city], ['MCC', m.mcc], ['Código na bandeira', mono(m.scheme_mid)]]))];
  if (answer) {
    const files = d.files.filter((x) => (answer.files || []).includes(x.id));
    out.push(card(sent ? 'Defesa' : 'Defesa salva, ainda não enviada pela loja', answer.explanation ? h('p', { class: 'quote' }, answer.explanation) : muted('A loja não escreveu nada.'),
      files.length ? h('ul', { class: 'files' }, files.map((x, i) => h('li', {}, x.deleted ? h('span', { class: 'muted' }, `Documento ${i + 1}: apagado depois do prazo de guarda`)
        : h('a', { href: `/ops/api/${path}/files/${encodeURIComponent(x.id)}`, download: '' }, `Documento ${i + 1} (${x.content_type.split('/')[1].toUpperCase()}, ${Math.ceil(x.size / 1024)} KB)`), h('div', { class: 'mono small muted' }, `SHA-256 ${x.sha256}`)))) : muted('Sem documentos da loja.')));
  } else {
    const [what, why] = dispute.RECOMMENDATION[d.recommendation] || [d.recommendation, ''];
    out.push(card('Sem defesa ainda', h('p', {}, h('strong', {}, what), '. ', why), muted('A loja recebe um aviso na metade do prazo e outro quando faltam 20%. No fim, sem defesa, o valor fica com o cliente; o que já tinha sido devolvido nós contestamos mesmo assim.')));
  }
  const proof = sent ? answer.auto_evidence : d.auto_evidence;
  const blocks = dispute.evidence(proof, { brl, when });
  out.push(card(sent ? 'Provas da plataforma, como na defesa' : 'Provas da plataforma', blocks.length ? blocks.map(([title, rows]) => [h('h3', {}, title), kv(rows)]) : muted(sent ? 'A loja preferiu não usar as provas da plataforma.' : 'Nada além da venda.')));
  if (d.status === 'represented' || d.status === 'pre_arbitration') {
    const ref = input({ placeholder: 'protocolo ou número do caso no portal', maxlength: '200', autocomplete: 'off', value: d.filed_reference || '' });
    out.push(h('section', { class: 'card no-print' }, h('h2', {}, d.filed_at ? 'Corrigir o protocolo' : 'Enviar ao patrocinador'),
      d.status === 'pre_arbitration' ? muted('O banco insistiu depois da defesa. Se vale ir à arbitragem, decida com o patrocinador; o resultado chega no arquivo de contestações.') : null,
      d.filed_at ? null : muted('Envie a defesa e os documentos pelo portal do patrocinador e anote aqui o protocolo. Fica na trilha de auditoria com o seu e-mail.'),
      field('Protocolo do patrocinador', ref), h('div', { class: 'actions' }, h('button', { type: 'button', class: 'primary', onclick: async (e) => {
        if (!ref.value.trim()) {
          flash('error', 'Falta o protocolo.', 'É por ele que se acha o caso no patrocinador.');
          return ref.focus();
        }
        if (await act(e.target, () => api('POST', `${path}/filed`, { reference: ref.value.trim() }))) rerender(d.filed_at ? 'Protocolo corrigido.' : 'Marcada como enviada.', 'O resultado chega no arquivo de contestações do patrocinador.');
      } }, d.filed_at ? 'Corrigir' : 'Marcar como enviada'), h('button', { type: 'button', onclick: () => print() }, 'Imprimir ou salvar em PDF'))));
  }
  out.push(h('section', { class: 'card no-print' }, h('h2', {}, 'Histórico'), h('ul', { class: 'files' }, d.history.map((x) => h('li', {}, `${when(x.at)} · ${disputeEvent[x.event] || x.event}`, h('span', { class: 'muted small' }, ` (${x.source})`))))));
  return out;
};
const disputeEvent = {
  opened: 'O banco do cliente contestou a venda', represented: 'Defesa pronta para enviar', accepted: 'A loja aceitou', expired: 'O prazo terminou sem defesa', pre_arbitration: 'O banco insistiu depois da defesa',
  won: 'Terminou a favor da loja', lost: 'Terminou a favor do cliente',
};

views.risk = async () => {
  const status = select([['open', 'Abertas'], ['released', 'Liberadas'], ['fraud', 'Fraude']]);
  const list = h('div', { class: 'stack' });
  const side = (x) => {
    if (!x || !x.level) return '';
    const [l, tone] = level[x.level] || [x.level, ''];
    return [badge(l, tone), x.score != null ? ` ${(x.score * 100).toFixed(0)}%` : '', x.signals && x.signals.length ? h('div', { class: 'mono small muted' }, x.signals.join(', ')) : null];
  };
  const loadReviews = async () => {
    const l = await act(null, () => api('GET', tenantPath(`risk-reviews?status=${status.value}`)));
    if (!l) return;
    list.replaceChildren(...(l.data.length ? l.data.map((r) => {
      const [label, tone] = riskStatus[r.status] || [r.status, ''];
      const note = reasonField('Nota (obrigatória)', 'o que você conferiu: ligação ao lojista, histórico do cartão…');
      const resolve = (resolution, ok) => async (e) => {
        if (!needReason(note)) return;
        if (await act(e.target, () => api('POST', tenantPath(`risk-reviews/${encodeURIComponent(r.id)}/resolve`), { resolution, note: note.value() }), ok)) loadReviews();
      };
      return card(`${riskAction[r.action] || r.action} · ${brl(r.amount)}`, h('p', {}, badge(label, tone)),
        kv([['Revisão', mono(r.id)], ['Lojista', merchantLink(r.merchant_id)], ['Terminal', mono(r.terminal_id)], ['Pagamento', r.payment_intent_id],
          ['Aparelho', side(r.device)], ['Servidor', side(r.server)], ['Aberta em', when(r.created_at)]]),
        r.status === 'open'
          ? h('div', { class: 'decision' }, note.field, h('div', { class: 'actions' },
            h('button', { class: 'primary', type: 'button', onclick: resolve('release', 'Liberada: o dinheiro segue o calendário; um terminal congelado volta a vender.') }, 'Genuína: liberar'),
            h('button', { class: 'danger', type: 'button', onclick: resolve('fraud', 'Marcada como fraude: o dinheiro fica retido; um terminal congelado foi revogado.') }, 'Fraude')))
          : kv([['Por', r.reviewed_by], ['Nota', r.note], ['Em', when(r.reviewed_at)]]));
    }) : [muted('Nenhuma revisão aqui.')]));
  };
  status.addEventListener('change', loadReviews);
  await loadReviews();
  const lowered = (await api('GET', tenantPath('downgrades'))).data;
  return [lowered.length ? card('Lojistas com o nível de risco reduzido', muted('Cada motivo aberto reduz um nível: a plataforma antecipa menos e guarda mais em reserva até alguém verificar (docs/07 §1.4).'),
    lowered.map((x) => h('div', { class: 'list-item' }, h('div', { class: 'what' }, h('a', { href: `#/merchant/${encodeURIComponent(x.merchant_id)}` }, x.trade_name), h('div', { class: 'small' }, (lowerReason[x.reason] || [x.reason])[0]), h('div', { class: 'muted small' }, lowerDetail(x))),
      h('div', { class: 'muted small' }, when(x.since))))) : null,
  card('Revisões do escudo antifraude', muted('Vendas cujo dinheiro o escudo reteve e terminais que ele congelou (runbook §4.9). Na dúvida, ligue para o lojista: quem comprou cinco vezes no mesmo cartão pode ser um cliente fiel.'),
    field('Mostrar', status)), list];
};

views.recon = async () => {
  const l = await api('GET', tenantPath('recon-exceptions'));
  const rows = l.data.map((x) => {
    const res = reasonField('Resolução (o que foi feito)', 'devolvido ao patrocinador, chamado 881…');
    const decide = {
      unapplied_crypto_deposit: ['deposit-decide', 'returned|credited', '§4.19'], unapplied_fx_credit: ['credit-decide', 'returned|credited', '§4.19'],
      unidentified_pix: ['pix-decide', 'returned|credited|own', '§4.18'],
    }[x.kind];
    return h('div', { class: 'list-item' }, h('div', { class: 'what' }, h('strong', {}, reconKind[x.kind] || x.kind), ' ', badge(reconRun[x.run] || x.run, 'info'),
      h('div', { class: 'muted small' }, `#${x.id} · ${x.reference}${x.expected != null ? ' · esperado ' + brl(x.expected) : ''}${x.actual != null ? ' · recebido ' + brl(x.actual) : ''} · ${when(x.created_at)}`),
      x.detail ? h('div', { class: 'small' }, x.detail) : null),
    // Money nobody was waiting for ends with the record of what became of it, not with a tick here.
    decide ? h('div', { class: 'muted small' }, `Encerra-se registrando o que foi feito com o dinheiro (runbook ${decide[2]}): `, h('code', {}, `platform ${decide[0]} -id ${x.reference} -as ${decide[1]} …`))
      : h('div', { class: 'resolve' }, res.field, h('div', { class: 'actions' }, h('button', { type: 'button', onclick: async (e) => {
        if (!needReason(res)) return;
        if (await act(e.target, () => api('POST', tenantPath(`recon-exceptions/${x.id}/resolve`), { resolution: res.value() }))) rerender(`Exceção #${x.id} resolvida.`);
      } }, 'Marcar como resolvida'))));
  });
  return [card('Exceções de conciliação', muted('O que a conciliação do relatório de liquidação, do Pix e da custódia não conseguiu casar (runbook §5). Mover dinheiro do suspense (recon-allocate) continua no comando, com o seu SSO.'),
    rows.length ? rows : muted('Nenhuma exceção aberta.'))];
};

/** The keys a partner signs with whatever takes money out. A new one comes in once the partner confirmed its code. */
function signingKeysCard(keys) {
  const why = reasonField('Motivo para revogar');
  const revoke = (k) => async (e) => {
    if (!needReason(why)) return;
    if (!confirm(`Revogar a chave ${k.name} (${k.id})? O que ela assinar deixa de valer na hora.`)) return;
    if (await act(e.target, () => api('POST', tenantPath(`signing-keys/${encodeURIComponent(k.id)}/revoke`), { reason: why.value() }))) rerender('Chave revogada.', `O que ${k.name} assinar não vale mais.`);
  };
  const name = input({ placeholder: 'servidor de repasses', maxlength: '80', autocomplete: 'off' });
  const pem = h('textarea', { id: 'f' + ++uid, class: 'mono', placeholder: '-----BEGIN PUBLIC KEY-----', spellcheck: 'false' });
  const confirmed = h('div', { 'aria-live': 'polite' });
  pem.addEventListener('input', () => confirmed.replaceChildren());
  const look = async (e) => {
    if (!name.value.trim()) return flash('error', 'Falta o nome.', 'Diga para que o parceiro usa a chave.');
    const k = await act(e.target, () => api('POST', tenantPath('signing-keys'), { public_key: pem.value, dry_run: true }));
    if (!k) return confirmed.replaceChildren();
    const how = reasonField('Como o parceiro confirmou o código', 'liguei para o número do cadastro e Ana leu o código dela');
    confirmed.replaceChildren(h('p', {}, 'O código desta chave é ', h('strong', { class: 'mono' }, k.id), '. Ligue para o parceiro, para um número que já estava no cadastro, e peça que leia o dele. Se for outro, a chave foi trocada no caminho: não registre.'),
      how.field, h('div', { class: 'actions' }, h('button', { type: 'button', class: 'primary', onclick: async (e2) => {
        if (!needReason(how)) return;
        if (await act(e2.target, () => api('POST', tenantPath('signing-keys'), { name: name.value.trim(), public_key: pem.value, verification: how.value() }))) rerender('Chave registrada.', 'Vale desde já, e o parceiro foi avisado pelo webhook dele.');
      } }, 'Registrar')));
  };
  return card('Chaves de assinatura', muted('O que tira dinheiro dos lojistas só passa assinado por uma destas, além da chave de API (runbook §4.5).'),
    keys.length ? [keys.some((k) => !k.revoked) ? why.field : null, h('div', { class: 'table-wrap' }, h('table', {}, h('thead', {}, h('tr', {}, h('th', {}, 'Nome'), h('th', {}, 'Código'), h('th', {}, 'Desde'), h('th', {}, ''))),
      h('tbody', {}, keys.map((k) => h('tr', {}, h('td', {}, k.name), h('td', { class: 'mono small' }, k.id), h('td', {}, when(k.created_at)),
        h('td', {}, k.revoked ? badge('Revogada', 'bad') : h('button', { type: 'button', class: 'danger small', onclick: revoke(k) }, 'Revogar')))))))] : muted('Nenhuma chave de assinatura.'),
    h('h3', {}, 'Registrar uma chave'), h('div', { class: 'stack' }, field('Para que serve', name), field('Chave pública (PEM)', pem)),
    h('div', { class: 'actions' }, h('button', { type: 'button', onclick: look }, 'Ver o código')), confirmed);
}

views.access = async () => {
  const [l, signers, rebinds] = await Promise.all([api('GET', tenantPath('api-keys')), api('GET', tenantPath('signing-keys')), api('GET', tenantPath('root-rebinds'))]);
  const why = reasonField();
  const keys = l.data.length ? h('div', { class: 'table-wrap' }, h('table', {},
    h('thead', {}, h('tr', {}, h('th', {}, 'Nome'), h('th', {}, 'Chave'), h('th', {}, 'Escopos'), h('th', {}, 'Expira'), h('th', {}, ''))),
    h('tbody', {}, l.data.map((k) => h('tr', {}, h('td', {}, k.name), h('td', { class: 'mono' }, k.id), h('td', { class: 'small' }, k.scopes.join(', ')),
      h('td', {}, k.expires_at ? when(k.expires_at) : 'não expira'),
      h('td', {}, k.revoked ? badge('Revogada', 'bad') : h('button', { type: 'button', class: 'danger small', onclick: async (e) => {
        if (!needReason(why)) return;
        if (!confirm(`Revogar a chave ${k.name} (${k.id})? O parceiro perde o acesso no próximo pedido.`)) return;
        if (await act(e.target, () => api('POST', tenantPath(`api-keys/${encodeURIComponent(k.id)}/revoke`), { reason: why.value() }))) rerender(`Chave ${k.id} revogada.`, 'O parceiro perde o acesso no próximo pedido.');
      } }, 'Revogar'))))))) : muted('Nenhuma chave de API.');
  const term = input({ placeholder: 'T7Q2M9KX', autocomplete: 'off', maxlength: '8' });
  const twhy = reasonField();
  return [
    rebinds.data.length ? card('Trocas de chave raiz em andamento', muted('Cada uma espera outro operador ou o aparelho novo do lojista (runbook §4.15).'),
      rebinds.data.map((r) => h('div', { class: 'list-item' }, h('div', { class: 'what' }, h('a', { href: `#/merchant/${encodeURIComponent(r.merchant_id)}` }, r.trade_name), h('div', { class: 'small' }, `${rebindCause[r.cause] || r.cause} · pedida por ${r.requested_by}`)),
        h('div', {}, badge(...(rebindStatus[r.status] || [r.status, '']))), h('div', { class: 'muted small' }, when(r.requested_at))))) : null,
    card('Chaves de API', muted('Uma chave vazada é revogada aqui; emitir a nova continua no comando apikey, que mostra a chave uma única vez (runbook §4.5).'), why.field, keys),
    signingKeysCard(signers.data),
    card('Revogar um terminal', muted('Maquininha perdida, roubada ou desativada: o certificado deixa de autenticar e o terminal não autoriza mais. Se for o de um celular, o celular para junto; pelo nome, ele também para na página do lojista (runbook §4.4).'),
      h('div', { class: 'row' }, field('Terminal', term), twhy.field),
      h('div', { class: 'actions' }, h('button', { type: 'button', class: 'danger', onclick: async (e) => {
        const id = term.value.trim().toUpperCase();
        if (!id) return flash('error', 'Falta o terminal.', 'Digite o identificador de 8 caracteres, por exemplo T7Q2M9KX.');
        if (!needReason(twhy)) return;
        if (!confirm(`Revogar o terminal ${id} para sempre?`)) return;
        const t = await act(e.target, () => api('POST', tenantPath(`terminals/${encodeURIComponent(id)}/revoke`), { reason: twhy.value() }));
        if (t) flash('success', `Terminal ${t.terminal_id} revogado.`, 'Cadastre um terminal novo para o aparelho de reposição.');
      } }, 'Revogar terminal'))),
  ];
};

// An audit row's detail, one field per line: {"to":"active","reason":"…"} reads as to: active / reason: ….
const detailLines = (d) => {
  if (d == null) return '';
  if (typeof d !== 'object' || Array.isArray(d)) return JSON.stringify(d);
  return Object.entries(d).map(([k, v]) => (k === 'proof' ? h('details', {}, h('summary', {}, 'assinatura de quem pediu'),
    h('pre', { class: 'mono small' }, v.signed ? `${v.signed}\n\n${v.signature}` : JSON.stringify(v, null, 1))) // a server's, or a phone's signed event
    : h('div', {}, h('span', { class: 'muted' }, `${k}: `), typeof v === 'string' ? v : JSON.stringify(v))));
};

views.versions = async () => {
  const d = await api('GET', 'app-versions');
  const names = h('datalist', { id: 'components' }, [...new Set(['android', 'ios', ...d.versions.map((v) => v.component)])].filter(Boolean).map((c) => h('option', { value: c })));
  const component = input({ list: 'components', placeholder: 'android', autocomplete: 'off', maxlength: '40' });
  const from = input({ placeholder: 'a primeira', autocomplete: 'off', maxlength: '40' });
  const to = input({ placeholder: '141 ou 2.3.1', autocomplete: 'off', maxlength: '40' });
  const effect = select([['no_card', 'Sem cartão: o Pix e o resto continuam'], ['update', 'Precisa atualizar: o app só termina a venda em andamento']]);
  const why = reasonField('Motivo (fica na trilha de auditoria)', 'o aviso do fornecedor ou o que foi encontrado');
  const confirm = h('div', { 'aria-live': 'polite' });
  const what = () => ({ component: component.value.trim(), from: from.value.trim(), to: to.value.trim(), effect: effect.value, reason: why.value() });
  for (const el of [component, from, to, effect]) el.addEventListener('input', () => confirm.replaceChildren());
  const stop = async (e) => {
    if (!needReason(why)) return;
    if (await act(e.target, () => api('POST', 'version-blocks', what()))) rerender('Versão parada.', 'Vale em todos os servidores em até 15 segundos.');
  };
  const check = async (e) => {
    const b = await act(e.target, () => api('POST', 'version-blocks', { ...what(), dry_run: true }));
    if (!b) return confirm.replaceChildren();
    const loses = b.effect === 'update' ? 'não faz mais nada até ser atualizado, fora terminar a venda em andamento' : 'para de aceitar cartão; o Pix continua';
    confirm.replaceChildren(h('p', {}, h('strong', {}, `${product(b.component)}, ${versionRange(b)}: ${phones(b.phones)}.`), ` Quem usa ${loses}.`),
      h('div', { class: 'actions' }, h('button', { type: 'button', class: 'danger', onclick: stop }, `Parar agora (${phones(b.phones)})`)));
  };
  const blocks = d.blocks.map((b) => {
    const facts = [h('div', { class: 'what' }, badge(...(b.lifted_at ? ['Liberada', ''] : blockEffect[b.effect] || [b.effect, ''])), ' ', h('strong', {}, `${product(b.component)}, ${versionRange(b)}`), ` · ${phones(b.phones)}`,
      h('div', { class: 'muted small' }, `${b.reason} · ${b.blocked_by}, ${when(b.blocked_at)}`), b.lifted_at ? h('div', { class: 'muted small' }, `Liberada por ${b.lifted_by}, ${when(b.lifted_at)}: ${b.lifted_note}`) : null)];
    if (!b.lifted_at) {
      const note = reasonField('Por que liberar', 'a correção que chegou, e como foi conferida');
      facts.push(h('div', { class: 'resolve' }, note.field, h('div', { class: 'actions' }, h('button', { type: 'button', onclick: async (e) => {
        if (!needReason(note)) return;
        if (await act(e.target, () => api('POST', `version-blocks/${encodeURIComponent(b.id)}/lift`, { note: note.value() }))) rerender('Versão liberada.', 'O cartão volta em cada aparelho no próximo login, em até 15 minutos.');
      } }, 'Liberar'))));
    }
    return h('div', { class: 'list-item' }, facts);
  });
  return [
    card('Versões em uso', muted('O que cada aparelho ativo disse rodar no último login, nos últimos 30 dias.'),
      d.versions.length ? h('div', { class: 'table-wrap' }, h('table', {}, h('thead', {}, h('tr', {}, h('th', {}, 'Produto'), h('th', {}, 'Versão'), h('th', { class: 'num' }, 'Aparelhos'), h('th', {}, 'Último login'))),
        h('tbody', {}, d.versions.map((v) => h('tr', {}, h('td', {}, product(v.component)), h('td', { class: 'mono' }, v.version || '—'), h('td', { class: 'num' }, v.phones), h('td', {}, when(v.last_seen))))))) : muted('Nenhum aparelho entrou nos últimos 30 dias.')),
    card('Parar uma versão', muted('Para uma falha de segurança no app ou no leitor de cartão. Um operador basta: uma versão comprometida não espera pelo segundo (runbook §4.16). Um aparelho que não diz o que roda conta como mais antigo que todos.'),
      names, h('div', { class: 'stack' }, h('div', { class: 'row' }, field('Produto', component), field('Da versão', from), field('Até a versão', to)), field('O que o aparelho perde', effect), why.field),
      h('div', { class: 'actions' }, h('button', { type: 'button', class: 'primary', onclick: check }, 'Ver quantos aparelhos param')), confirm),
    card('Versões paradas', blocks.length ? blocks : muted('Nenhuma versão parada nos últimos 90 dias.')),
  ];
};

views.audit = async () => {
  const tenant = select([['', 'Todos os parceiros'], ...S.tenants.map((t) => [t.tenant_id, tenantName(t.tenant_id)])]);
  const target = input({ placeholder: 'mer_…, ak_…, cc_…', autocomplete: 'off' });
  const actor = input({ placeholder: 'ana@empresa.com.br', autocomplete: 'off' });
  const body = h('tbody');
  const table = h('div', { class: 'table-wrap' }, h('table', {}, h('thead', {}, h('tr', {}, h('th', { class: 'num' }, '#'), h('th', {}, 'Quando'), h('th', {}, 'Quem'),
    h('th', {}, 'O quê'), h('th', {}, 'Alvo'), h('th', {}, 'Detalhe'))), body));
  const more = h('div');
  let before = 0;
  const fetchPage = async (btn) => {
    const q = new URLSearchParams({ tenant: tenant.value, target: target.value.trim(), actor: actor.value.trim(), before: String(before) });
    const l = await act(btn, () => api('GET', 'audit?' + q));
    if (!l) return;
    if (!before && !l.data.length) body.replaceChildren(h('tr', {}, h('td', { colspan: '6', class: 'muted' }, 'Nada registrado com esses filtros.')));
    body.append(...l.data.map((a) => h('tr', {}, h('td', { class: 'num' }, a.seq), h('td', {}, when(a.at)), h('td', {}, a.actor), h('td', { class: 'mono nowrap' }, a.action),
      h('td', { class: 'mono' }, a.target), h('td', { class: 'small detail' }, detailLines(a.detail)))));
    stacked(body.parentNode);
    if (l.data.length) before = l.data[l.data.length - 1].seq;
    more.replaceChildren(pager(fetchPage, l.has_more) || '');
  };
  const search = (e) => {
    e.preventDefault();
    before = 0;
    body.replaceChildren();
    fetchPage(e.submitter);
  };
  const check = h('div');
  await fetchPage();
  return [
    card('Trilha de auditoria', muted('Cada ação de operador, de parceiro e de compliance, com quem fez e por quê. A trilha é uma cadeia de hashes que só aceita inclusões; a cada hora a sua cabeça é assinada e publicada (runbook §6).'),
      h('form', { onsubmit: search }, h('div', { class: 'row' }, field('Parceiro', tenant), field('Alvo', target), field('Quem', actor)),
        h('div', { class: 'actions' }, h('button', { type: 'submit' }, 'Filtrar'))), table, more),
    card('Conferir a cadeia', muted('Recalcula o hash de cada linha e compara a cadeia com as cabeças que a plataforma assinou: as do banco de dados e as que os relays guardam. O job da noite faz o mesmo.'),
      h('div', { class: 'actions' }, h('button', { type: 'button', onclick: async (e) => {
        const c = await act(e.target, () => api('GET', 'audit/verify'));
        if (c) check.replaceChildren(h('p', {}, c.ok ? badge('Íntegra', 'ok') : badge('Alterada', 'bad')),
          kv([['Linhas', c.rows], ['Cabeça', c.head ? mono(c.head) : ''], ['Publicadas', c.accepted ? `${c.anchors}, das quais ${c.accepted} fora da trilha, com o motivo registrado` : c.anchors],
            ['Relays', c.relays.length ? c.relays.map((r) => h('div', {}, r.url, ' ', r.error ? badge('sem resposta', 'warn') : h('span', { class: 'muted' }, `${r.heads} de ${c.anchors}`))) : 'nenhum configurado']]),
          c.problems && c.problems.length ? h('ul', { class: 'problems' }, c.problems.map((p) => h('li', {}, p))) : '');
      } }, 'Conferir agora')), check),
  ];
};

// ---------------------------------------------------------------- shell

const LOGIN = {
  expired: ['O acesso expirou antes de voltar do SSO.', 'Entre de novo: o login tem 10 minutos para terminar, neste mesmo navegador.'],
  state: ['O retorno do SSO não corresponde a este navegador.', 'Entre de novo a partir desta página.'],
  denied: ['O provedor de identidade não concedeu o acesso.', 'Se você cancelou, entre de novo. Senão, fale com quem administra o SSO.'],
  token: ['Não foi possível confirmar a sua identidade.', 'Entre de novo. Se repetir, avise a equipe da plataforma.'],
  policy: ['Esta conta não está autorizada a operar a plataforma.', 'O acesso pede um e-mail verificado da empresa e, se configurado, o grupo de operadores.'],
  provider: ['O provedor de identidade não respondeu.', 'Tente de novo em instantes.'],
  unavailable: ['A plataforma não conseguiu abrir a sessão.', 'Tente de novo em instantes.'],
};

function signInView() {
  const params = new URLSearchParams(location.search);
  const why = LOGIN[params.get('login')];
  if (params.has('login')) history.replaceState(null, '', location.pathname + location.hash);
  return h('div', { class: 'signin' }, h('div', { class: 'brand' }, 'gooners', h('b', {}, 'PAY')), h('p', { class: 'muted' }, 'Back-office de operações'),
    why ? h('div', { class: 'banner error', role: 'alert' }, h('strong', {}, why[0]), ' ', why[1]) : null,
    h('p', {}, 'Entre com a conta da empresa. Cada ação fica na trilha de auditoria com o seu e-mail, como nos comandos de operação.'),
    h('div', { class: 'actions' }, h('a', { class: 'button primary', href: '/ops/login' }, 'Entrar com o SSO da empresa')));
}

const brand = () => h('div', { class: 'brand' }, h('span', { class: 'mark', 'aria-hidden': 'true' }, 'g'), h('span', {}, 'gooners', h('b', {}, 'PAY')));

// Dark, light, or sunlight, as in the console; the system decides until the operator picks.
const THEMES = [['dark', 'escuro'], ['light', 'claro'], ['sunlight', 'sol forte']];
function currentTheme() {
  return document.documentElement.dataset.theme || (matchMedia('(prefers-color-scheme: light)').matches ? 'light' : 'dark');
}
function themeToggle() {
  const label = () => `Tema: ${THEMES.find(([k]) => k === currentTheme())[1]}`;
  const text = h('span', {}, label());
  return h('a', { href: location.hash || '#/queue', 'aria-live': 'polite', onclick: (e) => {
    e.preventDefault();
    const i = THEMES.findIndex(([k]) => k === currentTheme());
    document.documentElement.dataset.theme = THEMES[(i + 1) % THEMES.length][0];
    save('gp.theme', document.documentElement.dataset.theme);
    text.textContent = label();
  } }, icon('theme'), text);
}

function parseRoute() {
  const [p, qs] = location.hash.replace(/^#\//, '').split('?');
  const [view, ...rest] = (p || 'queue').split('/');
  const t = new URLSearchParams(qs || '').get('t');
  if (t) {
    S.tenant = t;
    save('gp.ops.tenant', t);
  }
  return { view: views[view] ? view : 'queue', arg: rest.map(decodeURIComponent).join('/') };
}

async function render() {
  const app = document.getElementById('app');
  if (!S.me) {
    try {
      S.me = await api('GET', 'me');
    } catch (e) {
      if (!(e instanceof ApiError) || e.status !== 401) {
        const [t, d] = e instanceof ApiError ? explain(e) : ['O back-office não carregou.', String(e)];
        app.replaceChildren(h('div', { class: 'signin' }, h('div', { class: 'banner error', role: 'alert' }, h('strong', {}, t), ' ', d)));
        return;
      }
      app.replaceChildren(signInView());
      return;
    }
  }
  const { view, arg } = parseRoute();
  try {
    S.tenants = (await api('GET', 'queue')).data;
  } catch (e) {
    if (e instanceof ApiError && e.status === 401) return render();
    throw e;
  }
  if (!S.tenants.some((t) => t.tenant_id === S.tenant)) S.tenant = (S.tenants.find((t) => t.tenant_id !== S.me.platform_tenant) || S.tenants[0] || {}).tenant_id || '';
  const navId = detailOf[view]?.[0] ?? view;
  const side = h('nav', { class: 'side', 'aria-label': 'Seções' }, brand(),
    nav.map(([group, items]) => [h('div', { class: 'group' }, group),
      items.map(([id, label, ic]) => h('a', { href: '#/' + id, 'aria-current': id === navId ? 'page' : null }, icon(ic), label))]),
    h('div', { class: 'group' }, 'Conta'),
    themeToggle(),
    h('a', { href: '#/', onclick: async (e) => {
      e.preventDefault();
      try {
        await fetch('/ops/logout', { method: 'POST', credentials: 'same-origin' });
      } catch {
        /* the cookie is cleared by the server; offline, the session still ends on its clock */
      }
      S.me = null;
      render();
    } }, icon('logout'), 'Sair'));
  const title = detailOf[view]?.[1] ?? nav.flatMap(([, items]) => items).find(([id]) => id === view)?.[1] ?? 'Fila de trabalho';
  const picker = perTenant.has(view) ? (() => {
    const sel = select(S.tenants.map((t) => [t.tenant_id, tenantName(t.tenant_id)]), { 'aria-label': 'Parceiro' });
    sel.value = S.tenant;
    sel.addEventListener('change', () => {
      S.tenant = sel.value;
      save('gp.ops.tenant', S.tenant);
      if (detailOf[view]) location.hash = '#/' + detailOf[view][0];
      else render();
    });
    return h('div', { class: 'tenant-pick' }, sel);
  })() : null;
  const main = h('main', { id: 'main', tabindex: '-1' },
    h('header', { class: 'top' }, h('button', { class: 'menu-toggle', type: 'button', 'aria-label': 'Menu', onclick: () => side.classList.toggle('open') }, icon('menu')), h('h1', {}, title),
      picker, h('div', { class: 'who' }, S.me.env !== 'production' ? badge(S.me.env || 'sandbox', 'warn') : null,
        h('span', { class: 'email', title: `Sessão até ${when(S.me.expires_at)}; termina antes após ${S.me.idle_minutes} minutos sem uso` }, S.me.email))),
    h('div', { id: 'flash' }, banner()), h('p', { class: 'loading' }, 'Carregando…'));
  app.replaceChildren(h('div', { class: 'shell' }, side, main));
  if (perTenant.has(view) && !S.tenant) {
    main.lastChild.replaceWith(card('Nenhum parceiro', muted('Ainda não há parceiros com lojistas ou chaves de API.')));
    return;
  }
  try {
    const content = await views[view](arg);
    main.lastChild.replaceWith(h('div', { class: 'stack' }, content));
    main.querySelectorAll('table').forEach(stacked);
  } catch (e) {
    if (!(e instanceof ApiError)) throw e;
    if (e.status === 401) return render();
    const [t, d] = explain(e);
    main.lastChild.replaceWith(h('div', { class: 'banner error', role: 'alert' }, h('strong', {}, t), ' ', d));
  }
  side.classList.remove('open');
}

const theme = load('gp.theme', null);
if (theme) document.documentElement.dataset.theme = theme;
addEventListener('hashchange', render);
render();
