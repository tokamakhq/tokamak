import { render, screen } from "@testing-library/react";
import { describe, expect, it } from "vitest";
import { FieldError } from "./field";

describe("FieldError", () => {
  it("renders nothing when given no children and no errors", () => {
    const { container } = render(<FieldError />);
    expect(container.firstChild).toBeNull();
  });

  it("renders nothing when the errors array is empty", () => {
    const { container } = render(<FieldError errors={[]} />);
    expect(container.firstChild).toBeNull();
  });

  it("prefers explicit children over the errors prop", () => {
    render(
      <FieldError errors={[{ message: "ignored" }]}>Custom message</FieldError>,
    );
    expect(screen.getByText("Custom message")).toBeTruthy();
    expect(screen.queryByText("ignored")).toBeNull();
  });

  it("renders a single message inline (no list) for one unique error", () => {
    render(
      <FieldError
        errors={[{ message: "Required" }, { message: "Required" }]}
      />,
    );
    expect(screen.getByText("Required")).toBeTruthy();
    expect(screen.queryByRole("list")).toBeNull();
  });

  it("dedupes by message and renders a list for multiple unique errors", () => {
    render(
      <FieldError
        errors={[
          { message: "Too short" },
          { message: "Required" },
          { message: "Too short" },
        ]}
      />,
    );
    expect(screen.getByRole("list")).toBeTruthy();
    // "Too short" appears twice in the input but should be deduped to one item.
    expect(screen.getAllByRole("listitem")).toHaveLength(2);
  });
});
