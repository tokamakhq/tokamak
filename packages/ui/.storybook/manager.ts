import { addons } from "storybook/manager-api";
import { create } from "storybook/theming";

/**
 * Tokamak Storybook chrome theme.
 *
 * Aesthetic: shadcn-style — clean Inter typography, tight 6–8px radii,
 * subtle borders instead of shadows, warm cream surfaces from the brand,
 * brand orange as the only saturated accent.
 *
 * Only themes the manager UI (sidebar, toolbar, addon panels). The story
 * preview area renders with the consuming app's CSS — light/dark there is
 * controlled by the `withThemeByClassName` decorator in preview.tsx.
 */
const tokamakTheme = create({
  base: "light",

  // Brand
  brandTitle: "Tokamak Design System",
  brandUrl: "https://github.com/tokamakhq/tokamak",
  brandTarget: "_blank",

  // Accent — brand orange (light-mode value; chrome is light)
  colorPrimary: "#FF5C00",
  colorSecondary: "#FF5C00",

  // Surfaces — warm cream palette
  appBg: "#FFFDF5",
  appContentBg: "#FFFFFF",
  appPreviewBg: "#FFFDF5",
  appBorderColor: "rgba(31, 29, 24, 0.08)",
  appBorderRadius: 8,

  // Text — warm dark brown instead of pure black
  textColor: "#1f1d18",
  textInverseColor: "#FFFFFF",
  textMutedColor: "#6a6659",

  // Toolbar
  barTextColor: "#6a6659",
  barSelectedColor: "#FF5C00",
  barHoverColor: "#FF5C00",
  barBg: "#FFFFFF",

  // Inputs
  inputBg: "#FFFFFF",
  inputBorder: "rgba(31, 29, 24, 0.12)",
  inputTextColor: "#1f1d18",
  inputBorderRadius: 6,

  // Buttons (in the chrome — toolbar, addon-panel buttons)
  buttonBg: "#FFFFFF",
  buttonBorder: "rgba(31, 29, 24, 0.10)",
  booleanBg: "rgba(31, 29, 24, 0.06)",
  booleanSelectedBg: "#FF5C00",

  // Typography — Inter for body, SF Mono for code
  fontBase:
    '"Inter", -apple-system, BlinkMacSystemFont, "Segoe UI", Roboto, sans-serif',
  fontCode:
    '"SF Mono", "JetBrains Mono", ui-monospace, SFMono-Regular, Menlo, monospace',
});

addons.setConfig({
  theme: tokamakTheme,
  sidebar: {
    showRoots: true,
  },
  toolbar: {
    title: { hidden: false },
    zoom: { hidden: false },
    eject: { hidden: false },
    copy: { hidden: false },
    fullscreen: { hidden: false },
  },
});
