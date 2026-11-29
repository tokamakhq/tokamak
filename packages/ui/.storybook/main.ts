import type { StorybookConfig } from "@storybook/react-vite";

const config: StorybookConfig = {
  framework: "@storybook/react-vite",
  stories: ["../src/**/*.stories.@(ts|tsx|mdx)"],
  addons: ["@storybook/addon-a11y", "@storybook/addon-themes"],
  viteFinal: async (config) => {
    // Tailwind v4 needs its Vite plugin to process `@import "tailwindcss"`
    // in the storybook CSS entry. We inject it here so stories render with
    // real Tailwind classes + brand tokens.
    const tailwindcss = (await import("@tailwindcss/vite")).default;
    config.plugins?.push(tailwindcss());
    return config;
  },
  typescript: {
    check: false,
  },
};

export default config;
