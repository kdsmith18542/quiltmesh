// Anonymous per-session rate bucket for public request and abuse reports.
// Kept in memory only (not localStorage/IndexedDB/cookies) and never linked to
// a device key, model usage or chat history. Reloading the app rotates it.
let cachedBucket: string | null = null;

const ALPHABET = 'ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_';

function base64Url(bytes: Uint8Array): string {
  let out = '';
  let i = 0;
  while (i < bytes.length) {
    const b0 = bytes[i++];
    const b1 = i < bytes.length ? bytes[i++] : undefined;
    const b2 = i < bytes.length ? bytes[i++] : undefined;
    out += ALPHABET[b0 >> 2];
    out += ALPHABET[((b0 & 3) << 4) | ((b1 ?? 0) >> 4)];
    if (b1 !== undefined) out += ALPHABET[((b1 & 15) << 2) | ((b2 ?? 0) >> 6)];
    if (b2 !== undefined) out += ALPHABET[b2 & 63];
  }
  return out;
}

export function anonymousBucket(): string {
  if (cachedBucket) return cachedBucket;
  const bytes = new Uint8Array(32);
  if (typeof globalThis.crypto?.getRandomValues === 'function') {
    globalThis.crypto.getRandomValues(bytes);
  } else {
    for (let i = 0; i < bytes.length; i += 1) bytes[i] = Math.floor(Math.random() * 256);
  }
  cachedBucket = base64Url(bytes);
  return cachedBucket;
}

export function resetAnonymousBucketForTest(): void {
  cachedBucket = null;
}
