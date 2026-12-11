import { notFound, redirect } from "next/navigation"
import { publicTenantPattern } from "@/lib/public-booking"
import { passengerOrigin } from "@/lib/legacy-passenger"

// Compatibility only; the passenger landing is owned by vivat-site.
export default async function SitePage({ params, searchParams }: { params: Promise<{ slug: string }>; searchParams: Promise<Record<string, string | string[] | undefined>> }) {
  const { slug } = await params
  if (!publicTenantPattern.test(slug)) notFound()
  const origin = passengerOrigin(slug)
  if (!origin) notFound()
  const target = new URL(origin)
  for (const [key, value] of Object.entries(await searchParams)) {
    for (const item of Array.isArray(value) ? value : value === undefined ? [] : [value]) target.searchParams.append(key, item)
  }
  redirect(target.href)
}
