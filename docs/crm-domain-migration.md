# CRM domain migration — 11 December 2026

Canonical staff origin: https://admin.vivatbus.com. Passenger site: https://vivatbus.com.
Backend remains `http://vivat-api:8080` on the private network; port 18088 stays loopback-only.

## Compatibility

- Old staff page paths and query strings receive 308 redirects. Browser fragments survive the redirect. Staff cookies are host-only: sign in once on the new host; credentials and memberships are unchanged.
- Legacy `/book` keeps search parameters. `/book/{slug}` and `/site/{slug}/account` contain only a transition page. With JavaScript, the bridge retains a validated 24-hour checkout receipt or pending account claim from sessionStorage. Without JavaScript, a normal destination link remains available; browser storage cannot migrate without scripting.
- Checkout data crosses origins only in a fragment, is stripped immediately by the site and excludes passenger names/contact details. Payment status is checked before displaying a migrated payment receipt. Claims use the existing server-validated token flow. Authentication tokens are never transferred between hosts.
- Old `/api/public/...` payment, QR and portal endpoints remain available for existing tabs. No payment creation, seat allocation, schema, booking ID or bank reference is changed.
- Only Vivat is configured by default. Additional companies require their own HTTPS origin in `PUBLIC_SITE_ORIGINS` (JSON map); never send an unknown company to Vivat.

## Deployment

DNS A `admin.vivatbus.com` points to the existing VPS without CDN proxying. Coolify's existing CRM web service has both HTTPS domains; no new application or database is created. `CRM_CANONICAL_ORIGIN`, `CRM_LEGACY_HOSTS`, `APP_ORIGIN` and `WS_ALLOWED_ORIGINS` configure routing and browser requests. `CORS_ORIGIN` is a single canonical origin. Both staff/API hostnames are reserved against passenger custom-domain registration.

Deploy the site importer first, then CRM. Retain the old host and public API compatibility. Rollback uses the previous CRM commit and saved Coolify domain/origin configuration. A database restore is not part of this deployment because no schema or operational data is changed.

## Verification

- Unit tests cover canonical paths/query strings, unchanged API/compatibility routes, tenant destinations, expired/invalid receipts and claim retention.
- Isolated Chromium crossed two origins with a synthetic unpaid receipt, verified a mocked paid status, retained the receipt after reload and preserved an account claim. At 393 px no horizontal overflow occurred. A failed payment-status request hides the unverified receipt.
- A fresh production backup was restored into a separate temporary PostgreSQL container: schema 65 clean, 9 bookings. The temporary restore was removed.
- Run lint/typecheck/tests/build for both frontends. After deployment verify exact Coolify SHAs, HTTPS certificates, redirect chains, new login, API health, WebSocket origin acceptance and unchanged booking/payment counts. No real bank transfer is part of these checks.
