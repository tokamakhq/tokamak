import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import {
  PasswordAuthError,
  passwordLogin,
  readLinkToken,
  registerWithPassword,
  resetPassword,
  verifyEmail,
} from "./password-auth-service";

const reply = (status: number, body: unknown) =>
  ({
    ok: status >= 200 && status < 300,
    status,
    json: async () => body,
  }) as unknown as Response;

let fetchMock: ReturnType<typeof vi.fn>;

beforeEach(() => {
  fetchMock = vi.fn();
  vi.stubGlobal("fetch", fetchMock);
});

afterEach(() => {
  vi.unstubAllGlobals();
});

function lastCall() {
  const [url, init] = fetchMock.mock.calls.at(-1) as [string, RequestInit];
  return { url, init, body: JSON.parse(String(init.body)) };
}

describe("passwordLogin", () => {
  it("posts the credentials to tokamak-auth, never to Keycloak", async () => {
    fetchMock.mockResolvedValue(reply(200, { access_token: "at", refresh_token: "rt", token_type: "Bearer", expires_in: 300 }));
    const session = await passwordLogin("ann@example.com", "secret pass");
    const { url, init, body } = lastCall();
    expect(url).toBe("/auth/password/login");
    expect(url).not.toMatch(/openid-connect/);
    expect(init.method).toBe("POST");
    expect(body).toEqual({ email: "ann@example.com", password: "secret pass" });
    expect(session.refresh_token).toBe("rt");
  });

  it("surfaces the server's stable code so the form can branch on it", async () => {
    fetchMock.mockResolvedValue(reply(403, { code: "email_not_verified", error: "Confirm your email address first." }));
    const err = await passwordLogin("a@b.co", "x").catch((e) => e);
    expect(err).toBeInstanceOf(PasswordAuthError);
    expect(err.code).toBe("email_not_verified");
    expect(err.status).toBe(403);
    expect(err.message).toBe("Confirm your email address first.");
  });

  it("tells a network failure apart from a wrong password", async () => {
    fetchMock.mockRejectedValue(new TypeError("Failed to fetch"));
    const err = await passwordLogin("a@b.co", "x").catch((e) => e);
    expect(err.code).toBe("network_error");

    fetchMock.mockResolvedValue({ ok: false, status: 502, json: async () => { throw new Error("html"); } } as unknown as Response);
    const outage = await passwordLogin("a@b.co", "x").catch((e) => e);
    expect(outage.code).toBe("identity_provider_unavailable");
  });
});

describe("link routes", () => {
  it("registers with name, email and password", async () => {
    fetchMock.mockResolvedValue(reply(202, { status: "verification_sent" }));
    await registerWithPassword({ email: "a@b.co", password: "long enough pw", name: "Ann" });
    expect(lastCall().url).toBe("/auth/password/register");
    expect(lastCall().body).toEqual({ email: "a@b.co", password: "long enough pw", name: "Ann" });
  });

  it("sends the link token with the password to confirm an email", async () => {
    fetchMock.mockResolvedValue(reply(200, { access_token: "at", refresh_token: "rt", token_type: "Bearer", expires_in: 1, status: "email_verified" }));
    await verifyEmail("v1.tok.sig", "pw");
    expect(lastCall().url).toBe("/auth/password/verify-email");
    expect(lastCall().body).toEqual({ token: "v1.tok.sig", password: "pw" });
  });

  it("returns no session from a reset that could not sign in straight away", async () => {
    fetchMock.mockResolvedValue(reply(200, { status: "password_updated", sessions_ended: true }));
    expect(await resetPassword("t", "new password!!")).toEqual({ session: null, sessionsEnded: true });
    fetchMock.mockResolvedValue(reply(200, { access_token: "at", refresh_token: "rt", token_type: "Bearer", expires_in: 1, sessions_ended: true }));
    expect((await resetPassword("t", "new password!!")).session?.access_token).toBe("at");
  });

  it("reports when the other sessions could not all be ended, so the page never claims they were", async () => {
    fetchMock.mockResolvedValue(reply(200, { access_token: "at", refresh_token: "rt", token_type: "Bearer", expires_in: 1, sessions_ended: false }));
    expect((await resetPassword("t", "new password!!")).sessionsEnded).toBe(false);
    fetchMock.mockResolvedValue(reply(200, { status: "password_updated" }));
    expect((await resetPassword("t", "new password!!")).sessionsEnded).toBe(true);
  });
});

describe("readLinkToken", () => {
  it("reads the token from the fragment only", () => {
    expect(readLinkToken("#token=v1.abc.def")).toBe("v1.abc.def");
    expect(readLinkToken("token=v1.abc.def")).toBe("v1.abc.def");
    expect(readLinkToken("")).toBeNull();
    expect(readLinkToken("#token=%20")).toBeNull();
  });
});

describe("email code sign-in", () => {
  it("starts and verifies through tokamak-auth's email-code routes", async () => {
    const { startEmailCode, verifyEmailCode, verifyEmailLink } = await import("./password-auth-service");
    fetchMock.mockResolvedValue(reply(202, { challenge_id: "ch_1", expires_in: 600 }));
    expect(await startEmailCode("ann@example.com")).toEqual({ challenge_id: "ch_1", expires_in: 600 });
    expect(lastCall().url).toBe("/auth/email-code/start");
    expect(lastCall().body).toEqual({ email: "ann@example.com" });

    fetchMock.mockResolvedValue(reply(200, { access_token: "at", refresh_token: "rt", token_type: "Bearer", expires_in: 3600 }));
    await verifyEmailCode("ch_1", "123456");
    expect(lastCall().url).toBe("/auth/email-code/verify");
    expect(lastCall().body).toEqual({ challenge_id: "ch_1", code: "123456" });
    await verifyEmailLink("ch_1", "secret");
    expect(lastCall().body).toEqual({ challenge_id: "ch_1", link_secret: "secret" });
  });

  it("surfaces a wrong code as invalid_code", async () => {
    const { verifyEmailCode } = await import("./password-auth-service");
    fetchMock.mockResolvedValue(reply(401, { code: "invalid_code", error: "That code is wrong or has expired." }));
    const err = await verifyEmailCode("ch_1", "000000").catch((e) => e);
    expect(err.code).toBe("invalid_code");
    expect(err.status).toBe(401);
  });

  it("reads the challenge and secret from the link fragment", async () => {
    const { readEmailLoginLink } = await import("./password-auth-service");
    expect(readEmailLoginLink("#c=ch_1&s=abc-DEF_9")).toEqual({ challengeId: "ch_1", secret: "abc-DEF_9" });
    expect(readEmailLoginLink("#c=ch_1")).toBeNull();
    expect(readEmailLoginLink("")).toBeNull();
  });
});
