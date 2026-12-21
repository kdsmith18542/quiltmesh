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
  Stops are handled off the main command loop so slow teardown cannot stall
  later IPC; seed tile verification hashes at most four models concurrently
  so disk/CPU load stays bounded. Command lines up to 8 MiB are accepted
  (large tiled manifests serialize past 64 KiB); oversized/bad commands keep
  the requesting `id` in the correlated `error` event.
- `set_rate {id, up_mbit, down_mbit?}` -> `ack`; global seeding upload
  cap and peer-fetch download cap in Mbit/s (0 disables that limiter; omitted
  `down_mbit` leaves it unchanged for older callers).
- Events include `upload {bytes}` and `download {bytes}` every 500 ms while
  bytes are sent/fetched so the daemon can enforce its persistent monthly
  upload ceiling and show live peer-transfer meters.
- `fetch {id, man, out, tiles, tile_priorities?, tile_parity?, peers:[EndpointAddr], per_peer?, piece_kib?}`
  -> `progress {id, bytes}`, `tile {id, tile:<tile id>}`, then
  `done {id, ok, missing, bytes, cancelled}` or `error {id, msg}`.
  `tile_priorities` is an optional vector aligned with `tiles` (lower runs
  first). `tile_parity` maps shared tile ids to `0` (even pieces) or `1`
  (odd pieces), so HTTPS workers can fetch the complementary piece parity and
  both sides signal completion. The sidecar records `peers` in the
  manifest-scoped peer book and asks connected peers for up to 20 more peer
  tickets through the `peers` message.
- `outboard {id, tile_id, peers:[EndpointAddr]}` -> `outboard {id, outboard}`;
  connects to a peer, requests the tile's Bao outboard proof (tag `4`,
  length-prefixed 16 KiB-group parent pairs), and returns it base64-encoded
  for HTTPS piece verification by the daemon.
- `cancel {id, fetch_id}` -> `ack`; cancels an active fetch job.
- `discover {id, man, timeout_ms?}` -> `peers {id, peers:[EndpointAddr]}` via
  mDNS `_quiltmesh._tcp.local.` TXT record (`man` digest + chunked ticket).
- `peers {id, man, peers?:[EndpointAddr]}` -> `peers {id, peers:[EndpointAddr]}`;
  records supplied endpoint tickets for the manifest and returns the bounded
  directory (max 20 peers per manifest, at most 256 manifests, memory only).
- `reciprocity {id, priorities:{endpoint-hex: score}}` -> `ack`; replaces
  the in-memory peer scheduling scores projected from the daemon's local
  reciprocity ledger.
- `shutdown {id}` -> `ack`.

Transport: iroh 1.7.0 QUIC, ALPN `quiltmesh/0`, BBRv3 congestion control.
Relay mode is disabled by default (direct IP paths only). Set
`QUILTMESH_RELAYS` to one or more comma-separated relay URLs to enable relay
connection setup and hole punching; seed tickets include the relay URL, the
fetcher waits up to 10 s for a direct IP path, and relayed bulk is refused.
Tile
requests start with a one-byte message tag: tile data requests use tag `1`
followed by 48 bytes (32-byte BLAKE3 tile root + 1 KiB chunk range),
`peers` exchanges use tag `2` with a manifest digest and optional requester
ticket, `have` queries use tag `3` with a manifest digest and tile roots, and
outboard proof requests use tag `4` with the tile root; responses carry the
same verified bao-tree chunks, up to 20 other peer tickets, a have bitset, or
the 16 KiB-group Bao outboard proof. Before fetching, the scheduler queries every
connected peer's `have` bitset, then plans pieces with explicit plan
`tile_priorities` first (lower tier earlier: header, draft, needed, rest),
rarest-first tile order within a tier, and reciprocity-weighted fair
assignment (`1 + clamp(ledger score, 0, 3)` load weight; zero-credit peers
still receive fair-use work). Without explicit priorities the default tiers
put `header` ahead of the rest and break ties by manifest order. Seeding bounds active
upload streams to 8 slots and serves waiting streams in descending
reciprocity priority with FIFO fallback. Fetch defaults to 256 KiB pieces
(small enough to keep every peer busy even on models with few tiles) with a
5 s verified-byte stall watchdog; each peer gets up to 4 workers. Seeding
verifies every tile root at startup and only serves the tiles of the
requested file. Upload rate limiting is a shared token bucket across all seed
streams, and peer-fetch downloads are paced through a separate shared token
bucket across all workers/peers before bao verification and file writes, so
the envelope's separate upload/download caps (or Kbit/s overrides) apply
without affecting local inference; both limiters cap idle credit at a 250 ms
burst. The peer book is memory-only metadata, capped at 20 tickets per
manifest and 256 manifests, never persisted or logged, and only exchanges
endpoint tickets for the same manifest digest.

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
