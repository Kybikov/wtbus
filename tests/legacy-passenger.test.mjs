import test from "node:test"
import assert from "node:assert/strict"
import { canonicalStaffURL, passengerOrigin } from "../lib/legacy-passenger.ts"

test("old staff links preserve path and query on canonical CRM", () => {
  assert.equal(canonicalStaffURL(new URL("https://vivat.wtmelon.store/trips/123?tab=payments"), "https://admin.vivatbus.com", "vivat.wtmelon.store"), "https://admin.vivatbus.com/trips/123?tab=payments")
  assert.equal(canonicalStaffURL(new URL("https://admin.vivatbus.com/login"), "https://admin.vivatbus.com", "vivat.wtmelon.store"), null)
  assert.equal(canonicalStaffURL(new URL("https://unknown.example/login"), "https://admin.vivatbus.com", "vivat.wtmelon.store"), null)
})
test("compatibility pages and APIs stay on their original host", () => {
  for (const path of ["/book/vivat-bus", "/site/vivat-bus/account", "/api/public/vivat-bus/payments/123", "/_next/static/a.js"])
    assert.equal(canonicalStaffURL(new URL(`https://vivat.wtmelon.store${path}`), "https://admin.vivatbus.com", "vivat.wtmelon.store"), null)
})
test("passenger targets are configured HTTPS company origins, never another tenant fallback", () => {
  assert.equal(passengerOrigin("vivat-bus", {}), "https://vivatbus.com")
  assert.equal(passengerOrigin("other", {}), null)
  assert.equal(passengerOrigin("other", { PUBLIC_SITE_ORIGINS: '{"other":"https://other.example"}' }), "https://other.example")
  for (const origin of ["javascript:alert(1)", "https://user:pass@bad.example", "https://bad.example/path", "https://bad.example?x=1"])
    assert.equal(passengerOrigin("vivat-bus", { PUBLIC_SITE_ORIGIN: origin }), null)
})
