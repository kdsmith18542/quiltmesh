//! Transfer scheduling primitives: manifest-order priority, rarest-first tile
//! ordering, reciprocity peer weights, and priority upload slots.
use std::{
    collections::HashMap,
    sync::{
        Arc, Mutex,
        atomic::{AtomicUsize, Ordering},
    },
};

use tokio::sync::Notify;

use crate::TileDef;

/// Reciprocity scores from the daemon's local ledger, keyed by iroh endpoint
/// id (lowercase hex). Unknown peers have zero priority and still get service.
#[derive(Default)]
pub struct PriorityBook {
    inner: Mutex<HashMap<String, f64>>,
}

impl PriorityBook {
    pub fn new() -> Self {
        Self::default()
    }

    pub fn replace(&self, priorities: HashMap<String, f64>) {
        let clean = priorities
            .into_iter()
            .filter_map(|(id, score)| {
                if id.is_empty() || !score.is_finite() {
                    None
                } else {
                    Some((id.to_ascii_lowercase(), score.max(0.0)))
                }
            })
            .collect();
        *self.inner.lock().unwrap() = clean;
    }

    pub fn score(&self, endpoint_id: &str) -> f64 {
        self.inner
            .lock()
            .unwrap()
            .get(&endpoint_id.to_ascii_lowercase())
            .copied()
            .unwrap_or(0.0)
    }
}

/// UploadGate bounds concurrent seeding streams and serves waiting streams in
/// descending reciprocity priority order (FIFO within a priority).
pub struct UploadGate {
    inner: Mutex<GateState>,
    notify: Notify,
    max_active: usize,
    active: AtomicUsize,
}

struct GateState {
    seq: u64,
    waiters: Vec<Waiter>,
}

struct Waiter {
    seq: u64,
    priority: f64,
    tx: tokio::sync::oneshot::Sender<()>,
}

pub struct UploadPermit {
    gate: Arc<UploadGate>,
}

impl Drop for UploadPermit {
    fn drop(&mut self) {
        self.gate.release();
    }
}

impl UploadGate {
    pub fn new(max_active: usize) -> Self {
        UploadGate {
            inner: Mutex::new(GateState {
                seq: 0,
                waiters: Vec::new(),
            }),
            notify: Notify::new(),
            max_active: max_active.max(1),
            active: AtomicUsize::new(0),
        }
    }

    pub async fn acquire(self: &Arc<Self>, priority: f64) -> UploadPermit {
        let (tx, rx) = tokio::sync::oneshot::channel();
        {
            let mut st = self.inner.lock().unwrap();
            st.seq += 1;
            let seq = st.seq;
            st.waiters.push(Waiter {
                seq,
                priority: if priority.is_finite() {
                    priority.max(0.0)
                } else {
                    0.0
                },
                tx,
            });
        }
        self.grant();
        // The sender is only dropped after grant moves a slot, so recv cannot
        // fail unless the gate itself is dropped.
        let _ = rx.await;
        UploadPermit { gate: self.clone() }
    }

    fn grant(&self) {
        loop {
            let waiter = {
                let mut st = self.inner.lock().unwrap();
                if self.active.load(Ordering::Relaxed) >= self.max_active || st.waiters.is_empty() {
                    return;
                }
                let mut best = 0usize;
                for (i, w) in st.waiters.iter().enumerate().skip(1) {
                    let b = &st.waiters[best];
                    if w.priority > b.priority || (w.priority == b.priority && w.seq < b.seq) {
                        best = i;
                    }
                }
                self.active.fetch_add(1, Ordering::Relaxed);
                st.waiters.swap_remove(best)
            };
            let _ = waiter.tx.send(());
        }
    }

    fn release(&self) {
        let prev = self.active.fetch_sub(1, Ordering::Relaxed);
        if prev == 0 {
            self.active.store(0, Ordering::Relaxed);
            return;
        }
        self.grant();
        self.notify.notify_waiters();
    }
}

fn tile_priority(tile: &TileDef) -> u8 {
    if tile.role == "header" { 0 } else { 1 }
}

// scheduled_tiles keeps the default manifest-order priority (`header` first,
// all other tiles in the rest tier) with rarest-first between equal priorities.
#[cfg_attr(not(test), allow(dead_code))]
pub fn scheduled_tiles(tiles: &[TileDef], peer_haves: &[Vec<bool>]) -> Vec<usize> {
    scheduled_tiles_with_priorities(tiles, peer_haves, &[])
}

/// Returns tile indices in scheduling order: explicit plan priority first
/// (lower tier earlier), then rarest available tile, then manifest order.
/// A missing/empty plan slice falls back to header-first manifest defaults.
pub fn scheduled_tiles_with_priorities(
    tiles: &[TileDef],
    peer_haves: &[Vec<bool>],
    plan_priorities: &[u8],
) -> Vec<usize> {
    let rarity: Vec<usize> = tiles
        .iter()
        .enumerate()
        .map(|(ti, _)| {
            peer_haves
                .iter()
                .filter(|have| have.get(ti).copied().unwrap_or(false))
                .count()
        })
        .collect();
    let mut order: Vec<usize> = (0..tiles.len()).collect();
    order.sort_by_key(|&ti| {
        let priority = plan_priorities
            .get(ti)
            .copied()
            .unwrap_or_else(|| tile_priority(&tiles[ti]));
        (priority, rarity[ti], ti)
    });
    order
}

/// Plans piece indices per peer. Pieces are visited in scheduling order and
/// assigned to an eligible peer by weighted least-loaded ratio, where a
/// peer's weight is `1 + clamp(reciprocity_score, 0, 3)`. Ties prefer higher
/// reciprocity, then the peer's manifest-order index. Peers lacking a tile
/// (or tiles with no holders) are skipped rather than failed.
pub fn plan_peer_queues(
    tiles: &[TileDef],
    peer_haves: &[Vec<bool>],
    peer_priorities: &[f64],
    tile_priorities: &[u8],
    piece_counts: &[usize],
) -> Vec<Vec<usize>> {
    let peer_count = peer_haves.len();
    let mut queues = vec![Vec::new(); peer_count];
    if peer_count == 0 {
        return queues;
    }
    let mut offsets = Vec::with_capacity(tiles.len());
    let mut next_piece = 0usize;
    for count in piece_counts {
        offsets.push(next_piece);
        next_piece += *count;
    }
    let weights: Vec<f64> = (0..peer_count)
        .map(|p| {
            let score = peer_priorities.get(p).copied().unwrap_or(0.0);
            1.0 + if score.is_finite() {
                score.clamp(0.0, 3.0)
            } else {
                0.0
            }
        })
        .collect();
    let mut loads = vec![0.0f64; peer_count];
    for ti in scheduled_tiles_with_priorities(tiles, peer_haves, tile_priorities) {
        let eligible: Vec<usize> = (0..peer_count)
            .filter(|&p| peer_haves[p].get(ti).copied().unwrap_or(false))
            .collect();
        if eligible.is_empty() {
            continue;
        }
        for pi in 0..piece_counts.get(ti).copied().unwrap_or(0) {
            let mut best = eligible[0];
            let mut best_ratio = loads[best] / weights[best];
            for &p in eligible.iter().skip(1) {
                let ratio = loads[p] / weights[p];
                let better = ratio < best_ratio - 1e-12
                    || ((ratio - best_ratio).abs() <= 1e-12
                        && (peer_priorities.get(p).copied().unwrap_or(0.0)
                            > peer_priorities.get(best).copied().unwrap_or(0.0)));
                if better {
                    best = p;
                    best_ratio = ratio;
                }
            }
            queues[best].push(offsets[ti] + pi);
            loads[best] += 1.0;
        }
    }
    queues
}

#[cfg(test)]
mod tests {
    use super::*;

    fn tile(role: &str) -> TileDef {
        TileDef {
            id: format!("tile:{}", "00".repeat(32)),
            offset: 0,
            length: 1024,
            role: role.to_string(),
        }
    }

    #[test]
    fn priority_book_normalizes_scores_and_ignores_invalid() {
        let book = PriorityBook::new();
        book.replace(HashMap::from([
            ("AABB".to_string(), 2.5),
            ("neg".to_string(), -4.0),
            ("nan".to_string(), f64::NAN),
        ]));
        assert_eq!(book.score("aabb"), 2.5);
        assert_eq!(book.score("neg"), 0.0);
        assert_eq!(book.score("nan"), 0.0);
        assert_eq!(book.score("unknown"), 0.0);
    }

    #[test]
    fn header_priority_then_rarest_first_and_manifest_tiebreak() {
        let tiles = vec![
            tile("header"),
            tile("layer/0"),
            tile("layer/1"),
            tile("layer/2"),
            tile("layer/3"),
        ];
        // Each header/tile1/tile4 has 2 holders; tiles 2 and 3 have 1.
        let haves = vec![
            vec![true, true, true, false, true],
            vec![true, true, false, true, true],
        ];
        assert_eq!(scheduled_tiles(&tiles, &haves), vec![0, 2, 3, 1, 4]);
    }

    #[test]
    fn plan_priority_overrides_rarest_first_within_tier() {
        let tiles = vec![
            tile("header"),
            tile("layer/0"),
            tile("layer/1"),
            tile("layer/2"),
            tile("layer/3"),
        ];
        let haves = vec![
            vec![true, true, true, false, true],
            vec![true, true, false, true, true],
        ];
        // Tiers: header=0, layer/2=draft/1, layer/3=needed/2, rest=3.
        // Within tier 3 rarest-first still orders layer/1 before layer/0.
        let plan = [0u8, 3, 3, 1, 2];
        assert_eq!(
            scheduled_tiles_with_priorities(&tiles, &haves, &plan),
            vec![0, 3, 4, 2, 1]
        );
    }

    #[test]
    fn recipient_priority_gets_more_pieces_but_zero_priority_still_served() {
        let tiles = vec![tile("header"), tile("layer/0")];
        let haves = vec![vec![true, true], vec![true, true]];
        let prior = vec![3.0, 0.0];
        let counts = vec![0, 16];
        let queues = plan_peer_queues(&tiles, &haves, &prior, &[], &counts);
        assert!(queues[0].len() > queues[1].len());
        assert!(
            queues[1].len() >= 2,
            "zero-priority peer still gets fair share"
        );
        assert_eq!(queues[0].len() + queues[1].len(), 16);
    }

    #[test]
    fn planner_skips_tiles_the_peer_lacks_and_unheld_tiles() {
        let tiles = vec![tile("header"), tile("layer/0"), tile("layer/1")];
        let haves = vec![vec![true, true, false], vec![false, true, false]];
        let queues = plan_peer_queues(&tiles, &haves, &[0.0, 0.0], &[], &[1, 2, 3]);
        // Header piece 0 only peer0; tile1 pieces 1,2 shared; tile2 pieces 3..5 unheld.
        assert!(queues[0].contains(&0));
        assert!(!queues[0].contains(&3) && !queues[1].contains(&3));
        assert_eq!(queues.iter().map(Vec::len).sum::<usize>(), 3);
    }

    #[tokio::test]
    async fn upload_gate_prioritizes_higher_reciprocity_waiters() {
        let gate = Arc::new(UploadGate::new(1));
        let held = gate.acquire(0.0).await;
        let acquired = Arc::new(Mutex::new(Vec::new()));
        let spawn = |prio: f64,
                     name: &'static str,
                     gate: Arc<UploadGate>,
                     acquired: Arc<Mutex<Vec<&'static str>>>| {
            tokio::spawn(async move {
                let _permit = gate.acquire(prio).await;
                acquired.lock().unwrap().push(name);
                tokio::time::sleep(std::time::Duration::from_millis(10)).await;
            })
        };
        let low = spawn(0.0, "low", gate.clone(), acquired.clone());
        tokio::time::sleep(std::time::Duration::from_millis(20)).await;
        let high = spawn(3.0, "high", gate.clone(), acquired.clone());
        tokio::time::sleep(std::time::Duration::from_millis(20)).await;
        drop(held);
        high.await.unwrap();
        low.await.unwrap();
        let got = acquired.lock().unwrap().clone();
        assert_eq!(got, vec!["high", "low"]);
    }
}
