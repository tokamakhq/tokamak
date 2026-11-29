import { useCallback, useEffect, useMemo, useState } from "react";
import {
  ChevronDown,
  ChevronRight,
  Loader2,
  Lock,
  RefreshCw,
  RotateCcw,
  Save,
  Search,
  Zap,
} from "lucide-react";
import {
  AlertDialog,
  AlertDialogAction,
  AlertDialogCancel,
  AlertDialogContent,
  AlertDialogDescription,
  AlertDialogFooter,
  AlertDialogHeader,
  AlertDialogTitle,
  AlertDialogTrigger,
  Badge,
  Button,
  Input,
  PageHeader,
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
  Switch,
  Tabs,
  TabsList,
  TabsTrigger,
  toast,
} from "@tokamak/ui";
import { platformSettingsService } from "@/services/platform-settings-service";
import { IncidentControls } from "./incident-controls";
import { EnvironmentView } from "./environment-view";
import { settingsAccess, usePlatformRbacStore } from "@/stores/platform-rbac-store";

// Platform Settings — typed editor over the non-sensitive, admin-manageable
// runtime settings core exposes at /v1/admin/config. Core rows apply to core
// itself: hot ones online, restart ones at the next core boot.
//
// A bounded set of PEER rows is editable too — today the gateway's rate-limit
// and admission-control knobs. Core cannot see another binary's environment,
// so those are not written anywhere near the gateway: core stores the
// override, and the gateway polls for it and republishes it into its own
// running configuration. The edit is therefore durable at once and live
// within about a poll interval, on every replica. Every other peer row stays
// catalog metadata, and credentials and security/financial policy never
// appear here at all.

// Entry identity is the (service, config_key) pair — core rows use the
// legacy reader key while peer-service rows use the runtime name, and the
// two namespaces are only disjoint by convention. Every per-row state map
// keys on this, never on the bare config_key.
function rowId(entry: AdminConfigEntry): string {
  return `${entry.service}:${entry.config_key}`;
}

const SERVICE_ORDER = ["core", "auth", "billing", "gateway"];
const SERVICE_LABEL: Record<string, string> = {
  core: "Core",
  auth: "Auth (read-only)",
  billing: "Billing (read-only)",
  gateway: "Gateway",
};

// The tab labels carry a "(read-only)" suffix for services with nothing
// editable; prose wants the bare name.
function serviceName(service: string): string {
  return (SERVICE_LABEL[service] ?? service).replace(" (read-only)", "");
}

function savedMessage(entry: AdminConfigEntry): string {
  if (entry.reload_class !== "hot") {
    return `${entry.config_key} saved — applies after the next ${serviceName(entry.service)} restart`;
  }
  if (entry.service === "core") {
    return `${entry.config_key} applied online`;
  }
  // A peer service pulls its overrides from core on a timer, so the write is
  // durable immediately but the running binary is a poll behind. Saying
  // "applied" here would have the operator watching for an effect that has
  // not happened yet and concluding the setting does not work.
  return `${entry.config_key} saved — ${serviceName(entry.service)} picks it up within about a minute`;
}

export function PlatformSettings() {
  const [view, setView] = useState("settings");
  // Nothing else in the console loads platform access, so this page must, or
  // the permission set stays empty and every operator is refused.
  const loadPlatformAccess = usePlatformRbacStore((s) => s.loadPlatformAccess);
  const access = usePlatformRbacStore(settingsAccess);
  const accessError = usePlatformRbacStore((s) => s.lastError);
  useEffect(() => {
    void loadPlatformAccess();
  }, [loadPlatformAccess]);
  if (access === "error") {
    return (
      <div className="space-y-2 text-sm text-muted-foreground">
        <p>Could not load your platform permissions: {accessError}</p>
        <Button variant="outline" size="sm" onClick={() => void loadPlatformAccess(true)}>
          <RefreshCw className="mr-2 h-4 w-4" />
          Retry
        </Button>
      </div>
    );
  }
  if (access === "loading") {
    return (
      <div className="flex items-center justify-center py-12" aria-label="Loading permissions">
        <Loader2 className="h-6 w-6 animate-spin text-muted-foreground" />
      </div>
    );
  }
  if (access === "denied") {
    return <p className="text-sm text-muted-foreground">Platform settings permission is required.</p>;
  }
  return (
    <div className="space-y-4">
      <Tabs value={view} onValueChange={setView}>
        <TabsList aria-label="Platform settings view">
          <TabsTrigger value="settings">Settings</TabsTrigger>
          <TabsTrigger value="environment">Environment</TabsTrigger>
        </TabsList>
      </Tabs>
      {view === "environment" ? <EnvironmentView /> : <SettingsEditor />}
    </div>
  );
}

function SettingsEditor() {
  const [entries, setEntries] = useState<AdminConfigEntry[]>([]);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState<string | null>(null);
  const [search, setSearch] = useState("");
  const [service, setService] = useState("core");
  const [drafts, setDrafts] = useState<Record<string, string>>({});
  const [busyKey, setBusyKey] = useState<string | null>(null);
  const [reloading, setReloading] = useState(false);
  const [collapsed, setCollapsed] = useState<Set<string>>(new Set());

  // No synchronous setState before the first await: `loading` starts true,
  // and manual retries flip it back in their event handlers.
  async function load() {
    try {
      const result = await platformSettingsService.list();
      setError(null);
      setEntries(result.data);
      // Collapse quiet categories by default; keep overridden/pending ones open.
      const quiet = new Set<string>();
      const loud = new Set<string>();
      for (const entry of result.data) {
        const id = `${entry.service}:${entry.category}`;
        if (entry.source === "admin" || entry.pending_restart) {
          loud.add(id);
        } else {
          quiet.add(id);
        }
      }
      for (const id of loud) quiet.delete(id);
      setCollapsed(quiet);
    } catch (err) {
      setError(err instanceof Error ? err.message : "Failed to load settings");
    } finally {
      setLoading(false);
    }
  }

  useEffect(() => {
    // Initial data fetch, the console-wide idiom (no query cache in this
    // app). All state updates inside load() happen after the first await.
    // eslint-disable-next-line react-hooks/set-state-in-effect
    void load();
  }, []);

  const mergeEntry = useCallback((updated: AdminConfigEntry) => {
    setEntries((prev) =>
      prev.map((e) => (rowId(e) === rowId(updated) ? updated : e)),
    );
    setDrafts((prev) => {
      const next = { ...prev };
      delete next[rowId(updated)];
      return next;
    });
  }, []);

  const saveValue = useCallback(
    async (entry: AdminConfigEntry, value: string) => {
      setBusyKey(rowId(entry));
      try {
        const updated = await platformSettingsService.update(
          entry.config_key,
          value,
        );
        mergeEntry(updated);
        toast.success(savedMessage(updated));
      } catch (err) {
        toast.error(
          err instanceof Error ? err.message : "Failed to save setting",
        );
      } finally {
        setBusyKey(null);
      }
    },
    [mergeEntry],
  );

  const resetValue = useCallback(
    async (entry: AdminConfigEntry) => {
      setBusyKey(rowId(entry));
      try {
        const updated = await platformSettingsService.resetKey(
          entry.config_key,
        );
        mergeEntry(updated);
        toast.success(
          updated.reload_class === "hot"
            ? `${updated.config_key} reset — environment value applied online`
            : `${updated.config_key} reset — environment value applies after the next core restart`,
        );
      } catch (err) {
        toast.error(
          err instanceof Error ? err.message : "Failed to reset setting",
        );
      } finally {
        setBusyKey(null);
      }
    },
    [mergeEntry],
  );

  async function handleReloadAll() {
    setReloading(true);
    try {
      await platformSettingsService.reloadFromEnv();
      await load();
      toast.success(
        "Overrides cleared — hot settings reverted online, restart-class settings revert at the next core restart",
      );
    } catch (err) {
      toast.error(
        err instanceof Error ? err.message : "Failed to reload from env",
      );
    } finally {
      setReloading(false);
    }
  }

  const services = useMemo(() => {
    const present = new Set(entries.map((e) => e.service));
    return SERVICE_ORDER.filter((s) => present.has(s)).concat(
      [...present].filter((s) => !SERVICE_ORDER.includes(s)).sort(),
    );
  }, [entries]);

  const visible = useMemo(() => {
    const q = search.trim().toLowerCase();
    return entries.filter((e) => {
      if (e.service !== service) return false;
      if (!q) return true;
      return (
        e.config_key.toLowerCase().includes(q) ||
        e.runtime_name.toLowerCase().includes(q) ||
        e.description.toLowerCase().includes(q) ||
        e.category.toLowerCase().includes(q)
      );
    });
  }, [entries, service, search]);

  const grouped = useMemo(() => {
    const acc = new Map<string, AdminConfigEntry[]>();
    for (const entry of visible) {
      const cat = entry.category || "General";
      const list = acc.get(cat) ?? [];
      list.push(entry);
      acc.set(cat, list);
    }
    return [...acc.entries()].sort(([a], [b]) => a.localeCompare(b));
  }, [visible]);

  // Counted per tab: an override on another service's tab is not something
  // the number beside "N settings" can honestly claim.
  const overriddenCount = entries.filter(
    (e) => e.service === service && e.source === "admin",
  ).length;
  const editableCount = entries.filter(
    (e) => e.service === service && e.editable,
  ).length;
  const pendingRestart = entries.filter((e) => e.pending_restart);
  const searching = search.trim() !== "";

  const toggleCategory = (id: string) => {
    setCollapsed((prev) => {
      const next = new Set(prev);
      if (next.has(id)) next.delete(id);
      else next.add(id);
      return next;
    });
  };

  if (loading) {
    return (
      <div className="flex min-h-[400px] items-center justify-center">
        <Loader2 className="h-6 w-6 animate-spin text-muted-foreground" />
      </div>
    );
  }

  if (error) {
    return (
      <div className="rounded-lg border border-destructive/50 bg-destructive/10 p-6">
        <p className="text-sm text-destructive">{error}</p>
        <Button
          variant="outline"
          size="sm"
          className="mt-2"
          onClick={() => {
            setLoading(true);
            setError(null);
            void load();
          }}
        >
          Retry
        </Button>
      </div>
    );
  }

  return (
    <div className="space-y-4">
      <PageHeader
        title="Platform settings"
        description="Non-sensitive runtime settings. Hot settings apply online; restart-class settings apply at the next core restart. Credentials and security/financial policy are deployment-owned and never appear here."
        actions={
          <AlertDialog>
            <AlertDialogTrigger asChild>
              <Button variant="outline" size="sm" disabled={reloading}>
                {reloading ? (
                  <Loader2 className="mr-2 h-4 w-4 animate-spin" />
                ) : (
                  <RefreshCw className="mr-2 h-4 w-4" />
                )}
                Reset all to environment
              </Button>
            </AlertDialogTrigger>
            <AlertDialogContent>
              <AlertDialogHeader>
                <AlertDialogTitle>
                  Reset all settings to environment values?
                </AlertDialogTitle>
                <AlertDialogDescription>
                  Every admin override is discarded. Hot settings revert
                  online immediately; restart-class settings revert at the
                  next core restart. Environment values recorded at the last
                  core boot are used.
                </AlertDialogDescription>
              </AlertDialogHeader>
              <AlertDialogFooter>
                <AlertDialogCancel>Cancel</AlertDialogCancel>
                <AlertDialogAction onClick={handleReloadAll}>
                  Reset all
                </AlertDialogAction>
              </AlertDialogFooter>
            </AlertDialogContent>
          </AlertDialog>
        }
      />

      {pendingRestart.length > 0 && (
        <div className="rounded-md border border-amber-300 bg-amber-50 px-3 py-2 text-sm text-amber-800 dark:border-amber-800 dark:bg-amber-950/20 dark:text-amber-400">
          {pendingRestart.length} setting
          {pendingRestart.length === 1 ? "" : "s"} awaiting a core restart:{" "}
          <code className="font-mono">
            {pendingRestart.map((e) => e.config_key).join(", ")}
          </code>
        </div>
      )}

      <IncidentControls entries={entries} />

      <div className="flex flex-wrap items-center gap-3">
        <div className="relative">
          <Search className="pointer-events-none absolute left-2.5 top-1/2 h-4 w-4 -translate-y-1/2 text-muted-foreground" />
          <Input
            value={search}
            onChange={(e) => setSearch(e.target.value)}
            placeholder="Search settings…"
            className="h-9 w-72 pl-8"
            aria-label="Search settings"
          />
        </div>
        <Tabs value={service} onValueChange={setService}>
          <TabsList aria-label="Service">
            {services.map((s) => (
              <TabsTrigger key={s} value={s}>
                {SERVICE_LABEL[s] ?? s}
              </TabsTrigger>
            ))}
          </TabsList>
        </Tabs>
        <span className="text-sm text-muted-foreground">
          {visible.length} settings
          {overriddenCount > 0 ? ` · ${overriddenCount} overridden` : ""}
        </span>
      </div>

      {service !== "core" &&
        (editableCount > 0 ? (
          <div className="rounded-md border bg-muted/40 px-3 py-2 text-sm text-muted-foreground">
            Editable rows are stored here and delivered to every running{" "}
            {serviceName(service)} replica on its next poll — no restart, no
            redeploy — so a change takes about a minute to show up in traffic.
            Resetting a row hands the setting back to the value that service
            was deployed with. Read-only rows show recently reported values when
            observed pods agree. The Environment view shows each pod and its report age.
          </div>
        ) : (
          <div className="rounded-md border bg-muted/40 px-3 py-2 text-sm text-muted-foreground">
            Read-only configuration: these settings belong to the{" "}
            {serviceName(service)} binary and are deployment-owned. Values
            shown come from recently observed pods. Unavailable or differing
            reports are marked explicitly.
          </div>
        ))}

      <div className="space-y-2">
        {grouped.length === 0 && (
          <p className="py-8 text-center text-sm text-muted-foreground">
            No settings match this search.
          </p>
        )}
        {grouped.map(([category, items]) => {
          const id = `${service}:${category}`;
          const isOpen = searching || !collapsed.has(id);
          const catOverridden = items.filter(
            (e) => e.source === "admin",
          ).length;
          return (
            <div key={id} className="rounded-lg border bg-card">
              <button
                type="button"
                className="flex w-full items-center justify-between px-4 py-3 text-left transition-colors hover:bg-muted/50"
                onClick={() => toggleCategory(id)}
              >
                <div className="flex items-center gap-2">
                  {isOpen ? (
                    <ChevronDown className="h-4 w-4 text-muted-foreground" />
                  ) : (
                    <ChevronRight className="h-4 w-4 text-muted-foreground" />
                  )}
                  <span className="text-sm font-medium">{category}</span>
                  <span className="text-xs text-muted-foreground">
                    ({items.length})
                  </span>
                </div>
                {catOverridden > 0 && (
                  <Badge
                    variant="outline"
                    className="border-amber-400/60 text-amber-600 dark:text-amber-400"
                  >
                    {catOverridden} overridden
                  </Badge>
                )}
              </button>
              {isOpen && (
                <div className="border-t">
                  {items.map((entry) => (
                    <SettingRow
                      key={rowId(entry)}
                      entry={entry}
                      draft={drafts[rowId(entry)]}
                      busy={busyKey === rowId(entry)}
                      onDraft={(value) =>
                        setDrafts((prev) => ({
                          ...prev,
                          [rowId(entry)]: value,
                        }))
                      }
                      onCancelDraft={() =>
                        setDrafts((prev) => {
                          const next = { ...prev };
                          delete next[rowId(entry)];
                          return next;
                        })
                      }
                      onSave={(value) => saveValue(entry, value)}
                      onReset={() => resetValue(entry)}
                    />
                  ))}
                </div>
              )}
            </div>
          );
        })}
      </div>
    </div>
  );
}

interface SettingRowProps {
  entry: AdminConfigEntry;
  draft: string | undefined;
  busy: boolean;
  onDraft: (value: string) => void;
  onCancelDraft: () => void;
  onSave: (value: string) => void;
  onReset: () => void;
}

function SettingRow({
  entry,
  draft,
  busy,
  onDraft,
  onCancelDraft,
  onSave,
  onReset,
}: SettingRowProps) {
  const dirty = draft !== undefined && draft !== entry.config_value;

  return (
    <div className="border-b px-4 py-3 transition-colors last:border-b-0 hover:bg-muted/30">
      <div className="flex flex-wrap items-start justify-between gap-x-4 gap-y-2">
        <div className="min-w-0 flex-1">
          <div className="mb-0.5 flex flex-wrap items-center gap-2">
            <code className="font-mono text-sm font-medium">
              {entry.config_key}
            </code>
            {!entry.editable && (
              <Badge variant="outline" className="gap-1">
                <Lock className="h-3 w-3" /> read-only
              </Badge>
            )}
            {entry.editable && entry.reload_class === "hot" && (
              <Badge
                variant="outline"
                className="gap-1 border-success/50 text-success"
              >
                <Zap className="h-3 w-3" /> applies online
              </Badge>
            )}
            {entry.editable && entry.reload_class === "restart" && (
              <Badge variant="outline">restart to apply</Badge>
            )}
            {entry.source === "admin" && (
              <Badge
                variant="outline"
                className="border-amber-400/60 text-amber-600 dark:text-amber-400"
              >
                override
              </Badge>
            )}
            {entry.pending_restart && (
              <Badge
                variant="outline"
                className="border-amber-400/60 text-amber-600 dark:text-amber-400"
              >
                pending restart
              </Badge>
            )}
          </div>
          <p className="text-xs text-muted-foreground">
            {entry.description || entry.runtime_name}
          </p>
          <div className="mt-1.5 flex flex-wrap items-center gap-x-4 gap-y-1 text-xs text-muted-foreground">
            <span className="font-mono">{entry.runtime_name}</span>
            <span>
              type <code className="rounded bg-muted px-1">{entry.value_type}</code>
            </span>
            {entry.default_value !== "" && (
              <span>
                default{" "}
                <code className="rounded bg-muted px-1">
                  {entry.default_value}
                </code>
              </span>
            )}
            {entry.source === "admin" && entry.env_value !== "" && (
              <span>
                env{" "}
                <code className="rounded bg-muted px-1">{entry.env_value}</code>
              </span>
            )}
            {entry.pending_restart && (
              <span>
                running{" "}
                <code className="rounded bg-muted px-1">
                  {entry.applied_value || "(empty)"}
                </code>
              </span>
            )}
          </div>
        </div>

        <div className="flex shrink-0 items-center gap-2">
          {entry.editable ? (
            <>
              <SettingControl
                entry={entry}
                draft={draft}
                busy={busy}
                onDraft={onDraft}
                onSave={onSave}
              />
              {dirty && (
                <>
                  <Button
                    size="sm"
                    className="h-8"
                    onClick={() => onSave(draft)}
                    disabled={busy || draft.trim() === ""}
                    title={
                      draft.trim() === ""
                        ? "Empty values aren't allowed — reset the override to restore the environment value"
                        : undefined
                    }
                  >
                    {busy ? (
                      <Loader2 className="h-3.5 w-3.5 animate-spin" />
                    ) : (
                      <Save className="h-3.5 w-3.5" />
                    )}
                  </Button>
                  <Button
                    size="sm"
                    variant="ghost"
                    className="h-8"
                    onClick={onCancelDraft}
                    disabled={busy}
                  >
                    Cancel
                  </Button>
                </>
              )}
              {!dirty && entry.source === "admin" && (
                <Button
                  size="sm"
                  variant="ghost"
                  className="h-8"
                  onClick={onReset}
                  disabled={busy}
                  title="Reset to environment value"
                >
                  {busy ? (
                    <Loader2 className="h-3.5 w-3.5 animate-spin" />
                  ) : (
                    <RotateCcw className="h-3.5 w-3.5" />
                  )}
                </Button>
              )}
            </>
          ) : (
            <code className="rounded bg-muted px-2 py-1 text-xs">
              {entry.service === "core"
                ? entry.config_value || "(empty)"
                : entry.status === "reported"
                  ? entry.config_value || "(empty)"
                  : entry.status === "mixed" ? "Differs between observed pods" : "Not observed"}
            </code>
          )}
        </div>
      </div>
      {dirty && draft.trim() === "" && (
        <p className="mt-1.5 text-right text-xs text-amber-600 dark:text-amber-400">
          Empty values aren&apos;t allowed — use the reset action to restore
          the environment value.
        </p>
      )}
    </div>
  );
}

interface SettingControlProps {
  entry: AdminConfigEntry;
  draft: string | undefined;
  busy: boolean;
  onDraft: (value: string) => void;
  onSave: (value: string) => void;
}

// SettingControl picks the widget from the declared value type: booleans get
// a switch and option lists a select (both save immediately); everything
// else is a draft input saved explicitly.
function SettingControl({
  entry,
  draft,
  busy,
  onDraft,
  onSave,
}: SettingControlProps) {
  if (entry.value_type === "bool") {
    const on = (draft ?? entry.config_value).toLowerCase() === "true";
    return (
      <Switch
        checked={on}
        disabled={busy}
        onCheckedChange={(checked) => onSave(checked ? "true" : "false")}
        aria-label={entry.config_key}
      />
    );
  }

  if (entry.options && entry.options.length > 0) {
    return (
      <Select
        value={draft ?? entry.config_value}
        disabled={busy}
        onValueChange={(value) => onSave(value)}
      >
        <SelectTrigger className="h-8 w-44 text-sm" aria-label={entry.config_key}>
          {/* A peer row with no override has no stored value — core cannot
              read the gateway's environment — so name the catalog default
              rather than showing a bare "Select…" that reads as "unset". */}
          <SelectValue
            placeholder={
              entry.default_value ? `default: ${entry.default_value}` : "Select…"
            }
          />
        </SelectTrigger>
        <SelectContent>
          {entry.options.map((opt) => (
            <SelectItem key={opt} value={opt}>
              {opt}
            </SelectItem>
          ))}
        </SelectContent>
      </Select>
    );
  }

  const inputMode =
    entry.value_type === "int" || entry.value_type === "float"
      ? "decimal"
      : undefined;
  return (
    <Input
      value={draft ?? entry.config_value}
      onChange={(e) => onDraft(e.target.value)}
      inputMode={inputMode}
      placeholder={entry.default_value || "value"}
      className="h-8 w-52 text-sm"
      aria-label={entry.config_key}
      disabled={busy}
    />
  );
}
