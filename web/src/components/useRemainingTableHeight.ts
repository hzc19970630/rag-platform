import { useCallback, useLayoutEffect, useState } from "react";

const DESKTOP_MIN_WIDTH = 769;
const DEFAULT_MIN_HEIGHT = 200;
const TABLE_CHROME_BUFFER = 4;

export type RemainingTableHeightInput = {
  viewportWidth: number;
  viewportHeight: number;
  scrollY: number;
  bodyTop?: number;
  hostTop: number;
  headerHeight: number;
  paginationHeight: number;
  cardBottomPadding: number;
  appBottomPadding: number;
  contentHeight?: number;
  minHeight?: number;
};

/** Computes a table body's max-height from remaining desktop viewport space below its header. */
export function computeRemainingTableHeight(input: RemainingTableHeightInput): number | undefined {
  if (input.viewportWidth < DESKTOP_MIN_WIDTH) return undefined;
  const bodyTopDoc = (input.bodyTop ?? input.hostTop + input.headerHeight) + input.scrollY;
  const bottomReserve =
    input.paginationHeight +
    input.cardBottomPadding +
    input.appBottomPadding +
    TABLE_CHROME_BUFFER;
  const available = Math.max(
    input.minHeight ?? DEFAULT_MIN_HEIGHT,
    Math.floor(input.viewportHeight - bodyTopDoc - bottomReserve),
  );
  // Skip scroll.y when rows already fit inside available space so short tables avoid an empty scrollbar gutter.
  if (typeof input.contentHeight === "number" && input.contentHeight <= available) {
    return undefined;
  }
  return available;
}

/** Measures the host container in desktop viewports and returns scroll.y only when content exceeds remaining space. */
export function useRemainingTableHeight(options: {
  active?: boolean;
  minHeight?: number;
  deps?: readonly unknown[];
} = {}) {
  const { active = true, minHeight = DEFAULT_MIN_HEIGHT, deps = [] } = options;
  // Callback ref ensures lazy-mounted AntD Tabs panes trigger re-measurement on commit.
  const [host, setHost] = useState<HTMLDivElement | null>(null);
  const ref = useCallback((node: HTMLDivElement | null) => {
    setHost(node);
  }, []);
  const [maxHeight, setMaxHeight] = useState<number | undefined>(undefined);
  const hasScrollY = maxHeight !== undefined;

  useLayoutEffect(() => {
    const measure = () => {
      if (typeof window === "undefined") return;
      if (window.innerWidth < DESKTOP_MIN_WIDTH) {
        setMaxHeight((prev) => (prev === undefined ? prev : undefined));
        return;
      }
      if (!host || !active) return;

      const hostRect = host.getBoundingClientRect();
      // Skip measuring when inside an inactive display:none tab pane.
      if (hostRect.width === 0 && hostRect.height === 0) return;

      const bodyEl = host.querySelector<HTMLElement>(".ant-table-body");
      const tbodyEl = host.querySelector<HTMLElement>(".ant-table-tbody");
      const hasPlaceholder = Boolean(host.querySelector(".ant-table-placeholder"));
      const headerEl = host.querySelector<HTMLElement>(".ant-table-header, .ant-table-thead");
      const paginationEl = host.querySelector<HTMLElement>(".ant-table-pagination");
      const cardBody = host.closest<HTMLElement>(".ant-card-body");
      const appContent = host.closest<HTMLElement>(".app-content");

      const bodyRect = bodyEl?.getBoundingClientRect();
      const bodyTop = bodyRect && bodyRect.height > 0 ? bodyRect.top : undefined;
      const headerHeight = headerEl?.getBoundingClientRect().height ?? 44;
      const paginationHeight = paginationEl ? Math.ceil(paginationEl.getBoundingClientRect().height) : 0;
      const cardBottomPadding = cardBody ? parseFloat(getComputedStyle(cardBody).paddingBottom) || 0 : 0;
      const appBottomPadding = appContent ? parseFloat(getComputedStyle(appContent).paddingBottom) || 0 : 24;
      const horizontalScrollbarHeight =
        bodyEl && bodyEl.offsetHeight > bodyEl.clientHeight ? bodyEl.offsetHeight - bodyEl.clientHeight : 0;
      const contentHeight = hasPlaceholder
        ? 0
        : tbodyEl
          ? Math.ceil(tbodyEl.getBoundingClientRect().height + horizontalScrollbarHeight)
          : undefined;

      const next = computeRemainingTableHeight({
        viewportWidth: window.innerWidth,
        viewportHeight: window.innerHeight,
        scrollY: window.scrollY,
        bodyTop,
        hostTop: hostRect.top,
        headerHeight,
        paginationHeight,
        cardBottomPadding,
        appBottomPadding,
        contentHeight,
        minHeight,
      });
      setMaxHeight((prev) => (prev === next ? prev : next));
    };

    measure();
    if (!active || !host || typeof window === "undefined") return;

    let frame = 0;
    const schedule = () => {
      if (frame) cancelAnimationFrame(frame);
      frame = requestAnimationFrame(measure);
    };

    window.addEventListener("resize", schedule);

    let resizeObserver: ResizeObserver | undefined;
    if (typeof ResizeObserver !== "undefined") {
      resizeObserver = new ResizeObserver(schedule);
      resizeObserver.observe(host);
      const cardBody = host.closest<HTMLElement>(".ant-card-body");
      const tbodyEl = host.querySelector<HTMLElement>(".ant-table-tbody");
      if (cardBody) resizeObserver.observe(cardBody);
      if (tbodyEl) resizeObserver.observe(tbodyEl);
      resizeObserver.observe(document.documentElement);
    }

    let intersectionObserver: IntersectionObserver | undefined;
    if (typeof IntersectionObserver !== "undefined") {
      intersectionObserver = new IntersectionObserver((entries) => {
        if (entries.some((entry) => entry.isIntersecting)) measure();
      });
      intersectionObserver.observe(host);
    }

    return () => {
      if (frame) cancelAnimationFrame(frame);
      window.removeEventListener("resize", schedule);
      resizeObserver?.disconnect();
      intersectionObserver?.disconnect();
    };
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [host, active, minHeight, hasScrollY, ...deps]);

  return { ref, maxHeight };
}
