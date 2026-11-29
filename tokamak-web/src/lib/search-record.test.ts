import { describe, expect, it } from "vitest";
import { formatIdList, parseIdList, searchAsStrings, tidySearch, validateSearchRecord } from "./search-record";

describe("workspace search records", () => {
  it("keeps only non-empty strings and finite numbers", () => {
    expect(validateSearchRecord({ range: "7d", team: 3, blank: "  ", nan: Number.NaN, obj: { a: 1 } })).toEqual({ range: "7d", team: 3 });
  });
  it("writes numeric ids as numbers so the URL reads team=1", () => {
    expect(tidySearch({ team: "1", range: "week", expanded: "1,2", empty: "" })).toEqual({ team: 1, range: "week", expanded: "1,2" });
    expect(searchAsStrings({ team: 1, range: "week" })).toEqual({ team: "1", range: "week" });
  });
  it("round-trips the expanded-team list without duplicates or junk", () => {
    expect(parseIdList("3,1,3,x,0,-2")).toEqual([3, 1]);
    expect(parseIdList(undefined)).toEqual([]);
    expect(formatIdList(new Set([3, 1]))).toBe("3,1");
  });
});
