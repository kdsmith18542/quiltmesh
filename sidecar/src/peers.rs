//! Peer exchange (`peers` message, SPEC §8): manifest-scoped, capped at 20
//! peer endpoint tickets. The directory is metadata only and memory-only.
use std::{
    collections::{HashMap, VecDeque},
    sync::Mutex,
};

use anyhow::{Context, Result, anyhow, bail};
use iroh::{EndpointAddr, EndpointId, endpoint::Connection};

pub const MAX_EXCHANGED_PEERS: usize = 20;
pub const TAG_TILE: u8 = 1;
pub const TAG_PEERS: u8 = 2;
pub const TAG_HAVE: u8 = 3;
pub const TAG_OUTBOARD: u8 = 4;
const MAX_MAN_BYTES: usize = 256;
const MAX_ADDR_BYTES: usize = 4096;
const MAX_MANIFESTS: usize = 256;
pub const MAX_HAVE_TILES: usize = 4096;
pub const MAX_OUTBOARD_BYTES: usize = 2 << 20;
pub const MAX_REQUEST_BYTES: usize = MAX_MAN_BYTES + MAX_ADDR_BYTES + 4;
pub const MAX_RESPONSE_BYTES: usize = 1 + 2 + MAX_EXCHANGED_PEERS * (2 + MAX_ADDR_BYTES);
pub const MAX_HAVE_REQUEST_BYTES: usize = 4 + MAX_MAN_BYTES + MAX_HAVE_TILES * 32;
pub const MAX_HAVE_RESPONSE_BYTES: usize = 1 + (MAX_HAVE_TILES + 7) / 8;

/// PeerBook keeps up to 20 known endpoint tickets per manifest digest, across
/// at most 256 manifests. New peers evict the oldest entry; updates for an
/// existing node id replace its ticket without changing the count.
pub struct PeerBook {
    inner: Mutex<HashMap<String, VecDeque<EndpointAddr>>>,
}

impl Default for PeerBook {
    fn default() -> Self {
        Self::new()
    }
}

impl PeerBook {
    pub fn new() -> Self {
        PeerBook {
            inner: Mutex::new(HashMap::new()),
        }
    }

    pub fn record(&self, man: &str, peer: EndpointAddr) -> bool {
        if man.is_empty() || man.len() > MAX_MAN_BYTES {
            return false;
        }
        let mut map = self.inner.lock().unwrap();
        if !map.contains_key(man) && map.len() >= MAX_MANIFESTS {
            return false;
        }
        let peers = map.entry(man.to_string()).or_default();
        if let Some(pos) = peers.iter().position(|p| p.id == peer.id) {
            peers.remove(pos);
        }
        peers.push_back(peer);
        while peers.len() > MAX_EXCHANGED_PEERS {
            peers.pop_front();
        }
        true
    }

    pub fn list(&self, man: &str, exclude: &[EndpointId]) -> Vec<EndpointAddr> {
        let map = self.inner.lock().unwrap();
        let Some(peers) = map.get(man) else {
            return Vec::new();
        };
        peers
            .iter()
            .filter(|p| !exclude.contains(&p.id))
            .take(MAX_EXCHANGED_PEERS)
            .cloned()
            .collect()
    }
}

fn take_u16(buf: &[u8], at: &mut usize) -> Result<usize> {
    if *at + 2 > buf.len() {
        bail!("short peer frame");
    }
    let n = u16::from_be_bytes([buf[*at], buf[*at + 1]]) as usize;
    *at += 2;
    Ok(n)
}

/// Builds the body of a peers request (after the one-byte message tag).
pub fn encode_peers_request_body(man: &str, own: Option<&EndpointAddr>) -> Result<Vec<u8>> {
    let man = man.as_bytes();
    if man.is_empty() || man.len() > MAX_MAN_BYTES {
        bail!("bad manifest digest");
    }
    let own = match own {
        Some(addr) => serde_json::to_vec(addr)?,
        None => Vec::new(),
    };
    if own.len() > MAX_ADDR_BYTES {
        bail!("peer address too large");
    }
    let mut out = Vec::with_capacity(4 + man.len() + own.len());
    out.extend_from_slice(&(man.len() as u16).to_be_bytes());
    out.extend_from_slice(man);
    out.extend_from_slice(&(own.len() as u16).to_be_bytes());
    out.extend_from_slice(&own);
    Ok(out)
}

pub fn parse_peers_request_body(buf: &[u8]) -> Result<(String, Option<EndpointAddr>)> {
    let mut at = 0usize;
    let man_len = take_u16(buf, &mut at)?;
    if man_len == 0 || man_len > MAX_MAN_BYTES || at + man_len > buf.len() {
        bail!("bad manifest digest");
    }
    let man = std::str::from_utf8(&buf[at..at + man_len])
        .context("manifest digest is not UTF-8")?
        .to_string();
    at += man_len;
    let addr_len = take_u16(buf, &mut at)?;
    if addr_len > MAX_ADDR_BYTES || at + addr_len != buf.len() {
        bail!("bad peer address frame");
    }
    let own = if addr_len == 0 {
        None
    } else {
        Some(serde_json::from_slice::<EndpointAddr>(
            &buf[at..at + addr_len],
        )?)
    };
    Ok((man, own))
}

pub fn encode_peers_response(peers: &[EndpointAddr]) -> Result<Vec<u8>> {
    let peers = &peers[..peers.len().min(MAX_EXCHANGED_PEERS)];
    let mut out = Vec::new();
    out.push(0u8); // status ok
    out.extend_from_slice(&(peers.len() as u16).to_be_bytes());
    for peer in peers {
        let raw = serde_json::to_vec(peer)?;
        if raw.is_empty() || raw.len() > MAX_ADDR_BYTES {
            bail!("peer address too large");
        }
        out.extend_from_slice(&(raw.len() as u16).to_be_bytes());
        out.extend_from_slice(&raw);
    }
    Ok(out)
}

pub fn decode_peers_response(buf: &[u8]) -> Result<Vec<EndpointAddr>> {
    if buf.is_empty() || buf[0] != 0 {
        bail!("peer refused peers request");
    }
    let mut at = 1usize;
    let count = take_u16(buf, &mut at)?;
    if count > MAX_EXCHANGED_PEERS {
        bail!("too many exchanged peers");
    }
    let mut out = Vec::with_capacity(count);
    for _ in 0..count {
        let len = take_u16(buf, &mut at)?;
        if len == 0 || len > MAX_ADDR_BYTES || at + len > buf.len() {
            bail!("bad peer entry length");
        }
        out.push(serde_json::from_slice::<EndpointAddr>(&buf[at..at + len])?);
        at += len;
    }
    if at != buf.len() {
        bail!("trailing peer response bytes");
    }
    Ok(out)
}

pub fn encode_have_request_body(man: &str, roots: &[[u8; 32]]) -> Result<Vec<u8>> {
    let man = man.as_bytes();
    if man.is_empty() || man.len() > MAX_MAN_BYTES {
        bail!("bad manifest digest");
    }
    if roots.len() > MAX_HAVE_TILES {
        bail!("too many have tiles");
    }
    let mut out = Vec::with_capacity(4 + man.len() + roots.len() * 32);
    out.extend_from_slice(&(man.len() as u16).to_be_bytes());
    out.extend_from_slice(man);
    out.extend_from_slice(&(roots.len() as u16).to_be_bytes());
    for root in roots {
        out.extend_from_slice(root);
    }
    Ok(out)
}

pub fn parse_have_request_body(buf: &[u8]) -> Result<(String, Vec<[u8; 32]>)> {
    let mut at = 0usize;
    let man_len = take_u16(buf, &mut at)?;
    if man_len == 0 || man_len > MAX_MAN_BYTES || at + man_len > buf.len() {
        bail!("bad manifest digest");
    }
    let man = std::str::from_utf8(&buf[at..at + man_len])
        .context("manifest digest is not UTF-8")?
        .to_string();
    at += man_len;
    let count = take_u16(buf, &mut at)?;
    if count > MAX_HAVE_TILES || at + count * 32 != buf.len() {
        bail!("bad have tile list");
    }
    let mut roots = Vec::with_capacity(count);
    for _ in 0..count {
        let mut root = [0u8; 32];
        root.copy_from_slice(&buf[at..at + 32]);
        at += 32;
        roots.push(root);
    }
    Ok((man, roots))
}

pub fn encode_have_response(have: &[bool]) -> Vec<u8> {
    let count = have.len().min(MAX_HAVE_TILES);
    let mut out = vec![0u8; 1 + (count + 7) / 8];
    for (i, &ok) in have.iter().take(count).enumerate() {
        if ok {
            out[1 + i / 8] |= 1 << (i % 8);
        }
    }
    out
}

pub fn decode_have_response(buf: &[u8], count: usize) -> Result<Vec<bool>> {
    if count > MAX_HAVE_TILES || buf.is_empty() || buf[0] != 0 {
        bail!("peer refused have request");
    }
    let need = 1 + (count + 7) / 8;
    if buf.len() != need {
        bail!("bad have response length");
    }
    Ok((0..count)
        .map(|i| (buf[1 + i / 8] & (1 << (i % 8))) != 0)
        .collect())
}

pub fn parse_tile_root(tile_id: &str) -> Result<[u8; 32]> {
    let hex = tile_id
        .strip_prefix("tile:")
        .ok_or_else(|| anyhow!("bad tile id prefix"))?;
    if hex.len() != 64 {
        bail!("bad tile id length");
    }
    let bytes = hex.as_bytes();
    let mut out = [0u8; 32];
    for (i, pair) in bytes.chunks_exact(2).enumerate() {
        let hi = (pair[0] as char)
            .to_digit(16)
            .ok_or_else(|| anyhow!("bad hex"))?;
        let lo = (pair[1] as char)
            .to_digit(16)
            .ok_or_else(|| anyhow!("bad hex"))?;
        out[i] = ((hi << 4) | lo) as u8;
    }
    Ok(out)
}

pub fn encode_outboard_for<O: bao_tree::io::sync::Outboard>(outboard: &O) -> Result<Vec<u8>> {
    let tree = outboard.tree();
    let all = bao_tree::ChunkRanges::all();
    let ranges = all.as_ref();
    let mut out = Vec::new();
    out.extend_from_slice(&tree.size().to_le_bytes());
    for item in tree.ranges_pre_order_chunks_iter_ref(ranges, 0) {
        if let bao_tree::iter::BaoChunk::Parent { node, .. } = item {
            let (l, r) = outboard
                .load(node)?
                .ok_or_else(|| anyhow!("outboard missing parent node"))?;
            out.extend_from_slice(l.as_bytes());
            out.extend_from_slice(r.as_bytes());
            if out.len() > MAX_OUTBOARD_BYTES {
                bail!("outboard too large");
            }
        }
    }
    Ok(out)
}

pub async fn request_outboard(conn: &Connection, root: &[u8; 32]) -> Result<Vec<u8>> {
    let (mut send, mut recv) = conn.open_bi().await?;
    send.write_all(&[TAG_OUTBOARD]).await?;
    send.write_all(root).await?;
    send.finish()?;
    let raw = recv.read_to_end(MAX_OUTBOARD_BYTES + 1).await?;
    if raw.is_empty() || raw[0] != 0 {
        bail!("peer refused outboard request");
    }
    if raw.len() - 1 > MAX_OUTBOARD_BYTES {
        bail!("outboard response too large");
    }
    Ok(raw[1..].to_vec())
}

pub async fn request_have(conn: &Connection, man: &str, roots: &[[u8; 32]]) -> Result<Vec<bool>> {
    let mut out = Vec::with_capacity(roots.len());
    for chunk in roots.chunks(MAX_HAVE_TILES) {
        let body = encode_have_request_body(man, chunk)?;
        let (mut send, mut recv) = conn.open_bi().await?;
        send.write_all(&[TAG_HAVE]).await?;
        send.write_all(&body).await?;
        send.finish()?;
        let raw = recv.read_to_end(MAX_HAVE_RESPONSE_BYTES).await?;
        out.extend(decode_have_response(&raw, chunk.len())?);
    }
    Ok(out)
}

pub async fn request_peers(
    conn: &Connection,
    man: &str,
    own: Option<&EndpointAddr>,
) -> Result<Vec<EndpointAddr>> {
    if man.is_empty() {
        bail!("missing manifest digest");
    }
    let body = encode_peers_request_body(man, own)?;
    let (mut send, mut recv) = conn.open_bi().await?;
    send.write_all(&[TAG_PEERS]).await?;
    send.write_all(&body).await?;
    send.finish()?;
    let raw = recv.read_to_end(MAX_RESPONSE_BYTES).await?;
    decode_peers_response(&raw)
}

/// Handles one incoming peers request body after the tag byte. The response
/// records the requester's ticket when supplied, then returns up to 20 other
/// known peers for the manifest.
pub async fn handle_peers_request(
    send: &mut iroh::endpoint::SendStream,
    book: &PeerBook,
    body: &[u8],
    own_id: EndpointId,
    remote_id: EndpointId,
) -> Result<()> {
    let (man, own) = parse_peers_request_body(body)?;
    if let Some(addr) = own {
        // A peer may only register its own ticket, bound to the
        // authenticated connection identity.
        if addr.id != remote_id {
            bail!("peer ticket does not match connection");
        }
        book.record(&man, addr);
    }
    let peers = book.list(&man, &[own_id, remote_id]);
    let body = encode_peers_response(&peers)?;
    send.write_all(&body).await?;
    send.finish()?;
    Ok(())
}

#[cfg(test)]
mod tests {
    use super::*;
    use iroh::SecretKey;

    fn addr(i: u8) -> EndpointAddr {
        let mut raw = [0u8; 32];
        raw[0] = i;
        raw[31] = i.wrapping_mul(7).wrapping_add(1);
        let key = SecretKey::from_bytes(&raw);
        EndpointAddr::new(key.public())
    }

    #[test]
    fn peer_book_caps_at_twenty_and_dedupes_by_id() {
        let book = PeerBook::new();
        for i in 0..25u8 {
            assert!(book.record("man:test", addr(i)));
        }
        let listed = book.list("man:test", &[]);
        assert_eq!(listed.len(), MAX_EXCHANGED_PEERS);
        assert!(!listed.iter().any(|p| p.id == addr(0).id));
        assert!(listed.iter().any(|p| p.id == addr(24).id));

        // Re-record an existing id: no duplicate, still capped.
        assert!(book.record("man:test", addr(24)));
        let listed = book.list("man:test", &[]);
        assert_eq!(listed.len(), MAX_EXCHANGED_PEERS);
        assert_eq!(listed.iter().filter(|p| p.id == addr(24).id).count(), 1);
    }

    #[test]
    fn peer_book_excludes_requesting_and_own_ids() {
        let book = PeerBook::new();
        for i in 0..4u8 {
            assert!(book.record("man:a", addr(i)));
        }
        let listed = book.list("man:a", &[addr(0).id, addr(1).id]);
        assert_eq!(listed.len(), 2);
        assert!(
            !listed
                .iter()
                .any(|p| p.id == addr(0).id || p.id == addr(1).id)
        );
        assert_eq!(book.list("man:b", &[]).len(), 0);
    }

    #[test]
    fn peers_request_response_roundtrip_is_capped() {
        let own = addr(99);
        let body = encode_peers_request_body("man:test", Some(&own)).unwrap();
        let (man, parsed) = parse_peers_request_body(&body).unwrap();
        assert_eq!(man, "man:test");
        assert_eq!(parsed.unwrap().id, own.id);

        let peers: Vec<_> = (0..30u8).map(addr).collect();
        let raw = encode_peers_response(&peers).unwrap();
        let decoded = decode_peers_response(&raw).unwrap();
        assert_eq!(decoded.len(), MAX_EXCHANGED_PEERS);
        assert_eq!(decoded[0].id, peers[0].id);
        assert_eq!(decoded[19].id, peers[19].id);
    }

    #[test]
    fn rejecting_malformed_and_oversized_peer_frames() {
        assert!(parse_peers_request_body(&[]).is_err());
        assert!(parse_peers_request_body(&[0, 0, 0, 0]).is_err());
        assert!(decode_peers_response(&[1, 0, 0]).is_err());
        assert!(decode_peers_response(&[0, 0, 21]).is_err());
    }

    #[test]
    fn outboard_matches_go_bao_golden_vector() {
        // Expected bytes from lukechampine.com/blake3/bao EncodeBuf(data, 4, true)
        // for data[i] = i*31+7 (50000 bytes), independently checked by Go tests.
        let mut data = vec![0u8; 50000];
        for (i, b) in data.iter_mut().enumerate() {
            *b = (i as u8).wrapping_mul(31).wrapping_add(7);
        }
        let ob = bao_tree::io::outboard::PostOrderMemOutboard::create(
            &data,
            bao_tree::BlockSize::from_chunk_log(4),
        );
        let got = encode_outboard_for(&ob).unwrap();
        let want_hex = "50c30000000000005c239e0db32e6217fe181df5966f858d08047ccd865fa39b1e0eda171c7b894547892d572ca77059d24e73e6c77e2d68c1f0958c31c5d4214073a0d5cc3a9f353567e4d2d9739de1ed1ed4fd89d7497eaabf1a38fd3850cd864ed96b5b6e28d894a6ebb65966951a45d18a8c7e1046b9b6d76f2fbd21b58eadb19ad49783404ab7723e44131372c3df37287ad9a4fed33226560d9b2628e028cf03a33598967642575c6981d9d8357756ae761ecc98758fa0d6693043f10243cd8920b97f9941";
        let mut want = Vec::with_capacity(want_hex.len() / 2);
        let hb = want_hex.as_bytes();
        for pair in hb.chunks_exact(2) {
            let hi = (pair[0] as char).to_digit(16).unwrap() as u8;
            let lo = (pair[1] as char).to_digit(16).unwrap() as u8;
            want.push((hi << 4) | lo);
        }
        assert_eq!(got, want);
    }

    #[test]
    fn have_request_and_bitset_response_roundtrip() {
        let roots: Vec<[u8; 32]> = (0..19u8)
            .map(|i| {
                let mut r = [0u8; 32];
                r[0] = i;
                r[31] = 7;
                r
            })
            .collect();
        let body = encode_have_request_body("man:test", &roots).unwrap();
        let (man, parsed) = parse_have_request_body(&body).unwrap();
        assert_eq!(man, "man:test");
        assert_eq!(parsed.len(), 19);
        let have: Vec<bool> = (0..19).map(|i| i % 3 == 0).collect();
        let raw = encode_have_response(&have);
        assert_eq!(decode_have_response(&raw, 19).unwrap(), have);
        assert!(decode_have_response(&raw, 25).is_err());
        assert!(parse_have_request_body(&body[..body.len() - 1]).is_err());
    }
}
