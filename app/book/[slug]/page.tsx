import type { Metadata } from "next"
import { notFound } from "next/navigation"
import { LegacyPassengerRedirect } from "@/components/legacy-passenger-redirect"
import { passengerOrigin } from "@/lib/legacy-passenger"
import { publicTenantPattern } from "@/lib/public-booking"

const title = "Трансфер — Vivat Bus"
const description =
  "Знайдіть свій трансфер і забронюйте місця з оплатою при посадці."
export const metadata: Metadata = {
  title,
  description,
  openGraph: { title, description },
  twitter: { card: "summary", title, description },
}

export default async function BookingPage({
  params,
}: {
  params: Promise<{ slug: string }>
}) {
  const { slug } = await params
  if (!publicTenantPattern.test(slug)) notFound()
  const origin = passengerOrigin(slug)
  if (!origin) notFound()
  return <LegacyPassengerRedirect slug={slug} destination={`${origin}/book/${slug}`} />
}
