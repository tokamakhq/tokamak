import { describe, expect, it } from "vitest";
import { parseBounded, parseModels, pruneStrengths, renameTask, strengthHint, toggleStrength } from "./policy-fields";

describe("parseBounded", () => {
  it("reads values inside the range, bounds included", () => {
    expect(parseBounded("0.5", 0, 1)).toBe(0.5);
    expect(parseBounded(" 0 ", 0, 1)).toBe(0);
    expect(parseBounded("1", 0, 1)).toBe(1);
    expect(parseBounded("1500", 100, 10000)).toBe(1500);
  });

  it("treats a cleared field as missing, not as 0", () => {
    expect(parseBounded("", 0, 1)).toBeUndefined();
    expect(parseBounded("   ", 0, 1)).toBeUndefined();
  });

  it("rejects out-of-range and non-numeric values", () => {
    expect(parseBounded("1.5", 0, 1)).toBeUndefined();
    expect(parseBounded("-0.1", 0, 1)).toBeUndefined();
    expect(parseBounded("50", 100, 10000)).toBeUndefined();
    expect(parseBounded("abc", 0, 1)).toBeUndefined();
  });
});

describe("parseModels", () => {
  it("splits on commas and whitespace and drops blanks", () => {
    expect(parseModels("openai/a, anthropic/b\n  google/c,,")).toEqual(["openai/a", "anthropic/b", "google/c"]);
    expect(parseModels("  ")).toEqual([]);
  });
});

describe("strengths", () => {
  it("prunes strengths to the tier's models and the policy's kinds", () => {
    expect(
      pruneStrengths({ "a/x": ["coding", "gone"], "a/y": ["math"], "a/removed": ["coding"], "a/z": [] }, ["a/x", "a/y", "a/z"], ["coding", "math"]),
    ).toEqual({ "a/x": ["coding"], "a/y": ["math"] });
    expect(pruneStrengths({ "a/x": ["gone"] }, ["a/x"], ["coding"])).toBeUndefined();
    expect(pruneStrengths(undefined, ["a/x"], ["coding"])).toBeUndefined();
  });

  it("carries a renamed kind and toggles one", () => {
    expect(renameTask({ "a/x": ["coding", "math"] }, "coding", "code")).toEqual({ "a/x": ["code", "math"] });
    expect(toggleStrength({ "a/x": ["coding"] }, "a/x", "math")).toEqual({ "a/x": ["coding", "math"] });
    expect(toggleStrength({ "a/x": ["coding"] }, "a/x", "coding")).toEqual({});
    expect(toggleStrength(undefined, "a/y", "coding")).toEqual({ "a/y": ["coding"] });
  });

  it("names strengths that cannot change which model serves", () => {
    expect(strengthHint(["a/x"], { "a/x": ["coding"] }, false)).toMatch(/One candidate/);
    expect(strengthHint(["a/x", "a/y"], { "a/x": ["coding"] }, false)).toMatch(/goes first anyway/);
    expect(strengthHint(["a/x", "a/y"], { "a/x": ["coding"] }, true)).toBeNull();
    expect(strengthHint(["a/x", "a/y"], { "a/y": ["coding"] }, false)).toBeNull();
    expect(strengthHint(["a/x", "a/y"], undefined, false)).toBeNull();
  });
});
