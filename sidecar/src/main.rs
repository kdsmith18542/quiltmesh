//! qm-transfer: the productized iroh transfer sidecar (Phase 0 MVP).
//!
//! IPC is JSON lines over stdin/stdout; logs go to stderr. Commands:
//!   seed     {id, file, tiles, man, bind?}  -> seeding {id, ticket}
//!   stop_seed{id, seed_id}                  -> ack {id}
//!   set_rate {id, up_mbit, down_mbit?}       -> ack {id}
//!   fetch    {id, man?, out, tiles, tile_priorities?, tile_parity?, peers, per_peer?, piece_kib?, bind?}
//!                                           -> progress/tile/done events
//!   cancel   {id, fetch_id}                 -> ack {id}
//!   discover {id, man, timeout_ms?}         -> peers {id, peers}
//!   peers    {id, man, peers?}              -> peers {id, peers} (capped 20)
//!   reciprocity {id, priorities}            -> ack {id} (peer scheduling scores)
//!   outboard {id, tile_id, peers}           -> outboard {id, outboard} (Bao proof)
//!   shutdown {id}                           -> ack {id}
//!
//! Sent unasked: upload/download {bytes}, and external_addr {addr} when the
//! router opens a port for seeding (empty when it closes), and
//! relay {connected} when the relay connection used for seeding changes.
//!
//! Bulk bytes never cross IPC: the sidecar writes verified pieces straight
//! into the sparse model file. Bulk bytes never go through relays: only
//! direct IP paths are accepted.

mod fetch;
mod peers;
mod schedule;
mod seed;

use std::{
    collections::HashMap,
    net::SocketAddr,
    path::PathBuf,
    sync::{
        Arc,
        atomic::{AtomicBool, AtomicU64, Ordering},
    },
    time::{Duration, Instant},
};

use anyhow::{Result, anyhow, bail};
use base64::Engine as _;
use iroh::{
    EndpointAddr, RelayMode, RelayUrl,
    endpoint::{Connection, presets},
};
use serde::Deserialize;
use serde_json::{Value, json};
use tokio::{
    io::{AsyncBufReadExt, AsyncWriteExt, BufReader},
    sync::mpsc,
};

pub const ALPN: &[u8] = b"quiltmesh/0";
const MDNS_TYPE: &str = "_quiltmesh._tcp.local.";
const TICKET_CHUNK: usize = 180;
const RELAYS_ENV: &str = "QUILTMESH_RELAYS";
// Seed/fetch commands carry one TileDef per manifest tile; large 100B+ models
// serialize to hundreds of KiB, so the 64 KiB control-frame intuition is too
// small for this trusted local IPC channel.
const MAX_COMMAND_LINE: usize = 8 * 1024 * 1024;

#[derive(Deserialize, Clone, Debug)]
pub struct TileDef {
    pub id: String,
    pub offset: u64,
    pub length: u64,
    #[serde(default)]
    pub role: String,
}

impl TileDef {
    pub fn hash(&self) -> Result<blake3::Hash> {
        let hex = self
            .id
            .strip_prefix("tile:")
            .ok_or_else(|| anyhow!("bad tile id prefix"))?;
        Ok(blake3::Hash::from_hex(hex)?)
    }
}

#[derive(Deserialize)]
#[serde(tag = "cmd", rename_all = "snake_case", deny_unknown_fields)]
enum Req {
    Seed {
        id: u64,
        file: PathBuf,
        tiles: Vec<TileDef>,
        man: String,
        #[serde(default)]
        bind: Option<String>,
    },
    StopSeed {
        id: u64,
        seed_id: u64,
    },
    SetRate {
        id: u64,
        up_mbit: f64,
        #[serde(default)]
        down_mbit: Option<f64>,
    },
    Fetch {
        id: u64,
        #[serde(default)]
        man: String,
        out: PathBuf,
        tiles: Vec<TileDef>,
        #[serde(default)]
        tile_priorities: Vec<u8>,
        #[serde(default)]
        tile_parity: HashMap<String, u8>,
        peers: Vec<EndpointAddr>,
        #[serde(default = "default_per_peer")]
        per_peer: usize,
        #[serde(default = "default_piece_kib")]
        piece_kib: u64,
        /// Stable P2P bind address; when set, fetch shares the seeding
        /// endpoint so NAT'd seeders can hole-punch to us.
        #[serde(default)]
        bind: Option<String>,
    },
    Cancel {
        id: u64,
        fetch_id: u64,
    },
    Discover {
        id: u64,
        man: String,
        #[serde(default = "default_discover_ms")]
        timeout_ms: u64,
    },
    Peers {
        id: u64,
        man: String,
        #[serde(default)]
        peers: Vec<EndpointAddr>,
    },
    Reciprocity {
        id: u64,
        #[serde(default)]
        priorities: HashMap<String, f64>,
    },
    Outboard {
        id: u64,
        tile_id: String,
        #[serde(default)]
        peers: Vec<EndpointAddr>,
    },
    Shutdown {
        id: u64,
    },
}

fn default_per_peer() -> usize {
    4
}
fn default_piece_kib() -> u64 {
    256
}
fn default_discover_ms() -> u64 {
    1500
}

pub fn check_direct_path(conn: &Connection) -> bool {
    for p in conn.paths().iter() {
        if p.is_selected() {
            return p.is_ip();
        }
    }
    false
}

/// Parse the comma-separated relay list. Empty means direct IP paths only.
pub fn parse_relays(raw: &str) -> Result<Vec<RelayUrl>> {
    raw.split(',')
        .map(str::trim)
        .filter(|s| !s.is_empty())
        .map(|s| {
            s.parse::<RelayUrl>()
                .map_err(|e| anyhow!("bad relay URL {s:?}: {e}"))
        })
        .collect()
}

pub fn configured_relays() -> Result<Vec<RelayUrl>> {
    parse_relays(&std::env::var(RELAYS_ENV).unwrap_or_default())
}

pub fn parse_relay_mode(raw: &str) -> Result<RelayMode> {
    let urls = parse_relays(raw)?;
    if urls.is_empty() {
        Ok(RelayMode::Disabled)
    } else {
        Ok(RelayMode::custom(urls))
    }
}

/// Endpoint builder used by both seeding and fetching: no address-lookup
/// services (peers come from tickets/tracker/LAN discovery), BBRv3 per 06 #24.
/// Relays configured via `QUILTMESH_RELAYS` are used only for connection
/// setup and hole punching; fetch refuses a connection with no direct path.
pub async fn make_endpoint(bind: SocketAddr, alpns: Vec<Vec<u8>>) -> Result<iroh::Endpoint> {
    let mut tc = iroh::endpoint::QuicTransportConfig::builder();
    tc = tc.congestion_controller_factory(Arc::new(noq_proto::congestion::Bbr3Config::default()));
    let relay_mode = parse_relay_mode(&std::env::var(RELAYS_ENV).unwrap_or_default())?;
    let ep = iroh::Endpoint::builder(presets::Minimal)
        .transport_config(tc.build())
        .relay_mode(relay_mode)
        .clear_address_lookup()
        .bind_addr(bind)?
        .alpns(alpns)
        .bind()
        .await?;
    Ok(ep)
}

fn chunk_ticket(ticket: &str) -> Vec<(String, String)> {
    let mut out = Vec::new();
    let bytes = ticket.as_bytes();
    let mut i = 0;
    let mut n = 0;
    while i < bytes.len() {
        let end = (i + TICKET_CHUNK).min(bytes.len());
        out.push((format!("t{n}"), ticket[i..end].to_string()));
        i = end;
        n += 1;
    }
    out
}

async fn fetch_outboard(tile_id: String, peers: Vec<EndpointAddr>) -> Result<Vec<u8>> {
    let root = peers::parse_tile_root(&tile_id)?;
    if peers.is_empty() {
        bail!("no peers");
    }
    let ep = make_endpoint("0.0.0.0:0".parse()?, vec![ALPN.to_vec()]).await?;
    let mut last_err = anyhow!("no peer returned outboard");
    for addr in peers.into_iter().take(6) {
        let conn = match tokio::time::timeout(Duration::from_secs(2), ep.connect(addr, ALPN)).await
        {
            Ok(Ok(conn)) => conn,
            Ok(Err(e)) => {
                last_err = anyhow!("connect: {e}");
                continue;
            }
            Err(_) => {
                last_err = anyhow!("connect timed out");
                continue;
            }
        };
        match tokio::time::timeout(
            Duration::from_secs(3),
            peers::request_outboard(&conn, &root),
        )
        .await
        {
            Ok(Ok(ob)) => {
                ep.close().await;
                return Ok(ob);
            }
            Ok(Err(e)) => last_err = e,
            Err(_) => last_err = anyhow!("outboard request timed out"),
        }
        conn.close(1u32.into(), b"outboard retry");
    }
    ep.close().await;
    Err(last_err)
}

async fn discover_peers(man: String, timeout_ms: u64) -> Result<Vec<Value>> {
    let rx = tokio::task::spawn_blocking(move || -> Result<Vec<Value>> {
        let mdns = mdns_sd::ServiceDaemon::new()?;
        let receiver = mdns.browse(MDNS_TYPE)?;
        let deadline = Instant::now() + Duration::from_millis(timeout_ms.min(5000));
        let mut found: Vec<(String, Value)> = Vec::new();
        while Instant::now() < deadline {
            let left = deadline.saturating_duration_since(Instant::now());
            match receiver.recv_timeout(left) {
                Ok(mdns_sd::ServiceEvent::ServiceResolved(info)) => {
                    let Some(prop_man) = info.get_property_val_str("man") else {
                        continue;
                    };
                    if prop_man != man {
                        continue;
                    }
                    let mut ticket = String::new();
                    for i in 0..16 {
                        let key = format!("t{i}");
                        let Some(part) = info.get_property_val_str(&key) else {
                            break;
                        };
                        ticket.push_str(part);
                    }
                    if ticket.is_empty() {
                        continue;
                    }
                    if let Ok(addr) = serde_json::from_str::<EndpointAddr>(&ticket) {
                        if let Ok(v) = serde_json::to_value(addr) {
                            let key = v.to_string();
                            if !found.iter().any(|(k, _)| k == &key) {
                                found.push((key, v));
                            }
                        }
                    }
                }
                Ok(_) => {}
                Err(_) => break,
            }
        }
        let _ = mdns.shutdown();
        Ok(found.into_iter().map(|(_, v)| v).collect())
    })
    .await??;
    Ok(rx)
}

pub async fn run_sidecar() -> Result<()> {
    let (tx, mut rx) = mpsc::unbounded_channel::<Value>();
    let writer_tx = tx.clone();
    tokio::spawn(async move {
        let mut out = tokio::io::stdout();
        while let Some(v) = rx.recv().await {
            let mut line = serde_json::to_vec(&v).unwrap_or_default();
            line.push(b'\n');
            if out.write_all(&line).await.is_err() || out.flush().await.is_err() {
                std::process::exit(0);
            }
        }
    });
    let _ = writer_tx.send(json!({
        "ev": "ready",
        "version": env!("CARGO_PKG_VERSION"),
        "pid": std::process::id()
    }));

    let limiter = Arc::new(seed::Limiter::new(0.0));
    let down_limiter = Arc::new(seed::Limiter::new(0.0));
    {
        let meter_tx = tx.clone();
        let upload_limiter = limiter.clone();
        let download_limiter = down_limiter.clone();
        tokio::spawn(async move {
            let mut last_upload = 0u64;
            let mut last_download = 0u64;
            let mut tick = tokio::time::interval(Duration::from_millis(500));
            tick.set_missed_tick_behavior(tokio::time::MissedTickBehavior::Skip);
            loop {
                tick.tick().await;
                let now_upload = upload_limiter.total();
                if now_upload > last_upload {
                    let delta = now_upload - last_upload;
                    last_upload = now_upload;
                    let _ = meter_tx.send(json!({"ev": "upload", "bytes": delta}));
                }
                let now_download = download_limiter.total();
                if now_download > last_download {
                    let delta = now_download - last_download;
                    last_download = now_download;
                    let _ = meter_tx.send(json!({"ev": "download", "bytes": delta}));
                }
            }
        });
    }
    let peer_book = Arc::new(peers::PeerBook::new());
    let priority_book = Arc::new(schedule::PriorityBook::new());
    let uploads = Arc::new(schedule::UploadGate::new(8));
    let seed_service = Arc::new(seed::SeedService::new(
        limiter.clone(),
        peer_book.clone(),
        priority_book.clone(),
        uploads,
        tx.clone(),
    ));
    let seeds: Arc<tokio::sync::Mutex<HashMap<u64, seed::SeedHandle>>> =
        Arc::new(tokio::sync::Mutex::new(HashMap::new()));
    let cancels: Arc<std::sync::Mutex<HashMap<u64, Arc<AtomicBool>>>> =
        Arc::new(std::sync::Mutex::new(HashMap::new()));

    let mut lines = BufReader::new(tokio::io::stdin()).lines();
    loop {
        let line = match lines.next_line().await {
            Ok(Some(l)) => l,
            _ => break, // daemon died or closed stdin
        };
        let req: Req = match parse_command_line(&line) {
            Ok(r) => r,
            Err((msg, id)) => {
                if msg == "bad command" {
                    eprintln!("qm-transfer: bad command");
                }
                let _ = tx.send(json!({"ev": "error", "id": id, "msg": msg}));
                continue;
            }
        };
        match req {
            Req::Seed {
                id,
                file,
                tiles,
                man,
                bind,
            } => {
                let bind = bind
                    .unwrap_or_else(|| "0.0.0.0:0".into())
                    .parse::<SocketAddr>()?;
                let tx2 = tx.clone();
                let seeds2 = seeds.clone();
                let service2 = seed_service.clone();
                tokio::spawn(async move {
                    match service2.start_seed(file, tiles, bind, man).await {
                        Ok(handle) => {
                            let ticket = handle.ticket.clone();
                            seeds2.lock().await.insert(id, handle);
                            let _ = tx2.send(
                                json!({"ev": "seeding", "id": id, "seed_id": id, "ticket": ticket}),
                            );
                        }
                        Err(e) => {
                            let _ =
                                tx2.send(json!({"ev": "error", "id": id, "msg": format!("{e:#}")}));
                        }
                    }
                });
            }
            Req::StopSeed { id, seed_id } => {
                // Do not hold the command loop while mDNS/port-mapping teardown
                // runs: a slow shutdown must not block later seed/set_rate IPC
                // or leave the daemon blocked writing into a full stdin pipe.
                let tx2 = tx.clone();
                let seeds2 = seeds.clone();
                tokio::spawn(async move {
                    let handle = seeds2.lock().await.remove(&seed_id);
                    if let Some(h) = handle {
                        if let Err(e) = h.stop().await {
                            let _ =
                                tx2.send(json!({"ev": "error", "id": id, "msg": format!("{e:#}")}));
                            return;
                        }
                    }
                    let _ = tx2.send(json!({"ev": "ack", "id": id}));
                });
            }
            Req::SetRate {
                id,
                up_mbit,
                down_mbit,
            } => {
                limiter.set(up_mbit);
                if let Some(down_mbit) = down_mbit {
                    down_limiter.set(down_mbit);
                }
                let _ = tx.send(json!({"ev": "ack", "id": id}));
            }
            Req::Fetch {
                id,
                man,
                out,
                tiles,
                tile_priorities,
                tile_parity,
                peers,
                per_peer,
                piece_kib,
                bind,
            } => {
                let shared_ep = match bind.as_deref().map(str::parse::<SocketAddr>) {
                    None => None,
                    Some(Ok(b)) => match seed_service.endpoint(b).await {
                        Ok(ep) => Some(ep),
                        Err(e) => {
                            eprintln!(
                                "qm-transfer: shared endpoint unavailable ({e:#}); fetching on a random port"
                            );
                            None
                        }
                    },
                    Some(Err(e)) => {
                        let _ = tx.send(
                            json!({"ev": "error", "id": id, "msg": format!("bad bind: {e}")}),
                        );
                        continue;
                    }
                };
                let cancelled = Arc::new(AtomicBool::new(false));
                cancels.lock().unwrap().insert(id, cancelled.clone());
                let tx2 = tx.clone();
                let cancels2 = cancels.clone();
                let peer_book = peer_book.clone();
                let priorities = priority_book.clone();
                let down_limiter = down_limiter.clone();
                tokio::spawn(async move {
                    let verified = Arc::new(AtomicU64::new(0));
                    let progress = {
                        let (verified, tx, cancelled) =
                            (verified.clone(), tx2.clone(), cancelled.clone());
                        tokio::spawn(async move {
                            let mut last = 0u64;
                            loop {
                                tokio::time::sleep(Duration::from_millis(500)).await;
                                if cancelled.load(Ordering::Relaxed) {
                                    break;
                                }
                                let now = verified.load(Ordering::Relaxed);
                                if now != last {
                                    last = now;
                                    let _ =
                                        tx.send(json!({"ev": "progress", "id": id, "bytes": now}));
                                }
                            }
                        })
                    };
                    let tile_tx = tx2.clone();
                    let result = fetch::fetch_tiles(
                        shared_ep,
                        out,
                        man,
                        tiles,
                        tile_priorities,
                        tile_parity,
                        peers,
                        peer_book,
                        priorities,
                        per_peer,
                        piece_kib,
                        down_limiter,
                        cancelled.clone(),
                        verified,
                        move |tile_id| {
                            let _ = tile_tx.send(json!({"ev": "tile", "id": id, "tile": tile_id}));
                        },
                    )
                    .await;
                    progress.abort();
                    cancels2.lock().unwrap().remove(&id);
                    match result {
                        Ok(outcome) => {
                            let was_cancelled = cancelled.load(Ordering::Relaxed);
                            let _ = tx2.send(json!({
                                "ev": "done",
                                "id": id,
                                "ok": outcome.missing.is_empty() && !was_cancelled,
                                "cancelled": was_cancelled,
                                "missing": outcome.missing,
                                "bytes": verified_load(&outcome.bytes)
                            }));
                        }
                        Err(e) => {
                            let _ = tx2.send(json!({
                                "ev": "error",
                                "id": id,
                                "cancelled": cancelled.load(Ordering::Relaxed),
                                "msg": format!("{e:#}")
                            }));
                        }
                    }
                });
            }
            Req::Cancel { id, fetch_id } => {
                if let Some(flag) = cancels.lock().unwrap().get(&fetch_id) {
                    flag.store(true, Ordering::Relaxed);
                }
                let _ = tx.send(json!({"ev": "ack", "id": id}));
            }
            Req::Discover {
                id,
                man,
                timeout_ms,
            } => {
                let tx2 = tx.clone();
                tokio::spawn(async move {
                    match discover_peers(man, timeout_ms).await {
                        Ok(peers) => {
                            let _ = tx2.send(json!({"ev": "peers", "id": id, "peers": peers}));
                        }
                        Err(e) => {
                            let _ =
                                tx2.send(json!({"ev": "error", "id": id, "msg": format!("{e:#}")}));
                        }
                    }
                });
            }
            Req::Peers { id, man, peers } => {
                if man.is_empty() {
                    let _ =
                        tx.send(json!({"ev": "error", "id": id, "msg": "missing manifest digest"}));
                    continue;
                }
                for p in peers {
                    peer_book.record(&man, p);
                }
                let known = peer_book.list(&man, &[]);
                let _ = tx.send(json!({"ev": "peers", "id": id, "peers": known}));
            }
            Req::Reciprocity { id, priorities } => {
                priority_book.replace(priorities);
                let _ = tx.send(json!({"ev": "ack", "id": id}));
            }
            Req::Outboard { id, tile_id, peers } => {
                let tx2 = tx.clone();
                tokio::spawn(async move {
                    match fetch_outboard(tile_id, peers).await {
                        Ok(ob) => {
                            let enc = base64::engine::general_purpose::STANDARD.encode(ob);
                            let _ = tx2.send(json!({
                                "ev": "outboard",
                                "id": id,
                                "outboard": enc
                            }));
                        }
                        Err(e) => {
                            let _ =
                                tx2.send(json!({"ev": "error", "id": id, "msg": format!("{e:#}")}));
                        }
                    }
                });
            }
            Req::Shutdown { id } => {
                let _ = tx.send(json!({"ev": "ack", "id": id}));
                break;
            }
        }
    }
    let handles: Vec<seed::SeedHandle> = {
        let mut guard = seeds.lock().await;
        guard.drain().map(|(_, h)| h).collect()
    };
    for h in handles {
        let _ = h.stop().await;
    }
    Ok(())
}

fn verified_load(bytes: &u64) -> u64 {
    *bytes
}

fn command_id(line: &str) -> u64 {
    serde_json::from_str::<Value>(line)
        .ok()
        .and_then(|v| v.get("id").and_then(|x| x.as_u64()))
        .unwrap_or(0)
}

fn parse_command_line(line: &str) -> Result<Req, (&'static str, u64)> {
    if line.len() > MAX_COMMAND_LINE {
        return Err(("command too long", command_id(line)));
    }
    // Never echo parser errors: serde may include offending input values, and
    // P3 requires logs/IPC to stay content-free.
    serde_json::from_str::<Req>(line).map_err(|_| ("bad command", command_id(line)))
}

fn main() -> Result<()> {
    let rt = tokio::runtime::Builder::new_multi_thread()
        .enable_all()
        .build()?;
    let res = rt.block_on(run_sidecar());
    if let Err(e) = &res {
        eprintln!("qm-transfer: {e:#}");
    }
    std::process::exit(if res.is_ok() { 0 } else { 1 });
}

#[allow(dead_code)]
fn _unused() -> Result<()> {
    bail!("unused")
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn relay_config_parsing() {
        assert_eq!(parse_relay_mode("").unwrap(), RelayMode::Disabled);
        assert_eq!(parse_relay_mode("  ,  ").unwrap(), RelayMode::Disabled);
        let mode = parse_relay_mode("http://127.0.0.1:3340, https://relay.example").unwrap();
        assert!(matches!(mode, RelayMode::Custom(_)));
        assert!(parse_relays("not a url").is_err());
    }

    #[test]
    fn limiter_counts_uploaded_bytes() {
        let limiter = seed::Limiter::new(0.0);
        limiter.take(1234);
        limiter.take(66);
        assert_eq!(limiter.total(), 1300);
        limiter.set(2.0);
        assert_eq!(limiter.total(), 1300);
    }

    #[test]
    fn limiter_reserves_expected_wait_for_rate() {
        // 4 Mbit/s = 500_000 bytes/s; 1_000_000 bytes reserves ~2 s.
        let limiter = seed::Limiter::new(4.0);
        let wait = limiter.reserve(1_000_000).expect("wait");
        assert!(
            wait > Duration::from_millis(1900),
            "wait too short: {wait:?}"
        );
        assert!(
            wait <= Duration::from_millis(2000),
            "wait too long: {wait:?}"
        );
        // Long idle credit is bounded to a 250 ms burst, not the whole idle time.
        let idle = seed::Limiter::new(4.0);
        std::thread::sleep(Duration::from_millis(300));
        assert!(idle.reserve(100_000).is_none());
        assert!(idle.reserve(100_000).is_some());
        let unlimited = seed::Limiter::new(0.0);
        assert!(unlimited.reserve(1_000_000).is_none());
    }

    #[test]
    fn set_rate_parses_optional_download_limit() {
        let legacy: Req = serde_json::from_str(r#"{"cmd":"set_rate","id":1,"up_mbit":2}"#).unwrap();
        match legacy {
            Req::SetRate {
                up_mbit, down_mbit, ..
            } => {
                assert_eq!(up_mbit, 2.0);
                assert!(down_mbit.is_none());
            }
            _ => panic!("wrong command"),
        }
        let both: Req =
            serde_json::from_str(r#"{"cmd":"set_rate","id":2,"up_mbit":2,"down_mbit":1.5}"#)
                .unwrap();
        match both {
            Req::SetRate {
                up_mbit, down_mbit, ..
            } => {
                assert_eq!(up_mbit, 2.0);
                assert_eq!(down_mbit, Some(1.5));
            }
            _ => panic!("wrong command"),
        }
    }

    #[test]
    fn chunk_ticket_roundtrip() {
        let ticket = "x".repeat(400);
        let chunks = chunk_ticket(&ticket);
        assert!(chunks.len() >= 3);
        assert!(chunks.iter().all(|(_, v)| v.len() <= TICKET_CHUNK));
        let joined: String = chunks.into_iter().map(|(_, v)| v).collect();
        assert_eq!(joined, ticket);
    }

    #[test]
    fn large_tile_manifest_command_parses() {
        // A ~68 GB model yields 650+ 128 MiB tiles, pushing the seed JSON line
        // past the old 64 KiB cap.
        let tiles: Vec<String> = (0..700_u64)
            .map(|i| {
                format!(
                    r#"{{"id":"tile:{}","offset":{},"length":134217728,"role":"body"}}"#,
                    "ab".repeat(32),
                    i * 134217728
                )
            })
            .collect();
        let line = format!(
            r#"{{"cmd":"seed","id":11,"file":"/models/big.gguf","tiles":[{}],"man":"man:test"}}"#,
            tiles.join(",")
        );
        assert!(
            line.len() > 64 * 1024,
            "test line too small: {}",
            line.len()
        );
        match parse_command_line(&line) {
            Ok(Req::Seed { id, tiles, .. }) => {
                assert_eq!(id, 11);
                assert_eq!(tiles.len(), 700);
            }
            Ok(_) => panic!("wrong command variant"),
            Err((msg, _)) => panic!("large seed command rejected: {msg}"),
        }
    }

    #[test]
    fn bad_or_oversized_command_keeps_request_id() {
        assert!(matches!(
            parse_command_line(r#"{"cmd":"nope","id":7}"#),
            Err(("bad command", 7))
        ));
        let huge = format!(
            r#"{{"cmd":"seed","id":42,"pad":"{}"}}"#,
            "x".repeat(MAX_COMMAND_LINE)
        );
        assert!(matches!(
            parse_command_line(&huge),
            Err(("command too long", 42))
        ));
    }

    #[test]
    fn tile_hash_validation() {
        let good = TileDef {
            id: format!("tile:{}", "ab".repeat(32)),
            offset: 0,
            length: 1,
            role: String::new(),
        };
        assert!(good.hash().is_ok());
        let bad = TileDef {
            id: "tile:short".into(),
            offset: 0,
            length: 1,
            role: String::new(),
        };
        assert!(bad.hash().is_err());
        let noprefix = TileDef {
            id: "00".repeat(32),
            offset: 0,
            length: 1,
            role: String::new(),
        };
        assert!(noprefix.hash().is_err());
    }
}
