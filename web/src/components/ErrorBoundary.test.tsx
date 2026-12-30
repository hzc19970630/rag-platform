import { fireEvent, render, screen } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";
import i18n from "../i18n";
import { ApiError } from "../api/client";
import { shouldRetryQuery } from "../App";
import { ErrorBoundary } from "./ErrorBoundary";

function Boom({ explode }: { explode: boolean }) {
  if (explode) {
    throw new Error("boom-render-failure");
  }
  return <div>healthy-child</div>;
}

describe("ErrorBoundary", () => {
  afterEach(() => {
    vi.restoreAllMocks();
  });

  it("renders children normally when no error is thrown", () => {
    render(
      <ErrorBoundary>
        <Boom explode={false} />
      </ErrorBoundary>,
    );
    expect(screen.getByText("healthy-child")).toBeTruthy();
  });

  it("catches render errors, displays fallback UI, and invokes reload/retry actions", () => {
    vi.spyOn(console, "error").mockImplementation(() => undefined);
    const onReload = vi.fn();

    const { rerender } = render(
      <ErrorBoundary onReload={onReload}>
        <Boom explode />
      </ErrorBoundary>,
    );

    expect(screen.getByRole("alert")).toBeTruthy();
    expect(screen.getByText(i18n.t("common.unexpectedError"))).toBeTruthy();
    expect(screen.getByText(i18n.t("common.unexpectedErrorHint"))).toBeTruthy();
    expect(screen.queryByText("boom-render-failure")).toBeNull();

    fireEvent.click(screen.getByRole("button", { name: i18n.t("common.reload") }));
    expect(onReload).toHaveBeenCalledTimes(1);

    rerender(
      <ErrorBoundary onReload={onReload}>
        <Boom explode={false} />
      </ErrorBoundary>,
    );
    fireEvent.click(screen.getByRole("button", { name: /重\s*试|Retry/ }));
    expect(screen.getByText("healthy-child")).toBeTruthy();
  });

  it("resets error state automatically when resetKey changes (route navigation)", () => {
    vi.spyOn(console, "error").mockImplementation(() => undefined);

    const { rerender } = render(
      <ErrorBoundary resetKey="/documents/broken">
        <Boom explode />
      </ErrorBoundary>,
    );
    expect(screen.getByRole("alert")).toBeTruthy();

    rerender(
      <ErrorBoundary resetKey="/knowledge-bases">
        <Boom explode={false} />
      </ErrorBoundary>,
    );
    expect(screen.getByText("healthy-child")).toBeTruthy();
  });
});

describe("shouldRetryQuery (R6)", () => {
  it("caps retries at 2 attempts even for non-ApiError network failures", () => {
    const networkErr = new TypeError("Failed to fetch");
    expect(shouldRetryQuery(0, networkErr)).toBe(true);
    expect(shouldRetryQuery(1, networkErr)).toBe(true);
    expect(shouldRetryQuery(2, networkErr)).toBe(false);
    expect(shouldRetryQuery(5, networkErr)).toBe(false);
  });

  it("never retries 4xx ApiErrors and caps 5xx ApiErrors at 2 attempts", () => {
    const err400 = new ApiError(400, "bad request");
    const err403 = new ApiError(403, "forbidden");
    const err503 = new ApiError(503, "unavailable");

    expect(shouldRetryQuery(0, err400)).toBe(false);
    expect(shouldRetryQuery(0, err403)).toBe(false);
    expect(shouldRetryQuery(0, err503)).toBe(true);
    expect(shouldRetryQuery(1, err503)).toBe(true);
    expect(shouldRetryQuery(2, err503)).toBe(false);
  });
});
