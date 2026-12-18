//! S1 spike: tile transfer over iroh. Throwaway code (07-phase0-spikes.md).
//!
//! Variant (b): our own tiny protocol on raw iroh streams. One bi-stream
//! per tile: the fetcher sends the 32-byte tile id, the seeder answers one
//! status byte, then the tile as a BLAKE3 verified stream (bao, 16 KiB
//! chunk groups). The fetcher writes each chunk group only after it has
//! been verified against the tile id from the manifest.
//!
//!   qm-s1 seed  --file model.gguf --manifest m.json [--bind ip:port] [--ticket t.json]
//!               [--corrupt-p 0.2] [--up-mbit 10]
//!   qm-s1 fetch --manifest m.json --out model.gguf --peer t1.json [--peer t2.json ...]
//!               [--per-peer 4] [--stats out.json]

mod blobs;
mod sidecar;

use std::{
    collections::{HashMap, VecDeque},
    fs::{File, OpenOptions},
    io::{self, Read, Write},
    net::SocketAddr,
    path::{Path, PathBuf},
    sync::{
        atomic::{AtomicU64, AtomicUsize, Ordering},
        Arc, Mutex,
    },
    time::{Duration, Instant},
};

use anyhow::{anyhow, bail, Result};
use bao_tree::{
    io::outboard::{EmptyOutboard, PostOrderMemOutboard},
    BaoTree, BlockSize, ChunkNum, ChunkRanges,
};
use clap::{Parser, Subcommand};
use iroh::{
    endpoint::{presets, Connection},
    protocol::{AcceptError, ProtocolHandler, Router},
    Endpoint, EndpointAddr, RelayMode,
};
use positioned_io::{Slice, WriteAt};
use serde::{Deserialize, Serialize};
use sha2::Digest;
use tokio_util::io::SyncIoBridge;

pub const ALPN: &[u8] = b"quiltmesh/s1b/0";
/// A tile stream with no progress for this long drops the peer.
pub const STALL: Duration = Duration::from_secs(5);
/// 16 KiB chunk groups, same as iroh-blobs.
pub const BLOCK: BlockSize = BlockSize::from_chunk_log(4);

// ---------------------------------------------------------------- manifest

#[derive(Deserialize, Clone)]
pub struct Manifest {
    pub files: Vec<MFile>,
    pub tiles: Vec<MTile>,
}
#[derive(Deserialize, Clone)]
pub struct MFile {
    pub sha256: String,
    pub size: u64,
}
#[derive(Deserialize, Clone)]
pub struct MTile {
    pub id: String,
    pub offset: u64,
    pub length: u64,
    pub role: String,
}
impl MTile {
    pub fn hash(&self) -> Result<blake3::Hash> {
        let hex = self.id.strip_prefix("tile:").ok_or_else(|| anyhow!("bad tile id"))?;
        Ok(blake3::Hash::from_hex(hex)?)
    }
}
pub fn load_manifest(p: &Path) -> Result<Manifest> {
    let m: Manifest = serde_json::from_slice(&std::fs::read(p)?)?;
    if m.files.len() != 1 {
        bail!("spike handles single-file manifests only");
    }
    Ok(m)
}

fn test_data(out: &Path, mib: u64) -> Result<()> {
    let mut f = io::BufWriter::new(File::create(out)?);
    let mut sha = sha2::Sha256::new();
    let mut tiles = vec![];
    let mut x: u64 = 0x9E3779B97F4A7C15;
    let tile = 8u64 << 20;
    let total = mib << 20;
    let mut off = 0;
    while off < total {
        let len = tile.min(total - off);
        let mut buf = vec![0u8; len as usize];
        for c in buf.chunks_mut(8) {
            x ^= x << 13;
            x ^= x >> 7;
            x ^= x << 17;
            c.copy_from_slice(&x.to_le_bytes()[..c.len()]);
        }
        sha.update(&buf);
        f.write_all(&buf)?;
        tiles.push(serde_json::json!({"file": 0, "id": format!("tile:{}", blake3::hash(&buf).to_hex()),
            "offset": off, "length": len, "role": format!("t{}", tiles.len())}));
        off += len;
    }
    f.flush()?;
    let m = serde_json::json!({"schema": 0, "files": [{"path": "test.bin", "size": total,
        "sha256": hex::encode(sha.finalize())}], "tiles": tiles});
    std::fs::write(out.with_extension("json"), serde_json::to_vec_pretty(&m)?)?;
    Ok(())
}

// ---------------------------------------------------------------- cli

#[derive(Parser)]
struct Cli {
    #[command(subcommand)]
    cmd: Cmd,
}

#[derive(Subcommand)]
enum Cmd {
    /// Serve a file's tiles (variant b).
    Seed {
        #[arg(long)]
        file: PathBuf,
        #[arg(long)]
        manifest: PathBuf,
        #[arg(long, default_value = "0.0.0.0:0")]
        bind: SocketAddr,
        /// Write this seeder's address here (JSON EndpointAddr).
        #[arg(long)]
        ticket: Option<PathBuf>,
        /// Address to advertise instead of the bound one (for the lab).
        #[arg(long)]
        advertise: Option<SocketAddr>,
        /// Probability that a tile response gets one flipped byte.
        #[arg(long, default_value_t = 0.0)]
        corrupt_p: f64,
        /// Upload cap for this seeder, all peers together (Mbit/s, 0 = none).
        #[arg(long, default_value_t = 0.0)]
        up_mbit: f64,
    },
    /// Download a file's tiles from peers (variant b).
    Fetch {
        #[arg(long)]
        manifest: PathBuf,
        #[arg(long)]
        out: PathBuf,
        #[arg(long = "peer", required = true)]
        peers: Vec<PathBuf>,
        /// Tile requests in flight per peer.
        #[arg(long, default_value_t = 4)]
        per_peer: usize,
        #[arg(long)]
        stats: Option<PathBuf>,
        /// Lab runs on slow links: fetch only tiles up to this many bytes
        /// (tiles larger than half of it are skipped). 0 = whole file.
        #[arg(long, default_value_t = 0)]
        limit_bytes: u64,
        /// Work unit size: pieces of this many KiB within a tile, each
        /// fetched and verified on its own (0 = whole tiles). Multiple of 16.
        #[arg(long, default_value_t = 1024)]
        piece_kib: u64,
    },
    /// S3: run as the daemon's sidecar (JSON lines on stdin/stdout).
    Sidecar,
    /// S3 CI: write a pseudo-random test file plus a manifest (<out>.json)
    /// with 8 MiB tiles, so the smoke test needs no model download.
    TestData {
        #[arg(long)]
        out: PathBuf,
        #[arg(long, default_value_t = 256)]
        mib: u64,
    },
    /// Variant (a): serve the same file through iroh-blobs.
    BlobsSeed {
        #[arg(long)]
        file: PathBuf,
        #[arg(long)]
        manifest: PathBuf,
        #[arg(long, default_value = "0.0.0.0:0")]
        bind: SocketAddr,
        #[arg(long)]
        ticket: Option<PathBuf>,
        #[arg(long)]
        advertise: Option<SocketAddr>,
        #[arg(long)]
        store: PathBuf,
    },
    /// Variant (a): download through iroh-blobs.
    BlobsFetch {
        #[arg(long)]
        manifest: PathBuf,
        #[arg(long)]
        out: PathBuf,
        #[arg(long = "peer", required = true)]
        peers: Vec<PathBuf>,
        #[arg(long)]
        store: PathBuf,
        #[arg(long)]
        stats: Option<PathBuf>,
    },
}

#[tokio::main]
async fn main() -> Result<()> {
    match Cli::parse().cmd {
        Cmd::Seed { file, manifest, bind, ticket, advertise, corrupt_p, up_mbit } => {
            seed(file, manifest, bind, ticket, advertise, corrupt_p, up_mbit).await
        }
        Cmd::Fetch { manifest, out, peers, per_peer, stats, limit_bytes, piece_kib } => {
            fetch(manifest, out, peers, per_peer, stats, limit_bytes, piece_kib).await
        }
        Cmd::Sidecar => sidecar::run().await,
        Cmd::TestData { out, mib } => test_data(&out, mib),
        Cmd::BlobsSeed { file, manifest, bind, ticket, advertise, store } => {
            blobs::seed(file, manifest, bind, ticket, advertise, store).await
        }
        Cmd::BlobsFetch { manifest, out, peers, store, stats } => {
            blobs::fetch(manifest, out, peers, store, stats).await
        }
    }
}

// ---------------------------------------------------------------- endpoint

/// Lab endpoint: no relay, no DNS lookup; peers are dialled by address.
/// (Relay + hole punching is tested separately with a local iroh-relay.)
pub async fn lab_endpoint(bind: SocketAddr, alpns: Vec<Vec<u8>>) -> Result<Endpoint> {
    // QM_CC=bbr3 switches congestion control (default: the stack's CUBIC).
    let mut tc = iroh::endpoint::QuicTransportConfig::builder();
    match std::env::var("QM_CC").as_deref() {
        Ok("bbr3") => tc = tc.congestion_controller_factory(Arc::new(noq_proto::congestion::Bbr3Config::default())),
        Ok("newreno") => tc = tc.congestion_controller_factory(Arc::new(noq_proto::congestion::NewRenoConfig::default())),
        _ => {}
    }
    let ep = Endpoint::builder(presets::Minimal)
        .transport_config(tc.build())
        // QM_RELAY=<url>: use one relay (hole-punching test); otherwise none.
        .relay_mode(match std::env::var("QM_RELAY") {
            Ok(u) => RelayMode::Custom(iroh::RelayMap::from(u.parse::<iroh::RelayUrl>()?)),
            Err(_) => RelayMode::Disabled,
        })
        .clear_address_lookup()
        .bind_addr(bind)?
        .alpns(alpns)
        .bind()
        .await?;
    Ok(ep)
}

pub async fn write_ticket(ep: &Endpoint, advertise: Option<SocketAddr>, ticket: Option<&Path>) -> Result<String> {
    let relay = std::env::var("QM_RELAY").ok();
    let addr = match advertise {
        // relay test: the ticket carries only the id and the relay, so any
        // direct path must come from hole punching
        _ if relay.is_some() => {
            ep.online().await;
            EndpointAddr::new(ep.id()).with_relay_url(relay.unwrap().parse()?)
        }
        Some(a) => EndpointAddr::new(ep.id()).with_ip_addr(a),
        None => {
            let mut a = EndpointAddr::new(ep.id());
            for s in ep.bound_sockets() {
                let s = if s.ip().is_unspecified() {
                    SocketAddr::new([127, 0, 0, 1].into(), s.port())
                } else {
                    s
                };
                a = a.with_ip_addr(s);
            }
            a
        }
    };
    let j = serde_json::to_string(&addr)?;
    eprintln!("TICKET {j}");
    if let Some(p) = ticket {
        std::fs::write(p, &j)?;
    }
    Ok(j)
}

pub fn read_ticket(p: &Path) -> Result<EndpointAddr> {
    Ok(serde_json::from_slice(&std::fs::read(p)?)?)
}

/// "direct" if the selected path is a direct IP path, "relay" otherwise.
pub fn path_kind(conn: &Connection) -> &'static str {
    for p in conn.paths().iter() {
        if p.is_selected() {
            return if p.is_ip() { "direct" } else { "relay" };
        }
    }
    "none"
}

// ---------------------------------------------------------------- seeder

struct SeedTile {
    offset: u64,
    length: u64,
    outboard: PostOrderMemOutboard,
}

#[derive(Clone)]
pub struct Seeder {
    file: PathBuf,
    tiles: Arc<HashMap<[u8; 32], (usize, Arc<SeedTile>)>>,
    corrupt_p: f64,
    limiter: Option<Arc<Limiter>>,
    pub injected: Arc<AtomicU64>,
}

/// Global token bucket shared by every upload stream (governor cap
/// stand-in). Rate can change at run time; 0 = no cap.
pub struct Limiter {
    st: Mutex<(Instant, u64, f64)>, // start, bytes sent since start, bytes/s
}
impl Limiter {
    pub fn new(mbit: f64) -> Self {
        Limiter { st: Mutex::new((Instant::now(), 0, mbit * 1e6 / 8.0)) }
    }
    pub fn set(&self, mbit: f64) {
        *self.st.lock().unwrap() = (Instant::now(), 0, mbit * 1e6 / 8.0);
    }
    fn take(&self, n: usize) {
        let wait = {
            let mut g = self.st.lock().unwrap();
            if g.2 <= 0.0 {
                return;
            }
            g.1 += n as u64;
            Duration::from_secs_f64(g.1 as f64 / g.2).checked_sub(g.0.elapsed())
        };
        if let Some(w) = wait {
            std::thread::sleep(w);
        }
    }
}

/// Wraps the outgoing stream: optional cap, optional one-byte corruption.
struct UploadWriter<W> {
    inner: W,
    pos: u64,
    flip_at: Option<u64>,
    limiter: Option<Arc<Limiter>>,
}
impl<W: Write> Write for UploadWriter<W> {
    fn write(&mut self, buf: &[u8]) -> io::Result<usize> {
        if let Some(l) = &self.limiter {
            l.take(buf.len());
        }
        let end = self.pos + buf.len() as u64;
        let n = match self.flip_at {
            Some(f) if f >= self.pos && f < end => {
                let mut b = buf.to_vec();
                b[(f - self.pos) as usize] ^= 0x01;
                self.inner.write_all(&b)?;
                buf.len()
            }
            _ => self.inner.write(buf)?,
        };
        self.pos += n as u64;
        Ok(n)
    }
    fn flush(&mut self) -> io::Result<()> {
        self.inner.flush()
    }
}

async fn seed(
    file: PathBuf,
    manifest: PathBuf,
    bind: SocketAddr,
    ticket: Option<PathBuf>,
    advertise: Option<SocketAddr>,
    corrupt_p: f64,
    up_mbit: f64,
) -> Result<()> {
    let t0 = Instant::now();
    let limiter = (up_mbit > 0.0).then(|| Arc::new(Limiter::new(up_mbit)));
    let (router, seeder, _) = start_seed(file, manifest, bind, ticket, advertise, corrupt_p, limiter).await?;
    tokio::signal::ctrl_c().await?;
    let (cpu, rss) = proc_usage();
    eprintln!("seed: injected {} corruptions", seeder.injected.load(Ordering::Relaxed));
    eprintln!("USAGE cpu_s={cpu:.2} peak_rss_mib={rss:.1} uptime_s={:.1}", t0.elapsed().as_secs_f64());
    router.shutdown().await?;
    Ok(())
}

/// Verifies the file against the manifest, then serves its tiles.
/// Returns the running router, the seeder and the ticket JSON.
pub async fn start_seed(
    file: PathBuf,
    manifest: PathBuf,
    bind: SocketAddr,
    ticket: Option<PathBuf>,
    advertise: Option<SocketAddr>,
    corrupt_p: f64,
    limiter: Option<Arc<Limiter>>,
) -> Result<(Router, Seeder, String)> {
    let m = load_manifest(&manifest)?;
    let t0 = Instant::now();
    // Build bao outboards (the per-tile hash tree) once; check every tile.
    // Streamed: never holds a whole tile in memory.
    let mut f = File::open(&file)?;
    let mut tiles = HashMap::new();
    let mut ob_bytes = 0usize;
    for (i, t) in m.tiles.iter().enumerate() {
        use std::io::Seek;
        f.seek(io::SeekFrom::Start(t.offset))?;
        let tree = BaoTree::new(t.length, BLOCK);
        let mut data = Vec::with_capacity(tree.outboard_size() as usize);
        let root = bao_tree::io::sync::outboard_post_order(
            io::BufReader::with_capacity(1 << 20, (&mut f).take(t.length)),
            tree,
            &mut data,
        )?;
        let ob = PostOrderMemOutboard { root, tree, data };
        if ob.root != t.hash()? {
            bail!("tile {i} ({}) does not match the manifest", t.role);
        }
        ob_bytes += ob.data.len();
        tiles.insert(
            *ob.root.as_bytes(),
            (i, Arc::new(SeedTile { offset: t.offset, length: t.length, outboard: ob })),
        );
    }
    eprintln!(
        "seed: {} tiles verified, outboards {} KiB, {:.1}s",
        tiles.len(),
        ob_bytes / 1024,
        t0.elapsed().as_secs_f64()
    );
    let seeder = Seeder {
        file,
        tiles: Arc::new(tiles),
        corrupt_p,
        limiter,
        injected: Arc::new(AtomicU64::new(0)),
    };
    let ep = lab_endpoint(bind, vec![ALPN.to_vec()]).await?;
    let tk = write_ticket(&ep, advertise, ticket.as_deref()).await?;
    let router = Router::builder(ep).accept(ALPN, seeder.clone()).spawn();
    Ok((router, seeder, tk))
}

impl std::fmt::Debug for Seeder {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.write_str("Seeder")
    }
}

impl ProtocolHandler for Seeder {
    async fn accept(&self, conn: Connection) -> Result<(), AcceptError> {
        let peer = conn.remote_id();
        eprintln!("seed: peer {} connected via {}", peer.fmt_short(), path_kind(&conn));
        loop {
            let (mut send, mut recv) = match conn.accept_bi().await {
                Ok(s) => s,
                Err(_) => break,
            };
            let me = self.clone();
            tokio::spawn(async move {
                // request: tile id (32) + start chunk (u64 LE) + end chunk (u64 LE),
                // chunks = 1 KiB BLAKE3 chunks; [0, u64::MAX) = whole tile.
                let mut req = [0u8; 48];
                if recv.read_exact(&mut req).await.is_err() {
                    return;
                }
                let id: [u8; 32] = req[..32].try_into().unwrap();
                let c0 = u64::from_le_bytes(req[32..40].try_into().unwrap());
                let c1 = u64::from_le_bytes(req[40..48].try_into().unwrap());
                if c0 >= c1 {
                    return;
                }
                let Some((idx, tile)) = me.tiles.get(&id).cloned() else {
                    let _ = send.write_all(&[1]).await; // refuse: don't have it
                    let _ = send.finish();
                    return;
                };
                if send.write_all(&[0]).await.is_err() {
                    return;
                }
                let flip_at = if me.corrupt_p > 0.0 && rand::random::<f64>() < me.corrupt_p {
                    // anywhere in the piece's data bytes
                    let enc_len = (c1.saturating_mul(1024)).min(tile.length).saturating_sub(c0 * 1024).max(1);
                    let at = rand::random::<u64>() % enc_len;
                    me.injected.fetch_add(1, Ordering::Relaxed);
                    eprintln!("INJECT tile={idx} pos={at}");
                    Some(at)
                } else {
                    None
                };
                let bridge = SyncIoBridge::new(send);
                let res = tokio::task::spawn_blocking(move || -> Result<SyncIoBridge<_>> {
                    let f = File::open(&me.file)?;
                    let data = Slice::new(f, tile.offset, Some(tile.length));
                    let mut w = UploadWriter { inner: bridge, pos: 0, flip_at, limiter: me.limiter.clone() };
                    let ranges = ChunkRanges::from(ChunkNum(c0)..ChunkNum(c1));
                    bao_tree::io::sync::encode_ranges_validated(data, &tile.outboard, &ranges, &mut w)?;
                    w.flush()?;
                    Ok(w.inner)
                })
                .await;
                if let Ok(Ok(bridge)) = res {
                    let mut send = bridge.into_inner();
                    let _ = send.finish();
                }
            });
        }
        Ok(())
    }
}

// ---------------------------------------------------------------- fetcher

#[derive(Serialize, Default)]
pub struct PeerStats {
    pub peer: String,
    pub path: String,
    pub connect_ms: u128,
    /// work units (pieces) fetched from this peer
    pub tiles: usize,
    pub bytes: u64,
    pub dropped_for: Option<String>,
}

#[derive(Serialize, Default)]
pub struct FetchStats {
    pub variant: String,
    pub file_bytes: u64,
    pub fetched_bytes: u64,
    pub resumed_tiles: usize,
    pub seconds: f64,
    pub mbit_per_s: f64,
    pub first_verified_byte_ms: Option<u128>,
    pub corruptions_detected: u64,
    pub max_bytes_after_corruption: u64,
    pub retries: u64,
    pub sha256_ok: bool,
    pub cpu_seconds: f64,
    pub peak_rss_mib: f64,
    pub peers: Vec<PeerStats>,
    /// pieces still missing (no peers left)
    pub missing: usize,
}

/// Counts bytes handed to the decoder, so we can see how late a corruption
/// was caught.
struct CountingReader<R> {
    inner: R,
    n: Arc<AtomicU64>,
}
impl<R: Read> Read for CountingReader<R> {
    fn read(&mut self, buf: &mut [u8]) -> io::Result<usize> {
        let k = self.inner.read(buf)?;
        self.n.fetch_add(k as u64, Ordering::Relaxed);
        Ok(k)
    }
}

/// Writes verified data into the output file; records first-write time and
/// counts verified bytes written for the stall watchdog.
struct TileWriter {
    file: Slice<File>,
    first: Arc<Mutex<Option<Instant>>>,
    verified: Arc<AtomicU64>,
}
impl WriteAt for TileWriter {
    fn write_at(&mut self, pos: u64, buf: &[u8]) -> io::Result<usize> {
        let n = self.file.write_at(pos, buf)?;
        self.verified.fetch_add(n as u64, Ordering::Relaxed);
        let mut f = self.first.lock().unwrap();
        if f.is_none() {
            *f = Some(Instant::now());
        }
        Ok(n)
    }
    fn flush(&mut self) -> io::Result<()> {
        self.file.flush()
    }
}

pub struct Shared {
    pub queue: Mutex<VecDeque<usize>>,
    pub left: AtomicUsize,
    pub have: Mutex<File>,
    pub notify: tokio::sync::Notify,
}

/// Resume journal path: `<out>.have` (append, never replacing the suffix).
pub fn have_path(out: &Path) -> PathBuf {
    let mut p = out.as_os_str().to_os_string();
    p.push(".have");
    PathBuf::from(p)
}

/// Loads the resume list: (tile, piece start) pairs already verified.
pub fn load_have(out: &Path) -> Result<(std::collections::HashSet<(usize, u64)>, File)> {
    let p = have_path(out);
    let mut done = std::collections::HashSet::new();
    if let Ok(s) = std::fs::read_to_string(&p) {
        for l in s.lines() {
            if let Some((a, b)) = l.trim().split_once(':') {
                if let (Ok(t), Ok(st)) = (a.parse(), b.parse()) {
                    done.insert((t, st));
                }
            }
        }
    }
    let f = OpenOptions::new().create(true).append(true).open(&p)?;
    Ok((done, f))
}

pub fn mark_have(sh: &Shared, tile: usize, start: u64) {
    let mut f = sh.have.lock().unwrap();
    let _ = writeln!(f, "{tile}:{start}");
    let _ = f.sync_data();
}

/// A work unit: one byte range inside one tile (aligned to 16 KiB).
#[derive(Clone, Copy)]
pub struct Piece {
    pub tile: usize,
    pub start: u64,
    pub len: u64,
}

pub fn proc_usage() -> (f64, f64) {
    // utime+stime (fields 14,15) in clock ticks; VmHWM in kB. Linux only.
    let stat = std::fs::read_to_string("/proc/self/stat").unwrap_or_default();
    let after = stat.rsplit(')').next().unwrap_or("");
    let f: Vec<&str> = after.split_whitespace().collect();
    let ticks = |i: usize| f.get(i).and_then(|v| v.parse::<f64>().ok()).unwrap_or(0.0);
    let cpu = (ticks(11) + ticks(12)) / 100.0;
    let status = std::fs::read_to_string("/proc/self/status").unwrap_or_default();
    let hwm = status
        .lines()
        .find(|l| l.starts_with("VmHWM:"))
        .and_then(|l| l.split_whitespace().nth(1))
        .and_then(|v| v.parse::<f64>().ok())
        .unwrap_or(0.0);
    (cpu, hwm / 1024.0)
}

pub fn file_sha256(p: &Path) -> Result<String> {
    let mut f = File::open(p)?;
    let mut h = sha2::Sha256::new();
    let mut buf = vec![0u8; 4 << 20];
    loop {
        let n = f.read(&mut buf)?;
        if n == 0 {
            break;
        }
        h.update(&buf[..n]);
    }
    Ok(hex::encode(h.finalize()))
}

async fn fetch(
    manifest: PathBuf,
    out: PathBuf,
    peers: Vec<PathBuf>,
    per_peer: usize,
    stats_path: Option<PathBuf>,
    limit_bytes: u64,
    piece_kib: u64,
) -> Result<()> {
    let peers = peers.iter().map(|p| read_ticket(p)).collect::<Result<Vec<_>>>()?;
    let st = fetch_run(manifest, out, peers, per_peer, limit_bytes, piece_kib, Arc::new(AtomicU64::new(0))).await?;
    let j = serde_json::to_string_pretty(&st)?;
    println!("{j}");
    if let Some(p) = stats_path {
        std::fs::write(p, &j)?;
    }
    if st.missing > 0 {
        bail!("{} tiles still missing (no peers left); resume later", st.missing);
    }
    if !st.sha256_ok {
        bail!("whole-file SHA-256 mismatch");
    }
    Ok(())
}

/// Downloads and verifies; `progress` counts verified bytes of the file
/// (resumed pieces included) so a supervisor can report it.
pub async fn fetch_run(
    manifest: PathBuf,
    out: PathBuf,
    peers: Vec<EndpointAddr>,
    per_peer: usize,
    limit_bytes: u64,
    piece_kib: u64,
    progress: Arc<AtomicU64>,
) -> Result<FetchStats> {
    let m = Arc::new(load_manifest(&manifest)?);
    let size = m.files[0].size;
    let outf = OpenOptions::new().create(true).truncate(false).read(true).write(true).open(&out)?;
    outf.set_len(size)?;
    let (done, have) = load_have(&out)?;
    let mut todo: VecDeque<usize> = (0..m.tiles.len()).collect();
    if limit_bytes > 0 {
        let mut sum = 0;
        todo.retain(|&i| {
            let l = m.tiles[i].length;
            if l > limit_bytes / 2 || sum + l > limit_bytes {
                return false;
            }
            sum += l;
            true
        });
    }
    // Split tiles into pieces (work units); skip pieces already verified.
    let step = if piece_kib == 0 { u64::MAX } else { piece_kib * 1024 };
    let mut pieces = vec![];
    for &i in &todo {
        let len = m.tiles[i].length;
        let mut s = 0;
        while s < len {
            let n = step.min(len - s);
            pieces.push(Piece { tile: i, start: s, len: n });
            s += n;
        }
    }
    let resumed = pieces.iter().filter(|p| done.contains(&(p.tile, p.start))).count();
    progress.store(
        pieces.iter().filter(|p| done.contains(&(p.tile, p.start))).map(|p| p.len).sum(),
        Ordering::Relaxed,
    );
    let pieces: Arc<Vec<Piece>> = Arc::new(pieces);
    let queue: VecDeque<usize> =
        (0..pieces.len()).filter(|&k| !done.contains(&(pieces[k].tile, pieces[k].start))).collect();
    let sh = Arc::new(Shared {
        left: AtomicUsize::new(queue.len()),
        queue: Mutex::new(queue),
        have: Mutex::new(have),
        notify: tokio::sync::Notify::new(),
    });
    let first = Arc::new(Mutex::new(None::<Instant>));
    let detected = Arc::new(AtomicU64::new(0));
    let max_after = Arc::new(AtomicU64::new(0));
    let retries = Arc::new(AtomicU64::new(0));
    let fetched = Arc::new(AtomicU64::new(0));

    // QM_BIND: fixed local port (e.g. a firewall-opened one); default random
    let bind = std::env::var("QM_BIND").unwrap_or_else(|_| "0.0.0.0:0".into());
    let ep = lab_endpoint(bind.parse()?, vec![]).await?;
    let t0 = Instant::now();
    let mut handles = vec![];
    for addr in peers {
        let progress = progress.clone();
        let (ep, m, sh, first, detected, max_after, retries, fetched, out, pieces) = (
            ep.clone(), m.clone(), sh.clone(), first.clone(), detected.clone(),
            max_after.clone(), retries.clone(), fetched.clone(), out.clone(), pieces.clone(),
        );
        handles.push(tokio::spawn(async move {
            let mut ps = PeerStats { peer: addr.id.fmt_short().to_string(), ..Default::default() };
            let tc = Instant::now();
            let conn = match tokio::time::timeout(Duration::from_secs(10), ep.connect(addr, ALPN)).await {
                Ok(Ok(c)) => c,
                Ok(Err(e)) => {
                    ps.dropped_for = Some(format!("connect: {e}"));
                    return ps;
                }
                Err(_) => {
                    ps.dropped_for = Some("connect timeout".into());
                    return ps;
                }
            };
            ps.connect_ms = tc.elapsed().as_millis();
            ps.path = path_kind(&conn).into();
            // Started on the relay: wait up to 10 s for hole punching to
            // find a direct path before giving up on this peer.
            if ps.path != "direct" {
                let th = Instant::now();
                while th.elapsed() < Duration::from_secs(10) && path_kind(&conn) != "direct" {
                    tokio::time::sleep(Duration::from_millis(50)).await;
                }
                if path_kind(&conn) == "direct" {
                    eprintln!("PUNCH direct after {} ms on relay", th.elapsed().as_millis());
                    ps.path = "direct (hole-punched)".into();
                }
            }
            if !ps.path.starts_with("direct") {
                // SPEC §7: bulk tiles never go through a relay.
                ps.dropped_for = Some("no direct path (bulk over relay refused)".into());
                return ps;
            }
            let ps = Arc::new(Mutex::new(ps));
            let stop = Arc::new(tokio::sync::Notify::new());
            let dead = Arc::new(std::sync::atomic::AtomicBool::new(false));
            let mut workers = vec![];
            for _ in 0..per_peer {
                let (conn, m, sh, first, detected, max_after, retries, fetched, out, ps, dead, pieces) = (
                    conn.clone(), m.clone(), sh.clone(), first.clone(), detected.clone(),
                    max_after.clone(), retries.clone(), fetched.clone(), out.clone(), ps.clone(), dead.clone(),
                    pieces.clone(),
                );
                let progress = progress.clone();
                workers.push(tokio::spawn(async move {
                    while !dead.load(Ordering::Relaxed) {
                        let next = sh.queue.lock().unwrap().pop_front();
                        let Some(i) = next else {
                            if sh.left.load(Ordering::Relaxed) == 0 {
                                break;
                            }
                            // others still working; wait for requeue or finish
                            let _ = tokio::time::timeout(Duration::from_millis(200), sh.notify.notified()).await;
                            continue;
                        };
                        let pc = pieces[i];
                        let t = &m.tiles[pc.tile];
                        match get_tile(&conn, t, pc, &out, first.clone()).await {
                            Ok(()) => {
                                mark_have(&sh, pc.tile, pc.start);
                                fetched.fetch_add(pc.len, Ordering::Relaxed);
                                progress.fetch_add(pc.len, Ordering::Relaxed);
                                let mut p = ps.lock().unwrap();
                                p.tiles += 1;
                                p.bytes += pc.len;
                                if sh.left.fetch_sub(1, Ordering::Relaxed) == 1 {
                                    sh.notify.notify_waiters();
                                }
                            }
                            Err(e) => {
                                sh.queue.lock().unwrap().push_back(i);
                                retries.fetch_add(1, Ordering::Relaxed);
                                sh.notify.notify_waiters();
                                let why = match &e {
                                    TileErr::Corrupt(pos) => {
                                        detected.fetch_add(1, Ordering::Relaxed);
                                        max_after.fetch_max(*pos, Ordering::Relaxed);
                                        eprintln!("DETECT tile={} stream_pos={pos}", pc.tile);
                                        "sent corrupt data".to_string()
                                    }
                                    TileErr::Other(s) => s.clone(),
                                };
                                // drop the peer on any failure
                                dead.store(true, Ordering::Relaxed);
                                let mut p = ps.lock().unwrap();
                                if p.dropped_for.is_none() {
                                    p.dropped_for = Some(why);
                                }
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
                conn.close(1u32.into(), b"dropped");
            }
            stop.notify_waiters();
            Arc::try_unwrap(ps).ok().map(|m| m.into_inner().unwrap()).unwrap_or_default()
        }));
    }
    let mut peer_stats = vec![];
    for h in handles {
        peer_stats.push(h.await?);
    }
    let secs = t0.elapsed().as_secs_f64();
    let left = sh.left.load(Ordering::Relaxed);
    let ok = left == 0 && (limit_bytes > 0 || file_sha256(&out)? == m.files[0].sha256);
    let (cpu, rss) = proc_usage();
    let fb = fetched.load(Ordering::Relaxed);
    let st = FetchStats {
        variant: if limit_bytes > 0 { "b-custom (partial: tiles verified, no whole-file check)".into() } else { "b-custom".into() },
        file_bytes: size,
        fetched_bytes: fb,
        resumed_tiles: resumed,
        seconds: secs,
        mbit_per_s: fb as f64 * 8.0 / secs / 1e6,
        first_verified_byte_ms: first.lock().unwrap().map(|f| (f - t0).as_millis()),
        corruptions_detected: detected.load(Ordering::Relaxed),
        max_bytes_after_corruption: max_after.load(Ordering::Relaxed),
        retries: retries.load(Ordering::Relaxed),
        sha256_ok: ok,
        cpu_seconds: cpu,
        peak_rss_mib: rss,
        peers: peer_stats,
        missing: left,
    };
    ep.close().await;
    Ok(st)
}

enum TileErr {
    /// Verification failed; value = stream bytes the decoder had consumed.
    Corrupt(u64),
    Other(String),
}

async fn get_tile(conn: &Connection, t: &MTile, pc: Piece, out: &Path, first: Arc<Mutex<Option<Instant>>>) -> Result<(), TileErr> {
    let o = |e: &dyn std::fmt::Display| TileErr::Other(e.to_string());
    if path_kind(conn) != "direct" {
        return Err(TileErr::Other("path is no longer direct".into()));
    }
    let root = t.hash().map_err(|e| o(&e))?;
    let (mut send, mut recv) = conn.open_bi().await.map_err(|e| o(&e))?;
    let (c0, c1) = (pc.start / 1024, (pc.start + pc.len).div_ceil(1024));
    let mut req = [0u8; 48];
    req[..32].copy_from_slice(root.as_bytes());
    req[32..40].copy_from_slice(&c0.to_le_bytes());
    req[40..48].copy_from_slice(&c1.to_le_bytes());
    send.write_all(&req).await.map_err(|e| o(&e))?;
    send.finish().map_err(|e| o(&e))?;
    let mut st = [0u8; 1];
    recv.read_exact(&mut st).await.map_err(|e| o(&e))?;
    if st[0] != 0 {
        return Err(TileErr::Other("peer refused tile".into()));
    }
    let n = Arc::new(AtomicU64::new(0));
    let verified = Arc::new(AtomicU64::new(0));
    let reader = CountingReader { inner: SyncIoBridge::new(recv), n: n.clone() };
    let (off, len, out) = (t.offset, t.length, out.to_path_buf());
    // Stall watchdog: a peer that delivers no verified bytes for STALL is
    // dropped (its piece goes back in the queue) instead of waiting for
    // QUIC's idle timeout. It also stops bulk transfer if the selected path
    // migrates from direct to a relay.
    let wd = {
        let (verified, conn) = (verified.clone(), conn.clone());
        tokio::spawn(async move {
            let (mut last, mut since) = (verified.load(Ordering::Relaxed), Instant::now());
            loop {
                tokio::time::sleep(Duration::from_secs(1)).await;
                if path_kind(&conn) != "direct" {
                    conn.close(3u32.into(), b"left direct path");
                    return;
                }
                let now = verified.load(Ordering::Relaxed);
                if now != last {
                    (last, since) = (now, Instant::now());
                } else if since.elapsed() >= STALL {
                    conn.close(2u32.into(), b"stalled");
                    return;
                }
            }
        })
    };
    let r = tokio::task::spawn_blocking(move || -> Result<(), String> {
        let f = OpenOptions::new().write(true).open(&out).map_err(|e| e.to_string())?;
        let target = TileWriter { file: Slice::new(f, off, Some(len)), first, verified };
        let ob = EmptyOutboard { tree: BaoTree::new(len, BLOCK), root };
        let ranges = ChunkRanges::from(ChunkNum(c0)..ChunkNum(c1));
        bao_tree::io::sync::decode_ranges(reader, &ranges, target, ob).map_err(|e| format!("{e:?}"))
    })
    .await
    .map_err(|e| o(&e));
    wd.abort();
    let r = r?;
    match r {
        Ok(()) => Ok(()),
        Err(e) if e.contains("HashMismatch") => Err(TileErr::Corrupt(n.load(Ordering::Relaxed))),
        Err(e) => Err(TileErr::Other(e)),
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn have_path_appends_suffix() {
        assert_eq!(have_path(Path::new("/models/qwen.Q4_K_M.gguf")), PathBuf::from("/models/qwen.Q4_K_M.gguf.have"));
        assert_eq!(have_path(Path::new("/models/model")), PathBuf::from("/models/model.have"));
    }

    #[test]
    fn tile_hash_parses_and_rejects_prefix() {
        let h = MTile {
            id: format!("tile:{}", "00".repeat(32)),
            offset: 0,
            length: 1,
            role: "header".into(),
        }
        .hash()
        .expect("valid tile id should parse");
        assert_eq!(h.to_hex().to_string().len(), 64);
        let bad = MTile {
            id: "bad:00".into(),
            offset: 0,
            length: 1,
            role: "header".into(),
        };
        assert!(bad.hash().is_err());
    }
}
