// The Chat tab: the owner's DM with the brain that takes DMs, the same
// chat as on WhatsApp. Typed messages and voice messages go in as the
// owner's; asks pending in the chat show as buttons.

import { blobUrl, download, post, upload } from '../app/api.js';
import { resource } from '../app/resources.js';
import { markdownNodes } from '../components/markdown.js';
import { h, mount, reconcile } from '../lib/dom.js';
import { errorMessage } from '../lib/errors.js';
import { relTime } from '../lib/format.js';
import { recordingType } from './model.js';
import { askCard } from './questions.js';

/** @import { AppChat, AppChatLine } from '../../types/api.js' */

// Links in the brain's Markdown to its own pages and files lead nowhere
// in the app yet: they stay text.
const LINKS = { page: () => '#chat', file: () => '#chat', image: () => '' };

// The most files the bridge takes in one message (httpapi's maxAttachFiles).
const MAX_FILES = 10;

const mediaPath = (/** @type {string} */ name) => `/api/app/media/${encodeURIComponent(name)}`;

/** Thumbnails already fetched, by file name: the chat polls, so a bubble is built again and again. @type {Map<string, Promise<string>>} */
const thumbs = new Map();

/**
 * A sent picture as a thumbnail (its bytes come signed in, as a blob).
 * @param {string} name
 */
function thumb(name) {
  const img = h('img.thumb.pending', { alt: name, loading: 'lazy' });
  let url = thumbs.get(name);
  if (!url) { url = blobUrl(mediaPath(name)); thumbs.set(name, url); }
  url.then((u) => { img.src = u; img.classList.remove('pending'); }, () => { thumbs.delete(name); img.replaceWith(h('span.file', `📎 ${name}`)); });
  return img;
}

/**
 * A line of the chat.
 * @param {AppChatLine} l
 */
function bubble(l) {
  const files = (l.files || []).map((f) => {
    if (f.voice) return h('span.file', '🎤 Voice message');
    if (f.image) return thumb(f.name);
    return h('button.file', { type: 'button', title: 'Download', onclick: () => download(mediaPath(f.name), f.name).catch(() => {}) }, `📎 ${f.name}`);
  });
  const body = l.who === 'brain' && l.doc ? h('div.md', markdownNodes(l.doc, LINKS)) : h('div.plain', l.text);
  return h(`div.msg.from-${l.who}`, h('div.bubble', l.text ? body : null, files), h('time.when', { datetime: l.at, title: l.at }, relTime(l.at)));
}

/**
 * The Chat tab in root; returns the function that leaves it.
 * @param {HTMLElement} root
 */
export function chatView(root) {
  const chat = resource('/api/app/chat?limit=150');
  const title = h('h1.view-title', 'Chat');
  const sub = h('span.view-sub');
  const list = h('div.msgs', { role: 'log', 'aria-live': 'polite' });
  const pending = h('div.msgs-pending');
  const asks = h('div.asks');
  const typing = h('div.typing', { hidden: true }, h('span'), h('span'), h('span'), h('em', 'thinking'));
  const scroller = h('div.scroll', list, pending, typing, asks);
  const status = h('p.composer-status', { role: 'status' });

  const text = h('textarea.field.composer-text', { rows: 1, placeholder: 'Message Fridolin', 'aria-label': 'Message' });
  const send = h('button.icon-btn.send', { type: 'submit', 'aria-label': 'Send' }, '➤');
  const mic = h('button.icon-btn.mic', { type: 'button', 'aria-label': 'Record a voice message' }, '🎤');
  const clip = h('button.icon-btn.clip', { type: 'button', 'aria-label': 'Attach a picture or file' }, '📎');
  const picker = h('input', { type: 'file', multiple: true, hidden: true });
  const strip = h('div.attach-strip');
  const form = h('form.composer', { onsubmit: (/** @type {Event} */ e) => { e.preventDefault(); say(); } }, clip, picker, mic, text, send);

  /** Files chosen and not sent yet. @type {File[]} */
  let queued = [];
  function showQueued() {
    mount(strip, queued.map((f) => h('div.attach-chip', h('span', f.name),
      h('button', { type: 'button', 'aria-label': `Remove ${f.name}`, onclick: () => { queued = queued.filter((q) => q !== f); showQueued(); } }, '×'))));
  }
  clip.addEventListener('click', () => picker.click());
  picker.addEventListener('change', () => { queued.push(...Array.from(picker.files || [])); picker.value = ''; showQueued(); });
  // A picture pasted into the box (a screenshot on a desktop) is attached too.
  text.addEventListener('paste', (e) => {
    const pasted = Array.from(e.clipboardData?.files || []);
    if (!pasted.length) return;
    e.preventDefault();
    queued.push(...pasted.map((f, i) => (f.name && f.name !== 'image.png' ? f : new File([f], `pasted-${Date.now()}-${i}.${f.type.split('/')[1] || 'png'}`, { type: f.type }))));
    showQueued();
  });

  text.addEventListener('keydown', (e) => {
    if (e.key === 'Enter' && !e.shiftKey && !e.isComposing) { e.preventDefault(); say(); }
  });
  text.addEventListener('input', () => { text.style.height = 'auto'; text.style.height = `${Math.min(text.scrollHeight, 160)}px`; });

  /** Texts sent that the history does not show yet. @type {string[]} */
  let sent = [];
  let uploading = false;
  async function say() {
    if (uploading) return; // as Send, which is disabled meanwhile
    const t = text.value.trim();
    if (queued.length) return sayFiles(t);
    if (!t) return;
    text.value = '';
    text.style.height = 'auto';
    sent.push(t);
    showPending();
    try {
      await post('/api/app/chat', { text: t });
      status.textContent = '';
      chat.refresh();
    } catch (e) {
      sent = sent.filter((s) => s !== t);
      text.value = t;
      showPending();
      status.textContent = errorMessage(e);
    }
  }
  /** @param {string} t */
  async function sayFiles(t) {
    if (queued.length > MAX_FILES) {
      status.textContent = `At most ${MAX_FILES} files in one message: remove ${queued.length - MAX_FILES}.`;
      return;
    }
    // What is picked or typed while this uploads stays for the next message.
    const files = queued;
    queued = [];
    showQueued();
    uploading = true;
    send.disabled = true;
    status.textContent = `Sending ${files.length === 1 ? files[0].name : `${files.length} files`}…`;
    try {
      await upload('/api/app/attach', files, { fields: { text: t } });
      if (text.value.trim() === t) {
        text.value = '';
        text.style.height = 'auto';
      }
      status.textContent = '';
      chat.refresh();
    } catch (e) {
      queued = [...files, ...queued];
      showQueued();
      status.textContent = errorMessage(e);
    } finally {
      uploading = false;
      send.disabled = false;
    }
  }
  function showPending() {
    mount(pending, sent.map((t) => h('div.msg.from-owner.sending', h('div.bubble', h('div.plain', t)), h('span.when', 'sending…'))));
    toBottom(true);
  }

  /** @param {boolean} force */
  function toBottom(force) {
    if (force || scroller.scrollHeight - scroller.scrollTop - scroller.clientHeight < 120) scroller.scrollTop = scroller.scrollHeight;
  }

  const recorder = voiceRecorder(mic, status, () => chat.refresh());

  const unfollow = chat.follow((/** @type {AppChat} */ c) => {
    sub.textContent = c.brain ? `with ${c.brain_name || c.brain}` : 'no brain takes your DMs yet';
    const seen = new Set(c.lines.filter((l) => l.who === 'owner').map((l) => l.text));
    sent = sent.filter((t) => !seen.has(t));
    showPending();
    reconcile(list, c.lines, (l) => `${l.at}|${l.who}|${l.text.slice(0, 64)}`, bubble);
    typing.hidden = !c.working;
    reconcile(asks, c.asks, (q) => q.id, (q) => askCard(q, () => chat.refresh()));
    if (!c.lines.length && !sent.length) mount(list, h('p.empty', 'Say hello: this is the same chat as your WhatsApp DM with Fridolin.'));
    toBottom(false);
  }, 2500);

  mount(root, h('section.view.chat', h('header.view-head', title, sub), scroller, status, strip, form));
  requestAnimationFrame(() => toBottom(true));
  return () => { unfollow(); recorder.stop(); };
}

/**
 * The mic button: press to record, press again to send.
 * @param {HTMLButtonElement} btn
 * @param {HTMLElement} status
 * @param {() => void} done
 */
function voiceRecorder(btn, status, done) {
  /** @type {MediaRecorder | null} */
  let rec = null;
  /** @type {Blob[]} */
  let parts = [];
  let cancelled = false;
  const type = typeof MediaRecorder === 'undefined' ? '' : recordingType((t) => MediaRecorder.isTypeSupported(t));
  if (!type || !navigator.mediaDevices) {
    btn.disabled = true;
    btn.title = 'Voice messages need the app over HTTPS in a browser that records audio';
  }
  btn.addEventListener('click', async () => {
    if (rec) { rec.stop(); return; }
    try {
      const stream = await navigator.mediaDevices.getUserMedia({ audio: true });
      parts = [];
      cancelled = false;
      rec = new MediaRecorder(stream, { mimeType: type });
      rec.addEventListener('dataavailable', (e) => { if (e.data.size) parts.push(e.data); });
      rec.addEventListener('stop', async () => {
        stream.getTracks().forEach((t) => t.stop());
        rec = null;
        btn.classList.remove('recording');
        btn.setAttribute('aria-label', 'Record a voice message');
        if (cancelled) return;
        status.textContent = 'Sending the voice message…';
        try {
          await post('/api/app/voice', new Blob(parts, { type: type.split(';')[0] }));
          status.textContent = '';
          done();
        } catch (e) {
          status.textContent = errorMessage(e);
        }
      });
      rec.start();
      btn.classList.add('recording');
      btn.setAttribute('aria-label', 'Stop and send');
      status.textContent = 'Recording… press the mic again to send.';
    } catch (e) {
      status.textContent = `No microphone: ${errorMessage(e)}`;
    }
  });
  return { stop: () => { if (rec) { cancelled = true; rec.stop(); } } };
}
