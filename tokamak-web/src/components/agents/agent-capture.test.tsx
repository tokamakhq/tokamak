import { describe, expect, it } from "vitest";
import { renderToStaticMarkup } from "react-dom/server";

import { AgentCaptureChoices, AgentCapturePill } from "./agent-capture";

// The agent's data-capture controls, rendered to static markup (the web app's
// Vitest runs in node, no DOM).

describe("AgentCapturePill", () => {
  it("names a lowered agent and hides inherit where asked", () => {
    expect(renderToStaticMarkup(<AgentCapturePill agent={{ capture_mode: "off" }} />)).toContain("Capture off");
    expect(renderToStaticMarkup(<AgentCapturePill agent={{ capture_mode: "metadata_only" }} />)).toContain("Metadata only");
    expect(renderToStaticMarkup(<AgentCapturePill agent={{}} />)).toContain("Follows org");
    expect(renderToStaticMarkup(<AgentCapturePill agent={{ capture_mode: "inherit" }} hideInherit />)).toBe("");
  });
});

describe("AgentCaptureChoices", () => {
  it("offers the three ceilings with the selected one checked", () => {
    const html = renderToStaticMarkup(<AgentCaptureChoices value="off" onChange={() => undefined} />);
    expect(html).toContain('role="radiogroup"');
    expect(html.match(/role="radio"/g)).toHaveLength(3);
    expect(html).toMatch(/aria-checked="true"[^>]*>.*?Off</);
    expect(html).toContain("Follow organization");
  });

  it("names the organization's mode on inherit when the caller may read it", () => {
    expect(renderToStaticMarkup(<AgentCaptureChoices value="inherit" onChange={() => undefined} orgMode="full" />)).toContain("Follow organization (Full)");
  });
});
