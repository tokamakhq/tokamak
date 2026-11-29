import { createFileRoute } from "@tanstack/react-router";
import { useEffect, useRef, useState } from "react";
import {
  Check,
  Copy,
} from "lucide-react";
import { useAuth } from "@/stores/auth-store";
import { BrandLogo } from "@/components/brand-logo";
import { snapshotAndCleanOAuthCallback } from "@/lib/oauth-callback";
import { getAuthConfig } from "@/services/auth-config-service";

export const Route = createFileRoute("/auth/cli-callback")({
  component: CliCallbackPage,
});

// Preview bootstrap provisions the account before storing the session, which
// can take up to ~90 seconds; give up with an error after this bound.
const PREVIEW_TOKEN_WAIT_MS = 120_000;
const MISSING_TOKEN_ERROR = "No authentication token found. Please try the login flow again.";

function maskToken(token: string) {
  if (token.length <= 32) return token;
  return `${token.slice(0, 20)}••••••••${token.slice(-8)}`;
}

function CliCallbackPage() {
  const [token, setToken] = useState<string | null>(null);
  const [error, setError] = useState<string | null>(null);
  const [copied, setCopied] = useState(false);
  const accessToken = useAuth((state) => state.accessToken);
  const callbackRef = useRef<ReturnType<typeof snapshotAndCleanOAuthCallback> | null>(null);

  useEffect(() => {
    const callback =
      callbackRef.current ??
      (callbackRef.current = snapshotAndCleanOAuthCallback(
        window.location,
        window.history,
      ));

    if (callback.hasProviderError) {
      setError("Authentication failed. Return to your terminal and try again.");
      return;
    }

    const resolvedToken = callback.code || accessToken;
    if (resolvedToken) {
      setError(null);
      setToken(resolvedToken);
      return;
    }

    // Preview bootstrap can populate the store after this component mounts.
    // Keep the one-time query snapshot and retry when the auth store changes,
    // but only preview deployments can still supply a token: elsewhere the
    // absence is final, and preview gets a bounded wait.
    let cancelled = false;
    let timer: number | undefined;
    void getAuthConfig()
      .then((cfg) => cfg.auth_mode)
      .catch(() => "oauth")
      .then((mode) => {
        if (cancelled) return;
        if (mode !== "preview_local") {
          setError(MISSING_TOKEN_ERROR);
          return;
        }
        timer = window.setTimeout(() => setError(MISSING_TOKEN_ERROR), PREVIEW_TOKEN_WAIT_MS);
      });
    return () => {
      cancelled = true;
      window.clearTimeout(timer);
    };
  }, [accessToken]);

  const handleCopy = async () => {
    if (!token) return;
    try {
      await navigator.clipboard.writeText(token);
      setCopied(true);
      setTimeout(() => setCopied(false), 3000);
    } catch {
      const textarea = document.createElement("textarea");
      textarea.value = token;
      document.body.appendChild(textarea);
      textarea.select();
      document.execCommand("copy");
      document.body.removeChild(textarea);
      setCopied(true);
      setTimeout(() => setCopied(false), 3000);
    }
  };

  if (error) {
    return (
      <div className="flex h-screen items-center justify-center bg-[#fcf9f7] font-arbiter px-4">
        <div className="w-full max-w-md rounded-[28px] bg-gradient-to-b from-white/80 to-white shadow-[0px_12px_24px_4px_rgba(0,0,0,0.08),0px_2px_4px_-1px_rgba(0,0,0,0.06)] p-10 text-center">
          <BrandLogo className="h-[22px] mx-auto mb-10 text-[#030302]" />
          <div className="mb-4 text-4xl text-red-500">✕</div>
          <h1 className="mb-3 text-[28px] font-medium text-[#030302] leading-tight">
            Tokamak CLI authentication failed
          </h1>
          <p className="text-[rgba(0,0,0,0.6)] text-[16px]">{error}</p>
          <p className="mt-4 text-[14px] text-[rgba(0,0,0,0.4)]">
            Return to your terminal and try again.
          </p>
        </div>
      </div>
    );
  }

  if (!token) {
    return (
      <div className="flex h-screen items-center justify-center bg-[#fcf9f7] font-arbiter">
        <div className="text-center flex flex-col items-center gap-4">
          <div className="h-8 w-8 animate-spin rounded-full border-4 border-solid border-[#030302] border-r-transparent" />
          <p className="text-[rgba(0,0,0,0.6)] text-[16px]">Processing authentication...</p>
        </div>
      </div>
    );
  }

  return (
    <div className="min-h-screen flex items-center justify-center bg-[#fcf9f7] font-arbiter px-4 py-8">
      <div className="w-full max-w-md rounded-[28px] bg-gradient-to-b from-white/80 to-white shadow-[0px_12px_24px_4px_rgba(0,0,0,0.08),0px_2px_4px_-1px_rgba(0,0,0,0.06)] p-8 text-center">
        <BrandLogo className="h-[22px] mx-auto mb-8 text-[#030302]" />

        <div className="mb-4 text-3xl text-green-500">✓</div>

        <h1 className="mb-2 text-[28px] font-medium text-[#030302] leading-tight">
          Tokamak CLI authenticated successfully
        </h1>
        <p className="mb-7 text-[rgba(0,0,0,0.6)] text-[18px]">
          Copy the access token and paste it into your terminal.
        </p>

        <div className="flex items-center rounded-[24px] border border-[rgba(0,0,0,0.08)] bg-[#f5f2ef] px-4 py-3.5 mb-3">
          <code className="flex-1 font-mono text-[15px] text-[#030302] truncate text-left">
            {maskToken(token)}
          </code>
        </div>

        <button
          onClick={handleCopy}
          className="flex h-[56px] items-center justify-center gap-2 rounded-[24px] bg-[#030302] px-8 w-full text-[18px] text-white hover:opacity-80 transition-opacity cursor-pointer shadow-[0px_1px_3px_0px_rgba(0,0,0,0.1),0px_1px_2px_-1px_rgba(0,0,0,0.1)]"
        >
          {copied ? (
            <>
              <Check className="size-5 shrink-0" />
              Copied!
            </>
          ) : (
            <>
              <Copy className="size-5 shrink-0" />
              Copy Token
            </>
          )}
        </button>

        <p className="mt-5 text-[15px] text-[rgba(0,0,0,0.4)]">
          You can close this window after pasting the token.
        </p>
      </div>
    </div>
  );
}
