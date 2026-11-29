import { describe, expect, it } from "vitest";
import { renderToStaticMarkup } from "react-dom/server";

import { buildConversation } from "./capture-conversation-model";
import { ConversationView } from "./capture-conversation";

// The drawer's Conversation tab across the three request/response dialects.
// Rendered to static markup (the web app's Vitest runs in node, no DOM):
// what an admin reads has to come out of each shape the same way.

const render = (envelope: unknown) => renderToStaticMarkup(<ConversationView conversation={buildConversation(envelope)} />);

const anthropic = {
  routing: { dialect: "anthropic_messages" },
  request: {
    body: {
      model: "claude-opus-5-5",
      system: [{ type: "text", text: "You are Claude Code." }, { type: "text", text: "Repo rules.", cache_control: { type: "ephemeral" } }],
      tools: [{ name: "Read", description: "Read a file", input_schema: { type: "object" } }, { name: "Edit", input_schema: {} }],
      messages: [
        { role: "user", content: "The gripper stalls at 2.1 Nm." },
        { role: "assistant", content: [{ type: "tool_use", id: "toolu_01", name: "Read", input: { file_path: "control/grasp.py" } }] },
        {
          role: "user",
          content: [
            { type: "tool_result", tool_use_id: "toolu_01", content: "def clamp_torque(t, limit=2.1):" },
            { type: "image", source: { type: "base64", media_type: "image/png", data: { $tokamak_blob: "sha256:abcdef0123456789", media_type: "image/png", bytes: 2048 } } },
          ],
        },
      ],
    },
  },
  response: {
    final: {
      content: [
        { type: "thinking", thinking: "The limit is a constant." },
        { type: "text", text: "I'll make the limit adaptive." },
        { type: "tool_use", id: "toolu_02", name: "Edit", input: { old_string: "limit=2.1" } },
      ],
    },
  },
};

const chat = {
  routing: { dialect: "openai_chat" },
  request: {
    body: {
      model: "gpt-5.6-sol",
      tools: [{ type: "function", function: { name: "shell", description: "Run a command", parameters: { type: "object" } } }],
      messages: [
        { role: "system", content: "You are Codex." },
        { role: "user", content: [{ type: "text", text: "Run the grasp tests." }] },
        { role: "assistant", content: null, tool_calls: [{ id: "call_1", type: "function", function: { name: "shell", arguments: "{\"cmd\":\"pytest\"}" } }] },
        { role: "tool", tool_call_id: "call_1", content: "2 failed" },
      ],
    },
  },
  response: {
    final: { choices: [{ message: { role: "assistant", reasoning_content: "Two failures in grasp.", content: "Fixing the torque test.", tool_calls: [{ id: "call_2", function: { name: "shell", arguments: "{\"cmd\":\"pytest -x\"}" } }] } }] },
  },
};

const responses = {
  routing: { dialect: "openai_responses" },
  request: {
    body: {
      model: "gpt-5.6-sol",
      instructions: "You are a coding agent.",
      tools: [{ type: "function", name: "apply_patch", description: "Patch files", parameters: {} }],
      input: [
        { role: "user", content: [{ type: "input_text", text: "Scale the limit by mass." }] },
        { type: "function_call", call_id: "fc_1", name: "apply_patch", arguments: "{\"file\":\"grasp.py\"}" },
        { type: "function_call_output", call_id: "fc_1", output: "patched" },
      ],
    },
  },
  response: {
    final: {
      output: [
        { type: "reasoning", summary: [{ type: "summary_text", text: "Mass estimate exists." }] },
        { type: "message", role: "assistant", content: [{ type: "output_text", text: "Done, tests pass." }] },
      ],
    },
  },
};

describe("buildConversation", () => {
  it("folds Anthropic messages into ordered items and pairs tool results with their tool", () => {
    const c = buildConversation(anthropic);
    expect(c.dialect).toBe("anthropic_messages");
    expect(c.tools.map((t) => t.name)).toEqual(["Read", "Edit"]);
    expect(c.items.map((i) => `${i.source}:${i.role}:${i.kind}`)).toEqual([
      "request:system:text",
      "request:user:text",
      "request:assistant:tool_use",
      "request:tool:tool_result",
      "request:user:image",
      "response:assistant:thinking",
      "response:assistant:text",
      "response:assistant:tool_use",
    ]);
    const system = c.items[0];
    expect(system.blocks).toBe(2);
    expect(system.cached).toBe(true);
    expect(c.items[3].name).toBe("Read");
    expect(c.items[4].bytes).toBe(2048);
    // The tool loop's user message is not a new turn.
    expect(c.items[1].turn).toBe(1);
  });

  it("reads OpenAI chat tool calls, tool messages and reasoning_content", () => {
    const c = buildConversation(chat);
    expect(c.tools[0]).toMatchObject({ name: "shell", description: "Run a command" });
    const kinds = c.items.map((i) => `${i.source}:${i.role}:${i.kind}`);
    expect(kinds).toEqual([
      "request:system:text",
      "request:user:text",
      "request:assistant:tool_use",
      "request:tool:tool_result",
      "response:assistant:thinking",
      "response:assistant:text",
      "response:assistant:tool_use",
    ]);
    expect(c.items[2].text).toBe('{"cmd":"pytest"}');
    expect(c.items[3].name).toBe("shell");
  });

  it("reads Responses instructions, input items and output items", () => {
    const c = buildConversation(responses);
    expect(c.items.map((i) => `${i.source}:${i.role}:${i.kind}`)).toEqual([
      "request:system:text",
      "request:user:text",
      "request:assistant:tool_use",
      "request:tool:tool_result",
      "response:assistant:thinking",
      "response:assistant:text",
    ]);
    expect(c.items[3].name).toBe("apply_patch");
  });

  it("says when content was not recorded", () => {
    const c = buildConversation({ routing: { dialect: "anthropic_messages" }, request: { bytes: 10 }, response: { final: "[OMITTED]" } });
    expect(c.hasContent).toBe(false);
    expect(c.items).toEqual([]);
  });
});

describe("ConversationView", () => {
  it("renders an Anthropic record: collapsed system, turn, tool result, blob placeholder, thinking, tool_use", () => {
    const html = render(anthropic);
    expect(html).toContain("<details");
    expect(html).toContain("system · 2 blocks · cached");
    expect(html).toContain("user · turn 1");
    expect(html).toContain("tool_result · toolu_01 · Read");
    expect(html).toContain("image/png · 2.0 KB");
    expect(html).toContain("assistant · thinking");
    expect(html).toContain("The limit is a constant.");
    expect(html).toContain("assistant · tool_use · Edit");
    expect(html).toContain("{&quot;old_string&quot;:&quot;limit=2.1&quot;}");
  });

  it("renders an OpenAI chat completion's reasoning, text and tool call", () => {
    const html = render(chat);
    expect(html).toContain("Two failures in grasp.");
    expect(html).toContain("Fixing the torque test.");
    expect(html).toContain("assistant · tool_use · shell");
    expect(html).toContain("tool_result · call_1 · shell");
  });

  it("renders a Responses output and marks a failed tool result", () => {
    const html = render(responses);
    expect(html).toContain("Mass estimate exists.");
    expect(html).toContain("Done, tests pass.");
    const failing = render({
      routing: { dialect: "anthropic_messages" },
      request: { body: { messages: [{ role: "user", content: [{ type: "tool_result", tool_use_id: "t1", is_error: true, content: [{ type: "text", text: "pytest 2 failed" }] }] }] } },
      response: { final: { content: [] } },
    });
    expect(failing).toContain("is_error");
    expect(failing).toContain('data-kind="tool_result"');
  });

  it("shows the metadata-only notice instead of messages", () => {
    const html = render({ routing: { dialect: "openai_chat" }, request: {}, response: { final: "[OMITTED]" } });
    expect(html).toContain("Content not recorded (metadata only).");
  });
});
