"use client"

import { useCallback, useEffect, useState } from "react"
import { Globe, Copy, RefreshCw, Trash2, Plus, ShieldCheck } from "lucide-react"
import { Button } from "@/components/ui/button"
import { Input } from "@/components/ui/input"
import { Badge } from "@/components/ui/badge"
import { toast } from "sonner"

type Domain = {
  id: string
  hostname: string
  status: string
  verificationToken: string
  checkedAt: string | null
  error: string
}
type State = { items: Domain[]; target: string; configured: boolean }
const labels: Record<string, string> = {
  pending_dns: "Ожидает DNS",
  pending_tls: "Подключается HTTPS",
  active: "Подключён",
}

async function readDomains() {
  const result = await fetch("/api/domains", { cache: "no-store" })
  const data = await result.json()
  if (!result.ok) throw new Error(data.error)
  const session = await fetch("/api/auth/me", { cache: "no-store" })
  return {
    data: data as State,
    readOnly: !session.ok || Boolean((await session.json()).workspaceReadOnly),
  }
}

export function WorkspaceDomains() {
  const [data, setData] = useState<State | null>(null)
  const [hostname, setHostname] = useState("")
  const [busy, setBusy] = useState(false)
  const [error, setError] = useState("")
  const [readOnly, setReadOnly] = useState(true)
  const [removing, setRemoving] = useState<string | null>(null)
  const load = useCallback(async () => {
    const result = await readDomains()
    setData(result.data)
    setReadOnly(result.readOnly)
  }, [])
  useEffect(() => {
    let active = true
    void readDomains()
      .then((result) => {
        if (active) {
          setData(result.data)
          setReadOnly(result.readOnly)
        }
      })
      .catch((e) => {
        if (active) setError(e.message)
      })
    return () => {
      active = false
    }
  }, [])
  async function mutate(method: string, id?: string) {
    setBusy(true)
    setError("")
    try {
      const result = await fetch(`/api/domains${id ? `?id=${id}` : ""}`, {
        method,
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify(id ? {} : { hostname }),
      })
      const body = await result.json()
      if (!result.ok) throw new Error(body.error)
      if (!id) setHostname("")
      setRemoving(null)
      await load()
      if (body.message) toast.info(body.message)
    } catch (e) {
      setError(e instanceof Error ? e.message : "Не удалось сохранить домен.")
    } finally {
      setBusy(false)
    }
  }
  const reason = busy
    ? "Дождитесь завершения текущей операции."
    : !data
      ? "Загружаем настройки доменов."
      : readOnly
        ? "Рабочее пространство доступно только для просмотра. Продлите доступ в разделе тарифов."
        : ""
  async function copy(value: string) {
    try {
      await navigator.clipboard.writeText(value)
      toast.success("Скопировано")
    } catch {
      toast.error("Не удалось скопировать. Выделите значение вручную.")
    }
  }
  return (
    <section className="space-y-5 p-4 sm:p-6">
      <header className="space-y-2">
        <h1 className="flex items-center gap-2 text-xl font-semibold">
          <Globe className="size-5" />
          Домен сайта
        </h1>
        <p className="max-w-2xl text-sm text-muted-foreground">
          Подключите собственный адрес для сайта пассажиров, бронирования и
          личного кабинета. Доступ сотрудников остаётся в CRM.
        </p>
      </header>
      {error && (
        <p role="alert" className="text-sm text-destructive">
          {error}
        </p>
      )}
      <form
        className="flex flex-col gap-3 sm:flex-row"
        onSubmit={(e) => {
          e.preventDefault()
          if (!reason && hostname.trim()) void mutate("POST")
        }}
      >
        <label className="min-w-0 flex-1">
          <span className="mb-2 block text-sm">Ваш домен</span>
          <Input
            value={hostname}
            onChange={(e) => setHostname(e.target.value)}
            placeholder="tickets.company.com"
            autoComplete="off"
          />
        </label>
        <Button
          className="self-end"
          type="submit"
          disabled={!!reason || !hostname.trim()}
          disabledReason={reason || "Введите домен без https:// и пути."}
        >
          <Plus className="size-4" />
          Подключить домен
        </Button>
      </form>
      {data && !data.configured && (
        <p className="rounded-xl border p-4 text-sm text-muted-foreground">
          Подключение доменов ещё не настроено на сервере. Домен можно добавить
          сейчас; адрес DNS и проверка появятся после настройки платформы.
        </p>
      )}
      {data?.items.length === 0 && (
        <div className="rounded-xl border border-dashed p-8 text-center text-muted-foreground">
          Собственные домены пока не подключены.
        </div>
      )}
      {data?.items.map((domain) => (
        <article
          key={domain.id}
          className="min-w-0 space-y-4 rounded-xl border p-4 sm:p-5"
        >
          <header className="flex flex-wrap items-center justify-between gap-3">
            <h2 className="flex min-w-0 items-center gap-2 font-semibold">
              <ShieldCheck className="size-4 shrink-0" />
              <span className="break-all">{domain.hostname}</span>
            </h2>
            <Badge variant="secondary">{labels[domain.status]}</Badge>
          </header>
          <p className="text-sm text-muted-foreground">
            Добавьте записи у регистратора домена. TXT подтверждает владение;
            CNAME направляет посетителей на сайт. DNS-прокси должен быть
            отключён.
          </p>
          <div className="space-y-3">
            {[
              {
                type: "TXT",
                name: `_vivat-verification.${domain.hostname}`,
                value: domain.verificationToken,
              },
              { type: "CNAME", name: domain.hostname, value: data.target },
            ].map((record) => (
              <div
                key={record.type}
                className="grid min-w-0 gap-2 rounded-lg bg-muted/40 p-3 sm:grid-cols-[4rem_1fr_auto]"
              >
                <strong className="text-xs">{record.type}</strong>
                <div className="min-w-0 space-y-1 text-xs">
                  <p className="break-all text-muted-foreground">
                    {record.name}
                  </p>
                  <code className="block break-all select-all">
                    {record.value || "Ожидает настройки платформы"}
                  </code>
                </div>
                <Button
                  type="button"
                  size="icon"
                  variant="ghost"
                  aria-label={`Скопировать ${record.type}`}
                  disabled={!record.value}
                  disabledReason="Адрес платформы ещё не настроен."
                  onClick={() => void copy(record.value)}
                >
                  <Copy className="size-4" />
                </Button>
              </div>
            ))}
          </div>
          {domain.error && (
            <p className="text-sm text-muted-foreground">{domain.error}</p>
          )}
          <footer className="flex flex-wrap items-center gap-2">
            <Button
              variant="secondary"
              disabled={!!reason || !data.configured}
              disabledReason={
                reason ||
                "Администратор платформы должен настроить подключение доменов."
              }
              onClick={() => void mutate("POST", domain.id)}
            >
              <RefreshCw className="size-4" />
              Проверить DNS и HTTPS
            </Button>
            <Button
              variant="ghost"
              disabled={!!reason}
              disabledReason={reason}
              onClick={() => setRemoving(domain.id)}
            >
              <Trash2 className="size-4" />
              Отключить
            </Button>
            {domain.checkedAt && (
              <span className="text-xs text-muted-foreground">
                Проверено: {new Date(domain.checkedAt).toLocaleString("ru-RU")}
              </span>
            )}
          </footer>
          {removing === domain.id && (
            <div
              role="alert"
              className="space-y-3 rounded-lg border border-destructive/30 p-3"
            >
              <p className="text-sm">
                Отключить {domain.hostname}? Сайт перестанет открываться по
                этому адресу. Бронирования и данные сохранятся.
              </p>
              <div className="flex gap-2">
                <Button
                  variant="destructive"
                  disabled={!!reason}
                  disabledReason={reason}
                  onClick={() => void mutate("DELETE", domain.id)}
                >
                  Отключить домен
                </Button>
                <Button variant="ghost" onClick={() => setRemoving(null)}>
                  Отмена
                </Button>
              </div>
            </div>
          )}
        </article>
      ))}
    </section>
  )
}
