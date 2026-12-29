let fallbackSequence = 0;

/**
 * Generates an RFC 4122 v4 UUID. Uses Web Crypto's randomUUID in secure
 * contexts and falls back to getRandomValues on plain-HTTP LAN origins where
 * crypto.randomUUID is omitted by the browser.
 *
 * @remarks Strictly for client-side correlation, UI keys, and idempotency keys;
 * never use for cryptographic secrets, session tokens, or authorization.
 */
export function randomUUID(): string {
  const webCrypto = globalThis.crypto;
  if (typeof webCrypto?.randomUUID === "function") {
    return webCrypto.randomUUID();
  }
  if (typeof webCrypto?.getRandomValues === "function") {
    const bytes = new Uint8Array(16);
    webCrypto.getRandomValues(bytes);
    bytes[6] = (bytes[6] & 0x0f) | 0x40;
    bytes[8] = (bytes[8] & 0x3f) | 0x80;
    const hex = Array.from(bytes, (b) => b.toString(16).padStart(2, "0"));
    return `${hex.slice(0, 4).join("")}-${hex.slice(4, 6).join("")}-${hex.slice(6, 8).join("")}-${hex.slice(8, 10).join("")}-${hex.slice(10, 16).join("")}`;
  }
  fallbackSequence = (fallbackSequence + 1) & 0xfff;
  const stamp = Date.now().toString(16).padStart(12, "0");
  const seq = fallbackSequence.toString(16).padStart(3, "0");
  const randA = Math.floor(Math.random() * 0x3fff)
    .toString(16)
    .padStart(4, "0");
  const randB = Math.floor(Math.random() * 0xffffffff)
    .toString(16)
    .padStart(8, "0");
  const variant = (0x8000 | parseInt(randA, 16)).toString(16).padStart(4, "0");
  return `${stamp.slice(0, 8)}-${stamp.slice(8, 12)}-4${seq}-${variant}-${randB}${Math.floor(Math.random() * 0xffff)
    .toString(16)
    .padStart(4, "0")}`;
}
