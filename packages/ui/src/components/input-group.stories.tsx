import type { Meta, StoryObj } from "@storybook/react";
import { Search, AtSign } from "lucide-react";
import {
  InputGroup,
  InputGroupAddon,
  InputGroupButton,
  InputGroupInput,
  InputGroupText,
  InputGroupTextarea,
} from "./input-group";

const meta: Meta<typeof InputGroup> = {
  title: "Components/InputGroup",
  component: InputGroup,
  parameters: { layout: "centered" },
  tags: ["autodocs"],
};
export default meta;
type Story = StoryObj<typeof InputGroup>;

export const LeadingIcon: Story = {
  render: () => (
    <InputGroup className="w-80">
      <InputGroupAddon>
        <Search />
      </InputGroupAddon>
      <InputGroupInput placeholder="Search docs…" />
    </InputGroup>
  ),
};

export const TrailingButton: Story = {
  render: () => (
    <InputGroup className="w-80">
      <InputGroupInput placeholder="Enter referral code" />
      <InputGroupAddon align="inline-end">
        <InputGroupButton>Apply</InputGroupButton>
      </InputGroupAddon>
    </InputGroup>
  ),
};

export const Prefixed: Story = {
  render: () => (
    <InputGroup className="w-80">
      <InputGroupAddon>
        <AtSign />
        <InputGroupText>github.com/</InputGroupText>
      </InputGroupAddon>
      <InputGroupInput placeholder="username" />
    </InputGroup>
  ),
};

export const TextareaVariant: Story = {
  render: () => (
    <InputGroup className="w-80">
      <InputGroupTextarea placeholder="Type your reply…" />
    </InputGroup>
  ),
};

// Reproduces the chat-input pattern from a chat composer: an empty
// textarea above a block-end action button. Without `min-w-full` on the
// textarea, `field-sizing: content` would collapse the inner text area to
// zero width and wrap each placeholder character vertically.
export const TextareaWithBlockEndAction: Story = {
  render: () => (
    <div className="w-2xl max-w-full">
      <InputGroup className="rounded-2xl shadow-sm">
        <InputGroupTextarea
          placeholder="Ask about projects, issues, or tasks..."
          rows={1}
        />
        <InputGroupAddon
          align="block-end"
          className="flex justify-end px-2 pb-2"
        >
          <InputGroupButton>Send</InputGroupButton>
        </InputGroupAddon>
      </InputGroup>
    </div>
  ),
};
