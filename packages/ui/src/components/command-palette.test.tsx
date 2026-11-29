import { fireEvent, render, screen } from "@testing-library/react";
import { describe, expect, it, vi } from "vitest";

import { CommandPalette, CommandPaletteTrigger } from "./command-palette";

// cmdk relies on scrollIntoView and ResizeObserver, and the dialog on
// matchMedia (mobile detection); jsdom lacks all three.
Element.prototype.scrollIntoView = Element.prototype.scrollIntoView ?? (() => {});
window.matchMedia ??= ((query: string) =>
  ({
    matches: false,
    media: query,
    onchange: null,
    addEventListener() {},
    removeEventListener() {},
    addListener() {},
    removeListener() {},
    dispatchEvent() {
      return false;
    },
  }) as MediaQueryList) as typeof window.matchMedia;
(globalThis as { ResizeObserver?: unknown }).ResizeObserver ??= class {
  observe() {}
  unobserve() {}
  disconnect() {}
};

const items = [
  { id: "a", group: "Organization", title: "Overview", onSelect: vi.fn() },
  { id: "b", group: "Organization", title: "API keys", hint: "Create and revoke", onSelect: vi.fn() },
  { id: "c", group: "Account", title: "Profile", onSelect: vi.fn() },
];

describe("CommandPalette", () => {
  it("opens on Ctrl+K and groups items under their headings", () => {
    render(<CommandPalette items={items} />);
    expect(screen.queryByText("Overview")).toBeNull();
    fireEvent.keyDown(window, { key: "k", ctrlKey: true });
    expect(screen.getByText("Overview")).toBeTruthy();
    expect(screen.getByText("Organization")).toBeTruthy();
    expect(screen.getByText("Account")).toBeTruthy();
  });

  it("runs the item's action and closes when an item is selected", () => {
    const onOpenChange = vi.fn();
    render(<CommandPalette items={items} open onOpenChange={onOpenChange} />);
    fireEvent.click(screen.getByText("Profile"));
    expect(items[2].onSelect).toHaveBeenCalledTimes(1);
    expect(onOpenChange).toHaveBeenCalledWith(false);
  });

  it("renders a trigger that names the shortcut for assistive tech", () => {
    const onClick = vi.fn();
    render(<CommandPaletteTrigger onClick={onClick} />);
    const button = screen.getByRole("button", { name: /Search \((⌘|Ctrl)\+K\)/ });
    fireEvent.click(button);
    expect(onClick).toHaveBeenCalledTimes(1);
  });
});
