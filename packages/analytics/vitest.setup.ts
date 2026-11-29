import { cleanup } from "@testing-library/react";
import { afterEach } from "vitest";

// recharts' ResponsiveContainer measures itself with ResizeObserver, which
// jsdom does not implement. A no-op stub is enough: the render tests assert
// on legends, empty states and tiles, never on pixel geometry.
if (typeof globalThis.ResizeObserver === "undefined") {
  class ResizeObserverStub {
    observe() {}
    unobserve() {}
    disconnect() {}
  }
  globalThis.ResizeObserver = ResizeObserverStub as unknown as typeof ResizeObserver;
}

afterEach(() => {
  cleanup();
});
