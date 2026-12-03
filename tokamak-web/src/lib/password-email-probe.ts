import { useCallback, useEffect, useRef, useState } from "react";
import { getPasswordEmail } from "@/services/auth-config-service";

// Whether the password flow can send email, as the sign-in form tracks it.
// "pending" while the read is in flight, "failed" when it could not be read
// (getPasswordEmail does not cache a failure, so a retry asks the server
// again), "ready" once the server answered. Email-dependent actions (reset,
// self sign-up) are offered only for a ready answer of true.

export type PasswordEmailProbe =
  | { status: "pending" }
  | { status: "failed" }
  | { status: "ready"; email: boolean };

/** Maps getPasswordEmail's result (null = the read failed) to a probe state. */
export function probeStateOf(result: boolean | null): PasswordEmailProbe {
  return result === null ? { status: "failed" } : { status: "ready", email: result };
}

/** Reads the capability once; a thrown error counts as a failed read. */
export async function probePasswordEmail(
  read: () => Promise<boolean | null> = getPasswordEmail,
): Promise<PasswordEmailProbe> {
  try {
    return probeStateOf(await read());
  } catch {
    return { status: "failed" };
  }
}

/** True only once the server confirmed that password email works. */
export function emailActionsAllowed(probe: PasswordEmailProbe): boolean {
  return probe.status === "ready" && probe.email;
}

/** True only once the server confirmed that password email is off. */
export function emailKnownOff(probe: PasswordEmailProbe): boolean {
  return probe.status === "ready" && !probe.email;
}

/**
 * Reads the capability when `enabled` turns on, and exposes `retry` for a
 * failed read. Results that arrive after unmount or after a newer read are
 * dropped.
 */
export function usePasswordEmail(enabled = true): { probe: PasswordEmailProbe; retry: () => void } {
  const [probe, setProbe] = useState<PasswordEmailProbe>({ status: "pending" });
  const seq = useRef(0);

  const run = useCallback(() => {
    const id = ++seq.current;
    setProbe({ status: "pending" });
    void probePasswordEmail().then((next) => {
      if (seq.current === id) setProbe(next);
    });
  }, []);

  useEffect(() => {
    if (!enabled) return;
    run();
    return () => {
      seq.current++;
    };
  }, [enabled, run]);

  return { probe, retry: run };
}
