import { Monitor, Moon, Sun } from "lucide-react";
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "@tokamak/ui";

import { useTheme } from "@/components/themes/theme-provider";
import { THEME } from "@/constants";
import { type DetailMode, useUIPreferences } from "@/stores/ui-preferences-store";

const THEME_OPTIONS = [
  { value: THEME.LIGHT, label: "Light", icon: Sun },
  { value: THEME.DARK, label: "Dark", icon: Moon },
  { value: THEME.SYSTEM, label: "Use system setting", icon: Monitor },
] as const;

function Row({
  title,
  hint,
  children,
}: {
  title: string;
  hint?: string;
  children: React.ReactNode;
}) {
  return (
    <div className="flex flex-col items-start justify-between gap-3 sm:flex-row sm:gap-6 border-t border-border py-4 first:border-t-0">
      <div className="min-w-0">
        <p className="text-sm font-medium text-foreground">{title}</p>
        {hint ? (
          <p className="mt-0.5 text-sm text-muted-foreground">{hint}</p>
        ) : null}
      </div>
      <div className="shrink-0">{children}</div>
    </div>
  );
}

// PreferencesSettings carries exactly one control: the theme.
//
// It used to render the per-user personalization object the retired settings
// API stored — nickname, occupation, custom instructions, web search, code
// execution, request tracing. That object fed a server-side prompt-injection
// pipeline, and Tokamak is now a faithful API router: what the caller sends is
// what the provider receives. The settings API and the pipeline behind it are
// gone, so the controls that wrote to them are gone with it.
//
// Theme stays because it never went to the server: ThemeProvider keeps it in
// localStorage, per device.
//
// Privacy below is static prose. /settings/privacy redirects here for it.
// The page is part of the Account area (/account/preferences).
export function PreferencesSettings() {
  const { theme, setTheme } = useTheme();
  const detailMode = useUIPreferences((s) => s.detailMode);
  const setDetailMode = useUIPreferences((s) => s.setDetailMode);

  return (
    <div className="space-y-10">
      <section>
        <h2 className="mb-1 text-base font-semibold">Appearance</h2>
        <Row title="Theme" hint="Applies to this device only.">
          <Select
            value={theme}
            onValueChange={(v) => setTheme(v as typeof theme)}
          >
            <SelectTrigger aria-label="Theme" className="h-9 w-52">
              <SelectValue />
            </SelectTrigger>
            <SelectContent>
              {THEME_OPTIONS.map((o) => (
                <SelectItem key={o.value} value={o.value}>
                  {o.label}
                </SelectItem>
              ))}
            </SelectContent>
          </Select>
        </Row>
        <Row
          title="Detail level"
          hint="Simple shows the summary. Advanced adds comparisons, breakdowns and investigation detail on Home, Analytics, People and Agents. It never changes what you are allowed to see, and it is stored on this device."
        >
          <Select
            value={detailMode}
            onValueChange={(v) => setDetailMode(v as DetailMode)}
          >
            <SelectTrigger aria-label="Detail level" className="h-9 w-52">
              <SelectValue />
            </SelectTrigger>
            <SelectContent>
              <SelectItem value="simple">Simple</SelectItem>
              <SelectItem value="advanced">Advanced</SelectItem>
            </SelectContent>
          </Select>
        </Row>
      </section>

      <section>
        <h2 className="mb-1 text-base font-semibold">Privacy</h2>
        <p className="text-sm text-muted-foreground">
          Requests are processed by this Tokamak deployment and its configured
          model providers. Ask your deployment operator about data retention,
          access and provider policies. Your theme preference is stored on this
          device.
        </p>
      </section>
    </div>
  );
}
