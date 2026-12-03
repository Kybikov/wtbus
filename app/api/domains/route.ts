import { apiFetch } from "@/lib/api-fetch"
import { publicRequestBody } from "@/lib/public-request"

async function forward(request: Request) {
  const query = new URL(request.url).searchParams
  const id = query.get("id")
  if (
    (id && !/^[a-f0-9-]{36}$/i.test(id)) ||
    (request.method === "DELETE" && !id)
  )
    return Response.json({ error: "Домен не найден." }, { status: 404 })
  let body: string | undefined
  if (request.method !== "GET") {
    try {
      body = await publicRequestBody(request, 4096)
    } catch {
      return Response.json({ error: "Некорректный запрос." }, { status: 400 })
    }
  }
  try {
    const suffix = id
      ? `/${id}${request.method === "POST" ? "/verify" : ""}`
      : ""
    const result = await apiFetch(
      `${process.env.API_INTERNAL_URL ?? "http://localhost:8080"}/api/v1/tenants/vivat-bus/domains${suffix}`,
      {
        method: request.method,
        body,
        cache: "no-store",
        headers: { "Content-Type": "application/json" },
        signal: AbortSignal.timeout(12000),
      }
    )
    return Response.json(await result.json(), {
      status: result.status,
      headers: { "Cache-Control": "private, no-store" },
    })
  } catch {
    return Response.json(
      { error: "Сервис доменов временно недоступен." },
      { status: 503 }
    )
  }
}
export const GET = forward
export const POST = forward
export const DELETE = forward
