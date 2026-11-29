import globals from "globals";
import js from "@eslint/js";
import reactHooks from "eslint-plugin-react-hooks";
import reactRefresh from "eslint-plugin-react-refresh";
import unusedImports from "eslint-plugin-unused-imports";
import tseslint from "typescript-eslint";

const baseConfig = [
  {
    ignores: [
      "**/node_modules/**",
      "**/dist/**",
      "**/.next/**",
      "**/out/**",
      "**/build/**",
      "**/.source/**",
      "**/next-env.d.ts",
      "**/*.mdx",
      "**/eslint.config.js",
      "**/eslint.config.mjs",
    ],
  },
  js.configs.recommended,
  ...tseslint.configs.recommended,
];

const typescriptConfig = {
  files: ["**/*.{ts,tsx}"],
  languageOptions: {
    parserOptions: {
      projectService: true,
      tsconfigRootDir: import.meta.dirname,
    },
  },
  rules: {
    "@typescript-eslint/no-explicit-any": "warn",
    // Disabled in favor of `unused-imports/no-unused-vars` which understands
    // the same `_`-prefix convention but coordinates with the import sweep.
    "@typescript-eslint/no-unused-vars": "off",
  },
};

const unusedImportsConfig = {
  files: ["**/*.{ts,tsx}"],
  plugins: {
    "unused-imports": unusedImports,
  },
  rules: {
    // Auto-removes imports that no symbol references. Safe + auto-fixable
    // by `eslint --fix`. Keeps imports tidy without manual policing.
    "unused-imports/no-unused-imports": "error",
    // Same intent as @typescript-eslint/no-unused-vars but cooperates with
    // the import sweep. `_`-prefixed args are ignored (function-arg slots
    // that exist for signature compatibility).
    "unused-imports/no-unused-vars": [
      "warn",
      {
        vars: "all",
        varsIgnorePattern: "^_",
        args: "after-used",
        argsIgnorePattern: "^_",
      },
    ],
  },
};

const reactConfig = {
  files: ["**/*.{ts,tsx}"],
  plugins: {
    "react-hooks": reactHooks,
    "react-refresh": reactRefresh,
  },
  rules: {
    ...reactHooks.configs.recommended.rules,
    "react-refresh/only-export-components": [
      "warn",
      { allowConstantExport: true },
    ],
  },
};

/**
 * ESLint configuration for apps/web
 * This is a React + TypeScript web application
 */
export default [
  ...baseConfig,
  {
    ...typescriptConfig,
    languageOptions: {
      ecmaVersion: 2020,
      globals: globals.browser,
      parserOptions: {
        projectService: true,
        tsconfigRootDir: import.meta.dirname,
      },
    },
  },
  {
    ...reactConfig,
    languageOptions: {
      ecmaVersion: 2020,
      globals: globals.browser,
    },
  },
  unusedImportsConfig,
];
