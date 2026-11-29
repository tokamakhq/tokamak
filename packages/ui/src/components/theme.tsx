import * as DropdownMenuPrimitive from "@radix-ui/react-dropdown-menu";
import { Check, Monitor, Moon, Sun } from "lucide-react";
import * as React from "react";

import { Button } from "./button";
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuRadioGroup,
  DropdownMenuTrigger,
} from "./dropdown-menu";

/**
 * Theme handling for every Tokamak surface.
 *
 * The design tokens switch on a `.dark` class on `<html>` (see tokens.css), so
 * a surface that never adds that class is permanently light no matter what the
 * user's OS says — which is exactly what happened to the admin console. This
 * provider is the one place that class is managed:
 *
 * - `theme` is `light | dark | system`; `system` follows `prefers-color-scheme`
 *   and re-evaluates when the OS setting changes.
 * - the choice persists under `storageKey` (default `theme`);
 * - `legacyValues` maps retired stored values onto a current one, once, so an
 *   app that used to ship extra themes can migrate silently.
 *
 * `ThemeToggle` is the matching control: a quiet icon button with a three-way
 * menu. It uses the View Transitions API for a circular reveal when the
 * browser supports it and degrades to an instant switch otherwise.
 * `ThemeMenuRow` is the same choice as a row inside an existing menu (the
 * workspace account menu), for a host that folds the theme in there instead.
 */
type Theme = "light" | "dark" | "system";

type ThemeContextValue = {
  theme: Theme;
  /** The theme actually applied: `system` resolved against the OS. */
  resolvedTheme: "light" | "dark";
  setTheme: (theme: Theme) => void;
};

const ThemeContext = React.createContext<ThemeContextValue | undefined>(undefined);

function readStored(storageKey: string, legacyValues?: Record<string, Theme>): Theme | null {
  try {
    const stored = window.localStorage.getItem(storageKey);
    if (!stored) return null;
    if (stored === "light" || stored === "dark" || stored === "system") return stored;
    const migrated = legacyValues?.[stored];
    if (migrated) {
      window.localStorage.setItem(storageKey, migrated);
      return migrated;
    }
    return null;
  } catch {
    return null;
  }
}

function systemPrefersDark(): boolean {
  return typeof window !== "undefined" && window.matchMedia("(prefers-color-scheme: dark)").matches;
}

interface ThemeProviderProps {
  children: React.ReactNode;
  defaultTheme?: Theme;
  forcedTheme?: "light" | "dark";
  storageKey?: string;
  /** Retired stored values → the theme they should become. */
  legacyValues?: Record<string, Theme>;
}

function ThemeProvider({
  children,
  defaultTheme = "system",
  forcedTheme,
  storageKey = "theme",
  legacyValues,
}: ThemeProviderProps) {
  const [theme, setThemeState] = React.useState<Theme>(
    () => readStored(storageKey, legacyValues) ?? defaultTheme,
  );
  const [systemDark, setSystemDark] = React.useState<boolean>(systemPrefersDark);

  React.useEffect(() => {
    const media = window.matchMedia("(prefers-color-scheme: dark)");
    const onChange = (e: MediaQueryListEvent) => setSystemDark(e.matches);
    media.addEventListener("change", onChange);
    return () => media.removeEventListener("change", onChange);
  }, []);

  const resolvedTheme: "light" | "dark" =
    forcedTheme ?? (theme === "system" ? (systemDark ? "dark" : "light") : theme);

  React.useEffect(() => {
    const root = window.document.documentElement;
    root.classList.remove("light", "dark");
    root.classList.add(resolvedTheme);
    root.style.colorScheme = resolvedTheme;
  }, [resolvedTheme]);

  const setTheme = React.useCallback(
    (next: Theme) => {
      try {
        window.localStorage.setItem(storageKey, next);
      } catch {
        // Storage can be unavailable (private mode, blocked); the in-memory
        // choice still applies for this session.
      }
      setThemeState(next);
    },
    [storageKey],
  );

  const value = React.useMemo(
    () => ({ theme, resolvedTheme, setTheme }),
    [theme, resolvedTheme, setTheme],
  );

  return <ThemeContext.Provider value={value}>{children}</ThemeContext.Provider>;
}

function useTheme(): ThemeContextValue {
  const ctx = React.useContext(ThemeContext);
  if (!ctx) {
    throw new Error("useTheme must be used within a ThemeProvider");
  }
  return ctx;
}

const THEME_OPTIONS: { value: Theme; label: string; icon: React.ReactNode }[] = [
  { value: "light", label: "Light", icon: <Sun /> },
  { value: "dark", label: "Dark", icon: <Moon /> },
  { value: "system", label: "System", icon: <Monitor /> },
];

function ThemeIcon({ theme }: { theme: Theme }) {
  if (theme === "dark") return <Moon />;
  if (theme === "system") return <Monitor />;
  return <Sun />;
}

// Applies `next` as a circle growing from `origin` where the browser has the
// View Transitions API, instantly otherwise.
function revealTheme(setTheme: (theme: Theme) => void, next: Theme, origin: Element | null) {
  const doc = document as Document & {
    startViewTransition?: (cb: () => void) => { ready: Promise<void> };
  };
  if (!origin || typeof doc.startViewTransition !== "function") {
    setTheme(next);
    return;
  }
  const { top, left, width, height } = origin.getBoundingClientRect();
  const x = left + width / 2;
  const y = top + height / 2;
  const radius = Math.hypot(Math.max(x, window.innerWidth - x), Math.max(y, window.innerHeight - y));
  const transition = doc.startViewTransition(() => setTheme(next));
  transition.ready
    .then(() => {
      document.documentElement.animate(
        { clipPath: [`circle(0px at ${x}px ${y}px)`, `circle(${radius}px at ${x}px ${y}px)`] },
        { duration: 450, easing: "ease-in-out", pseudoElement: "::view-transition-new(root)" },
      );
    })
    .catch(() => {
      // The theme is already applied; the reveal is decoration.
    });
}

interface ThemeToggleProps {
  className?: string;
  /** Button size; `icon-sm` fits a 52px navbar. */
  size?: "icon-xs" | "icon-sm" | "icon";
}

function ThemeToggle({ className, size = "icon-sm" }: ThemeToggleProps) {
  const { theme, setTheme } = useTheme();
  const buttonRef = React.useRef<HTMLButtonElement>(null);

  const change = (next: Theme) => revealTheme(setTheme, next, buttonRef.current);

  return (
    <DropdownMenu>
      <DropdownMenuTrigger asChild>
        <Button
          ref={buttonRef}
          variant="ghost"
          size={size}
          className={className}
          data-slot="theme-toggle"
          aria-label="Change theme"
        >
          <ThemeIcon theme={theme} />
        </Button>
      </DropdownMenuTrigger>
      <DropdownMenuContent align="end">
        {THEME_OPTIONS.map(({ value, label, icon }) => (
          <DropdownMenuItem key={value} onClick={() => change(value)} className="gap-2">
            {icon}
            {label}
            {theme === value && <Check className="ml-auto" />}
          </DropdownMenuItem>
        ))}
      </DropdownMenuContent>
    </DropdownMenu>
  );
}

// Render inside a `DropdownMenuContent`: one row, "Theme" beside a Light /
// Dark / System segmented control. A submenu would need room beside the menu,
// and a full-width menu on a phone has none. Picking keeps the menu open so the
// change is visible, and the reveal grows from the option picked.
function ThemeMenuRow() {
  const { theme, setTheme } = useTheme();

  return (
    <div data-slot="theme-menu-row" className="flex items-center gap-2 px-2 py-0.5 text-sm">
      <span className="text-muted-foreground [&>svg]:size-4" aria-hidden="true">
        <ThemeIcon theme={theme} />
      </span>
      <span className="flex-1">Theme</span>
      <DropdownMenuRadioGroup
        value={theme}
        aria-label="Theme"
        className="flex overflow-hidden rounded-md border border-border"
      >
        {THEME_OPTIONS.map(({ value, label, icon }) => (
          <DropdownMenuPrimitive.RadioItem
            key={value}
            value={value}
            aria-label={label}
            title={label}
            onSelect={(event) => {
              event.preventDefault();
              revealTheme(setTheme, value, event.currentTarget as Element);
            }}
            className="flex size-7 cursor-default items-center justify-center border-l border-border text-muted-foreground outline-hidden first:border-l-0 hover:bg-muted hover:text-foreground focus:ring-2 focus:ring-ring focus:ring-inset data-[state=checked]:bg-primary/10 data-[state=checked]:text-primary [&_svg]:size-3.5"
          >
            {icon}
          </DropdownMenuPrimitive.RadioItem>
        ))}
      </DropdownMenuRadioGroup>
    </div>
  );
}

export {
  ThemeProvider,
  ThemeToggle,
  ThemeMenuRow,
  useTheme,
  type Theme,
  type ThemeProviderProps,
  type ThemeToggleProps,
};
