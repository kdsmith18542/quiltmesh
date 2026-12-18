import fs from 'node:fs';
import http from 'node:http';
import os from 'node:os';
import path from 'node:path';
import { defineConfig } from 'vite';
import react from '@vitejs/plugin-react';

function daemonConfigPath(): string {
  if (process.env.QUILTMESH_STATE_DIR) {
    return path.join(process.env.QUILTMESH_STATE_DIR, 'daemon.json');
  }
  const base =
    process.platform === 'darwin'
      ? path.join(os.homedir(), 'Library', 'Application Support')
      : process.platform === 'win32'
        ? (process.env.APPDATA ?? path.join(os.homedir(), 'AppData', 'Roaming'))
        : (process.env.XDG_CONFIG_HOME ?? path.join(os.homedir(), '.config'));
  return path.join(base, 'quiltmesh', 'daemon.json');
}

// Dev-only same-origin bridge to the local Go daemon. In production the
// Tauri shell gives the frontend the daemon URL + token directly.
function daemonProxy() {
  return {
    name: 'quiltmesh-daemon-proxy',
    configureServer(server: { middlewares: { use: (route: string, fn: (req: any, res: any, next: () => void) => void) => void } }) {
      server.middlewares.use('/api', (req, res) => {
        let cfg: { url?: string; token?: string };
        try {
          cfg = JSON.parse(fs.readFileSync(daemonConfigPath(), 'utf8'));
        } catch {
          res.statusCode = 503;
          res.setHeader('Content-Type', 'application/json');
          res.end(JSON.stringify({ error: 'Quiltmesh daemon is not running' }));
          return;
        }
        if (!cfg.url || !cfg.token) {
          res.statusCode = 503;
          res.setHeader('Content-Type', 'application/json');
          res.end(JSON.stringify({ error: 'Quiltmesh daemon config is incomplete' }));
          return;
        }
        const target = new URL(cfg.url);
        const upstreamPath = req.url?.startsWith('/api') ? req.url : `/api${req.url ?? ''}`;
        const headers: Record<string, string | string[] | undefined> = { ...req.headers };
        delete headers.origin;
        delete headers.authorization;
        headers.host = target.host;
        headers.authorization = `Bearer ${cfg.token}`;
        const upReq = http.request(
          {
            hostname: target.hostname,
            port: Number(target.port),
            path: upstreamPath,
            method: req.method,
            headers,
          },
          (upRes) => {
            res.writeHead(upRes.statusCode ?? 502, upRes.headers);
            upRes.pipe(res);
          },
        );
        upReq.on('error', (err) => {
          if (!res.headersSent) {
            res.statusCode = 502;
            res.setHeader('Content-Type', 'application/json');
          }
          res.end(JSON.stringify({ error: `Daemon unavailable: ${err.message}` }));
        });
        req.pipe(upReq);
      });
    },
  };
}

// Tauri expects a fixed port in dev and a clean static build.
export default defineConfig({
  plugins: [react(), daemonProxy()],
  clearScreen: false,
  server: {
    port: 1420,
    strictPort: true,
    host: '127.0.0.1',
  },
  build: {
    target: 'es2022',
    outDir: 'dist',
    emptyOutDir: true,
  },
});
