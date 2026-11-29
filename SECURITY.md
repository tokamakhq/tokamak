# Security policy

## Reporting a vulnerability

Please **do not open a public issue** for a security problem.

Report it privately through GitHub:
<https://github.com/tokamakhq/tokamak/security/advisories/new>
("Security" tab → "Report a vulnerability").

Include what you found, the affected component (`gateway`, `core`, `auth`,
`billing`, `tokamak-web`, `tokamak-admin`, `tokamak-cli`), the version or commit, and
steps to reproduce. Do not include real customer data, API keys or payment details.

You can expect an acknowledgement within 3 working days and a status update at least
every 14 days until the report is resolved. We credit reporters in the advisory unless
you ask us not to.

## Supported versions

Security fixes land on `main` and in the latest tagged release.

## Scope

In scope: the services, web apps and CLI in this repository, and the default
Docker Compose stack.

Out of scope: vulnerabilities in third-party providers Tokamak forwards to, findings that
need a compromised deployment host or leaked operator credentials, denial of service by
raw traffic volume, and issues in example or test fixtures that use synthetic keys.

## Handling secrets

Never commit `.env` files, provider keys, tokens or customer records. CI runs gitleaks
and Trivy on every pull request; if you find a leaked credential in history, report it as
a vulnerability so it can be rotated.
