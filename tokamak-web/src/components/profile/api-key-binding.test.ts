import { describe, expect, it } from "vitest";

import {
  bindingDeadlineNote,
  bindingPresentation,
  explainBindingFailure,
} from "./api-key-binding";

function key(over: Partial<ApiKey> = {}): ApiKey {
  return {
    id: "key_1",
    name: "CI",
    created_at: "2026-08-01T00:00:00Z",
    status: "active",
    ...over,
  };
}

describe("bindingPresentation", () => {
  it("says nothing about a bound key beyond who pays", () => {
    const out = bindingPresentation(
      key({ binding_state: "bound", billing_subject_id: "org_00000000deadbeef" }),
    );
    expect(out.state).toBe("bound");
    expect(out.label).toBeNull();
    expect(out.canBind).toBe(false);
    expect(out.explanation).toContain("org_00000000deadbeef");
  });

  it("distinguishes 'not yet' from 'never, by grandfather'", () => {
    // Both mean "no payer" and mean opposite things. Collapsing them into one
    // flag would tell a user whose org is mid-provisioning to go and bind a key
    // the system is about to bind itself.
    const pending = bindingPresentation(key({ binding_state: "pending_org" }));
    expect(pending.tone).toBe("pending");
    expect(pending.canBind).toBe(false);
    expect(pending.explanation).toContain("Nothing is required of you");

    const legacy = bindingPresentation(key({ binding_state: "legacy_unbound" }));
    expect(legacy.tone).toBe("action-needed");
    expect(legacy.canBind).toBe(true);
    expect(legacy.explanation).toContain("free models only");
    expect(legacy.explanation).toContain("permanent");
  });

  it("reports an absent field as unknown, never as either extreme", () => {
    // Assuming "bound" hides a key that cannot serve traffic; assuming
    // "unbound" puts a migrate button on every key in a deployment whose auth
    // service predates A2b and has no bind endpoint.
    const out = bindingPresentation(key());
    expect(out.state).toBe("unknown");
    expect(out.label).toBeNull();
    expect(out.canBind).toBe(false);
  });

  it("reports a state this build has not learned as unknown, not as bound", () => {
    const out = bindingPresentation(
      key({ binding_state: "some_future_state" as ApiKeyBindingState }),
    );
    expect(out.state).toBe("unknown");
    expect(out.canBind).toBe(false);
    expect(out.label).toBe("some_future_state");
  });
});

describe("bindingDeadlineNote", () => {
  it("renders an announced deadline", () => {
    const note = bindingDeadlineNote(
      key({ binding_required_after: "2026-12-31T00:00:00Z" }),
    );
    expect(note).toContain("Must be bound by");
    expect(note).toContain("2026");
  });

  it("says nothing when none is announced, rather than implying safety", () => {
    expect(bindingDeadlineNote(key())).toBeNull();
    expect(bindingDeadlineNote(key({ binding_required_after: "nonsense" }))).toBeNull();
  });
});

describe("explainBindingFailure", () => {
  it("explains why a 409 is permanent rather than repeating the code", () => {
    const out = explainBindingFailure({ status: 409, code: "binding_immutable" });
    expect(out).toContain("cannot be changed");
    expect(out).toContain("Create a new key");
  });

  it("explains each of A2b's stable codes", () => {
    expect(
      explainBindingFailure({ status: 409, code: "api_key_binding_required" }),
    ).toContain("must be bound");
    expect(
      explainBindingFailure({ status: 400, code: "organization_required" }),
    ).toContain("will not guess");
    expect(
      explainBindingFailure({ status: 403, code: "not_org_member" }),
    ).toContain("not a member");
    expect(
      explainBindingFailure({ status: 503, code: "org_provisioning_pending" }),
    ).toContain("try again shortly");
  });

  it("falls back to the backend's own message for a code it does not know", () => {
    expect(
      explainBindingFailure({ status: 500, message: "something specific went wrong" }),
    ).toBe("something specific went wrong");
    expect(explainBindingFailure(null)).toContain("could not be bound");
  });
});
