import { useRouter } from "@tanstack/react-router";
import { LoginForm } from "@/components/form/login";

export function LandingLoginSection({ className = "" }: { className?: string }) {
  const router = useRouter();

  return (
    <div className={`w-full shrink-0 md:flex-1 flex flex-col gap-6 items-center justify-center px-2 md:px-8 py-6 ${className}`}>
      <div className="w-full max-w-md text-[#030302]">
        <img src="/images/tokamak-wordmark.svg" alt="Tokamak" className="h-6 w-auto mb-6" />
        <h1 className="font-medium text-3xl lg:text-4xl leading-tight">
          One place to run and govern your team's AI
        </h1>
        <p className="mt-3 text-base text-black/70">
          Across every provider. See what each task cost, with rules to keep your budget in line.
        </p>
      </div>
      <section className="w-full max-w-md rounded-2xl border bg-card text-card-foreground p-6 shadow-sm">
        <LoginForm presentation="inline" onSuccess={(redirectUrl) => void router.navigate({ to: redirectUrl || "/" })} />
      </section>
    </div>
  );
}
