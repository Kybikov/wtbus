# CRM domain migration

**Goal:** Move staff CRM to admin.vivatbus.com and retire its passenger UI without changing bookings or financial records.

**Approved design:** Keep the existing backend, database and containers. Add DNS/TLS for the new CRM host, redirect old staff page URLs with their path/query, retain old API routes for already-open tabs, and replace passenger pages with a small compatibility bridge. Transfer validated 24-hour checkout receipts in a URL fragment (never request logs), preserving claim fragments and search parameters. Staff and passenger authentication remain host-only: users sign in on the new domain. The passenger site remains responsible for checkout and accounts.

## Tasks

1. Add tested canonical-host routing and a passenger compatibility bridge in CRM. Remove unused passenger UI components; retain payment/portal API compatibility and receipt validation.
2. Add receipt-fragment import on the passenger website, strip it immediately and prioritize restored receipts over route search. Test invalid/expired receipts and existing claim links.
3. Configure DNS, Coolify domains, CRM origin and WebSocket allowlists; reserve the staff hostname against passenger custom-domain registration. Keep backend private.
4. Run unit tests, typecheck, lint and builds. Browser-check legacy receipt/claim migration using synthetic data, not production payments. Back up the database, deploy site first and CRM second, verify exact SHAs, HTTPS, redirects, auth boundaries, API/WS and record counts.
5. Document actual results and rollback: restore previous domain/env and commit if verification fails. No schema migration or real transfer is needed.

Other SaaS passenger hosts can be supplied through PUBLIC_SITE_ORIGINS (slug to HTTPS origin); unconfigured companies must not redirect to another company's site.
