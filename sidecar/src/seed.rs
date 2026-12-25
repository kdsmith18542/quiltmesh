//! Seeder protocol: serves verified tile pieces from one user-chosen file.
use std::{
    collections::HashMap,
    fs::File,
    io::{self, Read, Write},
    net::{IpAddr, Ipv4Addr, SocketAddr},
    num::NonZeroU16,
    path::PathBuf,
    sync::{
        Arc, Mutex,
        atomic::{AtomicU64, Ordering},
    },
    time::{Duration, Instant},
};

use anyhow::{Context, Result, bail};
use bao_tree::{BaoTree, BlockSize, ChunkNum, ChunkRanges, io::outboard::PostOrderMemOutboard};
use iroh::Watcher;
use iroh::{
    EndpointAddr, EndpointId,
    protocol::{AcceptError, ProtocolHandler, Router},
};
use positioned_io::Slice;
use serde_json::Value;
use tokio_util::io::SyncIoBridge;

use crate::{
    ALPN, make_endpoint,
    peers::{self, PeerBook, TAG_PEERS, TAG_TILE},
};

const BLOCK: BlockSize = BlockSize::from_chunk_log(4);
/// At most four seed-prep hashes run at once (bounded disk/CPU pressure).
static PREP_GATE: tokio::sync::Semaphore = tokio::sync::Semaphore::const_new(4);

pub struct Limiter {
    st: Mutex<(Instant, u64, f64)>, // start, bytes sent since start, bytes/s
    total: AtomicU64,               // monotonic bytes written, for quota reporting
}

impl Limiter {
    /// Maximum idle credit accumulated before a new stream burst.
    const MAX_BURST: Duration = Duration::from_millis(250);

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
    /// Account for n bytes and return how long the caller must wait to stay
    /// within the configured average rate. Used by both the upload writer and
    /// the peer-fetch download reader. Idle credit is capped at 250 ms so a
    /// long-idle limiter cannot burst a whole file at once.
    pub fn reserve(&self, n: usize) -> Option<Duration> {
        let mut g = self.st.lock().unwrap();
        if g.2 <= 0.0 {
            return None;
        }
        let now = Instant::now();
        let scheduled = Duration::from_secs_f64(g.1 as f64 / g.2);
        if now.duration_since(g.0) > scheduled + Self::MAX_BURST {
            g.0 = now - Self::MAX_BURST;
            g.1 = 0;
        }
        g.1 += n as u64;
        let scheduled = Duration::from_secs_f64(g.1 as f64 / g.2);
        scheduled.checked_sub(g.0.elapsed())
    }
    pub fn take(&self, n: usize) {
        self.total.fetch_add(n as u64, Ordering::Relaxed);
        if let Some(w) = self.reserve(n) {
            std::thread::sleep(w);
        }
    }
}

struct SeedTile {
    file: PathBuf,
    offset: u64,
    length: u64,
    outboard: PostOrderMemOutboard,
}

type OwnedTile = ([u8; 32], Arc<SeedTile>);

struct SharedTiles {
    map: std::sync::Mutex<HashMap<[u8; 32], Vec<Arc<SeedTile>>>>,
}

impl SharedTiles {
    fn new() -> Self {
        SharedTiles {
            map: std::sync::Mutex::new(HashMap::new()),
        }
    }
    fn insert(&self, prepared: Vec<([u8; 32], SeedTile)>) -> Vec<OwnedTile> {
        let mut map = self.map.lock().unwrap();
        let mut owned = Vec::with_capacity(prepared.len());
        for (id, tile) in prepared {
            let arc = Arc::new(tile);
            map.entry(id).or_default().push(arc.clone());
            owned.push((id, arc));
        }
        owned
    }
    fn remove(&self, owned: &[OwnedTile]) {
        let mut map = self.map.lock().unwrap();
        for (id, arc) in owned {
            let mut empty = false;
            if let Some(list) = map.get_mut(id) {
                if let Some(pos) = list.iter().position(|t| Arc::ptr_eq(t, arc)) {
                    list.remove(pos);
                }
                empty = list.is_empty();
            }
            if empty {
                map.remove(id);
            }
        }
    }
    fn get(&self, id: &[u8; 32]) -> Option<Arc<SeedTile>> {
        self.map
            .lock()
            .unwrap()
            .get(id)
            .and_then(|list| list.first().cloned())
    }
}

use crate::schedule::{PriorityBook, UploadGate};

#[derive(Clone)]
pub struct Seeder {
    tiles: Arc<SharedTiles>,
    limiter: Option<Arc<Limiter>>,
    peers: Arc<PeerBook>,
    own_id: EndpointId,
    priorities: Arc<PriorityBook>,
    uploads: Arc<UploadGate>,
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
    mdns: Option<MdnsRegistration>,
    pub ticket: Value,
    tiles: Vec<OwnedTile>,
    service: Arc<SeedService>,
}

impl SeedHandle {
    pub async fn stop(self) -> Result<()> {
        if let Some(mdns) = self.mdns {
            let _ = mdns.daemon.unregister(&mdns.fullname);
            let _ = mdns.daemon.shutdown();
        }
        self.service.shared.remove(&self.tiles);
        self.service.release_mapping().await;
        Ok(())
    }
}

#[derive(Default)]
struct MappingState {
    client: Option<portmapper::Client>,
    active: usize,
    port: Option<NonZeroU16>,
}

struct SharedEndpoint {
    router: Router,
    ticket: Value,
    ticket_str: String,
    port: u16,
    short: String,
}

pub struct SeedService {
    limiter: Arc<Limiter>,
    shared: Arc<SharedTiles>,
    peers: Arc<PeerBook>,
    priorities: Arc<PriorityBook>,
    uploads: Arc<UploadGate>,
    endpoint: tokio::sync::Mutex<Option<SharedEndpoint>>,
    mapping: tokio::sync::Mutex<MappingState>,
    events: tokio::sync::mpsc::UnboundedSender<Value>,
}

impl SeedService {
    pub fn new(
        limiter: Arc<Limiter>,
        peers: Arc<PeerBook>,
        priorities: Arc<PriorityBook>,
        uploads: Arc<UploadGate>,
        events: tokio::sync::mpsc::UnboundedSender<Value>,
    ) -> Self {
        SeedService {
            limiter,
            shared: Arc::new(SharedTiles::new()),
            peers,
            priorities,
            uploads,
            endpoint: tokio::sync::Mutex::new(None),
            mapping: tokio::sync::Mutex::new(MappingState::default()),
            events,
        }
    }

    async fn acquire_mapping(&self, port: u16) {
        let Some(port) = NonZeroU16::new(port) else {
            return;
        };
        let mut st = self.mapping.lock().await;
        if st.client.is_none() {
            let client = portmapper::Client::new(portmapper::Config::default());
            let mut changed = client.watch_external_address();
            let events = self.events.clone();
            tokio::spawn(async move {
                // The daemon adds this address to its tracker announces, so
                // peers outside the home network can connect.
                while changed.changed().await.is_ok() {
                    let addr = changed.borrow_and_update().map(|a| a.to_string());
                    let _ = events.send(serde_json::json!({
                        "ev": "external_addr",
                        "addr": addr.unwrap_or_default(),
                    }));
                }
            });
            st.client = Some(client);
        }
        if st.active == 0 || st.port != Some(port) {
            if let Some(client) = &st.client {
                client.update_local_port(port);
                st.port = Some(port);
            }
        }
        st.active += 1;
    }

    async fn release_mapping(&self) {
        let mut st = self.mapping.lock().await;
        if st.active > 0 {
            st.active -= 1;
        }
        if st.active == 0 {
            if let Some(client) = &st.client {
                client.deactivate();
            }
            st.port = None;
        }
    }

    async fn ensure_endpoint(&self, bind: SocketAddr) -> Result<(Value, String, u16, String)> {
        let mut guard = self.endpoint.lock().await;
        if let Some(ep) = guard.as_ref() {
            return Ok((
                ep.ticket.clone(),
                ep.ticket_str.clone(),
                ep.port,
                ep.short.clone(),
            ));
        }
        let ep = make_endpoint(bind, vec![ALPN.to_vec()]).await?;
        if !crate::configured_relays()?.is_empty() {
            let mut status = ep.home_relay_status();
            let events = self.events.clone();
            tokio::spawn(async move {
                let mut last = false;
                loop {
                    let connected = status.get().iter().any(|r| r.is_connected());
                    if connected != last {
                        last = connected;
                        let _ = events.send(serde_json::json!({"ev": "relay", "connected": connected}));
                    }
                    if status.updated().await.is_err() {
                        break;
                    }
                }
            });
            let _ = tokio::time::timeout(Duration::from_secs(5), ep.online()).await;
        }
        let addr = ticket_addr(&ep, bind)?;
        let ticket_str = serde_json::to_string(&addr)?;
        let ticket: Value = serde_json::from_str(&ticket_str)?;
        let short = ep.id().to_string().chars().take(8).collect::<String>();
        let port = ep.bound_sockets().first().map(|s| s.port()).unwrap_or(0);
        let own_id = ep.id();
        let seeder = Seeder {
            tiles: self.shared.clone(),
            limiter: Some(self.limiter.clone()),
            peers: self.peers.clone(),
            own_id,
            priorities: self.priorities.clone(),
            uploads: self.uploads.clone(),
        };
        let router = Router::builder(ep).accept(ALPN, seeder).spawn();
        *guard = Some(SharedEndpoint {
            router,
            ticket: ticket.clone(),
            ticket_str: ticket_str.clone(),
            port,
            short: short.clone(),
        });
        Ok((ticket, ticket_str, port, short))
    }

    /// The shared endpoint on the stable port (created if needed), for
    /// fetches: same port as seeding, relay already online.
    pub async fn endpoint(&self, bind: SocketAddr) -> Result<iroh::Endpoint> {
        self.ensure_endpoint(bind).await?;
        let guard = self.endpoint.lock().await;
        let shared = guard
            .as_ref()
            .ok_or_else(|| anyhow::anyhow!("shared endpoint missing"))?;
        Ok(shared.router.endpoint().clone())
    }

    pub async fn start_seed(
        self: &Arc<Self>,
        file: PathBuf,
        tiles: Vec<crate::TileDef>,
        bind: SocketAddr,
        man: String,
    ) -> Result<SeedHandle> {
        if tiles.is_empty() {
            bail!("no tiles to seed");
        }
        let file_size = std::fs::metadata(&file)
            .with_context(|| format!("open seed file {}", file.display()))?
            .len();
        let file_for_prep = file.clone();
        let prepared = {
            // Bound concurrent tile verification so a node seeding many models
            // does not saturate its disk/CPU and starve governor lease renewal.
            let _prep_permit = PREP_GATE.acquire().await.context("seed prep gate closed")?;
            tokio::task::spawn_blocking(move || -> Result<Vec<([u8; 32], SeedTile)>> {
                let mut f = File::open(&file_for_prep)?;
                let mut out = Vec::with_capacity(tiles.len());
                for (i, tile) in tiles.iter().enumerate() {
                    if tile.length == 0
                        || tile
                            .offset
                            .checked_add(tile.length)
                            .map_or(true, |end| end > file_size)
                    {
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
                    out.push((
                        *ob.root.as_bytes(),
                        SeedTile {
                            file: file_for_prep.clone(),
                            offset: tile.offset,
                            length: tile.length,
                            outboard: ob,
                        },
                    ));
                }
                Ok(out)
            })
            .await
            .context("seed prep task")??
        };

        let (ticket, ticket_str, port, short) = self.ensure_endpoint(bind).await?;
        let own_addr: EndpointAddr =
            serde_json::from_value(ticket.clone()).context("encode seed endpoint address")?;
        self.peers.record(&man, own_addr);
        let tiles = self.shared.insert(prepared);
        let tag = blake3::hash(man.as_bytes()).to_hex();
        let instance_suffix = format!("{short}-{}", &tag[..8]);
        let mdns = match register_mdns(&man, &ticket_str, port, &instance_suffix) {
            Ok(m) => Some(m),
            Err(e) => {
                eprintln!("qm-transfer: mDNS registration skipped: {e:#}");
                None
            }
        };
        self.acquire_mapping(port).await;
        Ok(SeedHandle {
            mdns,
            ticket,
            tiles,
            service: self.clone(),
        })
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
    let port = sockets
        .first()
        .map(|s| s.port())
        .or_else(|| Some(bind.port()))
        .unwrap_or(0);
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
    let info = mdns_sd::ServiceInfo::new(crate::MDNS_TYPE, &instance, &host, "", port, props)
        .context("mDNS service info")?
        .enable_addr_auto();
    let fullname = info.get_fullname().to_string();
    daemon.register(info).context("mDNS register")?;
    Ok(MdnsRegistration { daemon, fullname })
}

impl std::fmt::Debug for Seeder {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.write_str("Seeder")
    }
}

impl ProtocolHandler for Seeder {
    async fn accept(&self, conn: iroh::endpoint::Connection) -> Result<(), AcceptError> {
        let remote_id = conn.remote_id();
        loop {
            let (mut send, mut recv) = match conn.accept_bi().await {
                Ok(s) => s,
                Err(_) => break,
            };
            let me = self.clone();
            tokio::spawn(async move {
                let mut tag = [0u8; 1];
                if recv.read_exact(&mut tag).await.is_err() {
                    return;
                }
                match tag[0] {
                    TAG_TILE => {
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
                        let Some(tile) = me.tiles.get(&id) else {
                            let _ = send.write_all(&[1]).await; // refuse: don't have it
                            let _ = send.finish();
                            return;
                        };
                        let priority = me.priorities.score(&remote_id.to_string());
                        let _permit = me.uploads.acquire(priority).await;
                        if send.write_all(&[0]).await.is_err() {
                            return;
                        }
                        let bridge = SyncIoBridge::new(send);
                        let res =
                            tokio::task::spawn_blocking(move || -> Result<SyncIoBridge<_>> {
                                let f = File::open(&tile.file)?;
                                let data = Slice::new(f, tile.offset, Some(tile.length));
                                let mut w = UploadWriter {
                                    inner: bridge,
                                    limiter: me.limiter.clone(),
                                };
                                let ranges = ChunkRanges::from(ChunkNum(c0)..ChunkNum(c1));
                                bao_tree::io::sync::encode_ranges_validated(
                                    data,
                                    &tile.outboard,
                                    &ranges,
                                    &mut w,
                                )?;
                                w.flush()?;
                                Ok(w.inner)
                            })
                            .await;
                        if let Ok(Ok(bridge)) = res {
                            let mut send = bridge.into_inner();
                            let _ = send.finish();
                        }
                    }
                    TAG_PEERS => {
                        let body = match recv.read_to_end(peers::MAX_REQUEST_BYTES).await {
                            Ok(b) => b,
                            Err(_) => return,
                        };
                        if peers::handle_peers_request(
                            &mut send, &me.peers, &body, me.own_id, remote_id,
                        )
                        .await
                        .is_err()
                        {
                            let _ = send.write_all(&[1]).await;
                            let _ = send.finish();
                        }
                    }
                    peers::TAG_OUTBOARD => {
                        let mut root = [0u8; 32];
                        if recv.read_exact(&mut root).await.is_err() {
                            return;
                        }
                        match me.tiles.get(&root) {
                            Some(tile) => match peers::encode_outboard_for(&tile.outboard) {
                                Ok(ob) if ob.len() <= peers::MAX_OUTBOARD_BYTES => {
                                    let mut resp = Vec::with_capacity(1 + ob.len());
                                    resp.push(0);
                                    resp.extend_from_slice(&ob);
                                    let _ = send.write_all(&resp).await;
                                    let _ = send.finish();
                                }
                                _ => {
                                    let _ = send.write_all(&[1]).await;
                                    let _ = send.finish();
                                }
                            },
                            None => {
                                let _ = send.write_all(&[1]).await;
                                let _ = send.finish();
                            }
                        }
                    }
                    peers::TAG_HAVE => {
                        let body = match recv.read_to_end(peers::MAX_HAVE_REQUEST_BYTES).await {
                            Ok(b) => b,
                            Err(_) => return,
                        };
                        match peers::parse_have_request_body(&body) {
                            Ok((_man, roots)) => {
                                let have: Vec<bool> = roots
                                    .iter()
                                    .map(|root| me.tiles.get(root).is_some())
                                    .collect();
                                let raw = peers::encode_have_response(&have);
                                let _ = send.write_all(&raw).await;
                                let _ = send.finish();
                            }
                            Err(_) => {
                                let _ = send.write_all(&[1]).await;
                                let _ = send.finish();
                            }
                        }
                    }
                    _ => {
                        let _ = send.write_all(&[1]).await;
                        let _ = send.finish();
                    }
                }
            });
        }
        Ok(())
    }
}
