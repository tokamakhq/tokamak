import type { Meta, StoryObj } from "@storybook/react";
import {
  Accordion,
  AccordionContent,
  AccordionItem,
  AccordionTrigger,
} from "./accordion";

const meta: Meta<typeof Accordion> = {
  title: "Components/Accordion",
  component: Accordion,
  parameters: { layout: "centered" },
  tags: ["autodocs"],
};
export default meta;
type Story = StoryObj<typeof Accordion>;

export const Default: Story = {
  render: () => (
    <Accordion type="single" collapsible className="w-80">
      <AccordionItem value="brand">
        <AccordionTrigger>What's the brand?</AccordionTrigger>
        <AccordionContent>
          Blaze Orange on warm cream surfaces; dark mode is warm olive with
          bumped orange for legibility. Moodboard: Nothing Tech + Teenage
          Engineering.
        </AccordionContent>
      </AccordionItem>
      <AccordionItem value="stack">
        <AccordionTrigger>What stack does the DS use?</AccordionTrigger>
        <AccordionContent>
          Radix UI primitives + CVA + Tailwind v4 + Storybook 9.
        </AccordionContent>
      </AccordionItem>
      <AccordionItem value="consumers">
        <AccordionTrigger>Who consumes @tokamak/ui?</AccordionTrigger>
        <AccordionContent>
          tokamak-web today; apps/docs and other app frontends consume
          tokens.css.
        </AccordionContent>
      </AccordionItem>
    </Accordion>
  ),
};

export const Multiple: Story = {
  render: () => (
    <Accordion type="multiple" className="w-80">
      <AccordionItem value="a">
        <AccordionTrigger>Open me, leave me open</AccordionTrigger>
        <AccordionContent>Multiple items can stay expanded.</AccordionContent>
      </AccordionItem>
      <AccordionItem value="b">
        <AccordionTrigger>Then open me too</AccordionTrigger>
        <AccordionContent>Both stay open simultaneously.</AccordionContent>
      </AccordionItem>
    </Accordion>
  ),
};
