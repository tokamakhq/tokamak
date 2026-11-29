## Summary

<!-- What does this PR change, and why? Link the issue it closes. -->

Closes #

## Area

- **Area(s) touched:** <!-- e.g. tokamak-services/core, tokamak-web, tokamak-cli, docs -->

## Test plan

<!-- Commands you actually ran and what they printed. -->

- [ ]

## Checklist

- [ ] I read [CONTRIBUTING.md](../CONTRIBUTING.md) and signed off my commits (`git commit -s`)
- [ ] Tests added or updated for behaviour changes; docs updated for user-visible changes
- [ ] No secrets, `.env` files, customer data or real payment data committed
- [ ] The three inference route families are unchanged (path, auth, body, SSE events)

### Backend (`tokamak-services/`)

- [ ] `make -C tokamak-services fmt lint test` green
- [ ] New or changed HTTP routes register via `contract.Registrar.Register(...)` with an explicit `RoutePolicy`, and gated routes have a matching entry in `services/gateway/internal/server/route_policies.go`
- [ ] Permission gates use typed constants at `platform`, `org` or `team` scope
- [ ] Handlers read `contract.AuthorizedRequest`, not raw auth headers
- [ ] A new migration uses the next free number, and a down migration that cannot restore data says so

### Frontend (`tokamak-web/`, `tokamak-admin/`)

- [ ] `tsc -b` and the package tests pass for each app touched
- [ ] Permission-based UI gates sit on top of, never instead of, backend authorization
