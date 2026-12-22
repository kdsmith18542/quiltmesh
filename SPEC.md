# Protocol Spec v0 — Manifest, Tiles, Transport, Wire, Receipts

Draft 0.3, 18 Dec 2026. Project name: Quiltmesh (06). Protocol
identifiers use the prefix `quiltmesh` / `qm`.

This is the implementation layer under docs 00–06. It does not restate
the vision, stack, governor or business model — read those docs for the
why. Decisions referenced as "06 #n". Things that need a spike before
they are trusted are marked **SPIKE**.

Key words MUST, SHOULD, MAY are used as in RFC 2119.

## 1. Goals for this layer

1. A client can verify everything it runs from the signed manifest
   alone; indexes, trackers, peers and HTTPS hosts are untrusted.
2. Downloads are never worse than a plain HTTPS download: peers
   accelerate, HTTPS always works (06 #6).
3. Executors only receive upstream files, byte-identical and verified.
   No repacking, no client-side numeric conversion.
4. A peer can ask for exactly two kinds of work: "send me these tile
   bytes" and (Phase 3) "run stage S of manifest M on this input".
   Nothing else is expressible.
5. **Local inference** is the private default and never donates; it
   downloads via verified HTTPS/mirror and opens no listener or swarm
   traffic. **Shared mode** is explicit opt-in; shared mode requests
   need no local model or local run. Private network mode requires
   attested confidential hardware (06 #32/#33).
6. The shared catalogue is curated and signed; arbitrary user uploads
   are not accepted (requests/votes only, 06 #35).
7. No BitTorrent wire protocol, trackers or DHT anywhere.

## 2. Tiles = verified byte ranges of upstream files

Clients store models/tiles only when the user chooses to download or
run them, or explicitly opts in to cache or seed them; there is no
unsolicited background download or caching for other users (06 #28).
Local inference is private and serves nothing; caching/seeding/peer
transfer happen only in Shared mode (06 #33).

A model variant is one or more upstream files (v1: GGUF, e.g. a
Hugging Face repo's `*.Q4_K_M.gguf`, possibly split into
`-00001-of-0000N.gguf`). A **tile** is a contiguous byte range of one
upstream file. Reassembling all tiles of a file gives the upstream file
byte-for-byte, which `llama-server` loads directly.

Consequences:
- No second copy on disk: the tile store writes tiles into place in
  the reassembled file (sparse file while downloading).
- The upstream host is a free, always-on HTTPS fallback via range
  requests; a project mirror covers upstream deletions (06 #12).
- Tiling is deterministic from the upstream bytes alone; anyone can
  re-derive and check a manifest.
- Dedup is per whole file (same upstream file ⇒ same tiles), not per
  layer across different quantizations.

Data-only formats only: GGUF and safetensors in v1; ONNX external data
+ op-allowlisted ONNX graphs in Phase 3 (§10). Pickle, scripts, custom
kernels and ONNX custom-op libraries MUST be rejected.

### 2.1 Cutting rules (GGUF)

Given a GGUF file, the tiler produces, in file order:
- `header` — bytes from 0 up to the start of the tensor-data section
  (magic, metadata KV, tensor infos, alignment padding).
- `layer/<i>` — the contiguous run of tensors named `blk.<i>.*`. If a
  block's tensors are not contiguous, each contiguous run is its own
  tile `layer/<i>/<k>`.
- `experts/<i>/<g>` — for MoE files with a manifest group size, each
  block's `blk.<i>.*_exps` tensors are split into fixed-size groups g
  of that many consecutive expert tensors, so prefetch is by group,
  never per token over WAN. Without a group size (`experts: null`),
  one `experts/<i>` tile is emitted per contiguous expert run (the
  0.2.0 behavior; tiler 0.3.0 adds group splitting).
- `embed`, `head`, `other/<k>` — remaining tensor runs (token
  embeddings, output norm/head, anything else), split at tensor
  boundaries.
- Tiles cover the whole file with no gaps or overlaps. Tensor order is
  whatever the upstream file has; the tiler never reorders.
- **Large tiles are split:** any tile longer than 256 MiB is cut into
  128 MiB parts (role suffix `/p<k>`, last part shorter). Found in S8:
  Gemma 4's `per_layer_token_embd` tensor alone is 1.93 GB, too coarse a
  unit for peer `have` maps and resume.
- Padding between tensors belongs to the tile before it; the last tile
  runs to end of file.
- Tiler version goes in the manifest; any rule change bumps it
  (currently `qm-tile/0.3.0`; `qm-tile/0.2.0` remains accepted until
  its end-of-life; reference implementation in `spikes/S8-tiler`).

## 3. Hashing and identifiers

- **Tile id** = BLAKE3 root of the tile bytes, written `tile:<64 hex>`.
  BLAKE3's tree mode lets peers stream any range with a proof
  (bao-style verified streaming, 16 KiB chunk groups), so corrupt data
  is caught within one chunk group, from peers or from HTTPS.
- **File sha256** = plain SHA-256 of each whole upstream file, as
  published by the upstream host (Hugging Face shows it for LFS files).
  Checked once after reassembly. This ties our tiles to upstream's
  own published hash.
- **Manifest digest** = SHA-256 of the exact DSSE payload bytes,
  written `man:<64 hex>`. The identity of a model variant everywhere
  (tracker announces, stage requests, receipts, tombstones).
- **Node id** = the node's iroh Ed25519 public key.
- **Signer keys:** `ed25519:<base64url>`, `mldsa65:<base64url>`.

## 4. Manifest

Canonical JSON (RFC 8785 JCS), wrapped in a DSSE envelope.
`payloadType`: `application/vnd.quiltmesh.manifest+json; v=0`.

```json
{
  "schema": 0,
  "tiler": "qm-tile/0.3.0",
  "model": {
    "id": "example-family/7b-instruct",
    "family": "example-family",
    "arch": "llama",
    "params": 7000000000,
    "context_max": 32768
  },
  "variant": {
    "format": "gguf",
    "name": "Q4_K_M",
    "quality": { "suite": "qm-eval-0", "score": 0.0, "ref_score": 0.0 }
  },
  "files": [
    {
      "path": "example-7b-instruct.Q4_K_M.gguf",
      "size": 4368439584,
      "sha256": "<hex>",
      "sources": [
        "https://huggingface.co/<org>/<repo>/resolve/<commit>/example-7b-instruct.Q4_K_M.gguf",
        "https://mirror.example/qm/<sha256>"
      ]
    }
  ],
  "tiles": [
    { "role": "header",  "file": 0, "offset": 0,       "length": 7340032,   "id": "tile:<hex>" },
    { "role": "embed",   "file": 0, "offset": 7340032, "length": 72089600,  "id": "tile:<hex>" },
    { "role": "layer/0", "file": 0, "offset": 79429632,"length": 125829120, "id": "tile:<hex>" }
  ],
  "experts": null,
  "base": null,
  "draft": "man:<hex of draft model manifest>",
  "license": { "spdx": "Apache-2.0", "redistribute": true },
  "content_labels": ["general"],
  "trackers": ["https://tracker.example/v0/"],
  "tokenizer": { "format": "hf-tokenizer-json-bpe/0", "tokenizer_path": "tokenizer.json",
                 "template_path": "tokenizer_config.json", "template_hash": "sha256:<hex>",
                 "files": [ { "path": "tokenizer.json", "size": 128,
                              "sha256": "<hex>", "sources": ["https://huggingface.co/..."] } ] },
  "pipeline": { "schema": 0, "variant_format": "onnx", "stages": [], "edges": [],
                "allowed_compression": ["none"] }
}
```

Field notes:
- `files[].sources` are HTTPS fallbacks, tried in order. The upstream
  commit is pinned in the URL so the bytes can't silently change.
- `base` (fine-tunes): manifest digest of the base model. A client
  that has the base fetches only the adapter files (LoRA GGUF) this
  manifest lists. Full fine-tunes are honestly a full download.
- `quality` scores come from the named eval suite (§12), run by the
  tiler operator; they are claims, and indexes MAY re-run them.
- `content_labels` drive donor content-category opt-ins (03).
- `trackers` are hints; clients also use their own configured ones.
- `experts` is `null`, or `{ "group_size": <int> }` for MoE manifests
  that split `blk.<i>.*_exps` tensors into `experts/<i>/<g>` groups of
  that many consecutive expert tensors each (positive integer). `null`
  means one tile per contiguous expert run (0.2.0 behavior; `qm-tile`
  0.3.0 emits `experts/<i>/<g>` when `-experts-group-size` is set).
- `tokenizer` optionally pins hashed tokenizer.json/tokenizer_config.json
  assets plus the chat-template SHA-256; the requester applies the bounded
  chat template locally (Qwen3/ChatML subset), tokenizes and detokenizes.
- `pipeline` optionally carries a validated stage descriptor for pipeline
  manifests (`variant.format: "onnx"` and tokenizer assets required). The
  requester supports an `i64` token-ID root input and either integer token-ID
  or float f16/bf16/f32 logits sink output (last axis vocab, decoded
  requester-side with deterministic temperature/top-k/top-p/seed sampling and
  greedy zero-temperature default) over linear or branching multi-input/
  multi-output DAGs; the daemon
  can serve signed stages through the governed `qm-stage-exec` ONNX Runtime
  helper boundary (`-shared-donor-config` optional `stage` field, CPU
  runtime, named tensors with chunked `stage_input_chunk`/
  `stage_output_chunk` frames up to 256 MiB total per side and ≤1 MiB wire
  frames, including real-daemon >16 MiB and resumable >64 MiB tensor
  execution). Descriptor `experts` groups drive MoE execution: a router stage's
  signed integer `routing_tensor` (`top_k` expert IDs per token) selects the
  expert slice stages to fan out to distinct donors, unselected slices are
  zero-filled for the combine stage, and combine aggregation/executed-stage
  receipts are recorded. Multi-sink/multi-root DAGs, real GPU provider
  execution and real-model DeepSeek-class MoE scale/feasibility fail
  closed/pending; `qm-stage-exec` reuses one warm
  process with a bounded LRU cache of up to 4 CPU ONNX Runtime sessions
  (revalidating signed files/policy per request, killed on error/timeout or
  daemon shutdown).

### 4.1 Signatures

- The DSSE envelope MUST carry two signatures over the same PAE bytes,
  one `ed25519:` and one `mldsa65:`, belonging to one signer identity.
  Clients MUST require both.
- Anyone can tile a model: the signer is the **tiler**, not the model's
  author. Because tiling is deterministic, independent tilers produce
  the same manifest digest and MAY co-sign; indexes SHOULD show the
  co-signer count. The upstream file sha256 links it all back to what
  the author published.
- Every accepted manifest MUST have a transparency-log inclusion proof
  for its digest (v1: public Sigstore Rekor — **SPIKE:** confirm it
  accepts our DSSE entries; the ML-DSA signature is verified by
  clients locally either way). The proof travels next to the
  envelope, not inside the signed payload.

### 4.2 Tombstones

Signed record `{ "tombstone": "man:<hex>", "reason": "<code>", "by":
"<key>", "time": "<RFC 3339>" }`, logged like manifests. Valid if
signed by the manifest's tiler or by an index the user follows. Effect:
client stops sharing it and warns before running; it does not delete the
user's local copy (takedown = delisting, not erasure — 03).

### 4.3 Signer trust policy

A signature that verifies says who signed, not that they're safe.
Clients MUST also apply a trust policy before running anything:

- **Trusted tilers** come from signed tiler lists published by indexes
  the user follows (`{ "tilers": [<signer identity>, ...], "hosts":
  [...], "expires": <time> }`, hybrid-signed by the index key). Out of
  the box the user follows the project index only.
- A manifest is **runnable** if its signer, or any co-signer, is a
  trusted tiler. Indexes SHOULD re-tile independently and co-sign
  before listing, so the default case has ≥2 signatures.
- The shared catalogue/request-review workflow (no raw weight uploads,
  advisory votes, maintainer/license review, third-party index trust
  roots) is specified in
  [10-model-catalogue-and-requests.md](10-model-catalogue-and-requests.md).
- A manifest from an untrusted signer can be fetched but not run, unless
  the user opts in for that model after a plain-words warning; it is
  never served in Shared mode unless from a trusted/curated index
  (06 #35). Arbitrary user uploads are not admitted to Shared mode.
- Index lists expire (default 30 days) so a dead or captured index
  stops vouching on its own. Optional third-party curated indexes are
  added only by explicit user trust-root opt-in.

## 5. Client acceptance algorithm

Before fetching, sharing or running anything, in order; first failure
rejects:

1. Envelope parses; `payloadType`, `schema` and `tiler` versions known.
2. Both hybrid signatures verify for one signer identity.
3. Log inclusion proof verifies against a log the client trusts.
4. No valid tombstone for this digest.
5. License allows the action (`redistribute` for sharing; local use
   per SPDX id).
6. Every `files[].path` is a plain file name (no separators, no `..`,
   no reserved Windows names); every `sources` URL is `https://` on an
   allowlisted host: Hugging Face and its CDN hosts, project mirrors,
   and mirror hosts listed by followed indexes (§4.3); as of S2 the
   upstream set is `huggingface.co` → `*.hf.co`. Redirects are
   followed only to allowlisted hosts; per-host rate limits apply.
   This stops a signed manifest from turning clients into a flood
   against someone else's server.
6a. Signer trust policy passes (§4.3) — required before running, not
   before fetching.
7. Tiles cover each file exactly: sorted by offset, no gaps, no
   overlaps, last tile ends at `size`.
8. While downloading: every chunk group verified against its tile id
   (from peers or HTTPS alike); failing source is dropped and, for
   peers, penalised.
9. After a file completes: whole-file SHA-256 matches `sha256`.
10. Before an executor opens it, a strict GGUF validator in the daemon
    (Go, memory-safe) checks: known GGUF version; metadata count, key
    lengths, string lengths and array sizes within fixed limits; known
    value types; tensor count and dimensions within limits; every
    tensor's type known, its size = dims × type size, its offset
    aligned and inside the file, no two tensors overlapping; tensor
    table matches the tile roles. Anything unexpected ⇒ reject. The
    validator is fuzzed in CI. llama.cpp parses the file only after
    this passes, and only inside the executor sandbox.

## 6. Peer discovery

- **Trackers:** HTTPS (TCP 443) JSON API, run by indexes; anyone can
  run one. `POST /v0/announce { man, node_id, have: "all"|"partial",
  relay_url, ticket, ts, sig, operator_cert?, operator_possession? }` →
  `{ peers: [ { node_id, relay_url, have, ticket, ts, sig,
  operator_cert?, operator_possession? } ], interval }`.
  Announces are signed by the node key so trackers can rate-limit per
  node and clients can independently verify peer records. Optional
  operator role certificates carry an announce-scoped node-key
  possession proof binding the manifest, ticket and certificate digests;
  trackers configured with pinned operator roots verify the certificate,
  revocations and possession and reject invalid credentials while plain
  ordinary-donor announces remain accepted. Privacy note: a tracker sees
  which models an address shares — same as any download site; sharing is
  opt-in and happens only in Shared mode (03).
- **LAN:** local network discovery on the home network (iroh's local
  discovery or mDNS), so a second machine in the house fetches from
  the first.
- **Peer exchange:** connected peers MAY return up to 20 other peer
  tickets (node ids with their known endpoint addresses) for the same
  manifest (`peers` message, §8).
- No DHT in v1. Revisit only if tracker capture becomes a real problem;
  competing trackers are the first defence.

## 7. Transfer

- Connections: iroh (QUIC, encrypted, dial by node id; hole-punched
  direct path where possible). ALPN `quiltmesh/0`. No pretending to be other
  traffic. Congestion control BBRv3 (06 #24).
- **Mode boundary:** Local inference downloads use verified HTTPS/
  mirror and open no listener, tracker announce or router mapping.
  Shared mode enables peer transfer, seeding and relay setup.
- **Port:** each install keeps one stable UDP port. While Shared mode
  seeding is on, the daemon asks the router to open it (UPnP-IGD,
  NAT-PMP or PCP) and removes the mapping when seeding stops; no
  mapping is needed for Local inference downloads (06 #26/#33).
- **Hole punching:** a peer first reached over a relay gets up to 10 s
  to find a direct path; otherwise it is used for control only (next
  rule). S1: a home router punched through in 152 ms.
- **Always parallel:** the scheduler runs HTTPS range requests to
  `files[].sources` alongside peers from the start, and moves load
  toward whichever is faster. A download is never blocked on peers.
- **Never via relays:** if a peer is only reachable through an iroh
  relay, the client uses it for control messages only; tile bytes
  come from direct peers or HTTPS. The selected path is re-checked
  during transfer; if a direct connection migrates to a relay, bulk
  transfer stops and the peer is dropped/re-queued.
- **Resume durability:** a piece is recorded in the resume journal
  (`.have`) only after its bytes are durable (`fdatasync`), or the
  client re-verifies persisted pieces against the tile id before
  trusting `.have`. Batching the model-file sync with the journal flush
  (for example every 1–2 s) is acceptable.
- **Work unit = piece:** a 256 KiB range inside a tile (last piece of a
  tile shorter), verified on its own against the tile id (06 #25).
  Pieces of one tile can come from different peers and from HTTPS: when
  a peer outboard is available the sidecar fetches even pieces while
  HTTPS workers fetch odd pieces, each HTTPS piece is verified against
  the signed BLAKE3 tile root with Bao `VerifyChunk` using the peer's
  outboard proof, and tile completion/journalling waits for both sides.
  Peer-only mode (no resolvable HTTPS) fetches every piece from peers;
  sharing failures fall back to whole-tile HTTPS (or peer fetch).
- **Stalls:** a source that delivers no verified bytes for 5 s is
  dropped and its pieces re-queued; a source that sends bad data is
  dropped at once (06 #27).
- Order: compiler/plan priority first (`header`, then draft model, then
  tiles the plan needs, then the rest), rarest-first among equals.
  Compiler plans arrive as per-manifest priorities (`internal/plan`,
  `qm-plan`, `-tile-plan`, sidecar `tile_priorities`); without a plan the
  manifest tier (`header` first, all other tiles in the rest tier) is used.
  Within a tier the sidecar applies rarest-first from peer `have`
  availability maps with manifest order as the final tie-break.
- Upload rates come from the governor's envelope (03); upload streams
  are bounded by the sidecar's upload slots, and waiting uploads from
  peers that uploaded to us get priority back (tit-for-tat) from the
  local reciprocity ledger, with fair-use FIFO for peers without credit.
- Transfer layer: §8's messages on raw iroh streams with BLAKE3
  verified streaming (bao-tree); not iroh-blobs (06 #23). Tile bytes
  are written straight into the upstream file; no second store.
- Storage: seeding from an HDD is fine (S1: 1.2 Gbit/s from 20
  parallel streams); loading a model from a cold HDD is slow (~28 s for
  5 GB), so the app tells HDD users to expect slower model starts.
  Storage/cache donation is a separate opt-in: only models the user
  downloaded or explicitly chose to cache are stored (06 #28).

### 7.1 Local executor and daemon API isolation (S6)

- `llama-server` MUST listen only on a Unix domain socket inside a
  0700 directory where supported (Linux/macOS; Windows named pipe or
  Unix socket where supported), with a per-session API key passed in
  the environment, never on the command line. Otherwise it uses
  loopback on a random port with the key. Never TCP without a key.
- The daemon is the executor's only client and MUST expose only the
  routes the app needs, never llama-server's whole API.
- The GUI SHOULD talk to the daemon over IPC (Unix socket/named pipe).
  Any daemon TCP listener MUST require an exact `Host`
  (`127.0.0.1:<port>` or `localhost:<port>`), refuse foreign `Origin`s
  and CORS preflights, and require a bearer token stored in a 0600
  file.
- The per-session key stops processes that lack it; it is not a
  defense against same-user malware able to read the process
  environment or token file. OS sandboxing/privilege separation (S5)
  provides that boundary.

## 8. Wire protocol

Relay deployment, privacy/retention obligations, capacity, incident
handling and acceptance checklist are in
[13-relay-operator-runbook.md](13-relay-operator-runbook.md); relays carry
connection setup and Phase 3 Shared mode traffic only, never bulk tiles.

Every message is a length-prefixed deterministic CBOR (RFC 8949 §4.2)
map `{ v: 0, t: <type>, ... }`. Max control message 64 KiB; tile data
frames ≤1 MiB plus proof. Unknown `t` ⇒ close the stream. Rate limits
per node id.

| `t` | Direction | Fields | Notes |
|---|---|---|---|
| `hello` | both | node id, version, caps (envelope class, content opt-ins) | coarse classes only — no hardware fingerprint |
| `have` | both | man digest, tile bitmap | sent on connect and on change |
| `get` | requester→peer | man digest, tile id, chunk range | one piece (§7); range in 1 KiB BLAKE3 chunks, aligned to 16 KiB groups |
| `data` | peer→requester | tile id, range, bao-encoded bytes + proof | requester verifies each 16 KiB group before writing |
| `refuse` | peer→requester | reason (busy / cap / not-shared) | |
| `peers` | both | up to 20 peer tickets for a man digest | peer exchange |
| `manifest_get` / `manifest` | req/resp | man digest / envelope + log proof | |
| `gen_*`, `stage_*`, `queue_*`, `receipt`, `spot_check`, `denylist` | — | Phase 3, §10; concrete schemas/state machines in [09-shared-inference-routing.md](09-shared-inference-routing.md) |

There is deliberately no message that carries code, a graph, a script,
a kernel or an arbitrary payload to execute.

## 9. Trust tiers (shown on every response)

Rule (06 #32/#33): **Local inference** is the private default — nothing
leaves the machine and nothing is donated. **Shared mode** is an
explicit opt-in where ordinary donors can read what they compute:
encrypted tunnels and relays protect transit and IP linkage, not the
computing host. **Private network mode** runs only on attested
confidential hardware and never silently falls back to Shared mode.

| Tier | Who sees prompts/activations | Default |
|---|---|---|
| Local inference | nobody else; no donation, listener, mapping or swarm traffic | yes |
| Household / private relay | machines the user paired | opt-in |
| Shared mode, maintainer fallback (3a) | the maintainer node running the model sees the prompt and answer, without a stable account, key or IP tied to the sender (the prompt itself can identify them; §10.2). A malicious host can inspect what it computes. | explicit Shared mode + warning |
| Shared mode, pipeline (3b) | stage operators can partly reconstruct inputs from activations, without a stable account, key or IP tied to the sender; first/last layers local where the requester can run them (otherwise those donors see prompt and answer). A malicious host can inspect what it computes. | explicit Shared mode + warning |
| Private network mode | nobody but the user: runs only on attested confidential hardware (boost nodes, premium servers, rare donors), §10.1 | opt-in when available; never a silent fallback |

**Operator labels are a separate dimension, not a higher privacy tier.**
Project/maintainer and third-party boost, premium and relay nodes use unique
per-node role certificates signed by pinned project/operator roots (12 §2.1);
the daemon shows operator provenance, who can read content and verification
separately, derived from the actual route, verified certificate and hardware
attestation — never from remote index data or UI text. A maintainer-run
unattested boost/premium node is still Shared-mode donor/operator-readable;
"maintainer-run" never implies private. Operator labels grant no special
ranking, moderation or control powers; free Shared mode works with all
operator nodes off, and unknown/expired/revoked role certificates fall back to
ordinary donor status or fail closed.

No silent downgrade: when private-network capacity is busy, the user
waits in the queue or explicitly chooses Local inference or Shared
mode; the app never switches modes by itself. A Shared mode request
does not require the requester to download or run the model locally,
and does not require donating resources (contribution earns priority).
Every resource contribution toggle is off until the user enables it.

## 10. Phase 3 additions (specified before Phase 3 starts)

Normative privacy and data-handling requirements (mode boundary,
prompt-free logging, retention, padding, relay-only Shared inference
transport, donor/relay duties and acceptance tests) are in
[08-privacy-and-data-protection.md](08-privacy-and-data-protection.md)
(06 #37).

### 10.1 Private network mode: attested confidential hardware

- A private-network server runs a published, reproducible server image
  inside a confidential VM (AMD SEV-SNP or Intel TDX) with a
  confidential-computing GPU (H100 class or newer) where it serves
  GPU models. Memory and the CPU–GPU link are encrypted; the
  machine's owner cannot read them through the hypervisor. Vendor/
  hardware trust and side-channel/availability limits still apply.
- Before sending anything, the client checks a fresh hardware
  attestation (vendor-signed report, nonce from the client): the
  measured image must match an image digest published in the
  transparency log (S7) and signed under the update keys (03). The
  session key is bound to the attestation, so only that VM can
  decrypt the chat.
- The image keeps no prompts or answers beyond the session (no disk
  writes, logs without content); this is checkable because the image
  is published and its measurement is attested.
- Served by revenue-funded boost nodes (free queue, 04) and premium
  servers (paid); donors with such hardware may join under the same
  rules. It is not the default for Shared mode. Messages are the
  `gen_*`/`stage_*` messages below inside the attested session.

### 10.2 Shared mode and privacy measures

Shared mode is explicit opt-in and runs inference on ordinary donors.
The donor computes the prompt/activations and **can read them**; these
measures reduce casual exposure and linkability wherever they fit:
- **Unlinkability:** a fresh node key per conversation; chat messages
  are end-to-end encrypted to the conversation key and reach the donor
  through a relay (the relay sees the user's IP, not the content; the
  donor sees content, not the IP). Neither encryption nor a relay hides
  the content from the donor that computes it. No account id, device
  key or stable node id is sent. Receipts are signed with the
  conversation key.
- **Unlinkable credits:** priority is spent as blind tokens (Privacy
  Pass style) issued against earned credits, so spending reveals
  nothing about who earned them. Identity layers, receipts, pairwise
  ledger, token issuance/spending and tests are specified in
  [12-identity-reciprocity-credits.md](12-identity-reciprocity-credits.md).
- **Placeholder swap:** before sending, the client replaces names,
  e-mail addresses, phone numbers, account-like numbers and similar
  with placeholders, and restores them in the answer locally.
- **Sensitive-content warning:** a local check flags health, money and
  secret-looking content and suggests Local inference or private
  network mode.
- **Spread the exposure:** a random donor (or set of stage donors) per
  conversation; in a pipeline the client keeps the first and last
  layers when it can, and no donor holds two neighbouring stages of the
  same conversation.
- **Donor-side defaults:** donor software never writes prompts or
  answers to disk or logs, keeps them out of swap and crash dumps where
  the OS allows, wipes session state at the end and never shows content
  in its UI. This stops casual snooping, not a donor who modifies the
  client — the warning says so.
- **Canary audits:** some audit prompts carry unique fake secrets; one
  found outside the network identifies the donor, whose receipts are
  voided and who is published on the `denylist` channel.
- **Size and timing padding:** prompt and output sizes are padded to
  buckets; tokens are sent in small batches on a fixed cadence.
- **Limits:** these measures do not protect against a donor that owns
  or modifies the host/OS/client. Canary audits can detect/deter some
  scripted leakers after disclosure and denylist them; they cannot undo
  disclosure. Local inference is the fully private option; private
  network mode requires attested hardware.

### 10.3 Messages, executors, checks

Concrete field-level schemas, state machines, warm-route placement, queue/
duty scheduling, DeepSeek-class MoE slicing, failure/recompute rules and
the Phase 3 spike plan are in
[09-shared-inference-routing.md](09-shared-inference-routing.md)
(06 #38); this section is the normative summary.

- **Maintainer whole-model fallback (3a; maintainer nodes only, 06 #45):**
  `gen_offer` (man, max tokens,
  deadline, sampling params) → `gen_accept` (lease id) / `gen_decline`;
  `gen_input` (lease, prompt token ids); `gen_output` (lease, token ids
  with top-k logprobs for spot checks); `gen_cancel`. The requester
  needs no local model. The donor runs the manifest's own GGUF in its
  sandboxed `llama-server`, reached only through the daemon, and only
  when the model plus KV/activation headroom fits its Shared mode
  envelope (or on an operator boost/premium node). Receipts and spot
  checks as below, with steps = output tokens; a spot check re-runs the
  prompt on another donor and compares top-k logprobs on sampled steps.
- **ONNX stage variants (3b, including DeepSeek-class MoE):** a
  tiler-produced variant with `format: "onnx"`: one graph file per
  stage/expert slice (no weights; op allowlist = standard `ai.onnx`
  ops without control flow or I/O ops, plus a named list of ONNX
  Runtime contrib ops for attention/quantized matmul bound into the signed
  pipeline descriptor as `allowed_contrib_ops` and covered by the manifest
  digest), plus external-data weight files. Stage/expert slices are sized to fit the
  donor's RAM/VRAM cap with KV/activation headroom (starting target
  around 1 GiB or smaller where caps require). Graphs and weights are
  files in the manifest like any other, tiled and verified the same
  way. A Shared mode request coordinates a warm route across donors and
  downloads/runs nothing locally; DeepSeek-class MoE is the long-term
  target, starting with smaller models. The implemented runtime boundary
  (19 Dec 2026) validates graph ops/subgraphs/external-data references
  strictly (`internal/onnx`), verifies signed stage files and tensor
  specs (`internal/stageexec`), and runs one stage per governed lease in a
  separate `qm-stage-exec` process using CPU ONNX Runtime over a bounded
  stdio frame with discarded stderr and content-free errors; on Linux the
  helper self-confines with a tighter Landlock read-only filesystem allowlist
  plus seccomp (no network, writes, child exec, ptrace or administrative
  syscalls) before loading ONNX Runtime (P3d); up to 64 named
  input/output tensors per stage step are carried with `tensor_index`/
  `tensor_count` and stage tensors larger than one data frame are split/
  reassembled over bounded `stage_input_chunk`/`stage_output_chunk` messages
  (256 MiB total side cap). Descriptor-allowlisted per-tensor `zstd`/`lz4`
  wire compression applies only when smaller (raw fallback otherwise),
  decompression is bounded to the exact declared tensor size, and receipts
  always bind raw uncompressed tensor digests. Interrupted chunk streams resume on another donor
  via optional `resume_tensor`/`resume_offset` offer boundaries while the
  merged full output is bound by receipt validation, relay 429 back-pressure
  retries with bounded backoff, and partial/in-memory tensor buffers are
  zeroed on abandon/error. Descriptor-driven branching DAG orchestration
  supports multi-output stages and fan-in joins with a single root prompt
  input and single sink token output. MoE `experts` groups execute the router
  stage, decode its signed integer routing tensor (`routing_tensor`/`top_k`),
  select and fan out only the covering expert-slice stages to distinct
  donors, zero-fill unselected slice outputs for the multi-input combine
  stage and apply per-executed-stage receipts; malformed/out-of-range
  routing selections fail closed. Stages carry metadata `checkpoint_ref`
  hashes derived from verified input/output tensors and failed stage attempts
  retry/recompute on another distinct donor within the deadline (receipts
  only for successful attempts). Stage descriptors may declare fixed-shape
  explicit hidden/KV `states` bindings (bounded to 32 MiB per stage); the
  requester zero-initializes state on step 1, transports state tensors as
  verified named stage inputs/outputs across `decodeSteps` (default 1, max 8,
  feeding the previous sink last token into the root token input for later
  steps), and wipes in-memory state buffers on return. Each step uses a fresh
  stage lease/session with no donor-side state persistence/migration. Stage
  config/helper requests enforce an explicit CPU-only execution-provider
  policy and reject non-CPU/GPU provider names before graph/runtime use.
  Real-model transformer hidden/KV validation, real GPU execution-provider
  support and real-model DeepSeek-class MoE scale/placement remain open.
- **Stage messages:** `stage_offer` (man, stage id, max tokens,
  deadline) → `stage_accept` (lease id) / `stage_decline`;
  `stage_input` / `stage_output` (lease, step, tensor whose dtype and
  shape the manifest fixed); `stage_cancel`. Requester-coordinated
  `queue_join` / `queue_pos`; placements are kept warm by the
  requester and re-planned on churn.
- **Shared mode execution limits (06 #34):** work runs in preemptible
  chunks under the donor's sliding-window duty caps with bounded
  burst/overshoot and foreground/lease eviction; a request queues when
  budget is unavailable. The donor runtime queue is bounded
  (entries/per-session/active reservations), exposes advisory `queue_pos`
  position/ETA/expiry updates, handles `queue_leave`, prioritizes verified
  optional priority ranks with fair round-robin among equal ranks, and
  enforces a sliding-window donor admission rate limit; queue state is
  metadata-only and holds no prompts/tensors. `internal/blindtoken`
  implements RFC 9474 RSA blind-token issuance/redemption (device-signed TLS
  issuance requests, pluggable `IssueAuthorizer`, per-device caps, pinned
  key/epoch/denomination/expiry verification, bounded local spent set, <=512
  byte proofs) and `qm-daemon -shared-priority-issuers FILE` wires the
  verifier into donor `queue_join`; optional strict private 0600 `StatePath`
  persistence keeps issuer caps and verifier spent digests across restarts
  with atomic rollback, while public issuer service deployment/governance,
  multi-instance/HA state and client blind-token spend UX remain open. Local inference is not
  donation and runs at the user's chosen rate/settings. Memory must fit
  caps; Shared mode throughput is not full-GPU speed, while operator
  boost/premium nodes are outside the volunteer 10% envelope.
- **Receipts:** deterministic CBOR signed by both node keys:
  `{ v, man, stage, lease, steps: [from, to], in_hash, out_hash,
  requester, donor, start, end }`, where `requester` is the
  conversation key (§10.2). Proves agreement, not correctness. Receipt
  weighting, pairwise ledger, portable receipt bundles/in-memory issuer
  (`internal/reciprocity` deterministic-CBOR bundle + TLS-only
  `/v1/receipts/redeem` with privacy-preserving distinct-requester caps) and
  blind-token runtime rules are in
  [12-identity-reciprocity-credits.md](12-identity-reciprocity-credits.md);
  optional strict private 0600 `StatePath` persistence is implemented for
  both issuer primitives; donor `ReceiptWallet` collection, `-portable-issuer`
  TLS redemption, daemon `GET/POST /api/reciprocity/portable[ /redeem]` API
  and app Share & donate redemption UX are implemented; public issuer
  deployment and multi-instance/HA state remain pending.
- **Spot checks:** auditors re-run 2% of steps, and 100% of a new
  donor's first 20 leases. Pass = cosine similarity ≥0.999 for fp16
  hidden states (starting value; tune in Phase 3). A failure voids the
  donor's receipts for that lease and is published on the `denylist`
  channel by auditors the user follows. No fraud proofs or slashing —
  float kernels differ across GPUs. Audit requests are
  indistinguishable from real ones (same keys, relays, sizes, timing),
  so a donor can't behave only when checked. Runtime whole-model spot-check
  scheduling and alternate-donor replay are implemented (bounded in-memory
  queue, top-k logprob divergence comparison, non-double-counted replay
  receipts, metadata-only `GET /api/spot-checks` results and `Ledger.VoidLease`
  on mismatch). Pipeline stages with float hidden-state/logit outputs are
  assigned bounded in-memory alternate-donor replay spot checks
  (`audit.StageSpotRuntime`), comparing finite/nonzero hidden vectors by
  cosine >=0.999 and non-float outputs exactly, wiping transient tensors after
  replay/close, ignoring replay receipts, voiding mismatched leases and
  exposing metadata-only `stageStats`/`stageResults` plus
  `/api/status.stageSpotChecks`; real-model tolerance calibration and
  external auditor denylist distribution channels remain pending (canonical
  signed bundle CLI `qm-sign denylist-bundle`/`verify-denylist-bundle` and
  atomic daemon `POST /api/denylist/bundle` import are implemented).

### 10.4 Embedding models (post-v2, specified now)

Full design: [docs/design/embedding-models.md](docs/design/embedding-models.md).
Not in v1/v2; specified so catalogue and wire choices stay compatible.

- **Manifest class:** `class: "embedding"` (default `chat`) with signed
  `pooling` (`mean` | `cls` | `last` | `max`), optional `output_dim`,
  `max_seq_len`, `normalize`. Embedding manifests without `pooling` are
  invalid. Tokenizer assets unchanged (§2.2).
- **Tiles:** unchanged §2.1 roles (`header`, `layer/<i>`, `embed`, `head`,
  `other/<k>`). Encoder-only models may omit `head`.
- **Local API:** `POST /api/embeddings` — `{ model, input: [string],
  truncate }` → `{ dim, pooling, vectors }`. Loopback, token/Host/Origin
  checks, metadata-only activity (model id, token count, dim; never text or
  vectors). Overlong input without `truncate` is 400.
- **Shared mode (post-v2):** dedicated `embed_offer` / `embed_input` /
  `embed_output` messages (not `gen_*` sampling fields). One forward, one
  sealed vector frame (P5 padding rules). Donor runtime (`sharednode.ServeEmbedDonor`/`RequestEmbed`) and daemon wiring
  (`mode: "embedding"` donor config, `POST /api/shared/embeddings`,
  `POST /api/models/{id}/shared-embeddings`) are built; the user-facing
  Shared gate stays with the rest of post-v2 (05). Donor-readable warning must cover
  embedding work. Spot check = alternate-donor re-embed, cosine ≥ 0.999
  (Q8_0 tolerance; not bitwise). Receipts stay metadata-only — no vectors.
- **Gate (05):** cosine(Ours, Reference) ≥ 0.999 mean on a fixed sentence
  set; local API never leaks vectors; Shared donor warning covers embeddings.

## 11. Versioning

- `schema` (manifest), `v` (wire, receipts), `tiler` and tracker API
  version move independently. A client MUST refuse anything with a
  version it doesn't know and MUST keep accepting older ones until a
  published end-of-life date.
- A new tiler version produces new manifest digests; old ones stay valid.

## 12. Fixed choices and remaining open items

Fixed (starting values, revisable with evidence in 06):
- Eval suite `qm-eval-0`: perplexity on a fixed public text set,
  an MMLU subset, GSM8K, IFEval — run identically on the quant and the
  full-precision reference.
- Tracker announce interval 30 min; peer-exchange cap 20.
- Piece 1 MiB; stall limit 5 s; hole-punch wait 10 s (S1).
- HTTPS: 8 parallel ranges, re-resolve hourly (06 #21).
- Spot-check rate and tolerance as in §10.
- Shared mode caps: sliding-window ~10% duty/bandwidth ceilings with
  bounded bursts and preemption; memory ≤10% of the machine's own
  RAM/VRAM; volunteer donors run pipeline slices only, never a whole
  model; whole-model routes only from certified maintainer nodes
  (CPU-only, 25% CPU/RAM) (06 #33/#34/#45).

Open:
- Hugging Face's egress allowance for anonymous app traffic (S2: no
  published number; ask them). Mirror: project server (06 #12; public
  hostname/TLS pending).
- Symmetric / double NAT direct-path rate (S1 open).
- Rekor DSSE acceptance (§4.1 spike).
- MoE per-model `experts.group_size` tuning (§4).
- Exact curated ONNX contrib-op list policy (the signed descriptor-bound
  `allowed_contrib_ops` validation mechanism is implemented; the project's
  curated op-name list remains a policy choice).
- Shared mode throughput targets under default 10% caps; warm-route
  scheduling under churn; DeepSeek-class MoE pipeline feasibility
  (start with distills/smaller MoE; full 671B-class likely needs
  co-located boost nodes first).
- Model request/vote anti-abuse policy and optional third-party curated
  index trust policy (06 #35; workflow/acceptance tests in
  [10-model-catalogue-and-requests.md](10-model-catalogue-and-requests.md)).
- Detailed Shared inference open items (pipeline
  manifest schema vNext, real-model long-context/large-model KV-cache state
  behavior and KV migration policy, relay transport,
  blind-token crypto selection, DeepSeek partition sizes/throughput) are
  tracked in [09-shared-inference-routing.md](09-shared-inference-routing.md) §9;
  identity/credit open items in
  [12-identity-reciprocity-credits.md](12-identity-reciprocity-credits.md) §8;
  relay operational items in
  [13-relay-operator-runbook.md](13-relay-operator-runbook.md).
- Hosted project index and publishing flow, production signing-key
  custody (06 #13), and Rekor inclusion proofs in client acceptance
  (§5). Hybrid manifest/tiler-list signing and verification
  (`qm-sign`, `internal/provenance`), signed tombstones, the signed
  tracker and the combined peer+HTTPS scheduler exist in the Phase 0
  MVP.

### 12.1 Where the Phase 0 MVP differs from this spec

Checked against the code on 19 Dec 2026. Each line is either a gap to
close or a value to re-decide in 06 with evidence.

- **Piece size:** the daemon asks the sidecar for 256 KiB pieces
  (`internal/transfer/service.go`, sidecar default `piece_kib` 256),
  not 1 MiB (06 #25). 256 KiB was set for the 16 MiB loopback
  five-seeder lab, where 1 MiB left too few pieces; re-measure on the
  7–8B test model before fixing either value.
- **Compiler planning:** the baseline hardware/cost-model compiler
  (`internal/compiler`, `qm-plan`) selects a fitting variant/draft, estimates
  TPOT/first-token time and emits plan priorities (`internal/plan`,
  `-tile-plan`, sidecar `tile_priorities`: header, draft, needed, rest,
  then rarest-first from peer `have` maps). Draft-first progressive execution
  is wired: the daemon downloads the compiler's draft first, answers chat on
  it (labelled via an `answeredBy` SSE event) until the full model is local,
  and resumes pending plans after a restart. The Phase 1 TPOT-prediction gate
  on heterogeneous machines remains pending. Reciprocity/tit-for-tat weights peer and upload scheduling from the
  local ledger.
- **GPU/VRAM resource monitor:** the watchdog runs a Phase 2
  `internal/governor.ResourceMonitor` with an injectable `GPUSampler`; the
  default `internal/hardware` NVIDIA sampler reads `nvidia-smi` utilization/
  memory and compute-app PID/VRAM. While registered Shared donor PIDs are
  active, measured GPU-busy time is debited to the GPU duty bucket (so
  `CanStartQuantum` stops over-budget work); above `gpu.vramBytes` the
  largest tracked donors are killed until under cap and their leases revoked.
  Untracked/Local GPU processes are never charged or killed; unavailable/
  unattributed metering while GPU donation is active fails closed by killing
  tracked donors. `infer.ChatShared` registers the executor PID before
  streaming and fails closed if registration fails. AMD/Intel/Metal samplers,
  real-device overshoot measurements and the Phase 2 GPU gate remain pending.
- **Activity log and live UI meters:** `internal/activity` stores a bounded,
  metadata-only 0600 local event log (fixed token/ID/count/duration fields,
  no free-text/content field); download, seed, peer-fetch and Shared
  inference paths append events, the watchdog persists its own bounded 0600
  log of envelope updates, guard transitions and monitor kills (no PIDs), and
  `qm-daemon` merges both newest-first for `GET /api/activity` and
  `/api/status` (falling back to local events if the watchdog is unreachable).
  `-activity-retention` (default 720h, `0` disables) prunes old metadata-only
  events at startup. The app shows live CPU/GPU duty-vs-cap, VRAM/kill/
  unavailable, RAM used/total, disk free/total and session peer-download
  meters plus the recent metadata-only activity list on Share & donate, a
  non-blocking local sensitive-content warning (fixed category labels only,
  never transmitted/stored), the Shared requester chat UI (signed manifest
  tokenizer assets tokenize/detokenize locally, with in-memory placeholder
  swapping/restoration and clearing on New chat/unmount/leaving Shared) and
  explicit per-conversation export to a
  browser-downloaded file after a plain warning (still memory-only in the app).
  The donor cache manager
  (`internal/cache`) enforces the envelope `disk.maxBytes`/`maxFreePct` quota
  inside `<state-dir>/cache` only: SHA256-verified copies, a strict 0600 index
  that fails closed if malformed/insecure, LRU eviction and an unmeetable
  free-space reserve rejected before commit; user local model files are never
  eviction candidates. `GET /api/cache` lists entries/stats,
  `DELETE /api/cache/{id}` removes one entry, envelope updates push limits and
  evict excess, `/api/status` carries cache stats and Share & donate shows
  cached bytes. Explicit verified cache population is available through the
  `qm-cache` CLI (`add`/`list`/`stats`/`remove`/`enforce`/`prune`);
  `cache.Manager.PruneOlderThan` and `/api/status`/CLI retention support
  remove entries unused beyond a chosen age without touching local model
  files.
  `transfer` resolves verified cached entries (`cache.Manager.Resolve`)
  matching redistributable signed catalog manifests — full manifests or
  verified file subsets for a donor stage slice — and seeds them only when
  Shared mode + seeding + storage-cache opt-ins are enabled, stopping cache
  seeds immediately when StorageCache is turned off. On successful Shared
  executor completion (`ChatShared`/`ChatSharedTokens`) and successful
  pipeline-stage execution, the daemon populates the opted-in donor cache with
  verified manifest files (or that stage's graph/weight subset through
  `cache.Manager.PopulateSlice`) only while Shared mode and the
  Disk/StorageCache resource are enabled; quota/free-space/verification
  failures are recorded as metadata-only cache activity events and never
  affect inference results.
- **Separate upload/download network caps:** the envelope's independent
  `network.upPct`/`downPct` (or lower `upKbpsOverride`/`downKbpsOverride`
  Kbit/s overrides) are pushed to the sidecar `set_rate` using
  `-uplink-mbit`/`-downlink-mbit` (default 20 Mbit/s assumptions). The
  sidecar applies a shared upload token bucket to seed streams and a separate
  shared download token bucket to peer-fetch stream reads before bao
  verification/writes; Local mode stops the sidecar and clears caps. Legacy
  settings/API/UI expose lower-only `uploadCapPct` and `downCapPct`; tests
  cover independent lowering, override precedence, sidecar command payloads,
  Rust limiter/reader tests and app slider updates. HTTPS fallback tile and
  shared-piece range downloads are paced by a context-aware 250 ms-burst
  limiter derived from the same Shared-mode envelope down cap
  (`-downlink-mbit`/`downPct`/lower Kbit/s override); Local mode and disabled
  network donation remain unlimited (`internal/download` tests cover pacing,
  unlimited mode and cancellation, and `qm-daemon` tests resolve the envelope
  cap).
- **Operator role certificates:** `internal/rolecert` and `qm-sign`
  (`role-cert`, `role-revoke`, `verify-role-cert`, `keygen -operator-roots`)
  implement hybrid-signed boost/premium/relay role certificates with pinned
  roots, strict canonical JSON, privacy-class/role constraints, bounded coarse
  capabilities, short TTLs, exact boundary expiry checks, signed revocation
  snapshots/unions, fail-closed revoked/unknown-root handling and domain-
  separated node-key possession proofs. Daemon route labels are derived from
  the verified route rather than UI/index text: `rolecert.RouteVerifier` /
  `RouteLabeler` re-verify pinned-root certificates and signed revocations on
  each request and fail closed (ordinary-donor labels) on unknown, expired,
  revoked or tampered certificates; `qm-daemon -operator-roots -operator-cert
  -operator-revocation` configures the route, `GET /api/status` exposes the
  three independent labels, and Local chat SSE streams begin with daemon-
  derived Local labels. Shared donors can attach their role certificate and
  a canonical session-bound node-key possession proof (`RoutePossessionContext`
  over manifest/stage/donor/relay/session) to signed tracker route hints;
  requesters verify the certificate against pinned roots and revocation lists
  plus `VerifyRouteOperator` possession, reject relay-role credentials for
  compute routes, and expose daemon-derived route labels in Shared API
  responses/app chat. Unknown/expired/revoked/tampered or unpinned operator
  credentials fall back to ordinary-donor labels. Seeding tracker announces
  bind an optional role certificate with an announce-scoped possession proof
  over manifest/relay/have/timestamp and canonical ticket/certificate
  digests; daemons attach only locally verified certificates matching their
  node key, pinned `qm-tracker -operator-roots/-operator-revocation`
  verifies them, and peer records echo the signed announce for independent
  client verification.
- **Transparency-log inclusion proofs:** `internal/transparency` implements
  RFC 6962 leaf/internal hashing, Merkle inclusion-proof verification,
  hybrid-signed canonical checkpoints with pinned log roots, bounded TTLs and
  strict expiry, and strict proof bundles containing the checkpoint,
  `man:<hex>` leaf record and bounded sibling hashes. `qm-sign keygen
  -transparency-roots` writes pinned log roots and `qm-sign verify-inclusion
  -proof FILE -log-roots FILE [-manifest man:<hex>]` verifies bundles. Signed
  catalogues can require proofs with `catalog.LoadSignedDirWithProofs` and
  `qm-daemon -transparency-roots` (`manifests/<name>.json` needs a strict
  `manifests/<name>.json.proof.json`; missing/invalid/expired proofs reject the
  whole catalogue). The public Sigstore Rekor acceptance SPIKE (S7), production
  log/key custody and proof publication tooling remain pending; preview
  manifests stay honestly labelled preview. `internal/attest` verifies
  threshold-signed image records/proofs and `qm-sign verify-image-policy`
  checks them at a chosen time.
- **Phase 3 protocol/session/audit/update primitives:** `internal/cbor` +
  `internal/sharedproto` provide strict deterministic CBOR framing and bounded
  validation for all Phase 3 `gen_*`/`stage_*`/`queue_*`/`have` messages;
  `internal/sharedflow` implements requester/donor whole-model and pipeline
  state machines plus prompt/output/wire padding buckets and fixed-cadence
  token batching; `internal/relaywire` implements fresh X25519 conversation
  handshakes, HKDF-SHA256 directional AES-256-GCM frames with sequence
  anti-replay/padded buckets and fail-closed relay-only path enforcement;
  `internal/audit` implements signed deterministic-CBOR denylist records with
  pinned auditor verification, a bounded 0600 store/`OnRevoke` hook, spot-check
  sampling (2%/first-20 leases), strict audit-request CBOR, cosine comparison
  (>=0.999) and a bounded runtime scheduler/replay/auditor loop (whole-model
  top-k logprob capture/frames, alternate-donor replay with fresh conversation
  key and non-double-counted receipts, in-memory withheld replay data wiped
  after use, metadata-only results, lease voiding on mismatch and
  `GET /api/spot-checks`). `internal/update` + `qm-sign release`/`verify-update`/
  `denylist`/`verify-denylist`/`denylist-bundle`/`verify-denylist-bundle`
  implement hybrid 2-of-3 threshold release
  verification (all pinned keys for emergency), canonical payload binding,
  48 h first-seen delay and monotonic per-channel rollback protection with
  strict 0600 state. Warm-route planning/cache (`internal/warmroute`, with
  `Replan`/`Cache.Replan` churn exclusion and `qm-route` CLI),
  stage/MoE/non-control-flow ONNX descriptor validation (`internal/pipeline`),
  composed encrypted protocol sessions (`internal/sharedsession`), a production
  HTTPS relay-only transport (`internal/sharednet`: bounded in-memory opaque
  frame mailboxes, TLS-only client/relay handler, relaywire introduce
  handshake over the relay; `qm-relay` reference TLS relay command) with
  separate requester/donor protocol drivers (`internal/sharednode`), an
  in-process two-party encrypted whole-model/pipeline harness
  (`internal/sharedrun` over a simulated opaque relay with padded-frame/
  ciphertext checks, fail-closed cases, receipts/ledger/spot-check wiring),
  `infer.Manager.ChatSharedTokens`/`ChatSharedTokensLogprobs` (detokenize →
  governed ChatShared stream → tokenize via llama-server, with admission/
  lease/duty/PID tracking and optional bounded top-k logprob capture for
  spot-check replay, plus optional daemon `-shared-donor-config` single-session
  donor wiring that
  reports guards, grants/renews/revokes watchdog leases and executes through
  `sharednode`; optional `stage` config runs a signed pipeline stage through
  `internal/stageexec` + `qm-stage-exec` over a separate CPU ONNX Runtime
  process with strict ONNX graph validation (`internal/onnx`), governed
  admission/duty/lease renewal and metadata-only errors), signed manifest tokenizer assets (`internal/tokenizer`:
  `hf-tokenizer-json-bpe/0` tokenizer.json/tokenizer_config.json hashes,
  template hash verification, bounded chat-template rendering with Qwen3
  fixture coverage, cached HTTPS fetch under the source allowlist, local BPE
  encode/detokenize) with `POST /api/models/{id}/shared-chat`, the app Shared
  requester chat path and a sequential pipeline-stage requester
  (manifest `pipeline` descriptor -> token-ID input tensor -> relay-only
  `stage_*` sessions -> integer token or float-logits sampled output tensor ->
  local detokenize, with per-stage receipts/credit), relay config/role-cert/split-trust
  validation (`internal/relayconfig`, `qm-sign verify-relay-config`, and
  daemon `-relay-config` request-time relay certificate/revocation pinning
  that excludes unlisted/expired/revoked relay routes fail-closed) and
  best-effort key/buffer wipe
  (`internal/privacy.Zero*`, relaywire Close) are implemented with tests.
  Loopback TLS network P4/P5 tests cover whole-model and pipeline sessions over
  real loopback sockets with relay ciphertext/canary checks and
  tamper/plain-HTTP/oversize fail-closed behavior.
  Private-network attestation policy verification (`internal/attest`,
  `qm-sign image-record`/`verify-image-policy`) verifies fresh client-nonce
  reports via a pluggable vendor `ReportVerifier`, session-key binding,
  2-of-3 threshold signed and transparency-logged image records, expiry/
  revocation and rollback epochs, failing closed with no Shared fallback.
  `internal/attested` provides the runtime HTTPS attestation endpoint/client
  handshake with bounded expiring pending X25519 session keys, pluggable
  report issuer/verifier, redirect/TLS/replay refusal, and attested-peer key
  pinning in `sharednet` (`OwnKey`/`ExpectedPeerKey`) so `gen_*`/`stage_*`
  messages execute only inside the verified encrypted session.
  Linux AMD amdgpu sysfs busy/VRAM sampling with NVIDIA-then-AMD fallback
  (`FallbackGPUSampler`; no per-process attribution, so active donation fails
  closed) is implemented; daemon update verification state endpoints
  (`/api/update` observe/install with `-update-state`/`-update-keys`, no
  installer execution), app consumption of daemon-decided SSE route labels,
  and bounded `reciprocity.Ledger.VoidLease` rejection of denylisted lease
  receipts are wired. The daemon optionally opens a pinned-auditor denylist
  (`-auditor-keys`/`-denylist-state`, `GET/POST /api/denylist`, atomic
  canonical publication bundles at `POST /api/denylist/bundle`), reconciles
  persisted leased voids at startup and calls `Ledger.VoidLease` on revoke;
  `POST /api/reciprocity/receipts` accepts dual-signed receipts into the local
  ledger with replay/party/lease-void checks. Production transport/executor
  wiring exists for a configured single-session donor
  (`internal/sharednet` TLS relay transport + `internal/sharednode` drivers +
  `infer.ChatSharedTokens` + `qm-daemon -shared-donor-config` with
  guard/lease renew/revoke; `qm-relay` reference TLS relay; `POST
  /api/shared/chat` route selection + over-wire signed receipt exchange +
  ledger/denylist integration; `TypeReceipt` exchange), verified by loopback
  TLS network P4/P5 tests and a real two-daemon acceptance test.
  `qm-tracker` also exposes signed metadata-only warm-route hints
  (`/v0/routes/announce`, `/v0/routes/withdraw`, `/v0/routes`) published and
  withdrawn by configured Shared donors and consumed by requester discovery.
  Separate-host packet-capture P4/P5 evidence, iroh relay/rendezvous
  integration/deployment, advanced route/operator requester UI, MoE
  expert-group routing, real ONNX GPU-provider execution (CPU-only provider
  policy is enforced fail-closed; resumable stage tensor streaming up to
  256 MiB per side is implemented), real vendor quote parsers/private-network daemon
  route wiring and attested image deployment, public blind-token issuer
  deployment/multi-instance issuer state and installer/production key
  custody remain pending (optional private 0600 persistence across restarts
  is implemented).
- **Publication/operations tooling:** `internal/transparency.LocalLog` +
  `qm-sign log-append`/`log-proof` produce append-only local log checkpoints
  and inclusion-proof bundles verifiable by `verify-inclusion` (public Rekor
  S7/log deployment still pending); `catalog.PublishSignedDir` verifies a
  staged signed/proofed catalogue and atomically publishes it; signed local
  index policy (`catalog.IndexPolicy`) models default project vs explicitly
  acknowledged third-party roots, independent Shared keys, root removal,
  per-manifest donor share opt-in and the third-party warning label;
  `qm-requests-admin` provides maintainer `reports`/`patch`/`tombstone` CLI
  operations plus `POST /v0/admin/tombstone` request-status automation;
  `qm-requests` with an admin token serves an embedded same-origin `/admin`
  maintainer console (strict CSP, static same-origin assets, plain-text
  rendering, token only in page memory);
  `GET /api/reciprocity` and `/api/status` expose metadata-only pairwise
  ledger meters rendered on Share & donate; `qm-sign catalog-publish` and
  `verify-index-policy` expose verified catalogue publication/index policy
  checks, `qm-sign update-roots`/`update-observe`/`update-install`/
  `update-status` expose the threshold update lifecycle state,
  `qm-sign verify-relay-config`/`image-record`/`verify-image-policy` cover
  relay split-trust and attested-image policy tooling, `qm-route` builds and
  re-plans warm-route hints from metadata-only JSON, and `qm-cache`
  manages/prunes explicit verified donor cache entries. Hosted index
  deployment, production key custody and C8 usability testing remain pending.
- **Privacy acceptance P2/P8/P10:** a real daemon process test sends unique
  Local chat canaries, exits gracefully, restarts and hard-kills the process,
  then scans state/temp/crash/work dirs and logs (no canary persists or
  reappears); the app P2 test scans localStorage/sessionStorage/cookies/
  IndexedDB/console across send, New chat clear and remount; P8 API and app
  tests cover account-free metadata requests/votes with no voter/device/bucket
  identity, cookie linkage or persistence; P10 regression tests cover API
  token/Host/Origin/preflight/no-store/native-header defenses, llama-server
  private-socket/per-session-key isolation, hybrid-signature/trust-list
  tampering, and strict Tauri CSP/no-remote-script/unsafe-sink checks. The app
  also runs a local-only sensitive-content warning test (fixed categories, no
  matched text stored/transmitted) and explicit export test (download only
  after confirm + plain warning, no Web Storage write). The daemon and app CI
  workflows run these P2/P8/P10 steps alongside the existing S5 sandbox tests.
