# Passenger journey release — 2026-12-03

Backend: c29983f. Passenger website: 699679e. CRM pins the backend as a submodule.

## Verified

- Complete API suite with disposable PostgreSQL/Redis: `go test ./... -count=1` and `go vet ./...` passed. Telegram integration suite also passed with its database enabled.
- Bank-statement fixture through real reconciliation: exact reference/amount, idempotent settlement, one paid email, driver payment visibility. No real transfer or production booking.
- Notification regressions reproduced against the previous implementation, then fixed: refreshed departure details, cancelled booking, reversed payment, obsolete tomorrow reminder.
- Company-scoped delivery monitoring and explicit retry with permissions, subscription gates and no message body/OTP disclosure.
- CRM: 140 tests, typecheck and production build passed; lint passed with two existing warnings.
- Site: 24 tests, typecheck, lint and production build passed. Chromium mobile booking/payment/account flow and WebKit 320/393 px layouts, reduced motion and no-WebGL fallback verified. No physical iPhone test.
- Production backup restored into isolated PostgreSQL; migration 65 applied successfully to the restored copy.

## Boundaries

Mailcow remains the sender. Independent Gmail inbox delivery was confirmed earlier by the user; this release does not claim universal inbox placement. No real bank transfer was performed. Live Telegram customer messages were not sent. SMTP acceptance is labelled separately from delivery to an inbox.

Exact Coolify deployment commits, migration state and service health are checked after release. Website browser evidence is documented in its `docs/passenger-journey-verification-2026-12-03.md`.
