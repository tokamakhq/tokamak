import { fireEvent, render, screen, within } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { ThemeProvider } from "./theme";
import { WorkspaceAccountMenu, type WorkspaceAccountMenuProps } from "./workspace-account-menu";
import { WorkspaceShell } from "./workspace-shell";

// The sidebar primitive reads a media query for its mobile branch.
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

// Radix positions menus with floating-ui, which observes element size.
globalThis.ResizeObserver ??= class {
  observe() {}
  unobserve() {}
  disconnect() {}
} as unknown as typeof ResizeObserver;

const desktopWidth = window.innerWidth;

function renderShell(props: Partial<WorkspaceAccountMenuProps> = {}, defaultOpen = true) {
  const onLogout = vi.fn();
  const onProfile = vi.fn();
  render(
    <ThemeProvider storageKey="account-menu-test">
      <WorkspaceShell
        nav={[]}
        renderLink={({ href, children }) => <a href={href}>{children}</a>}
        brand={<span>Jan</span>}
        defaultOpen={defaultOpen}
        footer={
          <WorkspaceAccountMenu
            name="Ada Lovelace"
            email="ada@corp.test"
            items={[{ id: "profile", label: "Profile", onSelect: onProfile }]}
            onLogout={onLogout}
            {...props}
          />
        }
      >
        <p />
      </WorkspaceShell>
    </ThemeProvider>,
  );
  return { onLogout, onProfile };
}

const trigger = () => screen.getByRole("button", { name: /account menu/ });

function openMenu() {
  fireEvent.keyDown(trigger(), { key: "Enter" });
  return screen.getByRole("menu");
}

describe("WorkspaceAccountMenu", () => {
  beforeEach(() => {
    // biome-ignore lint/suspicious/noDocumentCookie: the provider hydrates open state from this cookie on mount; clear it so each case starts from defaultOpen
    document.cookie = "sidebar:state=; max-age=0; path=/";
    window.localStorage.clear();
    document.documentElement.classList.remove("light", "dark");
  });

  afterEach(() => {
    window.innerWidth = desktopWidth;
  });

  it("names the signed-in person at the foot of the rail", () => {
    renderShell();
    const button = trigger();
    expect(button.getAttribute("aria-label")).toBe("Ada Lovelace, account menu");
    expect(button.closest('[data-slot="sidebar-footer"]')).toBeTruthy();
    expect(within(button).getByText("ada@corp.test")).toBeTruthy();
    expect(within(button).getByText("AL")).toBeTruthy();
  });

  it("opens the host's pages, the theme and Log out, and runs the picked action", () => {
    const { onProfile, onLogout } = renderShell();
    const menu = openMenu();
    expect(within(menu).getByText("ada@corp.test")).toBeTruthy();
    expect(within(menu).getAllByRole("menuitem").map((item) => item.textContent)).toEqual(["Profile", "Log out"]);
    expect(within(menu).getByRole("group", { name: "Theme" })).toBeTruthy();
    fireEvent.click(within(menu).getByRole("menuitem", { name: "Profile" }));
    expect(onProfile).toHaveBeenCalledTimes(1);
    expect(onLogout).not.toHaveBeenCalled();

    fireEvent.click(within(openMenu()).getByRole("menuitem", { name: "Log out" }));
    expect(onLogout).toHaveBeenCalledTimes(1);
  });

  it("switches the theme in place, keeping the menu open", () => {
    renderShell();
    const menu = openMenu();
    expect(within(menu).getByRole("menuitemradio", { name: "System" }).getAttribute("aria-checked")).toBe("true");
    fireEvent.click(within(menu).getByRole("menuitemradio", { name: "Dark" }));
    expect(document.documentElement.classList.contains("dark")).toBe(true);
    expect(window.localStorage.getItem("account-menu-test")).toBe("dark");
    expect(screen.getByRole("menu")).toBe(menu);
    expect(within(menu).getByRole("menuitemradio", { name: "Dark" }).getAttribute("aria-checked")).toBe("true");
  });

  it("stays reachable in the icon rail", () => {
    const { onLogout } = renderShell({}, false);
    expect(document.querySelector('[data-slot="sidebar"]')?.getAttribute("data-state")).toBe("collapsed");
    expect(trigger().tabIndex).toBe(0);
    fireEvent.click(within(openMenu()).getByRole("menuitem", { name: "Log out" }));
    expect(onLogout).toHaveBeenCalledTimes(1);
  });

  it("reads as the current place only while the person is on their own pages", () => {
    renderShell();
    expect(trigger().getAttribute("data-active")).toBe("false");
  });

  it("marks the row active on the host's account pages", () => {
    renderShell({ active: true });
    expect(trigger().getAttribute("data-active")).toBe("true");
  });

  it("leaves out the second line when the name is the email", () => {
    renderShell({ name: "ada.lovelace@corp.test", email: "ada.lovelace@corp.test" });
    expect(within(trigger()).getAllByText("ada.lovelace@corp.test")).toHaveLength(1);
    expect(within(trigger()).getByText("AL")).toBeTruthy();
  });

  it("closes the mobile drawer when a page is picked", () => {
    window.innerWidth = 390;
    const { onProfile } = renderShell();
    fireEvent.click(screen.getByRole("button", { name: "Toggle Sidebar" }));
    expect(screen.getByRole("dialog")).toBeTruthy();
    fireEvent.click(within(openMenu()).getByRole("menuitem", { name: "Profile" }));
    expect(onProfile).toHaveBeenCalledTimes(1);
    expect(screen.queryByRole("dialog")).toBeNull();
  });
});
