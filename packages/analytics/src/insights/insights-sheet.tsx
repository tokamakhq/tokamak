import type { KeyboardEvent, ReactNode } from "react";
import { Sheet, SheetContent, SheetDescription, SheetTitle } from "@tokamak/ui";

/**
 * The right-hand panel Insights opens details in: a session, a person. It
 * sits over the page instead of growing it, so the table the reader came
 * from stays where it was; the body scrolls on its own. Full width on a
 * phone, 640px from `sm` up.
 */
export function InsightsSheet({ open, onClose, title, description, actions, children, onKeyDown, "data-testid": testId }: {
  open: boolean;
  onClose: () => void;
  title: ReactNode;
  description?: ReactNode;
  /** Buttons beside the title (step between sessions, open the full page). */
  actions?: ReactNode;
  children: ReactNode;
  onKeyDown?: (e: KeyboardEvent<HTMLDivElement>) => void;
  "data-testid"?: string;
}) {
  return (
    <Sheet open={open} onOpenChange={(next) => { if (!next) onClose(); }}>
      <SheetContent
        side="right"
        className="w-full gap-0 p-0 sm:max-w-[640px]"
        onKeyDown={onKeyDown}
        data-testid={testId}
        {...(description ? {} : { "aria-describedby": undefined })}
      >
        <header className="flex items-start gap-3 border-b border-border px-5 py-4 pr-12">
          <div className="min-w-0 flex-1">
            <SheetTitle className="truncate text-base leading-tight">{title}</SheetTitle>
            {description ? <SheetDescription className="mt-1 text-xs">{description}</SheetDescription> : null}
          </div>
          {actions ? <div className="flex shrink-0 items-center gap-1.5">{actions}</div> : null}
        </header>
        <div className="min-h-0 flex-1 overflow-y-auto px-5 py-4">{children}</div>
      </SheetContent>
    </Sheet>
  );
}
