"use client"

import { useRef, useState, type FormEvent } from "react"
import { ArrowUpRight, CheckCircle2 } from "lucide-react"
import { Button } from "@/components/ui/button"
import { Input } from "@/components/ui/input"
import { publicBookingFetch } from "@/lib/public-booking"

export function PassengerTransferRequest({ slug }: { slug: string }) {
  const [busy, setBusy] = useState(false)
  const [done, setDone] = useState(false)
  const [error, setError] = useState("")
  const request = useRef({ fingerprint: "", id: "" })
  async function submit(event: FormEvent<HTMLFormElement>) {
    event.preventDefault()
    if (busy) return
    const form = new FormData(event.currentTarget)
    const body = {
      name: String(form.get("name")).trim(),
      phone: String(form.get("phone")).trim(),
      origin: String(form.get("origin")).trim(),
      destination: String(form.get("destination")).trim(),
      departureDate: String(form.get("departureDate")),
      passengers: Number(form.get("passengers")),
      comment: String(form.get("comment")).trim(),
    }
    const fingerprint = JSON.stringify(body)
    if (request.current.fingerprint !== fingerprint)
      request.current = { fingerprint, id: crypto.randomUUID() }
    setBusy(true)
    setError("")
    try {
      await publicBookingFetch(slug, "transfer-requests", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ ...body, requestId: request.current.id }),
        signal: AbortSignal.timeout(20_000),
      })
      setDone(true)
    } catch (failure) {
      setError(
        failure instanceof Error && failure.name === "Error"
          ? failure.message
          : "Не вдалося надіслати заявку. Перевірте з’єднання та спробуйте ще раз."
      )
    } finally {
      setBusy(false)
    }
  }
  if (done)
    return (
      <div
        role="status"
        className="space-y-5 rounded-3xl border border-current/15 p-7"
      >
        <CheckCircle2 size={36} />
        <h3 className="text-2xl font-semibold">Ваш маршрут — у нас.</h3>
        <p>
          Заявку отримано. Менеджер зв’яжеться з вами, щоб уточнити деталі та
          вартість поїздки.
        </p>
        <Button
          variant="outline"
          onClick={() => {
            setDone(false)
            request.current = { fingerprint: "", id: "" }
          }}
        >
          Інша заявка
        </Button>
      </div>
    )
  return (
    <form onSubmit={submit} className="grid min-w-0 gap-4 text-sm">
      <div className="grid gap-4 sm:grid-cols-2">
        <label className="grid min-w-0 gap-2">
          Звідки
          <Input
            name="origin"
            required
            minLength={2}
            maxLength={120}
            placeholder="Місто або адреса"
          />
        </label>
        <label className="grid min-w-0 gap-2">
          Куди
          <Input
            name="destination"
            required
            minLength={2}
            maxLength={120}
            placeholder="Місто або адреса"
          />
        </label>
      </div>
      <div className="grid gap-4 sm:grid-cols-2">
        <label className="grid min-w-0 gap-2">
          Дата поїздки
          <Input
            name="departureDate"
            type="date"
            required
            className="max-w-full min-w-0"
          />
        </label>
        <label className="grid min-w-0 gap-2">
          Пасажирів
          <Input
            name="passengers"
            type="number"
            min={1}
            max={20}
            defaultValue={1}
            required
          />
        </label>
      </div>
      <div className="grid gap-4 sm:grid-cols-2">
        <label className="grid min-w-0 gap-2">
          Ваше ім’я
          <Input
            name="name"
            autoComplete="name"
            required
            minLength={2}
            maxLength={120}
          />
        </label>
        <label className="grid min-w-0 gap-2">
          Телефон
          <Input
            name="phone"
            type="tel"
            autoComplete="tel"
            required
            minLength={8}
            maxLength={24}
            placeholder="+380…"
            pattern="\+[0-9 ()-]{7,23}"
            title="Номер із кодом країни, наприклад +380501234567"
          />
        </label>
      </div>
      <label className="grid gap-2">
        Побажання{" "}
        <textarea
          name="comment"
          maxLength={2000}
          rows={3}
          placeholder="Час, багаж, зупинки дорогою…"
          className="w-full resize-y rounded-xl border border-input bg-background/30 p-3 text-inherit"
        />
      </label>
      {error && (
        <p role="alert" className="rounded-xl bg-red-950/10 p-3 text-red-600">
          {error}
        </p>
      )}
      <Button
        type="submit"
        disabled={busy}
        disabledReason="Надсилаємо вашу заявку. Зачекайте."
        className="min-h-12 w-full justify-between"
      >
        {busy ? "Надсилаємо…" : "Обговорити мій маршрут"}
        <ArrowUpRight size={20} />
      </Button>
      <p className="text-xs opacity-70">
        Це заявка на розрахунок вартості. Оплата на цьому етапі не потрібна.
      </p>
    </form>
  )
}
