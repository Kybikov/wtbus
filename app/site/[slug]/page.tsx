import { notFound, redirect } from "next/navigation"
import { publicTenantPattern } from "@/lib/public-booking"

// Compatibility only; the passenger landing is owned by vivat-site.
export default async function SitePage({ params }: { params: Promise<{ slug: string }> }) {
  const { slug } = await params
  if (!publicTenantPattern.test(slug)) notFound()
  if (slug === "vivat-bus") redirect(process.env.PUBLIC_SITE_ORIGIN ?? "https://vivatbus.com")
  redirect(`/book/${slug}`)
}
