import { NextRequest, NextResponse } from "next/server"
import { publicTenantPattern } from "@/lib/public-booking"
import { publicRequestBody } from "@/lib/public-request"

export const dynamic = "force-dynamic"
type Context = { params: Promise<{ slug: string; action: string }> }
async function forward(request: NextRequest, context: Context) {
  const { slug, action } = await context.params
  const allowed =
    request.method === "GET"
      ? ["me", "bookings"]
      : ["register", "login", "verify-email", "logout", "claim"]
  if (!publicTenantPattern.test(slug) || !allowed.includes(action))
    return NextResponse.json(
      { error: "Сторінку не знайдено." },
      { status: 404 }
    )
  let body: string | undefined
  if (request.method !== "GET") {
    try {
      body = await publicRequestBody(request)
    } catch {
      return NextResponse.json({ error: "Некоректний запит." }, { status: 400 })
    }
  }
  const cookieName = `vivat_passenger_${slug}`
  const cookiePath = `/api/public/${slug}/portal`
  try {
    const token = request.cookies.get(cookieName)?.value
    const response = await fetch(
      `${process.env.API_INTERNAL_URL ?? "http://localhost:8080"}/api/v1/public/${slug}/portal/${action}`,
      {
        method: request.method,
        body,
        cache: "no-store",
        signal: AbortSignal.timeout(15_000),
        headers: {
          "Content-Type": "application/json",
          Accept: "application/json",
          ...(token ? { Authorization: `Bearer ${token}` } : {}),
        },
      }
    )
    const raw = await response.text()
    let data: Record<string, unknown>
    try {
      data = JSON.parse(raw) as Record<string, unknown>
    } catch {
      data = {
        error:
          response.status < 500 && raw.length < 500
            ? raw.trim()
            : "Не вдалося виконати запит. Спробуйте ще раз.",
      }
    }
    const { token: sessionToken, ...safeData } = data
    const result = NextResponse.json(safeData, {
      status: response.status,
      headers: { "Cache-Control": "private, no-store" },
    })
    if (
      response.ok &&
      typeof sessionToken === "string" &&
      ["login", "verify-email"].includes(action)
    ) {
      const expiry = Date.parse(String(data.expiresAt ?? ""))
      result.cookies.set(cookieName, sessionToken, {
        httpOnly: true,
        secure: process.env.NODE_ENV === "production",
        sameSite: "lax",
        path: cookiePath,
        maxAge: Number.isFinite(expiry)
          ? Math.max(
              0,
              Math.min(30 * 86400, Math.floor((expiry - Date.now()) / 1000))
            )
          : 86400,
      })
    }
    if ((action === "logout" && response.ok) || response.status === 401)
      result.cookies.set(cookieName, "", {
        httpOnly: true,
        path: cookiePath,
        maxAge: 0,
      })
    return result
  } catch {
    return NextResponse.json(
      { error: "Не вдалося з’єднатися. Спробуйте ще раз." },
      { status: 503 }
    )
  }
}
export const GET = forward
export const POST = forward
