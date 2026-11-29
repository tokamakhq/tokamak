import { describe, expect, it, vi } from "vitest";

import { CHUNK_RELOAD_WINDOW_MS, installChunkReload, shouldReloadForChunkError } from "./chunk-reload";

function memoryStore() {
  const data = new Map<string, string>();
  return {
    getItem: (key: string) => data.get(key) ?? null,
    setItem: (key: string, value: string) => void data.set(key, value),
  };
}

function fakeWindow() {
  const listeners: Array<(event: Event) => void> = [];
  return {
    listeners,
    reload: vi.fn(),
    target: {
      addEventListener: (_type: string, listener: (event: Event) => void) => void listeners.push(listener),
      location: { reload: () => undefined },
    },
  };
}

describe("chunk reload guard", () => {
  it("allows one reload per window", () => {
    const store = memoryStore();
    expect(shouldReloadForChunkError(store, 1_000)).toBe(true);
    expect(shouldReloadForChunkError(store, 1_000 + CHUNK_RELOAD_WINDOW_MS - 1)).toBe(false);
    expect(shouldReloadForChunkError(store, 1_000 + CHUNK_RELOAD_WINDOW_MS)).toBe(true);
  });

  it("never reloads without session storage", () => {
    expect(shouldReloadForChunkError(null, 1_000)).toBe(false);
  });

  it("reloads once on a preload error and then lets the error surface", () => {
    const win = fakeWindow();
    win.target.location.reload = win.reload;
    installChunkReload(win.target, memoryStore(), () => 5_000);
    const first = { preventDefault: vi.fn() } as unknown as Event;
    const second = { preventDefault: vi.fn() } as unknown as Event;
    win.listeners[0](first);
    win.listeners[0](second);
    expect(win.reload).toHaveBeenCalledTimes(1);
    expect(first.preventDefault).toHaveBeenCalledTimes(1);
    expect(second.preventDefault).not.toHaveBeenCalled();
  });
});
