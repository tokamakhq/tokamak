import type { ReactNode } from "react";
import { ThemeProvider as TokamakThemeProvider, useTheme } from "@tokamak/ui";

import { LOCAL_STORAGE_KEY } from "@/constants";

// The theme provider is the design system's (@tokamak/ui). This wrapper only
// pins the app's storage key and maps the retired themes an older build stored
// (`high-contrast`, `sepia`, `forest`) onto the two that exist today, so a
// returning user is migrated silently.
export function ThemeProvider({ children, forcedTheme }: { children: ReactNode; forcedTheme?: "light" | "dark" }) {
  return (
    <TokamakThemeProvider
      storageKey={LOCAL_STORAGE_KEY.THEME}
      forcedTheme={forcedTheme}
      legacyValues={{ "high-contrast": "dark", sepia: "light", forest: "light" }}
    >
      {children}
    </TokamakThemeProvider>
  );
}

export { useTheme };
export type { Theme } from "@tokamak/ui";
