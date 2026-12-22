// Holds signed events to their kind's schema in ../nostr/schemas: used on the example events
// (check.mjs) and on what the platform really signs and accepts (check-responses.mjs).
import { readdirSync, readFileSync } from 'node:fs';
import { dirname, join } from 'node:path';
import { fileURLToPath } from 'node:url';
import Ajv2020 from 'ajv/dist/2020.js';
import addFormats from 'ajv-formats';
import { canonicalJson, verifyEventStrict } from './lib.mjs';

const dir = join(dirname(fileURLToPath(import.meta.url)), '..', 'nostr', 'schemas');
const ajv = new Ajv2020({ allErrors: true, strict: false });
addFormats(ajv);
const byKind = {};
for (const f of readdirSync(dir)) {
  const s = JSON.parse(readFileSync(join(dir, f), 'utf8'));
  ajv.addSchema(s);
  const m = f.match(/^kind-(\d+)\./);
  if (m) byKind[m[1]] = s.$id;
}

/** The kinds that have a schema. */
export const kinds = Object.keys(byKind).sort();

export const isEvent = (o) => o && typeof o === 'object' && ['id', 'pubkey', 'created_at', 'kind', 'tags', 'content', 'sig'].every((k) => k in o);

/** What is wrong with an event: its ID and signature, its shape, its content. */
export function eventProblems(ev) {
  const out = verifyEventStrict(ev);
  const id = byKind[ev.kind];
  if (out.length || !id) return out;
  const shape = ajv.getSchema(id);
  if (!shape(ev)) out.push(ajv.errorsText(shape.errors));
  const content = ajv.getSchema(id + '#/$defs/content');
  if (content) {
    const c = JSON.parse(ev.content);
    if (!content(c)) out.push('content: ' + ajv.errorsText(content.errors));
    if (canonicalJson(c) !== ev.content) out.push('content is not canonical JSON');
  }
  return out;
}
