import { create } from "zustand";
import { createJSONStorage, persist } from "zustand/middleware";

// Simple / Advanced is an INFORMATION-DEPTH preference, not a permission and
// not a layout switch. Simple is the default summary; Advanced adds metrics,
// comparisons and investigation detail on Home, Analytics, People and
// Agents, and screen width alone decides the arrangement (an adjacent detail
// panel on a wide display, stacked on a laptop). It is stored per device,
// like the theme, and is never switched on because a monitor is wide.
export type DetailMode = "simple" | "advanced";

interface UIPreferencesState {
  detailMode: DetailMode;
  setDetailMode: (mode: DetailMode) => void;
  toggleDetailMode: () => void;
}

export const useUIPreferences = create<UIPreferencesState>()(
  persist(
    (set) => ({
      detailMode: "simple",
      setDetailMode: (mode) => set({ detailMode: mode }),
      toggleDetailMode: () =>
        set((state) => ({ detailMode: state.detailMode === "simple" ? "advanced" : "simple" })),
    }),
    {
      name: "ui-preferences-storage",
      storage: createJSONStorage(() => localStorage),
      partialize: (state) => ({ detailMode: state.detailMode }),
    },
  ),
);

/** Convenience selector: true when the Advanced depth is selected. */
export function useAdvanced(): boolean {
  return useUIPreferences((s) => s.detailMode === "advanced");
}
