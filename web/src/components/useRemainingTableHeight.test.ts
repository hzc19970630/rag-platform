import { act, render } from "@testing-library/react";
import { createElement } from "react";
import { afterEach, describe, expect, it, vi } from "vitest";
import { computeRemainingTableHeight, useRemainingTableHeight } from "./useRemainingTableHeight";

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

describe("useRemainingTableHeight", () => {
  afterEach(() => {
    vi.unstubAllGlobals();
    vi.restoreAllMocks();
  });

  it("re-attaches ResizeObserver when scroll.y mounts without churning on numeric resizes", () => {
    const observers: Array<{ observed: Element[]; disconnected: boolean }> = [];
    class FakeResizeObserver {
      entry = { observed: [] as Element[], disconnected: false };
      constructor(_cb: ResizeObserverCallback) {
        observers.push(this.entry);
      }
      observe(target: Element) {
        this.entry.observed.push(target);
      }
      unobserve() {}
      disconnect() {
        this.entry.disconnected = true;
      }
    }
    vi.stubGlobal("ResizeObserver", FakeResizeObserver);
    vi.stubGlobal("IntersectionObserver", undefined);
    vi.stubGlobal("requestAnimationFrame", (cb: FrameRequestCallback) => {
      cb(0);
      return 1;
    });
    vi.stubGlobal("cancelAnimationFrame", () => undefined);

    Object.defineProperty(window, "innerWidth", { configurable: true, value: 1440 });
    Object.defineProperty(window, "innerHeight", { configurable: true, value: 900 });
    Object.defineProperty(window, "scrollY", { configurable: true, value: 0 });

    const rectSpy = vi.spyOn(HTMLElement.prototype, "getBoundingClientRect").mockImplementation(function (this: HTMLElement) {
      if (this.classList.contains("table-host")) {
        return { top: 300, width: 1000, height: 600, bottom: 900, left: 0, right: 1000, x: 0, y: 300, toJSON: () => ({}) } as DOMRect;
      }
      if (this.classList.contains("ant-table-header")) {
        return { top: 300, width: 1000, height: 49, bottom: 349, left: 0, right: 1000, x: 0, y: 300, toJSON: () => ({}) } as DOMRect;
      }
      if (this.classList.contains("ant-table-body")) {
        return { top: 349, width: 1000, height: 499, bottom: 848, left: 0, right: 1000, x: 0, y: 349, toJSON: () => ({}) } as DOMRect;
      }
      if (this.classList.contains("ant-table-tbody")) {
        return { top: 349, width: 1000, height: 1200, bottom: 1549, left: 0, right: 1000, x: 0, y: 349, toJSON: () => ({}) } as DOMRect;
      }
      return { top: 0, width: 0, height: 0, bottom: 0, left: 0, right: 0, x: 0, y: 0, toJSON: () => ({}) } as DOMRect;
    });

    let latestHeight: number | undefined;
    function Harness() {
      const { ref, maxHeight } = useRemainingTableHeight();
      latestHeight = maxHeight;
      return createElement(
        "div",
        { ref, className: "table-host" },
        createElement("div", { className: "ant-table-header" }),
        maxHeight !== undefined
          ? createElement(
            "div",
            { className: "ant-table-body", key: "scroll" },
            createElement("div", { className: "ant-table-tbody", "data-mode": "scroll" }),
          )
          : createElement("div", { className: "ant-table-tbody", key: "plain", "data-mode": "plain" }),
      );
    }

    const { container } = render(createElement(Harness));
    expect(latestHeight).toBe(523);
    // First observer attached to plain tbody, then disconnected when scroll layout mounted and re-attached to scroll tbody.
    expect(observers).toHaveLength(2);
    expect(observers[0].disconnected).toBe(true);
    expect(observers[1].disconnected).toBe(false);
    const scrollTbody = container.querySelector('.ant-table-tbody[data-mode="scroll"]');
    expect(scrollTbody).not.toBeNull();
    expect(observers[1].observed).toContain(scrollTbody!);

    // Numeric viewport height change updates maxHeight without recreating ResizeObserver.
    act(() => {
      Object.defineProperty(window, "innerHeight", { configurable: true, value: 1080 });
      window.dispatchEvent(new Event("resize"));
    });
    expect(latestHeight).toBe(703);
    expect(observers).toHaveLength(2);
    expect(observers[1].disconnected).toBe(false);

    rectSpy.mockRestore();
  });
});
