// The list of components each release is made of (docs/05 §4.1), in CycloneDX 1.6: one for the
// platform's image, one for each app. It is made from what was built, not from what was asked for,
// and the same build gives the same list, byte for byte. Nothing to install: every build runs it.
//
//   node sbom.mjs platform <Dockerfile> <binary>...                             in payments/platform; needs Go
//   node sbom.mjs android <components.txt> <verification-metadata.xml>          Gradle's :app:releaseComponents
//   node sbom.mjs ios <project.yml> <Package.resolved> <show-dependencies.json>
//   node sbom.mjs vulnerable <list.json>...     asks osv.dev about every component; fails if it knows of anything
import { execFileSync } from 'node:child_process';
import { createHash } from 'node:crypto';
import { readFileSync } from 'node:fs';
import { basename } from 'node:path';

const run = (...cmd) => execFileSync(cmd[0], cmd.slice(1), { encoding: 'utf8', maxBuffer: 1 << 28 }).trim();
const read = (file) => readFileSync(file, 'utf8');
const sha256 = (data) => createHash('sha256').update(data).digest('hex');
const hash = (content) => [{ alg: 'SHA-256', content }];
const ALIAS = 'goonerspay:also-published-as';
const must = (value, what) => { if (!value) throw new Error(what); return value; };

/** The document: app is the component it describes, parts are what is in it, uses says which needs which (by purl or name). */
function list(app, parts, uses) {
  const commit = run('git', 'rev-parse', 'HEAD');
  const ref = (c) => ({ 'bom-ref': c.purl ?? c.name, ...c });
  const components = parts.map(ref).sort((a, b) => (a['bom-ref'] < b['bom-ref'] ? -1 : 1));
  const known = new Set([app.name, ...components.map((c) => c['bom-ref'])]);
  must(known.size === components.length + 1, 'two components have one name');
  for (const [from, to] of uses) [from, ...to].forEach((r) => must(known.has(r), `${r} is used but not listed`));
  const document = {
    bomFormat: 'CycloneDX', specVersion: '1.6', version: 1,
    metadata: {
      timestamp: new Date(run('git', 'log', '-1', '--format=%cI')).toISOString(),
      lifecycles: [{ phase: 'build' }],
      tools: { components: [{ type: 'application', name: 'sbom.mjs', version: sha256(read(new URL(import.meta.url))).slice(0, 12) }] },
      component: { type: 'application', 'bom-ref': app.name, ...app },
      properties: [{ name: 'goonerspay:commit', value: commit }],
    },
    components,
    dependencies: [...known].sort().map((r) => ({ ref: r, dependsOn: [...(uses.get(r) ?? [])].sort() })),
  };
  const id = sha256(JSON.stringify(document));
  const uuid = [id.slice(0, 8), id.slice(8, 12), '8' + id.slice(13, 16), 'a' + id.slice(17, 20), id.slice(20, 32)].join('-');
  return { $schema: 'http://cyclonedx.org/schema/bom-1.6.schema.json', serialNumber: `urn:uuid:${uuid}`, ...document };
}

const makers = {
  /** The image: its base, our binaries, and the modules Go says it linked into each of them. */
  platform(dockerfile, ...binaries) {
    const [, image, tag, digest] = must([...read(dockerfile).matchAll(/^FROM (\S+?):(\S+?)@sha256:([0-9a-f]{64})/gm)].at(-1), 'the last FROM has no digest');
    const base = { type: 'container', name: image, version: tag, hashes: hash(digest), purl: `pkg:oci/${basename(image)}@sha256%3A${digest}?repository_url=${encodeURIComponent(image)}&tag=${tag}` };
    const module = (path, version) => `pkg:golang/${path}@${version}`;
    const parts = new Map(); const uses = new Map(); const version = new Map();
    const files = must(binaries.length, 'no binaries') && binaries.map((file) => {
      const built = JSON.parse(run('go', 'version', '-m', '-json', file));
      const go = built.GoVersion.replace(/^go/, '');
      parts.set(module('stdlib', go), { type: 'library', name: 'stdlib', version: go, purl: module('stdlib', go) });
      for (const { Path, Version, Sum, Replace } of built.Deps ?? []) {
        must(Sum && !Replace, `${Path} has no checksum or is replaced`);
        version.set(Path, Version);
        // Go's h1 is the SHA-256 of the list of the module's files and their hashes, as go.sum has it.
        parts.set(module(Path, Version), { type: 'library', name: Path, version: Version, hashes: hash(Buffer.from(Sum.replace('h1:', ''), 'base64').toString('hex')), purl: module(Path, Version) });
      }
      uses.set(basename(file), new Set([module('stdlib', go), ...(built.Deps ?? []).map((d) => module(d.Path, d.Version))]));
      return { type: 'application', name: basename(file), hashes: hash(sha256(readFileSync(file))) };
    });
    for (const [from, to] of run('go', 'mod', 'graph').split('\n').map((l) => l.split(' ').map((m) => m.split('@')[0]))) {
      if (!version.has(from) || !version.has(to)) continue; // not in any binary
      const needs = module(from, version.get(from));
      uses.set(needs, (uses.get(needs) ?? new Set()).add(module(to, version.get(to))));
    }
    const app = { name: 'goonerspay-platform', version: run('git', 'rev-parse', 'HEAD') };
    uses.set(app.name, new Set([base.purl, ...files.map((f) => f.name)]));
    return list(app, [base, ...files, ...parts.values()], uses);
  },

  /** The release APK's modules. Those that are only a name for another one, or a table of versions, are left out. */
  android(components, metadata) {
    const files = new Map();
    for (const [, group, name, version, artifacts] of read(metadata).matchAll(/<component group="([^"]+)" name="([^"]+)" version="([^"]+)">([\s\S]*?)<\/component>/g)) {
      const file = artifacts.match(/<artifact name="[^"]+\.[aj]ar">\s*<sha256 value="([0-9a-f]{64})"/);
      if (file) files.set(`${group}:${name}:${version}`, file[1]);
    }
    const lines = read(components).trim().split('\n').map((l) => l.split(' '));
    const needs = new Map(lines.map(([module, ...used]) => [module, used]));
    const [bundle, number] = lines[0][0].split(':');
    const purl = (m) => { const [group, name, version] = m.split(':'); return `pkg:maven/${group}/${name}@${version}`; };
    const real = (m, seen = new Set()) => (files.has(m) ? [m] : seen.has(m) ? [] : (seen.add(m), needs.get(m) ?? []).flatMap((x) => real(x, seen)));
    const uses = new Map([...needs].filter(([m]) => files.has(m)).map(([m, used]) => [purl(m), new Set(used.flatMap((x) => real(x)).map(purl))]));
    uses.set(bundle, new Set(needs.get(lines[0][0]).flatMap((x) => real(x)).map(purl)));
    // okhttp is published as a name for okhttp-android here, and that is the name an advisory would use.
    const names = [...needs.keys()].filter((m) => !files.has(m));
    const parts = [...needs.keys()].filter((m) => files.has(m)).map((m) => {
      const [group, name, version] = m.split(':');
      const alias = names.filter((n) => needs.get(n).includes(m) && name.startsWith(n.split(':')[1] + '-'));
      return { type: 'library', group, name, version, hashes: hash(files.get(m)), purl: purl(m), ...(alias.length && { properties: alias.map((n) => ({ name: ALIAS, value: purl(n) })) }) };
    });
    return list({ name: bundle, version: number }, parts, uses);
  },

  /** The iPhone app's packages, each at the commit it is pinned to. */
  ios(project, resolved, graph) {
    const [, number] = must(read(project).match(/CFBundleShortVersionString: "([^"]+)"/), 'the project has no version');
    const [, bundle] = must(read(project).match(/PRODUCT_BUNDLE_IDENTIFIER: (\S+)/), 'the project has no bundle identifier');
    const purl = (url, version) => `pkg:swift/${url.replace(/^https:\/\//, '').replace(/\.git$/, '')}@${version}`;
    const parts = JSON.parse(read(resolved)).pins.map(({ identity, location, state }) => ({
      type: 'library', name: identity, version: must(state.version, `${identity} is not pinned to a version`), purl: purl(location, state.version),
      pedigree: { commits: [{ uid: state.revision, url: location }] },
    }));
    const uses = new Map();
    const walk = (node, name) => {
      uses.set(name, new Set(node.dependencies.map((d) => purl(d.url, d.version))));
      node.dependencies.forEach((d) => walk(d, purl(d.url, d.version)));
    };
    walk(JSON.parse(read(graph)), bundle);
    return list({ name: bundle, version: number }, parts, uses);
  },
};

/** What osv.dev knows about the components: only the public names and versions are sent. */
async function vulnerable(files) {
  const names = (c) => [c.purl, ...(c.properties ?? []).filter((p) => p.name === ALIAS).map((p) => p.value)];
  const purls = [...new Set(files.flatMap((f) => JSON.parse(read(f)).components.flatMap(names)).filter((p) => /^pkg:(maven|swift|golang)\//.test(p)))];
  const ask = async (path, body, tries = 4) => {
    const r = await fetch('https://api.osv.dev/v1/' + path, { method: body ? 'POST' : 'GET', body: body && JSON.stringify(body), signal: AbortSignal.timeout(20_000) }).catch((e) => e);
    if (r.ok) return r.json();
    if (tries === 1) throw new Error(`osv.dev: ${r.status ?? r.message}`);
    await new Promise((done) => setTimeout(done, 3000));
    return ask(path, body, tries - 1);
  };
  const { results } = await ask('querybatch', { queries: purls.map((purl) => ({ package: { purl } })) });
  must(results?.length === purls.length, 'osv.dev answered something else');
  const found = results.flatMap((r, i) => (r.vulns ?? []).map((v) => [purls[i], v.id]));
  for (const [purl, id] of found) console.log(`${id}  ${purl}\n    ${(await ask('vulns/' + id)).summary ?? ''}  https://osv.dev/vulnerability/${id}`);
  console.log(`${purls.length} published names, ${found.length} known vulnerabilities`);
  return found.length;
}

const [what, ...args] = process.argv.slice(2);
if (what === 'vulnerable' && args.length) process.exitCode = (await vulnerable(args)) ? 1 : 0;
else if (makers[what] && args.length) process.stdout.write(JSON.stringify(makers[what](...args), null, 2) + '\n');
else { console.error('usage: node sbom.mjs platform|android|ios|vulnerable <files>   (see the top of this file)'); process.exitCode = 2; }
