# Quiltmesh HTTPS mirror (06 #12)

The mirror is the last-resort HTTPS source when peers and the upstream
host can't serve a file (e.g. upstream deleted it). It runs on the
project's project server, next to other services, so it is boxed
in hard.

## What's deployed (19 Dec 2026)

| Piece | Where |
|---|---|
| Files | `/srv/qm/models/<sha256>` (read-only to the server) |
| Server | container `quiltmesh-mirror` (image `quiltmesh-mirror:0.1`, built `FROM scratch`) on `127.0.0.1:8790` |
| Sync tool | `/srv/qm/bin/qm-mirror-sync` (rebuilt 19 Dec 2026 from current source) |
| Caddy site | `/etc/proxy/sites/quiltmesh.caddy` — **active** for `mirror.quiltmesh.com` (checked into `infra/server/quiltmesh.caddy`) |
| Port | 8790 claimed in `/etc/proxy/SITES-README.txt` |
| Account | system user `quiltmesh` (uid 990, gid 979, no login) |

The container was rebuilt and replaced on 19 Dec 2026 so the running image and
sync tool include the current hardening (validated `X-Forwarded-For` parsing,
graceful SIGTERM shutdown, checked file writes). On 20 Dec 2026 the mirror went
public at `https://mirror.quiltmesh.com` behind Caddy (same config also serves
`tracker.quiltmesh.com`, `requests.quiltmesh.com`, `catalog.quiltmesh.com`,
`updates.quiltmesh.com` and the placeholder apex page; see
`infra/server/README.md`). The Go server has unit tests (see `main_test.go`) and
a CI workflow (`.github/workflows/go-spikes.yml`).

Container limits:
- read-only root filesystem, all capabilities dropped, no-new-privileges;
- runs as uid 990;
- 16 GiB memory cap (no swap; raised from 256 MiB on 18 Dec 2026 after
  server free/available memory check), 2 CPUs, 128 pids;
- models mounted read-only;
- **400 Mbit/s total upload cap** (the port is 1 Gbit/s, shared with
  other services);
- 16 concurrent requests per client IP; beyond that it returns `429`
  with `Retry-After`.

It logs no client IPs; once an hour it logs request, byte and refusal
totals.

## API

`GET`/`HEAD /m/<sha256>` serves the file, with byte ranges and these
headers:
- `ETag` and `X-Linked-Etag` are the SHA-256 (same header name as the
  upstream host);
- `Cache-Control: immutable`.

Every other path returns `404`. `/healthz` returns `ok`.

## Run / rebuild

```bash
CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o qm-mirror .
CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o qm-mirror-sync ./cmd/qm-mirror-sync
scp qm-mirror qm-mirror-sync Dockerfile <project-server>:quiltmesh-mirror-build/
```

On the server:

```bash
cd ~/quiltmesh-mirror-build && docker build -t quiltmesh-mirror:0.1 .
docker rm -f quiltmesh-mirror; docker run -d --name quiltmesh-mirror --restart unless-stopped \
  --network host --read-only --cap-drop ALL --security-opt no-new-privileges \
  --memory 16g --memory-swap 16g --cpus 2 --pids-limit 128 -v /srv/qm/models:/data:ro \
  quiltmesh-mirror:0.1 -addr 127.0.0.1:8790 -dir /data -up-mbit 400 -per-ip 16 -trusted-proxy 127.0.0.1
```

## Contents and test (18 Dec 2026)

- `9465e63a…` Qwen3-0.6B-Q8_0.gguf (0.64 GB) and `d98cdcbd…`
  Qwen3-8B-Q4_K_M.gguf (5.03 GB), both SHA-256 verified on sync.
- Cold-HDD 1 GB range on the server: 405 Mbit/s (cap 400). From home
  through an SSH tunnel, 8 ranges, every tile BLAKE3-checked:
  397 Mbit/s, SHA-256 ok (details in spikes/results/S2.md).
- Also left in `/srv/qm/bin` from the S1 tests: `qm-s1` and
  `iroh-relay` (not running; their test ports were closed again), and
  `/srv/qm/relay/relay-test.toml`.

## Add a model

Run as the `quiltmesh` user. The tool verifies the SHA-256 against
upstream and refuses to go over the size budget (1 TB to start; the
root disk is shared):

```bash
sudo -u quiltmesh /srv/qm/bin/qm-mirror-sync -repo Qwen/Qwen3-8B-GGUF \
  -commit 7c41481f57cb95916b40956ab2f0b139b296d974 -file Qwen3-8B-Q4_K_M.gguf \
  -dir /srv/qm/models -budget-gb 1000
```

## Public hostname

Live since 20 Dec 2026 at `https://mirror.quiltmesh.com`:

1. DNS `mirror.quiltmesh.com` A → this server; Caddy has a valid TLS
   certificate and `GET /healthz` plus range `GET /m/<sha256>` responses
   verified externally.
2. The remaining step for clients is adding `mirror.quiltmesh.com` to the
   signed bootstrap index mirror allowlist (SPEC §5 step 6) when the catalogue
   is published.
