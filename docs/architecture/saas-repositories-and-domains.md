# SaaS architecture review and extraction — 2026-12-03

## Repository ownership

| Repository | Responsibility |
| --- | --- |
| Kybikov/wtbus | Staff CRM, developer `/admin`, server-side staff cookie bridge and current stack composition |
| Kybikov/wtbus-backend | Go API, Telegram, authoritative business rules, PostgreSQL migrations, domain reconciliation |
| Kybikov/vivat-site | Passenger website, checkout, account and public cookie bridge |

Backend Git history was extracted using `git subtree split --prefix=backend`. The CRM
references it as a pinned private Git submodule; there is no second editable backend copy.
Clone with `git clone --recurse-submodules`, or run `git submodule update --init --recursive`.
Backend changes are committed and tested in their own repository, then the CRM pin is
advanced deliberately. Production builds API and bot from that pin and applies its migrations
before starting the API. Existing databases and networks are retained. The modular backend
is not split into artificial microservices: transactions for seats/payments remain local.

The passenger UI is owned only by the standalone site. Since the December 11 migration,
CRM `/book/{slug}` and `/site/{slug}/account` are small compatibility bridges, not copies
of checkout or the portal. They preserve query/claim parameters and validated browser
receipts; the site verifies migrated payment status before displaying the receipt.
Legacy public API routes remain compatible with already-open tabs and bank returns.
Staff pages on `vivat.wtmelon.store` redirect to `admin.vivatbus.com`; the API remains private.
See [domain migration](../crm-domain-migration.md) for deployment and verification.

## Findings addressed

- Backend embedded in CRM: separate repository, pinned dependency and backend CI.
- Custom domains absent: unique per-company registry, TXT ownership, CNAME/A routing,
  HTTPS validation, exact-host routing and automatic reconciliation.
- Site assumed Vivat even for other hosts: explicit platform-host configuration, verified
  domain resolution, host/slug checks in both Next proxy and each public API handler.
- Canonical metadata, sitemap, login and registration hardcoded to Vivat: resolve the
  current company; other companies receive a neutral booking interface, not Vivat's
  bespoke marketing/fleet claims. Public and staff cookies remain independent and host-only.
- Failed staff tenant lookup silently retained the demo path: fail closed instead.
- Telegram workers only started for configured installation bindings: automatically discover
  saved company bots, replace changed credentials and stop removed bindings. A unique index
  and supervisor checks prevent sharing one bot across companies.
- Domain operator actions retain a dedicated audit log, even after a binding is removed.

## Boundaries reviewed

API membership checks compare requested company slug with the authenticated session.
Platform administrator access remains distinct from a tenant developer role. Workspace
subscription expiry blocks business mutations server-side; read access remains. Passenger
accounts and claims are tenant-scoped and do not attach bookings merely by matching email.
Booking totals and seats are validated transactionally by the backend, not by either UI.
The database still uses shared tables with tenant_id and application authorization rather
than PostgreSQL RLS. This is not a claim that every SQL statement has been formally audited.
The integration suite remains the regression gate for cross-tenant record ownership,
financial operations, invitations, seat allocation, platform billing and passenger claims.

## Deployment

Coolify's CRM application must use the existing private GitHub App with access to all
three repositories and `is_git_submodules_enabled=true`. The manual GitHub Actions fallback
needs a read-only BACKEND_READ_TOKEN for the private submodule. Do not copy a personal
credential into `.gitmodules`, image build args or a container image.

Run backend migrations 62 and 63, retaining 61 and all earlier versions. Back up and restore
before release. The domain control API is mapped only to host loopback 18088 for the
root-owned reconciler. API and database remain unavailable to public ingress.
The website's unique proxy-network alias is `vivat-passenger`; only its public HTTP service
receives custom hostname traffic. Settings display exact DNS requirements and actual status.

Domains currently cover passenger websites, not custom CRM login or SSO. A real customer
must control DNS before activation can be tested end to end; a saved hostname alone is not
reported as connected. Direct DNS is supported; external CDN proxying is deliberately not
silently treated as configured. DNS propagation and certificate issuance can take time.

## Reference patterns

The implementation follows domain-to-tenant resolution, ownership verification and separate
TLS lifecycle documented by [Vercel for Platforms](https://vercel.com/for/platforms) and
[Cloudflare for SaaS](https://developers.cloudflare.com/cloudflare-for-platforms/cloudflare-for-saas/domain-support/hostname-validation/).
It uses the existing Coolify/Traefik ingress rather than migrating hosting providers.

## Verification

New tests cover hostname normalization/injection, ownership plus routing, unknown-host
failure, cross-company paths including public API/portal, domain ownership/deletion,
subscription restrictions, credential uniqueness and ingress config generation.
A browser session against a disposable schema verified owner login, domain creation,
missing-TXT feedback, disconnect confirmation and persistence after reload. Layout checks
at 320, 393 and 1440 pixels found no horizontal overflow. The local fixture's WebSocket
origin warning comes from its test port and is separate from the domain UI flow.

No production customer records were created or deleted for testing. A full production dump
was restored into a separate verification database; migrations 62 and 63 applied to that
restored copy successfully, with no duplicate bot credentials found.
