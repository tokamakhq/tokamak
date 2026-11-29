import { useCallback, useEffect, useMemo, useState } from "react";
import { AlertTriangle, Loader2, RefreshCw, RotateCcw, Save } from "lucide-react";
import {
  AlertDialog,
  AlertDialogAction,
  AlertDialogCancel,
  AlertDialogContent,
  AlertDialogDescription,
  AlertDialogFooter,
  AlertDialogHeader,
  AlertDialogTitle,
  Badge,
  Button,
  Card,
  CardContent,
  CardDescription,
  CardHeader,
  CardTitle,
  PageHeader,
  Switch,
  toast,
} from "@tokamak/ui";
import {
  signInMethodsService,
  type SignInMethod,
  type SignInMethodsResponse,
} from "@/services/sign-in-methods-service";
import {
  WAYS_IN,
  buildPatch,
  changedIds,
  describeChanges,
  draftProblem,
  hasConsoleOverride,
  isRisky,
  stateToDraft,
  type Draft,
} from "./sign-in-methods-model";

// Sign-in methods — which ways people can sign in to Tokamak.
//
// The deployment's environment decides what CAN run (Keycloak, mail delivery
// and signing secrets) and supplies each switch's default. This page decides
// what DOES run, live, without a restart. A method the deployment is not set
// up for says what is missing and cannot be turned on from here.
//
// Google and Microsoft are enabled in the Keycloak realm; turning one off here
// hides its button, it does not disable the provider. The page cannot tell
// whether a provider is working, so the one thing it guards is that something
// stays on.

function SourceBadge({ method }: { method: SignInMethod }) {
  return method.source === "console" ? (
    <Badge variant="secondary">Set here</Badge>
  ) : (
    <Badge variant="outline">Deployment default</Badge>
  );
}

function MethodRow({
  method,
  checked,
  onChange,
  disabled,
}: {
  method: SignInMethod;
  checked: boolean;
  onChange: (value: boolean) => void;
  disabled: boolean;
}) {
  const locked = disabled || (!method.available && !checked);
  const labelId = `method-${method.id}`;
  return (
    <div className="flex items-start justify-between gap-4 py-4 first:pt-0 last:pb-0">
      <div className="min-w-0 space-y-1">
        <div className="flex flex-wrap items-center gap-2">
          <span id={labelId} className="text-sm font-medium">{method.label}</span>
          {method.kind === "identity_provider" && <Badge variant="outline">Keycloak provider</Badge>}
          <SourceBadge method={method} />
        </div>
        {method.note && <p className="text-sm text-muted-foreground">{method.note}</p>}
        {!method.available && method.reason && (
          <p className="text-sm text-muted-foreground">Not available: {method.reason}</p>
        )}
        <p className="text-xs text-muted-foreground">
          Deployment default: {method.default_enabled ? "on" : "off"}
        </p>
      </div>
      <Switch
        aria-labelledby={labelId}
        checked={checked}
        disabled={locked}
        onCheckedChange={onChange}
      />
    </div>
  );
}

export function SignInMethods() {
  const [state, setState] = useState<SignInMethodsResponse | null>(null);
  const [draft, setDraft] = useState<Draft | null>(null);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState<string | null>(null);
  const [saving, setSaving] = useState(false);
  const [confirming, setConfirming] = useState(false);
  const [confirmingReset, setConfirmingReset] = useState(false);

  const load = useCallback(async () => {
    try {
      const result = await signInMethodsService.get();
      setState(result);
      setDraft(stateToDraft(result));
      setError(null);
    } catch (err) {
      setError(err instanceof Error ? err.message : "Failed to load sign-in methods");
    } finally {
      setLoading(false);
    }
  }, []);

  useEffect(() => {
    // Initial data fetch, the console-wide idiom (no query cache in this app).
    // eslint-disable-next-line react-hooks/set-state-in-effect
    void load();
  }, [load]);

  const dirty = useMemo(() => (state && draft ? changedIds(state, draft).length > 0 : false), [state, draft]);
  const problem = useMemo(() => (state && draft && dirty ? draftProblem(state, draft) : null), [state, draft, dirty]);
  const risky = useMemo(() => (state && draft ? isRisky(state, draft) : false), [state, draft]);

  async function save() {
    if (!state || !draft) return;
    setSaving(true);
    try {
      const next = await signInMethodsService.update(buildPatch(state, draft));
      setState(next);
      setDraft(stateToDraft(next));
      setError(null);
      toast.success("Sign-in methods saved. They apply now.");
    } catch (err) {
      toast.error(err instanceof Error ? err.message : "Could not save sign-in methods");
      // The server may have refused for a reason the page could not see;
      // re-read so the switches show what is actually in force.
      await load();
    } finally {
      setSaving(false);
      setConfirming(false);
    }
  }

  async function reset() {
    setSaving(true);
    try {
      const next = await signInMethodsService.reset();
      setState(next);
      setDraft(stateToDraft(next));
      toast.success("Sign-in methods reset to the deployment defaults.");
    } catch (err) {
      toast.error(err instanceof Error ? err.message : "Could not reset sign-in methods");
    } finally {
      setSaving(false);
      setConfirmingReset(false);
    }
  }

  if (loading) {
    return (
      <div className="flex h-64 items-center justify-center">
        <Loader2 className="size-5 animate-spin text-muted-foreground" />
      </div>
    );
  }

  if (error || !state || !draft) {
    return (
      <div className="space-y-4">
        <PageHeader title="Sign-in methods" description="Choose how people sign in to Tokamak." />
        <div role="alert" className="rounded-md bg-destructive/10 p-4 text-sm text-destructive">
          {error ?? "Could not load sign-in methods."}
        </div>
        <Button variant="outline" onClick={() => { setLoading(true); void load(); }}>
          <RefreshCw /> Try again
        </Button>
      </div>
    );
  }

  const ways = state.methods.filter((m) => WAYS_IN.includes(m.id));
  const set = (id: SignInMethod["id"], value: boolean) => setDraft((prev) => (prev ? { ...prev, [id]: value } : prev));

  return (
    <div className="space-y-6">
      <PageHeader
        title="Sign-in methods"
        description="Choose how people sign in. Changes apply immediately, with no restart."
        actions={
          <Button variant="ghost" size="sm" onClick={() => void load()} disabled={saving}>
            <RefreshCw /> Refresh
          </Button>
        }
      />

      {!state.auth_reachable && (
        <div role="alert" className="flex items-start gap-3 rounded-md border border-destructive/30 bg-destructive/5 p-4 text-sm">
          <AlertTriangle className="mt-0.5 size-4 shrink-0 text-destructive" />
          <p>
            The auth service did not answer, so the email methods are shown as unavailable and cannot be changed right
            now. The provider buttons can still be changed.
          </p>
        </div>
      )}

      <Card>
        <CardHeader>
          <CardTitle>Ways to sign in</CardTitle>
          <CardDescription>
            At least one must stay on. Google and Microsoft are enabled in the Keycloak realm; switching one off here
            only hides its button.
          </CardDescription>
        </CardHeader>
        <CardContent className="divide-y">
          {ways.map((m) => (
            <MethodRow key={m.id} method={m} checked={draft[m.id]} disabled={saving} onChange={(v) => set(m.id, v)} />
          ))}
        </CardContent>
      </Card>

      <Card>
        <CardHeader>
          <CardTitle>New accounts</CardTitle>
          <CardDescription>
            When off, only people who already have an account, or an invitation, can sign in. When on, a new person who
            proves their email address gets an account.
          </CardDescription>
        </CardHeader>
        <CardContent>
          <MethodRow
            method={state.self_signup}
            checked={draft.self_signup}
            disabled={saving}
            onChange={(v) => set("self_signup", v)}
          />
        </CardContent>
      </Card>

      {problem && (
        <div role="alert" className="rounded-md bg-destructive/10 p-3 text-sm text-destructive">
          {problem}
        </div>
      )}

      <div className="flex flex-wrap items-center justify-between gap-3">
        <Button
          variant="outline"
          disabled={saving || !hasConsoleOverride(state)}
          onClick={() => setConfirmingReset(true)}
        >
          <RotateCcw /> Reset to deployment defaults
        </Button>
        <div className="flex items-center gap-2">
          <Button variant="ghost" disabled={saving || !dirty} onClick={() => setDraft(stateToDraft(state))}>
            Discard changes
          </Button>
          <Button disabled={saving || !dirty || problem !== null} onClick={() => setConfirming(true)}>
            {saving ? <Loader2 className="animate-spin" /> : <Save />} Save changes
          </Button>
        </div>
      </div>

      <AlertDialog open={confirming} onOpenChange={(open) => !saving && setConfirming(open)}>
        <AlertDialogContent>
          <AlertDialogHeader>
            <AlertDialogTitle>Save sign-in changes?</AlertDialogTitle>
            <AlertDialogDescription asChild>
              <div className="space-y-3">
                <ul className="list-disc space-y-1 pl-5">
                  {describeChanges(state, draft).map((line) => (
                    <li key={line}>{line}</li>
                  ))}
                </ul>
                {risky && (
                  <p>
                    Turning a method off stops it working for everyone straight away, including people who are signed
                    out right now and rely on it.
                  </p>
                )}
              </div>
            </AlertDialogDescription>
          </AlertDialogHeader>
          <AlertDialogFooter>
            <AlertDialogCancel disabled={saving}>Cancel</AlertDialogCancel>
            <AlertDialogAction
              disabled={saving}
              onClick={(e) => {
                e.preventDefault();
                void save();
              }}
            >
              Save changes
            </AlertDialogAction>
          </AlertDialogFooter>
        </AlertDialogContent>
      </AlertDialog>

      <AlertDialog open={confirmingReset} onOpenChange={(open) => !saving && setConfirmingReset(open)}>
        <AlertDialogContent>
          <AlertDialogHeader>
            <AlertDialogTitle>Reset to deployment defaults?</AlertDialogTitle>
            <AlertDialogDescription>
              Every switch returns to the value the deployment's environment sets. Your changes on this page are
              removed.
            </AlertDialogDescription>
          </AlertDialogHeader>
          <AlertDialogFooter>
            <AlertDialogCancel disabled={saving}>Cancel</AlertDialogCancel>
            <AlertDialogAction
              disabled={saving}
              onClick={(e) => {
                e.preventDefault();
                void reset();
              }}
            >
              Reset
            </AlertDialogAction>
          </AlertDialogFooter>
        </AlertDialogContent>
      </AlertDialog>
    </div>
  );
}
