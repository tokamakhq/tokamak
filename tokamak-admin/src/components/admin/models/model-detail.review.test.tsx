// @vitest-environment jsdom
//
// The Models area through the mounted page and dialogs.
// Every service call is a test double, so each interleaving the review names
// is driven by hand with deferred responses.
import type { ReactNode } from "react";
import { afterEach, beforeAll, beforeEach, describe, expect, it, vi } from "vitest";
import { act, cleanup, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";

const svc = vi.hoisted(() => ({
  getModel: vi.fn(),
  listModels: vi.fn(),
  listSellPrices: vi.fn(),
  appendSellPrice: vi.fn(),
  previewSellPrice: vi.fn(),
  updateModel: vi.fn(),
  updateOffering: vi.fn(),
  mapOffering: vi.fn(),
  listDiscovery: vi.fn(),
  setUnlinkedOfferingPrice: vi.fn(),
}));
const providerModels = vi.hoisted(() => ({ listProviderModels: vi.fn() }));

vi.mock("@tanstack/react-router", () => ({
  Link: ({ children }: { children: ReactNode }) => <a href="#">{children}</a>,
  useNavigate: () => vi.fn(),
}));

vi.mock("@/services/admin-service", () => ({
  catalogAdminService: svc,
  providerModelService: providerModels,
  GoLiveRefusedError: class GoLiveRefusedError extends Error {},
}));

import { useCatalogAdminStore } from "@/stores/catalog-admin-store";
import { usePlatformRbacStore } from "@/stores/platform-rbac-store";
import { ModelPricing } from "../model-pricing";
import {
  STALE_OFFERING_NOTE,
  STALE_SELL_PRICE_NOTE,
  STALE_SELL_VERSION_CODE,
  STALE_UPSTREAM_CODE,
  STALE_UPSTREAM_PRICE_NOTE,
} from "./catalog-model";
import { MapOfferingDialog } from "./map-offering-dialog";
import { ModelDetail } from "./model-detail";

function deferred<T>() {
  let resolve!: (v: T) => void;
  let reject!: (e: unknown) => void;
  const promise = new Promise<T>((res, rej) => {
    resolve = res;
    reject = rej;
  });
  return { promise, resolve, reject };
}

function apiError(status: number, code: string, message = "refused"): Error {
  return Object.assign(new Error(message), { status, code });
}

const price = (micro: number): CatalogPricing => ({
  lines: [{ unit: "per_1k_prompt_tokens", amount_micro_usd: micro, currency: "USD" }],
});

function model(id: number, displayName = `Model ${id}`): CatalogModel {
  return {
    id,
    public_id: `m-${id}`,
    display_name: displayName,
    family: "",
    description: null,
    context_length: null,
    max_completion_tokens: null,
    supports_images: false,
    supports_embeddings: false,
    supports_reasoning: false,
    supports_instruct: false,
    supports_audio: false,
    supports_video: false,
    supports_tools: false,
    lifecycle: "draft",
  } as unknown as CatalogModel;
}

function offering(over: Partial<CatalogOffering> = {}): CatalogOffering {
  return {
    id: 9,
    public_id: "off_9",
    model_id: 1,
    provider_id: 5,
    provider_name: "Acme",
    provider_active: true,
    upstream_model_id: "up-a",
    active: true,
    eligible: true,
    route_position: 1,
    paused_at: null,
    paused_reason: null,
    missed_syncs: 0,
    token_limits: null,
    sell: { price: price(300), source: "override", version_id: 12 },
    cost: { price: price(100), source: "synced", version_id: 3 },
    ...over,
  };
}

function detail(id: number, displayName?: string, offerings: CatalogOffering[] = []): CatalogModelDetail {
  return { model: model(id, displayName), offerings: offerings.map((o) => ({ ...o, model_id: id })) };
}

function history(reason: string, versionId = 41): CatalogSellPriceHistory {
  return {
    default: [
      {
        id: versionId,
        model_id: 1,
        offering_id: null,
        price: price(100),
        effective_from: "2026-11-01T00:00:00Z",
        superseded_at: null,
        open: true,
        created_by: null,
        reason,
      },
    ],
    overrides: [],
  };
}

async function settle() {
  await act(async () => {
    await new Promise((r) => setTimeout(r, 0));
  });
}

beforeAll(() => {
  globalThis.ResizeObserver ??= class {
    observe() {}
    unobserve() {}
    disconnect() {}
  } as unknown as typeof ResizeObserver;
  Element.prototype.hasPointerCapture ??= () => false;
  Element.prototype.releasePointerCapture ??= () => {};
  Element.prototype.scrollIntoView ??= () => {};
});

beforeEach(() => {
  for (const fn of Object.values(svc)) fn.mockReset();
  providerModels.listProviderModels.mockReset();
  svc.listModels.mockResolvedValue({ data: [] });
  useCatalogAdminStore.getState().reset();
  usePlatformRbacStore.setState({
    permissions: new Set(["admin.models.manage"]),
    lastCheckedAt: Date.now(),
    lastError: null,
  });
});

afterEach(() => cleanup());

describe("model page reads and writes overlap safely (P2-5)", () => {
  it("shows only the newest sell-price history read", async () => {
    const user = userEvent.setup();
    svc.getModel.mockImplementation(async (id: number) => detail(id));
    const first = deferred<CatalogSellPriceHistory>();
    const second = deferred<CatalogSellPriceHistory>();
    svc.listSellPrices.mockReturnValueOnce(first.promise).mockReturnValueOnce(second.promise);

    render(<ModelDetail modelId={1} />);
    await screen.findByText("m-1");
    await user.click(screen.getByRole("button", { name: "Refresh" }));

    second.resolve(history("newer read", 42));
    expect(await screen.findByText("newer read")).toBeTruthy();
    first.resolve(history("older read", 41));
    await settle();
    expect(screen.queryByText("older read")).toBeNull();
    expect(screen.getByText("newer read")).toBeTruthy();
  });

  it("drops a model read sent before a write that has since succeeded", async () => {
    const user = userEvent.setup();
    svc.listSellPrices.mockResolvedValue(history("h"));
    svc.getModel.mockResolvedValueOnce(detail(1, "Before"));
    render(<ModelDetail modelId={1} />);
    await screen.findByText("Before");

    // A refresh is in flight; it read the model before the edit below.
    const preWrite = deferred<CatalogModelDetail>();
    svc.getModel.mockReturnValueOnce(preWrite.promise);
    await user.click(screen.getByRole("button", { name: "Refresh" }));

    await user.click(screen.getByRole("button", { name: "Edit attributes" }));
    const dialog = await screen.findByRole("dialog");
    const name = within(dialog).getByLabelText("Display name");
    await user.clear(name);
    await user.type(name, "Saved");
    await user.type(within(dialog).getByLabelText("Reason"), "rename");
    svc.updateModel.mockResolvedValueOnce(model(1, "Saved"));
    await user.click(within(dialog).getByRole("button", { name: "Save" }));
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
    expect(screen.getByText("Saved")).toBeTruthy();

    preWrite.resolve(detail(1, "Before"));
    await settle();
    expect(screen.queryByText("Before")).toBeNull();
    expect(screen.getByText("Saved")).toBeTruthy();
  });

  it("does not refresh the previous model into the page after the route moved on", async () => {
    const user = userEvent.setup();
    svc.getModel.mockImplementation(async (id: number) => detail(id));
    svc.listSellPrices.mockImplementation(async () => history("h"));
    const { rerender } = render(<ModelDetail modelId={1} />);
    await screen.findByText("m-1");
    await waitFor(() => expect(screen.getByRole("button", { name: "Set default price" }).hasAttribute("disabled")).toBe(false));

    await user.click(screen.getByRole("button", { name: "Set default price" }));
    const dialog = await screen.findByRole("dialog");
    await user.type(within(dialog).getByLabelText("Reason"), "new tariff");
    const write = deferred<unknown>();
    svc.appendSellPrice.mockReturnValueOnce(write.promise);
    await user.click(within(dialog).getByRole("button", { name: "Save price" }));

    rerender(<ModelDetail modelId={2} />);
    await screen.findByText("m-2");
    svc.getModel.mockClear();
    svc.listSellPrices.mockClear();

    write.resolve({});
    await settle();
    expect(svc.getModel).not.toHaveBeenCalledWith(1);
    expect(svc.listSellPrices).not.toHaveBeenCalledWith(1);
    expect(useCatalogAdminStore.getState().detailId).toBe(2);
    expect(screen.getByText("m-2")).toBeTruthy();
  });
});

describe("a stale sell-price editor (P2-6, P3-9)", () => {
  it("disables Preview while stale, and its reload refills the draft in place from the current version", async () => {
    const user = userEvent.setup();
    svc.getModel.mockImplementation(async (id: number) => detail(id));
    svc.listSellPrices.mockResolvedValue(history("h"));
    render(<ModelDetail modelId={1} />);
    await screen.findByText("m-1");
    await waitFor(() => expect(screen.getByRole("button", { name: "Set default price" }).hasAttribute("disabled")).toBe(false));

    await user.click(screen.getByRole("button", { name: "Set default price" }));
    const dialog = await screen.findByRole("dialog");
    await user.type(within(dialog).getByLabelText("Reason"), "r");
    svc.appendSellPrice.mockRejectedValueOnce(apiError(409, STALE_SELL_VERSION_CODE));
    await user.click(within(dialog).getByRole("button", { name: "Save price" }));

    expect(await within(dialog).findByText(STALE_SELL_PRICE_NOTE)).toBeTruthy();
    expect(within(dialog).getByRole("button", { name: "Preview the effect" }).hasAttribute("disabled")).toBe(true);

    // The history read fails: the editor must not close on the old price.
    svc.listSellPrices.mockRejectedValueOnce(new Error("history down"));
    await user.click(within(dialog).getByRole("button", { name: "Reload the current price" }));
    expect(await within(dialog).findByText(/Could not load the current price/)).toBeTruthy();
    expect(screen.getByRole("dialog")).toBe(dialog);
    expect(within(dialog).getByRole("button", { name: "Reload the current price" })).toBeTruthy();

    // Retry succeeds: the editor stays open, refilled from version 42, and
    // the next save is conditional on that version.
    svc.listSellPrices.mockResolvedValue(history("h2", 42));
    await user.click(within(dialog).getByRole("button", { name: "Reload the current price" }));
    await waitFor(() => expect(within(dialog).queryByText(STALE_SELL_PRICE_NOTE)).toBeNull());
    expect(screen.getByRole("dialog")).toBe(dialog);
    expect(within(dialog).getByRole("button", { name: "Preview the effect" }).hasAttribute("disabled")).toBe(false);
    svc.appendSellPrice.mockResolvedValueOnce({});
    await user.click(within(dialog).getByRole("button", { name: "Save price" }));
    await waitFor(() =>
      expect(svc.appendSellPrice).toHaveBeenLastCalledWith(1, {
        price: price(100),
        reason: "r",
        expected_open_version_id: 42,
      }),
    );
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
  });

  it("offers no default editor while the last history read failed", async () => {
    svc.getModel.mockImplementation(async (id: number) => detail(id));
    svc.listSellPrices.mockResolvedValueOnce(history("h"));
    const user = userEvent.setup();
    render(<ModelDetail modelId={1} />);
    await screen.findByText("h");
    svc.listSellPrices.mockRejectedValueOnce(new Error("history down"));
    svc.getModel.mockImplementation(async (id: number) => detail(id));
    await user.click(screen.getByRole("button", { name: "Refresh" }));
    await screen.findByText(/Could not load the sell prices/);
    expect(screen.getByRole("button", { name: "Set default price" }).hasAttribute("disabled")).toBe(true);
  });
});

describe("an override save pins the offering's upstream id (P2-4)", () => {
  it("sends expected_upstream_model_id and shows the reload prompt when the offering was remapped", async () => {
    const user = userEvent.setup();
    svc.getModel.mockImplementation(async (id: number) => detail(id, undefined, [offering()]));
    svc.listSellPrices.mockResolvedValue(history("h"));
    render(<ModelDetail modelId={1} />);
    await user.click(await screen.findByRole("button", { name: "Actions for up-a" }));
    await user.click(await screen.findByRole("menuitem", { name: "Set override price" }));
    const dialog = await screen.findByRole("dialog");
    await user.type(within(dialog).getByLabelText("Reason"), "r");
    svc.appendSellPrice.mockRejectedValueOnce(apiError(409, STALE_UPSTREAM_CODE));
    await user.click(within(dialog).getByRole("button", { name: "Save price" }));

    expect(await within(dialog).findByText(STALE_UPSTREAM_PRICE_NOTE)).toBeTruthy();
    expect(svc.appendSellPrice).toHaveBeenCalledWith(1, {
      offering_id: 9,
      price: price(300),
      reason: "r",
      expected_open_version_id: 12,
      expected_upstream_model_id: "up-a",
    });
  });
});

describe("keep a sync-paused offering paused (P2-7)", () => {
  it("submits paused:true with a reason for an offering sync paused", async () => {
    const user = userEvent.setup();
    const paused = offering({ paused_at: "2026-11-20T00:00:00Z", paused_reason: "missed_syncs", missed_syncs: 3 });
    svc.getModel.mockImplementation(async (id: number) => detail(id, undefined, [paused]));
    svc.listSellPrices.mockResolvedValue(history("h"));
    svc.updateOffering.mockResolvedValue({ ...paused, model_id: 1, paused_reason: "admin" });
    render(<ModelDetail modelId={1} />);
    await user.click(await screen.findByRole("button", { name: "Actions for up-a" }));
    await user.click(await screen.findByRole("menuitem", { name: "Keep paused" }));
    const dialog = await screen.findByRole("dialog", { name: "Keep the offering paused" });
    await user.type(within(dialog).getByLabelText("Reason"), "provider dropped it");
    await user.click(within(dialog).getByRole("button", { name: "Confirm" }));
    await waitFor(() =>
      expect(svc.updateOffering).toHaveBeenCalledWith(9, {
        paused: true,
        expected_upstream_model_id: "up-a",
        reason: "provider dropped it",
      }),
    );
  });

  it("is not offered for an offering an administrator paused", async () => {
    const user = userEvent.setup();
    const paused = offering({ paused_at: "2026-11-20T00:00:00Z", paused_reason: "admin" });
    svc.getModel.mockImplementation(async (id: number) => detail(id, undefined, [paused]));
    svc.listSellPrices.mockResolvedValue(history("h"));
    render(<ModelDetail modelId={1} />);
    await user.click(await screen.findByRole("button", { name: "Actions for up-a" }));
    expect(await screen.findByRole("menuitem", { name: "Resume" })).toBeTruthy();
    expect(screen.queryByRole("menuitem", { name: "Keep paused" })).toBeNull();
  });
});

describe("mapping a discovered row: create or remap (P2-3)", () => {
  const row: CatalogDiscoveredModel = {
    id: 70,
    provider_id: 5,
    upstream_model_id: "up-b",
    reported_price: null,
    reported_limits: null,
    suggested_model_public_id: null,
    offering_id: null,
    first_seen_at: "2026-11-20T00:00:00Z",
    last_seen_at: "2026-11-20T00:00:00Z",
    ignored_at: null,
    acknowledged_cost_version_id: null,
  };
  const existing = offering({ id: 9, provider_id: 5, upstream_model_id: "up-a" });
  const otherProvider = offering({ id: 11, provider_id: 6, upstream_model_id: "up-z" });

  async function open(onMapped = vi.fn()) {
    svc.listDiscovery.mockResolvedValue({ data: [row] });
    svc.mapOffering.mockResolvedValue({ ...existing, upstream_model_id: "up-b" });
    render(
      <MapOfferingDialog
        model={model(1)}
        offerings={[existing, otherProvider]}
        initialDiscoveredId={70}
        onOpenChange={() => {}}
        onMapped={onMapped}
      />,
    );
    return screen.findByRole("dialog");
  }

  it("creates a new offering by default, without an offering_id", async () => {
    const user = userEvent.setup();
    const onMapped = vi.fn();
    const dialog = await open(onMapped);
    await within(dialog).findByText("up-b");
    await user.type(within(dialog).getByLabelText("Reason"), "add");
    await user.click(within(dialog).getByRole("button", { name: "Map offering" }));
    await waitFor(() =>
      expect(svc.mapOffering).toHaveBeenCalledWith(1, { discovered_model_id: 70, reason: "add", active: false }),
    );
    expect(onMapped).toHaveBeenCalledWith(expect.anything(), false);
  });

  it("remaps an existing offering on the row's provider by its numeric id", async () => {
    const user = userEvent.setup();
    const onMapped = vi.fn();
    const dialog = await open(onMapped);
    await within(dialog).findByText("up-b");
    // Only offerings on the row's provider are offered as remap targets.
    expect(within(dialog).queryByText("up-z")).toBeNull();
    await user.click(within(dialog).getByRole("radio", { name: /existing offering up-a/ }));
    await user.type(within(dialog).getByLabelText("Reason"), "renamed upstream");
    await user.click(within(dialog).getByRole("button", { name: "Remap offering" }));
    await waitFor(() =>
      expect(svc.mapOffering).toHaveBeenCalledWith(1, {
        discovered_model_id: 70,
        reason: "renamed upstream",
        offering_id: 9,
        active: false,
      }),
    );
    expect(onMapped).toHaveBeenCalledWith(expect.anything(), true);
  });
});

describe("offerings with no model on the pricing page (P2-2)", () => {
  const unlinked = {
    id: "pm_20",
    offering_id: 20,
    provider_id: "prov_5",
    provider_vendor: "acme",
    model_public_id: "acme/a-very-long-routing-name",
    provider_original_model_id: "a-very-long-routing-name",
    model_display_name: "Long",
    category: "chat",
    pricing: { lines: [{ unit: "per_1k_prompt_tokens", amount_micro_usd: 100, currency: "USD" }] },
    active: true,
  } as unknown as ProviderModel;

  it("deactivates an unlinked offering through the guarded endpoint, with a reason", async () => {
    const user = userEvent.setup();
    providerModels.listProviderModels.mockResolvedValue({ data: [unlinked], total: 1 });
    svc.updateOffering.mockResolvedValue({});
    render(<ModelPricing />);
    await user.click(await screen.findByRole("button", { name: "Deactivate acme/a-very-long-routing-name" }));
    const dialog = await screen.findByRole("dialog");
    await user.type(within(dialog).getByLabelText("Reason"), "retire the alias");
    await user.click(within(dialog).getByRole("button", { name: "Deactivate" }));
    await waitFor(() =>
      expect(svc.updateOffering).toHaveBeenCalledWith(20, {
        active: false,
        expected_upstream_model_id: "a-very-long-routing-name",
        reason: "retire the alias",
      }),
    );
  });

  it("keeps a stale unlinked price editor open until the list was fetched again", async () => {
    const user = userEvent.setup();
    svc.setUnlinkedOfferingPrice.mockRejectedValueOnce(apiError(409, STALE_SELL_VERSION_CODE));
    providerModels.listProviderModels.mockResolvedValueOnce({ data: [unlinked], total: 1 });
    render(<ModelPricing />);
    await user.click(await screen.findByRole("button", { name: "Set the price of acme/a-very-long-routing-name" }));
    const dialog = await screen.findByRole("dialog");
    await user.type(within(dialog).getByLabelText("Reason"), "r");
    await user.click(within(dialog).getByRole("button", { name: "Save price" }));
    expect(await within(dialog).findByText(STALE_SELL_PRICE_NOTE)).toBeTruthy();

    providerModels.listProviderModels.mockRejectedValueOnce(new Error("list down"));
    await user.click(within(dialog).getByRole("button", { name: "Reload the current price" }));
    expect(await screen.findByText(/Could not load the current price/)).toBeTruthy();
    expect(screen.getByRole("dialog")).toBeTruthy();
  });

  it("is linked from the Models navigation", async () => {
    const { ADMIN_NAV } = await import("@/components/admin-shell");
    const models = ADMIN_NAV.flatMap((g) => g.items).find((i) => i.id === "models");
    expect(models?.children?.some((c) => c.to === "/models/pricing")).toBe(true);
  });
});

describe("Models access follows the manage API when the projection lacks the permission (D-C1)", () => {
  beforeEach(() => {
    usePlatformRbacStore.setState({ permissions: new Set(), lastCheckedAt: Date.now(), lastError: null });
    svc.listSellPrices.mockResolvedValue(history("h"));
    svc.getModel.mockImplementation(async (id: number) => detail(id));
  });

  it("shows the Models area when the manage read answers 200", async () => {
    svc.listModels.mockResolvedValue({ data: [] });
    render(<ModelDetail modelId={1} />);
    expect(await screen.findByText("m-1")).toBeTruthy();
    expect(svc.listModels).toHaveBeenCalled();
    expect(screen.queryByText("The model management permission is required.")).toBeNull();
  });

  it("shows the permission screen when the manage read answers 403", async () => {
    svc.listModels.mockRejectedValue(apiError(403, "", "forbidden"));
    render(<ModelDetail modelId={1} />);
    expect(await screen.findByText("The model management permission is required.")).toBeTruthy();
    expect(svc.getModel).not.toHaveBeenCalled();
  });

  it("offers the unlinked offering controls on the pricing page only after a 200", async () => {
    providerModels.listProviderModels.mockResolvedValue({
      data: [
        {
          id: "pm_20",
          offering_id: 20,
          provider_vendor: "acme",
          model_public_id: "acme/x",
          provider_original_model_id: "x",
          pricing: { lines: [] },
          active: true,
        },
      ],
      total: 1,
    });
    svc.listModels.mockRejectedValue(apiError(403, "", "forbidden"));
    render(<ModelPricing />);
    await screen.findByText("acme/x");
    await settle();
    expect(screen.queryByRole("button", { name: "Set the price of acme/x" })).toBeNull();
    cleanup();

    useCatalogAdminStore.getState().reset();
    svc.listModels.mockResolvedValue({ data: [] });
    render(<ModelPricing />);
    expect(await screen.findByRole("button", { name: "Set the price of acme/x" })).toBeTruthy();
  });
});

describe("offering confirmations are made for the upstream id they opened on", () => {
  it("refuses a pause once the offering was remapped, keeps the dialog open and reloads the page", async () => {
    const user = userEvent.setup();
    svc.getModel.mockImplementation(async (id: number) => detail(id, undefined, [offering()]));
    svc.listSellPrices.mockResolvedValue(history("h"));
    render(<ModelDetail modelId={1} />);
    await user.click(await screen.findByRole("button", { name: "Actions for up-a" }));
    await user.click(await screen.findByRole("menuitem", { name: "Pause" }));
    const dialog = await screen.findByRole("dialog", { name: "Pause the offering" });
    await user.type(within(dialog).getByLabelText("Reason"), "maintenance");

    // Meanwhile another administrator remapped the offering to up-b.
    svc.getModel.mockImplementation(async (id: number) =>
      detail(id, undefined, [offering({ upstream_model_id: "up-b" })]),
    );
    svc.updateOffering.mockRejectedValueOnce(apiError(409, STALE_UPSTREAM_CODE));
    svc.getModel.mockClear();
    await user.click(within(dialog).getByRole("button", { name: "Confirm" }));

    expect(await within(dialog).findByText(STALE_OFFERING_NOTE)).toBeTruthy();
    expect(svc.updateOffering).toHaveBeenCalledWith(9, {
      paused: true,
      expected_upstream_model_id: "up-a",
      reason: "maintenance",
    });
    expect(screen.getByRole("dialog")).toBe(dialog);
    expect(svc.getModel).toHaveBeenCalledWith(1);
    expect(await screen.findByText("up-b")).toBeTruthy();
  });

  it("pins the upstream id on an unlinked offering's activation and price", async () => {
    const user = userEvent.setup();
    const row = {
      id: "pm_20",
      offering_id: 20,
      provider_vendor: "acme",
      model_public_id: "acme/x",
      provider_original_model_id: "x",
      pricing: price(100),
      active: false,
    } as unknown as ProviderModel;
    providerModels.listProviderModels.mockResolvedValue({ data: [row], total: 1 });
    render(<ModelPricing />);

    await user.click(await screen.findByRole("button", { name: "Activate acme/x" }));
    let dialog = await screen.findByRole("dialog");
    expect(within(dialog).getByText(/set a complete price before activating it/)).toBeTruthy();
    await user.type(within(dialog).getByLabelText("Reason"), "go");
    svc.updateOffering.mockRejectedValueOnce(apiError(409, STALE_UPSTREAM_CODE));
    await user.click(within(dialog).getByRole("button", { name: "Activate" }));
    expect(await within(dialog).findByText(STALE_OFFERING_NOTE)).toBeTruthy();
    expect(svc.updateOffering).toHaveBeenCalledWith(20, { active: true, expected_upstream_model_id: "x", reason: "go" });
    await user.click(within(dialog).getByRole("button", { name: "Cancel" }));

    await user.click(await screen.findByRole("button", { name: "Set the price of acme/x" }));
    dialog = await screen.findByRole("dialog");
    await user.type(within(dialog).getByLabelText("Reason"), "r");
    svc.setUnlinkedOfferingPrice.mockRejectedValueOnce(apiError(409, STALE_UPSTREAM_CODE));
    await user.click(within(dialog).getByRole("button", { name: "Save price" }));
    expect(await within(dialog).findByText(STALE_UPSTREAM_PRICE_NOTE)).toBeTruthy();
    expect(svc.setUnlinkedOfferingPrice).toHaveBeenCalledWith(
      20,
      expect.objectContaining({ expected_upstream_model_id: "x" }),
    );
  });
});

// Opens offering 9's override editor and has its save refused as stale.
async function staleOverrideEditor(user: ReturnType<typeof userEvent.setup>) {
  svc.getModel.mockImplementation(async (id: number) => detail(id, undefined, [offering()]));
  svc.listSellPrices.mockResolvedValue(history("h"));
  render(<ModelDetail modelId={1} />);
  await user.click(await screen.findByRole("button", { name: "Actions for up-a" }));
  await user.click(await screen.findByRole("menuitem", { name: "Set override price" }));
  const dialog = await screen.findByRole("dialog");
  await user.type(within(dialog).getByLabelText("Reason"), "r");
  svc.appendSellPrice.mockRejectedValueOnce(apiError(409, STALE_SELL_VERSION_CODE));
  await user.click(within(dialog).getByRole("button", { name: "Save price" }));
  await within(dialog).findByText(STALE_SELL_PRICE_NOTE);
  return dialog;
}

// The override as another administrator left it: version 13, a new price
// and upstream id.
const republished = () =>
  offering({ upstream_model_id: "up-c", sell: { price: price(500), source: "override", version_id: 13 } });

// Saves the reloaded editor and checks the save is made for what its own
// reload read (version 13, upstream up-c, its price).
async function expectSavedAsReloaded(user: ReturnType<typeof userEvent.setup>, dialog: HTMLElement) {
  expect(screen.getByRole("dialog")).toBe(dialog);
  expect(within(dialog).queryByText(STALE_SELL_PRICE_NOTE)).toBeNull();
  expect(within(dialog).getByText(/Acme · up-c/)).toBeTruthy();
  svc.appendSellPrice.mockResolvedValueOnce({});
  await user.click(within(dialog).getByRole("button", { name: "Save price" }));
  await waitFor(() =>
    expect(svc.appendSellPrice).toHaveBeenLastCalledWith(1, {
      offering_id: 9,
      price: price(500),
      reason: "r",
      expected_open_version_id: 13,
      expected_upstream_model_id: "up-c",
    }),
  );
}

describe("a stale editor's reload reads its own scope and never closes the editor", () => {
  it("says the offering is no longer available, with only a Close button, when the model no longer has it", async () => {
    const user = userEvent.setup();
    const dialog = await staleOverrideEditor(user);

    svc.getModel.mockImplementation(async (id: number) => detail(id));
    await user.click(within(dialog).getByRole("button", { name: "Reload the current price" }));
    expect(await within(dialog).findByText(/This offering is no longer available/)).toBeTruthy();
    expect(screen.getByRole("dialog")).toBe(dialog);
    // The one button left is the footer's Close.
    const buttons = within(dialog).getAllByRole("button");
    expect(buttons.map((b) => b.textContent)).toEqual(["Close"]);
    await user.click(buttons[0]);
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
  });

  it("refills from its own read when a newer page read without the offering resolves first", async () => {
    const user = userEvent.setup();
    const dialog = await staleOverrideEditor(user);

    const reloadRead = deferred<CatalogModelDetail>();
    svc.getModel.mockReturnValueOnce(reloadRead.promise);
    await user.click(within(dialog).getByRole("button", { name: "Reload the current price" }));
    svc.getModel.mockReturnValueOnce(Promise.resolve(detail(1)));
    await act(async () => {
      await useCatalogAdminStore.getState().loadModel(1);
    });
    expect(useCatalogAdminStore.getState().detail?.offerings).toEqual([]);
    reloadRead.resolve(detail(1, undefined, [republished()]));
    await waitFor(() => expect(within(dialog).queryByText(STALE_SELL_PRICE_NOTE)).toBeNull());
    await expectSavedAsReloaded(user, dialog);
  });

  it("refills from its own read when that read resolves before a page read without the offering", async () => {
    const user = userEvent.setup();
    const dialog = await staleOverrideEditor(user);

    const reloadRead = deferred<CatalogModelDetail>();
    const pageRead = deferred<CatalogModelDetail>();
    svc.getModel.mockReturnValueOnce(reloadRead.promise).mockReturnValueOnce(pageRead.promise);
    await user.click(within(dialog).getByRole("button", { name: "Reload the current price" }));
    let page!: Promise<void>;
    act(() => {
      page = useCatalogAdminStore.getState().loadModel(1);
    });
    reloadRead.resolve(detail(1, undefined, [republished()]));
    await waitFor(() => expect(within(dialog).queryByText(STALE_SELL_PRICE_NOTE)).toBeNull());
    await act(async () => {
      pageRead.resolve(detail(1));
      await page;
    });
    expect(useCatalogAdminStore.getState().detail?.offerings).toEqual([]);
    await expectSavedAsReloaded(user, dialog);
  });

  it("keeps an override editor open when the model read fails, whatever another read left in the store", async () => {
    const user = userEvent.setup();
    svc.getModel.mockImplementation(async (id: number) => detail(id, undefined, [offering()]));
    svc.listSellPrices.mockResolvedValue(history("h"));
    render(<ModelDetail modelId={1} />);
    await user.click(await screen.findByRole("button", { name: "Actions for up-a" }));
    await user.click(await screen.findByRole("menuitem", { name: "Set override price" }));
    const dialog = await screen.findByRole("dialog");
    await user.type(within(dialog).getByLabelText("Reason"), "r");
    svc.appendSellPrice.mockRejectedValueOnce(apiError(409, STALE_SELL_VERSION_CODE));
    await user.click(within(dialog).getByRole("button", { name: "Save price" }));
    await within(dialog).findByText(STALE_SELL_PRICE_NOTE);

    // The reload's own read fails, but a newer read (the Refresh button's)
    // succeeds and leaves the store "ready": the editor must not trust it.
    const reloadRead = deferred<CatalogModelDetail>();
    svc.getModel.mockReturnValueOnce(reloadRead.promise);
    await user.click(within(dialog).getByRole("button", { name: "Reload the current price" }));
    await act(async () => {
      await useCatalogAdminStore.getState().loadModel(1);
    });
    expect(useCatalogAdminStore.getState().detailStatus).toBe("ready");
    reloadRead.reject(new Error("model down"));
    expect(await within(dialog).findByText(/Could not load the current price/)).toBeTruthy();
    expect(screen.getByRole("dialog")).toBe(dialog);
  });

  it("keeps the unlinked price editor open when the reloaded list no longer holds the offering", async () => {
    const user = userEvent.setup();
    const row = {
      id: "pm_20",
      offering_id: 20,
      provider_vendor: "acme",
      model_public_id: "acme/x",
      provider_original_model_id: "x",
      pricing: price(100),
      active: true,
    } as unknown as ProviderModel;
    providerModels.listProviderModels.mockResolvedValueOnce({ data: [row], total: 1 });
    render(<ModelPricing />);
    await user.click(await screen.findByRole("button", { name: "Set the price of acme/x" }));
    const dialog = await screen.findByRole("dialog");
    await user.type(within(dialog).getByLabelText("Reason"), "r");
    svc.setUnlinkedOfferingPrice.mockRejectedValueOnce(apiError(409, STALE_SELL_VERSION_CODE));
    await user.click(within(dialog).getByRole("button", { name: "Save price" }));
    await within(dialog).findByText(STALE_SELL_PRICE_NOTE);

    // The offering was linked to a model meanwhile: it is no longer a row
    // with no model.
    providerModels.listProviderModels.mockResolvedValueOnce({
      data: [{ ...row, model_catalog_id: "acme/x" }],
      total: 1,
    });
    await user.click(within(dialog).getByRole("button", { name: "Reload the current price" }));
    expect(await within(dialog).findByText(/no longer listed as an offering with no model/)).toBeTruthy();
    expect(screen.getByRole("dialog")).toBe(dialog);
  });
});

describe("a remap choice survives a refresh that drops its target", () => {
  it("shows the chosen offering as unavailable and never sends the create shape", async () => {
    const user = userEvent.setup();
    const row: CatalogDiscoveredModel = {
      id: 70,
      provider_id: 5,
      upstream_model_id: "up-b",
      reported_price: null,
      reported_limits: null,
      suggested_model_public_id: null,
      offering_id: null,
      first_seen_at: "2026-11-20T00:00:00Z",
      last_seen_at: "2026-11-20T00:00:00Z",
      ignored_at: null,
      acknowledged_cost_version_id: null,
    };
    const existing = offering({ id: 9, provider_id: 5, upstream_model_id: "up-a" });
    svc.listDiscovery.mockResolvedValue({ data: [row] });
    const props = {
      model: model(1),
      initialDiscoveredId: 70,
      onOpenChange: () => {},
      onMapped: vi.fn(),
    };
    const { rerender } = render(<MapOfferingDialog {...props} offerings={[existing]} />);
    const dialog = await screen.findByRole("dialog");
    await within(dialog).findByText("up-b");
    await user.click(within(dialog).getByRole("radio", { name: /existing offering up-a/ }));
    await user.type(within(dialog).getByLabelText("Reason"), "renamed upstream");

    // The parent's refresh no longer lists offering 9.
    rerender(<MapOfferingDialog {...props} offerings={[]} />);
    expect(await within(dialog).findByText(/is no longer available on this provider/)).toBeTruthy();
    const submit = within(dialog).getByRole("button", { name: "Remap offering" });
    expect(submit.hasAttribute("disabled")).toBe(true);
    await user.click(submit);
    expect(svc.mapOffering).not.toHaveBeenCalled();

    // A deliberate new choice enables it again.
    await user.click(within(dialog).getByRole("radio", { name: "A new offering" }));
    await user.click(within(dialog).getByRole("button", { name: "Map offering" }));
    await waitFor(() =>
      expect(svc.mapOffering).toHaveBeenCalledWith(1, {
        discovered_model_id: 70,
        reason: "renamed upstream",
        active: false,
      }),
    );
  });

  it("keeps an invalidated choice invalid when its offering returns under another upstream id", async () => {
    const user = userEvent.setup();
    const row: CatalogDiscoveredModel = {
      id: 70,
      provider_id: 5,
      upstream_model_id: "up-b",
      reported_price: null,
      reported_limits: null,
      suggested_model_public_id: null,
      offering_id: null,
      first_seen_at: "2026-11-20T00:00:00Z",
      last_seen_at: "2026-11-20T00:00:00Z",
      ignored_at: null,
      acknowledged_cost_version_id: null,
    };
    svc.listDiscovery.mockResolvedValue({ data: [row] });
    const props = {
      model: model(1),
      initialDiscoveredId: 70,
      onOpenChange: () => {},
      onMapped: vi.fn(),
    };
    const { rerender } = render(
      <MapOfferingDialog {...props} offerings={[offering({ id: 9, provider_id: 5, upstream_model_id: "up-a" })]} />,
    );
    const dialog = await screen.findByRole("dialog");
    await within(dialog).findByText("up-b");
    await user.click(within(dialog).getByRole("radio", { name: /existing offering up-a/ }));
    await user.type(within(dialog).getByLabelText("Reason"), "renamed upstream");

    rerender(<MapOfferingDialog {...props} offerings={[]} />);
    await within(dialog).findByText(/is no longer available on this provider/);

    // Offering 9 returns unchanged: the choice still waits for a new pick.
    rerender(
      <MapOfferingDialog {...props} offerings={[offering({ id: 9, provider_id: 5, upstream_model_id: "up-a" })]} />,
    );
    await settle();
    expect(within(dialog).getByText(/is no longer available on this provider/)).toBeTruthy();
    expect(within(dialog).getByRole("button", { name: "Remap offering" }).hasAttribute("disabled")).toBe(true);

    // Offering 9 returns, now forwarding to up-c: the choice stays invalid.
    rerender(
      <MapOfferingDialog {...props} offerings={[offering({ id: 9, provider_id: 5, upstream_model_id: "up-c" })]} />,
    );
    await settle();
    expect(within(dialog).getByText(/is no longer available on this provider/)).toBeTruthy();
    const submit = within(dialog).getByRole("button", { name: "Remap offering" });
    expect(submit.hasAttribute("disabled")).toBe(true);
    await user.click(submit);
    expect(svc.mapOffering).not.toHaveBeenCalled();

    // A new selection of the offering as it is now enables it.
    await user.click(within(dialog).getByRole("radio", { name: /existing offering up-c/ }));
    await user.click(within(dialog).getByRole("button", { name: "Remap offering" }));
    await waitFor(() =>
      expect(svc.mapOffering).toHaveBeenCalledWith(1, {
        discovered_model_id: 70,
        reason: "renamed upstream",
        offering_id: 9,
        active: false,
      }),
    );
  });

  it("invalidates a choice whose offering's upstream id changed under it", async () => {
    const user = userEvent.setup();
    const row = {
      id: 70,
      provider_id: 5,
      upstream_model_id: "up-b",
      reported_price: null,
      reported_limits: null,
      suggested_model_public_id: null,
      offering_id: null,
      first_seen_at: "2026-11-20T00:00:00Z",
      last_seen_at: "2026-11-20T00:00:00Z",
      ignored_at: null,
      acknowledged_cost_version_id: null,
    } as CatalogDiscoveredModel;
    svc.listDiscovery.mockResolvedValue({ data: [row] });
    const props = { model: model(1), initialDiscoveredId: 70, onOpenChange: () => {}, onMapped: vi.fn() };
    const { rerender } = render(
      <MapOfferingDialog {...props} offerings={[offering({ id: 9, provider_id: 5, upstream_model_id: "up-a" })]} />,
    );
    const dialog = await screen.findByRole("dialog");
    await within(dialog).findByText("up-b");
    await user.click(within(dialog).getByRole("radio", { name: /existing offering up-a/ }));
    await user.type(within(dialog).getByLabelText("Reason"), "r");

    rerender(
      <MapOfferingDialog {...props} offerings={[offering({ id: 9, provider_id: 5, upstream_model_id: "up-c" })]} />,
    );
    expect(await within(dialog).findByText(/is no longer available on this provider/)).toBeTruthy();
    expect(within(dialog).getByRole("button", { name: "Remap offering" }).hasAttribute("disabled")).toBe(true);

    // It comes back to up-a: the choice still waits for a new pick.
    rerender(
      <MapOfferingDialog {...props} offerings={[offering({ id: 9, provider_id: 5, upstream_model_id: "up-a" })]} />,
    );
    await settle();
    expect(within(dialog).getByText(/is no longer available on this provider/)).toBeTruthy();
    const submit = within(dialog).getByRole("button", { name: "Remap offering" });
    expect(submit.hasAttribute("disabled")).toBe(true);
    await user.click(submit);
    expect(svc.mapOffering).not.toHaveBeenCalled();
  });
});

describe("the attributes editor sends only what its operator changed", () => {
  // Another administrator's save, delivered by a refresh while the editor is open.
  const theirs = (): CatalogModelDetail => ({ model: { ...model(1), description: "Theirs" }, offerings: [] });

  async function openEditor() {
    const user = userEvent.setup();
    svc.listSellPrices.mockResolvedValue(history("h"));
    svc.getModel.mockResolvedValueOnce(detail(1));
    render(<ModelDetail modelId={1} />);
    await screen.findByText("m-1");
    await user.click(screen.getByRole("button", { name: "Edit attributes" }));
    const dialog = await screen.findByRole("dialog");
    return { user, dialog };
  }

  async function refreshDelivers(next: CatalogModelDetail) {
    svc.getModel.mockResolvedValueOnce(next);
    await act(async () => {
      await useCatalogAdminStore.getState().loadModel(1);
    });
  }

  it("does not send back a field another administrator saved meanwhile", async () => {
    const { user, dialog } = await openEditor();
    await refreshDelivers(theirs());

    const name = within(dialog).getByLabelText("Display name");
    await user.clear(name);
    await user.type(name, "Mine");
    await user.type(within(dialog).getByLabelText("Reason"), "rename");
    svc.updateModel.mockResolvedValueOnce({ ...model(1, "Mine"), description: "Theirs" });
    await user.click(within(dialog).getByRole("button", { name: "Save" }));

    await waitFor(() => expect(svc.updateModel).toHaveBeenCalledTimes(1));
    expect(svc.updateModel).toHaveBeenCalledWith(1, { display_name: "Mine", reason: "rename" });
  });

  it("refuses to overwrite a field both operators edited until the editor reloads", async () => {
    const { user, dialog } = await openEditor();
    await user.type(within(dialog).getByLabelText("Description"), "Mine");
    await user.type(within(dialog).getByLabelText("Reason"), "describe");
    await refreshDelivers(theirs());

    const alert = await within(dialog).findByText(/Another administrator changed description/);
    expect(alert).toBeTruthy();
    const save = within(dialog).getByRole("button", { name: "Save" });
    expect(save.hasAttribute("disabled")).toBe(true);
    await user.click(save);
    expect(svc.updateModel).not.toHaveBeenCalled();

    await user.click(within(dialog).getByRole("button", { name: "Reload" }));
    expect((within(dialog).getByLabelText("Description") as HTMLTextAreaElement).value).toBe("Theirs");
    expect(within(dialog).queryByText(/Another administrator changed/)).toBeNull();
  });
});

describe("the attributes editor compares and sends the operator's raw text", () => {
  // A description whose leading and trailing whitespace is significant.
  const indented = "    code\n";

  async function openOn(description: string) {
    const user = userEvent.setup();
    svc.listSellPrices.mockResolvedValue(history("h"));
    svc.getModel.mockResolvedValueOnce({ model: { ...model(1), description }, offerings: [] });
    render(<ModelDetail modelId={1} />);
    await screen.findByText("m-1");
    await user.click(screen.getByRole("button", { name: "Edit attributes" }));
    const dialog = await screen.findByRole("dialog");
    return { user, dialog };
  }

  it("sends only the display name when an indented description was left untouched", async () => {
    const { user, dialog } = await openOn(indented);
    const name = within(dialog).getByLabelText("Display name");
    await user.clear(name);
    await user.type(name, "Mine");
    await user.type(within(dialog).getByLabelText("Reason"), "rename");
    svc.updateModel.mockResolvedValueOnce({ ...model(1, "Mine"), description: indented });
    await user.click(within(dialog).getByRole("button", { name: "Save" }));

    await waitFor(() => expect(svc.updateModel).toHaveBeenCalledTimes(1));
    expect(svc.updateModel).toHaveBeenCalledWith(1, { display_name: "Mine", reason: "rename" });
  });

  it("sends an edited description exactly as typed", async () => {
    const { user, dialog } = await openOn(indented);
    await user.type(within(dialog).getByLabelText("Description"), "  more{enter}");
    await user.type(within(dialog).getByLabelText("Reason"), "describe");
    svc.updateModel.mockResolvedValueOnce({ ...model(1), description: `${indented}  more\n` });
    await user.click(within(dialog).getByRole("button", { name: "Save" }));

    await waitFor(() => expect(svc.updateModel).toHaveBeenCalledTimes(1));
    expect(svc.updateModel).toHaveBeenCalledWith(1, { description: `${indented}  more\n`, reason: "describe" });
  });
});

describe("the attributes editor sends only fields the operator changed, for every field", () => {
  // A stored feature flag and public id with whitespace nobody typed in this editor.
  const stored = { public_id: " m-1 ", requires_feature_flag: "  previewmodel  " };

  async function openEditor() {
    const user = userEvent.setup();
    svc.listSellPrices.mockResolvedValue(history("h"));
    svc.getModel.mockResolvedValueOnce({ model: { ...model(1), ...stored }, offerings: [] });
    render(<ModelDetail modelId={1} />);
    await screen.findByRole("button", { name: "Edit attributes" });
    await user.click(screen.getByRole("button", { name: "Edit attributes" }));
    const dialog = await screen.findByRole("dialog");
    return { user, dialog };
  }

  async function save(user: ReturnType<typeof userEvent.setup>, dialog: HTMLElement, reason: string) {
    await user.type(within(dialog).getByLabelText("Reason"), reason);
    svc.updateModel.mockResolvedValueOnce({ ...model(1), ...stored });
    await user.click(within(dialog).getByRole("button", { name: "Save" }));
    await waitFor(() => expect(svc.updateModel).toHaveBeenCalledTimes(1));
  }

  it("leaves an untouched padded feature flag and public id out of a name-only PATCH", async () => {
    const { user, dialog } = await openEditor();
    const name = within(dialog).getByLabelText("Display name");
    await user.clear(name);
    await user.type(name, "Mine");
    await save(user, dialog, "rename");
    expect(svc.updateModel).toHaveBeenCalledWith(1, { display_name: "Mine", reason: "rename" });
  });

  it("sends an explicit edit of the feature flag", async () => {
    const { user, dialog } = await openEditor();
    const flag = within(dialog).getByLabelText("Requires feature flag");
    await user.clear(flag);
    await user.type(flag, "beta");
    await save(user, dialog, "gate");
    expect(svc.updateModel).toHaveBeenCalledWith(1, { requires_feature_flag: "beta", reason: "gate" });
  });

  it("sends an explicit clear of the feature flag", async () => {
    const { user, dialog } = await openEditor();
    await user.clear(within(dialog).getByLabelText("Requires feature flag"));
    await save(user, dialog, "ungate");
    expect(svc.updateModel).toHaveBeenCalledWith(1, { requires_feature_flag: "", reason: "ungate" });
  });
});
