# Quiltmesh HTTPS mirror (06 #12)

The mirror is the last-resort HTTPS source when peers and the upstream
host can't serve a file (for example, upstream deleted it). It is live at
`https://mirror.quiltmesh.com` behind a TLS reverse proxy.

## Limits

- Read-only root filesystem, all capabilities dropped, no-new-privileges.
- Runs as an unprivileged service account; models are mounted read-only.
- Memory, CPU and process-count caps on the container.
- A total upload cap (`-up-mbit`).
- A per-client concurrent request limit (`-per-ip`); beyond it the mirror
  returns `429` with `Retry-After`.

It logs no client IPs; once an hour it logs request, byte and refusal
totals.

## API

`GET`/`HEAD /m/<sha256>` serves the file, with byte ranges and these
headers:
- `ETag` and `X-Linked-Etag` are the SHA-256 (same header name as the
  upstream host);
- `Cache-Control: immutable`.

`/speed` lets the app measure a connection: `GET /speed?bytes=N` answers
with N random bytes, and `POST /speed` reads a body and drops it. One request
moves at most 16 MiB, and one address at most 512 MiB an hour each way.

Every other path returns `404`. `/healthz` returns `ok`.

## Build and run

```bash
CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o qm-mirror .
CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o qm-mirror-sync ./cmd/qm-mirror-sync
docker build -t quiltmesh-mirror .
docker run -d --name quiltmesh-mirror --read-only --cap-drop ALL \
  --security-opt no-new-privileges -v <models-dir>:/data:ro -p 127.0.0.1:<port>:<port> \
  quiltmesh-mirror -addr 0.0.0.0:<port> -dir /data -up-mbit <cap> -per-ip 16 -trusted-proxy <proxy-ip>
```

Put a TLS reverse proxy in front of it; `-trusted-proxy` names the proxy
whose `X-Forwarded-For` header is trusted.

## Add a model

`qm-mirror-sync` verifies the SHA-256 against upstream and refuses to go
over the size budget:

```bash
qm-mirror-sync -repo Qwen/Qwen3-8B-GGUF \
  -commit 7c41481f57cb95916b40956ab2f0b139b296d974 -file Qwen3-8B-Q4_K_M.gguf \
  -dir <models-dir> -budget-gb <budget>
```

Tests: `main_test.go` and `cmd/qm-mirror-sync/main_test.go`, run in CI by
`.github/workflows/go-spikes.yml`.
