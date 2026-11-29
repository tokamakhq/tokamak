// Turns a stored capture envelope into one flat, ordered list of conversation
// items the drawer renders: the request's system prompt and messages as the
// client sent them, then the reassembled response. Three request dialects
// (Anthropic messages, OpenAI chat completions, OpenAI Responses) and their
// three response shapes fold into the same item kinds, so the renderer never
// branches on a dialect.
//
// Everything here is defensive: the envelope is the client's own JSON, a
// field may be a string where another client sends blocks, and an unknown
// block is shown as JSON rather than dropped. Media hoisted out of the record
// arrives as a `{"$tokamak_blob": <hash>, media_type, bytes}` reference.

export type ItemRole = "system" | "user" | "assistant" | "tool";
export type ItemKind = "text" | "thinking" | "tool_use" | "tool_result" | "image" | "json" | "note";

export interface ConversationItem {
  key: string;
  role: ItemRole;
  kind: ItemKind;
  /** Where it came from: the request the client sent, or the response it got. */
  source: "request" | "response";
  text: string;
  /** Tool name for tool_use; the tool a tool_result answers. */
  name?: string;
  /** tool_use id / call id. */
  callId?: string;
  isError?: boolean;
  /** 1-based index of the user turn this item belongs to (request side). */
  turn?: number;
  /** System blocks: how many, and whether any carried cache_control. */
  blocks?: number;
  cached?: boolean;
  mediaType?: string;
  bytes?: number;
}

export interface ToolDefinition {
  name: string;
  description: string;
  schema: unknown;
}

export interface Conversation {
  dialect: string;
  /** false in metadata_only, or when the record kept no body. */
  hasContent: boolean;
  items: ConversationItem[];
  tools: ToolDefinition[];
  /** The response's own note when it is not a message (omitted, error body). */
  responseNote?: string;
}

type Obj = Record<string, unknown>;

const isObj = (v: unknown): v is Obj => typeof v === "object" && v !== null && !Array.isArray(v);
const str = (v: unknown): string => (typeof v === "string" ? v : "");
const arr = (v: unknown): unknown[] => (Array.isArray(v) ? v : []);

export const OMITTED = "[OMITTED]";

/** Pretty JSON for arguments that arrive as a JSON string or as an object. */
export function prettyArgs(v: unknown): string {
  if (typeof v === "string") {
    try {
      return JSON.stringify(JSON.parse(v));
    } catch {
      return v;
    }
  }
  if (v === undefined) return "";
  return JSON.stringify(v);
}

/** Finds a hoisted-media reference up to three levels deep. */
export function findBlob(v: unknown, depth = 0): Obj | null {
  if (!isObj(v) || depth > 3) return null;
  if ("$tokamak_blob" in v) return v;
  for (const child of Object.values(v)) {
    const hit = findBlob(child, depth + 1);
    if (hit) return hit;
  }
  return null;
}

class Builder {
  items: ConversationItem[] = [];
  private n = 0;
  private toolNames = new Map<string, string>();
  private source: "request" | "response" = "request";
  setSource(source: "request" | "response") {
    this.source = source;
  }
  push(item: Omit<ConversationItem, "key" | "source">) {
    if (item.kind === "tool_use" && item.callId && item.name) this.toolNames.set(item.callId, item.name);
    if (item.kind === "tool_result" && item.callId && !item.name) item = { ...item, name: this.toolNames.get(item.callId) };
    this.items.push({ ...item, key: `${this.source}:${this.n++}`, source: this.source });
  }
}

function imageItem(role: ItemRole, blob: Obj | null, turn?: number): Omit<ConversationItem, "key" | "source"> {
  return {
    role,
    kind: "image",
    turn,
    text: blob ? (blob.omitted ? "media dropped" : `blob ${str(blob.$tokamak_blob).slice(0, 12)}`) : "inline media",
    mediaType: blob ? str(blob.media_type) : undefined,
    bytes: blob && typeof blob.bytes === "number" ? blob.bytes : undefined,
  };
}

/** Anthropic content (string or blocks) into items; also used for Anthropic responses. */
function anthropicContent(b: Builder, role: ItemRole, content: unknown, turn?: number) {
  if (typeof content === "string") {
    if (content) b.push({ role, kind: "text", text: content, turn });
    return;
  }
  for (const block of arr(content)) {
    if (!isObj(block)) continue;
    const type = str(block.type);
    if (type === "text") b.push({ role, kind: "text", text: str(block.text), turn });
    else if (type === "thinking") b.push({ role, kind: "thinking", text: str(block.thinking), turn });
    else if (type === "redacted_thinking") b.push({ role, kind: "thinking", text: "[redacted thinking]", turn });
    else if (type === "tool_use" || type === "server_tool_use") b.push({ role, kind: "tool_use", name: str(block.name), callId: str(block.id), text: prettyArgs(block.input), turn });
    else if (type === "tool_result" || type.endsWith("_tool_result")) {
      const inner = block.content;
      const text = typeof inner === "string" ? inner : arr(inner).map((c) => (isObj(c) && c.type === "text" ? str(c.text) : isObj(c) && findBlob(c) ? "[image]" : JSON.stringify(c))).join("\n");
      b.push({ role: "tool", kind: "tool_result", callId: str(block.tool_use_id), isError: block.is_error === true, text, turn });
    } else if (type === "image" || type === "document" || findBlob(block)) b.push(imageItem(role, findBlob(block), turn));
    else b.push({ role, kind: "json", text: JSON.stringify(block), turn });
  }
}

function anthropicSystem(b: Builder, system: unknown) {
  if (typeof system === "string") {
    if (system) b.push({ role: "system", kind: "text", text: system, blocks: 1 });
    return;
  }
  const blocks = arr(system).filter(isObj);
  if (!blocks.length) return;
  b.push({
    role: "system",
    kind: "text",
    text: blocks.map((x) => str(x.text)).join("\n\n"),
    blocks: blocks.length,
    cached: blocks.some((x) => x.cache_control != null),
  });
}

/** OpenAI chat content: string, or parts [{type:text}|{type:image_url}]. */
function chatContent(b: Builder, role: ItemRole, content: unknown, turn?: number) {
  if (typeof content === "string") {
    if (content) b.push({ role, kind: "text", text: content, turn });
    return;
  }
  for (const part of arr(content)) {
    if (!isObj(part)) continue;
    const type = str(part.type);
    if (type === "text" || type === "input_text" || type === "output_text") b.push({ role, kind: "text", text: str(part.text), turn });
    else if (type === "refusal") b.push({ role, kind: "text", text: str(part.refusal), turn });
    else if (type.includes("image") || type.includes("file") || type.includes("audio") || findBlob(part)) b.push(imageItem(role, findBlob(part), turn));
    else b.push({ role, kind: "json", text: JSON.stringify(part), turn });
  }
}

function chatMessage(b: Builder, m: Obj, turn?: number) {
  const rawRole = str(m.role);
  if (rawRole === "tool") {
    b.push({ role: "tool", kind: "tool_result", callId: str(m.tool_call_id), text: typeof m.content === "string" ? m.content : JSON.stringify(m.content), turn });
    return;
  }
  const role: ItemRole = rawRole === "system" || rawRole === "developer" ? "system" : rawRole === "assistant" ? "assistant" : "user";
  const reasoning = str(m.reasoning_content) || str(m.reasoning);
  if (reasoning) b.push({ role, kind: "thinking", text: reasoning, turn });
  chatContent(b, role, m.content, turn);
  for (const call of arr(m.tool_calls)) {
    if (!isObj(call)) continue;
    const fn = isObj(call.function) ? call.function : {};
    b.push({ role: "assistant", kind: "tool_use", name: str(fn.name), callId: str(call.id), text: prettyArgs(fn.arguments), turn });
  }
}

/** One Responses item (request `input[]` or response `output[]`). */
function responsesItem(b: Builder, item: unknown, turn?: number) {
  if (!isObj(item)) return;
  const type = str(item.type) || (item.role ? "message" : "");
  if (type === "message") {
    const rawRole = str(item.role);
    const role: ItemRole = rawRole === "system" || rawRole === "developer" ? "system" : rawRole === "assistant" ? "assistant" : "user";
    chatContent(b, role, item.content, turn);
  } else if (type === "function_call" || type === "custom_tool_call") {
    b.push({ role: "assistant", kind: "tool_use", name: str(item.name), callId: str(item.call_id), text: prettyArgs(item.arguments ?? item.input), turn });
  } else if (type === "function_call_output" || type === "custom_tool_call_output") {
    const out = item.output;
    b.push({ role: "tool", kind: "tool_result", callId: str(item.call_id), text: typeof out === "string" ? out : JSON.stringify(out), turn });
  } else if (type === "reasoning") {
    const summary = arr(item.summary).map((s) => (isObj(s) ? str(s.text) : "")).filter(Boolean).join("\n");
    const content = arr(item.content).map((s) => (isObj(s) ? str(s.text) : "")).filter(Boolean).join("\n");
    b.push({ role: "assistant", kind: "thinking", text: summary || content || (item.encrypted_content ? "[encrypted reasoning]" : ""), turn });
  } else {
    b.push({ role: "assistant", kind: "json", text: JSON.stringify(item), turn });
  }
}

function isUserTurn(m: unknown): boolean {
  if (!isObj(m) || m.role !== "user") return false;
  // An Anthropic user message made only of tool results is the tool loop, not a new turn.
  const content = m.content;
  if (Array.isArray(content) && content.length && content.every((c) => isObj(c) && c.type === "tool_result")) return false;
  return true;
}

function tools(body: Obj): ToolDefinition[] {
  return arr(body.tools).filter(isObj).map((t) => {
    const fn = isObj(t.function) ? t.function : t;
    return {
      name: str(fn.name) || str(t.type) || "tool",
      description: str(fn.description),
      schema: fn.input_schema ?? fn.parameters ?? null,
    };
  });
}

function request(b: Builder, dialect: string, body: Obj) {
  let turn = 0;
  if (dialect === "openai_responses" || (!("messages" in body) && "input" in body)) {
    if (str(body.instructions)) b.push({ role: "system", kind: "text", text: str(body.instructions), blocks: 1 });
    if (typeof body.input === "string") b.push({ role: "user", kind: "text", text: body.input, turn: 1 });
    for (const item of arr(body.input)) {
      if (isUserTurn(item)) turn++;
      responsesItem(b, item, turn || undefined);
    }
    return;
  }
  if (dialect === "anthropic_messages" || "system" in body) {
    anthropicSystem(b, body.system);
    for (const m of arr(body.messages)) {
      if (!isObj(m)) continue;
      if (isUserTurn(m)) turn++;
      anthropicContent(b, m.role === "assistant" ? "assistant" : "user", m.content, turn || undefined);
    }
    return;
  }
  for (const m of arr(body.messages)) {
    if (!isObj(m)) continue;
    if (isUserTurn(m)) turn++;
    chatMessage(b, m, turn || undefined);
  }
}

function response(b: Builder, final: unknown) {
  if (!isObj(final)) return;
  if (Array.isArray(final.content)) {
    anthropicContent(b, "assistant", final.content);
    return;
  }
  if (Array.isArray(final.choices)) {
    for (const choice of final.choices) {
      if (isObj(choice) && isObj(choice.message)) chatMessage(b, { role: "assistant", ...choice.message });
    }
    return;
  }
  if (Array.isArray(final.output)) {
    for (const item of final.output) responsesItem(b, item);
    return;
  }
  b.push({ role: "assistant", kind: "json", text: JSON.stringify(final) });
}

export function buildConversation(envelope: unknown): Conversation {
  const env = isObj(envelope) ? envelope : {};
  const routing = isObj(env.routing) ? env.routing : {};
  const req = isObj(env.request) ? env.request : {};
  const res = isObj(env.response) ? env.response : {};
  const dialect = str(routing.dialect);
  const body = isObj(req.body) ? req.body : null;
  const final = res.final;
  const b = new Builder();
  if (body) request(b, dialect, body);
  b.setSource("response");
  let responseNote: string | undefined;
  if (final === OMITTED) responseNote = "Response content not recorded.";
  else if (final == null || final === "") {
    const err = str(res.error_body);
    responseNote = err ? `Upstream error body: ${err}` : str(res.reassembly_error) ? `The stream could not be reassembled (${str(res.reassembly_error)}); the raw record keeps it.` : "No response body was recorded.";
  } else response(b, final);
  return {
    dialect,
    hasContent: body !== null || (final != null && final !== OMITTED),
    items: b.items,
    tools: body ? tools(body) : [],
    responseNote,
  };
}
