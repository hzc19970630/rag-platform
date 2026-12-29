import { afterEach, describe, expect, it, vi } from "vitest";
import { randomUUID } from "./uuid";

const UUID_V4_RE = /^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$/i;

afterEach(() => {
  vi.unstubAllGlobals();
});

describe("randomUUID", () => {
  it("delegates to crypto.randomUUID when available", () => {
    const spy = vi.fn(() => "12345678-1234-4abc-8def-1234567890ab");
    vi.stubGlobal("crypto", { randomUUID: spy, getRandomValues: globalThis.crypto.getRandomValues.bind(globalThis.crypto) });
    expect(randomUUID()).toBe("12345678-1234-4abc-8def-1234567890ab");
    expect(spy).toHaveBeenCalledTimes(1);
  });

  it("falls back to crypto.getRandomValues when crypto.randomUUID is unavailable", () => {
    vi.stubGlobal("crypto", { getRandomValues: globalThis.crypto.getRandomValues.bind(globalThis.crypto) });
    const first = randomUUID();
    const second = randomUUID();
    expect(first).toMatch(UUID_V4_RE);
    expect(second).toMatch(UUID_V4_RE);
    expect(first).not.toBe(second);
  });

  it("still generates unique v4 UUID strings when Web Crypto is missing", () => {
    vi.stubGlobal("crypto", undefined);
    const first = randomUUID();
    const second = randomUUID();
    expect(first).toMatch(UUID_V4_RE);
    expect(second).toMatch(UUID_V4_RE);
    expect(first).not.toBe(second);
  });
});
