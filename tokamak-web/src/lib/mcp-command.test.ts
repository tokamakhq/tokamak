import { expect, it } from "vitest";
import { quoteMcpShellArgument } from "./mcp-command";

it("keeps simple command arguments readable", () => {
  expect(quoteMcpShellArgument("member+tag@example.test")).toBe("member+tag@example.test");
  expect(quoteMcpShellArgument("https://gateway.example.test")).toBe("https://gateway.example.test");
});

it("quotes shell expansion, whitespace and apostrophes", () => {
  expect(quoteMcpShellArgument("`whoami`@example.test")).toBe("'`whoami`@example.test'");
  expect(quoteMcpShellArgument("$(whoami)@example.test")).toBe("'$(whoami)@example.test'");
  expect(quoteMcpShellArgument("o'brien@example.test")).toBe("'o'\\''brien@example.test'");
  expect(quoteMcpShellArgument("a b")).toBe("'a b'");
});
