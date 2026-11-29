import { describe, expect, it } from "vitest";
import { isAllowedExternalRedirect } from "./external-redirect";

describe("isAllowedExternalRedirect", () => {
  it("accepts loopback HTTP URLs with an explicit port", () => {
    expect(isAllowedExternalRedirect("http://localhost:19999")).toBe(true);
    expect(isAllowedExternalRedirect("http://localhost:1455/callback")).toBe(true);
    expect(isAllowedExternalRedirect("http://127.0.0.1:54321/done?x=1")).toBe(true);
  });

  it("rejects the userinfo open-redirect bypass", () => {
    // Host is evil.com; "localhost:1234" is userinfo. The old regex
    // /^http:\/\/localhost:\d+/ accepted this.
    expect(isAllowedExternalRedirect("http://localhost:1234@evil.com/steal")).toBe(false);
    expect(isAllowedExternalRedirect("http://127.0.0.1:1234@evil.com")).toBe(false);
  });

  it("rejects non-loopback hosts, https, and missing ports", () => {
    expect(isAllowedExternalRedirect("http://localhost")).toBe(false);
    expect(isAllowedExternalRedirect("https://localhost:1234")).toBe(false);
    expect(isAllowedExternalRedirect("http://evil.com:1234")).toBe(false);
    expect(isAllowedExternalRedirect("http://localhost.evil.com:1234")).toBe(false);
    expect(isAllowedExternalRedirect("http://[::1]:1234")).toBe(false);
    expect(isAllowedExternalRedirect("javascript:alert(1)")).toBe(false);
    expect(isAllowedExternalRedirect("/dashboard")).toBe(false);
    expect(isAllowedExternalRedirect("")).toBe(false);
  });
});
