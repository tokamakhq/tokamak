import { useState } from "react";
import { readEmailLoginLink } from "@/services/password-auth-service";

/**
 * Reads `#c=…&s=…` from an emailed sign-in link once, then removes the
 * fragment from the address bar and history so the secret is not left in the
 * tab or shared by copying the URL.
 */
export function useEmailLoginLink(): { challengeId: string; secret: string } | null {
  const [link] = useState(() => {
    const value = readEmailLoginLink();
    if (value) {
      const { pathname, search } = window.location;
      window.history.replaceState(window.history.state, "", pathname + search);
    }
    return value;
  });
  return link;
}
