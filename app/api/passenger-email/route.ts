import { NextRequest, NextResponse } from "next/server"
import { apiFetch } from "@/lib/api-fetch"

export const dynamic = "force-dynamic"
const endpoint = `${process.env.API_INTERNAL_URL ?? "http://localhost:8080"}/api/v1/tenants/vivat-bus/passenger-email`

async function forward(url: string, method: "GET" | "POST") {
  try {
    const response = await apiFetch(url, {
      method,
      cache: "no-store",
      signal: AbortSignal.timeout(10_000),
    })
    return NextResponse.json(await response.json(), {
      status: response.status,
      headers: { "Cache-Control": "private, no-store" },
    })
  } catch {
    return NextResponse.json(
      { error: "Журнал доставки тимчасово недоступний. Спробуйте ще раз." },
      { status: 503 }
    )
  }
}
export function GET(request: NextRequest) {
  const query = new URLSearchParams()
  for (const key of ["before", "status"]) {
    const value = request.nextUrl.searchParams.get(key)
    if (value) query.set(key, value)
  }
  return forward(`${endpoint}?${query}`, "GET")
}
export async function POST(request: NextRequest) {
  const origin = request.headers.get("origin")
  if (
    request.headers.get("sec-fetch-site") === "cross-site" ||
    (origin &&
      !(process.env.APP_ORIGIN ?? request.nextUrl.origin)
        .split(",")
        .map((s) => s.trim())
        .includes(origin))
  ) {
    return NextResponse.json(
      { error: "Недопустиме джерело запиту." },
      { status: 403 }
    )
  }
  if (!request.headers.get("content-type")?.includes("application/json"))
    return NextResponse.json({ error: "Очікується JSON." }, { status: 415 })
  const text = await request.text()
  if (text.length > 256)
    return NextResponse.json({ error: "Запит завеликий." }, { status: 413 })
  let id: unknown
  try {
    id = JSON.parse(text).id
  } catch {
    return NextResponse.json({ error: "Некоректний запит." }, { status: 400 })
  }
  if (
    typeof id !== "string" ||
    !/^[0-9a-f]{8}-(?:[0-9a-f]{4}-){3}[0-9a-f]{12}$/i.test(id)
  )
    return NextResponse.json(
      { error: "Некоректний ідентифікатор листа." },
      { status: 400 }
    )
  return forward(`${endpoint}/${id}/retry`, "POST")
}
