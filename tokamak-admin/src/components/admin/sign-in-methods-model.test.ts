import { describe, expect, it } from "vitest";

import type { SignInMethod, SignInMethodsResponse } from "@/services/sign-in-methods-service";
import {
  buildPatch,
  changedIds,
  describeChanges,
  draftProblem,
  hasConsoleOverride,
  isRisky,
  stateToDraft,
} from "./sign-in-methods-model";

function method(partial: Partial<SignInMethod> & Pick<SignInMethod, "id">): SignInMethod {
  return {
    label: partial.id,
    kind: partial.id === "google" || partial.id === "microsoft" ? "identity_provider" : "tokamak",
    enabled: false,
    available: true,
    source: "env",
    default_enabled: false,
    ...partial,
  };
}

function response(overrides: Partial<Record<SignInMethod["id"], Partial<SignInMethod>>> = {}): SignInMethodsResponse {
  const m = (id: SignInMethod["id"], base: Partial<SignInMethod>) => method({ id, ...base, ...overrides[id] });
  return {
    methods: [
      m("google", { enabled: true, default_enabled: true }),
      m("microsoft", {}),
      m("password", { enabled: true, default_enabled: true }),
      m("email_code", { available: false, reason: "Email delivery is not configured." }),
    ],
    self_signup: m("self_signup", {}),
    auth_reachable: true,
    hot: true,
  };
}

describe("stateToDraft / changedIds / buildPatch", () => {
  it("starts clean and sends only what changed", () => {
    const resp = response();
    const draft = stateToDraft(resp);
    expect(changedIds(resp, draft)).toEqual([]);
    expect(buildPatch(resp, draft)).toEqual({});

    draft.microsoft = true;
    draft.password = false;
    expect(buildPatch(resp, draft)).toEqual({ microsoft: true, password: false });
    expect(describeChanges(resp, draft)).toEqual(["Turn on: microsoft", "Turn off: password"]);
  });
});

describe("draftProblem", () => {
  it("accepts the current state and ordinary changes", () => {
    const resp = response();
    const draft = stateToDraft(resp);
    expect(draftProblem(resp, draft)).toBeNull();
    draft.microsoft = true;
    expect(draftProblem(resp, draft)).toBeNull();
  });

  it("refuses to leave nobody able to sign in", () => {
    const resp = response();
    const draft = stateToDraft(resp);
    draft.google = false;
    draft.password = false;
    expect(draftProblem(resp, draft)).toMatch(/At least one way to sign in/);
  });

  it("allows swapping one method for another in one save", () => {
    const resp = response();
    const draft = stateToDraft(resp);
    draft.google = false;
    draft.password = false;
    draft.microsoft = true;
    expect(draftProblem(resp, draft)).toBeNull();
  });

  it("does not count self sign-up as a way in", () => {
    const resp = response({ google: { enabled: false }, password: { enabled: false }, self_signup: { enabled: true } });
    const draft = stateToDraft(resp);
    draft.microsoft = false;
    expect(draftProblem(resp, draft)).toMatch(/At least one way to sign in/);
  });

  it("refuses to turn on what the deployment cannot serve, and says why", () => {
    const resp = response();
    const draft = stateToDraft(resp);
    draft.email_code = true;
    expect(draftProblem(resp, draft)).toContain("Email delivery is not configured.");
  });
});

describe("hasConsoleOverride / isRisky", () => {
  it("knows when something is held by the console", () => {
    expect(hasConsoleOverride(response())).toBe(false);
    expect(hasConsoleOverride(response({ password: { source: "console" } }))).toBe(true);
    expect(hasConsoleOverride({ ...response(), self_signup: method({ id: "self_signup", source: "console" }) })).toBe(true);
  });

  it("treats turning a way in OFF as risky, but not turning one on or touching sign-up", () => {
    const resp = response();
    const draft = stateToDraft(resp);
    draft.microsoft = true;
    draft.self_signup = true;
    expect(isRisky(resp, draft)).toBe(false);
    draft.password = false;
    expect(isRisky(resp, draft)).toBe(true);
  });
});
