import { fireEvent, render, screen } from "@testing-library/react";
import { describe, expect, it } from "vitest";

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

const nav = [
  {
    id: "org",
    label: "Organization",
    items: [
      { id: "overview", title: "Overview", href: "/overview", active: true },
      { id: "keys", title: "API keys", href: "/keys", badge: 3 },
      {
        id: "models",
        title: "Models",
        href: "/models",
        children: [
          { id: "providers", title: "Providers", href: "/models/providers", active: true },
          { id: "catalogs", title: "Catalogs", href: "/models/catalogs" },
        ],
      },
    ],
  },
];

const renderLink = ({
  href,
  children,
  className,
  onClick,
}: {
  href: string;
  children: React.ReactNode;
  className?: string;
  onClick?: () => void;
}) => (
  <a href={href} className={className} onClick={onClick}>
    {children}
  </a>
);

describe("WorkspaceShell", () => {
  it("renders the brand, grouped nav, breadcrumbs, navbar slot and content", () => {
    render(
      <WorkspaceShell
        nav={nav}
        renderLink={renderLink}
        brand={<span>Jan</span>}
        breadcrumbs={[{ label: "Acme", href: "/" }, { label: "Overview" }]}
        navbarEnd={<button type="button">Theme</button>}
      >
        <p>Page body</p>
      </WorkspaceShell>,
    );
    expect(screen.getByText("Jan")).toBeTruthy();
    expect(screen.getByText("Organization")).toBeTruthy();
    expect(screen.getByRole("link", { name: /Overview/ })).toBeTruthy();
    expect(screen.getByText("3")).toBeTruthy();
    expect(screen.getByRole("button", { name: "Theme" })).toBeTruthy();
    expect(screen.getByText("Page body")).toBeTruthy();
    // Breadcrumb trail: the last crumb is the current page, the first is a link.
    expect(screen.getByRole("link", { name: "Acme" })).toBeTruthy();
    expect(screen.getByText("Overview", { selector: '[data-slot="breadcrumb-page"]' })).toBeTruthy();
  });

  it("expands a section's children only when it (or a child) is active", () => {
    render(
      <WorkspaceShell nav={nav} renderLink={renderLink} brand={<span>Jan</span>}>
        <p />
      </WorkspaceShell>,
    );
    expect(screen.getByRole("link", { name: "Providers" })).toBeTruthy();
    expect(screen.getByRole("link", { name: "Catalogs" })).toBeTruthy();
  });

  it("marks the active item for assistive tech", () => {
    render(
      <WorkspaceShell nav={nav} renderLink={renderLink} brand={<span>Jan</span>}>
        <p />
      </WorkspaceShell>,
    );
    const overview = screen.getByRole("link", { name: /Overview/ });
    expect(overview.getAttribute("data-active")).toBe("true");
  });

  it("keeps exactly one visible rail toggle on desktop, collapsed or expanded", () => {
    // biome-ignore lint/suspicious/noDocumentCookie: the provider hydrates open state from this cookie on mount; clear it so the case starts from defaultOpen
    document.cookie = "sidebar:state=; max-age=0; path=/";
    render(
      <WorkspaceShell nav={nav} renderLink={renderLink} brand={<span>Jan</span>}>
        <p />
      </WorkspaceShell>,
    );
    const railState = () => document.querySelector('[data-slot="sidebar"]')?.getAttribute("data-state");
    // jsdom applies no stylesheet, so "visible on desktop" means not `md:hidden`.
    // The edge rail also answers to "Toggle Sidebar" but is out of the tab order.
    const visibleTrigger = () => {
      const triggers = screen
        .getAllByRole("button", { name: "Toggle Sidebar" })
        .filter((el) => el.dataset.slot === "sidebar-trigger" && !el.classList.contains("md:hidden"));
      expect(triggers).toHaveLength(1);
      expect(triggers[0].tabIndex).toBe(0);
      return triggers[0];
    };

    expect(railState()).toBe("expanded");
    const collapse = visibleTrigger();
    collapse.focus();
    fireEvent.click(collapse);
    expect(railState()).toBe("collapsed");
    const expand = visibleTrigger();
    expect(expand.closest('[data-slot="workspace-navbar"]')).toBeTruthy();
    // Focus follows the toggle to where it now lives, so a keyboard user can toggle straight back.
    expect(document.activeElement).toBe(expand);
    fireEvent.click(expand);
    expect(railState()).toBe("expanded");
    expect(document.activeElement).toBe(visibleTrigger());
  });
});
