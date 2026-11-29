import { afterEach, beforeEach, expect, it, vi } from "vitest";

const read = vi.hoisted(() => vi.fn());
vi.mock("@/lib/api-client", () => ({ fetchJsonWithAuth: read }));

import { organizationService } from "./organization-service";

beforeEach(() => {
  vi.useFakeTimers();
  read.mockReset();
  vi.spyOn(AbortSignal, "timeout").mockImplementation((delay) => {
    const controller = new AbortController();
    setTimeout(() => controller.abort(new DOMException("Organization read timed out", "TimeoutError")), delay);
    return controller.signal;
  });
  read.mockImplementation((_url: string, options: RequestInit) => new Promise<unknown>((_resolve, reject) => {
    options.signal?.addEventListener("abort", () => reject(options.signal?.reason), { once: true });
  }));
});

afterEach(() => { vi.useRealTimers(); vi.restoreAllMocks(); });

it("bounds a stalled membership list to ten seconds", async () => {
  const request = organizationService.listMine();
  const rejection = expect(request).rejects.toMatchObject({ name: "TimeoutError" });
  await vi.advanceTimersByTimeAsync(10_000);
  await rejection;
  expect(read).toHaveBeenCalledOnce();
});

it("cancels a membership list when its repair session is superseded", async () => {
  const controller = new AbortController();
  const request = organizationService.listMine(controller.signal);
  const rejection = expect(request).rejects.toMatchObject({ name: "AbortError" });
  controller.abort();
  await rejection;
});
