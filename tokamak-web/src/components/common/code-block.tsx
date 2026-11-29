import { Button, toast } from "@tokamak/ui";
import { Check, Copy } from "lucide-react";
import { useState } from "react";

export function CopyButton({ text }: { text: string }) {
  const [copied, setCopied] = useState(false);

  const handleCopy = async () => {
    try {
      await navigator.clipboard.writeText(text);
      setCopied(true);
      setTimeout(() => setCopied(false), 2000);
    } catch {
      toast.error(
        "Clipboard access was denied. Select and copy the example manually.",
      );
    }
  };

  return (
    <Button
      aria-label={copied ? "Example copied" : "Copy example"}
      title={copied ? "Copied" : "Copy example"}
      variant="ghost"
      size="icon"
      className="h-8 w-8"
      onClick={handleCopy}
    >
      {copied ? (
        <Check className="h-4 w-4 text-green-500" />
      ) : (
        <Copy className="h-4 w-4" />
      )}
    </Button>
  );
}

export function CodeBlock({
  children,
  copyable = true,
}: {
  children: string;
  copyable?: boolean;
}) {
  return (
    <div className="min-w-0 max-w-full">
      <pre
        tabIndex={0}
        aria-label="Code example"
        className="bg-zinc-900 text-zinc-100 p-4 rounded-lg overflow-x-auto text-sm font-mono"
      >
        <code>{children}</code>
      </pre>
      {copyable && (
        <div className="flex justify-end">
          <CopyButton text={children} />
        </div>
      )}
    </div>
  );
}
