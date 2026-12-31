import { describe, expect, it } from 'vitest';
import tauriConfRaw from '../src-tauri/tauri.conf.json?raw';
import indexHtmlRaw from '../index.html?raw';

const productionSources = import.meta.glob('./**/*.{ts,tsx,css}', {
  query: '?raw',
  import: 'default',
  eager: true,
}) as Record<string, string>;

describe('P10 existing frontend defenses', () => {
  it('P10: Tauri CSP is strict and blocks remote scripts, fonts and analytics', () => {
    const conf = JSON.parse(tauriConfRaw) as { app?: { security?: { csp?: string } } };
    const csp = conf.app?.security?.csp ?? '';
    expect(csp).toContain("default-src 'self'");
    expect(csp).toContain("script-src 'self'");
    expect(csp).toContain("font-src 'self'");
    expect(csp).not.toMatch(/unsafe-eval/i);
    expect(csp).not.toMatch(/script-src[^;]*\*/i);
    expect(csp).not.toMatch(/script-src[^;]*https?:/i);
    expect(csp).not.toMatch(/font-src[^;]*https?:/i);
    expect(csp).not.toMatch(/img-src[^;]*https?:/i);
    // connect-src may only reach self/ipc/local loopback, never arbitrary remote hosts.
    const connect = csp.split(';').map((part) => part.trim()).find((part) => part.startsWith('connect-src')) ?? '';
    expect(connect).toContain("'self'");
    expect(connect).toContain('ipc:');
    expect(connect).not.toMatch(/connect-src[^;]*https:/);
    for (const token of connect.split(/\s+/).slice(1)) {
      if (token === "'self'" || token.startsWith('ipc:') || token === 'http://ipc.localhost') continue;
      expect(token).toMatch(/^http:\/\/(127\.0\.0\.1|localhost)(:\*)?$/);
    }
  });

  it('keeps the WebView2 GPU sandbox off on Windows without disabling the renderer sandbox', () => {
    // Windows 11 26200 and older Windows 10 builds crash the WebView2 GPU
    // process under its sandbox, and wry overrides WEBVIEW2_ADDITIONAL_BROWSER_ARGUMENTS
    // with these window arguments. Keep wry's default disabled features and autoplay
    // policy alongside the narrow GPU-sandbox workaround.
    const conf = JSON.parse(tauriConfRaw) as {
      app?: { windows?: { additionalBrowserArgs?: string }[] };
    };
    const args = conf.app?.windows?.[0]?.additionalBrowserArgs ?? '';
    expect(args).toContain('--disable-gpu-sandbox');
    expect(args).toContain('--autoplay-policy=no-user-gesture-required');
    expect(args).toContain('--disable-features=msWebOOUI,msPdfOOUI,msSmartScreenProtection');
    expect(args).not.toContain('--no-sandbox');
  });

  it('P10: built frontend entry has no remote scripts, styles, fonts or unsafe sinks', () => {
    expect(indexHtmlRaw).not.toMatch(/<script[^>]+src=["']https?:/i);
    expect(indexHtmlRaw).not.toMatch(/<link[^>]+href=["']https?:/i);
    expect(indexHtmlRaw).not.toMatch(/<script[^>]*>[\s\S]*?\S[\s\S]*?<\/script>/i);
    expect(indexHtmlRaw).toContain('<script type="module" src="/src/main.tsx"></script>');

    for (const [rel, text] of Object.entries(productionSources)) {
      if (/\.test\.(ts|tsx)$/.test(rel)) continue;
      expect(text, `${rel} uses dangerouslySetInnerHTML`).not.toContain('dangerouslySetInnerHTML');
      expect(text, `${rel} uses raw innerHTML`).not.toContain('innerHTML');
      expect(text, `${rel} imports a remote stylesheet/font`).not.toMatch(/@import\s+(url\()?["']?https?:/i);
      expect(text, `${rel} loads a remote font`).not.toMatch(/url\(\s*["']?https?:\/\//i);
    }
  });
});
