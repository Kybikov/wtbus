import test from "node:test"
import assert from "node:assert/strict"
import { parseBookingClaim, isPastBooking } from "../lib/passenger-portal.ts"
import { publicRequestBody } from "../lib/public-request.ts"

test("claim requires both a valid booking and an opaque receipt secret", () => {
  const booking = "33333333-3333-4333-8333-333333333333"
  assert.deepEqual(parseBookingClaim(`#booking=${booking}&claim=${"a".repeat(43)}`), { bookingId: booking, claimToken: "a".repeat(43) })
  assert.equal(parseBookingClaim(`#booking=${booking}`), null)
  assert.equal(parseBookingClaim(`#booking=other&claim=${"a".repeat(43)}`), null)
  assert.equal(parseBookingClaim(`#booking=${booking}&claim=short`), null)
})
test("history includes cancellations and finished trips but retains future bookings", () => {
  const booking = { status: "confirmed", tripStatus: "scheduled", endsAt: "2027-01-02T18:00:00Z" }
  const now = Date.parse("2026-12-02T10:00:00Z")
  assert.equal(isPastBooking(booking, now), false)
  assert.equal(isPastBooking({ ...booking, status: "cancelled" }, now), true)
  assert.equal(isPastBooking({ ...booking, tripStatus: "completed" }, now), true)
  assert.equal(isPastBooking({ ...booking, endsAt: "2026-01-02T18:00:00Z" }, now), true)
})
test("public writes reject cross-origin JSON and oversized bodies", async () => {
  const make = (headers = {}, body = '{}') => new Request("https://vivat.test/api", { method: "POST", headers: { "content-type": "application/json", ...headers }, body })
  assert.equal(await publicRequestBody(make({ origin: "https://vivat.test" })), "{}")
  await assert.rejects(publicRequestBody(make({ origin: "https://other.test" })))
  await assert.rejects(publicRequestBody(make({ "sec-fetch-site": "cross-site" })))
  await assert.rejects(publicRequestBody(make({}, '{"value":"too long"}'), 8))
  await assert.rejects(publicRequestBody(make({}, 'invalid')))
})
