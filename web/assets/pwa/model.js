// The app's pure helpers: how a run's status reads, what a run's text
// links to, which tab an address names. They know nothing of the page.

/** @typedef {'ok' | 'running' | 'failed' | 'quiet'} Tone */

/**
 * How a scheduled run's status reads: its word and its colour.
 * @param {string} status sched.Run's status
 * @returns {{label: string, tone: Tone}}
 */
export function runTone(status) {
  switch (status) {
    case 'ok': return { label: 'ok', tone: 'ok' };
    case 'nothing': return { label: 'nothing to do', tone: 'ok' };
    case 'running': return { label: 'running', tone: 'running' };
    case 'failed': case 'interrupted': case 'refused': case 'dropped':
      return { label: status, tone: 'failed' };
    default: return { label: status || 'unknown', tone: 'quiet' };
  }
}

/**
 * The pull requests, issues and FrIDE threads a run's text names, each
 * once, in the order they come: GitHub links as they are, and "FrIDE #12".
 * @param {string | undefined} text
 * @returns {{label: string, href: string}[]}
 */
export function runLinks(text) {
  /** @type {{label: string, href: string}[]} */
  const out = [];
  const seen = new Set();
  const s = String(text || '');
  for (const m of s.matchAll(/https:\/\/github\.com\/([\w.-]+\/[\w.-]+)\/(pull|issues)\/(\d+)/g)) {
    if (seen.has(m[0])) continue;
    seen.add(m[0]);
    out.push({ label: `${m[1]}${m[2] === 'pull' ? ' PR' : ''} #${m[3]}`, href: m[0] });
  }
  for (const m of s.matchAll(/\bFrIDE #(\d+)\b/g)) {
    if (seen.has(m[0])) continue;
    seen.add(m[0]);
    out.push({ label: m[0], href: '' });
  }
  return out;
}

/** The app's tabs, in the order the bar shows them. */
export const TABS = /** @type {const} */ (['chat', 'runs', 'questions', 'settings']);

/** @typedef {typeof TABS[number]} Tab */

/** Opens the Fridolin Android app's NotePin screen; the app catches the link (MainActivity.kt). */
export const PLAUD_LINK = 'fridolin-app://plaud';

/**
 * Whether the page runs inside the Fridolin Android app, which adds
 * FridolinAndroid/<version> to its user agent (plaud-android, MainActivity.kt).
 * @param {string | undefined} [ua]
 */
export function inAndroidApp(ua = globalThis.navigator?.userAgent) {
  return /\bFridolinAndroid\//.test(String(ua || ''));
}

/**
 * The tab an address's hash names, chat for none or an unknown one.
 * @param {string} hash
 * @returns {Tab}
 */
export function tabOf(hash) {
  const name = String(hash || '').replace(/^#\/?/, '').split('/')[0];
  return /** @type {readonly string[]} */ (TABS).includes(name) ? /** @type {Tab} */ (name) : 'chat';
}

/**
 * The recording type this browser can make that the bridge takes, '' for
 * none: Opus in WebM (Chrome, Firefox) or AAC in MP4 (Safari).
 * @param {(type: string) => boolean} supported MediaRecorder.isTypeSupported
 */
export function recordingType(supported) {
  for (const t of ['audio/webm;codecs=opus', 'audio/webm', 'audio/mp4', 'audio/ogg;codecs=opus']) {
    if (supported(t)) return t;
  }
  return '';
}
