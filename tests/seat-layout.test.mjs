import test from "node:test"
import assert from "node:assert/strict"
import {
  parseSeatMoney,
  seatLayoutError,
  seatSelectionError,
  seatSurcharge,
} from "../lib/seat-layout.ts"

const seats = [
  {
    id: "a",
    label: "1",
    row: 0,
    column: 0,
    kind: "front",
    surchargeMinor: 1500,
    status: "available",
    blocked: false,
  },
  {
    id: "b",
    label: "2",
    row: 0,
    column: 2,
    kind: "standard",
    surchargeMinor: 0,
    status: "occupied",
    blocked: false,
  },
]
test("seat checkout rejects duplicate, stale and incomplete selections", () => {
  const layout = { enabled: true, seats }
  assert.equal(seatSelectionError(layout, ["a"], 1), "")
  assert.ok(seatSelectionError(layout, ["a", "a"], 2))
  assert.ok(seatSelectionError(layout, ["b"], 1))
  assert.ok(seatSelectionError(layout, ["removed"], 1))
  assert.ok(seatSelectionError(layout, [], 1))
  assert.equal(seatSelectionError({ ...layout, enabled: false }, [], 2), "")
})
test("supplements count each selected seat once in integer minor units", () => {
  assert.equal(seatSurcharge(seats, ["a", "a"]), 1500)
  assert.equal(seatSurcharge(seats, []), 0)
})
test("money input preserves exact cents and rejects negative/fractional cents/non-finite values", () => {
  assert.equal(parseSeatMoney("15,05"), 1505)
  assert.equal(parseSeatMoney(" 0.1 "), 10)
  assert.equal(parseSeatMoney("0"), 0)
  for (const value of ["", "-1", "0.001", "NaN", "Infinity", "1e3", "1000001"])
    assert.equal(parseSeatMoney(value), null)
})
test("admin accepts exact custom geometry and rejects collisions and invalid dimensions", () => {
  const layout = { vehicleId: "v", enabled: true, currency: "EUR", seats }
  assert.equal(seatLayoutError(layout), "")
  assert.ok(seatLayoutError({ ...layout, seats: [] }))
  assert.equal(seatLayoutError({ ...layout, enabled: false, seats: [] }), "")
  assert.ok(
    seatLayoutError({
      ...layout,
      seats: [seats[0], { ...seats[1], column: 0 }],
    })
  )
  assert.ok(
    seatLayoutError({
      ...layout,
      seats: [seats[0], { ...seats[1], label: "1" }],
    })
  )
  assert.ok(seatLayoutError({ ...layout, seats: [{ ...seats[0], row: NaN }] }))
  assert.ok(seatLayoutError({ ...layout, seats: [{ ...seats[0], column: 5 }] }))
  assert.ok(seatLayoutError({ ...layout, currency: "GBP" }))
})
