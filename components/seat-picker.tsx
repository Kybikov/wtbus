"use client"

import { useState } from "react"
import { Armchair, Check, CircleGauge, X } from "lucide-react"
import { Button } from "@/components/ui/button"
import { travelMoney } from "@/lib/public-booking"
import type { PublicSeatLayout } from "@/lib/seat-layout"

export function SeatPicker({
  layout,
  selected,
  count,
  onChange,
}: {
  layout: PublicSeatLayout
  selected: string[]
  count: number
  onChange: (ids: string[]) => void
}) {
  const [perspective, setPerspective] = useState(true)
  const [notice, setNotice] = useState("")
  const columns = Math.max(3, ...layout.seats.map((seat) => seat.column + 1))
  return (
    <section
      id="seat-picker"
      tabIndex={-1}
      aria-labelledby="seat-picker-title"
      className="min-w-0 rounded-2xl border border-border p-4 sm:p-6"
    >
      <div className="flex flex-wrap items-start justify-between gap-3">
        <div>
          <h2 id="seat-picker-title" className="text-lg font-semibold">
            Ваше місце в дорозі
          </h2>
          <p className="mt-1 text-sm text-muted-foreground">
            {layout.vehicleName} · оберіть {count} місць
          </p>
        </div>
        <Button
          type="button"
          variant="outline"
          size="sm"
          aria-pressed={perspective}
          onClick={() => setPerspective(!perspective)}
        >
          {perspective ? "Вигляд зверху" : "Об’ємний вигляд"}
        </Button>
      </div>
      <div
        className="my-5 flex flex-wrap gap-x-4 gap-y-2 text-xs text-muted-foreground"
        aria-label="Позначення місць"
      >
        <span className="flex items-center gap-1">
          <Armchair className="size-4" />
          Вільне
        </span>
        <span className="flex items-center gap-1 text-primary">
          <Check className="size-4" />
          Обране
        </span>
        <span className="flex items-center gap-1">
          <X className="size-4" />
          Зайняте / недоступне
        </span>
      </div>
      <div className="mx-auto w-full max-w-[360px] px-2 py-4 [perspective:1000px]">
        <div
          className={`rounded-[2.5rem] border-2 border-border bg-muted/30 p-4 shadow-xl transition-transform duration-500 motion-reduce:transform-none motion-reduce:transition-none ${perspective ? "[transform:rotateX(18deg)] [transform-style:preserve-3d]" : ""}`}
        >
          <div className="mb-6 flex flex-wrap items-center justify-between gap-3 border-b border-border pb-5 text-xs text-muted-foreground">
            <span className="flex shrink-0 items-center gap-2">
              <CircleGauge className="size-6 shrink-0" />
              Водій
            </span>
            <span>Передня частина</span>
          </div>
          <div
            className="grid gap-x-2 gap-y-4"
            style={{ gridTemplateColumns: `repeat(${columns},minmax(0,1fr))` }}
          >
            {[...layout.seats]
              .sort((a, b) => a.row - b.row || a.column - b.column)
              .map((seat) => {
                const active = selected.includes(seat.id)
                const unavailable = seat.status !== "available"
                const reason =
                  seat.status === "occupied"
                    ? "Місце вже заброньовано"
                    : "Місце недоступне для бронювання"
                return (
                  <button
                    key={seat.id}
                    type="button"
                    aria-pressed={active}
                    aria-disabled={unavailable}
                    data-disabled-reason={unavailable ? reason : undefined}
                    aria-label={`Місце ${seat.label}${seat.kind === "front" ? ", біля водія" : seat.kind === "extra" ? ", додатковий комфорт" : ""}, ${unavailable ? reason : active ? "обране" : "вільне"}${seat.surchargeMinor ? `, доплата ${travelMoney(seat.surchargeMinor, layout.currency)}` : ", без доплати"}`}
                    title={
                      unavailable
                        ? reason
                        : seat.surchargeMinor
                          ? `Доплата ${travelMoney(seat.surchargeMinor, layout.currency)}`
                          : "Без доплати"
                    }
                    style={{
                      gridColumn: seat.column + 1,
                      gridRow: seat.row + 1,
                    }}
                    className={`relative flex min-h-14 min-w-0 flex-col items-center justify-center rounded-t-xl rounded-b-lg border-2 px-0.5 py-1 text-sm font-bold shadow-[0_4px_0_0_var(--border)] outline-offset-4 focus-visible:outline-2 focus-visible:outline-primary ${active ? "border-primary bg-primary text-primary-foreground" : unavailable ? "border-border bg-muted text-muted-foreground" : "border-border bg-background text-foreground hover:border-primary"}`}
                    onClick={() => {
                      if (unavailable) {
                        setNotice(reason)
                        return
                      }
                      if (active) {
                        onChange(selected.filter((id) => id !== seat.id))
                        setNotice("")
                        return
                      }
                      if (selected.length >= count) {
                        setNotice(
                          `Ви вже обрали ${count} місць. Зніміть вибір, щоб замінити місце.`
                        )
                        return
                      }
                      onChange([...selected, seat.id])
                      setNotice("")
                    }}
                  >
                    <span className="flex items-center gap-0.5">
                      {unavailable ? (
                        <X className="size-3" />
                      ) : active ? (
                        <Check className="size-3" />
                      ) : null}
                      {seat.label}
                    </span>
                    {seat.surchargeMinor > 0 && (
                      <span className="text-[9px] leading-tight font-medium">
                        +{travelMoney(seat.surchargeMinor, layout.currency)}
                      </span>
                    )}
                  </button>
                )
              })}
          </div>
        </div>
      </div>
      <p role="status" className="mt-4 text-sm">
        {notice ||
          `Обрано ${selected.length} із ${count}. Місця закріплюються після підтвердження бронювання.`}
      </p>
    </section>
  )
}
