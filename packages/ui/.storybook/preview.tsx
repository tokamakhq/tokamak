import type { Preview } from "@storybook/react";
import { withThemeByClassName } from "@storybook/addon-themes";
import "./storybook.css";

const preview: Preview = {
  parameters: {
    backgrounds: {
      default: "light",
      values: [
        { name: "light", value: "oklch(0.993 0.008 88)" },
        { name: "dark", value: "#0c0b09" },
      ],
    },
    controls: {
      matchers: {
        color: /(background|color)$/i,
        date: /Date$/i,
      },
    },
    // Storybook 9's addon-a11y test integration. `test: 'error'` fails CI
    // on any axe violation; `'todo'` reports without failing; `'off'`
    // disables entirely.
    //
    // `color-contrast` is enforced globally. The only known brand exception —
    // Blaze Orange (#FF5C00) with white text — is scoped per-story via the
    // shared `BRAND_ORANGE_A11Y` parameter (see `.storybook/a11y-overrides.ts`),
    // applied to every story that renders the brand-orange surface (any default
    // `<Button>`/`<Badge>`, plus the cursor-blink utility). All other
    // components get full contrast checking in CI.
    a11y: {
      test: "error",
    },
  },
  decorators: [
    withThemeByClassName({
      themes: {
        light: "",
        dark: "dark",
      },
      defaultTheme: "light",
      parentSelector: "html",
    }),
  ],
};

export default preview;
