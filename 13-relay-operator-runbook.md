# Relay and Operator Runbook

Status: operational design/runbook, 18 Dec 2026. Companion to
[03-security-and-governor.md](03-security-and-governor.md),
[06-decisions.md](06-decisions.md) #6, #12, #26, #31, #42,
[08-privacy-and-data-protection.md](08-privacy-and-data-protection.md) §5,
[09-shared-inference-routing.md](09-shared-inference-routing.md) and
[SPEC.md](SPEC.md) §6–8.

Key words MUST, SHOULD, MAY are used as in RFC 2119. This runbook applies to
the project's iroh relay servers and to third-party relay operators who want
to be usable by Quiltmesh clients. It intentionally contains no production
hostnames, IPs, credentials or private keys.

## 1. Role and boundaries

- Relays exist for **connection setup/hole-punch assistance and, in Phase 3,
  Shared mode inference/control traffic** (06 #6). **Bulk tile bytes MUST
  NOT traverse relays**; the sidecar enforces direct paths for tiles and
  refuses relayed bulk (SPEC §7, sidecar README). If a tile peer is only
  reachable via relay, tiles use HTTPS/direct peers instead.
- Relays are **not** trackers/indexes, mirrors, inference donors, billing
  services or a control plane. No relay has admin keys, model data,
  catalogue data, user accounts or prompt content.
- A relay can see connection/network metadata (client IP addresses, endpoint
  IDs/relay tickets, timing, traffic volume, requested relay services) and
  forwards end-to-end encrypted traffic. It MUST NOT receive plaintext
  prompts/answers/activations when clients correctly use end-to-end session
  encryption; relays MUST NOT terminate or inspect application payloads.
- For Shared mode unlinkability (08 §5), the relay and the computing donor
  are separate trust parties. An operator MUST NOT present itself as an
  anonymous Shared mode relay if it also operates or colludes with the donor
  receiving those requests; clients/labels must disclose collusion/joint
  operation. Relays serve Shared mode inference traffic only when selected by
  the client's configured relay list and the request uses relay-only E2E
  transport; no silent direct-path fallback.
- Maintainer relays are part of fixed public-good infrastructure funded under
  06 #12/#31; they do not serve premium exclusively, do not rank/prioritise
  paid users and do not hold user data.
- Each relay node has its own short-lived role certificate (`role: relay`,
  `privacy_class: relay-only`, coarse capabilities, expiry/revocation; 12
  §2.1) signed by a pinned project/operator root, distinct from compute
  boost/premium node keys, offline signing keys and admin keys. If one
  operator runs both relay and compute nodes, each node still uses separate
  keys and the client/runbook MUST disclose the joint-operation/collusion
  caveat; unlinkability claims require relay-only transport and fail closed
  without it. Unknown/expired/revoked relay role certificates are refused.

## 2. Topology and capacity planning

Recommended starting topology (06 #12: two relays, more regional later):

- **At least two relays** on independent hosts/providers/regions so one
  outage or operator failure does not break Shared mode unlinkability or
  connection setup. Prefer separate providers/networks/ASNs; at least one
  relay independent of the mirror/boost nodes where practical.
- Each relay runs as an **isolated unprivileged container/service** on a
  hardened host, with no model/tile storage and no shared filesystem with
  daemon/donor/premium services. Co-locating with the mirror is allowed only
  in separate containers with separate firewall/resource limits; the best
  privacy split puts relay and donor on different operators.
- **Ports/transports:** follow the pinned iroh-relay version's supported
  listeners (HTTPS/WSS over TCP 443 and UDP/QUIC as supported by that
  release; plus any auxiliary relay ports if used by the pinned client).
  Public ingress is limited to the relay's documented ports; SSH/admin access
  is via a private management path (VPN/bastion or provider console), never
  exposed publicly.
- **TLS/DNS:** valid public TLS certificate for each relay hostname
  (automated renewal/ACME), DNS with short TTL/failover, NTP/time sync,
  IPv4 and IPv6 where available. Never disable certificate validation or
  use self-signed certs in production; clients validate TLS/endpoint keys.
- **Capacity:** connection setup traffic is small; Shared mode relay-only
  inference is the larger cost (relayed token/activation frames). Start with
  published limits for max concurrent connections/endpoints, per-IP/endpoint
  connection rate, relayed bandwidth/throughput cap, idle timeout and max
  control message sizes as supported by the relay version. Reserve headroom
  for connection setup even when inference relay bandwidth is saturated.
  `qm-relay` lets one client address (an IPv6 /56) open at most
  `-max-sessions-per-address` sessions (default 64) holding 32 MiB. At a limit
  it drops sessions left unused for 30 seconds first. A relay full of sessions
  in use (`-max-sessions`, default 4096, or 1 GiB of waiting frames) drops one
  of the address that holds the most when an address that holds less needs
  room. When every address holds one, an address with none replaces one of
  them, so many addresses together cannot keep others out. Behind a proxy, run it
  with `-trust-proxy` and have the proxy set `X-Forwarded-For`, or every client
  counts as local and is not limited. It keeps addresses in memory only, as
  digests under a random key, for as long as their sessions last.
- **HTTP/2:** a proxy in front of the relay must offer HTTP/2 (`http2 on` in
  nginx, which leaves it off). Over HTTP/1.1 each frame uses a connection that has
  been idle, and a three-donor chain took about twice as long per token.
- **Cost:** track egress/ingress bytes and peak concurrency separately for
  connection setup vs Shared mode inference. Budget against fixed costs
  and boost/reserve rules; publish aggregate capacity/usage reports without
  per-user tracking. Scale horizontally (more relays) before raising
  per-connection quotas; a single overloaded relay must not silently degrade
  into direct-path fallback for Shared mode.

## 3. Build, deploy and configure

1. **Host hardening:** patched OS, minimal packages, automatic security
   updates, host firewall default-deny except relay ports + management path,
   no prompt/model/tile directories, no core dumps for the relay process
   (`RLIMIT_CORE=0`/OS equivalent), memory/CPU limits, read-only root
   filesystem where possible, dedicated unprivileged user.
2. **Pinned software:** deploy the iroh-relay version compatible with the
   pinned `iroh` sidecar version in `sidecar/Cargo.lock`/CI (do not track
   main/latest). Verify release checksums/signatures; rebuild/reproduce where
   practical. Record the version and deployment config in the private ops
   repo (not this public repo if it contains internal host details).
3. **Config checklist:**
   - public relay URL(s) and TLS certificate paths (from secret/ACME store,
     not committed);
   - listen addresses/ports per supported transports; disable unused
     listeners/admin endpoints;
   - request/connection rate limits, max connections/streams, idle timeouts,
     bandwidth quotas if supported; no authenticated user/account feature
     required;
   - logging: metadata-only operational logs (startup/config errors,
     connection counters, error classes, rate-limit drops). **No payload
     logging, no packet capture, no request-body/banner logging, no
     third-party analytics/tracing exporters carrying IP/endpoint IDs.**
     Disable debug/trace levels in production;
   - metrics endpoint bound to localhost/management network only; aggregate
     counters (connections, errors, bytes categories, cert expiry, CPU/mem);
     no per-user/per-prompt labels;
   - service restarts cleanly on config/cert reload; no persistent payload
     storage/temp spool beyond minimal forwarding buffers.
4. **Smoke tests before registration:**
   - TLS certificate chain/expiry and hostname match on all advertised
     transports;
   - reachability from external IPv4/IPv6 networks (TCP/UDP as supported);
   - client sidecar configured with only this relay establishes a Shared
     mode relay-only test session; packet capture on donor sees relay
     address, not requester IP; relay logs contain no canary prompt/answer;
   - forcing direct path disabled/blocked queues/fails closed rather than
     leaking requester IP;
   - oversized/abusive connection rate is rate-limited; admin/metrics ports
     are not public; bulk tile transfer attempts do not use relay.
5. **Registration/rollout:** add the relay URL(s) to the client/index relay
   configuration or operator-distributed config/env (`-relay-url` /
   `QUILTMESH_RELAYS` for client, relay list published with the index/README
   as appropriate). Publish the relay node's role certificate (12 §2.1) and
   revocation reference alongside the URL; keep the node key 0600 on the relay
   host, rotate before expiry, and never reuse a compute or admin key as the
   relay role key. `internal/relayconfig` validates strict relay config JSON,
   pinned-root relay-only role certificates/revocations, retention 1–7 days,
   HTTPS privacy-note/contact metadata, distinct per-node keys and
   relay-vs-compute split-trust/at-least-two-independent-relays for
   unlinkability labels; operators can run preflight validation with
   `qm-sign verify-relay-config -config relay-config.json -roots
   operator-roots.json [-compute-operator ID]`. Clients/daemons can pin the
   same config with `qm-daemon -relay-config relay-config.json -operator-roots
   operator-roots.json`; the daemon revalidates each configured relay's role
   certificate, revocations and expiry per Shared request and excludes route
   hints whose relay URL is unlisted/expired/revoked (fail-closed no-route).
   Roll out one relay, verify, add second independent relay. Never put relay
   credentials/private keys in this repo; publish only public relay URLs and
   operator/retention metadata.

## 4. Privacy, logging and legal operations

MUST:

- Forward end-to-end encrypted traffic as opaque bytes; never decrypt,
  inspect, cache, persist or log prompt/answer/activation content. Relays
  MUST NOT act as TLS termination for application sessions; only transport
  TLS for the relay connection itself is terminated.
- Minimize metadata logs: no raw IP/endpoint access logs by default beyond
  short-lived operational/rate-limit needs; if logs must exist, cap retention
  (starting target: ≤7 days) and publish the retention policy, rotate/delete
  automatically, restrict access to a small operator group with MFA/least
  privilege. No third-party log/analytics SaaS that receives user IPs.
- Publish an operator runbook/privacy note: who operates the relay, contact,
  jurisdiction, retention window, legal-request policy, transparency report
  cadence, incident contact, whether it is project-operated or third-party.
- No stable user identity/account storage; relay endpoint IDs/tickets are
  routing identifiers, not accounts. Shared mode clients rotate temporary
  conversation/endpoint keys and never send stable device keys in inference
  requests.
- Admin access: SSH keys/hardware-backed MFA, no shared accounts, audit
  admin actions, secrets in a secret manager/private ops repo. Rotate TLS/
  relay identity keys on compromise or operator change; remove old values.
- Legal requests: process only when legally required; minimize/aggregate
  metadata, do not create new content retention, publish aggregate
  transparency data where lawful. Relays cannot produce prompt content that
  clients encrypt end-to-end; state this plainly and accurately.
- No tracking ads/analytics; relay monitoring is aggregate service health
  only.

## 5. Monitoring, SLOs and alerting

Starting targets (tune with measurements; document in ops notes):

- Relay reachability/setup service availability: ≥99.5% monthly per relay,
  with at least two relays so network setup survives one outage;
- TLS/DNS/port checks from ≥2 external regions every minute;
- connection setup/relay control latency p95 within the low-latency budget
  measured in S1/S3 (starting expectation: <1 s typical on nearby networks;
  track against baseline); Shared mode relay hop overhead measured
  separately per 09/11;
- relay link utilization, CPU/memory, connection/error rates, rate-limit
  drops, certificate days-to-expiry, disk/log retention alerts;
- client fail-closed events (no relay path) visible to operator as aggregate
  metric, not content.

Operational endpoints/checks:

- public HTTPS health probe for the relay as supported by the pinned build
  (no sensitive details);
- internal metrics (Prometheus/OpenTelemetry or textfile) aggregate-only;
- synthetic external client periodically verifies TLS/relay path; optional
  canary/test endpoint with no user data;
- log alerts for errors/rate-limit spikes without logging payloads/IPs
  beyond minimal temporary operational records.

Implemented for `relay1.quiltmesh.com` and `relay2.quiltmesh.com` (20 Dec
2026): `qm-relay-probe`
(`daemon/cmd/qm-relay-probe`) verifies the public TLS chain, fails below 14
days to certificate expiry, and relays one random 256-byte canary frame in
each direction between throwaway requester/donor mailboxes, reporting one
JSON line. The `Relay monitor` workflow
(`.github/workflows/relay-monitor.yml`) runs it for each relay every 10
minutes from GitHub-hosted runners, retries once after 30 s, and on failure
opens or updates one "Monitor: <relay> is failing" issue per relay and fails
the run (GitHub's failed-workflow notification is the alert); the next
passing run closes the issue. Still open against the targets above: probes
from a second region (scheduled runs come from one provider region and can be
delayed several minutes), internal aggregate metrics (sessions, rate-limit
drops, CPU/memory) and log-based alerts.

## 6. Update, rotation and incident runbook

### Routine update

1. Read release notes/security advisories for pinned iroh-relay and TLS/
   OS components; test in staging with current sidecar version.
2. Deploy canary relay/instance; verify synthetic relay-only test and metrics;
   then roll remaining instances one at a time behind load balancer/relay
   list; clients remain on at least one healthy relay.
3. Never introduce config that logs payloads, changes ALPN/E2E behavior,
   bypasses client relay-only policy or downgrades clients to direct paths.
4. Record version/config change in ops changelog (no secrets).

### Certificate/DNS/reload

- Automate ACME renewal with ≥14 days alert lead; test reload; monitor
  handshake errors. DNS failover keeps TTL low; never publish private/
  internal hostnames in client configs.

### Decommissioning/replacement

- Announce sunset/transition window; add replacement relay to client/index
  config first; monitor fallback; then remove DNS/certs/keys, destroy
  secrets, keep only aggregate transparency/retention records as required.

### Incident response

- **Relay down/DDoS:** confirm synthetic checks; rate-limit/scale/block
  abusive endpoints at edge without content inspection; clients fall back to
  other configured relays or queue/fail closed for Shared mode; tile
  downloads unaffected (direct/HTTPS). Post status note.
- **Suspected compromise:** isolate host, preserve minimal metadata logs per
  policy (no content exists), rotate all keys/certs, inspect config/admin
  access, redeploy clean image, publish incident notice/transparency report.
  Because E2E content encryption is client-to-donor, relay compromise must
  not expose prompts; verify no config/logging change broke E2E.
- **Cert/log/key leak:** revoke/rotate immediately, remove leaked material,
  check logs/config, notify maintainers so clients/issuers can update trust.
- **Legal/abuse report:** follow published legal policy; keep/minimize
  metadata only under advice; document outcome in transparency report.

## 7. Third-party relay onboarding

A third-party relay is usable if it meets:

- compatible pinned iroh-relay protocol/version/TLS posture;
- public URL/contact/operator identity (can be pseudonymous org), jurisdiction
  and published retention/legal policy;
- no payload logging/capture/MITM; metadata minimization and admin security
  checklist above;
- capacity/rate-limit disclosure and availability expectations;
- unlinkability independence from donors/inference operators relying on it.

Clients/configs list third-party relay URLs explicitly; the project does not
operate/control them and labels who operates each relay. Relays carry no admin
keys or protocol privileges beyond forwarding/rendezvous; adding/removing a
relay URL never changes catalogue signing trust or user donation/caps.

## 8. Acceptance checklist (before a relay is advertised)

- [ ] Public hostname + valid TLS chain on all advertised transports
  (IPv4/IPv6 where advertised), automated renewal and expiry alerts.
- [ ] Only documented relay ports public; admin/metrics private; host
  hardened; dedicated unprivileged service; no model/tile/user data.
- [ ] Pinned/checksummed relay version compatible with current sidecar;
  no debug/payload logging; retention policy published and enforced.
- [ ] Relay-only Shared mode test passes: donor sees relay address not
  requester IP; direct fallback refuses/queues; relay logs lack canary
  prompt/answer/tensor content (08 P4/P5). (relay1: cross-host P4 passed
  20 Dec 2026, `spikes/results/P4.md`; P5 passed the same day,
  `spikes/results/P5.md`.)
- [ ] Volume/connection rate limits active; bulk tiles never relayed; one
  relay outage leaves other configured relays working; fail-closed Shared
  path verified.
- [ ] Metrics/alerts/status and incident/legal/rotation runbooks in place
  (relay1/relay2: external probe + issue alert in place, §5);
  operator contact and privacy/retention note published.
