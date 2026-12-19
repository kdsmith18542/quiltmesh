//! qm-transfer: the productized iroh transfer sidecar (Phase 0 MVP).
//!
//! IPC is JSON lines over stdin/stdout; logs go to stderr. Commands:
//!   seed     {id, file, tiles, man, bind?}  -> seeding {id, ticket}
//!   stop_seed{id, seed_id}                  -> ack {id}
//!   set_rate {id, up_mbit}                  -> ack {id}
//!   fetch    {id, out, tiles, peers, per_peer?, piece_kib?, bind?}
//!                                           -> progress/tile/done events
//!   cancel   {id, fetch_id}                 -> ack {id}
//!   discover {id, man, timeout_ms?}         -> peers {id, peers}
//!   shutdown {id}                           -> ack {id}
//!
//! Bulk bytes never cross IPC: the sidecar writes verified pieces straight
//! into the sparse model file. Bulk bytes never go through relays: only
//! direct IP paths are accepted.

mod fetch;
mod seed;

use std::{
    collections::HashMap,
    net::SocketAddr,
    path::PathBuf,
    sync::{
        atomic::{AtomicBool, AtomicU64, Ordering},
        Arc,
    },
    time::{Duration, Instant},
};

use anyhow::{anyhow, bail, Result};
use iroh::{
    endpoint::{presets, Connection},
    EndpointAddr, RelayMode, RelayUrl,
};
use serde::Deserialize;
use serde_json::{json, Value};
use tokio::{
    io::{AsyncBufReadExt, AsyncWriteExt, BufReader},
    sync::mpsc,
};

pub const ALPN: &[u8] = b"quiltmesh/0";
const MDNS_TYPE: &str = "_quiltmesh._tcp.local.";
const TICKET_CHUNK: usize = 180;
const RELAYS_ENV: &str = "QUILTMESH_RELAYS";

#[derive(Deserialize, Clone, Debug)]
pub struct TileDef {
    pub id: String,
    pub offset: u64,
    pub length: u64,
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
    },
    Fetch {
        id: u64,
        out: PathBuf,
        tiles: Vec<TileDef>,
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
    800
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
        .map(|s| s.parse::<RelayUrl>().map_err(|e| anyhow!("bad relay URL {s:?}: {e}")))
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
    tc = tc.congestion_controller_factory(Arc::new(
        noq_proto::congestion::Bbr3Config::default(),
    ));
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
    {
        let upload_tx = tx.clone();
        let upload_limiter = limiter.clone();
        tokio::spawn(async move {
            let mut last = 0u64;
            let mut tick = tokio::time::interval(Duration::from_millis(500));
            tick.set_missed_tick_behavior(tokio::time::MissedTickBehavior::Skip);
            loop {
                tick.tick().await;
                let now = upload_limiter.total();
                if now > last {
                    let delta = now - last;
                    last = now;
                    let _ = upload_tx.send(json!({"ev": "upload", "bytes": delta}));
                }
            }
        });
    }
    let seed_service = Arc::new(seed::SeedService::new(limiter.clone()));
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
        if line.len() > 64 * 1024 {
            let _ = tx.send(json!({"ev": "error", "id": 0, "msg": "command too long"}));
            continue;
        }
        let req: Req = match serde_json::from_str(&line) {
            Ok(r) => r,
            Err(_) => {
                // Never echo parser errors: serde may include offending input
                // values, and P3 requires logs/IPC to stay content-free.
                let id = serde_json::from_str::<Value>(&line)
                    .ok()
                    .and_then(|v| v.get("id").and_then(|x| x.as_u64()))
                    .unwrap_or(0);
                eprintln!("qm-transfer: bad command");
                let _ = tx.send(json!({"ev": "error", "id": id, "msg": "bad command"}));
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
                            let _ = tx2.send(json!({"ev": "seeding", "id": id, "seed_id": id, "ticket": ticket}));
                        }
                        Err(e) => {
                            let _ = tx2.send(json!({"ev": "error", "id": id, "msg": format!("{e:#}")}));
                        }
                    }
                });
            }
            Req::StopSeed { id, seed_id } => {
                let handle = seeds.lock().await.remove(&seed_id);
                if let Some(h) = handle {
                    if let Err(e) = h.stop().await {
                        let _ = tx.send(json!({"ev": "error", "id": id, "msg": format!("{e:#}")}));
                        continue;
                    }
                }
                let _ = tx.send(json!({"ev": "ack", "id": id}));
            }
            Req::SetRate { id, up_mbit } => {
                limiter.set(up_mbit);
                let _ = tx.send(json!({"ev": "ack", "id": id}));
            }
            Req::Fetch {
                id,
                out,
                tiles,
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
                            eprintln!("qm-transfer: shared endpoint unavailable ({e:#}); fetching on a random port");
                            None
                        }
                    },
                    Some(Err(e)) => {
                        let _ = tx.send(json!({"ev": "error", "id": id, "msg": format!("bad bind: {e}")}));
                        continue;
                    }
                };
                let cancelled = Arc::new(AtomicBool::new(false));
                cancels.lock().unwrap().insert(id, cancelled.clone());
                let tx2 = tx.clone();
                let cancels2 = cancels.clone();
                tokio::spawn(async move {
                    let verified = Arc::new(AtomicU64::new(0));
                    let progress = {
                        let (verified, tx, cancelled) = (verified.clone(), tx2.clone(), cancelled.clone());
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
                                    let _ = tx.send(json!({"ev": "progress", "id": id, "bytes": now}));
                                }
                            }
                        })
                    };
                    let tile_tx = tx2.clone();
                    let result = fetch::fetch_tiles(
                        shared_ep,
                        out,
                        tiles,
                        peers,
                        per_peer,
                        piece_kib,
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
                            let _ = tx2.send(json!({"ev": "error", "id": id, "msg": format!("{e:#}")}));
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
    fn chunk_ticket_roundtrip() {
        let ticket = "x".repeat(400);
        let chunks = chunk_ticket(&ticket);
        assert!(chunks.len() >= 3);
        assert!(chunks.iter().all(|(_, v)| v.len() <= TICKET_CHUNK));
        let joined: String = chunks.into_iter().map(|(_, v)| v).collect();
        assert_eq!(joined, ticket);
    }

    #[test]
    fn tile_hash_validation() {
        let good = TileDef {
            id: format!("tile:{}", "ab".repeat(32)),
            offset: 0,
            length: 1,
        };
        assert!(good.hash().is_ok());
        let bad = TileDef {
            id: "tile:short".into(),
            offset: 0,
            length: 1,
        };
        assert!(bad.hash().is_err());
        let noprefix = TileDef {
            id: "00".repeat(32),
            offset: 0,
            length: 1,
        };
        assert!(noprefix.hash().is_err());
    }
}
