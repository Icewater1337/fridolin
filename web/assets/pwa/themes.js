// The app's themes (docs/APP.md, "Themes"): the choice is kept in this
// browser's localStorage, so it survives restarts of the app (the Android
// app's WebView keeps it too), and the page's data-pwa-theme says which
// is on. pwa-boot.js applies the saved one before the first paint; the
// tokens each theme sets are in pwa.css.

/**
 * @typedef {object} Theme
 * @property {string} id
 * @property {string} label
 * @property {string} note
 * @property {string} bar the browser's address/status bar colour (theme-color)
 * @property {string[]} swatch background, card, accent and highlight, for the preview
 */

/** @type {readonly Theme[]} */
export const THEMES = [
  { id: 'midnight', label: 'Midnight', note: 'The dark theme the app always had.', bar: '#070814', swatch: ['#070814', '#12152e', '#7c5cff', '#ff4fa3'] },
  { id: 'light', label: 'Light', note: 'The same layout, light.', bar: '#f5f6fb', swatch: ['#f5f6fb', '#ffffff', '#5b3fd6', '#c42a80'] },
  { id: 'fridolin', label: 'Fridolin', note: "Dark, in the logo's teal, orange and cream.", bar: '#08201a', swatch: ['#08201a', '#11352c', '#ef7d2d', '#fff3e6'] },
  { id: 'fox', label: 'Fox', note: 'Light circuit-board look: off-white, black lines, orange and cyan.', bar: '#eeece8', swatch: ['#eeece8', '#111111', '#f57c1f', '#2ec4e6'] },
];

export const DEFAULT_THEME = 'midnight';
const THEME_KEY = 'fridolin.theme';

/**
 * The known theme id for a saved value; the default for anything else.
 * @param {string | null | undefined} id
 */
export function themeId(id) {
  return THEMES.some((t) => t.id === id) ? /** @type {string} */ (id) : DEFAULT_THEME;
}

/**
 * Turns theme id on in the page, and keeps it for the next visit.
 * @param {string} id
 * @param {{save?: boolean}} [opts]
 */
export function applyTheme(id, { save = true } = {}) {
  const theme = THEMES.find((t) => t.id === themeId(id)) || THEMES[0];
  document.documentElement.setAttribute('data-pwa-theme', theme.id);
  document.querySelector('meta[name="theme-color"]')?.setAttribute('content', theme.bar);
  document.querySelector('meta[name="color-scheme"]')?.setAttribute('content', theme.id === 'light' || theme.id === 'fox' ? 'light' : 'dark');
  if (!save) return;
  try { localStorage.setItem(THEME_KEY, theme.id); } catch { /* storage blocked: this visit only */ }
}

/** The saved theme id. */
export function savedTheme() {
  try { return themeId(localStorage.getItem(THEME_KEY)); } catch { return DEFAULT_THEME; }
}
