//! Variant (a): the same tiles served and fetched with iroh-blobs.
//!
//! Each tile becomes one blob (blob hash == tile id, both plain BLAKE3).
//! iroh-blobs owns its storage, so the seeder imports a second copy of
//! every tile into its store and the fetcher exports from its store into
//! the output file — both are measured, both count against the design.

use std::{
    fs::{File, OpenOptions},
    net::SocketAddr,
    path::PathBuf,
    sync::{
        atomic::{AtomicU64, Ordering},
        Arc, Mutex,
    },
    time::Instant,
};

use anyhow::{bail, Result};
use iroh::{address_lookup::MemoryLookup, protocol::Router};
use iroh_blobs::{
    api::downloader::Shuffled, protocol::GetRequest, store::fs::FsStore, BlobsProtocol, Hash,
};
use tokio::task::JoinSet;

use crate::{
    file_sha256, lab_endpoint, load_manifest, proc_usage, read_ticket, write_ticket, FetchStats,
    PeerStats,
};

pub async fn seed(
    file: PathBuf,
    manifest: PathBuf,
    bind: SocketAddr,
    ticket: Option<PathBuf>,
    advertise: Option<SocketAddr>,
    store_dir: PathBuf,
) -> Result<()> {
    let m = load_manifest(&manifest)?;
    let store = FsStore::load(&store_dir).await?;
    let t0 = Instant::now();
    let f = File::open(&file)?;
    for (i, t) in m.tiles.iter().enumerate() {
        let mut buf = vec![0u8; t.length as usize];
        positioned_io::ReadAt::read_exact_at(&f, t.offset, &mut buf)?;
        let tag = store.blobs().add_bytes(buf).await?;
        if tag.hash.as_bytes() != t.hash()?.as_bytes() {
            bail!("tile {i}: iroh-blobs hash differs from the manifest tile id");
        }
    }
    eprintln!("blobs-seed: {} tiles imported, {:.1}s", m.tiles.len(), t0.elapsed().as_secs_f64());
    let ep = lab_endpoint(bind, vec![iroh_blobs::ALPN.to_vec()]).await?;
    write_ticket(&ep, advertise, ticket.as_deref()).await?;
    let blobs = BlobsProtocol::new(&store, None);
    let router = Router::builder(ep).accept(iroh_blobs::ALPN, blobs).spawn();
    tokio::signal::ctrl_c().await?;
    router.shutdown().await?;
    Ok(())
}

pub async fn fetch(
    manifest: PathBuf,
    out: PathBuf,
    peers: Vec<PathBuf>,
    store_dir: PathBuf,
    stats_path: Option<PathBuf>,
) -> Result<()> {
    let m = Arc::new(load_manifest(&manifest)?);
    let size = m.files[0].size;
    let store = FsStore::load(&store_dir).await?;
    let ep = lab_endpoint("0.0.0.0:0".parse()?, vec![]).await?;
    let lookup = MemoryLookup::new();
    ep.address_lookup()?.add(lookup.clone());
    let mut ids = vec![];
    for p in &peers {
        let a = read_ticket(p)?;
        ids.push(a.id);
        lookup.add_endpoint_info(a);
    }
    let outf = Arc::new(OpenOptions::new().create(true).truncate(false).write(true).read(true).open(&out)?);
    outf.set_len(size)?;
    let dl = store.downloader(&ep);
    let t0 = Instant::now();
    let first = Arc::new(Mutex::new(None::<Instant>));
    let fetched = Arc::new(AtomicU64::new(0));
    let export_ns = Arc::new(AtomicU64::new(0));
    let mut set = JoinSet::new();
    let sem = Arc::new(tokio::sync::Semaphore::new(4 * ids.len()));
    for t in m.tiles.iter().cloned() {
        let (dl, store, ids, outf, first, fetched, export_ns, sem) = (
            dl.clone(), store.clone(), ids.clone(), outf.clone(), first.clone(),
            fetched.clone(), export_ns.clone(), sem.clone(),
        );
        set.spawn(async move {
            let _permit = sem.acquire_owned().await?;
            let hash = Hash::from_bytes(*t.hash()?.as_bytes());
            dl.download(GetRequest::blob(hash), Shuffled::new(ids)).await?;
            first.lock().unwrap().get_or_insert_with(Instant::now);
            let te = Instant::now();
            let bytes = store.blobs().get_bytes(hash).await?;
            // own handle per tile: positioned writes on Windows need &mut File
            let mut fh = outf.try_clone()?;
            positioned_io::WriteAt::write_all_at(&mut fh, t.offset, &bytes)?;
            export_ns.fetch_add(te.elapsed().as_nanos() as u64, Ordering::Relaxed);
            fetched.fetch_add(t.length, Ordering::Relaxed);
            anyhow::Ok(())
        });
    }
    let mut failed = 0;
    while let Some(r) = set.join_next().await {
        if let Err(e) | Ok(Err(e)) = r.map_err(anyhow::Error::from) {
            eprintln!("tile failed: {e:#}");
            failed += 1;
        }
    }
    let secs = t0.elapsed().as_secs_f64();
    let ok = failed == 0 && file_sha256(&out)? == m.files[0].sha256;
    let (cpu, rss) = proc_usage();
    let fb = fetched.load(Ordering::Relaxed);
    let st = FetchStats {
        variant: format!(
            "a-iroh-blobs (export into output file took {:.1}s of it)",
            export_ns.load(Ordering::Relaxed) as f64 / 1e9
        ),
        file_bytes: size,
        fetched_bytes: fb,
        seconds: secs,
        mbit_per_s: fb as f64 * 8.0 / secs / 1e6,
        first_verified_byte_ms: first.lock().unwrap().map(|f| (f - t0).as_millis()),
        sha256_ok: ok,
        cpu_seconds: cpu,
        peak_rss_mib: rss,
        peers: ids.iter().map(|i| PeerStats { peer: i.fmt_short().to_string(), ..Default::default() }).collect(),
        ..Default::default()
    };
    let j = serde_json::to_string_pretty(&st)?;
    println!("{j}");
    if let Some(p) = stats_path {
        std::fs::write(p, &j)?;
    }
    ep.close().await;
    if !ok {
        bail!("{failed} tiles failed or SHA-256 mismatch");
    }
    Ok(())
}
