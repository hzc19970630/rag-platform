import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act, renderHook, waitFor } from "@testing-library/react";
import { App } from "antd";
import type { ReactNode } from "react";
import { afterEach, describe, expect, it, vi } from "vitest";
import { ApiError } from "./client";
import { useApiMutation } from "./useApiMutation";

function makeWrapper(client: QueryClient) {
  return function Wrapper({ children }: { children: ReactNode }) {
    return (
      <QueryClientProvider client={client}>
        <App>{children}</App>
      </QueryClientProvider>
    );
  };
}

afterEach(() => {
  vi.restoreAllMocks();
});

describe("useApiMutation", () => {
  it("invalidates static query keys and shows success toast on completion", async () => {
    const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    const invalidateSpy = vi.spyOn(client, "invalidateQueries");
    const successSpy = vi.fn();
    const errorSpy = vi.fn();
    vi.spyOn(App, "useApp").mockReturnValue({
      message: { success: successSpy, error: errorSpy },
    } as unknown as ReturnType<typeof App.useApp>);

    const onSuccess = vi.fn();
    const { result } = renderHook(
      () => useApiMutation<{ ok: boolean }, { id: string }>({
        mutationFn: async () => ({ ok: true }),
        invalidateKeys: [["tenant", "quota"], ["audit"]],
        successMessage: "配额已保存",
        onSuccess,
      }),
      { wrapper: makeWrapper(client) },
    );

    await act(async () => {
      const data = await result.current.mutateAsync({ id: "q-1" });
      expect(data).toEqual({ ok: true });
    });

    expect(successSpy).toHaveBeenCalledWith("配额已保存");
    expect(errorSpy).not.toHaveBeenCalled();
    expect(onSuccess).toHaveBeenCalledWith({ ok: true }, { id: "q-1" });
    expect(invalidateSpy).toHaveBeenCalledWith({ queryKey: ["tenant", "quota"] });
    expect(invalidateSpy).toHaveBeenCalledWith({ queryKey: ["audit"] });
  });

  it("supports dynamic invalidateKeys and dynamic successMessage resolvers", async () => {
    const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    const invalidateSpy = vi.spyOn(client, "invalidateQueries");
    const successSpy = vi.fn();
    vi.spyOn(App, "useApp").mockReturnValue({
      message: { success: successSpy, error: vi.fn() },
    } as unknown as ReturnType<typeof App.useApp>);

    const { result } = renderHook(
      () => useApiMutation<{ updated: boolean }, { userId: string; isSelf: boolean }>({
        mutationFn: async () => ({ updated: true }),
        invalidateKeys: (_data, vars) => (
          vars.isSelf ? [["tenant", "members"], ["auth", "me"]] : [["tenant", "members"]]
        ),
        successMessage: (data, vars) => (data.updated ? `updated:${vars.userId}` : null),
      }),
      { wrapper: makeWrapper(client) },
    );

    await act(async () => {
      await result.current.mutateAsync({ userId: "u-1", isSelf: true });
    });

    expect(successSpy).toHaveBeenCalledWith("updated:u-1");
    expect(invalidateSpy).toHaveBeenCalledWith({ queryKey: ["tenant", "members"] });
    expect(invalidateSpy).toHaveBeenCalledWith({ queryKey: ["auth", "me"] });
  });

  it("shows localized error toast via formatErrorMessage and skips invalidation on failure", async () => {
    const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    const invalidateSpy = vi.spyOn(client, "invalidateQueries");
    const errorSpy = vi.fn();
    vi.spyOn(App, "useApp").mockReturnValue({
      message: { success: vi.fn(), error: errorSpy },
    } as unknown as ReturnType<typeof App.useApp>);

    const onError = vi.fn();
    const { result } = renderHook(
      () => useApiMutation<void, { failWith: unknown }>({
        mutationFn: async ({ failWith }) => {
          throw failWith;
        },
        invalidateKeys: [["tenant", "members"]],
        errorMessage: "成员更新失败",
        onError,
      }),
      { wrapper: makeWrapper(client) },
    );

    await act(async () => {
      result.current.mutate({ failWith: new ApiError(403, "没有权限执行此操作", "forbidden") });
    });
    await waitFor(() => expect(errorSpy).toHaveBeenCalledWith("没有权限执行此操作"));
    expect(invalidateSpy).not.toHaveBeenCalled();
    expect(onError).toHaveBeenCalledTimes(1);

    errorSpy.mockClear();
    await act(async () => {
      result.current.mutate({ failWith: null });
    });
    await waitFor(() => expect(errorSpy).toHaveBeenCalledWith("成员更新失败"));
  });

  it("suppresses error toast when errorMessage is false", async () => {
    const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    const errorSpy = vi.fn();
    vi.spyOn(App, "useApp").mockReturnValue({
      message: { success: vi.fn(), error: errorSpy },
    } as unknown as ReturnType<typeof App.useApp>);

    const { result } = renderHook(
      () => useApiMutation<void, void>({
        mutationFn: async () => {
          throw new Error("silent failure");
        },
        errorMessage: false,
      }),
      { wrapper: makeWrapper(client) },
    );

    await expect(
      act(async () => {
        await result.current.mutateAsync();
      }),
    ).rejects.toThrow("silent failure");
    expect(errorSpy).not.toHaveBeenCalled();
  });
});
