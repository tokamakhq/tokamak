import { act, render, renderHook, screen } from "@testing-library/react";
import { StrictMode, useEffect, useLayoutEffect, type ReactNode } from "react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { invalidateAnalytics, queryKey, useAnalyticsQuery, type QueryOptions } from "./query";

function deferred<T>() {
  let resolve!: (value: T) => void;
  let reject!: (reason: Error) => void;
  const promise = new Promise<T>((res, rej) => {
    resolve = res;
    reject = rej;
  });
  return { promise, resolve, reject };
}

function Probe({ k, fetcher }: { k: string; fetcher: (signal: AbortSignal) => Promise<string> }) {
  const q = useAnalyticsQuery(k, fetcher);
  return (
    <div>
      <span data-testid="data">{q.data ?? "—"}</span>
      <span data-testid="loading">{String(q.isLoading)}</span>
      <span data-testid="stale">{String(q.isStale)}</span>
      <button type="button" onClick={q.refetch}>
        refetch
      </button>
    </div>
  );
}

beforeEach(() => invalidateAnalytics());
afterEach(() => {
  invalidateAnalytics();
  vi.restoreAllMocks();
});

describe("queryKey", () => {
  it("is stable across undefined and ordering of the same arguments", () => {
    expect(queryKey("me", "summary", { a: 1, b: undefined })).toBe(queryKey("me", "summary", { a: 1, b: undefined }));
    expect(queryKey("me", "summary", { a: 1 })).not.toBe(queryKey("org:1", "summary", { a: 1 }));
  });
});

function InvalidateOnMount({ children, layout = false }: { children?: ReactNode; layout?: boolean }) {
  // Mirrors the routes that drop the cache when their identity memo is created.
  useEffect(() => {
    if (!layout) invalidateAnalytics();
  }, [layout]);
  useLayoutEffect(() => {
    if (layout) invalidateAnalytics();
  }, [layout]);
  return <>{children}</>;
}

describe("useAnalyticsQuery", () => {
  it("refetches for a child whose request a parent mount effect invalidated", async () => {
    const signals: AbortSignal[] = [];
    const fetcher = vi.fn(async (signal: AbortSignal) => {
      signals.push(signal);
      return `answer-${signals.length}`;
    });
    const key = queryKey("parent-invalidate", "summary");
    render(
      <InvalidateOnMount>
        <Probe k={key} fetcher={fetcher} />
      </InvalidateOnMount>,
    );
    await act(async () => {});
    await act(async () => {});
    expect(screen.getByTestId("data").textContent).toBe("answer-2");
    expect(screen.getByTestId("loading").textContent).toBe("false");
    expect(screen.getByTestId("stale").textContent).toBe("false");
    // The child's first request started before the parent's effect and was aborted.
    expect(fetcher).toHaveBeenCalledTimes(2);
    expect(signals[0].aborted).toBe(true);
    expect(signals[1].aborted).toBe(false);
  });

  it("issues one request when the parent invalidates in a layout effect", async () => {
    const fetcher = vi.fn(async () => "answer");
    const key = queryKey("parent-layout-invalidate", "summary");
    render(
      <InvalidateOnMount layout>
        <Probe k={key} fetcher={fetcher} />
      </InvalidateOnMount>,
    );
    await act(async () => {});
    expect(screen.getByTestId("data").textContent).toBe("answer");
    expect(fetcher).toHaveBeenCalledTimes(1);
  });

  it("de-duplicates concurrent subscribers and serves the cache on remount", async () => {
    const fetcher = vi.fn(async () => "answer");
    const key = queryKey("test", "dedupe");
    const { unmount } = render(
      <>
        <Probe k={key} fetcher={fetcher} />
        <Probe k={key} fetcher={fetcher} />
      </>,
    );
    await act(async () => {});
    expect(screen.getAllByTestId("data").map((node) => node.textContent)).toEqual(["answer", "answer"]);
    expect(fetcher).toHaveBeenCalledTimes(1);
    unmount();
    render(<Probe k={key} fetcher={fetcher} />);
    expect(screen.getByTestId("data").textContent).toBe("answer");
    expect(screen.getByTestId("loading").textContent).toBe("false");
    expect(fetcher).toHaveBeenCalledTimes(1);
  });

  it("does not duplicate work across a StrictMode effect replay", async () => {
    const fetcher = vi.fn(async () => "strict answer");
    const key = queryKey("strict", "summary");
    const StrictWrapper = ({ children }: { children?: ReactNode }) => <StrictMode>{children}</StrictMode>;
    const current = renderHook(() => useAnalyticsQuery(key, fetcher), { wrapper: StrictWrapper });
    await act(async () => {});
    expect(current.result.current.data).toBe("strict answer");
    expect(fetcher).toHaveBeenCalledTimes(1);
    current.unmount();
  });

  it("keeps the previous answer while same-scope filters load, then swaps", async () => {
    const slow = deferred<string>();
    const first = vi.fn(async () => "x");
    const second = vi.fn(() => slow.promise);
    const { result, rerender } = renderHook(
      ({ k, fetcher }) => useAnalyticsQuery(k, fetcher),
      { initialProps: { k: queryKey("org:u1:o1", "summary", { model: "a" }), fetcher: first } },
    );
    await act(async () => {});
    rerender({ k: queryKey("org:u1:o1", "summary", { model: "b" }), fetcher: second });
    expect(result.current.data).toBe("x");
    expect(result.current.isStale).toBe(true);
    expect(result.current.isLoading).toBe(false);
    await act(async () => slow.resolve("y"));
    expect(result.current.data).toBe("y");
    expect(result.current.isStale).toBe(false);
  });

  it("refetch bypasses the cache and invalidate drops only the requested namespace", async () => {
    let n = 0;
    const fetcher = vi.fn(async () => `v${++n}`);
    const key = queryKey("ns", "refetch");
    const otherKey = queryKey("other", "refetch");
    const otherFetcher = vi.fn(async () => "other");
    const first = renderHook(() => useAnalyticsQuery(key, fetcher));
    const other = renderHook(() => useAnalyticsQuery(otherKey, otherFetcher));
    await act(async () => {});
    await act(async () => first.result.current.refetch());
    expect(first.result.current.data).toBe("v2");
    expect(fetcher).toHaveBeenCalledTimes(2);
    invalidateAnalytics("ns");
    first.unmount();
    other.unmount();
    const refreshed = renderHook(() => useAnalyticsQuery(key, fetcher));
    const retained = renderHook(() => useAnalyticsQuery(otherKey, otherFetcher));
    await act(async () => {});
    expect(refreshed.result.current.data).toBe("v3");
    expect(retained.result.current.data).toBe("other");
    expect(otherFetcher).toHaveBeenCalledTimes(1);
  });

  it("refetches for a still-mounted subscriber and never repopulates from the invalidated request", async () => {
    const old = deferred<string>();
    const replacement = deferred<string>();
    const signals: AbortSignal[] = [];
    const fetcher = vi.fn((signal: AbortSignal) => {
      signals.push(signal);
      return signals.length === 1 ? old.promise : replacement.promise;
    });
    const key = queryKey("invalidate-success", "summary");
    const first = renderHook(() => useAnalyticsQuery(key, fetcher));
    act(() => invalidateAnalytics("invalidate-success"));
    expect(signals[0].aborted).toBe(true);
    expect(fetcher).toHaveBeenCalledTimes(2);
    await act(async () => old.resolve("old"));
    expect(first.result.current.data).toBeUndefined();
    expect(first.result.current.isLoading).toBe(true);
    await act(async () => replacement.resolve("fresh"));
    expect(first.result.current.data).toBe("fresh");
    first.unmount();
    const remount = renderHook(() => useAnalyticsQuery(key, fetcher));
    expect(remount.result.current.data).toBe("fresh");
    expect(fetcher).toHaveBeenCalledTimes(2);
  });

  it("reports settled data from before an invalidation as stale until the refetch lands", async () => {
    const next = deferred<string>();
    const fetcher = vi.fn()
      .mockImplementationOnce(async () => "before")
      .mockImplementationOnce(() => next.promise);
    const key = queryKey("invalidate-settled", "summary");
    const current = renderHook(() => useAnalyticsQuery<string>(key, fetcher));
    await act(async () => {});
    expect(current.result.current.isStale).toBe(false);
    act(() => invalidateAnalytics("invalidate-settled"));
    expect(fetcher).toHaveBeenCalledTimes(2);
    expect(current.result.current.data).toBe("before");
    expect(current.result.current.isStale).toBe(true);
    expect(current.result.current.isFetching).toBe(true);
    await act(async () => next.resolve("after"));
    expect(current.result.current.data).toBe("after");
    expect(current.result.current.isStale).toBe(false);
  });

  it("hides pre-invalidation data and errors when previous answers may not be kept", async () => {
    const next = deferred<string>();
    const fetcher = vi.fn()
      .mockImplementationOnce(async () => "before")
      .mockImplementation(() => next.promise);
    const key = queryKey("invalidate-no-keep", "summary");
    const current = renderHook(() => useAnalyticsQuery<string>(key, fetcher, { keepPrevious: false }));
    await act(async () => {});
    act(() => invalidateAnalytics());
    expect(current.result.current.data).toBeUndefined();
    expect(current.result.current.isLoading).toBe(true);
    await act(async () => next.resolve("after"));
    expect(current.result.current.data).toBe("after");

    const failing = vi.fn()
      .mockImplementationOnce(async () => { throw new Error("before invalidation"); })
      .mockImplementation(async () => "recovered");
    const errored = renderHook(() => useAnalyticsQuery<string>(queryKey("invalidate-error", "summary"), failing));
    await act(async () => {});
    expect(errored.result.current.error?.message).toBe("before invalidation");
    act(() => invalidateAnalytics("invalidate-error"));
    expect(errored.result.current.error).toBeNull();
    await act(async () => {});
    expect(errored.result.current.data).toBe("recovered");
    expect(failing).toHaveBeenCalledTimes(2);
    current.unmount();
    errored.unmount();
  });

  it("does not present data read during render as fresh once its entry was invalidated", async () => {
    const key = queryKey("invalidate-render-read", "summary");
    const warm = renderHook(() => useAnalyticsQuery(key, async () => "cached"));
    await act(async () => {});
    warm.unmount();
    const next = deferred<string>();
    const fetcher = vi.fn(() => next.promise);
    render(
      <InvalidateOnMount layout>
        <Probe k={key} fetcher={fetcher} />
      </InvalidateOnMount>,
    );
    await act(async () => {});
    expect(fetcher).toHaveBeenCalledTimes(1);
    expect(screen.getByTestId("stale").textContent).toBe("true");
    await act(async () => next.resolve("refreshed"));
    expect(screen.getByTestId("data").textContent).toBe("refreshed");
    expect(screen.getByTestId("stale").textContent).toBe("false");
  });

  it("moves every co-subscriber to the new request when one of them refetches", async () => {
    const old = deferred<string>();
    const fetcher = vi.fn()
      .mockImplementationOnce(() => old.promise)
      .mockImplementation(async () => "new");
    const key = queryKey("refetch-cosubscriber", "summary");
    const first = renderHook(() => useAnalyticsQuery<string>(key, fetcher));
    const second = renderHook(() => useAnalyticsQuery<string>(key, fetcher));
    await act(async () => first.result.current.refetch());
    await act(async () => old.resolve("old"));
    expect(first.result.current.data).toBe("new");
    expect(second.result.current.data).toBe("new");
    expect(fetcher).toHaveBeenCalledTimes(2);
    first.unmount();
    second.unmount();
  });

  it("does not overwrite a replacement entry with late success", async () => {
    const old = deferred<string>();
    const key = queryKey("replace-success", "summary");
    const fetcher = vi.fn(async () => "new");
    const firstFetcher = vi.fn().mockImplementationOnce(() => old.promise).mockImplementation(fetcher);
    const first = renderHook(() => useAnalyticsQuery<string>(key, firstFetcher));
    act(() => invalidateAnalytics());
    const second = renderHook(() => useAnalyticsQuery(key, fetcher));
    await act(async () => {});
    await act(async () => old.resolve("old"));
    expect(first.result.current.data).toBe("new");
    expect(second.result.current.data).toBe("new");
    first.unmount();
    second.unmount();
    const third = renderHook(() => useAnalyticsQuery(key, fetcher));
    expect(third.result.current.data).toBe("new");
    expect(fetcher).toHaveBeenCalledTimes(1);
  });

  it("does not delete a replacement entry after late failure", async () => {
    const old = deferred<string>();
    const key = queryKey("replace-error", "summary");
    const fetcher = vi.fn(async () => "new");
    const firstFetcher = vi.fn().mockImplementationOnce(() => old.promise).mockImplementation(fetcher);
    const first = renderHook(() => useAnalyticsQuery<string>(key, firstFetcher));
    act(() => invalidateAnalytics());
    const second = renderHook(() => useAnalyticsQuery(key, fetcher));
    await act(async () => {});
    await act(async () => old.reject(new Error("obsolete")));
    expect(first.result.current.error).toBeNull();
    expect(first.result.current.data).toBe("new");
    first.unmount();
    second.unmount();
    const third = renderHook(() => useAnalyticsQuery(key, fetcher));
    expect(third.result.current.data).toBe("new");
    expect(fetcher).toHaveBeenCalledTimes(1);
  });

  it.each(["success", "error"] as const)("ignores old %s after refetch replaces in-flight work", async (outcome) => {
    const old = deferred<string>();
    const replacement = deferred<string>();
    const fetcher = vi.fn()
      .mockImplementationOnce((_signal: AbortSignal) => old.promise)
      .mockImplementationOnce((_signal: AbortSignal) => replacement.promise);
    const key = queryKey("refetch-race", "summary");
    const current = renderHook(() => useAnalyticsQuery<string>(key, fetcher));
    act(() => current.result.current.refetch());
    await act(async () => replacement.resolve("new"));
    await act(async () => {
      if (outcome === "success") old.resolve("old");
      else old.reject(new Error("obsolete"));
    });
    expect(current.result.current.data).toBe("new");
    expect(current.result.current.error).toBeNull();
    current.unmount();
    const remount = renderHook(() => useAnalyticsQuery<string>(key, fetcher));
    expect(remount.result.current.data).toBe("new");
    expect(fetcher).toHaveBeenCalledTimes(2);
  });

  it("coalesces two refetches in one render and serves the next key from cache", async () => {
    const key = queryKey("refetch-shared", "summary");
    const nextKey = queryKey("refetch-shared", "summary", "next");
    const fetcher = vi.fn(async () => "answer");
    const nextFetcher = vi.fn(async () => "cached next");
    const first = renderHook(({ k }) => useAnalyticsQuery(k, fetcher), { initialProps: { k: key } });
    const second = renderHook(() => useAnalyticsQuery(key, fetcher));
    const next = renderHook(() => useAnalyticsQuery(nextKey, nextFetcher));
    await act(async () => {});
    next.unmount();
    await act(async () => {
      first.result.current.refetch();
      second.result.current.refetch();
    });
    expect(fetcher).toHaveBeenCalledTimes(2);
    first.rerender({ k: nextKey });
    expect(first.result.current.data).toBe("cached next");
    expect(fetcher).toHaveBeenCalledTimes(2);
  });

  it("does not abort shared work when only one of two subscribers leaves", async () => {
    const pending = deferred<string>();
    const signals: AbortSignal[] = [];
    const fetcher = vi.fn((signal: AbortSignal) => {
      signals.push(signal);
      return pending.promise;
    });
    const key = queryKey("shared", "pending");
    const first = renderHook(() => useAnalyticsQuery(key, fetcher));
    const second = renderHook(() => useAnalyticsQuery(key, fetcher));
    first.unmount();
    expect(signals).toHaveLength(1);
    expect(signals[0].aborted).toBe(false);
    await act(async () => pending.resolve("shared answer"));
    expect(second.result.current.data).toBe("shared answer");
    expect(fetcher).toHaveBeenCalledTimes(1);
    second.unmount();
    expect(signals[0].aborted).toBe(false);
  });

  it.each(["success", "error"] as const)("aborts abandoned work and ignores its late %s", async (outcome) => {
    const old = deferred<string>();
    const signals: AbortSignal[] = [];
    const oldFetcher = vi.fn((signal: AbortSignal) => {
      signals.push(signal);
      return old.promise;
    });
    const key = queryKey("abandoned", "summary");
    const first = renderHook(() => useAnalyticsQuery(key, oldFetcher));
    first.unmount();
    await act(async () => {});
    expect(signals[0].aborted).toBe(true);
    const fetcher = vi.fn(async () => "new");
    const second = renderHook(() => useAnalyticsQuery(key, fetcher));
    await act(async () => {});
    await act(async () => {
      if (outcome === "success") old.resolve("old");
      else old.reject(new Error("abandoned"));
    });
    expect(second.result.current.data).toBe("new");
    second.unmount();
    const third = renderHook(() => useAnalyticsQuery(key, fetcher));
    expect(third.result.current.data).toBe("new");
    expect(fetcher).toHaveBeenCalledTimes(1);
  });

  it("does not retain abandoned work that settles before its scheduled abort", async () => {
    const pending = deferred<string>();
    const key = queryKey("abandoned-settlement", "summary");
    const first = renderHook(() => useAnalyticsQuery(key, () => pending.promise));
    // Resolving queues settlement ahead of the microtask scheduled by cleanup.
    pending.resolve("abandoned answer");
    first.unmount();
    await act(async () => {});
    const fetcher = vi.fn(async () => "fresh answer");
    const next = renderHook(() => useAnalyticsQuery(key, fetcher));
    expect(next.result.current.data).toBeUndefined();
    await act(async () => {});
    expect(next.result.current.data).toBe("fresh answer");
    expect(fetcher).toHaveBeenCalledTimes(1);
  });

  it("aborts only obsolete filters during rapid same-scope changes", async () => {
    const signals: AbortSignal[] = [];
    const pending: ReturnType<typeof deferred<string>>[] = [];
    const fetcher = vi.fn((signal: AbortSignal) => {
      const request = deferred<string>();
      signals.push(signal);
      pending.push(request);
      return request.promise;
    });
    const current = renderHook(({ filter }) => useAnalyticsQuery(queryKey("filters:u1:o1", "summary", filter), fetcher), {
      initialProps: { filter: 0 },
    });
    await act(async () => pending[0].resolve("initial"));
    for (let filter = 1; filter <= 20; filter++) {
      current.rerender({ filter });
      expect(current.result.current.data).toBe("initial");
    }
    await act(async () => {});
    expect(signals.slice(1, -1).every((signal) => signal.aborted)).toBe(true);
    expect(signals.at(-1)?.aborted).toBe(false);
    await act(async () => {
      for (let i = 1; i < pending.length - 1; i++) pending[i].resolve(`obsolete-${i}`);
      pending.at(-1)?.resolve("latest");
    });
    expect(current.result.current.data).toBe("latest");
    expect(current.result.current.isStale).toBe(false);
  });

  it.each([
    ["org-admin:u1:o1", "org-admin:u1:o2"],
    ["org-admin:u1:o1", "org-admin:u2:o1"],
    ["org-admin:u1:o1:userId=10", "org-admin:u1:o1:userId=20"],
    ["opaque|principal-a", "opaque|principal-b"],
  ])("hides previous data immediately when scope changes from %s to %s", async (from, to) => {
    const next = deferred<string>();
    const first = vi.fn(async () => "private previous");
    const second = vi.fn(() => next.promise);
    const current = renderHook(({ scope, fetcher }) => useAnalyticsQuery(queryKey(scope, "summary", { model: "a" }), fetcher), {
      initialProps: { scope: from, fetcher: first },
    });
    await act(async () => {});
    current.rerender({ scope: to, fetcher: second });
    expect(current.result.current.data).toBeUndefined();
    expect(current.result.current.isStale).toBe(false);
    expect(current.result.current.isLoading).toBe(true);
    await act(async () => next.reject(new Error("new scope unavailable")));
    expect(current.result.current.data).toBeUndefined();
    expect(current.result.current.error?.message).toBe("new scope unavailable");
  });

  it("uses explicit scope metadata for opaque keys and partitions identical keys", async () => {
    const next = deferred<string>();
    const first = vi.fn(async () => "private previous");
    const second = vi.fn(() => next.promise);
    const current = renderHook(({ scope, fetcher }) => {
      const options: QueryOptions = { scope };
      return useAnalyticsQuery("opaque-key", fetcher, options);
    }, { initialProps: { scope: "org:u1:o1", fetcher: first } });
    await act(async () => {});
    current.rerender({ scope: "org:u1:o2", fetcher: second });
    expect(current.result.current.data).toBeUndefined();
    expect(second).toHaveBeenCalledTimes(1);
    await act(async () => next.resolve("new scope"));
    expect(current.result.current.data).toBe("new scope");
  });

  it("retains raw Insights data for same-scope filters using explicit metadata", async () => {
    const pending = deferred<string>();
    const options: QueryOptions = { scope: "insights:org-admin:u1:o1" };
    const first = vi.fn(async () => "previous");
    const second = vi.fn(() => pending.promise);
    const current = renderHook(({ filter, fetcher }) => useAnalyticsQuery(
      `${options.scope}|insights-summary|${JSON.stringify([{ filter }])}`, fetcher, options,
    ), { initialProps: { filter: "a", fetcher: first } });
    await act(async () => {});
    current.rerender({ filter: "b", fetcher: second });
    expect(current.result.current.data).toBe("previous");
    expect(current.result.current.isStale).toBe(true);
    await act(async () => pending.resolve("next"));
    expect(current.result.current.data).toBe("next");
  });

  it("fails closed for unannotated opaque keys rather than assuming a shared namespace", async () => {
    const pending = deferred<string>();
    const first = vi.fn(async () => "private previous");
    const second = vi.fn(() => pending.promise);
    const current = renderHook(({ key, fetcher }) => useAnalyticsQuery(key, fetcher), {
      initialProps: { key: "opaque-a", fetcher: first },
    });
    await act(async () => {});
    current.rerender({ key: "opaque-b", fetcher: second });
    expect(current.result.current.data).toBeUndefined();
  });

  it("hides previous errors in a new scope and honors disabled queries and keepPrevious false", async () => {
    const pending = deferred<string>();
    const first = vi.fn(async (): Promise<string> => { throw new Error("old error"); });
    const second = vi.fn(() => pending.promise);
    const current = renderHook(({ scope, enabled, fetcher }) => useAnalyticsQuery(
      queryKey(scope, "summary"), fetcher, { enabled, keepPrevious: false },
    ), { initialProps: { scope: "org:u1:o1", enabled: true, fetcher: first } });
    await act(async () => {});
    expect(current.result.current.error?.message).toBe("old error");
    current.rerender({ scope: "org:u1:o2", enabled: true, fetcher: second });
    expect(current.result.current.error).toBeNull();
    expect(current.result.current.isLoading).toBe(true);
    await act(async () => pending.resolve("new"));
    current.rerender({ scope: "org:u1:o2", enabled: false, fetcher: second });
    expect(current.result.current.data).toBeUndefined();
    expect(current.result.current.isLoading).toBe(false);
    expect(current.result.current.isFetching).toBe(false);
  });

  it("refetches expired answers instead of serving them on remount", async () => {
    let now = 1_000;
    vi.spyOn(Date, "now").mockImplementation(() => now);
    const key = queryKey("expired", "summary");
    const fetcher = vi.fn(async () => "answer");
    const first = renderHook(() => useAnalyticsQuery(key, fetcher, { ttlMs: 10 }));
    await act(async () => {});
    first.unmount();
    now += 11;
    const next = renderHook(() => useAnalyticsQuery(key, fetcher, { ttlMs: 10 }));
    expect(next.result.current.data).toBeUndefined();
    await act(async () => {});
    expect(fetcher).toHaveBeenCalledTimes(2);
  });

  it("bounds settled retention to 128 answers and evicts the least recently used", async () => {
    const fetcher = vi.fn(async () => "answer");
    const oldest = queryKey("bounded", "summary", 0);
    const protectedKey = queryKey("bounded", "summary", 1);
    for (let i = 0; i < 128; i++) {
      const current = renderHook(() => useAnalyticsQuery(queryKey("bounded", "summary", i), fetcher));
      await act(async () => {});
      current.unmount();
    }
    const touch = renderHook(() => useAnalyticsQuery(protectedKey, fetcher));
    touch.unmount();
    const overflow = renderHook(() => useAnalyticsQuery(queryKey("bounded", "summary", 128), fetcher));
    await act(async () => {});
    overflow.unmount();
    expect(fetcher).toHaveBeenCalledTimes(129);
    const retained = renderHook(() => useAnalyticsQuery(protectedKey, fetcher));
    expect(retained.result.current.data).toBe("answer");
    retained.unmount();
    const evicted = renderHook(() => useAnalyticsQuery(oldest, fetcher));
    expect(evicted.result.current.data).toBeUndefined();
    await act(async () => {});
    expect(fetcher).toHaveBeenCalledTimes(130);
  });

  it("does not evict shared in-flight work when settled retention overflows", async () => {
    const pending = deferred<string>();
    const pendingFetcher = vi.fn(() => pending.promise);
    const key = queryKey("bounded-pending", "summary");
    const first = renderHook(() => useAnalyticsQuery(key, pendingFetcher));
    for (let i = 0; i < 129; i++) {
      const settled = renderHook(() => useAnalyticsQuery(queryKey("bounded-settled", "summary", i), async () => "answer"));
      await act(async () => {});
      settled.unmount();
    }
    const second = renderHook(() => useAnalyticsQuery(key, pendingFetcher));
    expect(pendingFetcher).toHaveBeenCalledTimes(1);
    first.unmount();
    await act(async () => pending.resolve("shared"));
    expect(second.result.current.data).toBe("shared");
  });
});
