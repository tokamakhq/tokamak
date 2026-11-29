import { useState } from "react";
import { readLinkToken } from "@/services/password-auth-service";

/**
 * Reads the signed token from the URL fragment once, then removes the
 * fragment from the address bar and history so the token is not left behind
 * in the tab or shared by copying the URL.
 */
export function useLinkToken(): string | null {
  const [token] = useState<string | null>(() => {
    const value = readLinkToken();
    if (value) {
      const { pathname, search } = window.location;
      window.history.replaceState(window.history.state, "", pathname + search);
    }
    return value;
  });
  return token;
}
