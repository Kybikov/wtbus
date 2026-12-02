export type Seat = {
  id: string
  label: string
  row: number
  column: number
  kind: "standard" | "front" | "extra"
  surchargeMinor: number
}
export type PublicSeat = Seat & { status: "available" | "occupied" | "blocked" }
export type PublicSeatLayout = {
  enabled: boolean
  tripId: string
  vehicleName: string
  currency: string
  basePriceMinor: number
  availableSeats: number
  seats: PublicSeat[]
  reason?: string
}
export type VehicleSeatLayout = {
  vehicleId: string
  enabled: boolean
  currency: string
  seats: (Seat & { blocked: boolean })[]
}
export function seatSelectionError(
  layout: PublicSeatLayout,
  ids: string[],
  count: number
) {
  if (!layout.enabled) return ""
  if (new Set(ids).size !== ids.length || ids.length !== count)
    return `Оберіть ${count} місць — по одному для кожного пасажира.`
  if (
    ids.some(
      (id) =>
        !layout.seats.some(
          (seat) => seat.id === id && seat.status === "available"
        )
    )
  )
    return "Деякі місця вже зайняті. Оберіть інші місця."
  return ""
}
export function seatSurcharge(seats: Seat[], ids: string[]) {
  return seats
    .filter((seat) => ids.includes(seat.id))
    .reduce((sum, seat) => sum + seat.surchargeMinor, 0)
}
export function parseSeatMoney(value: string): number | null {
  if (!/^\d+(?:[.,]\d{1,2})?$/.test(value.trim())) return null
  const [whole, fraction = ""] = value.trim().replace(",", ".").split(".")
  const result = Number(whole) * 100 + Number(fraction.padEnd(2, "0"))
  return Number.isSafeInteger(result) && result <= 100_000_000 ? result : null
}
export function seatLayoutError(layout: VehicleSeatLayout) {
  if (!/^(UAH|EUR|PLN|USD)$/.test(layout.currency))
    return "Оберіть валюту доплат."
  if (layout.enabled && !layout.seats.length)
    return "Додайте місця перед увімкненням вибору."
  const ids = new Set<string>(),
    labels = new Set<string>(),
    positions = new Set<string>()
  for (const seat of layout.seats) {
    const position = `${seat.row}:${seat.column}`
    if (
      !seat.id ||
      ids.has(seat.id) ||
      !seat.label.trim() ||
      seat.label.length > 20 ||
      labels.has(seat.label.trim())
    )
      return "Номер кожного місця має бути унікальним (до 20 символів)."
    if (
      !Number.isInteger(seat.row) ||
      seat.row < 0 ||
      seat.row > 30 ||
      !Number.isInteger(seat.column) ||
      seat.column < 0 ||
      seat.column > 4 ||
      positions.has(position)
    )
      return "Перевірте ряд і колонку: два місця не можуть займати одну позицію."
    if (
      !Number.isSafeInteger(seat.surchargeMinor) ||
      seat.surchargeMinor < 0 ||
      seat.surchargeMinor > 100_000_000
    )
      return "Вкажіть коректну доплату за місце."
    ids.add(seat.id)
    labels.add(seat.label.trim())
    positions.add(position)
  }
  return ""
}
