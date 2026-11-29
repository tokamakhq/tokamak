import { create } from "zustand";
import { createJSONStorage, persist } from "zustand/middleware";

// What the person chose to hide on Home, per device: the setup checklist
// (for good, per organization) and a warning notice (for a day; a critical
// notice is never dismissable). Like the theme and the detail mode this is a
// convenience, not server state — a new browser shows the cards again.
interface HomePreferencesState {
  /** Organization ids whose setup checklist the person dismissed. */
  setupDismissed: Record<string, true>;
  /** Notice key → ISO time it was dismissed; expires after NOTICE_SNOOZE_MS. */
  noticesSnoozed: Record<string, string>;
  dismissSetup: (orgId: number) => void;
  snoozeNotice: (key: string, now?: Date) => void;
}

export const NOTICE_SNOOZE_MS = 24 * 60 * 60 * 1000;

export const useHomePreferences = create<HomePreferencesState>()(
  persist(
    (set) => ({
      setupDismissed: {},
      noticesSnoozed: {},
      dismissSetup: (orgId) =>
        set((s) => ({ setupDismissed: { ...s.setupDismissed, [String(orgId)]: true } })),
      snoozeNotice: (key, now = new Date()) =>
        set((s) => ({ noticesSnoozed: { ...s.noticesSnoozed, [key]: now.toISOString() } })),
    }),
    {
      name: "home-preferences-storage",
      storage: createJSONStorage(() => localStorage),
      partialize: (s) => ({ setupDismissed: s.setupDismissed, noticesSnoozed: s.noticesSnoozed }),
    },
  ),
);

/** A snoozed warning comes back after a day; the record itself is never deleted. */
export function noticeSnoozed(snoozed: Record<string, string>, key: string, now: Date = new Date()): boolean {
  const at = snoozed[key];
  if (!at) return false;
  const t = Date.parse(at);
  return Number.isFinite(t) && now.getTime() - t < NOTICE_SNOOZE_MS;
}
