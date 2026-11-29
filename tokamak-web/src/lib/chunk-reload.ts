// Route components are code-split, so a tab opened before a deploy asks for
// chunk files the new release no longer serves (nginx answers a missing hashed
// asset with an uncached 404). Vite reports that as `vite:preloadError`; the
// fix is to load the current index.html once. The timestamp guard stops a
// chunk that is missing from the CURRENT release from reloading in a loop: a
// second failure inside the window is left to surface as the route's error.

const RELOAD_KEY = "tokamak:chunk-reload-at";
export const CHUNK_RELOAD_WINDOW_MS = 10_000;

interface ChunkReloadTarget {
  addEventListener(type: string, listener: (event: Event) => void): void;
  location: { reload(): void };
}

type ReloadStore = Pick<Storage, "getItem" | "setItem">;

function sessionStore(): ReloadStore | null {
  try {
    return window.sessionStorage;
  } catch {
    return null;
  }
}

/** shouldReloadForChunkError records and allows one reload per window. */
export function shouldReloadForChunkError(store: ReloadStore | null, now: number): boolean {
  if (!store) return false;
  try {
    const recorded = store.getItem(RELOAD_KEY);
    const last = recorded === null ? Number.NaN : Number(recorded);
    if (Number.isFinite(last) && now - last >= 0 && now - last < CHUNK_RELOAD_WINDOW_MS) return false;
    store.setItem(RELOAD_KEY, String(now));
    return true;
  } catch {
    return false;
  }
}

export function installChunkReload(
  target: ChunkReloadTarget = window,
  store: ReloadStore | null = sessionStore(),
  now: () => number = Date.now,
): void {
  target.addEventListener("vite:preloadError", (event) => {
    if (!shouldReloadForChunkError(store, now())) return;
    event.preventDefault();
    target.location.reload();
  });
}
