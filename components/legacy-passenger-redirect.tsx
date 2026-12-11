"use client"

import { useEffect } from "react"
import { restorePublicCheckout } from "@/lib/public-checkout-session"
import { parseBookingClaim } from "@/lib/passenger-portal"

// Compatibility only: no booking form, payment mutation or authentication transfer.
export function LegacyPassengerRedirect({ slug, destination, account = false }: { slug: string; destination: string; account?: boolean }) {
  useEffect(() => {
    const target = new URL(destination)
    target.search = window.location.search
    target.hash = window.location.hash
    try {
      if (account && !parseBookingClaim(target.hash)) {
        const saved = JSON.parse(sessionStorage.getItem(`vivat-claim:${slug}`) ?? "null")
        if (saved && saved.savedAt <= Date.now() && Date.now() - saved.savedAt < 86_400_000) {
          const claim = parseBookingClaim(new URLSearchParams({ booking: saved.bookingId, claim: saved.claimToken }).toString())
          if (claim) target.hash = new URLSearchParams({ booking: claim.bookingId, claim: claim.claimToken }).toString()
        }
      }
      if (!account) {
        const saved = restorePublicCheckout(sessionStorage.getItem(`vivat-checkout:${slug}`))
        if (saved) {
          const fragment = new URLSearchParams(target.hash.slice(1))
          fragment.set("legacyCheckout", JSON.stringify(saved))
          target.hash = fragment.toString()
        }
      }
    } catch { /* Continue with the original link if browser storage is unavailable. */ }
    window.location.replace(target.href)
  }, [slug, destination, account])
  return <main className="mx-auto flex min-h-svh max-w-lg flex-col justify-center gap-4 p-6" lang="uk">
    <h1 className="text-xl font-semibold">Переходимо на сайт бронювання</h1>
    <p>Ваші бронювання збережені. Зачекайте мить.</p>
    <a className="underline" href={destination}>Продовжити на сайті перевізника</a>
  </main>
}
