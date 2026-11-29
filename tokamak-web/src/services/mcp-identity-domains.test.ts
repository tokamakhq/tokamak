import { describe, expect, it } from "vitest";
import { identityDomainsDraft } from "./mcp-service";

describe("identityDomainsDraft", () => {
  it("reads typed domains as auth stores them", () => {
    expect(identityDomainsDraft([" @Corp.TEST ", "example.com, corp.test", ""])).toEqual(["corp.test", "example.com"]);
    expect(identityDomainsDraft(["corp.test example.com"])).toEqual(["corp.test", "example.com"]);
    expect(identityDomainsDraft([])).toEqual([]);
  });
});
