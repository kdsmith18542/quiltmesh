//! Seeder protocol: serves verified tile pieces from one user-chosen file.
use std::{
    collections::HashMap,
    fs::File,
    io::{self, Read, Write},
    net::{IpAddr, Ipv4Addr, SocketAddr},
    path::PathBuf,
    sync::{
        atomic::{AtomicU64, Ordering},
        Arc, Mutex,
    },
    time::{Duration, Instant},
};

use anyhow::{bail, Context, Result};
use bao_tree::{
    io::outboard::{PostOrderMemOutboard},
    BaoTree, BlockSize, ChunkNum, ChunkRanges,
};
use iroh::{
    protocol::{AcceptError, ProtocolHandler, Router},
    EndpointAddr,
};
use positioned_io::Slice;
use serde_json::Value;
use tokio_util::io::SyncIoBridge;

use crate::{make_endpoint, ALPN};

const BLOCK: BlockSize = BlockSize::from_chunk_log(4);

pub struct Limiter {
    st: Mutex<(Instant, u64, f64)>, // start, bytes sent since start, bytes/s
    total: AtomicU64,              // monotonic bytes written, for quota reporting
}

impl Limiter {
    pub fn new(mbit: f64) -> Self {
        Limiter {
            st: Mutex::new((Instant::now(), 0, mbit * 1e6 / 8.0)),
            total: AtomicU64::new(0),
        }
    }
    pub fn set(&self, mbit: f64) {
        *self.st.lock().unwrap() = (Instant::now(), 0, mbit * 1e6 / 8.0);
    }
    pub fn total(&self) -> u64 {
        self.total.load(Ordering::Relaxed)
    }
    pub fn take(&self, n: usize) {
        self.total.fetch_add(n as u64, Ordering::Relaxed);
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

struct SeedTile {
    offset: u64,
    length: u64,
    outboard: PostOrderMemOutboard,
}

#[derive(Clone)]
struct Seeder {
    file: PathBuf,
    tiles: Arc<HashMap<[u8; 32], Arc<SeedTile>>>,
    limiter: Option<Arc<Limiter>>,
}

struct UploadWriter<W> {
    inner: W,
    limiter: Option<Arc<Limiter>>,
}
impl<W: Write> Write for UploadWriter<W> {
    fn write(&mut self, buf: &[u8]) -> io::Result<usize> {
        if let Some(l) = &self.limiter {
            l.take(buf.len());
        }
        self.inner.write(buf)
    }
    fn flush(&mut self) -> io::Result<()> {
        self.inner.flush()
    }
}

pub struct MdnsRegistration {
    daemon: mdns_sd::ServiceDaemon,
    fullname: String,
}

pub struct SeedHandle {
    router: Router,
    mdns: Option<MdnsRegistration>,
    pub ticket: Value,
}

impl SeedHandle {
    pub async fn stop(self) -> Result<()> {
        if let Some(mdns) = self.mdns {
            let _ = mdns.daemon.unregister(&mdns.fullname);
            let _ = mdns.daemon.shutdown();
        }
        self.router.shutdown().await?;
        Ok(())
    }
}

fn local_ips() -> Vec<IpAddr> {
    let mut ips = vec![IpAddr::V4(Ipv4Addr::LOCALHOST)];
    if let Ok(ifaces) = if_addrs::get_if_addrs() {
        for iface in ifaces {
            let ip = iface.ip();
            if !ip.is_loopback() && !ip.is_unspecified() && !ips.contains(&ip) {
                ips.push(ip);
            }
        }
    }
    ips
}

fn ticket_addr(ep: &iroh::Endpoint, bind: SocketAddr) -> Result<EndpointAddr> {
    let sockets = ep.bound_sockets();
    let port = sockets.first().map(|s| s.port()).or_else(|| Some(bind.port())).unwrap_or(0);
    let mut addr = EndpointAddr::new(ep.id());
    let mut ipv4: Vec<IpAddr> = vec![];
    let mut ipv6: Vec<IpAddr> = vec![];
    for ip in local_ips() {
        match ip {
            IpAddr::V4(_) => ipv4.push(ip),
            IpAddr::V6(_) => ipv6.push(ip),
        }
    }
    for s in &sockets {
        match s {
            SocketAddr::V4(_) => {
                if s.ip().is_unspecified() {
                    for ip in &ipv4 {
                        addr = addr.with_ip_addr(SocketAddr::new(*ip, s.port()));
                    }
                } else {
                    addr = addr.with_ip_addr(*s);
                }
            }
            SocketAddr::V6(_) => {
                if s.ip().is_unspecified() {
                    for ip in &ipv6 {
                        addr = addr.with_ip_addr(SocketAddr::new(*ip, s.port()));
                    }
                } else {
                    addr = addr.with_ip_addr(*s);
                }
            }
        }
    }
    if addr.addrs.is_empty() {
        for ip in ipv4.into_iter().chain(ipv6.into_iter()) {
            addr = addr.with_ip_addr(SocketAddr::new(ip, port));
        }
    }
    for relay in crate::configured_relays()? {
        addr = addr.with_relay_url(relay);
    }
    Ok(addr)
}

fn register_mdns(man: &str, ticket: &str, port: u16, short: &str) -> Result<MdnsRegistration> {
    let daemon = mdns_sd::ServiceDaemon::new().context("mDNS daemon")?;
    let mut props: HashMap<String, String> = HashMap::new();
    props.insert("man".into(), man.to_string());
    for (k, v) in crate::chunk_ticket(ticket) {
        props.insert(k, v);
    }
    let instance = format!("qm-{short}");
    let host = format!("{instance}.local.");
    let info = mdns_sd::ServiceInfo::new(
        crate::MDNS_TYPE,
        &instance,
        &host,
        "",
        port,
        props,
    )
    .context("mDNS service info")?
    .enable_addr_auto();
    let fullname = info.get_fullname().to_string();
    daemon.register(info).context("mDNS register")?;
    Ok(MdnsRegistration { daemon, fullname })
}

pub async fn start_seed(
    file: PathBuf,
    tiles: Vec<crate::TileDef>,
    bind: SocketAddr,
    man: String,
    limiter: Arc<Limiter>,
    tx: tokio::sync::mpsc::UnboundedSender<Value>,
) -> Result<SeedHandle> {
    if tiles.is_empty() {
        bail!("no tiles to seed");
    }
    let file_size = std::fs::metadata(&file)
        .with_context(|| format!("open seed file {}", file.display()))?
        .len();
    let file_for_prep = file.clone();
    let prepared = tokio::task::spawn_blocking(move || -> Result<HashMap<[u8; 32], Arc<SeedTile>>> {
        let mut f = File::open(&file_for_prep)?;
        let mut map = HashMap::new();
        for (i, tile) in tiles.iter().enumerate() {
            if tile.length == 0 || tile.offset.checked_add(tile.length).map_or(true, |end| end > file_size) {
                bail!("tile {i} out of file bounds");
            }
            use std::io::{Seek, SeekFrom};
            f.seek(SeekFrom::Start(tile.offset))?;
            let tree = BaoTree::new(tile.length, BLOCK);
            let mut data = Vec::with_capacity(tree.outboard_size() as usize);
            let root = bao_tree::io::sync::outboard_post_order(
                io::BufReader::with_capacity(1 << 20, (&mut f).take(tile.length)),
                tree,
                &mut data,
            )?;
            let ob = PostOrderMemOutboard { root, tree, data };
            if ob.root != tile.hash()? {
                bail!("tile {i} does not match its BLAKE3 id");
            }
            map.insert(
                *ob.root.as_bytes(),
                Arc::new(SeedTile {
                    offset: tile.offset,
                    length: tile.length,
                    outboard: ob,
                }),
            );
        }
        Ok(map)
    })
    .await
    .context("seed prep task")??;

    let seeder = Seeder {
        file,
        tiles: Arc::new(prepared),
        limiter: Some(limiter),
    };
    let ep = make_endpoint(bind, vec![ALPN.to_vec()]).await?;
    if !crate::configured_relays()?.is_empty() {
        let _ = tokio::time::timeout(Duration::from_secs(5), ep.online()).await;
    }
    let addr = ticket_addr(&ep, bind)?;
    let ticket_str = serde_json::to_string(&addr)?;
    let ticket: Value = serde_json::from_str(&ticket_str)?;
    let short = ep.id().to_string().chars().take(8).collect::<String>();
    let mdns = match register_mdns(&man, &ticket_str, ep.bound_sockets().first().map(|s| s.port()).unwrap_or(0), &short) {
        Ok(m) => Some(m),
        Err(e) => {
            eprintln!("qm-transfer: mDNS registration skipped: {e:#}");
            None
        }
    };
    let _ = tx;
    let router = Router::builder(ep).accept(ALPN, seeder).spawn();
    Ok(SeedHandle {
        router,
        mdns,
        ticket,
    })
}

impl std::fmt::Debug for Seeder {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.write_str("Seeder")
    }
}

impl ProtocolHandler for Seeder {
    async fn accept(&self, conn: iroh::endpoint::Connection) -> Result<(), AcceptError> {
        loop {
            let (mut send, mut recv) = match conn.accept_bi().await {
                Ok(s) => s,
                Err(_) => break,
            };
            let me = self.clone();
            tokio::spawn(async move {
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
                let Some(tile) = me.tiles.get(&id).cloned() else {
                    let _ = send.write_all(&[1]).await; // refuse: don't have it
                    let _ = send.finish();
                    return;
                };
                if send.write_all(&[0]).await.is_err() {
                    return;
                }
                let bridge = SyncIoBridge::new(send);
                let res = tokio::task::spawn_blocking(move || -> Result<SyncIoBridge<_>> {
                    let f = File::open(&me.file)?;
                    let data = Slice::new(f, tile.offset, Some(tile.length));
                    let mut w = UploadWriter {
                        inner: bridge,
                        limiter: me.limiter.clone(),
                    };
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

