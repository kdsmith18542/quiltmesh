# Slice downloads for chain donors

Status: built, tested in the P6 lab
([P6](../../spikes/results/P6.md), 23 Dec 2026), the live development rollout
and a cross-host GPU test (27 Dec 2026). Implements the "slices only" rule of
[06 #45](../../06-decisions.md) for the donor chain in
[skippy-chain](skippy-chain.md).

## Intent

A chain donor downloads, stores and loads only the parts of a model that its
layer range needs, so that a small share of an ordinary PC is useful.

**Goals**

- A donor with a layer range never downloads, stores or loads the whole model
  file.
- Every byte a donor loads is checked against the signed manifest.
- No change to the manifest, the tiles, the mirror or the Skippy fork.

**Not covered**

- Choosing which donor holds which layers automatically: see
  [shared-mode-assignment](shared-mode-assignment.md). A donor configuration
  file can still name the range for tests and maintainer nodes.
- Models split across several GGUF files, MoE expert groups and macOS
  donors (the chain worker runs on Linux and Windows).

**Must not happen**

- A slice listed as a downloaded model, used for Local chat, or seeded as a
  download.
- A donor serving from data that failed or skipped verification.

## Approaches

| Approach | For | Against |
|---|---|---|
| **A. Sparse file** (chosen): a full-size file holding only the header and the needed tiles | Uses the existing tiles, mirror and verification; Skippy unchanged | Depends on Skippy never reading the empty parts; needs a filesystem with sparse files |
| B. Rebuilt slice file: a new, smaller GGUF written from the tiles | No empty parts | A GGUF writer to maintain, and a second file identity |
| C. Skippy layer packages | Skippy's own format | A second copy of every model on the mirror, new signed files, and split serving needs a newer package version |

## What was verified

**P6 lab with real donors (23 Dec 2026, CPU, one Linux machine,
[P6](../../spikes/results/P6.md)):** three daemon donors with no
configuration files, automatic tracker assignments and the real planner and
sandboxed worker downloaded and served Qwen3 8B Q4_K_M slices. Their layer
ranges were 5–19, 18–36 and 0–30 at shares of 10/15/20%. Sparse slices
allocated **1,522 / 2,490 / 3,606 MiB** against a **4,794 MiB** full model
file, and the requester held no model file. Three greedy replies through the
chain matched the full model, taking 18.7–20.6 s to first text and about
3.9–4.0 tokens/s. A simultaneous chat waited in line and then answered; a
killed donor with unique layers left capacity in 45 s. Slices came from an
HTTPS range mirror with tile verification.

**Cross-host GPU test (27 Dec 2026):** two GPUs on different hosts
(RTX 3090 and RTX 5060 Ti) downloaded and served two automatic Qwen3 8B
slices through the daemon's Shared chat path and the public relay.

Earlier spike: Qwen3 0.6B Q8_0, three stages (layers 0–8, 8–20, 20–28), the
fork's Vulkan release bundle running Skippy directly, on the CPU and on one
GPU:

- Replies from sparse files were identical to replies from full files on three
  prompts.
- Zeroing one tensor that a stage needs changed the replies, so the comparison
  detects missing data.
- Each stage planned from its own sparse file. The planner's file hashes then
  differ between stages, and the chain runs regardless.
- The planner run on the header alone (about 6 MB) lists the same tensors for
  each stage as on the full file.
- Skippy does not verify file contents against any hash.

| Stage | Data on disk, of 639 MB |
|---|---|
| First, layers 0–8 | 305 MB |
| Middle, layers 8–20 | 207 MB |
| Last, layers 20–28 | 305 MB |

The first and last stages both hold the token embedding, which is large in
this model.

Still not verified:

- Slices of other architectures and larger models, including ones with
  next-token prediction blocks: whether the worker reads tensors of those
  blocks that the planner does not name. The MoE chains run so far
  did not use slices downloaded by the daemon.
- Models split across several GGUF files, MoE expert groups, and wider
  home-network or NAT chains.
- macOS donors, and long contexts or speed targets. Windows donors have
  downloaded and served slices ([skippy-chain](skippy-chain.md)).
- Failure paths over real connections (retries, source changes and
  re-verification after a damaged or changing slice).

## Design

### Which tiles a range needs

1. Fetch the `header` tile and verify it.
2. Create the slice file at the model's full size with only the header in it.
3. Run the planner on that file with split points that make one stage exactly
   the donor's range. That stage's `resident_tensor_names` is the list of
   tensors it needs.
4. Read each tensor's byte range from the header and select every tile that
   overlaps one.

The planner decides what a stage needs. The daemon holds no per-architecture
rules about which tensors belong to the first or last stage.

### Fetch and verify

The selected tiles are fetched as HTTPS ranges from the manifest's sources,
mirror first. Each tile is checked against its BLAKE3 ID before it is written
into place. There is no whole-file SHA-256 check, because the file is partial
by design. A record beside the file lists the verified tile IDs.

A download slower than 4 MiB/s in all for 20 seconds measures its other sources
and moves to one that is clearly faster. The user's own speed limit switches
this off.

Before the donor announces the slice, the selected tiles are hashed again from
the file: on the first join in a daemon process, after any fetch, and whenever
the slice file's identity (inode), size or modification time has changed.
Otherwise a later join does not hash them again, so idle sessions that rotate
cost no work outside the donor's share. A change that keeps all three, such as
damage on the disk itself, is not noticed until the daemon restarts. A missing
or mismatched tile is fetched again, and the slice is not served until all
pass.

### Storage

Slices live in their own directory in the daemon's state, apart from the model
library. A user who already holds the full model for Local use serves their
range from that file and downloads nothing; a slice left from before is
deleted. If that model is later deleted, the donor goes back to a slice before
its next session. When a chain donor is set up, slices of any other manifest are deleted
too.

A slice counts against the donor's disk limit at its real size on disk. A
download that would exceed the limit, or would leave less of the disk free than
the donor's free-space floor (the one the donor cache holds to), does not start,
and the donor is told why. Turning Shared mode off stops serving and keeps the files; the user can
delete them.

### Donor daemon

- The donor configuration gains the layer range it holds. An offer for layers
  outside that range is refused.
- The planner and worker take the slice file as their model.
- The layer count is the one Skippy splits: the header's `block_count` without
  its `nextn_predict_layers` blocks.
- Admission estimates weights from the sizes of the tensors in the range, in
  place of an equal share per layer, which undercounts the first and last
  stages.

### Errors

| Case | Result |
|---|---|
| Tile fails verification | Discard it, try the next source |
| Disk limit too small for the range, or too little free disk | No download; the donor is told in plain words |
| Range changes | Fetch the missing tiles; drop tiles no longer needed |
| Filesystem without sparse files | Refuse the slice instead of writing the full size |
| Download or verification fails | Retry, waiting longer each time, up to ten minutes |
| Shared mode off, or a guard such as a metered connection | Stop the download or check; resume when allowed |
| Configured layer count differs from the model's, or the header names none | Refuse the slice |

## Tests

The daemon tests use a small generated model, a test server as the mirror and a
stand-in for the planner.

- Tile selection from a header: only the tiles the named tensors overlap,
  including the embedding, the output head and next-token blocks.
- A slice download requests only its tiles, resumes, and tries the next source
  when one returns wrong bytes.
- A damaged tile is fetched again, and a donor with a slice that fails
  verification does not join the relay.
- A slice gets no download job and no local-model record.
- A prepared slice is not seeded even with seeding and storage cache enabled:
  it has no local-model record and the transfer service hosts nothing.
- An offer outside the held range is refused.
- The disk limit and the free-space floor, the guards, a change of range, and
  switching between the slice and a downloaded full model.

Not covered by unit tests:

- The P6 lab covers the end-to-end three-donor sliced chain and greedy match
  with the full model; unit tests still use a small generated model and a
  stand-in for the planner.

## Still open

- Other architectures and multi-file models.
- Retry and re-verification timing on large slices after live cross-host
  downloads (the live development rollout downloaded and verified slices on
  remote donors).
- macOS chain donors.
