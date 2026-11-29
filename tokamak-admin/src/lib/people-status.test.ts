import { describe, expect, it } from "vitest";

import {
  ERROR_RATE_THRESHOLD,
  activityLabel,
  compactNumber,
  formatCost,
  formatErrorRate,
  hasErrorFault,
  lastSeenAt,
  orgLabel,
  personStatus,
  relativeTime,
} from "./people-status";
import type { Person } from "@/services/people-service";

const NOW = Date.parse("2026-09-20T12:00:00Z");

function person(overrides: Partial<Person> = {}): Person {
  return {
    id: "1",
    object: "user",
    is_admin: false,
    enabled: true,
    created_at: "2026-01-01T00:00:00Z",
    updated_at: "2026-01-01T00:00:00Z",
    last_activity: {},
    login_count: 0,
    usage: {
      requests: 0,
      tokens: 0,
      prompt_tokens: 0,
      output_tokens: 0,
      cost_usd: 0,
      active_days: 0,
    },
    errors: { total: 0, failed: 0, rate: 0, window_hours: 24 },
    memberships: [],
    keys: { total: 0, live: 0, known: true },
    live_sessions: 0,
    org_count: 0,
    primary_org_is_personal: false,
    ...overrides,
  };
}

describe("personStatus", () => {
  it("calls someone online when any source saw them in the last ten minutes", () => {
    const p = person({
      last_activity: { at: "2026-09-20T11:55:00Z", kind: "request" },
    });
    expect(personStatus(p, NOW).status).toBe("online");
  });

  it("does not call someone online eleven minutes later", () => {
    const p = person({
      last_activity: { at: "2026-09-20T11:49:00Z", kind: "request" },
    });
    expect(personStatus(p, NOW).status).toBe("enabled");
  });

  it("reports suspension whatever the traffic says", () => {
    const p = person({
      enabled: false,
      last_activity: { at: "2026-09-20T11:59:00Z", kind: "request" },
    });
    // A suspended account that is still making requests is a fault worth
    // seeing, and it is not "online".
    expect(personStatus(p, NOW).status).toBe("disabled");
    expect(personStatus(p, NOW).tone).toBe("bad");
  });

  it("separates never-signed-in from idle", () => {
    const invited = person({ created_at: "2026-09-17T00:00:00Z" });
    expect(personStatus(invited, NOW).status).toBe("never_logged_in");

    const drifted = person({
      last_login_at: "2026-08-01T00:00:00Z",
      login_count: 3,
    });
    expect(personStatus(drifted, NOW).status).toBe("idle");
  });

  it("counts idle days from the last sign of life", () => {
    const p = person({
      last_login_at: "2026-09-04T12:00:00Z",
      login_count: 1,
    });
    expect(personStatus(p, NOW).label).toBe("Idle 16d");
  });

  it("stays enabled inside the idle threshold", () => {
    const p = person({
      last_login_at: "2026-09-15T12:00:00Z",
      login_count: 1,
    });
    expect(personStatus(p, NOW).status).toBe("enabled");
  });
});

describe("lastSeenAt", () => {
  it("takes the most recent of every source", () => {
    const p = person({
      last_login_at: "2026-09-01T00:00:00Z",
      last_activity: { at: "2026-09-10T00:00:00Z" },
      usage: { ...person().usage, last_request_at: "2026-09-19T00:00:00Z" },
      keys: { total: 1, live: 1, known: true, last_used_at: "2026-09-20T09:00:00Z" },
    });
    expect(lastSeenAt(p)).toBe(Date.parse("2026-09-20T09:00:00Z"));
  });

  it("is null when nothing has ever been seen", () => {
    expect(lastSeenAt(person())).toBeNull();
  });

  it("ignores an unparseable timestamp rather than returning NaN", () => {
    const p = person({ last_login_at: "not-a-date" });
    expect(lastSeenAt(p)).toBeNull();
  });
});

describe("hasErrorFault", () => {
  it("flags a quarter of traffic failing", () => {
    const p = person({
      errors: { total: 20, failed: 5, rate: 0.25, window_hours: 24 },
    });
    expect(hasErrorFault(p)).toBe(true);
    expect(ERROR_RATE_THRESHOLD).toBe(0.25);
  });

  it("does not flag ordinary backpressure", () => {
    const p = person({
      errors: { total: 100, failed: 4, rate: 0.04, window_hours: 24 },
    });
    expect(hasErrorFault(p)).toBe(false);
  });

  it("does not flag a quiet window", () => {
    expect(hasErrorFault(person())).toBe(false);
  });
});

describe("orgLabel", () => {
  it("shows the company when someone belongs to one", () => {
    const p = person({
      memberships: [
        {
          organization_id: 1,
          name: "Personal",
          is_personal: true,
          is_owner: true,
        },
        {
          organization_id: 2,
          name: "Jan",
          role: "member",
          is_personal: false,
          is_owner: false,
        },
      ],
    });
    expect(orgLabel(p)).toEqual({ label: "Jan", individual: false });
  });

  it("calls someone with only a personal org an individual", () => {
    const p = person({
      memberships: [
        {
          organization_id: 1,
          name: "someone's workspace",
          is_personal: true,
          is_owner: true,
        },
      ],
    });
    expect(orgLabel(p)).toEqual({ label: "Individual", individual: true });
  });

  it("calls someone with no membership at all an individual", () => {
    expect(orgLabel(person())).toEqual({ label: "Individual", individual: true });
  });
});

describe("relativeTime", () => {
  it("renders the shapes a table cell needs", () => {
    expect(relativeTime("2026-09-20T11:57:00Z", NOW)).toBe("3 min ago");
    expect(relativeTime("2026-09-20T08:00:00Z", NOW)).toBe("4 h ago");
    expect(relativeTime("2026-09-19T12:00:00Z", NOW)).toBe("Yesterday");
    expect(relativeTime("2026-09-04T12:00:00Z", NOW)).toBe("16 d ago");
    expect(relativeTime("2026-06-20T12:00:00Z", NOW)).toBe("3 mo ago");
  });

  it("renders a missing timestamp as a dash, never as 1970", () => {
    expect(relativeTime(undefined, NOW)).toBe("—");
    expect(relativeTime(null, NOW)).toBe("—");
    expect(relativeTime("nonsense", NOW)).toBe("—");
  });

  it("does not render clock skew as a negative age", () => {
    expect(relativeTime("2026-09-20T12:00:30Z", NOW)).toBe("just now");
  });
});

describe("activityLabel", () => {
  it("names the tool when one is known", () => {
    expect(activityLabel({ kind: "request", client: "Claude Code" })).toBe(
      "request · Claude Code",
    );
  });

  it("falls back to the bare kind", () => {
    expect(activityLabel({ kind: "login" })).toBe("login");
  });

  it("is empty when nothing is known", () => {
    expect(activityLabel(undefined)).toBe("");
    expect(activityLabel({})).toBe("");
  });
});

describe("number formatting", () => {
  it("compacts counts for a table cell", () => {
    expect(compactNumber(950)).toBe("950");
    expect(compactNumber(1_240)).toBe("1.2K");
    expect(compactNumber(3_400_000)).toBe("3.4M");
  });

  it("never shows a real cost as $0", () => {
    expect(formatCost(0)).toBe("$0");
    expect(formatCost(0.004)).toBe("<$0.01");
    expect(formatCost(1.5)).toBe("$1.50");
  });

  it("shows a dash rather than 0% when nothing was tried", () => {
    expect(formatErrorRate({ total: 0, rate: 0 })).toBe("—");
    expect(formatErrorRate({ total: 8, rate: 0.41 })).toBe("41%");
    expect(formatErrorRate(undefined)).toBe("—");
  });
});
