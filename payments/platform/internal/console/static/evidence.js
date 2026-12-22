// A disputed sale in words (docs/01 §7.2): what the platform knows of it, and what an answer rests on.
// The partner's console and the operators' back-office serve this same file. payments/tools/check.mjs
// holds its words to the contract's.

/** What the customer says, as the scheme groups its reasons. */
export const CATEGORY = {
  fraud: 'Não reconhece a compra', authorization: 'O banco diz que não autorizou', processing_error: 'Erro no valor ou na cobrança', consumer_dispute: 'Reclama do produto ou do serviço',
};

/** Where a dispute stands: its words, and the colour of its badge. */
export const STATUS = {
  evidence_required: ['Esperando a defesa', 'warn'], represented: ['Defesa em análise', 'info'], pre_arbitration: ['O banco insistiu', 'warn'],
  accepted: ['Aceita', ''], won: ['Ganha', 'ok'], lost: ['Perdida', 'bad'],
};

/** What the platform recommends, and why. */
export const RECOMMENDATION = {
  represent: ['Vale a pena responder', 'As provas que a plataforma já tem sustentam a venda.'],
  add_evidence: ['Junte documentos', 'Só a loja pode provar a entrega e o que foi combinado: junte o comprovante de entrega, o pedido ou a conversa com o cliente.'],
  accept: ['Poucas provas', 'O que a plataforma tem não responde a este motivo: defenda só se a loja tiver documentos.'],
};

const ENTRY = { '05': 'chip inserido', '07': 'chip por aproximação', '01': 'número digitado', '02': 'tarja magnética', 80: 'tarja magnética, depois de falha do chip' };
const VERDICT = { verified: 'verificado', pending: 'ainda não verificado', unverified: 'não verificado' };
const METHOD = { app_attest: 'App Attest, da Apple', android_key_attestation: 'atestação de chave do Android' };
const LEVEL = { low: 'baixo', medium: 'médio', high: 'alto' };
const PLATFORM = { android: 'Android', ios: 'iPhone', web: 'navegador' };
const REFUND = { pending: 'a caminho', succeeded: 'pago' };

const plural = (n, one, many) => `${n} ${n === 1 ? one : many}`;

/**
 * The evidence as blocks of [title, [[label, words], …]], each label only when there is something to
 * say. brl writes an amount of centavos, when a time.
 */
export function evidence(auto, { brl, when }) {
  const { card_present: card, device, journal, nostr_receipt: receipt, refunds, other_disputes: others, earlier_sales: earlier } = auto || {};
  const back = refunds?.items ?? [];
  const blocks = [
    refunds && ['Dinheiro que já voltou ao cliente', [
      ['Desta contestação', refunds.already_returned ? `${brl(refunds.already_returned)} o cliente já tinha recebido` : ''],
      ['Venda cancelada', refunds.canceled_at && when(refunds.canceled_at)],
      ...back.map((r) => ['Estorno', [`${brl(r.amount)}, ${REFUND[r.status] ?? r.status}, ${when(r.created_at)}`, r.rrn && `RRN ${r.rrn}`, r.authorization_code && `autorização ${r.authorization_code}`].filter(Boolean).join(' · ')]),
    ]],
    card && ['Cartão', [
      ['Leitura', ENTRY[card.entry_mode?.slice(0, 2)] ?? card.entry_mode],
      ['Senha', { online_pin: 'digitada, e conferida pelo banco do cliente', no_cvm: 'não pedida' }[card.cvm]],
      ['Criptograma do chip', card.cryptogram && `${card.cryptogram}${card.atc === undefined ? '' : `, contador ${card.atc}`}`],
      ['Aplicativo do cartão (AID)', card.aid],
      ['Aprovada pelo banco', [when(card.authorized_at), card.authorization_code && `autorização ${card.authorization_code}`, card.rrn && `RRN ${card.rrn}`].filter(Boolean).join(' · ')],
      ['Transação na bandeira', card.network_transaction_id],
      ['Nome na fatura', card.statement_name],
      ['Terminal', card.terminal_id],
      ['Dados do chip', Object.entries(card.chip_data ?? {}).map(([tag, v]) => `${tag} ${v}`).join(' · ')],
    ]],
    device && ['Celular em que o cartão encostou', [
      ['Aparelho', [PLATFORM[device.platform] ?? device.platform, device.model].filter(Boolean).join(', ')],
      ['Integridade', device.integrity && [VERDICT[device.integrity.verdict] ?? device.integrity.verdict, METHOD[device.integrity.method]].filter(Boolean).join(', por ')],
      ['Risco naquela venda', LEVEL[device.risk_level] ?? device.risk_level],
      ['Registro assinado pelo aparelho', journal && plural(journal.length, 'entrada', 'entradas')],
    ]],
    receipt && ['Comprovante assinado', [
      ['Enviado', receipt.sent_at ? when(receipt.sent_at) : 'ainda não'],
      ['Aberto pelo link', receipt.opened_at ? when(receipt.opened_at) : 'não'],
      ['Entregue na conta do cliente', receipt.sent_to_customer_at && when(receipt.sent_to_customer_at)],
      ['Evento', receipt.event_id],
    ]],
    earlier && ['O mesmo cartão, antes, nesta loja', [
      ['Vendas sem contestação', `${plural(earlier.count, 'venda', 'vendas')}, ${earlier.count === 1 ? `em ${when(earlier.first_at)}` : `de ${when(earlier.first_at)} a ${when(earlier.last_at)}`}`],
    ]],
    others && ['Outras contestações desta venda', others.map((d) => [d.network_case_id, `${brl(d.amount)}, ${(STATUS[d.status]?.[0] ?? d.status).toLowerCase()}`])],
  ];
  return blocks.filter(Boolean).map(([title, rows]) => [title, rows.filter(([, v]) => v)]);
}
