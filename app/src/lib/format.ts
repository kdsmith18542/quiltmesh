export function formatBytes(bytes: number): string {
  if (bytes >= 1_000_000_000) return `${(bytes / 1_000_000_000).toFixed(2)} GB`;
  if (bytes >= 1_000_000) return `${Math.round(bytes / 1_000_000)} MB`;
  if (bytes >= 1_000) return `${Math.round(bytes / 1_000)} KB`;
  return `${bytes} B`;
}

export function formatSpeed(mbps: number): string {
  if (mbps >= 100) return `${Math.round(mbps)} Mbit/s`;
  return `${mbps.toFixed(1)} Mbit/s`;
}

export function etaSeconds(sizeBytes: number, speedMbps: number): number {
  if (speedMbps <= 0) return 0;
  return Math.round((sizeBytes * 8) / (speedMbps * 1_000_000));
}

export function formatEta(seconds: number): string {
  if (seconds <= 0) return '—';
  if (seconds < 60) return `${Math.ceil(seconds)}s`;
  const minutes = Math.floor(seconds / 60);
  const rest = Math.ceil(seconds % 60);
  if (minutes >= 60) return `${Math.floor(minutes / 60)}h ${minutes % 60}m`;
  return `${minutes}m ${rest}s`;
}
