import type { Appearance } from '../types';

const STORAGE_KEY = 'qm.appearance';

export function loadAppearance(): Appearance {
  try {
    const raw = localStorage.getItem(STORAGE_KEY);
    if (raw === 'light' || raw === 'dark' || raw === 'system') return raw;
  } catch {
    // Private mode / storage denied: fall back to system.
  }
  return 'system';
}

export function saveAppearance(appearance: Appearance) {
  try {
    localStorage.setItem(STORAGE_KEY, appearance);
  } catch {
    // Ignore: appearance is a convenience preference, not a privacy state.
  }
}

/** Resolve "system" against the OS preference and set data-theme on <html>. */
export function applyAppearance(appearance: Appearance) {
  const root = document.documentElement;
  let theme: 'light' | 'dark';
  if (appearance === 'system') {
    theme = window.matchMedia('(prefers-color-scheme: dark)').matches ? 'dark' : 'light';
  } else {
    theme = appearance;
  }
  root.dataset.theme = theme;
  root.style.colorScheme = theme;
}
