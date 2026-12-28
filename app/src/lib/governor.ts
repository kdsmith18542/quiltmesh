import { DaemonError, isTauriRuntime, type ApiDonationSettings, type ApiGovernorEnvelope } from './daemon';

/** True when a UI settings change would enable Shared work or raise a cap. */
export function requiresNativeApproval(current: ApiDonationSettings, next: ApiDonationSettings): boolean {
  if (!current.sharedMode && next.sharedMode) return true;
  if (!current.seeding && next.seeding) return true;
  if (next.storageCache && !current.storageCache) return true;
  if (next.cpu && !current.cpu) return true;
  if (next.gpu && !current.gpu) return true;
  if ((next.sharePct ?? 0) > (current.sharePct ?? 0)) return true;
  if (next.uploadCapPct > current.uploadCapPct) return true;
  if (next.downCapPct > current.downCapPct) return true;
  if ((next.uploadCapBytes ?? 0) > (current.uploadCapBytes ?? 0)) return true;
  if (next.diskCapGb > current.diskCapGb) return true;
  if (current.idleOnly && !next.idleOnly) return true;
  return false;
}

/** Measured machine totals, so the share is not held back by old byte limits. */
export interface MachineTotals {
  ramBytes?: number;
  vramBytes?: number;
}

/** Build the full governor envelope corresponding to a legacy settings view. */
export function envelopeForSettings(
  env: ApiGovernorEnvelope,
  next: ApiDonationSettings,
  machine?: MachineTotals,
): ApiGovernorEnvelope {
  const out = JSON.parse(JSON.stringify(env)) as ApiGovernorEnvelope;
  out.v = 0;
  out.sharedMode = next.sharedMode;
  out.resources.network.enabled = next.seeding;
  // Sharing downloads is its own switch in both modes (06 #47).
  out.shareDownloads = next.seeding;
  out.resources.network.upPct = next.uploadCapPct;
  out.resources.network.downPct = next.downCapPct;
  if (next.uploadCapBytes) out.resources.uploadBytesMonth = next.uploadCapBytes;
  out.resources.disk.enabled = next.sharedMode && next.storageCache;
  out.resources.disk.maxBytes = next.diskCapGb > 0 ? next.diskCapGb * 1024 ** 3 : 1;
  out.resources.cpu.enabled = next.sharedMode && next.cpu;
  out.resources.gpu.enabled = next.sharedMode && next.gpu;
  out.resources.ram.enabled = next.sharedMode && (next.cpu || next.gpu);
  if (!out.operator) {
    // The donation slider (06 #60): CPU/GPU duty follow the share, and the
    // byte limits rise to the share of the measured machine so the share,
    // not a leftover default, decides. The governor applies the lower of the two.
    const share = Math.max(0, Math.min(100, Math.round(next.sharePct ?? 0)));
    out.sharePct = share;
    out.resources.cpu.dutyPct = share;
    out.resources.gpu.dutyPct = share;
    const ram = Math.floor(((machine?.ramBytes ?? 0) * share) / 100);
    const vram = Math.floor(((machine?.vramBytes ?? 0) * share) / 100);
    if (ram > out.resources.ram.maxBytes) out.resources.ram.maxBytes = ram;
    if (vram > out.resources.gpu.vramBytes) out.resources.gpu.vramBytes = vram;
  }
  out.guards.idleOnly = next.idleOnly;
  // "Always" also lifts the pause on keyboard or mouse input (06 #62).
  if (!out.operator) out.guards.foregroundEvict = next.idleOnly;
  return out;
}

/**
 * Show an OS-native confirmation dialog in the Tauri shell and, only if the
 * user approves, call the daemon's token-gated native approval endpoint.
 * A web page/injected UI cannot call this without the native shell.
 */
export async function requestNativeGovernorApproval(
  envelope: ApiGovernorEnvelope,
): Promise<ApiGovernorEnvelope> {
  if (!isTauriRuntime()) {
    throw new DaemonError(
      'This change needs your approval in the Quiltmesh desktop app.',
      403,
    );
  }
  try {
    const { invoke } = await import('@tauri-apps/api/core');
    return await invoke<ApiGovernorEnvelope>('approve_governor_envelope', { envelope });
  } catch (err) {
    const raw = typeof err === 'string' ? err : err instanceof Error ? err.message : 'native approval failed';
    if (raw.toLowerCase().includes('cancel')) {
      throw new DaemonError('Cancelled. Nothing was changed.', 403);
    }
    throw new DaemonError(`Your sharing settings could not be changed: ${raw}`, 403);
  }
}
