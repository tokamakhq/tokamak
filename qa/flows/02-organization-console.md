# Organization console

Customer organization management shares the contextual Home and workspace navigation.
API keys always belong to the caller, so they live in the Account area
(`/account/api-keys`, from the account menu at the foot of the rail), not in the
organization's navigation. Legacy overview and key URLs redirect to their
canonical destinations. Network errors must not be mistaken for empty data.

## Seed

- An owner (or admin) session.

### 1. The customer workspace navigation is present

**Steps:**
1. Open `/admin/organization/overview`.

**Expected results:**
- The rail's Workspace group offers Home, Analytics, People and Agents; its
  Organization group offers Budgets & limits, Billing & credits and Settings as
  permitted. There is no API keys or Settings entry in the Workspace group.
  Insights and Activities (Workspace) and Providers (Organization) appear only
  while the organization's `insights` / `byok` features are on.

### 2. Each console page renders its heading without server errors

**Steps, per page:**
1. Open the page.
2. Wait for its heading.

| Page | Path | Heading |
| --- | --- | --- |
| Overview | `/admin/organization/overview` | the Home greeting, "Good morning / afternoon / evening…" (redirect to `/`) |
| API keys | `/admin/organization/api-keys` | "Your API keys" (redirect to `/account/api-keys`) |
| Members | `/admin/organization/members` | "People" (redirect to `/people/members`) |
| Teams | `/admin/organization/teams` | "People" (redirect to `/people/teams`) |
| Settings | `/admin/organization/settings` | "Organization settings" |

**Expected results:**
- The URL reaches the canonical page above.
- The heading is visible.
- No request to the gateway answered 5xx while the page loaded.

### 3. The retired path redirects

**Steps:**
1. Open `/admin/organization/general`.

**Expected results:**
- The URL is `/admin/organization/settings` and the "Organization settings" heading renders.

### 4. The members page lists the owner

**Steps:**
1. Open `/admin/organization/members`.

**Expected results:**
- The URL settles on `/people/members` and the owner login's email appears in the roster.
