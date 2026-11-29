import { useCallback, useEffect, useMemo, useRef, useState } from "react";

// One module-level cache, in-flight de-duplication and a short TTL make tab
// hops instant. Only same-scope filter changes may keep the previous answer.
interface Entry<T> {
  value?: T;
  expiresAt: number;
  promise?: Promise<T>;
  controller?: AbortController;
  subscribers: number;
  invalidated: boolean;
  /** Why the entry left the cache; "invalidate" marks its answer as not fresh. */
  discardReason?: DiscardReason;
  abortScheduled?: boolean;
}

type DiscardReason = "invalidate" | "refetch" | "abandon";

// Every mounted, enabled hook registers here, so invalidation reaches the
// subscriber even when its entry already settled, failed or expired.
interface Subscription {
  key: string;
  notify: (reason: DiscardReason) => void;
}

const cache = new Map<string, Entry<unknown>>();
const subscriptions = new Set<Subscription>();

export const DEFAULT_TTL_MS = 60_000;
export const MAX_SETTLED_ENTRIES = 128;

function discard(key: string, entry: Entry<unknown>, reason: DiscardReason): void {
  if (cache.get(key) !== entry) return;
  cache.delete(key);
  entry.invalidated = true;
  entry.discardReason = reason;
  entry.controller?.abort();
}

function notify(matches: (key: string) => boolean, reason: DiscardReason): void {
  for (const subscription of Array.from(subscriptions)) {
    if (matches(subscription.key)) subscription.notify(reason);
  }
}

/**
 * Drops cached answers and cancels obsolete work, optionally under a source's
 * prefix. Every still-mounted subscriber under the prefix refetches; its
 * earlier answer is reported stale, never as fresh, until the new one lands.
 * A parent that invalidates on identity change should do so in a layout
 * effect: it then runs before its children subscribe, so their first request
 * is not started only to be aborted and repeated.
 */
export function invalidateAnalytics(prefix?: string): void {
  const matches = (key: string) => !prefix || key.startsWith(prefix);
  for (const [key, entry] of cache) {
    if (matches(key)) discard(key, entry, "invalidate");
  }
  notify(matches, "invalidate");
}

/** Stable key for a query; the original prefix remains usable for invalidation. */
export function queryKey(namespace: string, ...parts: unknown[]): string {
  return `${namespace}|${JSON.stringify(parts, (_k, v) => (v === undefined ? null : v))}`;
}

// Only recognize the canonical queryKey shape when the first delimiter is the
// namespace boundary. Raw composite keys are annotated by callers with scope;
// guessing from a later delimiter could leak data across opaque namespaces.
function namespaceFromKey(key: string | null): string | null {
  if (key === null) return null;
  const separator = key.indexOf("|");
  if (separator <= 0) return null;
  try {
    const parts: unknown = JSON.parse(key.slice(separator + 1));
    return Array.isArray(parts) ? key.slice(0, separator) : null;
  } catch {
    return null;
  }
}

function touch(key: string, entry: Entry<unknown>): void {
  cache.delete(key);
  cache.set(key, entry);
}

// Prune lazily on access/settlement, with no timers or unbounded metadata map.
// Active requests are not eviction candidates; abandonment removes them as
// soon as the final subscriber leaves, even if the fetcher ignores abort.
function pruneSettled(): void {
  const now = Date.now();
  let settled = 0;
  for (const [key, entry] of cache) {
    if (entry.promise) continue;
    if (entry.expiresAt <= now) cache.delete(key);
    else settled++;
  }
  for (const [key, entry] of cache) {
    if (settled <= MAX_SETTLED_ENTRIES) break;
    if (entry.promise) continue;
    cache.delete(key);
    settled--;
  }
}

function load<T>(key: string, fetcher: (signal: AbortSignal) => Promise<T>, ttlMs: number): Entry<T> {
  pruneSettled();
  const hit = cache.get(key) as Entry<T> | undefined;
  if (hit && (hit.promise || (hit.value !== undefined && hit.expiresAt > Date.now()))) {
    hit.subscribers++;
    touch(key, hit);
    return hit;
  }

  const controller = new AbortController();
  const entry: Entry<T> = { expiresAt: 0, subscribers: 1, invalidated: false, controller };
  cache.set(key, entry);
  let request: Promise<T>;
  try {
    request = fetcher(controller.signal);
  } catch (error: unknown) {
    request = Promise.reject(error);
  }
  entry.promise = request.then(
    (value) => {
      entry.promise = undefined;
      entry.controller = undefined;
      if (cache.get(key) === entry && !entry.invalidated && entry.subscribers > 0) {
        entry.value = value;
        entry.expiresAt = Date.now() + ttlMs;
        touch(key, entry);
        pruneSettled();
      } else if (cache.get(key) === entry && entry.subscribers === 0) {
        // A fetcher may resolve before the scheduled final-subscriber abort.
        // Do not let abandoned work become a reusable settled cache answer.
        cache.delete(key);
        entry.invalidated = true;
      }
      return value;
    },
    (error: unknown) => {
      entry.promise = undefined;
      entry.controller = undefined;
      if (cache.get(key) === entry) cache.delete(key);
      throw error instanceof Error ? error : new Error(String(error));
    },
  );
  return entry;
}

function unsubscribe(key: string, entry: Entry<unknown>): void {
  entry.subscribers--;
  if (entry.subscribers !== 0 || !entry.promise || entry.abortScheduled) return;
  // React StrictMode temporarily tears down and recreates effects in one task.
  // Give a same-key remount a chance to rejoin before aborting truly abandoned work.
  entry.abortScheduled = true;
  queueMicrotask(() => {
    entry.abortScheduled = false;
    if (entry.subscribers === 0 && entry.promise && cache.get(key) === entry) discard(key, entry, "abandon");
  });
}

export interface QueryResult<T> {
  data: T | undefined;
  error: Error | null;
  /** True only while there is no data to show at all. */
  isLoading: boolean;
  /** True while any fetch is running, including background refreshes. */
  isFetching: boolean;
  /** True when the data shown belongs to a previous key (a filter just changed). */
  isStale: boolean;
  refetch: () => void;
}

export interface QueryOptions {
  ttlMs?: number;
  keepPrevious?: boolean;
  enabled?: boolean;
  /** Identity/organization/pinned-source namespace for keys not made by queryKey. */
  scope?: string;
}

interface QueryState<T> {
  key: string | null;
  scope: string | null;
  data: T | undefined;
  error: Error | null;
  /** The entry `data` came from; its later invalidation makes `data` stale. */
  source?: Entry<unknown>;
  /** Set when an invalidation reached this subscriber after `data` arrived. */
  invalidated?: boolean;
}

/**
 * Subscribes to one cached query. `key` null disables it. The fetcher should
 * forward its AbortSignal; only invalidation or the final departing subscriber
 * cancels pending work. An unannotated opaque key cannot keep another key's data.
 */
export function useAnalyticsQuery<T>(
  key: string | null,
  fetcher: (signal: AbortSignal) => Promise<T>,
  options: QueryOptions = {},
): QueryResult<T> {
  const { ttlMs = DEFAULT_TTL_MS, keepPrevious = true, enabled = true } = options;
  const generatedScope = useMemo(() => namespaceFromKey(key), [key]);
  const scope = options.scope ?? generatedScope;
  const cacheKey = useMemo(
    () => key === null ? null : options.scope === undefined ? key : queryKey(options.scope, "scoped-query", key),
    [key, options.scope],
  );
  const active = enabled && cacheKey !== null;

  const [state, setState] = useState<QueryState<T>>(() => {
    const hit = active && cacheKey !== null ? (cache.get(cacheKey) as Entry<T> | undefined) : undefined;
    const fresh = hit?.value !== undefined && hit.expiresAt > Date.now();
    return fresh
      ? { key: cacheKey, scope, data: hit?.value, error: null, source: hit }
      : { key: null, scope: null, data: undefined, error: null };
  });
  const [fetchingKey, setFetchingKey] = useState<string | null>(null);
  const [generation, setGeneration] = useState(0);
  const fetcherRef = useRef(fetcher);
  fetcherRef.current = fetcher;

  // biome-ignore lint/correctness/useExhaustiveDependencies: `generation` deliberately resubscribes after refetch or invalidation.
  useEffect(() => {
    if (!active || cacheKey === null) return;
    let cancelled = false;
    // Registered before load so no invalidation can fall between the two.
    const subscription: Subscription = {
      key: cacheKey,
      notify: (reason) => {
        if (cancelled) return;
        // Whatever this subscriber holds predates the invalidation: report it
        // stale and drop its error, then resubscribe to a new request.
        if (reason === "invalidate") setState((prev) => (prev.invalidated && prev.error === null ? prev : { ...prev, error: null, invalidated: true }));
        setGeneration((g) => g + 1);
      },
    };
    subscriptions.add(subscription);
    const entry = load(cacheKey, (signal) => fetcherRef.current(signal), ttlMs);
    if (entry.promise) {
      setFetchingKey(cacheKey);
      entry.promise.then(
        (value) => {
          if (cancelled || entry.invalidated) return;
          setState({ key: cacheKey, scope, data: value, error: null, source: entry });
        },
        (error: Error) => {
          if (cancelled || entry.invalidated) return;
          setState((prev) => {
            const keep = keepPrevious && (prev.key === cacheKey || (scope !== null && prev.scope === scope));
            return keep
              ? { key: cacheKey, scope, data: prev.data, error, source: prev.source, invalidated: prev.invalidated }
              : { key: cacheKey, scope, data: undefined, error };
          });
        },
      ).finally(() => {
        if (!cancelled) setFetchingKey(null);
      });
    } else {
      setState({ key: cacheKey, scope, data: entry.value, error: null, source: entry });
      setFetchingKey(null);
    }
    return () => {
      cancelled = true;
      subscriptions.delete(subscription);
      unsubscribe(cacheKey, entry);
    };
  }, [cacheKey, scope, active, ttlMs, generation, keepPrevious]);

  const refetch = useCallback(() => {
    if (!active || cacheKey === null) return;
    const entry = cache.get(cacheKey);
    if (entry) discard(cacheKey, entry, "refetch");
    // Co-subscribers of the replaced entry follow it to the new request.
    notify((key) => key === cacheKey, "refetch");
    setGeneration((g) => g + 1);
  }, [cacheKey, active]);

  const isStale = state.key !== cacheKey;
  // An answer whose entry was invalidated (even before this hook subscribed,
  // e.g. read during render) is never presented as fresh.
  const invalidated = state.invalidated === true || state.source?.discardReason === "invalidate";
  const sameScope = scope !== null && state.scope === scope;
  const data = active && ((!isStale && !invalidated) || (keepPrevious && sameScope)) ? state.data : undefined;
  const error = active && !isStale ? state.error : null;
  return {
    data,
    error,
    isLoading: active && data === undefined && error === null,
    isFetching: active && fetchingKey === cacheKey,
    isStale: active && (isStale || invalidated) && data !== undefined,
    refetch,
  };
}
