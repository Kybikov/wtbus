export async function publicRequestBody(
  request: Request,
  limit = 16_384
): Promise<string> {
  const origin = request.headers.get("origin")
  const host = request.headers.get("host") ?? new URL(request.url).host
  if (
    request.headers.get("sec-fetch-site") === "cross-site" ||
    (origin && new URL(origin).host !== host)
  )
    throw new Error("Недозволене джерело запиту.")
  if (!request.headers.get("content-type")?.startsWith("application/json"))
    throw new Error("Очікується JSON-запит.")
  const reader = request.body?.getReader()
  if (!reader) throw new Error("Дані відсутні.")
  const parts: Uint8Array[] = []
  let bytes = 0
  for (;;) {
    const { done, value } = await reader.read()
    if (done) break
    bytes += value.byteLength
    if (bytes > limit) {
      await reader.cancel()
      throw new Error("Завеликий запит.")
    }
    parts.push(value)
  }
  const body = Buffer.concat(parts).toString("utf8")
  JSON.parse(body)
  return body
}
