import { useState, type ReactNode } from "react";
import { ImageIcon } from "lucide-react";

import { cn } from "@/lib/utils";
import { formatBytes } from "./capture-model";
import type { Conversation, ConversationItem, ToolDefinition } from "./capture-conversation-model";

// The record drawer's Conversation and Tools tabs. Input is the normalized
// conversation (capture-conversation-model.ts), so nothing here knows which
// dialect a record spoke. Each item is one card whose eyebrow names the role
// and the block kind, the way the mockup reads: "ASSISTANT · TOOL_USE · EDIT".

const CLIP = 2400;

function Eyebrow({ children }: { children: ReactNode }) {
  return <p className="font-mono text-[10px] font-semibold uppercase tracking-wider text-muted-foreground">{children}</p>;
}

function Code({ text }: { text: string }) {
  return <pre className="mt-1.5 max-h-80 overflow-auto whitespace-pre-wrap break-all rounded-md bg-foreground/95 p-3 font-mono text-xs leading-5 text-background">{text}</pre>;
}

/** Long text shows its head with a toggle, so a 40K-token tool result does not freeze the drawer. */
function Clipped({ text, render }: { text: string; render: (shown: string) => ReactNode }) {
  const [all, setAll] = useState(false);
  const long = text.length > CLIP;
  return (
    <>
      {render(long && !all ? `${text.slice(0, CLIP)}…` : text)}
      {long ? (
        <button type="button" className="mt-1 cursor-pointer text-xs text-primary hover:underline" onClick={() => setAll((v) => !v)}>
          {all ? "Show less" : `Show all (${text.length.toLocaleString("en-US")} characters)`}
        </button>
      ) : null}
    </>
  );
}

const CARD: Record<string, string> = {
  plain: "border-border bg-card",
  system: "border-border bg-muted/40",
  thinking: "border-info/30 bg-info/5",
  tool: "border-success/30 bg-success/5",
  error: "border-destructive/30 bg-destructive/5",
};

function tone(item: ConversationItem): keyof typeof CARD {
  if (item.role === "system") return "system";
  if (item.kind === "thinking") return "thinking";
  if (item.kind === "tool_result") return item.isError ? "error" : "tool";
  if (item.kind === "tool_use") return "tool";
  return "plain";
}

function eyebrow(item: ConversationItem): string {
  const parts: string[] = [item.role === "tool" ? "tool_result" : item.role];
  if (item.role === "system") {
    parts.push(`${item.blocks ?? 1} block${item.blocks === 1 ? "" : "s"}`);
    if (item.cached) parts.push("cached");
  } else if (item.kind === "tool_result") {
    if (item.callId) parts.push(`${item.callId.slice(0, 10)}${item.callId.length > 10 ? "…" : ""}`);
    if (item.name) parts.push(item.name);
    if (item.isError) parts.push("is_error");
  } else {
    if (item.role === "user" && item.turn && item.kind === "text") parts.push(`turn ${item.turn}`);
    if (item.kind !== "text" || item.role === "assistant") parts.push(item.kind);
    if (item.kind === "tool_use" && item.name) parts.push(item.name);
  }
  return parts.join(" · ");
}

export function ConversationItemCard({ item }: { item: ConversationItem }) {
  const body = (() => {
    switch (item.kind) {
      case "thinking":
        return <Clipped text={item.text} render={(t) => <p className="mt-1 whitespace-pre-wrap text-sm italic text-info">{t}</p>} />;
      case "tool_use":
      case "tool_result":
      case "json":
        return <Clipped text={item.text} render={(t) => <Code text={t} />} />;
      case "image":
        return (
          <p className="mt-1 flex items-center gap-2 text-sm text-muted-foreground">
            <ImageIcon className="size-4" aria-hidden />
            {item.mediaType || "media"}
            {item.bytes ? ` · ${formatBytes(item.bytes)}` : ""} · {item.text}
          </p>
        );
      default:
        return <Clipped text={item.text} render={(t) => <p className="mt-1 whitespace-pre-wrap break-words text-sm">{t}</p>} />;
    }
  })();
  if (item.role === "system") {
    return (
      <details className={cn("rounded-lg border px-3 py-2.5", CARD.system)} data-kind="system">
        <summary className="cursor-pointer list-none">
          <Eyebrow>{eyebrow(item)}</Eyebrow>
          <p className="mt-1 truncate text-sm text-muted-foreground">{item.text.slice(0, 160)}{item.text.length > 160 ? "…" : ""} <span className="text-xs">({item.text.length.toLocaleString("en-US")} characters)</span></p>
        </summary>
        <div className="mt-2 border-t border-border pt-2">{body}</div>
      </details>
    );
  }
  return (
    <div className={cn("rounded-lg border px-3 py-2.5", CARD[tone(item)])} data-kind={item.kind} data-role={item.role}>
      <Eyebrow>{eyebrow(item)}</Eyebrow>
      {body}
    </div>
  );
}

/** The whole Conversation tab: request items, a divider, the response items. */
export function ConversationView({ conversation }: { conversation: Conversation }) {
  if (!conversation.hasContent) {
    return <p role="status" className="rounded-lg border border-dashed border-border px-4 py-6 text-center text-sm text-muted-foreground">Content not recorded (metadata only).</p>;
  }
  const request = conversation.items.filter((i) => i.source === "request");
  const response = conversation.items.filter((i) => i.source === "response");
  return (
    <div className="space-y-2" data-testid="capture-conversation">
      {request.map((item) => <ConversationItemCard key={item.key} item={item} />)}
      <div className="flex items-center gap-2 py-1" aria-hidden>
        <span className="h-px flex-1 bg-border" />
        <span className="font-mono text-[10px] uppercase tracking-wider text-muted-foreground">response</span>
        <span className="h-px flex-1 bg-border" />
      </div>
      {response.map((item) => <ConversationItemCard key={item.key} item={item} />)}
      {conversation.responseNote ? <p className="rounded-lg border border-dashed border-border px-3 py-2.5 text-sm text-muted-foreground">{conversation.responseNote}</p> : null}
    </div>
  );
}

export function ToolsView({ tools }: { tools: ToolDefinition[] }) {
  if (!tools.length) return <p className="text-sm text-muted-foreground">This request declared no tools.</p>;
  return (
    <ul className="space-y-2">
      {tools.map((t, i) => (
        <li key={`${t.name}:${i}`} className="rounded-lg border border-border bg-card px-3 py-2.5">
          <details>
            <summary className="cursor-pointer list-none">
              <span className="font-mono text-sm font-medium">{t.name}</span>
              {t.description ? <p className="mt-0.5 line-clamp-2 text-xs text-muted-foreground">{t.description}</p> : null}
            </summary>
            {t.schema ? <Code text={JSON.stringify(t.schema, null, 2)} /> : null}
          </details>
        </li>
      ))}
    </ul>
  );
}
