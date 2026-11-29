import { useEffect, useState } from "react";
import { getAuthConfig, loginMethodsOf, type IdentityProvider, type LoginMethod } from "@/services/auth-config-service";

/**
 * The deployment's sign-in options, or null until the auth config resolves.
 * A failed probe falls back to the historical Google-only page.
 */
export function useLoginMethods(): LoginMethod[] | null {
  const [methods, setMethods] = useState<LoginMethod[] | null>(null);
  useEffect(() => {
    let cancelled = false;
    getAuthConfig()
      .then((cfg) => {
        if (!cancelled) setMethods(loginMethodsOf(cfg));
      })
      .catch(() => {
        if (!cancelled) setMethods(["google"]);
      });
    return () => {
      cancelled = true;
    };
  }, []);
  return methods;
}

/**
 * The single identity provider a sign-in button can jump straight to, or null
 * when the visitor has a choice to make (several providers, or the password
 * form) and should see the sign-in dialog instead.
 */
export function soleIdentityProvider(methods: LoginMethod[] | null): IdentityProvider | null {
  if (!methods || methods.length !== 1) return null;
  const only = methods[0];
  return only === "google" || only === "microsoft" ? only : null;
}
