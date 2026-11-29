import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { useAuth } from "@/stores/auth-store";
import { useOrganizationStore } from "@/stores/organization-store";
import { createApplicationScope } from "./application-scope";

const org = { id: 42, public_id: "org_example", name: "Example", active: true };
const user = { id: "usr_example", name: "Example", email: "user@example.test" };
const guards: ReturnType<typeof createApplicationScope>[] = [];
function scope(id: number | string = 42) {
  const guard = createApplicationScope(id);
  guards.push(guard);
  return guard;
}
beforeEach(() => {
  useAuth.setState({ user });
  useOrganizationStore.setState({ organizations: [org], activeOrganizationId: 42, isSwitching: false });
});
afterEach(() => { guards.forEach((g) => g.dispose()); guards.length = 0; });

describe("connected application mutation scope", () => {
  it("accepts matching numeric and public organizations and rejects mismatches", () => {
    expect(scope().current()).toBe(true);
    expect(scope("org_example").current()).toBe(true);
    expect(scope(43).current()).toBe(false);
    expect(scope("org_other").current()).toBe(false);
  });
  it.each(["organization", "switching", "identity", "logout", "unmount"])("drops a late success and failure after %s changes", async (change) => {
    const guard = scope();
    let resolve!: (value: string) => void;
    let reject!: (error: Error) => void;
    const success = vi.fn();
    const failure = vi.fn();
    const pendingSuccess = new Promise<string>((done) => { resolve = done; }).then((secret) => { if (guard.current()) success(secret); });
    const pendingFailure = new Promise<never>((_, fail) => { reject = fail; }).catch((err) => { if (guard.current()) failure(err); });
    if (change === "organization") useOrganizationStore.setState({ organizations: [{ ...org, id: 43, public_id: "org_other" }] });
    if (change === "switching") useOrganizationStore.setState({ isSwitching: true });
    if (change === "identity") useAuth.setState({ user: { ...user, id: "usr_other" } });
    if (change === "logout") useAuth.setState({ user: null });
    if (change === "unmount") guard.dispose();
    // Even returning to the same organization/account must not revive a request.
    useOrganizationStore.setState({ organizations: [org], isSwitching: false });
    useAuth.setState({ user });
    resolve("synthetic-one-time-secret");
    reject(new Error("synthetic late error"));
    await Promise.all([pendingSuccess, pendingFailure]);
    expect(guard.current()).toBe(false);
    expect(success).not.toHaveBeenCalled();
    expect(failure).not.toHaveBeenCalled();
  });
  it("allows completion in the same scope and survives routine token refresh", () => {
    const guard = scope();
    useAuth.setState({ accessToken: "synthetic-refresh" });
    expect(guard.current()).toBe(true);
    guard.dispose();
    expect(guard.current()).toBe(false);
  });
});
