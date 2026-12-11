import type { Metadata } from "next"
import { notFound } from "next/navigation"
import { LegacyPassengerRedirect } from "@/components/legacy-passenger-redirect"
import { passengerOrigin } from "@/lib/legacy-passenger"
import { publicTenantPattern } from "@/lib/public-booking"

export const metadata: Metadata = {
  title: "Мої поїздки — Vivatbus",
  description: "Ваші бронювання, пасажири та історія поїздок.",
  robots: { index: false, follow: false },
}
export default async function AccountPage({
  params,
}: {
  params: Promise<{ slug: string }>
}) {
  const { slug } = await params
  if (!publicTenantPattern.test(slug)) notFound()
  const origin = passengerOrigin(slug)
  if (!origin) notFound()
  return <LegacyPassengerRedirect slug={slug} destination={`${origin}/account`} account />
}
