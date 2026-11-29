import { describe, expect, it } from "vitest";

import { cliCommandName } from "./cli-command";

describe("cliCommandName", () => {
  it("names the band binary for the known tokamak.sh hosts", () => {
    expect(cliCommandName("https://api-stag.example.com/")).toBe("tokamak-stag");
    expect(cliCommandName("https://stag.example.com/")).toBe("tokamak-stag");
    expect(cliCommandName("https://api-dev.example.com/")).toBe("tokamak-dev");
    expect(cliCommandName("https://dev.example.com/")).toBe("tokamak-dev");
    expect(cliCommandName("https://api.tokamak.sh/")).toBe("tokamak");
    expect(cliCommandName("https://tokamak.sh/")).toBe("tokamak");
  });

  it("matches the whole host, not a substring", () => {
    expect(cliCommandName("https://api-stag.example.com.evil.example/")).toBe("tokamak");
    expect(cliCommandName("https://notapi-stag.tokamak.sh/")).toBe("tokamak");
  });

  it("falls back to the plain binary for local stacks, custom gateways and junk", () => {
    expect(cliCommandName("http://localhost:8080/")).toBe("tokamak");
    expect(cliCommandName("https://gateway.example.com/")).toBe("tokamak");
    expect(cliCommandName("not a url")).toBe("tokamak");
  });

  it("defaults to this deployment's API origin", () => {
    // vitest stubs TOKAMAK_API_BASE_URL to "/" against a localhost page.
    expect(cliCommandName()).toBe("tokamak");
  });
});
