// This browser's signature on what sends money out (docs/02 §1.7): an HTTP Message Signature
// (RFC 9421) with a key made here. Its private half cannot be read, not even by this page, and
// stays in the browser's own store, so an API key that leaks pays nobody. tools/check.mjs runs
// this module in Node and holds it to a signature the platform accepts.

const enc = new TextEncoder();
const b64 = (buf) => btoa(String.fromCharCode(...new Uint8Array(buf)));
const sha256 = (data) => crypto.subtle.digest('SHA-256', data);

/** Whether a key can be made and kept here: not on a page opened without HTTPS. */
export const possible = () => !!globalThis.crypto?.subtle && !!globalThis.indexedDB;

/** The name of a public key (SubjectPublicKeyInfo), its fingerprint: the platform computes the same one. */
export const keyId = async (spki) => 'sig_' + Array.from(new Uint8Array(await sha256(spki)).slice(0, 16), (x) => x.toString(16).padStart(2, '0')).join('');

export const pem = (spki) => `-----BEGIN PUBLIC KEY-----\n${b64(spki).match(/.{1,64}/g).join('\n')}\n-----END PUBLIC KEY-----\n`;

/** What a signature by the key covers, line by line (RFC 9421 §2.5), and the headers that say so. */
export async function signatureBase({ method, authority, path, body, idempotencyKey }, id, created) {
  const digest = `sha-256=:${b64(await sha256(enc.encode(body ?? '')))}:`;
  const covered = [['@method', method], ['@authority', authority], ['@path', path], ['content-digest', digest], ['idempotency-key', idempotencyKey]];
  const params = `(${covered.map(([name]) => `"${name}"`).join(' ')});created=${created};keyid="${id}"`;
  return { digest, params, base: [...covered, ['@signature-params', params]].map(([name, value]) => `"${name}": ${value}`).join('\n') };
}

/** The headers that sign a request: { method, authority, path, body, idempotencyKey }. now is the platform's time. */
export async function sign(key, request, now) {
  const { digest, params, base } = await signatureBase(request, key.id, Math.floor(now / 1000));
  const value = await crypto.subtle.sign({ name: 'ECDSA', hash: 'SHA-256' }, key.privateKey, enc.encode(base));
  return { 'Content-Digest': digest, 'Signature-Input': `sig1=${params}`, Signature: `sig1=:${b64(value)}:` };
}

// ---------------------------------------------------------------- the browser's store

const opened = () => new Promise((resolve, reject) => {
  const r = indexedDB.open('goonerspay', 1);
  r.onupgradeneeded = () => r.result.createObjectStore('keys');
  r.onsuccess = () => resolve(r.result);
  r.onerror = () => reject(r.error);
});
async function stored(mode, ask) {
  const db = await opened();
  try {
    return await new Promise((resolve, reject) => {
      const t = db.transaction('keys', mode);
      const r = ask(t.objectStore('keys'));
      t.oncomplete = () => resolve(r.result);
      t.onabort = () => reject(t.error);
    });
  } finally {
    db.close();
  }
}

/** This browser's key: { id, spki, privateKey }. Undefined when it has none. */
export const load = () => stored('readonly', (keys) => keys.get('signing'));

/** Makes this browser's key. It never takes the place of one that is there. */
export async function create() {
  const pair = await crypto.subtle.generateKey({ name: 'ECDSA', namedCurve: 'P-256' }, false, ['sign']);
  const spki = await crypto.subtle.exportKey('spki', pair.publicKey);
  const key = { id: await keyId(spki), spki, privateKey: pair.privateKey };
  await stored('readwrite', (keys) => keys.add(key, 'signing'));
  await navigator.storage?.persist?.(); // or the browser may drop it when the disk is full
  return key;
}

export const forget = () => stored('readwrite', (keys) => keys.delete('signing'));
