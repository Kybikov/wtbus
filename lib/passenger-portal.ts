export type PassengerIdentity = { id: string; email: string; name: string }
export type PassengerBooking = {
  id: string
  recordNumber: string
  status: string
  tripStatus: string
  origin: string
  destination: string
  startsAt: string
  endsAt: string
  pickup: string
  dropoff: string
  timezone: string
  seats: number
  seatLabels: string[]
  priceMinor: number
  currency: string
  paidMinor: number
  outstandingMinor: number
  passengers: { firstName: string; lastName: string; birthDate?: string }[]
  paymentMethod: string
}
export type BookingClaim = { bookingId: string; claimToken: string }
export function parseBookingClaim(fragment: string): BookingClaim | null {
  const params = new URLSearchParams(fragment.replace(/^#/, ""))
  const bookingId = params.get("booking"),
    claimToken = params.get("claim")
  return bookingId &&
    /^[a-f0-9]{8}(?:-[a-f0-9]{4}){3}-[a-f0-9]{12}$/i.test(bookingId) &&
    claimToken &&
    /^[A-Za-z0-9_-]{43,128}$/.test(claimToken)
    ? { bookingId, claimToken }
    : null
}
export function isPastBooking(booking: PassengerBooking, now = Date.now()) {
  return (
    ["cancelled", "expired"].includes(booking.status) ||
    ["completed", "cancelled"].includes(booking.tripStatus) ||
    Date.parse(booking.endsAt) < now
  )
}
export const bookingStateLabels: Record<string, string> = {
  created: "Створено",
  pending: "Очікує підтвердження",
  awaiting_payment: "Очікує оплати",
  cash_on_boarding: "Бронювання підтверджено",
  confirmed: "Підтверджено",
  paid: "Оплачено",
  cancelled: "Скасовано",
  expired: "Термін бронювання минув",
  completed: "Завершено",
  checked_in: "Посадку підтверджено",
}
export async function portalFetch<T>(
  slug: string,
  action: string,
  body?: unknown
): Promise<T> {
  const response = await fetch(
    `/api/public/${encodeURIComponent(slug)}/portal/${action}`,
    {
      method: body === undefined ? "GET" : "POST",
      cache: "no-store",
      credentials: "same-origin",
      headers: body === undefined ? {} : { "Content-Type": "application/json" },
      ...(body === undefined ? {} : { body: JSON.stringify(body) }),
      signal: AbortSignal.timeout(15_000),
    }
  )
  const data = await response.json()
  if (!response.ok)
    throw Object.assign(new Error(data.error || "Не вдалося виконати запит."), {
      status: response.status,
    })
  return data as T
}
