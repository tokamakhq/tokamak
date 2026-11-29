import { describe, expect, it } from "vitest";
import { compareMembersByName } from "./people-data";

const member = (user_id: number, name = "", email = "") => ({ user_id, name, email });

describe("compareMembersByName", () => {
  it("orders by name, falls back to e-mail, and is case-insensitive", () => {
    const rows = [member(3, "", "zed@example.com"), member(1, "bob"), member(2, "Alice"), member(4, "", "carol@example.com")];
    expect([...rows].sort(compareMembersByName).map((m) => m.user_id)).toEqual([2, 1, 4, 3]);
  });
  it("sends rows with neither name nor e-mail to the end, by id", () => {
    const rows = [member(30), member(2, "Zoe"), member(10), member(1, "", "amy@example.com")];
    expect([...rows].sort(compareMembersByName).map((m) => m.user_id)).toEqual([1, 2, 10, 30]);
  });
  it("breaks ties on id so the order is stable across renders", () => {
    const rows = [member(9, "Sam"), member(4, "sam"), member(7, "Sam")];
    expect([...rows].sort(compareMembersByName).map((m) => m.user_id)).toEqual([4, 7, 9]);
  });
});
