"use client"

import { useEffect, useRef, useState } from "react"
import { Plus, Trash2 } from "lucide-react"
import { Button } from "@/components/ui/button"
import { Input } from "@/components/ui/input"
import { FieldSelect } from "@/components/ui/field-select"
import { useFieldAutosave } from "@/components/use-field-autosave"
import {
  parseSeatMoney,
  seatLayoutError,
  type VehicleSeatLayout,
} from "@/lib/seat-layout"

export function SeatLayoutEditor({
  vehicleId,
  capacity,
}: {
  vehicleId: string
  capacity: number
}) {
  const limit = Math.min(capacity || 120, 120)
  const [layout, setLayout] = useState<VehicleSeatLayout | null>(null)
  const [error, setError] = useState("")
  const [loading, setLoading] = useState(true)
  const [reload, setReload] = useState(0)
  const [pending, setPending] = useState(0)
  const draft = useRef<VehicleSeatLayout | null>(null)
  const autosave = useFieldAutosave<VehicleSeatLayout>(async (next) => {
    setPending((count) => count + 1)
    try {
      const response = await fetch(
        `/api/seat-layouts?vehicleId=${encodeURIComponent(vehicleId)}`,
        {
          method: "PUT",
          headers: { "Content-Type": "application/json" },
          body: JSON.stringify(next),
        }
      )
      const result = await response.json()
      if (!response.ok)
        throw new Error(result.error || "Не вдалося зберегти схему місць.")
      setError("")
      return next
    } catch (failure) {
      setError(
        failure instanceof Error
          ? failure.message
          : "Не вдалося зберегти схему місць."
      )
      throw failure
    } finally {
      setPending((count) => count - 1)
    }
  })
  useEffect(() => {
    let active = true
    fetch(`/api/seat-layouts?vehicleId=${encodeURIComponent(vehicleId)}`, {
      cache: "no-store",
    })
      .then(async (response) => {
        const data = await response.json()
        if (!response.ok)
          throw new Error(data.error || "Не вдалося завантажити схему місць.")
        return data.item ?? data
      })
      .then((value: VehicleSeatLayout) => {
        if (active) {
          draft.current = value
          setLayout(value)
          autosave.initialize(value)
          setError("")
        }
      })
      .catch((failure) => {
        if (active)
          setError(
            failure instanceof Error
              ? failure.message
              : "Не вдалося завантажити схему місць."
          )
      })
      .finally(() => {
        if (active) setLoading(false)
      })
    return () => {
      active = false
    }
  }, [vehicleId, reload, autosave])
  function update(next: VehicleSeatLayout, commit = false) {
    draft.current = next
    setLayout(next)
    if (commit) persist(next)
  }
  function persist(next = draft.current) {
    if (!next) return
    const invalid = seatLayoutError(next)
    if (invalid) {
      setError(invalid)
      return
    }
    void autosave.commit(next)
  }
  if (loading)
    return (
      <p role="status" className="p-4 text-sm text-muted-foreground">
        Завантажуємо схему місць…
      </p>
    )
  if (!layout)
    return (
      <div className="p-4">
        <p role="alert">{error}</p>
        <Button
          variant="outline"
          onClick={() => {
            setLoading(true)
            setReload((value) => value + 1)
          }}
        >
          Повторити
        </Button>
      </div>
    )
  const seatChange = (
    id: string,
    patch: Partial<VehicleSeatLayout["seats"][number]>,
    commit = false
  ) =>
    update(
      {
        ...draft.current!,
        seats: draft.current!.seats.map((seat) =>
          seat.id === id ? { ...seat, ...patch } : seat
        ),
      },
      commit
    )
  return (
    <section
      className="min-w-0 space-y-4 border-t border-border pt-5"
      aria-label="Схема місць автомобіля"
    >
      <div>
        <h3 className="font-semibold">Місця та доплати</h3>
        <p className="mt-1 text-sm text-muted-foreground">
          Вкажіть фактичне розташування сидінь. Колонки зліва направо, ряди від
          водія. Порожні позиції залишаються проходом. Зміни застосовуються до
          рейсів, де місця ще не закріплені.
        </p>
      </div>
      {!layout.seats.length && (
        <div className="space-y-2">
          <p className="text-sm">
            Шаблон салону · 2 + 1, останній ряд на 4 місця
          </p>
          <p className="text-xs text-muted-foreground">
            Звірте номери, прохід і місце біля водія з вашим авто. Вибір для
            пасажирів вмикається окремо.
          </p>
          <div className="flex flex-wrap gap-2">
            {(["Mercedes-Benz Sprinter", "Volkswagen Crafter"] as const).map(
              (model, index) => {
                const count = index ? 20 : 17
                return (
                  <Button
                    key={model}
                    type="button"
                    variant="outline"
                    disabled={count > limit}
                    disabledReason={`У цьому авто лише ${limit} місць. Оберіть менший шаблон або додайте місця вручну.`}
                    onClick={() =>
                      update(
                        {
                          ...layout,
                          enabled: false,
                          seats: Array.from({ length: count }, (_, i) => ({
                            id: crypto.randomUUID(),
                            label: String(i + 1),
                            row:
                              i === 0
                                ? 0
                                : Math.min(Math.ceil(i / 3), (count - 2) / 3),
                            column:
                              i === 0
                                ? 4
                                : i >= count - 4
                                  ? [0, 1, 3, 4][i - count + 4]
                                  : [0, 1, 4][(i - 1) % 3],
                            kind: i === 0 ? "front" : "standard",
                            blocked: false,
                            surchargeMinor: 0,
                          })),
                        },
                        true
                      )
                    }
                  >
                    {model} · {count}
                  </Button>
                )
              }
            )}
          </div>
        </div>
      )}
      <div className="grid gap-3 sm:grid-cols-2">
        <label className="space-y-1 text-sm">
          <span>Вибір місць пасажирами</span>
          <FieldSelect
            aria-label="Вибір місць пасажирами"
            value={String(layout.enabled)}
            options={[
              { value: "false", label: "Вимкнено" },
              { value: "true", label: "Увімкнено" },
            ]}
            onValueChange={(value) => {
              if (value === "true" && !layout.seats.length) {
                setError("Спочатку додайте місця.")
                return
              }
              update({ ...layout, enabled: value === "true" }, true)
            }}
          />
        </label>
        <label className="space-y-1 text-sm">
          <span>Валюта доплат</span>
          <FieldSelect
            aria-label="Валюта доплат за місця"
            value={layout.currency}
            options={["UAH", "EUR", "PLN", "USD"].map((value) => ({
              value,
              label: value,
            }))}
            onValueChange={(currency) => update({ ...layout, currency }, true)}
          />
        </label>
      </div>
      <p className="text-xs text-muted-foreground">
        Валюта доплат має збігатися з валютою рейсу. Схема з іншою валютою не
        використовується для вибору місць.
      </p>
      {layout.seats.length > 0 && (
        <div
          className="mx-auto max-w-80 rounded-3xl border-2 border-border bg-muted/20 p-4"
          aria-label="Попередній перегляд розташування місць"
        >
          <p className="mb-4 border-b border-border pb-3 text-center text-xs text-muted-foreground">
            Передня частина · водій
          </p>
          <div className="grid grid-cols-5 gap-2">
            {layout.seats
              .filter(
                (seat) =>
                  Number.isInteger(seat.row) &&
                  Number.isInteger(seat.column) &&
                  seat.row >= 0 &&
                  seat.row <= 30 &&
                  seat.column >= 0 &&
                  seat.column <= 4
              )
              .map((seat) => (
                <div
                  key={seat.id}
                  style={{ gridRow: seat.row + 1, gridColumn: seat.column + 1 }}
                  className={`flex min-h-10 items-center justify-center rounded-lg border text-xs font-semibold ${seat.blocked ? "border-border bg-muted text-muted-foreground line-through" : "border-primary/40 bg-primary/10"}`}
                >
                  {seat.label}
                </div>
              ))}
          </div>
        </div>
      )}
      <ol className="space-y-3">
        {layout.seats.map((seat) => (
          <li
            key={seat.id}
            className="grid min-w-0 grid-cols-2 gap-3 rounded-xl border border-border p-3 sm:grid-cols-3"
          >
            <label className="min-w-0 text-xs">
              Номер місця
              <Input
                aria-label={`Номер місця ${seat.label}`}
                value={seat.label}
                maxLength={20}
                onChange={(event) =>
                  seatChange(seat.id, { label: event.target.value })
                }
                onBlur={() => persist()}
              />
            </label>
            <label className="min-w-0 text-xs">
              Ряд
              <Input
                aria-label={`Ряд місця ${seat.label}`}
                type="number"
                min={1}
                max={31}
                value={Number.isNaN(seat.row) ? "" : seat.row + 1}
                onChange={(event) =>
                  seatChange(seat.id, {
                    row:
                      event.target.value === ""
                        ? NaN
                        : Number(event.target.value) - 1,
                  })
                }
                onBlur={() => persist()}
              />
            </label>
            <label className="min-w-0 text-xs">
              Колонка
              <Input
                aria-label={`Колонка місця ${seat.label}`}
                type="number"
                min={1}
                max={5}
                value={Number.isNaN(seat.column) ? "" : seat.column + 1}
                onChange={(event) =>
                  seatChange(seat.id, {
                    column:
                      event.target.value === ""
                        ? NaN
                        : Number(event.target.value) - 1,
                  })
                }
                onBlur={() => persist()}
              />
            </label>
            <label className="min-w-0 text-xs">
              Тип
              <FieldSelect
                aria-label={`Тип місця ${seat.label}`}
                value={seat.kind}
                options={[
                  { value: "standard", label: "Звичайне" },
                  { value: "front", label: "Біля водія" },
                  { value: "extra", label: "Комфорт" },
                ]}
                onValueChange={(value) =>
                  seatChange(seat.id, { kind: value as typeof seat.kind }, true)
                }
              />
            </label>
            <SeatPrice
              key={`${seat.id}:${layout.currency}`}
              value={seat.surchargeMinor}
              currency={layout.currency}
              label={seat.label}
              onCommit={(value) =>
                seatChange(seat.id, { surchargeMinor: value }, true)
              }
            />
            <label className="min-w-0 text-xs">
              Доступність
              <FieldSelect
                aria-label={`Доступність місця ${seat.label}`}
                value={String(seat.blocked)}
                options={[
                  { value: "false", label: "Доступне" },
                  { value: "true", label: "Заблоковане" },
                ]}
                onValueChange={(value) =>
                  seatChange(seat.id, { blocked: value === "true" }, true)
                }
              />
            </label>
            <Button
              type="button"
              variant="ghost"
              className="col-span-2 justify-self-start text-destructive sm:col-span-3"
              onClick={() =>
                update(
                  {
                    ...layout,
                    seats: layout.seats.filter((item) => item.id !== seat.id),
                    enabled: layout.seats.length === 1 ? false : layout.enabled,
                  },
                  true
                )
              }
            >
              <Trash2 className="size-4" />
              Прибрати місце {seat.label}
            </Button>
          </li>
        ))}
      </ol>
      <Button
        type="button"
        variant="outline"
        disabled={layout.seats.length >= limit}
        disabledReason={`Досягнуто ліміту схеми — ${limit} місць. Щоб додати інше, приберіть зайве.`}
        onClick={() => {
          const occupied = new Set(
            layout.seats.map((seat) => `${seat.row}:${seat.column}`)
          )
          let row = 0,
            column = 0
          while (occupied.has(`${row}:${column}`)) {
            column++
            if (column > 4) {
              column = 0
              row++
            }
          }
          let label = 1
          while (layout.seats.some((seat) => seat.label === String(label)))
            label++
          update(
            {
              ...layout,
              seats: [
                ...layout.seats,
                {
                  id: crypto.randomUUID(),
                  label: String(label),
                  row,
                  column,
                  kind: "standard",
                  surchargeMinor: 0,
                  blocked: false,
                },
              ],
            },
            true
          )
        }}
      >
        <Plus />
        Додати місце
      </Button>
      {pending > 0 && (
        <p role="status" className="text-xs text-muted-foreground">
          Зберігаємо зміни…
        </p>
      )}
      {error && (
        <div role="alert" className="text-sm text-destructive">
          <p>{error}</p>
          <Button variant="ghost" onClick={() => persist()}>
            Повторити збереження
          </Button>
        </div>
      )}
    </section>
  )
}
function SeatPrice({
  value,
  currency,
  label,
  onCommit,
}: {
  value: number
  currency: string
  label: string
  onCommit: (value: number) => void
}) {
  const [text, setText] = useState((value / 100).toFixed(2))
  const [invalid, setInvalid] = useState(false)
  return (
    <label className="min-w-0 text-xs">
      Доплата · {currency}
      <Input
        aria-label={`Доплата за місце ${label}`}
        inputMode="decimal"
        value={text}
        aria-invalid={invalid}
        onChange={(event) => {
          setText(event.target.value)
          setInvalid(false)
        }}
        onBlur={() => {
          const minor = parseSeatMoney(text)
          setInvalid(minor === null)
          if (minor !== null) onCommit(minor)
        }}
      />
      {invalid && (
        <span className="text-destructive">
          Введіть суму від 0, максимум 2 знаки після коми.
        </span>
      )}
    </label>
  )
}
