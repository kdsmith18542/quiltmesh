# Embedding models

Date: 20 Dec 2026. Status: implemented (eval gate passes, `spikes/results/E1.md`); the user-facing Shared embeddings release is post-v2.
Builds on: tiler `embed`/`head` roles (SPEC §2.1), Shared mode whole-model
donors (09), model catalogue/requests (10), and the S9 GGUF forward work
(`spikes/S9-onnx-llama`).

## Intent

Quiltmesh today is generative: token in, tokens out. Users and local apps
also need **vector embeddings** — for semantic search, clustering, RAG over
local documents, and matching. The product should offer first-class
**embedding models** in the same catalogue, with the same verified download,
privacy posture and (later) Shared-mode serving as chat models.

This is **not** v1 (Phases 0–2) and **not** v2 (Phase 3 chat serving). It
is a planned extension so tiler/catalogue/API decisions made now do not
paint us into a corner.

## Goals

1. **Catalogue:** an embedding model is a normal signed manifest entry with
   an explicit model class (`embedding`) and a pooling policy. No arbitrary
   uploads (06 #35).
2. **Local first:** one-click download + `POST /api/models/{id}/embeddings` on the
   daemon, same trust tiers and consent as Local chat. Fresh install never
   enables Shared mode.
3. **Tiler-native:** `embed`/`head` tiles already exist (SPEC §2.1); an
   encoder body (`blk.*`) tiles the same way. Large `embed` tables stay
   splitable (S8 Gemma 1.93 GB `per_layer_token_embd` lesson).
4. **Honest privacy:** embeddings are derived from the input text and are
   **more** identifying than a chat reply summary. UI/labels must say who
   can see the vector (08 §5 / SPEC §9 trust tiers). No silent “just a
   helper” framing.
5. **Shared mode later, opt-in:** a donor that computes embeddings for a
   requester is a **compute donor** with the same donor-readable warning as
   chat. Vectors and prompts stay E2E-encrypted on the wire; the donor sees
   the input it embeds (SPEC §10.2).
6. **Deterministic vectors** across machines for the same model, tokenizer
   and pooling, so apps can cache and compare.

## Non-goals

- Training or fine-tuning embedding models.
- Cross-encoder / rerankers (a later class).
- Multimodal embeddings (image/audio) — design for a `modality` field so
  they can be added, but do not implement.
- Hosted vector DB / nearest-neighbour service. We ship the vectors; apps
  index them.
- Bit-identical floats across CPU/GPU backends (Q8_0 gemv is not bitwise;
  see S9). We require **cosine similarity within a stated tolerance** on a
  fixed eval set (05 gate).

## Model class and manifest

Extend the signed manifest (`manifest.Model` / `Variant`) with:

```json
{
  "class": "embedding",
  "pooling": "mean" | "cls" | "last" | "max",
  "output_dim": 768,
  "max_seq_len": 512,
  "modality": "text"
}
```

- `class` defaults to `chat` for existing manifests (06 compatibility).
- `pooling` is required for `class=embedding` and is **part of the signed
  payload** so clients cannot be tricked into comparing CLS vs mean vectors.
- `output_dim` is advisory for UI/tools; the real dim is the model output.
- Tokenizer assets are the same signed `tokenizer` block as chat (09 §2.2).

Tiler rules stay unchanged: `header`, `layer/<i>`, `embed`, `head`,
`other/<k>`. Encoder-only BERT-likes may have `blk.*` plus `embed` and no
`head`; that is valid.

## Local API (daemon)

`POST /api/models/{id}/embeddings` (loopback, token/Host/Origin checks like chat):

Request:

```json
{ "input": ["hello", "world"], "truncate": true }
```

Response (metadata + vectors; never logged):

```json
{ "model": "<id>", "dim": 768, "pooling": "mean",
  "vectors": [[0.01, ...], [0.02, ...]] }
```

- `input` is 1 to 32 strings, 256 KiB of text in all.
- `truncate: true` clips to `max_seq_len`; `false` → 400 on overlong input.
- Vectors are L2-normalized **only if** the manifest's `normalize` field says
  so (default **unnormalized**, matching upstream weights).
- Same mode boundary as chat: no listener/tracker/seeding in Local.

CLI: `qm-embed -model <id> -input "text"` for scripts and tests.

## Shared mode

Built in the daemon and tested across hosts
([EP1](../../spikes/results/EP1.md), [EP2](../../spikes/results/EP2.md)).

In the app, the embeddings screen offers "This device" or "Shared mode" when
Shared mode is on. This device stays the default for a downloaded model. Without
a download, Shared mode is the only choice. The screen says that the donor can
read the text and its vector. Overlong text is refused, not clipped.

The app uses `POST /api/models/{id}/shared-embeddings`, which takes text. The
requester's daemon turns it into tokens with the model's signed tokenizer
(byte-level BPE or BERT WordPiece), special tokens included. The donor runs those
tokens as they are. Local mode uses llama.cpp's own tokenizer, which splits some
scripts, such as Hindi and Korean, differently from the signed one. Local and
Shared vectors for such text can differ.

A request with several texts runs them one after another, each as its own
session. A donor serves one session at a time. While it is busy or opening the
next one, the requester looks the route up again and retries for up to 15
seconds. It retries only when the donor was not sent the text. The relay gives
the requester side of a session to the first client that claims it and refuses
others at once.

The daemon has the project's public operator keys built in and accepts a
whole-model route only from a server they certify. `-operator-roots` replaces
them.

Whole-model donor path, not a new transport (since 06 #45 this runs on
certified maintainer nodes until embedding slices exist):

1. Requester uses `POST /api/shared/embeddings` with the same warm-route
   selection, receipts and spot checks as `POST /api/shared/chat` (09).
2. Wire is a thin `gen_*` sibling or a `class=embedding` offer that runs
   **one forward**, no sampling, no KV decode loop. Prefer a dedicated
   `embed_offer`/`embed_input`/`embed_output` pair so chat-specific fields
   (top-k, sampling, streams) cannot be misread.
3. Padding/cadence (08 §5, P5) apply to the single output frame set: the
   vector is one tensor, sealed to the worst-case size for `output_dim`
   and a batch of requests.
4. Donor-readable warning must mention **embedding** work (vectors can
   reveal topic/similarity). Private-network mode only on attested hardware
   (06 #32).
5. Spot checks: re-embed a short probe on an alternate donor and compare
   cosine ≥ 0.999 (CPU Q8_0 tolerance from S9); mismatch voids the lease.

## Privacy (08)

- **Local:** vectors never leave the machine unless the app exports them.
- **Shared:** donor sees the tokens it embeds; relay sees sizes/timing only.
  Same as chat content, plus: the **vector itself** is sensitive (membership
  inference). E2E encrypt the vector on the wire; do not put it in receipts
  (receipts stay metadata-only).
- Activity log: model id, token count, dim — **no** vector, no text.
- Export: explicit, like chat export (08 local sensitive/export).

## Trust and catalogue (10)

- Embedding models are maintainer-curated like chat models. No arbitrary
  uploads. Requests page gets a `class=embedding` bucket.
- Trust labels (SPEC §9) show “local” / “Shared — donor can read the text”.
- Same signed catalogue, tombstones and update path.

## Performance notes (from S9)

- Q8_0 gemv quantizes activations; cosine similarity to a f64 reference is
  ~0.9999+ on a single token. Multi-token mean-pooling should be checked on
  a fixed eval set.
- CPU donor is fine for 768-dim models; GPU via allowlisted EPs
  (`stageexec` provider allowlist) later.

## Alternatives considered

1. **Ship only `POST /api/models/{id}/embeddings` on chat models (last hidden).**
   Rejected: pooling/normalization would be ad hoc; catalogue would not
   say what the vector is.
2. **Require a separate embeddings binary.** Rejected: same daemon
   supervisor, same trust tiers; a second app is worse for non-technical
   users.
3. **Bit-identical vectors across backends.** Rejected as a gate; S9 shows
   Q8_0 gemv is not bitwise. Use cosine tolerance on a fixed eval.

## Open questions (resolve in the plan / 06)

- Whether Shared embeddings ship before or after Phase 3 chat gates pass.
- Max N inputs per request on a donor (batching vs privacy).

Settled: `nomic-embed-text-v1.5` is the first catalogue entry; the manifest's
`normalize` field decides L2 normalization; the Local API takes 1 to 32 texts
a request.
