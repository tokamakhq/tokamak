import { expect, it, vi } from "vitest";
import { fetchAllPages } from "./fetch-all-pages";

function source(total: number) {
  const rows = Array.from({ length: total }, (_, i) => i);
  let inFlight = 0;
  let peak = 0;
  const fetchPage = vi.fn(async (offset: number, limit: number) => {
    inFlight += 1;
    peak = Math.max(peak, inFlight);
    await new Promise((resolve) => setTimeout(resolve, 5 * ((offset / limit) % 3)));
    inFlight -= 1;
    return { data: rows.slice(offset, offset + limit), total };
  });
  return { fetchPage, peak: () => peak };
}

it("reads every page in offset order with bounded concurrency", async () => {
  const { fetchPage, peak } = source(950);
  const rows = await fetchAllPages(fetchPage, { limit: 100, maxPages: 50, concurrency: 4 });
  expect(rows).toEqual(Array.from({ length: 950 }, (_, i) => i));
  expect(fetchPage).toHaveBeenCalledTimes(10);
  expect(fetchPage.mock.calls[0]).toEqual([0, 100]);
  expect(peak()).toBeLessThanOrEqual(4);
});

it("stops after the first page when it holds everything", async () => {
  const { fetchPage } = source(40);
  await expect(fetchAllPages(fetchPage, { limit: 100, maxPages: 50 })).resolves.toHaveLength(40);
  expect(fetchPage).toHaveBeenCalledTimes(1);
});

it("keeps the page cap", async () => {
  const { fetchPage } = source(1000);
  await expect(fetchAllPages(fetchPage, { limit: 100, maxPages: 3 })).resolves.toHaveLength(300);
  expect(fetchPage).toHaveBeenCalledTimes(3);
});

it("fails when any page fails", async () => {
  const fetchPage = vi.fn(async (offset: number) => {
    if (offset === 200) throw new Error("boom");
    return { data: [offset], total: 300 };
  });
  await expect(fetchAllPages(fetchPage, { limit: 100, maxPages: 50 })).rejects.toThrow("boom");
});
