// Shown in place of a route while its code-split chunk (or loader) is still
// arriving, and only after the router's default pending delay, so a fast
// navigation keeps the previous page on screen instead of flashing this.
export function RoutePending() {
  return (
    <div role="status" aria-live="polite" className="flex min-h-[40vh] items-center justify-center p-6 text-sm text-muted-foreground">
      Loading…
    </div>
  );
}
