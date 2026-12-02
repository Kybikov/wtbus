import { NextRequest, NextResponse } from "next/server"
import { apiFetch } from "@/lib/api-fetch"
import { publicRequestBody } from "@/lib/public-request"

export const dynamic = "force-dynamic"
async function forward(request: NextRequest) {
  const id = request.nextUrl.searchParams.get("vehicleId")
  if (!id || !/^[a-f0-9]{8}(?:-[a-f0-9]{4}){3}-[a-f0-9]{12}$/i.test(id))
    return NextResponse.json({ error: "Выберите автомобиль." }, { status: 400 })
  let body: string | undefined
  if (request.method !== "GET") {
    try {
      body = await publicRequestBody(request, 32_768)
    } catch {
      return NextResponse.json(
        { error: "Некорректный запрос." },
        { status: 400 }
      )
    }
  }
  try {
    const response = await apiFetch(
      `${process.env.API_INTERNAL_URL ?? "http://localhost:8080"}/api/v1/tenants/vivat-bus/seat-layouts?vehicleId=${id}`,
      {
        method: request.method,
        body,
        headers: { "Content-Type": "application/json" },
        cache: "no-store",
      }
    )
    const raw = await response.text()
    let data: unknown
    try {
      data = JSON.parse(raw)
    } catch {
      data = {
        error:
          response.status < 500 && raw.length < 500
            ? raw.trim()
            : "Не удалось сохранить схему мест. Повторите попытку.",
      }
    }
    return NextResponse.json(data, {
      status: response.status,
      headers: { "Cache-Control": "no-store" },
    })
  } catch {
    return NextResponse.json(
      { error: "Не удалось загрузить схему мест." },
      { status: 503 }
    )
  }
}
export const GET = forward
export const PUT = forward
