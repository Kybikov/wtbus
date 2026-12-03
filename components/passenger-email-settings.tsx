"use client"

import { useCallback, useEffect, useRef, useState } from "react"
import {
  Mail,
  RefreshCw,
  RotateCcw,
  CheckCircle2,
  Clock3,
  CircleAlert,
} from "lucide-react"
import { toast } from "sonner"
import { Button } from "@/components/ui/button"
import { FieldSelect } from "@/components/ui/field-select"
import { sessionFetch } from "@/lib/session-navigation"

type Delivery = {
  id: string
  kind: string
  recipient: string
  status: string
  reason: string
  bookingId?: string
  attempts: number
  retryCount: number
  createdAt: string
  lastAttemptAt?: string
  deliveredAt?: string
  availableAt: string
  retryAllowed: boolean
  retryReason?: string
}
const kinds: Record<string, string> = {
  verification: "Код підтвердження",
  booking: "Бронювання",
  payment: "Отримана оплата",
  reminder: "Нагадування про рейс",
}
const statuses: Record<string, string> = {
  queued: "У черзі",
  sent: "Передано серверу",
  failed: "Помилка",
  expired: "Строк завершився",
}
const date = (value: string) =>
  new Date(value).toLocaleString("uk-UA", {
    dateStyle: "short",
    timeStyle: "short",
  })

export function PassengerEmailSettings({ disabled }: { disabled: boolean }) {
  const [items, setItems] = useState<Delivery[]>([])
  const [status, setStatus] = useState("")
  const [cursor, setCursor] = useState("")
  const [loading, setLoading] = useState(false)
  const [error, setError] = useState("")
  const [configured, setConfigured] = useState(true)
  const [retrying, setRetrying] = useState<string | null>(null)
  const active = useRef<AbortController | null>(null)
  const sentinel = useRef<HTMLDivElement>(null)
  const failedCursor = useRef("")
  const load = useCallback(
    async (before = "") => {
      active.current?.abort()
      const controller = new AbortController()
      active.current = controller
      setLoading(true)
      setError("")
      failedCursor.current = before
      try {
        const response = await sessionFetch(
          `/api/passenger-email?${new URLSearchParams({ status, before })}`,
          { signal: controller.signal, cache: "no-store" }
        )
        const payload = await response.json()
        if (!response.ok)
          throw Error(payload.error ?? "Не вдалося завантажити журнал.")
        if (controller.signal.aborted) return
        setItems((previous) =>
          before
            ? [
                ...previous,
                ...payload.items.filter(
                  (item: Delivery) =>
                    !previous.some((old) => old.id === item.id)
                ),
              ]
            : payload.items
        )
        setCursor(payload.nextCursor)
        setConfigured(payload.configured)
      } catch (failure) {
        if (!controller.signal.aborted)
          setError(
            failure instanceof Error ? failure.message : "Спробуйте ще раз."
          )
      } finally {
        if (!controller.signal.aborted) setLoading(false)
      }
    },
    [status]
  )
  useEffect(() => {
    const timer = window.setTimeout(() => void load(), 0)
    return () => {
      window.clearTimeout(timer)
      active.current?.abort()
    }
  }, [load])
  useEffect(() => {
    const target = sentinel.current
    if (!target || !cursor || loading || error) return
    const observer = new IntersectionObserver(
      (entries) => {
        if (entries[0]?.isIntersecting) void load(cursor)
      },
      { rootMargin: "160px" }
    )
    observer.observe(target)
    return () => observer.disconnect()
  }, [cursor, loading, error, load])
  async function retry(item: Delivery) {
    if (retrying || disabled || !item.retryAllowed) return
    setRetrying(item.id)
    try {
      const response = await sessionFetch("/api/passenger-email", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ id: item.id }),
      })
      const payload = await response.json()
      if (!response.ok)
        throw Error(payload.error ?? "Не вдалося повторити доставку.")
      toast.success(payload.message)
      await load()
    } catch (failure) {
      toast.error(
        failure instanceof Error ? failure.message : "Спробуйте ще раз."
      )
    } finally {
      setRetrying(null)
    }
  }
  return (
    <section
      className="mt-8 min-w-0 border-t pt-6"
      aria-label="Доставка листів пасажирам"
    >
      <header className="flex flex-wrap items-start justify-between gap-3">
        <div className="flex min-w-0 gap-3">
          <Mail className="mt-1 size-5 shrink-0 text-primary" />
          <div>
            <h3 className="font-semibold">Листи пасажирам</h3>
            <p className="mt-1 max-w-2xl text-sm text-muted-foreground">
              Коди, бронювання, оплати та нагадування. «Передано серверу»
              означає приймання поштовим сервером, а не потрапляння у вхідні.
            </p>
          </div>
        </div>
        <Button
          variant="outline"
          size="sm"
          disabled={loading}
          disabledReason="Зачекайте завершення завантаження журналу."
          onClick={() => void load()}
        >
          <RefreshCw className="size-4" />
          Оновити
        </Button>
      </header>
      <div className="my-4 max-w-xs">
        <FieldSelect
          aria-label="Стан доставки листів"
          value={status}
          onValueChange={(next) => {
            active.current?.abort()
            setItems([])
            setCursor("")
            setStatus(next)
          }}
          options={[
            { value: "", label: "Усі листи" },
            ...Object.entries(statuses).map(([value, label]) => ({
              value,
              label,
            })),
          ]}
        />
      </div>
      {!configured && (
        <p role="status" className="mb-4 text-sm text-amber-500">
          Поштова доставка платформи не налаштована. Зверніться до
          адміністратора.
        </p>
      )}
      {error && (
        <div
          role="alert"
          className="mb-4 flex flex-wrap items-center gap-3 text-sm text-destructive"
        >
          {error}
          <Button variant="outline" size="sm" onClick={() => void load(failedCursor.current)}>
            Спробувати ще раз
          </Button>
        </div>
      )}
      <div className="divide-y rounded-xl border">
        {!loading && !items.length && !error && (
          <p className="p-6 text-center text-sm text-muted-foreground">
            Листів із таким станом поки немає.
          </p>
        )}
        {items.map((item) => (
          <article
            key={item.id}
            className="grid min-w-0 gap-3 p-4 sm:grid-cols-[minmax(0,1fr)_auto]"
          >
            <div className="min-w-0">
              <div className="flex flex-wrap items-center gap-2">
                <span className="font-medium">
                  {kinds[item.kind] ?? "Лист пасажиру"}
                </span>
                <span
                  className={`inline-flex items-center gap-1 rounded-full px-2 py-0.5 text-xs ${item.status === "sent" ? "bg-emerald-500/10 text-emerald-500" : item.status === "failed" ? "bg-red-500/10 text-red-500" : "bg-muted text-muted-foreground"}`}
                >
                  {item.status === "sent" ? (
                    <CheckCircle2 className="size-3" />
                  ) : item.status === "failed" ? (
                    <CircleAlert className="size-3" />
                  ) : (
                    <Clock3 className="size-3" />
                  )}
                  {statuses[item.status]}
                </span>
              </div>
              <p className="mt-1 text-sm break-all">{item.recipient}</p>
              <p className="mt-1 text-xs text-muted-foreground">
                {date(item.createdAt)} · Спроб: {item.attempts} · Ручних
                повторів: {item.retryCount}
                {item.deliveredAt
                  ? ` · Передано: ${date(item.deliveredAt)}`
                  : ""}
              </p>
              {item.reason && (
                <p className="mt-2 text-sm text-muted-foreground">
                  {item.reason}
                </p>
              )}
              {item.status === "queued" && item.attempts > 0 && (
                <p className="mt-1 text-xs text-muted-foreground">
                  Наступна автоматична спроба: {date(item.availableAt)}
                </p>
              )}
            </div>
            <div className="flex items-center">
              <Button
                variant="outline"
                size="sm"
                disabled={disabled || !!retrying || !item.retryAllowed}
                disabledReason={
                  disabled
                    ? "Компанія доступна лише для перегляду. Поновіть доступ у адміністратора платформи."
                    : retrying
                      ? "Зачекайте завершення повторного запиту."
                      : item.retryReason
                }
                onClick={() => void retry(item)}
              >
                <RotateCcw className="size-4" />
                {retrying === item.id ? "Додаємо…" : "Повторити"}
              </Button>
            </div>
          </article>
        ))}
      </div>
      <div
        ref={sentinel}
        className="py-3 text-center text-sm text-muted-foreground"
        role="status"
      >
        {loading
          ? "Завантажуємо листи…"
          : cursor
            ? "Прокрутіть, щоб завантажити далі"
            : ""}
      </div>
    </section>
  )
}
