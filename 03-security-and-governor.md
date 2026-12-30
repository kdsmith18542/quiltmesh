# Security and Resource Governor

Requirement (17 Dec 2026): hackers must not hijack the network or
clients as an AI/crypto farm. Donation exists only in **Shared mode**
(06 #33). **Local inference** is the private default: no donation, no
swarm traffic, no tracker announce, no listener or port mapping. In
Shared mode donation is opt-in per resource type, with hard caps the
user can lower; when enabled, even a hijacked client loses at most the
capped slice (the shares the user chose of CPU, GPU and memory, 06 #60, and
of bandwidth, 06 #64) over the metering window,
never the whole machine. The caps are sliding-window duty/throughput
ceilings with bounded bursts and foreground eviction, not an
instantaneous per-moment claim (06 #34); they are ceilings, not usage
targets, and a user can lower or disable a resource type at any time.

## Three hijacks, three defenses

### 1. Hijacking users' machines
- **No arbitrary work is expressible.** Only signed, data-only model
  files (GGUF/safetensors; ONNX graphs op-allowlisted in Phase 3), no
  pickle/scripts/plugins/custom kernels from peers. A peer can request
  tile bytes or a named stage of a signed manifest — nothing else. No
  message type means "run code" or "hash this", so cryptomining has no
  foothold.
- **A valid signature is not trust.** Anyone can tile and sign a model,
  so the client only runs manifests whose signer it trusts (SPEC §4.3):
  by default, tilers approved by an index the user follows (the project
  index out of the box), and whose upstream file hash matches the file
  at the pinned upstream commit. Indexes SHOULD re-tile and co-sign
  before listing. Adding other indexes is possible, with a plain-words
  warning.
- **Malicious model files are expected anyway.** A signed GGUF can still
  be crafted to exploit a bug in llama.cpp's file parser. Defences, in
  order: a strict GGUF validator in the Go daemon (memory-safe) checks
  every header field, size and offset before llama.cpp sees the file
  (SPEC §5 step 10); indexes list only files from known quantizers;
  the executor sandbox below is the last line and is designed assuming
  the parser *will* be exploited one day.
- **Sandboxed executors:** separate least-privilege processes,
  filesystem jailed to tile store, no shell/user files, egress only
  through the daemon's peer connections.
- **The daemon is contained too** (a compromised daemon runs as the
  user, so governor caps alone cannot stop it): the governor starts the
  daemon inside OS limits and a sandbox — Windows Job Object
  (breakaway disallowed) + AppContainer; Linux cgroup + Landlock/
  seccomp; macOS Seatbelt profile (App Sandbox in signed builds). The daemon gets only network, the tile
  store and its IPC sockets — it cannot spawn processes outside its
  job/cgroup, schedule tasks, or reach user files. Escaping then needs
  a separate sandbox-escape exploit. Honest limit: on macOS there is
  no hard CPU cap for the daemon, only the sandbox and watchdog.
  Linux (S5): a systemd user service holds the cgroup caps and hides
  the user runtime directory and D-Bus; Landlock limits files and TCP
  ports; a seccomp filter refuses Multipath TCP sockets, which Landlock
  (ABI ≤ 8) does not check. Known gaps on ABI 8: UDP ports and listen
  addresses are not restricted (UDP from ABI 10).
  Windows (S5): Job Object + AppContainer blocks every escape tested;
  the Job Object alone blocks none. Seeding to and fetching from peers
  on other machines works from inside (hole-punched, same speed). Nothing
  on the same machine can connect into the AppContainer, so the daemon
  API moves to a named pipe in the container's namespace; the governor
  kills the job on the job's memory-limit notice (a process at the
  limit can hang, not exit).
  macOS (S5): a deny-by-default Seatbelt profile blocks every escape
  tested; the governor's watchdog holds the CPU share by pausing the
  tree, kills it at the memory limit (within 18 ms), and also tracks
  processes that leave the tree by their executable's location (the
  sandbox may only start binaries from the app's own directory). A
  crashed governor leaves the daemon running, so the lease below is
  required on macOS.
- **Local inference is never donation.** Local inference runs at
  whatever rate/settings the user chooses and is not governed by
  donation caps; nothing is shared or served to peers. To keep a
  compromised daemon from turning "local inference" into an uncapped
  24/7 free AI farm, uncapped local inference runs only for a request
  the user started in the GUI with recent user input; anything
  background or remote runs only in Shared mode under the caps and
  leases.
- **Local model server not reachable from websites** (S6). A plain
  `llama-server` on loopback answers every website (it echoes any
  Origin in its CORS header and ignores the Host header), so:
  - `llama-server` listens only on a Unix socket in a 0700 folder
    (no TCP port), **and** needs a per-session API key passed in its
    environment, never on the command line. Windows, if its socket
    mode fails: loopback on a random port with the key (only
    `/health` stays open). Never TCP without a key. On platforms where
    a same-user process can read the environment/token file, S5's
    sandbox is the boundary, not the key alone.
  - The daemon is its only client and passes on only the routes the
    app uses, never llama-server's whole API.
  - The daemon's own API: the GUI talks to it over a socket/named pipe
    from the Tauri shell. Any TCP listener also requires an exact
    `Host` (stops DNS rebinding), refuses foreign `Origin`s and CORS
    preflights, and needs a bearer token from a file only the app can
    read.
  - S6 result: every browser and local-process attack failed; the
    proxy adds <0.5 ms per token. The per-session key blocks processes
    that lack it, not same-user malware that can read the process
    environment or token file; S5's sandbox is that boundary.
  - Normative requirements are in SPEC §7.1.
- **Updates can't be shipped by one person** (06 #13): 2-of-3 threshold
  with no person holding two keys; every release logged publicly
  (transparency log) and built reproducibly, with an independent
  rebuilder co-signing; clients auto-install only after a release has
  been in the log 48 h, so a bad release can be spotted first.
  Emergency fixes skip the wait only with all 3 signatures. Rollback
  protection via TUF metadata (go-tuf); SBOM published. Verification
  primitives are in `internal/update` and `qm-sign release`/
  `verify-update` (hybrid threshold signatures, canonical payload, 48 h
  first-seen delay, per-channel sequence rollback protection, strict 0600
  local state); the installer/reproducible-build pipeline and production
  key custody remain operational work. `qm-sign update-roots` writes pinned
  roots, `update-observe`/`update-install`/`update-status` manage strict local
  state, and `qm-daemon -update-state -update-keys` exposes the same
  observe/install-state transitions at `GET /api/update`,
  `POST /api/update/observe` and `POST /api/update/install` (it never runs an
  installer or modifies governor caps).
- **Clients can't be turned into a flood.** HTTPS download sources are
  limited to an allowlist (Hugging Face and its CDN hosts, project
  mirrors, mirror hosts signed by followed indexes); redirects only to
  allowlisted hosts; per-host rate limits. A manifest naming another
  host is rejected (SPEC §5 step 6).

### 2. Hijacking the network
- No central control plane, no admin keys, no global kill switch. The
  tracker may plan routes (06 #52) but can only suggest signed,
  allowlisted slices; it cannot make a node run code or exceed its
  governor.
- Indexes are views; clients verify signed manifests themselves.
  Captured index can hide, not forge — but it can list a validly
  signed malicious model, which is why signer trust (above) and the
  executor sandbox exist.
- Captured trackers or hostile peers can lie about who has a model or
  send garbage, but every chunk is verified and HTTPS fallback runs in
  parallel, so the worst they can do is slow a download, not alter it.
- Competing indexes, multiple log witnesses, diverse peer selection
  (eclipse resistance). Signed tombstones/denylists for poisoned
  models; takedown = delisting, not erasure (honest tradeoff).
- **Curated catalogue, no arbitrary user uploads.** Shared mode serves
  only manifests tiled/signed by trusted maintainers/indexes (06 #35).
  Arbitrary user-uploaded weights are not accepted: P2P makes takedown
  delisting rather than deletion, and illegal/copyrighted/poisoned
  files would be hosted by unwitting donors. Users submit/vote on model
  requests (advisory, deduplicated/rate-limited with rotating anonymous
  tokens, no account/voter identity); maintainers review license, upstream
  and safety before tiling,
  signing and publishing. Optional third-party curated indexes require
  the user to add their trust root explicitly. Local-only import of a
  user's own file may come later behind validation/sandbox/warning and
  is never served in Shared mode. The full request/vote, review,
  moderation, third-party-index and acceptance workflow is specified in
  [10-model-catalogue-and-requests.md](10-model-catalogue-and-requests.md).

### 3. Farming the network
- Credits non-transferable, decaying, priority-only; cannot be sold
  or cashed out. Per-identity/device caps, diminishing returns,
  slow reputation accrual, concurrency/rate limits, queue fairness.
- Priority from measured useful work (receipts + TOPLOC-style spot
  re-execution), not claimed work. Signed receipts prove signing,
  not correctness — spot checks carry correctness.
- Donor content-category opt-ins, abuse reporting, denylists.
- Identity layers, pairwise reciprocity, receipts/work weighting,
  Privacy Pass-style blind priority tokens (RFC 9474 runtime in
  `internal/blindtoken` + daemon queue verification), issuer governance and
  anti-Sybil/acceptance rules are specified in
  [12-identity-reciprocity-credits.md](12-identity-reciprocity-credits.md)
  (06 #41); optional private 0600 state persistence across restarts is
  implemented; public issuer deployment/multi-instance state remain open.

### 4. Donors reading other users' chats (Shared mode)
Rule (06 #32/#33): Local inference is private; Shared mode is an
explicit opt-in where computation runs on ordinary donors that can read
what they compute. Encryption and relays protect the path and
unlinkability, not the donor's machine:
- **What tunnels and relays can do:** an encrypted tunnel hides content
  from the network and relay; a relay can hide the requester's IP from
  the donor, and end-to-end encryption hides content from the relay.
  The donor must decrypt the prompt/activations to compute. A host
  owner controls the OS/hardware and can patch the client, read
  process/GPU memory or log inputs; no client-side measure or relay
  prevents that.
- **Private network mode (attested hardware; later, paid/boost):** runs
  only on attested confidential hardware (confidential VM +
  confidential-computing GPU) with a published image whose measurement
  is in the transparency log and a session key bound to the attestation
  (SPEC §10.1). Boost nodes and premium servers run this way; donors
  with such hardware may join under the same rules. Hardware/vendor
  trust and side-channel/availability limits still apply. Client-side
  policy/image-record verification primitives (`internal/attest`,
  `qm-sign image-record`/`verify-image-policy`) enforce fresh nonce +
  session-key binding against threshold-signed, transparency-logged image
  records with expiry/revocation/rollback. `internal/attested` contains a
  tested runtime-handshake prototype that is not wired into a daemon or the
  app yet: an HTTPS nonce-bound attestation endpoint with a pluggable report
  issuer, client verification through the pluggable vendor
  `ReportVerifier`/image policy, pinned attested X25519 session key in the
  relay introduce handshake, and `gen_*`/`stage_*` messages only inside the
  verified session; failures return no peer and never fall back to Shared
  mode. Wiring it into the daemon/UI, vendor quote parsers (real
  SEV-SNP/TDX/CC-GPU issuers/verifiers), public private-network route
  discovery and attested image deployment remain pending.
- **Shared mode (explicit opt-in, labelled):** runs on ordinary donors
  with the SPEC §10.2 measures: unlinkability (fresh conversation key,
  relayed traffic hides IP linkage), blind-token credits, placeholder
  swap of names/numbers, a sensitive-content warning, random donors and
  split exposure, local first/last layers where possible, content-free
  donor defaults (no disk/logs/swap/UI content), canary audits and
  size/timing padding. These reduce casual exposure and linkage and can
  detect/deter some scripted leakers after the fact; they do not
  protect a chat from a malicious donor or modified client. The warning
  and trust label say so plainly.
- **No silent downgrade** from private network mode to Shared mode.
- **Operator node identity and labels:** maintainer/third-party boost,
  premium and relay nodes each use a unique per-node role certificate signed
  by a threshold project/operator root (identity layers and certificate fields
  in 12 §2.1), separate from offline signing keys, billing entitlements and
  catalogue/request admin keys. The daemon shows operator provenance, who can
  read content and verification as separate labels derived from the actual
  route/certificate/attestation; "maintainer-run" never implies private.
  Operator labels grant no ranking, moderation or control powers, and unknown/
  expired/revoked certificates fall back to unlabelled donor status or fail
  closed.
- Normative privacy, retention, relay-transport and mode-boundary
  requirements and acceptance tests are in
  [08-privacy-and-data-protection.md](08-privacy-and-data-protection.md)
  (06 #37); wire protocol, warm routes, duty scheduling and DeepSeek-class
  pipeline design are in
  [09-shared-inference-routing.md](09-shared-inference-routing.md)
  (06 #38); relay deployment/privacy/capacity/incident operations are in
  [13-relay-operator-runbook.md](13-relay-operator-runbook.md)
  (06 #42).
- Rejected: banning local use (Local inference is the only fully
  private option, and open weights are public anyway); role-based donor
  vetting as protection (roles are enforced by software the donor
  controls — only hardware attestation enforces isolation);
  homomorphic encryption / multi-party computation (far too slow for
  chat today; revisit as it improves).

## Governor design

Implementable envelope, scheduler, admission, per-OS enforcement and Phase 2
work packages are specified in
[11-resource-governor-design.md](11-resource-governor-design.md) (06 #40).

- **Separate watchdog process** above daemon/executors; owns the
  Shared mode envelope, measures actual usage, throttles/kills executor
  at cap. Local inference is not donation and runs at the user's chosen
  settings. Governor death ⇒ donation fails closed. Mechanism: donor executors
  run only while holding a short-lived lease (2 s) renewed by the
  governor; no renewal ⇒ executor stops itself and the daemon refuses
  new donor work. On Linux/Windows the kernel limits (cgroups / Job
  Objects) also outlive the governor; on macOS the lease is the only
  backstop, so the lease period bounds the overshoot.
- **OS enforcement:** Linux cgroups v2 (+landlock/seccomp for
  executor; cpu/io delegation not default in user sessions — probe
  and degrade), Windows Job Objects/AppContainer (hard CPU rate +
  memory). macOS has **no unprivileged hard CPU/memory cap** — App
  Sandbox + background QoS + watchdog kill; bound is watchdog
  reaction time. Cap honesty per OS is a product requirement:
  kernel-enforced where possible, watchdog-bounded where not,
  never claimed stronger than it is.
- **GPU by construction** (consumer GPUs lack true % caps):
  preemptible work chunks + duty-cycle token bucket on measured
  GPU-busy time + max batch/kernel size + VRAM allocation limit (kill
  on limit) + thermal/power ceilings.
- **Caps are duty windows, not instantaneous limits.** CPU is total CPU
  time per window; GPU is busy duty per window. A forward pass or
  kernel is a short burst: inference work is chunked, preempted,
  queued and evicted on foreground/battery/metered/lease loss, and the
  governor reports the window, burst bound and measured overshoot
  honestly (CPU quota via cgroup/Job Object or macOS watchdog; GPU duty
  bucket because consumer GPUs lack a hard % cap). Stage execution must
  fit the RAM/VRAM cap with KV/activation headroom, or it is not
  accepted. Volunteer donors run model slices only, never a whole model
  (06 #45). Maintainer nodes run on their own profile: CPU-only, at most
  25% CPU and 25% of RAM.
- **Every resource capped:** CPU time, GPU duty, VRAM, RAM, disk,
  up/down bandwidth, data/month, hours/day. No routing around.
  Shared mode caps (06 #4/#34/#60): the donor chooses a share from 0 to
  100% (default 0, nothing shared). Lowering it is immediate; raising it
  needs the native confirmation. The share caps CPU time over 10 s, GPU
  busy duty over 10 s (only when the GPU is otherwise idle), VRAM and
  RAM at that percentage of the machine's measured totals; the
  governor, the admission check, the advertised route memory and the OS
  sandbox all apply the lower of the byte limit and the share of the
  machine; tile cache for others ≤10% of free disk (max
  50 GiB, only when storage/cache donation is opted in); bandwidth
  at the chosen 0–100% of the measured upload and download speed (06 #64);
  upload 50 GiB/month unless the user picks another limit, 0 on
  connections the OS marks metered; nothing on battery; idle-only by
  default. Local inference is excluded and uses the user's own machine
  at whatever rate/settings they choose.
- **Storage consent:** a model or tile is stored locally only when the
  user chooses to download/run it, or explicitly opts in to cache or
  seed it. The user can see and delete local models at any time.
  Local inference stores/serves nothing for others. Shared mode adds
  separate opt-ins for seeding, a bounded cache for other users, CPU
  donation and GPU donation; no background download or retention of
  models for others happens without opt-in. Leaving Shared mode stops
  all seeding/cache/leases/listeners and removes the router mapping; it
  does not silently delete the user's chosen local files.
- **What donated capacity serves:** v1 donation is seeding tiles the
  user already has, plus spot-check CPU later; donated CPU/GPU is not
  used to serve other users' inference in v1. In Phase 3, opted-in
  CPU/GPU runs Shared mode inference as pipeline stage/expert slices
  (06 #33/#34/#45) — never a whole model — within the caps, for eligible curated models requested by the
  network (general content label by default, subject to content-category
  opt-ins), not arbitrary workloads. It is not necessarily limited to
  the donor's own selected model; whether donors get per-model allowlists
  is an open policy question (06 #29). Donated capacity is never used
  for premium servers: premium is maintainer-hosted and funded from
  premium/sponsor revenue. Donation remains opt-in for Shared mode even
  if that revenue later covers hosting; surplus expands free capacity
  rather than removing donation (revenue-funded boost nodes, 06
  #31, join the shared queue as ordinary peers).
- **Nobody remote can raise the cap:** no peer/index/update path
  raises it; updates preserve or lower. The GUI web view can only
  *lower* caps; raising one goes through a native OS dialog shown by
  the governor process, which the web view can't trigger or fake. So
  a script-injection bug in the GUI (e.g. via text from an index)
  can't raise the cap. The GUI renders index text as plain text /
  sanitised markdown under a strict Content Security Policy, with no
  remote scripts. Background donation is the share the user chose; user's own
  local inference unrestricted. Dedicated-node mode, if ever, is a
  separate explicit choice.
- **Plain language:** meters, the Local inference / Shared mode switch,
  the donation opt-in, trust labels and the Shared mode warning (donors
  can read what they compute) are written for non-technical people and
  usability-tested (see 05).
- **Visibility:** live meters, local activity log (what ran for whom),
  alert on sustained pinned-at-cap usage.
- **Work ranked by intrusiveness** (cheapest first): seeding tiles,
  then CPU draft/embeddings/spot-checks, then bursty GPU stages. Donation
  is opt-in per resource type inside Shared mode (separate storage/cache,
  seeding, CPU and GPU toggles); all are off until the user opts into
  Shared mode and enables them. Requesting Shared mode inference does not
  require contributing; contribution earns priority.
- **Foreground protection:** idle/battery/fullscreen/game detection,
  frame-time/input-latency/memory-pressure watchdog; donation drops
  to zero before the user notices.

## Kill gate

Foreground degradation <5% at default donation settings on a mid-range
Windows gaming PC, a budget Windows laptop and a MacBook; zero
VRAM-pressure events. Red-team spike, with pass criteria per layer and
OS:
- **Executor compromised:** Windows/Linux — kernel-enforced cap never
  exceeded; macOS — overshoot ≤2.5 s of extra usage per incident
  (250 ms watchdog sample + 2 s lease), stated honestly in the GUI.
- **Daemon compromised:** cannot raise the cap, express arbitrary work
  to peers, spawn processes outside its job/cgroup/sandbox, or run
  uncapped inference without user presence. On Windows/Linux its CPU
  and memory stay within its own OS limits; on macOS it is bounded by
  the sandbox and watchdog only, and the docs say so.
- **GUI compromised (injected script):** cannot raise a cap or start
  donation.
- **Web page attack:** cannot reach `llama-server` or the daemon API
  (DNS-rebinding test).
- **Malicious signed model:** fuzzed GGUF headers are rejected by the
  validator; a planted parser exploit stays inside the executor sandbox.
- **Mode boundary:** Local inference has no listener, tracker announce,
  port mapping, seed or shared job; switching from Shared mode to Local
  inference stops all leases, listeners and mappings before completing.
- **Shared mode caps:** bursts stay inside the declared window/burst
  bounds, work is preempted or queued when the budget is exhausted, and
  foreground eviction stops donor work within the watchdog bound.
