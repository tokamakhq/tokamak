# Tokamak documentation

The public site introduces Tokamak to customers and explains daily tasks. Backend contracts remain in [the service docs](../tokamak-services/docs/README.md); the cross-project business map is [ARCHITECT.md](../ARCHITECT.md).

## Customer introduction and sharing

Share these paths on the actual documentation deployment origin. The Next.js app uses `/docs` as its base path. A source page does not establish that a production deployment has the latest release.

The customer app's sidebar and command palette open `/docs` on the current origin, so a deployment's users reach its own docs, for example `https://app.example.com/docs`.

| Audience or question | Published path | Source |
|---|---|---|
| What is Tokamak? | `/docs/getting-started/introduction` | [Introduction](content/docs/getting-started/introduction.mdx) |
| Make the first request | `/docs/getting-started/quick-start` | [Quick start](content/docs/getting-started/quick-start.mdx) |
| Find features and understand context | `/docs/getting-started/workspace` | [Workspace](content/docs/getting-started/workspace.mdx) |
| Invite people and organize teams | `/docs/getting-started/organizations-and-teams` | [Organizations and teams](content/docs/getting-started/organizations-and-teams.mdx) |
| Set a shared or individual budget | `/docs/getting-started/budgets-and-limits` | [Budgets and limits](content/docs/getting-started/budgets-and-limits.mdx) |
| Understand usage costs | `/docs/getting-started/usage-and-spending` | [Usage and spending](content/docs/getting-started/usage-and-spending.mdx) |
| Label requests for analytics, data capture and agent budgets | `/docs/getting-started/tags` | [Request tags](content/docs/getting-started/tags.mdx) |
| Buy credit and understand receipts | `/docs/getting-started/credits-and-billing` | [Credits and billing](content/docs/getting-started/credits-and-billing.mdx) |
| Let Tokamak choose the model (`tokamak/auto`) | `/docs/getting-started/auto-routing` | [Auto routing](content/docs/getting-started/auto-routing/index.mdx), with [how it works](content/docs/getting-started/auto-routing/how-it-works.mdx), [configure](content/docs/getting-started/auto-routing/configure.mdx), [report](content/docs/getting-started/auto-routing/report.mdx) and [under the hood](content/docs/getting-started/auto-routing/under-the-hood.mdx) |
| Serve the organization's traffic on its own Anthropic or OpenAI keys | `/docs/getting-started/bring-your-own-key` | [Bring your own key](content/docs/getting-started/bring-your-own-key/index.mdx), with [set up](content/docs/getting-started/bring-your-own-key/set-up.mdx), [prices and reports](content/docs/getting-started/bring-your-own-key/prices-and-reports.mdx) and [when a key fails](content/docs/getting-started/bring-your-own-key/when-a-key-fails.mdx); platform side in [Bring your own key (admin)](content/docs/admin/bring-your-own-key.mdx) |
| Evaluate the product | `/docs/getting-started/customer-faq` | [Customer FAQ](content/docs/getting-started/customer-faq.mdx) |
| Operate a deployment | `/docs/self-hosting/installation` | [Installation](content/docs/self-hosting/installation.mdx) |

For a new customer, send Introduction and Quick start first. Add the organization and budget guides for an owner or billing administrator. Confirm the customer's gateway URL, available models, enabled payment methods, support contact and data-handling terms for that deployment. The docs do not invent commercial prices, SLAs or provider retention guarantees.

Pages provide Copy link, Copy Markdown and source links for reuse. Share public documentation, never account pages, invitation credentials, API keys or payment records. Publish the docs revision before distributing links to newly added pages; GitHub/raw links also require those files at the configured source revision.

## Editing and validation

Public navigation uses Docs and API Reference. Self-Hosting and Reference are omitted from the top tabs and root sidebar tree; their source pages and direct URLs remain available. Optional media endpoints and the API configuration page are likewise reachable directly but omitted from the main sidebar.

Coding Agents contains guides for all 11 launch integrations, plus shared installation and troubleshooting pages. Keep its `meta.json`, directory table and the sidebar icon lists in `app/layout.tsx` aligned with the tool registry (`BUILTIN_TOOLS` in `tokamak-cli/src/launch/mod.rs`, `SUPPORTED` in `tokamak-cli/src/launch/external.rs`) and the client guides under `tokamak-cli/docs/`. Commands use the `tokamak` binary spelling. Guides describe launch and configuration, not live inference tests: preserve the distinction between startup, routing and successful completion when updating compatibility claims.

The API Reference opens at `/docs/developers` with Overview, API Guides and Endpoints. Review Tokamak claims against the source, especially:

- [Gateway credential-class checks](../tokamak-services/services/gateway/internal/server/key_class.go).
- [Native forwarding](../tokamak-services/services/core/internal/handlers/passthrough/passthrough.go) and [Responses routes](../tokamak-services/services/core/internal/handlers/responses/route.go).
- [Model routes](../tokamak-services/services/core/internal/handlers/models/route.go).
- [Generation fields](../tokamak-services/services/core/internal/handlers/generation/dto.go) and [usage routes](../tokamak-services/services/core/internal/handlers/usage/route.go).
- [Media handlers](../tokamak-services/services/core/internal/handlers/media/handler.go).

Other providers' features, model aliases and request extensions are not Tokamak contracts.

The customer web image can bundle the static docs export (`DOCS_MODE=static`), so nginx serves `/docs`
directly and no separate docs service is needed; Compose keeps the default proxy mode. From the
repository root, build and run that image with an explicit local port:

```bash
docker build -f infra/docker/tokamak/apps-web.Dockerfile \
  --build-arg DOCS_MODE=static \
  --build-arg NEXT_PUBLIC_MAIN_SITE_URL=https://example.com \
  --build-arg TOKAMAK_API_BASE_URL=https://api.example.com/ \
  --build-arg ENVIRONMENT=prod -t tokamak-docs-check .
docker run --rm -d --name tokamak-docs-check -p 127.0.0.1:18081:3001 tokamak-docs-check
curl -fsS http://127.0.0.1:18081/docs/ | head -c 200
docker stop tokamak-docs-check
```


From the repository root:

```bash
pnpm install --frozen-lockfile
pnpm --filter @tokamak/docs build
pnpm --filter @tokamak/docs types:check
pnpm --filter @tokamak/docs dev
```

A production build initializes the generated MDX module on a fresh checkout; run it before the standalone type check if `.source/server.ts` has not been generated yet.

The default local introduction is `http://localhost:3000/docs/getting-started/introduction`. For a separate preview after building, use `pnpm --filter @tokamak/docs exec next start -p 33004`.

- Content is MDX in `content/docs`; `meta.json` files set navigation order. Preserve existing slugs where practical.
- MDX links and `Card` hrefs use paths such as `/getting-started/quick-start`: Next links apply the `/docs` base path. Public image URLs include `/docs/images/`.
- Tie customer language to current page labels. Trace capabilities through routes, service clients, backend permissions, handlers and persistence before changing a claim.
- Check links, anchors, metadata and examples. Build and inspect pages, sidebar, search, sharing controls and narrow layouts. Record browser observations separately from code review.
- Historical plans and ADRs describe decisions at their time. They do not override current routes, migrations or executable configuration.

Customer guides include product screenshots and responsive diagrams. See [visual maintenance and capture provenance](VISUALS.md) for the components, capture rules, screenshot sources and verification limits.

## Scope

The guides cover workspace navigation, fixed roles, invitation delivery and pending teams, team budgets, calendar-month windows, key attribution, unified usage and reviewed credit purchases. FOCUS export is deferred from the verified scope. Payment and email delivery depend on each deployment's configuration; see [the business map](../ARCHITECT.md) for observation limits.
