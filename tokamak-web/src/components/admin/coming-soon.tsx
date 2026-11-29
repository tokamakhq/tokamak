import { Hammer } from "lucide-react";
import { PageHeader } from "@tokamak/ui";

interface ComingSoonProps {
  title: string;
  description: string;
  /**
   * What is actually missing, in the reader's terms. This is the whole point
   * of the page: a placeholder that says only "coming soon" teaches nobody
   * anything, and support ends up answering the same question repeatedly.
   */
  detail: string;
}

// ComingSoon backs the rail items whose surface is designed but whose backend
// is not reachable yet.
//
// These entries stay in the navigation on purpose. Hiding them would make the
// console look complete while quietly diverging from the agreed design, and an
// admin who has been told a feature exists would have nowhere to look. Saying
// "not yet, and here is why" is the honest version.
export function ComingSoon({ title, description, detail }: ComingSoonProps) {
  return (
    <div className="space-y-6">
      <PageHeader title={title} description={description} />
      <div className="flex flex-col items-center justify-center rounded-lg border border-dashed border-border py-16 text-center">
        <div className="mb-4 flex size-12 items-center justify-center rounded-full bg-muted">
          <Hammer className="size-5 text-muted-foreground" />
        </div>
        <p className="text-sm font-medium text-foreground">Being built</p>
        <p className="mt-2 max-w-md text-sm text-muted-foreground">{detail}</p>
      </div>
    </div>
  );
}
