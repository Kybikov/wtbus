import type { Metadata } from "next"
import { notFound } from "next/navigation"
import { PassengerPortal } from "@/components/passenger-portal"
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
  return <PassengerPortal slug={slug} />
}
