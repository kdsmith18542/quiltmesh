//! Fetcher protocol: pulls verified pieces from peer seeders into the
//! daemon-owned sparse output file. Emits a tile-complete callback when every
//! piece of a tile has been verified and written.
use std::{
    collections::{HashMap, VecDeque},
    fs::{File, OpenOptions},
    io::{self, Read},
    path::{Path, PathBuf},
    sync::{
        Arc, Mutex,
        atomic::{AtomicBool, AtomicU64, AtomicUsize, Ordering},
    },
    time::{Duration, Instant},
};

use anyhow::{Result, anyhow, bail};
use bao_tree::{BaoTree, BlockSize, ChunkNum, ChunkRanges, io::outboard::EmptyOutboard};
use iroh::{EndpointAddr, endpoint::Connection};
use positioned_io::{Slice, WriteAt};
use tokio_util::io::SyncIoBridge;

use crate::{
    ALPN, TileDef, check_direct_path, make_endpoint,
    peers::{self, PeerBook},
    schedule::{self, PriorityBook},
    seed::Limiter,
};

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
    retry: Mutex<VecDeque<usize>>,
    unfinished: AtomicUsize,
    remaining_per_tile: Vec<AtomicUsize>,
    peer_states: Vec<Arc<PeerState>>,
    alive_peers: AtomicUsize,
    notify: tokio::sync::Notify,
}

struct PeerSession {
    conn: Connection,
    have: Vec<bool>,
    priority: f64,
}

struct PeerState {
    have: Vec<bool>,
    active: AtomicBool,
}

struct TileWriter {
    file: Slice<File>,
    verified: Arc<AtomicU64>,
}

/// Download-side rate limiter wrapper: bytes read from peer streams are
/// accounted (and paced) before bao verification/writing, so the peer fetch
/// respects the envelope's separate downPct/downKbpsOverride setting.
struct LimitedReader<R> {
    inner: R,
    limiter: Arc<Limiter>,
}

impl<R: Read> Read for LimitedReader<R> {
    fn read(&mut self, buf: &mut [u8]) -> io::Result<usize> {
        let n = self.inner.read(buf)?;
        if n > 0 {
            self.limiter.take(n);
        }
        Ok(n)
    }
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

fn piece_selected(piece_index: u64, parity: Option<u8>) -> bool {
    parity.map_or(true, |p| (piece_index % 2) == u64::from(p % 2))
}

pub async fn fetch_tiles<F>(
    shared_ep: Option<iroh::Endpoint>,
    out: PathBuf,
    man: String,
    tiles: Vec<TileDef>,
    tile_priorities: Vec<u8>,
    tile_parity: HashMap<String, u8>,
    peers: Vec<EndpointAddr>,
    peer_book: Arc<PeerBook>,
    priorities: Arc<PriorityBook>,
    per_peer: usize,
    piece_kib: u64,
    down_limiter: Arc<Limiter>,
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
    if !man.is_empty() {
        for addr in &peers {
            peer_book.record(&man, addr.clone());
        }
    }
    let step: u64 = if piece_kib == 0 {
        u64::MAX
    } else {
        piece_kib.saturating_mul(1024).max(1024)
    };
    // With a shared endpoint the fetch uses the stable (firewall-opened,
    // router-mapped) port and an already-online relay connection, so
    // hole-punch packets from a seeder behind NAT can reach us. Without
    // one, a private endpoint on a random port (direct peers only).
    let own_ep = shared_ep.is_none();
    let ep = match shared_ep {
        Some(ep) => ep,
        None => make_endpoint("0.0.0.0:0".parse()?, vec![]).await?,
    };
    let mut pieces = Vec::new();
    let mut tile_piece_counts = vec![0usize; tiles.len()];
    for (ti, tile) in tiles.iter().enumerate() {
        let mut s = 0u64;
        let mut count = 0usize;
        let mut piece_index = 0u64;
        let parity = tile_parity.get(&tile.id).copied();
        while s < tile.length {
            let n = step.min(tile.length - s);
            let selected = piece_selected(piece_index, parity);
            if selected {
                pieces.push(Piece {
                    tile: ti,
                    start: s,
                    len: n,
                });
                count += 1;
            }
            s += n;
            piece_index += 1;
        }
        tile_piece_counts[ti] = count;
    }
    let remaining_per_tile: Vec<AtomicUsize> = tile_piece_counts
        .iter()
        .map(|&count| AtomicUsize::new(count))
        .collect();
    let roots: Arc<Vec<[u8; 32]>> = Arc::new(
        tiles
            .iter()
            .map(|t| t.hash().map(|h| *h.as_bytes()))
            .collect::<Result<Vec<_>>>()?,
    );

    // Connect and query each peer's tile availability and reciprocity score
    // before building the rarest-first schedule.
    let mut connect_handles = Vec::new();
    for addr in peers {
        let (ep, cancelled, man, peer_book, priorities, roots) = (
            ep.clone(),
            cancelled.clone(),
            man.clone(),
            peer_book.clone(),
            priorities.clone(),
            roots.clone(),
        );
        connect_handles.push(tokio::spawn(async move {
            if cancelled.load(Ordering::Relaxed) {
                return None;
            }
            let endpoint_key = addr.id.to_string();
            let conn =
                match tokio::time::timeout(Duration::from_secs(10), ep.connect(addr, ALPN)).await {
                    Ok(Ok(c)) => c,
                    Ok(Err(e)) => {
                        eprintln!("qm-transfer: peer connect failed: {e}");
                        return None;
                    }
                    Err(_) => {
                        eprintln!("qm-transfer: peer connect timed out");
                        return None;
                    }
                };
            if !man.is_empty() {
                if let Ok(Ok(found)) = tokio::time::timeout(
                    Duration::from_secs(2),
                    peers::request_peers(&conn, &man, None),
                )
                .await
                {
                    for peer in found {
                        peer_book.record(&man, peer);
                    }
                }
            }
            let wait_until = Instant::now() + Duration::from_secs(10);
            while Instant::now() < wait_until && !check_direct_path(&conn) {
                tokio::time::sleep(Duration::from_millis(50)).await;
            }
            if !check_direct_path(&conn) {
                eprintln!(
                    "qm-transfer: no direct path to peer within 10 s; bulk over relay refused"
                );
                conn.close(1u32.into(), b"relay refused");
                return None;
            }
            let have = if man.is_empty() {
                vec![true; roots.len()]
            } else {
                match tokio::time::timeout(
                    Duration::from_secs(2),
                    peers::request_have(&conn, &man, &roots),
                )
                .await
                {
                    Ok(Ok(have)) if have.len() == roots.len() => have,
                    _ => vec![true; roots.len()],
                }
            };
            let priority = priorities.score(&endpoint_key);
            Some(PeerSession {
                conn,
                have,
                priority,
            })
        }));
    }
    let mut sessions = Vec::new();
    for h in connect_handles {
        if let Ok(Some(session)) = h.await {
            sessions.push(session);
        }
    }
    if sessions.is_empty() {
        if own_ep {
            ep.close().await;
        }
        return Ok(Outcome {
            bytes: 0,
            missing: tiles.iter().map(|t| t.id.clone()).collect(),
        });
    }

    let peer_haves: Vec<Vec<bool>> = sessions.iter().map(|s| s.have.clone()).collect();
    let peer_priorities: Vec<f64> = sessions.iter().map(|s| s.priority).collect();
    let effective_priorities: &[u8] = if tile_priorities.len() == tiles.len() {
        &tile_priorities
    } else {
        &[]
    };
    let queues = schedule::plan_peer_queues(
        &tiles,
        &peer_haves,
        &peer_priorities,
        effective_priorities,
        &tile_piece_counts,
    );
    let unfinished: usize = queues.iter().map(Vec::len).sum();
    let peer_states: Vec<Arc<PeerState>> = sessions
        .iter()
        .map(|s| {
            Arc::new(PeerState {
                have: s.have.clone(),
                active: AtomicBool::new(true),
            })
        })
        .collect();
    let pieces = Arc::new(pieces);
    let tiles = Arc::new(tiles);
    let sh = Arc::new(Shared {
        retry: Mutex::new(VecDeque::new()),
        unfinished: AtomicUsize::new(unfinished),
        remaining_per_tile,
        peer_states,
        alive_peers: AtomicUsize::new(sessions.len()),
        notify: tokio::sync::Notify::new(),
    });
    let on_tile = Arc::new(on_tile);
    let mut handles = Vec::new();
    for (si, session) in sessions.into_iter().enumerate() {
        let state = sh.peer_states[si].clone();
        let own_queue = Arc::new(Mutex::new(VecDeque::from(queues[si].clone())));
        let conn = session.conn;
        let dead = Arc::new(AtomicBool::new(false));
        let mut workers = Vec::new();
        for _ in 0..per_peer.max(1) {
            let (
                conn,
                sh,
                pieces,
                tiles,
                out,
                cancelled,
                verified,
                on_tile,
                dead,
                own_queue,
                peer_have,
                down_limiter,
            ) = (
                conn.clone(),
                sh.clone(),
                pieces.clone(),
                tiles.clone(),
                out.clone(),
                cancelled.clone(),
                verified.clone(),
                on_tile.clone(),
                dead.clone(),
                own_queue.clone(),
                session.have.clone(),
                down_limiter.clone(),
            );
            workers.push(tokio::spawn(async move {
                while !dead.load(Ordering::Relaxed) && !cancelled.load(Ordering::Relaxed) {
                    let next = {
                        let mut retry = sh.retry.lock().unwrap();
                        if let Some(pos) = retry.iter().position(|&idx| {
                            peer_have.get(pieces[idx].tile).copied().unwrap_or(false)
                        }) {
                            Some(retry.remove(pos).unwrap())
                        } else {
                            own_queue.lock().unwrap().pop_front()
                        }
                    };
                    let Some(idx) = next else {
                        if sh.unfinished.load(Ordering::Acquire) == 0
                            || sh.alive_peers.load(Ordering::Acquire) == 0
                        {
                            break;
                        }
                        let dropped = {
                            let mut retry = sh.retry.lock().unwrap();
                            let before = retry.len();
                            retry.retain(|&idx| {
                                let tile = pieces[idx].tile;
                                sh.peer_states.iter().any(|ps| {
                                    ps.active.load(Ordering::Acquire)
                                        && ps.have.get(tile).copied().unwrap_or(false)
                                })
                            });
                            before - retry.len()
                        };
                        if dropped > 0 {
                            sh.unfinished.fetch_sub(dropped, Ordering::AcqRel);
                            sh.notify.notify_waiters();
                            if sh.unfinished.load(Ordering::Acquire) == 0 {
                                break;
                            }
                        }
                        tokio::select! {
                            _ = tokio::time::sleep(Duration::from_millis(50)) => {}
                            _ = sh.notify.notified() => {}
                        }
                        continue;
                    };
                    let pc = pieces[idx];
                    let tile = &tiles[pc.tile];
                    match get_tile(
                        &conn,
                        tile,
                        pc,
                        &out,
                        &cancelled,
                        &verified,
                        down_limiter.clone(),
                    )
                    .await
                    {
                        Ok(()) => {
                            let prev =
                                sh.remaining_per_tile[pc.tile].fetch_sub(1, Ordering::AcqRel);
                            if prev == 1 {
                                on_tile(tile.id.clone());
                            }
                            if sh.unfinished.fetch_sub(1, Ordering::AcqRel) == 1 {
                                sh.notify.notify_waiters();
                            }
                        }
                        Err(e) => {
                            if !cancelled.load(Ordering::Relaxed) {
                                eprintln!("qm-transfer: piece rejected (tile {}): {e:#}", tile.id);
                            }
                            sh.retry.lock().unwrap().push_back(idx);
                            dead.store(true, Ordering::Relaxed);
                            sh.notify.notify_waiters();
                            break;
                        }
                    }
                }
            }));
        }
        let sh2 = sh.clone();
        let state2 = state.clone();
        let dead2 = dead.clone();
        let cancelled2 = cancelled.clone();
        let own_queue2 = own_queue.clone();
        handles.push(tokio::spawn(async move {
            for w in workers {
                let _ = w.await;
            }
            if dead2.load(Ordering::Relaxed) && !cancelled2.load(Ordering::Relaxed) {
                let mut own = own_queue2.lock().unwrap();
                if !own.is_empty() {
                    let mut retry = sh2.retry.lock().unwrap();
                    while let Some(idx) = own.pop_front() {
                        retry.push_back(idx);
                    }
                }
                conn.close(2u32.into(), b"peer dropped");
            }
            state2.active.store(false, Ordering::Release);
            sh2.alive_peers.fetch_sub(1, Ordering::AcqRel);
            sh2.notify.notify_waiters();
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
    down_limiter: Arc<Limiter>,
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
    let mut req = [0u8; 49];
    req[0] = peers::TAG_TILE;
    req[1..33].copy_from_slice(root.as_bytes());
    req[33..41].copy_from_slice(&c0.to_le_bytes());
    req[41..49].copy_from_slice(&c1.to_le_bytes());
    send.write_all(&req).await?;
    send.finish()?;
    let mut st = [0u8; 1];
    recv.read_exact(&mut st).await?;
    if st[0] != 0 {
        bail!("peer refused tile");
    }
    let reader = LimitedReader {
        inner: SyncIoBridge::new(recv),
        limiter: down_limiter,
    };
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

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn piece_parity_selects_complementary_halves() {
        for i in 0..8 {
            assert!(piece_selected(i, None));
            assert_eq!(piece_selected(i, Some(0)), i % 2 == 0);
            assert_eq!(piece_selected(i, Some(1)), i % 2 == 1);
        }
    }

    #[test]
    fn limited_reader_passes_bytes_and_accounts_them() {
        let limiter = Arc::new(Limiter::new(0.0));
        let mut reader = LimitedReader {
            inner: std::io::Cursor::new(vec![1u8, 2, 3, 4]),
            limiter: limiter.clone(),
        };
        let mut buf = [0u8; 4];
        reader.read_exact(&mut buf).unwrap();
        assert_eq!(buf, [1, 2, 3, 4]);
        assert_eq!(limiter.total(), 4);
    }

    #[test]
    fn limited_reader_throttles_download_to_rate() {
        // 0.016 Mbit/s = 2000 bytes/s; 400 bytes should take ~200 ms.
        let limiter = Arc::new(Limiter::new(0.016));
        let mut reader = LimitedReader {
            inner: std::io::Cursor::new(vec![7u8; 400]),
            limiter: limiter.clone(),
        };
        let start = Instant::now();
        let mut out = Vec::new();
        reader.read_to_end(&mut out).unwrap();
        assert_eq!(out.len(), 400);
        assert!(start.elapsed() >= Duration::from_millis(100));
        assert_eq!(limiter.total(), 400);
    }
}
