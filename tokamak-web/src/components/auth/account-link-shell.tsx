import type { ReactNode } from "react";
import { BrandLogo, Card, CardContent, CardHeader } from "@tokamak/ui";

/**
 * Page frame for the pages an emailed account link opens (confirm email,
 * reset password). They render outside the app shell: the visitor is not
 * signed in yet.
 */
export function AccountLinkShell({
  icon,
  title,
  description,
  children,
}: {
  icon: ReactNode;
  title: string;
  description: ReactNode;
  children: ReactNode;
}) {
  return (
    <div className="min-h-svh bg-background text-foreground">
      <header className="border-b">
        <div className="mx-auto flex h-16 max-w-6xl items-center px-4 sm:px-8">
          <BrandLogo wordmark="Tokamak" size="lg" />
        </div>
      </header>
      <main className="mx-auto w-full max-w-md px-4 py-10 sm:py-16">
        <Card className="gap-0 overflow-hidden py-0 shadow-sm">
          <CardHeader className="gap-4 p-6 sm:p-8">
            <div className="flex size-12 items-center justify-center rounded-xl border border-primary/20 bg-primary/10 text-primary">
              {icon}
            </div>
            <div className="space-y-2">
              <h1 className="text-2xl font-semibold tracking-tight">{title}</h1>
              <div className="text-sm text-muted-foreground">{description}</div>
            </div>
          </CardHeader>
          <CardContent className="border-t p-6 sm:p-8">{children}</CardContent>
        </Card>
      </main>
    </div>
  );
}
