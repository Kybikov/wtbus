"use client"

import Link from "next/link"
import { useEffect, useState, type FormEvent } from "react"
import {
  ArrowLeft,
  ArrowRight,
  BusFront,
  CalendarDays,
  CheckCircle2,
  LogOut,
  MapPin,
  Ticket,
  UserRound,
} from "lucide-react"
import { Button } from "@/components/ui/button"
import { Input } from "@/components/ui/input"
import { travelDate, travelMoney, travelTime } from "@/lib/public-booking"
import {
  bookingStateLabels,
  isPastBooking,
  parseBookingClaim,
  portalFetch,
  type BookingClaim,
  type PassengerBooking,
  type PassengerIdentity,
} from "@/lib/passenger-portal"
import styles from "./passenger-portal.module.css"

export function PassengerPortal({ slug }: { slug: string }) {
  const [user, setUser] = useState<PassengerIdentity | null>(null)
  const [bookings, setBookings] = useState<PassengerBooking[]>([])
  const [loading, setLoading] = useState(true)
  const [busy, setBusy] = useState(false)
  const [error, setError] = useState("")
  const [register, setRegister] = useState(false)
  const [history, setHistory] = useState(false)
  const [claim, setClaim] = useState<BookingClaim | null>(null)
  const [notice, setNotice] = useState("")
  const [printBooking, setPrintBooking] = useState<string | null>(null)

  useEffect(() => {
    let active = true
    const key = `vivat-claim:${slug}`
    const incoming = parseBookingClaim(window.location.hash)
    let pendingClaim = incoming
    if (window.location.hash)
      window.history.replaceState(null, "", window.location.pathname)
    try {
      if (incoming)
        sessionStorage.setItem(
          key,
          JSON.stringify({ ...incoming, savedAt: Date.now() })
        )
      const saved = JSON.parse(sessionStorage.getItem(key) ?? "null")
      if (saved && Date.now() - saved.savedAt < 86_400_000)
        pendingClaim = parseBookingClaim(
          `booking=${saved.bookingId}&claim=${saved.claimToken}`
        )
    } catch {
      /* The fragment still works when storage is unavailable. */
    }
    async function load() {
      try {
        const identity = await portalFetch<{ user: PassengerIdentity }>(
          slug,
          "me"
        )
        if (!active) return
        setUser(identity.user)
        const result = await portalFetch<{ items: PassengerBooking[] }>(
          slug,
          "bookings"
        )
        if (active) setBookings(result.items)
      } catch (failure) {
        if (active && (failure as { status?: number }).status !== 401)
          setError(
            "Не вдалося завантажити кабінет. Оновіть сторінку або спробуйте увійти ще раз."
          )
      } finally {
        if (active) {
          setClaim(pendingClaim)
          setLoading(false)
        }
      }
    }
    void load()
    return () => {
      active = false
    }
  }, [slug])

  async function authenticate(event: FormEvent<HTMLFormElement>) {
    event.preventDefault()
    if (busy) return
    const form = new FormData(event.currentTarget)
    setBusy(true)
    setError("")
    try {
      const response = await portalFetch<{ user: PassengerIdentity }>(
        slug,
        register ? "register" : "login",
        {
          email: form.get("email"),
          password: form.get("password"),
          ...(register ? { name: form.get("name") } : {}),
        }
      )
      setUser(response.user)
      const result = await portalFetch<{ items: PassengerBooking[] }>(
        slug,
        "bookings"
      )
      setBookings(result.items)
    } catch (failure) {
      setError(failure instanceof Error ? failure.message : "Спробуйте ще раз.")
    } finally {
      setBusy(false)
    }
  }
  async function attachBooking() {
    if (!claim || busy) return
    setBusy(true)
    setError("")
    try {
      await portalFetch(slug, "claim", claim)
      try {
        sessionStorage.removeItem(`vivat-claim:${slug}`)
      } catch {
        /* Optional receipt retention. */
      }
      setClaim(null)
      setNotice("Поїздку додано до вашого кабінету.")
      const result = await portalFetch<{ items: PassengerBooking[] }>(
        slug,
        "bookings"
      )
      setBookings(result.items)
    } catch (failure) {
      setError(
        failure instanceof Error
          ? failure.message
          : "Не вдалося додати бронювання."
      )
    } finally {
      setBusy(false)
    }
  }
  async function logout() {
    setBusy(true)
    setError("")
    try {
      await portalFetch(slug, "logout", {})
      setUser(null)
      setBookings([])
      setNotice("")
    } catch {
      setError("Не вдалося вийти. Спробуйте ще раз.")
    } finally {
      setBusy(false)
    }
  }
  const visible = bookings.filter(
    (booking) => isPastBooking(booking) === history
  )
  return (
    <div className={styles.page} lang="uk">
      <header className={styles.header}>
        <Link href={`/site/${slug}`} className={styles.brand}>
          <BusFront aria-hidden="true" /> VIVAT<span>BUS</span>
        </Link>
        <Link href={`/book/${slug}`} className={styles.headerLink}>
          Знайти рейс <ArrowRight size={16} aria-hidden="true" />
        </Link>
      </header>
      <main className={styles.main}>
        <Link href={`/site/${slug}`} className={styles.back}>
          <ArrowLeft size={16} /> На головну
        </Link>
        {loading ? (
          <p role="status" className={styles.loading}>
            Завантажуємо ваші поїздки…
          </p>
        ) : !user ? (
          <div className={styles.authGrid}>
            <div className={styles.intro}>
              <Ticket className={styles.largeIcon} />
              <h1>
                Ваші поїздки.
                <br />
                <span>Завжди поруч.</span>
              </h1>
              <p>Бронювання, місця та історія подорожей в одному кабінеті.</p>
              <div className={styles.paperTicket}>
                <span>VIVAT BUS</span>
                <strong>
                  Наступна зупинка —<br />
                  ваша нова історія.
                </strong>
                <div className={styles.ticketLine} />
                <span>Від першого бронювання до наступної подорожі</span>
              </div>
            </div>
            <form onSubmit={authenticate} className={styles.authForm}>
              <h2>{register ? "Створіть кабінет" : "Раді бачити вас знову"}</h2>
              {claim && (
                <p className={styles.claimNote}>
                  Увійдіть або зареєструйтеся, щоб додати щойно оформлене
                  бронювання.
                </p>
              )}
              {register && (
                <label>
                  Ваше ім’я
                  <Input
                    name="name"
                    autoComplete="name"
                    required
                    maxLength={120}
                  />
                </label>
              )}
              <label>
                Електронна пошта
                <Input
                  name="email"
                  type="email"
                  autoComplete="email"
                  required
                  maxLength={254}
                />
              </label>
              <label>
                Пароль
                <Input
                  name="password"
                  type="password"
                  autoComplete={register ? "new-password" : "current-password"}
                  required
                  minLength={register ? 12 : 1}
                  maxLength={72}
                  aria-describedby={register ? "password-hint" : undefined}
                />
              </label>
              {register && (
                <p id="password-hint" className={styles.hint}>
                  Щонайменше 12 символів. Збережіть пароль у менеджері паролів.
                </p>
              )}
              {error && (
                <p role="alert" className={styles.error}>
                  {error}
                </p>
              )}
              <Button
                type="submit"
                disabled={busy}
                disabledReason="Перевіряємо дані входу. Зачекайте."
                className={styles.primary}
              >
                {busy ? "Зачекайте…" : register ? "Створити кабінет" : "Увійти"}
                <ArrowRight size={16} />
              </Button>
              <button
                type="button"
                className={styles.switch}
                onClick={() => {
                  setRegister(!register)
                  setError("")
                }}
              >
                {register
                  ? "Вже є кабінет? Увійти"
                  : "Перша поїздка? Створити кабінет"}
              </button>
              <p className={styles.hint}>
                Бронювати можна і без кабінету. Після оформлення збережіть
                поїздку тут за посиланням із підтвердження.
              </p>
            </form>
          </div>
        ) : (
          <>
            <div className={styles.heading}>
              <div>
                <p className={styles.greeting}>Вітаємо, {user.name}</p>
                <h1>Мої поїздки</h1>
              </div>
              <Button
                variant="ghost"
                onClick={logout}
                disabled={busy}
                disabledReason="Завершуємо попередню дію. Зачекайте."
              >
                <LogOut size={16} /> Вийти
              </Button>
            </div>
            {error && (
              <p role="alert" className={styles.error}>
                {error}
              </p>
            )}
            {notice && (
              <p role="status" className={styles.notice}>
                <CheckCircle2 size={18} /> {notice}
              </p>
            )}
            {claim && (
              <div className={styles.claim}>
                <div>
                  <strong>Зберегти нове бронювання?</strong>
                  <p>
                    Воно з’явиться серед ваших поїздок разом із пасажирами та
                    оплатою.
                  </p>
                </div>
                <Button
                  onClick={attachBooking}
                  disabled={busy}
                  disabledReason="Додаємо бронювання. Зачекайте."
                >
                  Додати поїздку
                </Button>
              </div>
            )}
            <div className={styles.tabs} role="tablist" aria-label="Поїздки">
              <button
                role="tab"
                aria-selected={!history}
                onClick={() => setHistory(false)}
              >
                Майбутні{" "}
                <span>{bookings.filter((b) => !isPastBooking(b)).length}</span>
              </button>
              <button
                role="tab"
                aria-selected={history}
                onClick={() => setHistory(true)}
              >
                Історія{" "}
                <span>{bookings.filter((b) => isPastBooking(b)).length}</span>
              </button>
            </div>
            <section
              aria-label={history ? "Історія поїздок" : "Майбутні поїздки"}
              className={styles.bookings}
              data-print-booking={printBooking || undefined}
            >
              {!visible.length ? (
                <div className={styles.empty}>
                  <Ticket size={42} />
                  <h2>
                    {history
                      ? "Історія починається з першої поїздки"
                      : "Попереду — нові маршрути"}
                  </h2>
                  <p>
                    Оберіть рейс і після бронювання натисніть «Додати до моїх
                    поїздок» на сторінці підтвердження.
                  </p>
                  <Link href={`/book/${slug}`} className={styles.cta}>
                    Знайти поїздку <ArrowRight size={18} />
                  </Link>
                </div>
              ) : (
                visible.map((booking) => (
                  <BookingCard
                    key={booking.id}
                    booking={booking}
                    slug={slug}
                    printing={printBooking === booking.id}
                    onPrint={() => {
                      setPrintBooking(booking.id)
                      requestAnimationFrame(() => window.print())
                    }}
                  />
                ))
              )}
            </section>
          </>
        )}
      </main>
      <footer className={styles.footer}>
        <span>Vivatbus · Подорожі, які об’єднують</span>
        <Link href={`/site/${slug}#transfer`}>Індивідуальний трансфер</Link>
      </footer>
    </div>
  )
}

function BookingCard({
  booking: b,
  slug,
  printing,
  onPrint,
}: {
  booking: PassengerBooking
  slug: string
  printing: boolean
  onPrint: () => void
}) {
  const zone = b.timezone || "Europe/Kyiv"
  const cancelled = ["cancelled", "expired"].includes(b.status)
  const state = bookingStateLabels[b.status] || "Бронювання"
  return (
    <article className={styles.booking} data-print={printing}>
      <div className={styles.bookingHead}>
        <span>
          <Ticket size={16} /> {b.recordNumber || "Бронювання"}
        </span>
        <span className={cancelled ? styles.cancelled : styles.status}>
          {state}
        </span>
      </div>
      <div className={styles.journey}>
        <div>
          <span>{travelTime(b.startsAt, zone)}</span>
          <h2>{b.origin}</h2>
          <p>
            <CalendarDays size={14} /> {travelDate(b.startsAt, zone)}
          </p>
        </div>
        <div className={styles.routeLine}>
          <BusFront size={24} />
        </div>
        <div>
          <span>{travelTime(b.endsAt, zone)}</span>
          <h2>{b.destination}</h2>
          <p>{travelDate(b.endsAt, zone)}</p>
        </div>
      </div>
      <div className={styles.bookingFacts}>
        <div>
          <span>Пасажирів</span>
          <strong>{b.seats}</strong>
        </div>
        <div>
          <span>Місця</span>
          <strong>
            {b.seatLabels?.length
              ? b.seatLabels.join(", ")
              : "Без вибору номера"}
          </strong>
        </div>
        <div>
          <span>Сплачено</span>
          <strong>{travelMoney(b.paidMinor, b.currency)}</strong>
        </div>
        <div>
          <span>{cancelled ? "Вартість бронювання" : "До сплати"}</span>
          <strong>
            {travelMoney(
              cancelled ? b.priceMinor : b.outstandingMinor,
              b.currency
            )}
          </strong>
        </div>
      </div>
      <details className={styles.details}>
        <summary>Пасажири та місце посадки</summary>
        <div className={styles.detailsBody}>
          <p>
            <MapPin size={16} /> Посадка:{" "}
            {b.pickup || "Місце уточнюється перевізником"}
          </p>
          <p>
            <MapPin size={16} /> Висадка:{" "}
            {b.dropoff || "Місце уточнюється перевізником"}
          </p>
          <p className={styles.hint}>
            Місцевий час рейсу: {zone}.{" "}
            {b.paymentMethod === "cash_on_boarding"
              ? "Спосіб оплати: готівка при посадці."
              : b.paymentMethod === "bank_transfer"
                ? "Спосіб оплати: банківський переказ."
                : ""}
          </p>
          {b.passengers?.map((passenger, i) => (
            <p key={i}>
              <UserRound size={16} /> {passenger.firstName} {passenger.lastName}
            </p>
          ))}
        </div>
      </details>
      <div className={styles.bookingFoot}>
        <Link
          href={`/book/${slug}?${new URLSearchParams({ origin: b.origin, destination: b.destination, seats: String(b.seats) })}`}
        >
          Знайти такий самий напрямок <ArrowRight size={16} />
        </Link>
        <button type="button" onClick={onPrint}>
          Роздрукувати
        </button>
      </div>
    </article>
  )
}
