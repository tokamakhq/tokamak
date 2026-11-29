# Account surface

The Account area (`/account`) holds the person's own pages: Profile, API keys and
Preferences. It opens from the account menu at the foot of the rail, its
breadcrumb starts at "Account" rather than the organization's name, and the
account row is highlighted while one of its pages is open. Budgets & limits is
the member's view of the organization's limits (rail: Organization) and every
signed-in person has it. Billing has its own permission gate. Sessions
(`/account/sessions`) remains a placeholder, not an implemented
sessions-management capability.

## Seed

- An owner session (any signed-in role would do; the owner is the one every
  deployment has).

### 1. Each account page renders without server errors

**Steps, per page:**
1. Open the page.
2. Wait for its heading.

| Page | Path | Heading |
| --- | --- | --- |
| Profile | `/account` | "Profile" |
| Preferences | `/account/preferences` | any heading |
| Budgets & limits | `/settings/usage` | "Budgets & limits" |
| Sessions placeholder | `/account/sessions` | any heading |

**Expected results:**
- The URL stays on the page.
- The heading is visible.
- No request to the gateway answered 5xx while the page loaded.

### 2. Old personal addresses land in the Account area

**Steps, per address:** open it and wait for the URL to settle.

| Old address | Lands on |
| --- | --- |
| `/settings` | `/account` |
| `/settings/preferences`, `/settings/privacy` | `/account/preferences` |
| `/settings/sessions` | `/account/sessions` |
| `/profile` | `/account` |
| `/settings/api-keys?status=revoked#create-key` | `/account/api-keys?status=revoked#create-key` (query and hash kept) |

### 3. Owners and members manage their own API keys

1. As owner, then as member, open `/account/api-keys`.
2. Verify the URL stays there, "Your API keys" is visible and Create API key is available.
3. Verify there are no gateway 5xx responses. The list must not imply an organization-wide inventory.
