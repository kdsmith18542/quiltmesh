# qm-transfer sidecar (Phase 0 MVP)

Productized iroh transfer engine supervised by `qm-daemon` over stdin/stdout
JSON lines. Bulk bytes never cross IPC: the sidecar writes verified pieces
straight into the daemon-owned sparse model file.

## Build

```bash
cd sidecar
cargo test -j 8 --release
cargo build -j 8 --release     # target/release/qm-transfer
```

Rust toolchain is pinned to 1.100.1; dependencies are locked (`Cargo.lock`).

## Protocol / IPC

Commands (one JSON object per line on stdin):

- `seed {id, file, tiles:[{id,offset,length}], man, bind?}` -> emits
  `seeding {id, seed_id, ticket}` once the file's tiles are verified and the
  iroh endpoint + LAN mDNS advertisement are up.
- `stop_seed {id, seed_id}` -> `ack`; stops router and mDNS registration.
- `set_rate {id, up_mbit}` -> `ack`; global seeding upload cap in Mbit/s
  (0 disables the limiter).
- Events include `upload {bytes}` every 500 ms while bytes are sent so the
  daemon can enforce its persistent monthly upload ceiling.
- `fetch {id, out, tiles, peers:[EndpointAddr], per_peer?, piece_kib?}` ->
  `progress {id, bytes}`, `tile {id, tile:<tile id>}`, then
  `done {id, ok, missing, bytes, cancelled}` or `error {id, msg}`.
- `cancel {id, fetch_id}` -> `ack`; cancels an active fetch job.
- `discover {id, man, timeout_ms?}` -> `peers {id, peers:[EndpointAddr]}` via
  mDNS `_quiltmesh._tcp.local.` TXT record (`man` digest + chunked ticket).
- `shutdown {id}` -> `ack`.

Transport: iroh 1.7.0 QUIC, ALPN `quiltmesh/0`, BBRv3 congestion control.
Relay mode is disabled by default (direct IP paths only). Set
`QUILTMESH_RELAYS` to one or more comma-separated relay URLs to enable relay
connection setup and hole punching; seed tickets include the relay URL, the
fetcher waits up to 10 s for a direct IP path, and relayed bulk is refused.
Tile
requests are 48 bytes (32-byte BLAKE3 tile root + 1 KiB chunk range); data
uses bao-tree verified streaming in 16 KiB chunk groups. Fetch defaults to
256 KiB pieces (small enough to keep every peer busy even on models with few
tiles) with a 5 s verified-byte stall watchdog; each peer gets up to 4 workers.
Seeding verifies every tile root at startup and only serves the tiles of the
requested file. Upload rate limiting is a shared token bucket across all seed
streams.

## Scope and limits (MVP)

- Relay support is client-side and opt-in; no relay deployment is included.
  The daemon passes its stable `-p2p-port` as the seeding `bind` address,
  and as the `bind` of `fetch` too: fetches then share the seeding
  endpoint, so a seeder behind NAT can hole-punch to the port the
  fetcher's firewall/router opened. Without `bind`, fetch uses a private
  endpoint on a random port (direct peers only).
  While at least one seed is active, the sidecar asks the local router for a
  UDP port mapping via UPnP-IGD, NAT-PMP or PCP (released when the last seed
  stops); if no gateway supports mapping, seeding continues normally.
- One shared endpoint/router serves every active seed in a sidecar process
  (the first seed's `bind` address is kept), so multiple local models can be
  seeded on the same stable UDP port. Each seed still registers its own mDNS
  record and `stop_seed` removes only that seed's tiles and record.
- No persistent `have` tracking inside the sidecar: daemon owns the verified
  tile journal (`<model>.have`) and ignores unmatched/duplicate tile events.
- LAN mDNS properties split the JSON ticket into 180-char chunks (`t0..`);
  the manifest digest is the `man` property.
- Sidecar does not verify signatures; manifest acceptance remains the
  daemon/provenance layer.
