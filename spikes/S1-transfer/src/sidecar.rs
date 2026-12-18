//! S3 spike: the transfer engine as a sidecar of the Go daemon.
//!
//! IPC = JSON lines over the sidecar's stdin (commands) and stdout
//! (events); logs go to stderr. Only the parent process holds these
//! pipes, so no other local program can talk to the sidecar, and when
//! the daemon dies (even `kill -9`) stdin hits EOF and the sidecar exits.
//! Bulk tile bytes never cross the pipe: the sidecar writes verified
//! pieces straight into the model file.
//!
//! Commands: {"cmd":"fetch","id":1,"manifest":..,"out":..,"peers":[<ticket JSON>],"per_peer":4}
//!           {"cmd":"seed","id":2,"file":..,"manifest":..,"bind":"0.0.0.0:0"}
//!           {"cmd":"set_rate","id":3,"up_mbit":10}     (all seeding, together; 0 = no cap)
//!           {"cmd":"stop_seed","id":4,"seed_id":2}
//!           {"cmd":"shutdown","id":5}
//! Events:   ready, ack, progress (every 500 ms), done, seeding, error.

use std::{
    collections::HashMap,
    net::SocketAddr,
    path::PathBuf,
    sync::{
        atomic::{AtomicU64, Ordering},
        Arc,
    },
    time::Duration,
};

use anyhow::Result;
use iroh::{protocol::Router, EndpointAddr};
use serde::Deserialize;
use serde_json::{json, Value};
use tokio::{
    io::{AsyncBufReadExt, AsyncWriteExt, BufReader},
    sync::mpsc,
};

use crate::{fetch_run, start_seed, Limiter};

#[derive(Deserialize)]
#[serde(tag = "cmd", rename_all = "snake_case", deny_unknown_fields)]
enum Req {
    Fetch {
        id: u64,
        manifest: PathBuf,
        out: PathBuf,
        peers: Vec<EndpointAddr>,
        #[serde(default = "four")]
        per_peer: usize,
    },
    Seed {
        id: u64,
        file: PathBuf,
        manifest: PathBuf,
        #[serde(default = "any_port")]
        bind: SocketAddr,
    },
    SetRate { id: u64, up_mbit: f64 },
    StopSeed { id: u64, seed_id: u64 },
    Shutdown { id: u64 },
}
fn four() -> usize {
    4
}
fn any_port() -> SocketAddr {
    "0.0.0.0:0".parse().unwrap()
}

pub async fn run() -> Result<()> {
    let (tx, mut rx) = mpsc::unbounded_channel::<Value>();
    // single writer: one JSON object per line, flushed
    let writer = tokio::spawn(async move {
        let mut out = tokio::io::stdout();
        while let Some(v) = rx.recv().await {
            let mut l = serde_json::to_vec(&v).unwrap();
            l.push(b'\n');
            if out.write_all(&l).await.is_err() || out.flush().await.is_err() {
                std::process::exit(0); // daemon gone
            }
        }
    });
    let limiter = Arc::new(Limiter::new(0.0));
    let mut seeds: HashMap<u64, Router> = HashMap::new();
    let _ = tx.send(json!({"ev": "ready", "version": env!("CARGO_PKG_VERSION"), "pid": std::process::id()}));

    let mut lines = BufReader::new(tokio::io::stdin()).lines();
    loop {
        let line = match lines.next_line().await {
            Ok(Some(l)) => l,
            _ => break, // EOF: the daemon is gone or closed us
        };
        if line.len() > 64 * 1024 {
            let _ = tx.send(json!({"ev": "error", "msg": "command too long"}));
            continue;
        }
        let req: Req = match serde_json::from_str(&line) {
            Ok(r) => r,
            Err(e) => {
                let _ = tx.send(json!({"ev": "error", "msg": format!("bad command: {e}")}));
                continue;
            }
        };
        match req {
            Req::Fetch { id, manifest, out, peers, per_peer } => {
                let tx = tx.clone();
                tokio::spawn(async move {
                    let total = crate::load_manifest(&manifest).map(|m| m.files[0].size).unwrap_or(0);
                    let prog = Arc::new(AtomicU64::new(0));
                    let p2 = prog.clone();
                    let t2 = tx.clone();
                    let ticker = tokio::spawn(async move {
                        loop {
                            tokio::time::sleep(Duration::from_millis(500)).await;
                            let _ = t2.send(json!({"ev": "progress", "id": id, "bytes": p2.load(Ordering::Relaxed), "total": total}));
                        }
                    });
                    let r = fetch_run(manifest, out, peers, per_peer, 0, 1024, prog).await;
                    ticker.abort();
                    let _ = match r {
                        Ok(st) => tx.send(json!({"ev": "done", "id": id, "ok": st.missing == 0 && st.sha256_ok, "stats": st})),
                        Err(e) => tx.send(json!({"ev": "error", "id": id, "msg": format!("{e:#}")})),
                    };
                });
            }
            Req::Seed { id, file, manifest, bind } => {
                match start_seed(file, manifest, bind, None, None, 0.0, Some(limiter.clone())).await {
                    Ok((router, _s, ticket)) => {
                        seeds.insert(id, router);
                        let t: Value = serde_json::from_str(&ticket)?;
                        let _ = tx.send(json!({"ev": "seeding", "id": id, "ticket": t}));
                    }
                    Err(e) => {
                        let _ = tx.send(json!({"ev": "error", "id": id, "msg": format!("{e:#}")}));
                    }
                }
            }
            Req::SetRate { id, up_mbit } => {
                limiter.set(up_mbit);
                let _ = tx.send(json!({"ev": "ack", "id": id}));
            }
            Req::StopSeed { id, seed_id } => {
                if let Some(r) = seeds.remove(&seed_id) {
                    let _ = r.shutdown().await;
                }
                let _ = tx.send(json!({"ev": "ack", "id": id}));
            }
            Req::Shutdown { id } => {
                let _ = tx.send(json!({"ev": "ack", "id": id}));
                break;
            }
        }
    }
    for (_, r) in seeds.drain() {
        let _ = tokio::time::timeout(Duration::from_secs(2), r.shutdown()).await;
    }
    drop(tx);
    let _ = tokio::time::timeout(Duration::from_secs(1), writer).await;
    std::process::exit(0);
}
