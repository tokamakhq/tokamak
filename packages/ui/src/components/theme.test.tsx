import { act, render, screen } from "@testing-library/react";
import { beforeEach, describe, expect, it } from "vitest";

import { ThemeProvider, useTheme } from "./theme";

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

function Probe() {
  const { theme, resolvedTheme, setTheme } = useTheme();
  return (
    <div>
      <span data-testid="theme">{theme}</span>
      <span data-testid="resolved">{resolvedTheme}</span>
      <button type="button" onClick={() => setTheme("dark")}>
        dark
      </button>
    </div>
  );
}

describe("ThemeProvider", () => {
  beforeEach(() => {
    window.localStorage.clear();
    document.documentElement.classList.remove("light", "dark");
  });

  it("applies the resolved theme as a class on <html> and persists the choice", () => {
    render(
      <ThemeProvider storageKey="t">
        <Probe />
      </ThemeProvider>,
    );
    expect(document.documentElement.classList.contains("light")).toBe(true);
    act(() => {
      screen.getByRole("button", { name: "dark" }).click();
    });
    expect(document.documentElement.classList.contains("dark")).toBe(true);
    expect(document.documentElement.classList.contains("light")).toBe(false);
    expect(window.localStorage.getItem("t")).toBe("dark");
    expect(screen.getByTestId("resolved").textContent).toBe("dark");
  });

  it("forces a surface theme without replacing the saved preference", () => {
    window.localStorage.setItem("t", "dark");
    const { rerender } = render(
      <ThemeProvider storageKey="t" forcedTheme="light">
        <Probe />
      </ThemeProvider>,
    );
    expect(document.documentElement.classList.contains("light")).toBe(true);
    expect(document.documentElement.style.colorScheme).toBe("light");
    expect(screen.getByTestId("theme").textContent).toBe("dark");
    expect(screen.getByTestId("resolved").textContent).toBe("light");
    expect(window.localStorage.getItem("t")).toBe("dark");
    rerender(
      <ThemeProvider storageKey="t">
        <Probe />
      </ThemeProvider>,
    );
    expect(document.documentElement.classList.contains("dark")).toBe(true);
    expect(document.documentElement.style.colorScheme).toBe("dark");
    expect(screen.getByTestId("resolved").textContent).toBe("dark");
    expect(window.localStorage.getItem("t")).toBe("dark");
  });

  it("preserves changes to the preference while the surface theme is forced", () => {
    const { rerender } = render(
      <ThemeProvider storageKey="t" forcedTheme="light">
        <Probe />
      </ThemeProvider>,
    );
    act(() => {
      screen.getByRole("button", { name: "dark" }).click();
    });
    expect(document.documentElement.classList.contains("light")).toBe(true);
    expect(window.localStorage.getItem("t")).toBe("dark");
    rerender(
      <ThemeProvider storageKey="t">
        <Probe />
      </ThemeProvider>,
    );
    expect(document.documentElement.classList.contains("dark")).toBe(true);
  });

  it("migrates retired stored values once", () => {
    window.localStorage.setItem("t", "sepia");
    render(
      <ThemeProvider storageKey="t" legacyValues={{ sepia: "light", "high-contrast": "dark" }}>
        <Probe />
      </ThemeProvider>,
    );
    expect(screen.getByTestId("theme").textContent).toBe("light");
    expect(window.localStorage.getItem("t")).toBe("light");
  });

  it("throws when used outside the provider", () => {
    expect(() => render(<Probe />)).toThrow(/ThemeProvider/);
  });
});
