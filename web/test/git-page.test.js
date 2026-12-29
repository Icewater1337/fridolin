import { test } from 'node:test';
import assert from 'node:assert/strict';
import { installDom } from './fake-dom.js';
import { serve, settle, type, noConsoleErrors } from './serve.js';
import { h } from '../assets/lib/dom.js';
import { createPage } from '../assets/app/page.js';
import { resource } from '../assets/app/resources.js';
import page from '../assets/pages/git.js';

/** @import { GitProjects, GitRepo, GitServer } from '../types/api.js' */

const ADDRESS = 'https://core.example.ts.net/git/';

/** @returns {GitRepo} */
const repo = (over = {}) => ({
  name: 'notes', url: `${ADDRESS}notes.git`, keep: [], allow_emails: [], secrets_ok: false, backup: 'everywhere', branches: 1, tags: 0, bytes: 2048, head: 'refs/heads/main',
  copy: { digest: 'd', at: '2026-12-29T08:00:00Z', bytes: 1024 }, ...over,
});

const app = (over = {}) => repo({
  name: 'app', url: `${ADDRESS}app.git`, origin: { kind: 'github', project: 'you/app', url: 'https://github.com/you/app.git' }, sync: { at: '2026-12-29T08:00:00Z' }, ...over,
});

/** @returns {GitServer} */
const server = (over = {}) => ({
  enabled: true, address: ADDRESS, host: '', host_name: 'the core', host_online: true, machine_target: true, emails: [], words: [],
  hosts: [{ id: 'n1', name: 'mini', online: true }, { id: 'n2', name: 'old', online: false, why: 'it is offline' }],
  repos: [repo(), app()], tokens: [{ id: 't1', name: 'laptop', repos: [], write: true, created: '2026-12-28T08:00:00Z' }], ...over,
});

/** @type {GitProjects} */
const PROJECTS = { projects: [{ kind: 'github', project: 'you/app', linked: 'app' }, { kind: 'github', project: 'you/other' }, { kind: 'gitlab', project: 'group/sub/tool' }], gitlab_error: 'GitLab does not answer' };

const button = (root, label) => root.querySelectorAll('button').find((b) => b.textContent === label);
const dialog = () => document.querySelectorAll('dialog').at(-1);
/** @type {(root: any, label: string) => any} */
const control = (root, label) => {
  const l = root.querySelectorAll('label').find((x) => x.textContent.startsWith(label));
  return l && document.getElementById(l.getAttribute('for'));
};
const pick = (sel, value) => { sel.value = value; sel.dispatchEvent(new Event('change', { bubbles: true })); };

/**
 * @param {import('node:test').TestContext} t
 * @param {GitServer} first
 */
async function openPage(t, first) {
  t.mock.timers.enable({ apis: ['setTimeout', 'Date'], now: new Date('2026-12-29T09:00:00Z') });
  installDom();
  noConsoleErrors(t);
  const bridge = { data: first };
  const calls = serve(t, (path, init) => {
    if (path === '/api/git/projects') return PROJECTS;
    if (path === '/api/git/tokens' && init.method === 'POST') return { token: 'made-up-token', git: bridge.data };
    return bridge.data;
  });
  const root = h('div');
  document.body.append(root);
  const ctx = createPage();
  t.after(() => ctx.destroy());
  page.render(root, ctx);
  await resource('/api/git').refresh();
  await settle();
  const sent = () => calls.filter((c) => c.method !== 'GET').map((c) => ({ method: c.method, path: c.path, body: c.body }));
  /** @param {GitServer} next */
  const poll = async (next) => { bridge.data = next; await resource('/api/git').refresh(); await settle(); };
  return { root, ctx, sent, poll };
}

test('the server is off until it is turned on, and says when it cannot run', async (t) => {
  const { root, sent, poll } = await openPage(t, server({ enabled: false, repos: [], tokens: [] }));
  assert.equal(button(root, 'Add a repository'), undefined);
  button(root, 'Turn on').click();
  await settle();
  assert.deepEqual(sent(), [{ method: 'PUT', path: '/api/git', body: { enabled: true } }]);
  await poll(server({ enabled: false, repos: [], tokens: [], host_error: 'the git server is off: its server.json cannot be read' }));
  assert.match(root.textContent, /server\.json cannot be read/);
  assert.equal(button(root, 'Turn on'), undefined);
});

test('the repositories show their original, how they stand and their copy', async (t) => {
  const { root, poll } = await openPage(t, server());
  let rows = root.querySelectorAll('tbody tr');
  assert.match(rows[0].textContent, /notes.*1 branch.*Only here.*Everywhere/);
  assert.equal(button(rows[0], 'Sync'), undefined, 'nothing to exchange it with');
  assert.match(rows[1].textContent, /GitHub you\/app.*In step/);
  assert.equal(rows[1].querySelector('a').getAttribute('href'), 'https://github.com/you/app');
  await poll(server({ machine_target: false, repos: [
    repo({ backup: 'machines' }), app({ sync: { at: '2026-12-29T08:00:00Z', waiting: [{ ref: 'refs/heads/feature/x', why: 'GitHub does not answer' }] } }),
    app({ name: 'b', error: 'the original does not accept Fridolin’s sign-in' }), app({ name: 'c', missing: 'mini does not have it' }), app({ name: 'd', busy: 'syncing' }),
  ] }));
  rows = root.querySelectorAll('tbody tr');
  assert.match(rows[0].textContent, /On the core alone/);
  assert.match(rows[1].textContent, /1 branch waiting.*feature\/x.*GitHub does not answer/);
  assert.match(rows[2].textContent, /Not in step.*does not accept/);
  assert.match(rows[3].textContent, /Not there.*mini does not have it/);
  assert.match(rows[4].textContent, /syncing/);
});

test('a branch both sides changed asks how it goes on', async (t) => {
  const conflict = { ref: 'refs/heads/feature/x', here: 'a'.repeat(40), there: 'b'.repeat(40) };
  const { root, sent } = await openPage(t, server({ repos: [app({ sync: { at: '2026-12-29T08:00:00Z', conflicts: [conflict] } })] }));
  assert.match(root.querySelector('.callout.warn').textContent, /app: feature\/x changed both here and on GitHub/);
  button(root, 'Keep them only here').click();
  await settle();
  button(root, 'Send them as a new branch').click();
  await settle();
  assert.deepEqual(sent().map((c) => [c.path, c.body]), [
    ['/api/git/repos/app/resolve', { ref: 'refs/heads/feature/x', how: 'theirs' }],
    ['/api/git/repos/app/resolve', { ref: 'refs/heads/feature/x', how: 'branch' }],
  ]);
});

test('a repository is added alone or linked, GitLab’s off the cloud unless told', async (t) => {
  const { root, sent } = await openPage(t, server());
  button(root, 'Add a repository').click();
  await settle();
  let d = dialog();
  button(d, 'Add').click();
  await settle();
  assert.equal(sent().length, 0, 'not without a name');
  type(control(d, 'Name here'), 'diary');
  button(d, 'Add').click();
  await settle();
  assert.deepEqual(sent().at(-1), { method: 'POST', path: '/api/git/repos', body: { name: 'diary', description: '', backup: 'everywhere', origin: { kind: '', project: '' } } });

  button(root, 'Add a repository').click();
  await settle();
  d = dialog();
  pick(control(d, 'Where its original is'), 'github');
  assert.deepEqual(d.querySelectorAll('datalist option').map((o) => o.getAttribute('value') || o.value), ['you/other'], 'not the one that is linked already');
  pick(control(d, 'Where its original is'), 'gitlab');
  assert.match(d.textContent, /did not load: GitLab does not answer/);
  type(control(d, 'Project'), 'tool');
  button(d, 'Add').click();
  await settle();
  assert.equal(sent().length, 1, 'a project has an owner');
  type(control(d, 'Project'), 'group/sub/tool');
  type(control(d, 'Branches that stay here'), 'wip/*\n\nmine');
  button(d, 'Add').click();
  await settle();
  assert.deepEqual(sent().at(-1).body, { name: '', description: '', backup: 'machines', origin: { kind: 'gitlab', project: 'group/sub/tool' }, keep: ['wip/*', 'mine'], allow_emails: [], secrets_ok: false });
});

test('editing leaves the link alone, and unlinking asks first', async (t) => {
  const { root, sent } = await openPage(t, server());
  const edit = () => button(root.querySelectorAll('tbody tr')[1], 'Edit');
  edit().click();
  await settle();
  type(control(dialog(), 'Description'), 'The app');
  button(dialog(), 'Save').click();
  await settle();
  assert.deepEqual(sent().at(-1), { method: 'PUT', path: '/api/git/repos/app', body: { description: 'The app', backup: 'everywhere', keep: [], allow_emails: [], secrets_ok: false } });
  edit().click();
  await settle();
  pick(control(dialog(), 'Where its original is'), '');
  button(dialog(), 'Save').click();
  await settle();
  assert.match(dialog().textContent, /Unlink it from GitHub\?/);
  button(dialog(), 'Unlink').click();
  await settle();
  assert.deepEqual(sent().at(-1).body, { description: '', backup: 'everywhere', origin: { kind: '', project: '' } });
});

test('linked to GitLab later, a repository’s copy leaves the cloud unless told', async (t) => {
  const { root, sent } = await openPage(t, server());
  const where = () => control(dialog(), 'Where its original is');
  const open = async () => { button(root.querySelectorAll('tbody tr')[0], 'Edit').click(); await settle(); };
  await open();
  pick(where(), 'gitlab');
  assert.equal(control(dialog(), 'Backup copy').value, 'machines');
  pick(where(), '');
  assert.equal(control(dialog(), 'Backup copy').value, 'everywhere', 'as it was');
  pick(where(), 'gitlab');
  type(control(dialog(), 'Project'), 'group/sub/tool');
  button(dialog(), 'Save').click();
  await settle();
  assert.equal(sent().at(-1).body.backup, 'machines');
  await open();
  pick(control(dialog(), 'Backup copy'), 'everywhere');
  pick(where(), 'gitlab');
  assert.equal(control(dialog(), 'Backup copy').value, 'everywhere', 'what one picked stays');
});

test('the repositories move to another machine, or come up from the copies', async (t) => {
  const { root, sent, poll } = await openPage(t, server());
  const machine = control(root, 'Machine that holds');
  assert.ok(button(root, 'Move the repositories').disabled);
  pick(machine, 'n1');
  button(root, 'Move the repositories').click();
  await settle();
  button(dialog(), 'Move').click();
  await settle();
  assert.deepEqual(sent().at(-1), { method: 'POST', path: '/api/git/move', body: { to: 'n1' } });
  await poll(server({ moving: { to: 'n1', name: 'mini', start: '2026-12-29T08:59:00Z', step: 'Copying app', done: 1, all: 2 } }));
  assert.match(root.textContent, /Moving to mini.*Copying app \(1 of 2 done\)/);
  await poll(server({ host: 'n1', host_name: 'mini', host_online: false, repos: [repo({ copy: undefined }), app()] }));
  assert.match(root.textContent, /mini is offline/);
  button(root, 'Use the backup copies').click();
  await settle();
  assert.match(dialog().textContent, /No copy, so lost unless mini comes back: notes\./);
  button(dialog(), 'Use the copies').click();
  await settle();
  assert.deepEqual(sent().at(-1).body, { to: '', from_copies: true });
});

test('an access token is shown once', async (t) => {
  const { root, sent } = await openPage(t, server());
  button(root, 'New access token').click();
  await settle();
  const d = dialog();
  type(control(d, 'What it is for'), 'tablet');
  d.querySelectorAll('input').find((i) => i.getAttribute('type') === 'checkbox' && i.parentNode.textContent === 'notes').checked = true;
  button(d, 'Make it').click();
  await settle();
  assert.deepEqual(sent().at(-1), { method: 'POST', path: '/api/git/tokens', body: { name: 'tablet', repos: ['notes'], write: true } });
  assert.match(dialog().textContent, /made-up-token/);
  button(dialog(), 'I have it').click();
  await settle();
  assert.doesNotMatch(document.body.textContent, /made-up-token/);
});

test('the checks are saved, and a poll does not lose edits', async (t) => {
  const { root, ctx, sent, poll } = await openPage(t, server({ emails: ['*@example.com'] }));
  type(control(root, 'Words'), 'Contoso');
  await poll(server({ emails: ['*@example.com'], repos: [] }));
  assert.equal(control(root, 'Words').value, 'Contoso');
  assert.ok(ctx.dirty());
  button(root, 'Save').click();
  await settle();
  assert.deepEqual(sent().at(-1), { method: 'PUT', path: '/api/git', body: { emails: ['*@example.com'], words: ['Contoso'] } });
});
