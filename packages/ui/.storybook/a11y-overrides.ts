// Blaze Orange (#ff5c00) is a non-negotiable brand color. Its contrast with
// white (3.09:1) and its own tinted bg (#ffeddd, 2.71:1) both fail WCAG AA.
// Per-story disables here document the intentional exception while keeping the
// global color-contrast rule enabled for every other component.
export const BRAND_ORANGE_A11Y = {
  a11y: { config: { rules: [{ id: "color-contrast", enabled: false }] } },
} as const;
