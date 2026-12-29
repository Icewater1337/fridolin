// Git: Fridolin's own git server (docs/GITSERVER.md). Which machine holds
// the repositories, each one with its original on GitHub or GitLab and how
// the two stand, what must not reach an original, and the access tokens.
// It follows GET /api/git, and each change answers that same data. A
// token is shown once, when it is made, and never kept in the page.

import { del, get, post, put } from '../app/api.js';
import { resource } from '../app/resources.js';
import { h, mount, paint, reconcile } from '../lib/dom.js';
import { errorMessage } from '../lib/errors.js';
import { fmtBytes, plural } from '../lib/format.js';
import { btn } from '../components/buttons.js';
import { callout, empty, kv, loading, mono, pageHeader, pill, timeAgo } from '../components/common.js';
import { confirmDialog, openDialog } from '../components/dialog.js';
import { field, linesArea, linesOf, nextId, select, textInput, toggle } from '../components/fields.js';
import { liveForm } from '../components/live-form.js';
import { toast } from '../components/toast.js';

/** @import { PageModule } from '../app/page.js' */
/** @import { Child } from '../lib/dom.js' */
/** @import { GitBackup, GitConflict, GitOrigin, GitOriginKind, GitProjects, GitRepo, GitServer, GitToken } from '../../types/api.js' */

const gitResource = resource('/api/git');

/** @type {Record<GitOriginKind, string>} */
const KINDS = { github: 'GitHub', gitlab: 'GitLab' };

/** @type {[GitBackup, string][]} */
const BACKUPS = [
  ['everywhere', 'Everywhere, the cloud too'],
  ['machines', 'Only my own machines'],
  ['off', 'No backup'],
];

/** @type {Record<GitBackup, string>} */
const BACKUP_WORDS = { everywhere: 'Everywhere', machines: 'Only my machines', off: 'No backup' };

const repoPath = (/** @type {string} */ name) => `/api/git/repos/${encodeURIComponent(name)}`;

/** A branch's or tag's name without refs/…. */
const shortRef = (/** @type {string} */ ref) => ref.replace(/^refs\/(heads|tags)\//, '');

export default /** @satisfies {PageModule} */ ({
  title: 'Git',
  render(root, ctx) {
    /** @type {GitServer | null} */
    let data = null;
    const refresh = () => gitResource.refresh();
    const now = () => /** @type {GitServer} */ (data);

    const main = h('div.page-stack', h('div.card', loading('Loading the git server…')));
    mount(root, pageHeader('Git', 'Fridolin’s own git server: repositories that live only here, and ones that stay in step with GitHub or GitLab.'), main);

    const notes = h('div.stack');
    const placeBox = h('div.region');
    const repoBox = h('div');
    const repoRows = h('tbody');
    const repoTable = h('div.card.flush.table-wrap', h('table.table',
      h('thead', h('tr', h('th', 'Repository'), h('th', 'Original'), h('th', 'State'), h('th', 'Backup copy'), h('th', ''))), repoRows));
    const checks = liveForm({
      build: buildChecks, edits: (/** @type {{emails: string[], words: string[]}} */ d) => d,
      staleNote: { title: 'The checks changed elsewhere', action: 'Load the new ones' },
    });
    const tokenBox = h('div');
    const tokenRows = h('tbody');
    const tokenTable = h('div.card.flush.table-wrap', h('table.table',
      h('thead', h('tr', h('th', 'For'), h('th', 'Opens'), h('th', 'Made'), h('th', 'Last used'), h('th', ''))), tokenRows));
    const layout = [
      notes,
      h('section.card', placeBox),
      h('section.section', h('div.card-head', h('h2.section-title', 'Repositories'),
        btn('Add a repository', { kind: 'primary', small: true, icon: 'plus', onClick: () => editRepo(null) })), repoBox),
      h('section.section', h('div.card-head', h('h2.section-title', 'Access tokens'),
        btn('New access token', { small: true, icon: 'key', onClick: newToken })), tokenBox),
      h('section.card',
        h('div.card-head', h('h2', 'What must not reach an original')),
        h('p.muted', 'Every push to a linked repository is checked before it goes on. One that has any of this in a new commit is refused, and none of it stays here either. What looks like a password or a key is always refused, unless a repository allows it.'),
        checks.el,
        h('div.actions', btn('Save', { kind: 'primary', icon: 'check', onClick: saveChecks }))),
    ];
    ctx.dirty = () => checks.dirty();

    ctx.follow(gitResource, (d) => {
      if (!d) return;
      data = d;
      if (!d.enabled) {
        paint(main, { off: true, error: d.host_error || '' }, renderOff);
        return;
      }
      paint(main, 'on', () => layout);
      paint(notes, { moving: d.moving, end: d.move_end, conflicts: conflictsOf(d), offline: !d.host_online, error: d.host_error, host: d.host_name }, () => renderNotes(d));
      paint(placeBox, { address: d.address, host: d.host, name: d.host_name, online: d.host_online, hosts: d.hosts, moving: !!d.moving }, () => renderPlace(d));
      if (d.repos.length) {
        paint(repoBox, 'list', () => repoTable);
        reconcile(repoRows, d.repos.map((r) => ({ ...r, unsafe: r.backup === 'machines' && !d.machine_target })), (r) => r.name, repoRow);
      } else {
        paint(repoBox, 'none', () => h('div.card', empty('No repositories yet', 'Make one that lives only here, or link a project of yours on GitHub or GitLab.')));
      }
      if (d.tokens.length) {
        paint(tokenBox, 'list', () => tokenTable);
        reconcile(tokenRows, d.tokens, (t) => t.id, tokenRow);
      } else {
        paint(tokenBox, 'none', () => h('p.muted.small', 'None yet. Git on a machine of yours signs in with one. FrIDE’s sandboxes get theirs by themselves.'));
      }
      checks.set({ emails: d.emails, words: d.words });
    }, () => (data && (data.moving || data.repos.some((r) => r.busy)) ? 2000 : 10000));

    // ── off ───────────────────────────────────────────────────────────

    /** @param {{error: string}} d */
    function renderOff({ error }) {
      return h('div.card',
        error ? callout('bad', 'The git server cannot run', error) : null,
        h('p', 'Your repositories on your own machines: some that nobody else holds, and some linked to a project on GitHub or GitLab, where every push goes on to the original. The machine that holds them is yours to pick, and they are in the backups.'),
        error ? null : h('div.actions', btn('Turn on', { kind: 'primary', icon: 'check', onClick: async () => {
          await put('/api/git', { enabled: true });
          await refresh();
        } })));
    }

    async function turnOff() {
      const ok = await confirmDialog({
        title: 'Turn the git server off?',
        message: 'Nobody can clone from it or push to it until you turn it on again. The repositories stay where they are.',
        confirm: 'Turn off', danger: true,
      });
      if (!ok) return;
      await put('/api/git', { enabled: false });
      await refresh();
    }

    // ── what needs you ────────────────────────────────────────────────

    /** @param {GitServer} d */
    function renderNotes(d) {
      const m = d.moving;
      return [
        m ? callout('info', `Moving to ${m.name}`, `${m.step}${m.all ? ` (${m.done} of ${m.all} done)` : ''}. Until it is done nobody can push.`) : null,
        !m && d.move_end ? callout('warn', null, d.move_end) : null,
        !m && !d.host_online ? callout('bad', `${d.host_name} is offline`,
          'It holds the repositories, so nobody can clone or push until it is back. If it does not come back, bring them up on the core from the backup copies.',
          h('div.actions', btn('Use the backup copies', { small: true, icon: 'backup', onClick: fromCopies }))) : null,
        d.host_online && d.host_error ? callout('bad', 'The repositories cannot be read', d.host_error) : null,
        ...conflictsOf(d).map(renderConflict),
      ];
    }

    /** @param {{repo: string, kind: GitOriginKind, conflict: GitConflict}} c */
    function renderConflict({ repo, kind, conflict }) {
      const ref = shortRef(conflict.ref);
      const there = KINDS[kind];
      const resolve = (/** @type {string} */ how) => async () => {
        await post(`${repoPath(repo)}/resolve`, { ref: conflict.ref, how });
        toast(`${ref} goes on`, 'ok');
        await refresh();
      };
      return callout('warn', `${repo}: ${ref} changed both here and on ${there}`,
        conflict.there
          ? `Neither side was overwritten. On ${there} it is at ${conflict.there.slice(0, 10)}, here at ${conflict.here.slice(0, 10)}. Either way it follows ${there} from now on; what should happen to the commits from here?`
          : `It was removed on ${there}, while new commits came in here. What should happen to them?`,
        h('div.actions',
          btn('Send them as a new branch', { small: true, kind: 'primary', title: `${ref}-fridolin-… on ${there}, for a pull request`, onClick: resolve('branch') }),
          btn('Keep them only here', { small: true, title: 'As the branch kept/…, which stays on this server', onClick: resolve('theirs') })));
    }

    async function fromCopies() {
      const d = now();
      const none = d.repos.filter((r) => !r.copy && !r.origin).map((r) => r.name);
      const ok = await confirmDialog({
        title: 'Bring the repositories up from the backup copies?',
        message: h('div',
          h('p', `The core holds them from then on. What was pushed to ${d.host_name} after a repository’s last copy is not in it; a linked one gets it from its original.`),
          none.length ? h('p.warn-text', `No copy, so lost unless ${d.host_name} comes back: ${none.join(', ')}.`) : null),
        confirm: 'Use the copies', danger: true,
      });
      if (!ok) return;
      await post('/api/git/move', { to: '', from_copies: true });
      await refresh();
    }

    // ── the machine ───────────────────────────────────────────────────

    /** @param {GitServer} d */
    function renderPlace(d) {
      /** @type {[string, string][]} */
      const machines = [['', 'The core'], ...d.hosts.map((n) => /** @type {[string, string]} */ ([n.id, n.why ? `${n.name} (${n.why})` : n.name]))];
      if (d.host && !machines.some(([id]) => id === d.host)) machines.push([d.host, d.host_name]);
      const machine = select(machines, d.host, { disabled: !!d.moving });
      for (const o of machine.querySelectorAll('option')) o.disabled = d.hosts.some((n) => n.id === o.value && n.why && n.id !== d.host);
      const move = btn('Move the repositories', { icon: 'send', disabled: true, onClick: () => moveTo(machine.value) });
      machine.addEventListener('change', () => { move.disabled = machine.value === d.host; });
      return [
        h('div.card-head', h('h2', 'Where they live'), d.host_online ? pill('Running', 'ok') : pill('Offline', 'bad')),
        kv([['Address', d.address ? mono(`${d.address}<name>.git`) : h('span.muted', 'none until the tailnet is up')]]),
        field({ label: 'Machine that holds the repositories', control: machine,
          help: 'The address stays the same, whichever it is. While that machine is off, so is the git server.' }),
        h('div.actions', move, btn('Turn off', { onClick: turnOff })),
      ];
    }

    /** @param {string} to */
    async function moveTo(to) {
      const d = now();
      const name = to ? (d.hosts.find((n) => n.id === to) || { name: to }).name : 'the core';
      const ok = await confirmDialog({
        title: `Move the repositories to ${name}?`,
        message: h('div',
          h('p', `Every repository is copied from ${d.host_name || 'the core'} to ${name}, compared, and only then used from there. Until that is done nobody can push.`),
          h('p.muted.small', 'The old machine keeps its copies in the trash for 30 days.')),
        confirm: 'Move',
      });
      if (!ok) return;
      await post('/api/git/move', { to });
      await refresh();
    }

    // ── the repositories ──────────────────────────────────────────────

    /** @param {GitRepo & {unsafe: boolean}} r */
    function repoRow(r) {
      const size = [plural(r.branches, 'branch', 'branches'), r.tags ? plural(r.tags, 'tag') : '', r.bytes ? fmtBytes(r.bytes) : ''].filter(Boolean).join(' · ');
      return h('tr',
        h('td', h('strong', r.name), r.description ? h('div.small', r.description) : null, h('div.muted.small', size, r.last ? [' · last commit ', timeAgo(r.last)] : null)),
        h('td', r.origin ? originLink(r.origin) : h('span.muted', 'Only here')),
        h('td', repoState(r)),
        h('td', copyState(r)),
        h('td.right',
          r.origin ? btn('Sync', { small: true, icon: 'refresh', title: 'Exchange it with its original now', onClick: async () => { await post(`${repoPath(r.name)}/sync`); await refresh(); } }) : null,
          btn('Clone', { small: true, icon: 'copy', disabled: !r.url, onClick: () => { showClone(r); } }),
          btn('Edit', { small: true, icon: 'edit', onClick: () => editRepo(r) }),
          btn('Remove', { small: true, kind: 'danger', icon: 'trash', onClick: () => removeRepo(r) })));
    }

    /** @param {GitRepo} r */
    function showClone(r) {
      const lines = r.origin
        ? [`git clone ${r.origin.url}`, `cd ${r.origin.url.replace(/^.*\/|\.git$/g, '')}`, `git remote set-url --push origin ${r.url}`]
        : [`git clone ${r.url}`];
      return openDialog({
        title: `Clone ${r.name}`,
        body: h('div',
          r.origin ? h('p', `Fetch from ${KINDS[r.origin.kind]} and push through Fridolin, so that every tool still finds the project there:`) : null,
          lines.map((l) => h('p', mono(l, { copy: true }))),
          h('p.muted.small', 'Git asks for a user name, any will do, and a password: an access token.')),
      });
    }

    /** @param {GitRepo} r */
    async function removeRepo(r) {
      const ok = await confirmDialog({
        title: `Remove ${r.name}?`,
        message: h('div',
          h('p', r.origin ? `Its original on ${KINDS[r.origin.kind]} stays as it is.` : h('strong', 'It lives only here: nobody else has it.')),
          h('p.muted.small', 'The machine that holds it keeps it in the trash for 30 days. Its backup copy goes.')),
        confirm: 'Remove', danger: true,
      });
      if (!ok) return;
      await del(repoPath(r.name));
      toast(`${r.name} removed`, 'ok');
      await refresh();
    }

    /**
     * The dialog for r's settings, or for a new repository.
     * @param {GitRepo | null} r
     */
    async function editRepo(r) {
      const origin = r && r.origin;
      const kind = select([['', 'It lives only here'], ['github', 'A project on GitHub'], ['gitlab', 'A project on GitLab']], origin ? origin.kind : '');
      const listId = nextId('projects');
      const list = h('datalist', { id: listId });
      const project = textInput({ value: origin ? origin.project : '', placeholder: 'owner/name', class: 'mono', list: listId });
      const why = h('div.help.warn-text', { hidden: true });
      const name = textInput({ value: r ? r.name : '', placeholder: 'notes', class: 'mono' });
      const description = textInput({ value: (r && r.description) || '' });
      const backup = select(BACKUPS, r ? r.backup : 'everywhere');
      const keep = linesArea(r ? r.keep : [], { rows: 2, placeholder: 'wip/*' });
      const emails = linesArea(r ? r.allow_emails : [], { rows: 2, placeholder: 'you@example.com' });
      const secrets = toggle({ checked: !!r && r.secrets_ok, label: 'Let through what looks like a password or a key' });
      const projectBox = h('div', field({ label: 'Project', control: project }), list, why);
      const linkedBox = h('div.settings-fields',
        field({ label: 'Branches that stay here', control: keep, help: ['One pattern a line. Every other branch goes to the original. ', mono('*'), ' stands for any part of a name.'] }),
        field({ label: 'Commit emails it may have', control: emails, help: 'Though the list of emails that must not reach an original has them.' }),
        secrets);

      /** @type {GitProjects['projects']} */
      let projects = [];
      /** @type {Record<string, string>} */
      let problems = {};
      let backupPicked = false;
      const backupWas = r ? r.backup : 'everywhere';
      backup.addEventListener('change', () => { backupPicked = true; });
      const show = () => {
        projectBox.hidden = linkedBox.hidden = !kind.value;
        name.placeholder = kind.value ? 'as the project is called' : 'notes';
        // Work on a GitLab of your own stays off the cloud, unless you say so.
        const newOnGitLab = kind.value === 'gitlab' && !(origin && origin.kind === 'gitlab');
        if (!backupPicked) backup.value = newOnGitLab && backupWas === 'everywhere' ? 'machines' : backupWas;
        const problem = problems[kind.value] || '';
        why.textContent = problem && `The list of your projects did not load: ${problem}`;
        why.hidden = !problem;
        mount(list, projects.filter((p) => p.kind === kind.value && !p.linked).map((p) => h('option', { value: p.project })));
      };
      kind.addEventListener('change', show);
      show();
      get('/api/git/projects', { signal: ctx.signal, timeout: 60000 }).then((p) => {
        projects = p.projects;
        problems = { github: p.github_error || '', gitlab: p.gitlab_error || '' };
        show();
      }, (e) => {
        problems = { github: errorMessage(e), gitlab: errorMessage(e) };
        show();
      });

      const save = async () => {
        const to = { kind: kind.value, project: kind.value ? project.value.trim() : '' };
        if (to.kind && !/^[^/\s]+(\/[^/\s]+)+$/.test(to.project)) {
          toast('Name the project with its owner: owner/name', 'warn');
          return false;
        }
        if (!to.kind && !r && !name.value.trim()) {
          toast('Give the repository a name', 'warn');
          return false;
        }
        const same = to.kind === (origin ? origin.kind : '') && (!to.kind || to.project === (origin && origin.project));
        if (r && origin && !same) {
          const ok = await confirmDialog({
            title: to.kind ? 'Link it to another project?' : `Unlink it from ${KINDS[origin.kind]}?`,
            message: `Pushes no longer go to ${origin.project}, and what changes there no longer comes here. Both sides keep what they have.`,
            confirm: to.kind ? 'Link' : 'Unlink', danger: true,
          });
          if (!ok) return false;
        }
        const body = {
          description: description.value.trim(), backup: backup.value,
          ...(same && r ? {} : { origin: to }),
          ...(to.kind ? { keep: linesOf(keep), allow_emails: linesOf(emails), secrets_ok: secrets.input.checked } : {}),
        };
        if (r) await put(repoPath(r.name), body);
        else await post('/api/git/repos', { name: name.value.trim(), ...body }, { timeout: 60000 });
        return true;
      };
      const saved = await openDialog({
        title: r ? `Edit ${r.name}` : 'Add a repository',
        body: h('div.settings-fields',
          field({ label: 'Where its original is', control: kind }),
          projectBox,
          r ? null : field({ label: 'Name here', control: name, help: 'Lower-case letters, digits, dots, dashes and underscores.' }),
          field({ label: 'Description', tag: 'optional', control: description }),
          field({ label: 'Backup copy', control: backup, help: 'Only my own machines: the copy never goes to the cloud, only to a node that keeps backups with the data folder.' }),
          linkedBox),
        actions: [{ label: 'Cancel', value: null }, { label: r ? 'Save' : 'Add', kind: 'primary', onClick: save }],
      });
      if (!saved) return;
      toast(r ? 'Saved' : 'Repository added', 'ok', { timeout: 2000 });
      await refresh();
    }

    // ── the checks ────────────────────────────────────────────────────

    /** @param {{emails: string[], words: string[]}} d */
    function buildChecks(d) {
      const emails = linesArea(d.emails, { rows: 3, placeholder: '*@example.com' });
      const words = linesArea(d.words, { rows: 3 });
      return {
        el: h('div.settings-fields',
          field({ label: 'Commit emails', control: emails, help: ['One a line. ', mono('*'), ' stands for any part of an address.'] }),
          field({ label: 'Words', control: words, help: 'One a line, in a commit message or an added line. Capitals make no difference.' })),
        value: () => ({ emails: linesOf(emails), words: linesOf(words) }),
      };
    }

    async function saveChecks() {
      const f = checks.form();
      if (!f) return;
      await put('/api/git', f.value());
      checks.saved();
      toast('Saved', 'ok', { timeout: 2000 });
      await refresh();
    }

    // ── the tokens ────────────────────────────────────────────────────

    /** @param {GitToken} t */
    function tokenRow(t) {
      return h('tr',
        h('td', h('strong', t.name)),
        h('td', t.repos.length ? t.repos.join(', ') : 'Every repository', h('div.muted.small', t.write ? 'to read and push' : 'only to read')),
        h('td', timeAgo(t.created)),
        h('td', t.last_used ? timeAgo(t.last_used) : h('span.muted', 'never')),
        h('td.right', btn('Remove', { small: true, kind: 'danger', icon: 'trash', onClick: async () => {
          const ok = await confirmDialog({ title: `Remove the token for ${t.name}?`, message: 'Git with this token is refused from then on.', confirm: 'Remove', danger: true });
          if (!ok) return;
          await del(`/api/git/tokens/${encodeURIComponent(t.id)}`);
          await refresh();
        } })));
    }

    async function newToken() {
      const name = textInput({ placeholder: 'laptop' });
      const write = toggle({ checked: true, label: 'It may push' });
      const repos = now().repos.map((r) => ({ name: r.name, box: toggle({ label: r.name }) }));
      const picked = () => repos.filter((r) => r.box.input.checked).map((r) => r.name);
      const token = await openDialog({
        title: 'New access token',
        body: h('div.settings-fields',
          field({ label: 'What it is for', control: name, help: 'A machine or a person: pushes carry this name in the audit log.' }),
          write,
          repos.length ? field({ label: 'Repositories', control: h('div.stack', repos.map((r) => r.box)), help: 'None picked: every repository, also ones you add later.' }) : null),
        actions: [{ label: 'Cancel', value: null }, { label: 'Make it', kind: 'primary', onClick: async () => {
          if (!name.value.trim()) {
            toast('Say what the token is for', 'warn');
            return false;
          }
          const made = await post('/api/git/tokens', { name: name.value.trim(), repos: picked(), write: write.input.checked });
          return made.token;
        } }],
      });
      if (!token) return;
      await refresh();
      await openDialog({
        title: 'Your new token',
        body: h('div', h('p', 'Git asks for it as the password; any user name will do. It is shown only now.'), h('p', mono(String(token), { copy: true }))),
        actions: [{ label: 'I have it', kind: 'primary', value: true }],
      });
    }
  },
});

/** @param {GitServer} d */
function conflictsOf(d) {
  return d.repos.flatMap((r) => ((r.origin && r.sync && r.sync.conflicts) || []).map((conflict) => ({ repo: r.name, kind: /** @type {GitOrigin} */ (r.origin).kind, conflict })));
}

/** @param {GitOrigin} o */
function originLink(o) {
  return h('span', h('span.muted.small', KINDS[o.kind], ' '), h('a', { href: o.url.replace(/\.git$/, ''), target: '_blank', rel: 'noopener noreferrer' }, o.project));
}

/**
 * How a repository stands, with its original.
 * @param {GitRepo} r
 * @returns {Child}
 */
function repoState(r) {
  const s = r.sync;
  if (r.busy) return [pill(r.busy, 'info')];
  if (r.missing) return [pill('Not there', 'bad'), h('div.small.warn-text', r.missing)];
  if (!r.origin) return pill('Ready', 'ok');
  if (r.error) return [pill('Not in step', 'bad'), h('div.small.warn-text', r.error)];
  if (!s) return pill('Not asked yet', 'neutral');
  const waiting = s.waiting || [];
  if ((s.conflicts || []).length) return [pill('Changed on both sides', 'warn'), h('div.muted.small', timeAgo(s.at))];
  if (waiting.length) return [pill(`${plural(waiting.length, 'branch', 'branches')} waiting`, 'warn'), h('div.small', waiting.map((w) => shortRef(w.ref)).join(', ')), waiting[0].why ? h('div.muted.small', waiting[0].why) : null];
  if (s.unreachable) return [pill('Original not reached', 'warn'), h('div.muted.small', s.unreachable)];
  return [pill('In step', 'ok'), h('div.muted.small', timeAgo(s.at))];
}

/**
 * Its backup copy, and whether that is safe anywhere.
 * @param {GitRepo & {unsafe: boolean}} r
 * @returns {Child}
 */
function copyState(r) {
  if (r.backup === 'off') return h('span.muted', BACKUP_WORDS.off);
  return [
    BACKUP_WORDS[r.backup],
    h('div.muted.small', r.copy ? ['copied ', timeAgo(r.copy.at), r.copy.bytes ? ` · ${fmtBytes(r.copy.bytes)}` : ''] : 'no copy yet'),
    r.copy_error ? h('div.small.warn-text', r.copy_error) : null,
    r.unsafe ? h('div.small.warn-text', 'On the core alone: no node keeps backups with the data folder (Vault → Backup targets).') : null,
  ];
}
