import { useState } from "react";
import { useRouter } from "@tanstack/react-router";
import { Google, Microsoft } from "@interfaces/svgs";
import { buildIdpAuthUrl, resolveLoginRedirect } from "@/lib/oauth";
import { soleIdentityProvider, useLoginMethods } from "@/hooks/use-login-methods";
import { openLoginDialog } from "@/lib/login-dialog";

export function LandingNavbar() {
  const [isLoading, setIsLoading] = useState(false);
  const router = useRouter();
  const soleProvider = soleIdentityProvider(useLoginMethods());

  const handleSignIn = async () => {
    if (!soleProvider) {
      openLoginDialog(router);
      return;
    }
    try {
      setIsLoading(true);
      const redirectUrl = resolveLoginRedirect();
      const authUrl = await buildIdpAuthUrl(soleProvider, redirectUrl);
      window.location.href = authUrl;
    } catch {
      setIsLoading(false);
    }
  };

  return (
    <header className="fixed top-4 md:top-8 inset-x-0 z-50 flex justify-center px-4 md:px-5 pointer-events-none">
      <div className="relative w-full max-w-[920px] pointer-events-auto">
        {/* Shadow layer */}
        <div className="absolute inset-0 rounded-[30px] shadow-[0px_12px_12px_2px_rgba(0,0,0,0.1),0px_2px_4px_-1px_rgba(0,0,0,0.06)] h-[52px] md:h-[60px]" />
        {/* Glass pill */}
        <div className="relative h-[52px] md:h-[60px] rounded-[28px] backdrop-blur-[2px] bg-gradient-to-b from-white/60 to-white/80 flex items-center justify-between pl-4 md:pl-5 pr-2 md:pr-2.5 py-2">
          {/* Logo */}
          <div className="flex-1">
            <img src="/images/tokamak-wordmark.svg" alt="Tokamak" className="h-[18px] md:h-[22px] w-auto" />
          </div>

          {/* Sign In */}
          <div className="flex justify-end">
            <button
              onClick={() => void handleSignIn()}
              disabled={isLoading}
              className="bg-[#030302] text-white rounded-[24px] px-4 md:px-5 py-1.5 md:py-2 text-[18px] md:text-[24px] flex items-center gap-2 shadow-[0px_1px_3px_0px_rgba(0,0,0,0.1),0px_1px_2px_-1px_rgba(0,0,0,0.1)] hover:opacity-80 transition-opacity disabled:opacity-50 cursor-pointer"
            >
              {soleProvider === "google" && <Google className="size-5 shrink-0" />}
              {soleProvider === "microsoft" && <Microsoft className="size-5 shrink-0" />}
              {isLoading ? "Signing in..." : "Sign In"}
            </button>
          </div>
        </div>
      </div>
    </header>
  );
}
