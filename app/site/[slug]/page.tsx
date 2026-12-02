import type { Metadata } from "next"
import { notFound } from "next/navigation"
import { VivatLanding } from "@/components/vivat-landing"
import { publicTenantPattern } from "@/lib/public-booking"

export const metadata: Metadata = {
  title: "Vivatbus — наступна зупинка ваша",
  description:
    "Знайдіть регулярний рейс Vivatbus, перевірте вільні місця та забронюйте подорож. Volkswagen Crafter, Mercedes-Benz Sprinter, індивідуальні трансфери й особистий кабінет.",
  openGraph: {
    title: "Vivatbus — наступна зупинка ваша",
    description:
      "Регулярні рейси та індивідуальні трансфери. Знайдіть свою наступну подорож.",
    locale: "uk_UA",
    type: "website",
  },
}

export default async function VivatSitePage({
  params,
}: {
  params: Promise<{ slug: string }>
}) {
  const { slug } = await params
  if (!publicTenantPattern.test(slug)) notFound()
  return <VivatLanding slug={slug} />
}
