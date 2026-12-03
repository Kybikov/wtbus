# Vivat passenger and operations completion

**Goal:** Complete the seven agreed remaining workstreams with production evidence and explicit external-test boundaries.

**Architecture:** Keep backend, CRM and passenger website separate. Extend the existing PostgreSQL outbox rather than introduce another mail provider. Preserve tenant isolation, immutable financial snapshots, existing roles and subscription gates. Keep the existing Three.js renderer and licensed React Bits composition, improving staging and mobile booking access.

**Execution:** Implement in this session using the user-approved scope. A real bank transfer and external mailbox placement require the user's participation; do not fabricate these results.

## Delivery monitoring
- [x] Add migration 65 for categorical delivery failure, retry metadata and attempt timestamps.
- [x] Implement owner/developer-only company-scoped GET delivery history and explicit POST retry; never expose bodies, OTPs or SMTP secrets. Never resend accepted mail, expired OTPs or stale/cancelled booking messages.
- [x] Add settings panel with filters, delivery explanation, retry reasons and loading/error states. SMTP acceptance is labelled as sent to the mail server, never inbox delivery.
- [x] Test cross-company IDs, role restrictions, subscription read-only, simultaneous retries, expired/sent jobs and safe errors.

## Booking, Telegram, finance and SaaS verification
- [x] Run the complete backend integration suite against disposable PostgreSQL and Redis, covering booking holds, Monobank matching, cash, payroll, cancellations, route stops, invitations, domain isolation and subscription permissions.
- [ ] Live bot identity is outside this isolated run; Telegram integration tests passed without passenger chat sends.
- [x] Verify external email on user-supplied test addresses and prepare controlled bank test only if confirmed.
- [x] Record findings and fix actual regressions, retaining atomic accounting and audit events.

## Passenger mobile and 3D presentation
- [x] Inspect current hero, search and Three.js staging; consult approved reference and component sources.
- [x] Put usable route/date search within the first mobile screen; retain keyboard, touch and no-WebGL access.
- [x] Improve camera, grounding, lighting and responsive framing with reduced-motion and mobile rendering limits.
- [x] Verify desktop and 393/320 px layouts, booking empty/error states, portal, navigation and browser console. Use WebKit simulation if available; do not claim physical iPhone testing.

## Release
- [x] Run scoped lint/typecheck/tests/build, Go tests and vet.
- [x] Back up and restore PostgreSQL before production updates; apply migration on the restored copy.
- [ ] Verify final Coolify deployment SHA and health after the prepared release push.
- [ ] Remove task-created fixtures after deployment verification. Evidence and limits: ../../passenger-journey-release-2026-12-03.md.

