//! Fetcher protocol: pulls verified pieces from peer seeders into the
//! daemon-owned sparse output file. Emits a tile-complete callback when every
//! piece of a tile has been verified and written.
use std::{
    collections::VecDeque,
    fs::{File, OpenOptions},
    io,
    path::{Path, PathBuf},
    sync::{
        atomic::{AtomicBool, AtomicU64, AtomicUsize, Ordering},
        Arc, Mutex,
    },
    time::{Duration, Instant},
};

use anyhow::{anyhow, bail, Result};
use bao_tree::{
    io::outboard::EmptyOutboard, BaoTree, BlockSize, ChunkNum, ChunkRanges,
};
use iroh::{endpoint::Connection, EndpointAddr};
use positioned_io::{Slice, WriteAt};
use tokio_util::io::SyncIoBridge;

use crate::{check_direct_path, make_endpoint, TileDef, ALPN};

const BLOCK: BlockSize = BlockSize::from_chunk_log(4);
const STALL: Duration = Duration::from_secs(5);

pub struct Outcome {
    pub bytes: u64,
    pub missing: Vec<String>,
}

#[derive(Clone, Copy)]
struct Piece {
    tile: usize,
    start: u64,
    len: u64,
}

struct Shared {
    queue: Mutex<VecDeque<usize>>,
    left: AtomicUsize,
    remaining_per_tile: Vec<AtomicUsize>,
    notify: tokio::sync::Notify,
}

struct TileWriter {
    file: Slice<File>,
    verified: Arc<AtomicU64>,
}

impl WriteAt for TileWriter {
    fn write_at(&mut self, pos: u64, buf: &[u8]) -> io::Result<usize> {
        let n = self.file.write_at(pos, buf)?;
        self.verified.fetch_add(n as u64, Ordering::Relaxed);
        Ok(n)
    }
    fn flush(&mut self) -> io::Result<()> {
        self.file.flush()
    }
}

pub async fn fetch_tiles<F>(
    shared_ep: Option<iroh::Endpoint>,
    out: PathBuf,
    tiles: Vec<TileDef>,
    peers: Vec<EndpointAddr>,
    per_peer: usize,
    piece_kib: u64,
    cancelled: Arc<AtomicBool>,
    verified: Arc<AtomicU64>,
    on_tile: F,
) -> Result<Outcome>
where
    F: Fn(String) + Send + Sync + 'static,
{
    if tiles.is_empty() {
        bail!("no tiles requested");
    }
    let meta = std::fs::metadata(&out)
        .map_err(|e| anyhow!("output file unavailable ({}): {e}", out.display()))?;
    let file_len = meta.len();
    for (i, t) in tiles.iter().enumerate() {
        if t.length == 0
            || t.offset
                .checked_add(t.length)
                .map_or(true, |end| end > file_len)
        {
            bail!("tile {i} out of output file bounds");
        }
    }
    if peers.is_empty() {
        return Ok(Outcome {
            bytes: 0,
            missing: tiles.iter().map(|t| t.id.clone()).collect(),
        });
    }
    let step: u64 = if piece_kib == 0 {
        u64::MAX
    } else {
        piece_kib.saturating_mul(1024).max(1024)
    };
    let mut pieces = Vec::new();
    let counts: Vec<AtomicUsize> = (0..tiles.len()).map(|_| AtomicUsize::new(0)).collect();
    for (ti, tile) in tiles.iter().enumerate() {
        let mut s = 0u64;
        let mut count = 0usize;
        while s < tile.length {
            let n = step.min(tile.length - s);
            pieces.push(Piece {
                tile: ti,
                start: s,
                len: n,
            });
            s += n;
            count += 1;
        }
        counts[ti].store(count, Ordering::Relaxed);
    }
    let piece_count = pieces.len();
    let pieces = Arc::new(pieces);
    let tiles = Arc::new(tiles);
    let sh = Arc::new(Shared {
        queue: Mutex::new((0..piece_count).collect()),
        left: AtomicUsize::new(piece_count),
        remaining_per_tile: counts,
        notify: tokio::sync::Notify::new(),
    });
    let on_tile = Arc::new(on_tile);
    // With a shared endpoint the fetch uses the stable (firewall-opened,
    // router-mapped) port and an already-online relay connection, so
    // hole-punch packets from a seeder behind NAT can reach us. Without
    // one, a private endpoint on a random port (direct peers only).
    let own_ep = shared_ep.is_none();
    let ep = match shared_ep {
        Some(ep) => ep,
        None => make_endpoint("0.0.0.0:0".parse()?, vec![]).await?,
    };
    let mut handles = Vec::new();
    for addr in peers {
        let (ep, sh, pieces, tiles, out, cancelled, verified, on_tile) = (
            ep.clone(),
            sh.clone(),
            pieces.clone(),
            tiles.clone(),
            out.clone(),
            cancelled.clone(),
            verified.clone(),
            on_tile.clone(),
        );
        let per_peer = per_peer.max(1);
        handles.push(tokio::spawn(async move {
            if cancelled.load(Ordering::Relaxed) {
                return;
            }
            let conn = match tokio::time::timeout(Duration::from_secs(10), ep.connect(addr, ALPN)).await {
                Ok(Ok(c)) => c,
                Ok(Err(e)) => {
                    eprintln!("qm-transfer: peer connect failed: {e}");
                    return;
                }
                Err(_) => {
                    eprintln!("qm-transfer: peer connect timed out");
                    return;
                }
            };
            // The selected path is established asynchronously after connect;
            // relay-assisted connections get up to 10 s to hole-punch direct.
            // Bulk is never sent through a relay.
            let wait_until = Instant::now() + Duration::from_secs(10);
            while Instant::now() < wait_until && !check_direct_path(&conn) {
                tokio::time::sleep(Duration::from_millis(50)).await;
            }
            if !check_direct_path(&conn) {
                eprintln!("qm-transfer: no direct path to peer within 10 s; bulk over relay refused");
                conn.close(1u32.into(), b"relay refused");
                return;
            }
            let dead = Arc::new(AtomicBool::new(false));
            let mut workers = Vec::new();
            for _ in 0..per_peer {
                let (conn, sh, pieces, tiles, out, cancelled, verified, on_tile, dead) = (
                    conn.clone(),
                    sh.clone(),
                    pieces.clone(),
                    tiles.clone(),
                    out.clone(),
                    cancelled.clone(),
                    verified.clone(),
                    on_tile.clone(),
                    dead.clone(),
                );
                workers.push(tokio::spawn(async move {
                    while !dead.load(Ordering::Relaxed) && !cancelled.load(Ordering::Relaxed) {
                        let next = {
                            let mut q = sh.queue.lock().unwrap();
                            q.pop_front()
                        };
                        let Some(idx) = next else {
                            if sh.left.load(Ordering::Relaxed) == 0 {
                                break;
                            }
                            tokio::select! {
                                _ = tokio::time::sleep(Duration::from_millis(100)) => {}
                                _ = sh.notify.notified() => {}
                            }
                            continue;
                        };
                        let pc = pieces[idx];
                        let tile = &tiles[pc.tile];
                        match get_tile(&conn, tile, pc, &out, &cancelled, &verified).await {
                            Ok(()) => {
                                let prev = sh.remaining_per_tile[pc.tile].fetch_sub(1, Ordering::AcqRel);
                                if prev == 1 {
                                    on_tile(tile.id.clone());
                                }
                                if sh.left.fetch_sub(1, Ordering::AcqRel) == 1 {
                                    sh.notify.notify_waiters();
                                }
                            }
                            Err(e) => {
                                if !cancelled.load(Ordering::Relaxed) {
                                    eprintln!(
                                        "qm-transfer: piece rejected (tile {}): {e:#}",
                                        tile.id
                                    );
                                }
                                sh.queue.lock().unwrap().push_back(idx);
                                dead.store(true, Ordering::Relaxed);
                                sh.notify.notify_waiters();
                                break;
                            }
                        }
                    }
                }));
            }
            for w in workers {
                let _ = w.await;
            }
            if dead.load(Ordering::Relaxed) {
                conn.close(2u32.into(), b"peer dropped");
            }
        }));
    }
    for h in handles {
        let _ = h.await;
    }
    if own_ep {
        ep.close().await;
    }

    let missing = tiles
        .iter()
        .enumerate()
        .filter(|(i, _)| sh.remaining_per_tile[*i].load(Ordering::Acquire) > 0)
        .map(|(_, t)| t.id.clone())
        .collect();
    Ok(Outcome {
        bytes: verified.load(Ordering::Relaxed),
        missing,
    })
}

async fn get_tile(
    conn: &Connection,
    tile: &TileDef,
    pc: Piece,
    out: &Path,
    cancelled: &Arc<AtomicBool>,
    verified: &Arc<AtomicU64>,
) -> Result<()> {
    if cancelled.load(Ordering::Relaxed) {
        bail!("cancelled");
    }
    if !check_direct_path(conn) {
        bail!("selected path is no longer direct");
    }
    let root = tile.hash()?;
    let (mut send, mut recv) = conn.open_bi().await?;
    let (c0, c1) = (pc.start / 1024, (pc.start + pc.len).div_ceil(1024));
    let mut req = [0u8; 48];
    req[..32].copy_from_slice(root.as_bytes());
    req[32..40].copy_from_slice(&c0.to_le_bytes());
    req[40..48].copy_from_slice(&c1.to_le_bytes());
    send.write_all(&req).await?;
    send.finish()?;
    let mut st = [0u8; 1];
    recv.read_exact(&mut st).await?;
    if st[0] != 0 {
        bail!("peer refused tile");
    }
    let reader = SyncIoBridge::new(recv);
    let out = out.to_path_buf();
    let off = tile.offset;
    let len = tile.length;
    let verified_for_writer = verified.clone();
    let wd = {
        let (verified, conn, cancelled) = (verified.clone(), conn.clone(), cancelled.clone());
        tokio::spawn(async move {
			let (mut last, mut since) = (verified.load(Ordering::Relaxed), Instant::now());
            loop {
                tokio::time::sleep(Duration::from_millis(200)).await;
                if cancelled.load(Ordering::Relaxed) {
                    conn.close(3u32.into(), b"cancelled");
                    return;
                }
                if !check_direct_path(&conn) {
                    conn.close(4u32.into(), b"left direct path");
                    return;
                }
                let now = verified.load(Ordering::Relaxed);
                if now != last {
                    (last, since) = (now, Instant::now());
                } else if since.elapsed() >= STALL {
                    conn.close(5u32.into(), b"stalled");
                    return;
                }
            }
        })
    };
    let r = tokio::task::spawn_blocking(move || -> Result<()> {
        let f = OpenOptions::new().write(true).open(&out)?;
        let target = TileWriter {
            file: Slice::new(f, off, Some(len)),
            verified: verified_for_writer,
        };
        let ob = EmptyOutboard {
            tree: BaoTree::new(len, BLOCK),
            root,
        };
        let ranges = ChunkRanges::from(ChunkNum(c0)..ChunkNum(c1));
        bao_tree::io::sync::decode_ranges(reader, &ranges, target, ob)?;
        Ok(())
    })
    .await;
    wd.abort();
    r??;
    Ok(())
}
