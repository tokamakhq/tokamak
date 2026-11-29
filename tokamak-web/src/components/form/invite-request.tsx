import { cn } from "@/lib/utils";
import { Button } from "@tokamak/ui";
import {
  DialogDescription,
  DialogHeader,
  DialogTitle,
} from "@tokamak/ui";
import { Input } from "@tokamak/ui";
import { useState } from "react";
import { useRouter } from "@tanstack/react-router";
import { URL_PARAM, URL_PARAM_VALUE } from "@/constants";

declare const TOKAMAK_API_BASE_URL: string;

export function InviteRequestForm({
  className,
  onSuccess,
  ...props
}: React.ComponentProps<"div"> & { onSuccess?: () => void }) {
  const [isLoading, setIsLoading] = useState(false);
  const [email, setEmail] = useState("");
  const [error, setError] = useState<string | null>(null);
  const [success, setSuccess] = useState<string | null>(null);
  const router = useRouter();

  const handleSubmit = async (e: React.FormEvent) => {
    e.preventDefault();
    setError(null);
    setSuccess(null);

    if (!email) {
      setError("Please enter your email address");
      return;
    }

    // Basic email validation
    const emailRegex = /^[^\s@]+@[^\s@]+\.[^\s@]+$/;
    if (!emailRegex.test(email)) {
      setError("Please enter a valid email address");
      return;
    }

    try {
      setIsLoading(true);

      const response = await fetch(`${TOKAMAK_API_BASE_URL}auth/invites/request`, {
        method: "POST",
        headers: {
          "Content-Type": "application/json",
        },
        body: JSON.stringify({ email }),
      });

      const data = await response.json();

      if (response.status === 409) {
        // Already requested
        setError("An invite request already exists for this email. Please wait for approval.");
        return;
      }

      if (!response.ok) {
        throw new Error(data.message || data.error || "Failed to submit invite request");
      }

      setSuccess("Your invite request has been submitted! We'll notify you when your account is approved.");
      setEmail("");
      onSuccess?.();
    } catch (error) {
      console.error("Invite request error:", error);
      setError(
        error instanceof Error ? error.message : "Failed to submit request. Please try again."
      );
    } finally {
      setIsLoading(false);
    }
  };

  const handleSwitchToLogin = () => {
    const url = new URL(window.location.href);
    url.searchParams.set(URL_PARAM.MODAL, URL_PARAM_VALUE.LOGIN);
    router.navigate({ to: url.pathname + url.search });
  };

  return (
    <div className={cn("flex flex-col gap-4", className)} {...props}>
      <DialogHeader className="mb-2 text-left">
        <DialogTitle>Request Access</DialogTitle>
        <DialogDescription>
          Enter your email to request an invite to the platform
        </DialogDescription>
      </DialogHeader>

      {error && (
        <div className="rounded-md bg-destructive/10 p-3 text-sm text-destructive">
          {error}
        </div>
      )}

      {success && (
        <div className="rounded-md bg-green-500/10 p-3 text-sm text-green-600">
          {success}
        </div>
      )}

      <form onSubmit={handleSubmit} className="flex flex-col gap-3">
        <Input
          type="email"
          placeholder="Enter your email"
          value={email}
          onChange={(e) => setEmail(e.target.value)}
          disabled={isLoading || !!success}
          autoComplete="email"
          required
        />
        <Button type="submit" disabled={isLoading || !!success}>
          {isLoading ? "Submitting..." : "Request Invite"}
        </Button>
      </form>

      <div className="text-center text-sm text-muted-foreground">
        Already have an account?{" "}
        <button
          type="button"
          onClick={handleSwitchToLogin}
          className="text-primary hover:underline font-medium"
        >
          Sign in
        </button>
      </div>
    </div>
  );
}
