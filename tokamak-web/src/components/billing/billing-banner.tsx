import { AlertCircle, AlertTriangle, CheckCircle2 } from "lucide-react";

import type { WalletTone } from "./billing-presenters";

interface BillingBannerProps {
  tone: WalletTone;
  title: string;
  detail: string;
  children?: React.ReactNode;
}

// One banner, three tones. The tone is DECIDED BY THE PRESENTER and passed in,
// so the component cannot form its own opinion about how alarming a wallet
// state is — which is how a "no credit" warning and a "frozen" block end up
// looking the same.
const toneStyles: Record<
  WalletTone,
  { wrapper: string; icon: React.ComponentType<{ className?: string }> }
> = {
  ok: {
    wrapper:
      "border-green-200 bg-green-50 text-green-900 dark:border-green-900/50 dark:bg-green-900/20 dark:text-green-200",
    icon: CheckCircle2,
  },
  warning: {
    wrapper:
      "border-amber-200 bg-amber-50 text-amber-900 dark:border-amber-900/50 dark:bg-amber-900/20 dark:text-amber-200",
    icon: AlertTriangle,
  },
  blocked: {
    wrapper:
      "border-red-200 bg-red-50 text-red-900 dark:border-red-900/50 dark:bg-red-900/20 dark:text-red-200",
    icon: AlertCircle,
  },
};

export function BillingBanner({
  tone,
  title,
  detail,
  children,
}: BillingBannerProps) {
  const { wrapper, icon: Icon } = toneStyles[tone];
  return (
    <div
      role="status"
      className={`flex gap-3 rounded-md border p-4 text-sm ${wrapper}`}
    >
      <Icon className="mt-0.5 h-4 w-4 shrink-0" />
      <div className="space-y-1">
        <p className="font-medium">{title}</p>
        <p className="opacity-90">{detail}</p>
        {children}
      </div>
    </div>
  );
}
