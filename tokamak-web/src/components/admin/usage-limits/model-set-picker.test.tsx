import { describe, expect, it } from "vitest";
import { renderToStaticMarkup } from "react-dom/server";
import { ModelSetPicker } from "./model-set-picker";

const models = [{ id: "anthropic/claude-opus-5-5" }];

describe("budget model catalog validation", () => {
  it("marks an unknown id and unmatched pattern as rejected on save", () => {
    const html = renderToStaticMarkup(<ModelSetPicker models={models} ids={["unknown-opus"]} patterns={["missing/*"]} onChange={() => undefined} />);
    expect(html).toContain('role="alert"');
    expect(html).toContain("missing/*, unknown-opus are not in the model catalog and will be rejected on save.");
  });

  it("accepts a catalog model and a matching Opus line", () => {
    const html = renderToStaticMarkup(<ModelSetPicker models={models} ids={[models[0].id]} patterns={["anthropic/claude-opus-*"]} onChange={() => undefined} />);
    expect(html).not.toContain('role="alert"');
    expect(html).toContain("1 models in the catalog today");
  });

  it("keeps server rejection visible when the local catalog is unavailable", () => {
    const html = renderToStaticMarkup(<ModelSetPicker models={[]} ids={["unknown-opus"]} patterns={[]} rejected={["unknown-opus"]} catalogUnavailable onChange={() => undefined} />);
    expect(html).toContain('role="alert"');
    expect(html).toContain("server still validates the set");
  });
});
