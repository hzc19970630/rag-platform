import { describe, expect, it } from "vitest";
import { computeRemainingTableHeight } from "./useRemainingTableHeight";

describe("computeRemainingTableHeight", () => {
  it("returns undefined below the desktop breakpoint so mobile pages scroll as one flow", () => {
    expect(computeRemainingTableHeight({
      viewportWidth: 375,
      viewportHeight: 812,
      scrollY: 0,
      bodyTop: 320,
      hostTop: 280,
      headerHeight: 40,
      paginationHeight: 0,
      cardBottomPadding: 16,
      appBottomPadding: 24,
    })).toBeUndefined();

    expect(computeRemainingTableHeight({
      viewportWidth: 768,
      viewportHeight: 1024,
      scrollY: 0,
      bodyTop: 340,
      hostTop: 300,
      headerHeight: 40,
      paginationHeight: 0,
      cardBottomPadding: 24,
      appBottomPadding: 24,
    })).toBeUndefined();
  });

  it("fills remaining desktop height when content overflows and omits scroll.y when it fits", () => {
    expect(computeRemainingTableHeight({
      viewportWidth: 1440,
      viewportHeight: 900,
      scrollY: 0,
      bodyTop: 349,
      hostTop: 300,
      headerHeight: 49,
      paginationHeight: 0,
      cardBottomPadding: 24,
      appBottomPadding: 24,
      contentHeight: 1200,
    })).toBe(499);

    expect(computeRemainingTableHeight({
      viewportWidth: 1920,
      viewportHeight: 1080,
      scrollY: 0,
      bodyTop: 349,
      hostTop: 300,
      headerHeight: 49,
      paginationHeight: 0,
      cardBottomPadding: 24,
      appBottomPadding: 24,
      contentHeight: 1200,
    })).toBe(679);

    expect(computeRemainingTableHeight({
      viewportWidth: 1440,
      viewportHeight: 900,
      scrollY: 0,
      bodyTop: 349,
      hostTop: 300,
      headerHeight: 49,
      paginationHeight: 0,
      cardBottomPadding: 24,
      appBottomPadding: 24,
      contentHeight: 240,
    })).toBeUndefined();
  });

  it("subtracts pagination height and compensates for current scroll offset", () => {
    expect(computeRemainingTableHeight({
      viewportWidth: 1440,
      viewportHeight: 900,
      scrollY: 40,
      bodyTop: 487,
      hostTop: 440,
      headerHeight: 47,
      paginationHeight: 57,
      cardBottomPadding: 24,
      appBottomPadding: 24,
      contentHeight: 900,
    })).toBe(264);
  });

  it("falls back to hostTop + headerHeight and honors minHeight on short screens", () => {
    expect(computeRemainingTableHeight({
      viewportWidth: 1280,
      viewportHeight: 620,
      scrollY: 0,
      hostTop: 520,
      headerHeight: 42,
      paginationHeight: 0,
      cardBottomPadding: 24,
      appBottomPadding: 20,
      contentHeight: 500,
      minHeight: 200,
    })).toBe(200);
  });
});
