# Security and Resource Governor

Requirement (17 Dec 2026): hackers must not hijack the network
or clients as an AI/crypto farm. Donation is opt-in, per resource type,
with a hard cap users can lower; when enabled, even a hijacked client
loses at most the capped slice (~10% of each enabled resource), never
the whole machine. The caps are ceilings, not usage targets: a user can
set them lower or disable a resource type at any time.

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
- **Own inference is only unrestricted while the user is there.**
  Uncapped local inference runs only for a request the user started in
  the GUI with recent user input; anything else falls under the cap.
  Otherwise a compromised daemon could run "local inference" 24/7 as
  a free AI farm.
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
  protection via TUF metadata (go-tuf); SBOM published.
- **Clients can't be turned into a flood.** HTTPS download sources are
  limited to an allowlist (Hugging Face and its CDN hosts, project
  mirrors, mirror hosts signed by followed indexes); redirects only to
  allowlisted hosts; per-host rate limits. A manifest naming another
  host is rejected (SPEC §5 step 6).

### 2. Hijacking the network
- No central control plane, no admin keys, no global kill switch.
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

### 3. Farming the network
- Credits non-transferable, decaying, priority-only; cannot be sold
  or cashed out. Per-identity/device caps, diminishing returns,
  slow reputation accrual, concurrency/rate limits, queue fairness.
- Priority from measured useful work (receipts + TOPLOC-style spot
  re-execution), not claimed work. Signed receipts prove signing,
  not correctness — spot checks carry correctness.
- Donor content-category opt-ins, abuse reporting, denylists.

### 4. Donors reading other users' chats
Rule (06 #32): by default a network user's chat is readable only by
that user; community mode is an explicit per-conversation opt-in where
the donor can read what it computes. Ordinary donor hardware can't hide
data from its owner, so:
- **Private mode (default for network chat)** runs only on attested
  confidential hardware (confidential VMs + confidential-computing
  GPUs) with a published image whose measurement is in the
  transparency log; the session key is bound to the attestation
  (SPEC §10.1). Boost nodes and premium servers run this way; donors
  with such hardware may join under the same rules.
- **Community mode** (opt-in per conversation, labelled) runs on
  ordinary donors with the SPEC §10.2 measures: unlinkability (fresh
  key per conversation, relay hides the IP), blind-token credits,
  placeholder swap of names/numbers, a sensitive-content warning,
  random donors and split exposure, local first/last layers where
  possible, content-free donor defaults, canary audits, size/timing
  padding. These limit what a donor learns and stop it learning who
  wrote a chat; they do not stop a donor who modifies its client from
  reading the text it computes, and the label says so.
- No silent downgrade from private to community mode.
- Rejected: banning local use (local is the only fully private
  option, and open weights are public anyway); role-based donor
  vetting as protection (roles are enforced by software the donor
  controls — only hardware attestation enforces the rule);
  homomorphic encryption / multi-party computation (seconds to minutes
  per token today; revisit as it improves).

## Governor design

- **Separate watchdog process** above daemon/executors; owns the
  envelope, measures actual usage, throttles/kills executor at cap.
  Governor death ⇒ donation fails closed. Mechanism: donor executors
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
  hard VRAM allocation limit + duty-cycle token bucket on measured
  GPU-busy time + max kernel/batch size + thermal/power ceilings.
- **Every resource capped:** CPU time, GPU duty, VRAM, RAM, disk,
  up/down bandwidth, data/month, hours/day. No routing around.
  Default caps (06 #4; user can only lower): CPU ≤10% of total CPU
  time over 10 s; GPU ≤10% busy duty over 10 s and only when the GPU
  is otherwise idle; VRAM ≤10% (max 1 GiB); RAM ≤10% (max 2 GiB);
  tile cache for others ≤10% of free disk (max 50 GiB, only when
  storage/cache donation is opted in); bandwidth
  ≤10% of measured up/down; upload 50 GiB/month, 0 on connections
  the OS marks metered; nothing on battery; idle-only by default.
- **Storage consent:** a model or tile is stored locally only when the
  user chooses to download/run it, or explicitly opts in to cache or
  seed it. The user can see and delete local models at any time.
  Seeding, a bounded cache for other users, CPU donation and GPU
  donation are separate opt-ins; no background download or retention of
  models for others happens without opt-in. Stopping sharing stops
  seeding and removes the router mapping; it does not silently delete
  the user's chosen local files.
- **What donated capacity serves:** v1 donation is seeding tiles the
  user already has, plus spot-check CPU later; donated CPU/GPU is not
  used to serve other users' inference in v1. In Phase 3, opted-in
  CPU/GPU runs public-swarm inference — whole-model requests or
  pipeline stages (06 #30) — within the caps, for
  eligible models requested by the network (general content label by
  default, subject to content-category opt-ins), not arbitrary
  workloads. It is not necessarily limited to the donor's own selected
  model; whether donors get per-model allowlists is an open policy
  question (06 #29). Donated capacity is never used for premium
  servers: premium is maintainer-hosted and funded from
  premium/sponsor revenue. Donation remains opt-in for the public swarm
  even if that revenue later covers hosting; surplus expands free
  capacity rather than removing donation (revenue-funded boost nodes,
  04 / 06 #31, join the free queue as ordinary peers).
- **Nobody remote can raise the cap:** no peer/index/update path
  raises it; updates preserve or lower. The GUI web view can only
  *lower* caps; raising one goes through a native OS dialog shown by
  the governor process, which the web view can't trigger or fake. So
  a script-injection bug in the GUI (e.g. via text from an index)
  can't raise the cap. The GUI renders index text as plain text /
  sanitised markdown under a strict Content Security Policy, with no
  remote scripts. Consumer-app ceiling ~10% background donation; user's own
  local inference unrestricted. Dedicated-node mode, if ever, is a
  separate explicit choice.
- **Plain language:** meters, the donation opt-in, trust labels and
  the community-mode warning are written for
  non-technical people and usability-tested (see 05).
- **Visibility:** live meters, local activity log (what ran for whom),
  alert on sustained pinned-at-cap usage.
- **Work ranked by intrusiveness** (cheapest first): seeding tiles,
  then CPU draft/embeddings/spot-checks, then bursty GPU stages. Donation
  is opt-in per resource type (separate storage/cache, seeding, CPU and
  GPU toggles); all are off until the user enables them.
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
