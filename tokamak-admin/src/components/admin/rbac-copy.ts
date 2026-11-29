// Single source of truth for RBAC admin UX strings. Every new component or
// modified part of rbac-management.tsx that references user-facing copy
// MUST import from here — no inline literals.

export const RBAC_COPY = {
  scopeGroupHeadings: {
    primary: "Primary scopes",
    override: "Per-entity overrides (advanced)",
  },
  scopeGroupTooltips: {
    override:
      "Use only when one user needs different access on a single entity than the rest of the organization.",
  },
  scopeSelect: {
    overrideHelperPrefix: "Override scope. ",
  },
  rolesTab: {
    primarySectionLabel: "Primary scopes",
    overrideSectionLabel: (count: number) =>
      `Per-entity overrides (advanced — 4 scopes, ${count} custom roles)`,
    showAllToggle: "Show all",
    showAllToggleHide: "Hide overrides",
    viewModeList: "List",
    viewModeTree: "Hierarchy",
    viewModeDiagram: "Diagram",
    subtitle:
      "Roles are reusable templates. Assign them to people on the Assignments tab.",
    newRole: "New custom role",
    newRoleQuick: "Quick create",
    newRoleWizard: "Guided wizard",
    helpPanelTitle: "How RBAC works here",
    helpPanelBody:
      "A role is a named bundle of permissions, scoped to either platform or organization. Creating a role doesn't grant anyone access on its own — head to the Assignments tab to bind a role to a specific person on a specific scope. Permissions themselves are defined in code; you compose them into custom roles here.",
    // Shown instead of helpPanelBody when the role model is frozen: the last
    // sentence of the default copy advertises composing custom roles, which the
    // server now refuses.
    helpPanelBodyFrozen:
      "A role is a named bundle of permissions, scoped to either platform or organization. The role set is now fixed — head to the Assignments tab to bind one of the existing roles to a specific person on a specific scope. Permissions themselves are defined in code.",
    helpPanelDismiss: "Got it",
  },
  permissionsTab: {
    primaryHeading: "Primary scopes",
    overrideDivider: "Per-entity override permissions",
    overrideDividerHelper:
      "These apply only when explicitly granted at a single entity scope.",
    grantedByTooltip:
      "How many roles include this permission directly (not via inheritance).",
    usedByLabel: (count: number) =>
      `Used by ${count} ${count === 1 ? "route" : "routes"}`,
    usedByZero: "Not used by any route",
    usedByTooltip:
      "Number of HTTP routes whose RoutePolicy.Permission is set to this permission. Counted at server boot from the route manifest.",
  },
  wizard: {
    title: "Create custom role",
    description: "Step-by-step: pick a scope, name the role, choose permissions.",
    step1: "1. Scope",
    step2: "2. Name",
    step3: "3. Permissions",
    next: "Next",
    back: "Back",
    finish: "Create role",
    finishToast: "Role created — assign it to people on the Assignments tab.",
  },
  grantDialog: {
    overrideWarningTitle: "You're creating an override grant",
    overrideWarningBody: (scopeLabel: string) =>
      `This overrides this user's organization-level access for this ${scopeLabel.toLowerCase()} only.`,
    continueOverride: "Continue with override",
  },
  diagram: {
    legendPrimary: "Primary scope",
    legendOverride: "Per-entity override",
    legendInheritance: "Role inheritance",
    legendContainment: "Scope containment",
    overridePill: "override",
    loading: "Laying out diagram…",
    emptyRoles: "No roles yet",
    addRole: "Add custom role",
    inheritsPrefix: "extends ",
    levelLabels: {
      platform: "Platform Level",
      org: "Organization Level",
    },
    rolesCount: (n: number) => `${n} role${n === 1 ? "" : "s"}`,
  },
} as const;

export const RBAC_LOCAL_STORAGE_KEYS = {
  showAllScopes: "rbac.showAllScopes",
  rolesViewMode: "rbac.rolesViewMode",
  howRbacWorksDismissed: "rbac.howRbacWorksDismissed",
} as const;
