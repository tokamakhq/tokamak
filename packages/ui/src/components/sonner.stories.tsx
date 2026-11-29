import type { Meta, StoryObj } from "@storybook/react";
import { BRAND_ORANGE_A11Y } from "../../.storybook/a11y-overrides";
import { Toaster, toast } from "./sonner";
import { Button } from "./button";

const meta: Meta<typeof Toaster> = {
  title: "Components/Sonner",
  component: Toaster,
  parameters: { layout: "centered" },
  tags: ["autodocs"],
};
export default meta;
type Story = StoryObj<typeof Toaster>;

export const Variants: Story = {
  parameters: BRAND_ORANGE_A11Y,
  render: () => (
    <>
      <Toaster />
      <div className="flex flex-wrap items-center gap-2">
        <Button onClick={() => toast("Saved")}>Default</Button>
        <Button variant="outline" onClick={() => toast.success("All set!")}>
          Success
        </Button>
        <Button variant="outline" onClick={() => toast.info("Heads up.")}>
          Info
        </Button>
        <Button variant="outline" onClick={() => toast.warning("Careful.")}>
          Warning
        </Button>
        <Button
          variant="destructive"
          onClick={() => toast.error("Something broke")}
        >
          Error
        </Button>
        <Button
          variant="outline"
          onClick={() =>
            toast.promise(new Promise((r) => setTimeout(r, 1500)), {
              loading: "Saving…",
              success: "Saved",
              error: "Failed",
            })
          }
        >
          Promise
        </Button>
      </div>
    </>
  ),
};
