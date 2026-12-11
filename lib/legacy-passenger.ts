export function passengerOrigin(slug: string, env = process.env): string | null {
  try {
    const configured = JSON.parse(env.PUBLIC_SITE_ORIGINS || "{}") as Record<string, string>
    const value = configured[slug] ?? (slug === "vivat-bus" ? env.PUBLIC_SITE_ORIGIN ?? "https://vivatbus.com" : null)
    if (!value) return null
    const url = new URL(value)
    if (url.protocol !== "https:" || url.username || url.password || url.pathname !== "/" || url.search || url.hash) return null
    return url.origin
  } catch { return null }
}

export function canonicalStaffURL(url: URL, canonical: string | undefined, legacyHosts: string): string | null {
  if (!canonical || !legacyHosts.split(",").map(h => h.trim()).includes(url.hostname)) return null
  if (/^\/(?:api|_next|book|site|vivat|brand)(?:\/|$)/.test(url.pathname)) return null
  const target = new URL(canonical)
  if (target.protocol !== "https:" || target.origin === url.origin) return null
  target.pathname = url.pathname
  target.search = url.search
  return target.href
}
