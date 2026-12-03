import { describe, expect, it } from "vitest";

import { billingEnabledOf, identityProvidersOf, loginMethodsOf, mergeLoginMethods } from "./auth-config-service";
import { soleIdentityProvider } from "@/hooks/use-login-methods";

describe("loginMethodsOf", () => {
  it("keeps the Google-only page for a backend that predates login_methods", () => {
    expect(loginMethodsOf(null)).toEqual(["google"]);
    expect(loginMethodsOf({})).toEqual(["google"]);
  });

  it("treats an empty list as a real answer: no provider buttons", () => {
    expect(loginMethodsOf({ login_methods: [] })).toEqual([]);
  });

  it("keeps the configured order and drops unknown or repeated names", () => {
    const cfg = { login_methods: ["password", "sso", "microsoft", "password", "google"] } as never;
    expect(loginMethodsOf(cfg)).toEqual(["password", "microsoft", "google"]);
  });

  it("draws nothing for names it does not know rather than guessing a provider", () => {
    expect(loginMethodsOf({ login_methods: ["saml"] } as never)).toEqual([]);
  });
});

describe("identityProvidersOf / soleIdentityProvider", () => {
  it("separates the redirect providers from the password form", () => {
    expect(identityProvidersOf(["password", "google", "microsoft"])).toEqual(["google", "microsoft"]);
  });

  it("allows a one-click jump only when one provider is the only option", () => {
    expect(soleIdentityProvider(["google"])).toBe("google");
    expect(soleIdentityProvider(["microsoft"])).toBe("microsoft");
    expect(soleIdentityProvider(["google", "microsoft"])).toBeNull();
    expect(soleIdentityProvider(["password", "google"])).toBeNull();
    expect(soleIdentityProvider(["password"])).toBeNull();
    expect(soleIdentityProvider(null)).toBeNull();
  });
});

describe("email_code", () => {
  it("is a known method but not an identity provider", () => {
    expect(loginMethodsOf({ login_methods: ["email_code", "google"] })).toEqual(["email_code", "google"]);
    expect(identityProvidersOf(["password", "email_code", "microsoft"])).toEqual(["microsoft"]);
    expect(soleIdentityProvider(["email_code"])).toBeNull();
  });
});

describe("mergeLoginMethods", () => {
  const on = { password: true, email_code: true, self_signup: true };
  const off = { password: false, email_code: false, self_signup: false };

  it("draws the Tokamak-served methods the auth service says are on, then the providers", () => {
    expect(mergeLoginMethods(["google", "microsoft"], on)).toEqual(["password", "email_code", "google", "microsoft"]);
    expect(mergeLoginMethods(["google"], { ...off, email_code: true })).toEqual(["email_code", "google"]);
  });

  it("lets the auth service switch a method off", () => {
    expect(mergeLoginMethods(["google"], off)).toEqual(["google"]);
  });

  it("can draw no provider buttons at all", () => {
    expect(mergeLoginMethods([], { ...off, password: true })).toEqual(["password"]);
  });

  it("falls back to the provider buttons when the auth service cannot be reached", () => {
    expect(mergeLoginMethods(["microsoft"], null)).toEqual(["microsoft"]);
  });

  it("keeps the Google-only page for a backend without the field, and ignores names it does not know", () => {
    expect(mergeLoginMethods(undefined, null)).toEqual(["google"]);
    expect(mergeLoginMethods(["google", "saml", "password"], off)).toEqual(["google"]);
  });
});

describe("billingEnabledOf", () => {
  it("treats an absent field as on: older backends always shipped billing", () => {
    expect(billingEnabledOf(null)).toBe(true);
    expect(billingEnabledOf(undefined)).toBe(true);
    expect(billingEnabledOf({})).toBe(true);
  });

  it("is off only when the server says false (Tokamak Lite)", () => {
    expect(billingEnabledOf({ billing_enabled: false })).toBe(false);
    expect(billingEnabledOf({ billing_enabled: true })).toBe(true);
  });
});
