# Vivat passenger website — implementation contract

## Requested
Distinctive fast cinematic 3D landing with Volkswagen Crafter / Mercedes Sprinter presentation, regular trip booking first, individual transfer enquiry, personal passenger account/history, actual selectable seats with surcharges and occupied state, administrative configuration. Brand black/gold. No driving game. Preserve existing operations.

## Implemented public interfaces
Public base `/api/v1/public/{slug}`; Next proxy `/api/public/{slug}`.
- GET `seats?tripId=UUID&origin=City&destination=City` returns `{enabled:boolean, tripId, vehicleName, currency, basePriceMinor, availableSeats, seats:[{id,label,row,column,kind:'standard'|'front'|'extra',surchargeMinor,status:'available'|'occupied'|'blocked'}]}`. No passenger information public. Enabled only for configured real layout; otherwise existing quantity booking.
- POST bookings retains existing payload; optional `seatIds:string[]`, `expectedTotalMinor:number`. Selection count equals passengers. Server authoritative pricing/availability, transaction locks, 409 conflicts. New confirmation has optional `seatLabels:string[]`, `seatSurchargeMinor:number`, `claimToken:string` for claiming owned booking.
- Staff GET/PUT `/api/v1/tenants/{slug}/seat-layouts?vehicleId=UUID` returns `{vehicleId,enabled,seats:[{id,label,row,column,kind,surchargeMinor,blocked:boolean}],currency}`. Root Next proxy `/api/seat-layouts`. Editor exported `SeatLayoutEditor({vehicleId})`, integrated by root in vehicle detail. Existing-record changes serialized autosave.
- Customer endpoints `/portal/register`, `/portal/login`, `/portal/logout`, `/portal/me`, `/portal/bookings`, `/portal/claim`; root implements Next httpOnly cookie bridge. Registration/login email+password with bounded hashing and rate limits. Account does NOT acquire bookings by email/phone equality. Claim via booking ID + unguessable issued claimToken. Booking list returns only explicitly owned records, no co-passenger unrelated trips.
- POST `transfer-requests` with `{name,phone,origin,destination,departureDate,passengers,comment,requestId}` creates existing individual-request staff record, idempotent and rate limited. No fabricated quote/payment promise.

## Public routes
`/site/[slug]` marketing; `/site/[slug]/account` passenger account; `/book/[slug]` existing checkout. Root staff `/` unchanged. Slug tenant isolation retained. Landing consumes existing catalog routes and forwards search using query params.

## Direction contract
THESIS: a cinematic minibus travel brand with immediate functional search, inspired by Bruno Simon's craft, not gameplay.
OWN-WORLD: black/gold identity, oversized VIVAT lettering, real-time van scene on a restrained warm road stage, generous bright information sections, readable Ukrainian controls.
STORY: choose a route, meet the fleet, understand seating, book, return to personal trip history.
FIRST VIEWPORT: navigation, dominant van overlapping large wordmark, short headline, accessible route/date/passenger form. Model does not block text or form.
FORM: seed: none (pinned), user requested optimized 3D landing with Crafter/Sprinter and existing regular-booking direction.
FINISH: unreviewed and undocumented is unfinished; this build ends with the finish review, the verdict, DESIGN.md, and every shipping raster carrying its provenance.

## Delivery log — 2026-12-02

- Implemented the Ukrainian marketing page, original interactive van scene, real catalog search, fleet presentation, seating explanation, private-transfer enquiry and passenger account links.
- Added configurable seat geometry, labels, blocked positions and supplements in vehicle details. Existing-field edits use the serialized blur/choice autosave queue. There is no assumed factory seating arrangement.
- Added real trip-seat inventory, database uniqueness and booking transaction protection, selected-seat pricing, conflict refresh and receipt seat labels. Trips without enabled layouts retain quantity booking. Existing admin/Telegram bookings allocate seats through the same database invariant.
- Added separate passenger credentials and sessions, explicit receipt-secret claims, upcoming/history views, actual payment balances and printing. No booking access is inferred from matching a name, phone or email. Tokens stay in an HttpOnly cookie; claim secrets enter via a fragment and are removed from the address immediately.
- Transfer submissions create the existing individual-request record, with idempotent retry, validation and rate limits. Birth date is optional at enquiry stage rather than fabricated.
- Public routes and assets bypass staff-only session/preferences requests. Staff administration remains at `/`.
- Updated Next.js and its ESLint package from 16.4.3 to 16.4.6 after the production build identified affected dependencies; updated transitive cross-spawn to its compatible fixed version. Remaining npm audit findings concern pre-existing tooling dependencies and are not represented as a clean audit.

## Verification

TypeScript, 140 frontend tests and scoped ESLint passed. Production build passed on Next.js 16.4.6. Full `go test ./...` passed against disposable PostgreSQL; final seat/portal regression rerun passed in 5.153 seconds. `go vet ./...` passed. Integration suites exercise concurrency, legacy booking allocation, pricing, ownership, tenant boundaries and migration roundtrip. The existing app-shell lint warning about useMemo dependencies is unchanged.

Browser verification used a disposable PostgreSQL schema and local API, never production records:

1. Mobile landing → real Київ–Варшава route/date search → available trip.
2. Seat 1 with €20 supplement, €100 fare → confirmed booking BK-00001 at €120.
3. Passenger registration → explicit booking claim → upcoming card with seat 1, paid €0, outstanding €120.
4. Transfer request submitted in the browser and independently found through the staff request API.
5. Vehicle seat-2 supplement changed to €5 by blur autosave; reload retained €5.
6. Desktop hero and narrow mobile landing, search, checkout and portal inspected; no page-level horizontal overflow in the narrow landing. Fixed the cramped cabin header found during review.
7. After merging upstream, refreshed the disposable API/schema and verified Люблін–Варшава search at €40, the intermediate boarding stop and selected front-seat supplement of €20, showing a €60 checkout total.

## Upstream integration — 2026-12-02

Merged the new intermediate-stop/segment-fare and platform-account changes before delivery. Seat availability and pricing use the selected origin/destination; changing the segment resets the picker. Allocations use non-overlapping journey intervals: the same seat may be booked on consecutive legs, but overlapping legs conflict. Existing admin/Telegram allocations follow the same rule. Passenger history and restored receipts retain the actual boarding/dropoff segment. Tests cover consecutive-leg reuse, overlapping rejection, segment fare plus seat supplement, scoped cancellation and actual passenger boarding times.

The initial migration number 57 was moved to 61 to preserve upstream migrations 57–60. This branch had not been deployed before renumbering.

## Deployment and configuration

Deploy backend migration **000061** (after upstream migrations 57–60) before publishing the new frontend. Existing API/Redis/PostgreSQL configuration remains in use; the frontend uses `API_INTERNAL_URL`. Redis is required for public account/enquiry rate limiting. No production migration or deployment was performed during this implementation.

Public landing: `/site/vivat-bus`; booking: `/book/vivat-bus`; passenger cabinet: `/site/vivat-bus/account`. Point a public marketing domain or navigation to the landing without replacing the staff home route.

The staff navigation now exposes **Сайт перевозчика**, linking to the current tenant's landing. For repeatable local browser QA, the opt-in `TestPassengerSiteBrowserFixture` uses `NOTIFICATION_TEST_DATABASE_URL`, `PASSENGER_SITE_BROWSER_QA=1` and optional `PASSENGER_SITE_FIXTURE_FILE`; it creates an isolated schema and a local-only API on port 18081 for up to 60 minutes. Never point test variables at a production database or commit the generated session file.

For each real vehicle, configure the actual converted cabin, currency and supplements in **Автопарк → vehicle → Схема пассажирских мест**. Layout/seat prices are snapshotted for trips with reservations; later vehicle edits do not silently move passengers. Currency must match the trip. Vehicle/capacity changes with allocated seats are protected; an operator must resolve existing reservations first.

## Explicit boundaries

The hero is a stylized original illustration, not a photoreal manufacturer model. The cabin selector is an accessible projected 3D/2D seat map, not a walk-through interior. Search works independently of WebGL. Performance measures are implementation controls; device-specific frame-rate or Core Web Vitals claims require deployed-device measurements.

Accounts currently support registration, login/logout, receipt claiming and history. Email verification, self-service password recovery, account deletion and self-service refund/change flows are not introduced by this release. Guest booking remains supported. Existing bookings made before claim tokens existed are not automatically attached to accounts.

Rollback refuses to drop the new tables after passenger-site data exists. Export/migrate those records before attempting a downgrade; do not bypass the guard.
