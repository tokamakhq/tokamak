import { beforeEach, describe, expect, it, vi } from "vitest";

const { fetchJson, fetchRaw } = vi.hoisted(() => ({ fetchJson: vi.fn(), fetchRaw: vi.fn() }));
vi.mock("@/lib/api-client", async (importOriginal) => ({
  ...(await importOriginal<typeof import("@/lib/api-client")>()),
  fetchJsonWithAuth: (...args: unknown[]) => fetchJson(...args),
  fetchWithAuth: (...args: unknown[]) => fetchRaw(...args),
}));

import { ApiError } from "@/lib/api-client";
import { downloadName, eventQuery, guardrailService, isFeatureDisabled, isVersionConflict } from "./guardrail-service";

const call = (i = -1) => {
  const c = fetchJson.mock.calls.at(i)!;
  const url = new URL(c[0] as string, "http://localhost");
  const init = (c[1] ?? {}) as { method?: string; body?: string };
  return { url, path: url.pathname, params: url.searchParams, method: init.method ?? "GET", body: init.body ? JSON.parse(init.body) : undefined };
};

beforeEach(() => {
  fetchJson.mockReset().mockResolvedValue({ data: {} });
  fetchRaw.mockReset();
});

describe("eventQuery", () => {
  it("drops unset and empty filters", () => {
    expect(eventQuery({ days: 7, policy_id: "", action: "", stage: "input", before: undefined, limit: 50 })).toBe("?days=7&stage=input&limit=50");
    expect(eventQuery({})).toBe("");
  });
});

describe("guardrail service requests", () => {
  it("reads the overview and fills an empty policy list", async () => {
    fetchJson.mockResolvedValue({ data: { feature_enabled: false, enforcement: "enforce", cloak_available: true, policies: null } });
    const ov = await guardrailService.overview();
    expect(call().path).toBe("/v1/admin/active-org/guardrails");
    expect(ov.policies).toEqual([]);
    expect(ov.feature_enabled).toBe(false);
  });

  it("creates, updates with the version, deletes and sets the default", async () => {
    const input = { name: "acme-default", description: "", enabled: true, is_default: true, rules: [], allow_unscreened_voice: false };
    fetchJson.mockResolvedValue({ data: { id: "grd_1", version: 1 } });
    expect((await guardrailService.create(input)).id).toBe("grd_1");
    expect(call().method).toBe("POST");
    expect(call().body).toEqual(input);

    await guardrailService.update("grd_1", { ...input, version: 3, note: "tighten" });
    expect(call().path).toBe("/v1/admin/active-org/guardrails/grd_1");
    expect(call().method).toBe("PUT");
    expect(call().body.version).toBe(3);
    expect(call().body.note).toBe("tighten");

    fetchJson.mockResolvedValue(undefined);
    await guardrailService.remove("grd_1");
    expect(call().method).toBe("DELETE");
    await guardrailService.makeDefault("grd_1");
    expect(call().path).toBe("/v1/admin/active-org/guardrails/grd_1/default");
    expect(call().method).toBe("POST");
  });

  it("reverts and reads history", async () => {
    fetchJson.mockResolvedValue({ data: null });
    expect(await guardrailService.history("grd_1")).toEqual([]);
    expect(call().path).toBe("/v1/admin/active-org/guardrails/grd_1/history");
    fetchJson.mockResolvedValue({ data: { id: "grd_1", version: 5 } });
    await guardrailService.revert("grd_1", 2);
    expect(call().path).toBe("/v1/admin/active-org/guardrails/grd_1/revert");
    expect(call().body).toEqual({ version: 2 });
  });

  it("runs the sandbox against a saved policy", async () => {
    fetchJson.mockResolvedValue({ data: { action: "mask", matches: null, output: "x", truncated: false, elapsed_us: 12 } });
    const res = await guardrailService.test({ policy_id: "grd_1", format: "messages", input: "{}" });
    expect(call().path).toBe("/v1/admin/active-org/guardrails/test");
    expect(call().body).toEqual({ policy_id: "grd_1", format: "messages", input: "{}" });
    expect(res.matches).toEqual([]);
  });

  it("binds a key with its name and unbinds it", async () => {
    fetchJson.mockResolvedValue(undefined);
    await guardrailService.bind("key/1", "grd_2", "ci-agent");
    expect(call().path).toBe("/v1/admin/active-org/guardrails/bindings/key%2F1");
    expect(call().method).toBe("PUT");
    expect(call().body).toEqual({ policy_id: "grd_2", key_name: "ci-agent" });
    await guardrailService.unbind("key_1");
    expect(call().method).toBe("DELETE");
  });

  it("pages events by cursor and stops at a short page", async () => {
    fetchJson.mockResolvedValue({ data: [{ id: "gev_1" }, { id: "gev_2" }], next_cursor: "41" });
    const full = await guardrailService.events({ days: 7, action: "block", limit: 2 });
    expect(call().path).toBe("/v1/admin/active-org/guardrails/events");
    expect(call().params.get("action")).toBe("block");
    expect(full.nextCursor).toBe("41");

    fetchJson.mockResolvedValue({ data: [{ id: "gev_3" }], next_cursor: "40" });
    const last = await guardrailService.events({ days: 7, before: "41", limit: 2 });
    expect(call().params.get("before")).toBe("41");
    expect(last.nextCursor).toBeNull();

    fetchJson.mockResolvedValue({ data: null, next_cursor: "" });
    expect(await guardrailService.events({ limit: 2 })).toEqual({ events: [], nextCursor: null });
  });

  it("marks and unmarks a false positive", async () => {
    fetchJson.mockResolvedValue(undefined);
    await guardrailService.markFalsePositive("gev_1");
    expect(call().path).toBe("/v1/admin/active-org/guardrails/events/gev_1/false-positive");
    expect(call().method).toBe("POST");
    await guardrailService.unmarkFalsePositive("gev_1");
    expect(call().method).toBe("DELETE");
  });

  it("reads settings with cloak availability and saves them", async () => {
    fetchJson.mockResolvedValue({ data: { fail_mode: "open", retention_days: 30 }, cloak_available: false });
    const view = await guardrailService.settings();
    expect(call().path).toBe("/v1/admin/active-org/guardrail-settings");
    expect(view).toEqual({ settings: { fail_mode: "open", retention_days: 30 }, cloak_available: false });

    const input = { fail_mode: "closed" as const, log_matched_content: false, retention_days: 90, max_scan_bytes: 4194304, on_truncate: "allow" as const };
    await guardrailService.saveSettings(input);
    expect(call().method).toBe("PUT");
    expect(call().body).toEqual(input);
    await guardrailService.rotateCloakKey();
    expect(call().path).toBe("/v1/admin/active-org/guardrail-settings/rotate-cloak-key");
    expect(call().method).toBe("POST");
  });

  it("downloads the CSV export with the server's filename and surfaces a refusal", async () => {
    fetchRaw.mockResolvedValue(new Response("time,policy\n", { status: 200, headers: { "Content-Disposition": 'attachment; filename="guardrail-matches-20261002.csv"' } }));
    const out = await guardrailService.exportEvents({ days: 30, policy_id: "grd_1" });
    const url = new URL(fetchRaw.mock.calls[0][0] as string, "http://localhost");
    expect(url.pathname).toBe("/v1/admin/active-org/guardrails/events/export");
    expect(url.searchParams.get("days")).toBe("30");
    expect(out.filename).toBe("guardrail-matches-20261002.csv");
    expect(await out.blob.text()).toBe("time,policy\n");

    fetchRaw.mockResolvedValue(new Response(JSON.stringify({ error: "off", code: "feature_disabled" }), { status: 403 }));
    await expect(guardrailService.exportEvents({})).rejects.toMatchObject({ status: 403, code: "feature_disabled" });
  });
});

describe("error helpers", () => {
  it("recognizes a version conflict and a disabled feature", () => {
    expect(isVersionConflict(new ApiError(409, "changed", "version_conflict"))).toBe(true);
    expect(isVersionConflict(new ApiError(400, "bad", "invalid_guardrail"))).toBe(false);
    expect(isFeatureDisabled(new ApiError(403, "off", "feature_disabled"))).toBe(true);
    expect(isFeatureDisabled(new Error("x"))).toBe(false);
  });
  it("reads the download name", () => {
    expect(downloadName('attachment; filename="a.csv"', "b.csv")).toBe("a.csv");
    expect(downloadName(null, "b.csv")).toBe("b.csv");
  });
});
