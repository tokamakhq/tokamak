import { useCallback, useEffect, useRef, useState } from "react";

import { errorMessage } from "./capture-access";

// Cursor pagination for the capture lists: the first page loads whenever the
// query key changes, "Load more" appends the next page, and an answer for a
// key that is no longer current is dropped (a filter change mid-flight never
// splices two queries' rows together).

export interface CursorPage<T, E> {
  rows: T[];
  nextCursor: string | null;
  extra?: E;
}

export function useCursorList<T, E = undefined>(key: string | null, load: (cursor: string | null) => Promise<CursorPage<T, E>>) {
  const loadRef = useRef(load);
  useEffect(() => {
    loadRef.current = load;
  });
  const [nonce, setNonce] = useState(0);
  // The state carries the key and attempt it answers; a first page is
  // "loading" exactly while those differ from the current ones, so the effect
  // never has to set state before its fetch resolves.
  const [state, setState] = useState<{ key: string | null; nonce: number; rows: T[]; next: string | null; extra?: E; more: boolean; error: string | null }>({ key: null, nonce: -1, rows: [], next: null, more: false, error: null });
  const current = useRef<string | null>(null);

  useEffect(() => {
    current.current = key;
    if (key === null) return;
    let cancelled = false;
    loadRef.current(null).then(
      (page) => {
        if (!cancelled) setState({ key, nonce, rows: page.rows, next: page.nextCursor, extra: page.extra, more: false, error: null });
      },
      (err: unknown) => {
        if (!cancelled) setState({ key, nonce, rows: [], next: null, more: false, error: errorMessage(err) });
      },
    );
    return () => {
      cancelled = true;
    };
  }, [key, nonce]);

  // The latest state, read by loadMore without re-creating it every render
  // (and without starting a fetch inside a state updater).
  const snapshot = useRef(state);
  useEffect(() => {
    snapshot.current = state;
  });
  const loadMore = useCallback(() => {
    const s = snapshot.current;
    const k = s.key;
    if (!s.next || s.more || k !== current.current) return;
    setState((p) => ({ ...p, more: true, error: null }));
    loadRef.current(s.next).then(
      (page) => {
        if (current.current === k) setState((p) => (p.key === k ? { ...p, rows: [...p.rows, ...page.rows], next: page.nextCursor, more: false } : p));
      },
      (err: unknown) => {
        if (current.current === k) setState((p) => (p.key === k ? { ...p, more: false, error: errorMessage(err) } : p));
      },
    );
  }, []);

  const fresh = key !== null && state.key === key && state.nonce === nonce;
  return {
    rows: fresh ? state.rows : [],
    extra: fresh ? state.extra : undefined,
    hasMore: fresh && state.next !== null,
    loading: key !== null && (!fresh || state.more),
    error: fresh ? state.error : null,
    loadMore,
    reload: useCallback(() => setNonce((n) => n + 1), []),
  };
}
