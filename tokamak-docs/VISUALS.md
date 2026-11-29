# Customer-guide visuals

The guides use product screenshots and server-rendered diagrams. Diagrams live in [guide-visuals.tsx](app/components/guide-visuals.tsx), are registered in [the MDX page](app/[...slug]/page.tsx), and use the docs theme in [global.css](app/global.css). They require no client-side diagram renderer. Keep their explanations available as text, and check both themes and narrow layouts after editing.

## Capture rules

- Capture only from a local stack seeded with fixtures: the Acme or preview organizations, reserved `.test` domains, mock upstream providers and test keys. Never capture from a deployed environment, a real organization or a real person's session.
- A screenshot must not show a real person's name or email, a company name other than a fixture, a deployment host, a customer record, a balance, a key or any identifier. Overpainting or editing the saved image is not an acceptable substitute for capturing from clean fixtures.
- Before committing, view every image at full size and confirm each of those points. Record the capture below with its date, the build and the fixtures used.

## Guides without screenshots

These guides had screenshots that showed non-fixture names and were removed. Recapture them from the local fixture, then restore the `DocScreenshot` elements and add a capture record here:

- Bring your own key (customer set-up, prices and reports, when a key fails, and the platform guide): the walk in [`ui-walk.mjs`](../tokamak-services/tests/e2e/byok/ui-walk.mjs) produces the set.
- Data capture.
- Guardrails (customer and platform guides).
- Connected applications.
- The OIDC and SAML connection panels in single sign-on (the panels showed a non-fixture realm name).
- The Setup guide page (workspace tour and quick start; it showed a deployment host).

## API-key creation capture record

| Asset | Observed surface | Preparation and limits |
|---|---|---|
| [Create API key](public/images/guides/create-api-key.jpg) | API-key creation dialog: name, permanent payer, optional team and creation control | Cropped to the unsaved dialog; owner and organization labels are examples. No credential was created or revealed. The capture predates the Agent field and the required team answer; recapture before describing those controls from the image. |

## Auto routing guide capture record

Captured 2026-09-25 from a local build of the admin console and customer app. The deployment used a mock upstream and the live Jev classifier. Server-rendered diagrams (`AutoRoutingPath`, `AutoCandidateOrder`, `AutoFollowUps`) are in [guide-visuals.tsx](app/components/guide-visuals.tsx).

| Asset | Observed surface | Preparation and limits |
| --- | --- | --- |
| [Policy card](public/images/guides/auto-routing/policy-card.jpg) | Console › Models › Auto router, platform default | Mock model names replaced with example names in the DOM before capture |
| [Editor settings](public/images/guides/auto-routing/policy-editor-settings.jpg) | Policy editor: serve switch, classifier, floors, API-family preference, follow-up turns, kinds of work | As above; cropped to the dialog |
| [Editor tiers](public/images/guides/auto-routing/policy-editor-strengths.jpg) | Policy editor: tiers, models and strength chips | As above |
| [Try a prompt: correction](public/images/guides/auto-routing/try-a-prompt-correction.jpg) | Console preview with an earlier prompt and a previous model | The previous-model field was filled with the mock ID so the router could place it, then relabelled in the DOM |
| [Try a prompt: strength](public/images/guides/auto-routing/try-a-prompt-strength.jpg) | Console preview on the Messages API | As the policy card |
| [Report overview](public/images/guides/auto-routing/report-overview.jpg) | Customer app › Analytics › Auto routing, organization, 7 days | Figures are local test traffic; model names relabelled |
| [Kind of work](public/images/guides/auto-routing/report-kinds-of-work.jpg) | Same report, kind of work × model | As above |
| [Follow-ups](public/images/guides/auto-routing/report-follow-ups.jpg) | Same report, corrections by previous tier | As above; the traffic script biased complaints toward short prompts |

Relabelling mapped the local mock models to example IDs that preserve their vendor prefix: small → `openai/gpt-5.4-mini`, medium → `openai/gpt-5.4`, large → `openai/gpt-6`, astra → `openai/gpt-6-astra`, fable → `anthropic/claude-fable-5`. The mock provider was renamed "Example provider". No account, organization name, key or member identity appears in the crops. Captions identify example names and test data.

## Verified domains, single sign-on and directory sync capture record

Captured 2026-10-20 from local builds of the customer app and services. Both stacks used `compose.keycloak.yml` with Keycloak 26.3. A second realm, `acme-idp` (`infra/docker/tokamak/keycloak/realm-acme-idp.local.json`), stood in for a customer's identity provider, and a CoreDNS container served the `acme.test` and `globex.test` TXT records through `TOKAMAK_CORE_ORG_DOMAIN_DNS_SERVER`. Puppeteer scripts drove the real UI and the real redirects. Every organization, person and domain is a fresh test fixture on reserved `.test` domains: Acme Corp, Globex, Ada, Bob, Alice, Gina, Gwen, Mallory, Dana. Tokens, redirect URIs and metadata URLs are local test values. No real account, credential or customer record appears.

| Asset | Observed surface | Preparation and limits |
| --- | --- | --- |
| [Pending TXT record](public/images/guides/org-domains/pending-txt-record.jpg) | Organization › Settings › Verified domains, after **Verify** without the record | Cropped to the panel |
| [Claimed elsewhere](public/images/guides/org-domains/claimed-elsewhere.jpg) | Same panel, adding a domain another organization verified | Cropped to the panel |
| [Verified with auto-join](public/images/guides/org-domains/verified-auto-join.jpg) | Same panel after verification and auto-join | Cropped to the panel |
| [Auto-joined picker](public/images/guides/org-domains/auto-joined-picker.jpg) | Post-sign-in organization dialog for a new account on the domain | Cropped to the dialog |
| [Sign-in page](public/images/guides/enterprise-sso/sign-in-sso-button.jpg), [work email](public/images/guides/enterprise-sso/sign-in-work-email.jpg) | `/login` and its single sign-on step | Cropped to the card |
| [IdP sign-in](public/images/guides/enterprise-sso/idp-sign-in.jpg) | The stand-in IdP's Keycloak login page, address prefilled | Cropped to the form |
| [Refused foreign address](public/images/guides/enterprise-sso/refused-foreign-address.jpg) | `/auth/callback` after the IdP asserted `mallory@victim.test` | Cropped to the message |
| [SSO required](public/images/guides/enterprise-sso/sso-required.jpg) | `/login` after a password attempt on a required domain | Cropped to the card |
| [Keycloak disable](public/images/guides/idp-lifecycle-sync/keycloak-disable-user.jpg) | Keycloak admin console, user details, account disabled | Cropped below the temporary-admin banner and the save toast |

The walk exercised what it shows: DNS verification, auto-join on first sign-in, OIDC and SAML sign-in through Keycloak brokering, refusal of a foreign address (also on a later password sign-in), enforcement, and the lifecycle sync's suspend and restore of an API key. It does not establish behaviour against real identity providers, public DNS or a deployment.

## Refreshing a visual

- Capture current UI controls through the browser; do not reuse the historical project/task/chat screenshots elsewhere in `public` for the API-router product.
- Capture from the local fixture (see Capture rules) and verify the saved file itself. Exclude secrets, customer records, balances, payment details and private identifiers. Captions must identify example labels and fixture values.
- Use `DocScreenshot` with descriptive alt text, the actual image dimensions and a short caption. Public image paths include `/docs/images/`. The full-size link makes dense screenshots readable on smaller screens.
- Use diagrams for request flow, credential binding and budget/credit distinctions. Keep money admission conditional on billing enforcement, and never equate usage cost with a settled wallet debit.
- Preserve existing route slugs and heading anchors when adding step navigation.
