"use client"

import { useEffect, useState } from "react"
import Link from "next/link"
import { useRouter } from "next/navigation"
import dynamic from "next/dynamic"
import {
  ArrowDown,
  ArrowRight,
  ArrowUpRight,
  Armchair,
  MapPin,
  UserRound,
} from "lucide-react"
import { uk } from "react-day-picker/locale"
import { FieldSelect } from "@/components/ui/field-select"
import { DatePicker } from "@/components/ui/date-picker"
import { PassengerTransferRequest } from "@/components/passenger-transfer-request"
import {
  publicBookingFetch,
  travelDay,
  type PublicCatalog,
} from "@/lib/public-booking"
import type { VivatVehicle } from "./vivat-scene"
import styles from "./vivat-landing.module.css"

const Scene = dynamic(() => import("./vivat-scene").then((m) => m.VivatScene), {
  ssr: false,
})

export function VivatLanding({ slug }: { slug: string }) {
  const router = useRouter()
  const [catalog, setCatalog] = useState<PublicCatalog | null>(null)
  const [error, setError] = useState("")
  const [retry, setRetry] = useState(0)
  const [origin, setOrigin] = useState("")
  const [destination, setDestination] = useState("")
  const [date, setDate] = useState("")
  const [seats, setSeats] = useState("1")
  const [vehicle, setVehicle] = useState<VivatVehicle>("crafter")
  const [formError, setFormError] = useState("")
  useEffect(() => {
    let active = true
    publicBookingFetch<PublicCatalog>(slug, "catalog")
      .then((data) => {
        if (!active) return
        setCatalog(data)
        setError("")
        setDate((current) => current || travelDay(new Date(), data.timezone))
      })
      .catch(() => {
        if (active)
          setError("Не вдалося завантажити напрямки. Спробуйте ще раз.")
      })
    return () => {
      active = false
    }
  }, [slug, retry])
  const origins = [...new Set(catalog?.routes.map((r) => r.origin) ?? [])]
  const destinations = [
    ...new Set(
      catalog?.routes
        .filter((r) => r.origin === origin)
        .map((r) => r.destination) ?? []
    ),
  ]
  const chooseRoute = (from: string, to: string) => {
    setOrigin(from)
    setDestination(to)
    document
      .getElementById("journey-search")
      ?.scrollIntoView({
        behavior: window.matchMedia("(prefers-reduced-motion: reduce)").matches
          ? "instant"
          : "smooth",
        block: "center",
      })
  }
  return (
    <main className={styles.site} data-public-booking>
      <header className={styles.header}>
        <Link
          href={`/site/${slug}`}
          className={styles.brand}
          aria-label="Vivatbus — головна"
        >
          VIVAT<span>BUS</span>
          <i />
        </Link>
        <nav className={styles.nav} aria-label="Головна навігація">
          <a href="#destinations">Напрямки</a>
          <a href="#fleet">Автопарк</a>
          <a href="#transfer">Трансфер</a>
        </nav>
        <Link className={styles.account} href={`/site/${slug}/account`}>
          <UserRound size={17} />
          <span>Мої поїздки</span>
        </Link>
      </header>
      <section className={styles.hero} aria-labelledby="journey-title">
        <div className={styles.wordmark} aria-hidden="true">
          VIVAT
        </div>
        <div className={styles.heroCopy}>
          <h1 id="journey-title">
            Наступна
            <br />
            зупинка —<br />
            <em>ваша.</em>
          </h1>
          <p>
            Знайомі міста. Нові історії.
            <br />
            Знайдіть свій рейс із Vivatbus.
          </p>
          <a href="#journey-search" className={styles.heroJump}>
            Вирушаємо <ArrowDown size={18} />
          </a>
        </div>
        <div className={styles.stage}>
          <Scene key={vehicle} vehicle={vehicle} />
        </div>
        <div className={styles.fleetSwitch} aria-label="Модель автомобіля">
          <button
            type="button"
            aria-pressed={vehicle === "crafter"}
            onClick={() => setVehicle("crafter")}
          >
            Volkswagen Crafter
          </button>
          <button
            type="button"
            aria-pressed={vehicle === "sprinter"}
            onClick={() => setVehicle("sprinter")}
          >
            Mercedes-Benz Sprinter
          </button>
        </div>
        <p className={styles.illustration}>
          Ілюстрація автопарку. Автомобіль залежить від рейсу.
        </p>
      </section>
      <section
        className={styles.searchSection}
        id="journey-search"
        aria-label="Пошук рейсу"
      >
        <div className={styles.searchHeading}>
          <span>Куди їдемо?</span>
          <a href="#transfer">
            Потрібен окремий трансфер? <ArrowUpRight size={16} />
          </a>
        </div>
        <form
          className={styles.searchForm}
          onSubmit={(event) => {
            event.preventDefault()
            if (!origin || !destination || !date) {
              setFormError("Оберіть міста та дату поїздки.")
              return
            }
            setFormError("")
            router.push(
              `/book/${slug}?${new URLSearchParams({ origin, destination, date, seats })}`
            )
          }}
        >
          <div className={styles.searchField}>
            <span>Звідки</span>
            <FieldSelect
              aria-label="Місто відправлення"
              value={origin}
              onValueChange={(value) => {
                setOrigin(value)
                setDestination("")
              }}
              options={origins.map((value) => ({ value, label: value }))}
              placeholder={catalog ? "Оберіть місто" : "Завантажуємо міста…"}
            />
          </div>
          <div className={styles.searchField}>
            <span>Куди</span>
            <FieldSelect
              aria-label="Місто прибуття"
              value={destination}
              onValueChange={setDestination}
              options={destinations.map((value) => ({ value, label: value }))}
              placeholder="Оберіть місто"
              disabled={!origin}
              disabledReason="Спочатку оберіть місто відправлення."
            />
          </div>
          <div className={styles.searchField}>
            <span>Коли</span>
            <DatePicker
              label="Дата поїздки"
              value={date}
              onValueChange={setDate}
              min={
                catalog ? travelDay(new Date(), catalog.timezone) : undefined
              }
              locale={uk}
              placeholder="Оберіть дату"
            />
          </div>
          <div className={styles.searchField}>
            <span>Пасажири</span>
            <FieldSelect
              aria-label="Кількість пасажирів"
              value={seats}
              onValueChange={setSeats}
              options={Array.from({ length: 10 }, (_, i) => ({
                value: String(i + 1),
                label: String(i + 1),
              }))}
            />
          </div>
          <button className={styles.searchButton} type="submit">
            Знайти рейс <ArrowUpRight size={23} />
          </button>
        </form>
        {(formError || error) && (
          <div className={styles.formMessage} role="alert">
            {formError || error}
            {error && (
              <button
                type="button"
                onClick={() => setRetry((value) => value + 1)}
              >
                Спробувати ще
              </button>
            )}
          </div>
        )}
        {catalog && !catalog.routes.length && (
          <p className={styles.formMessage}>
            Зараз немає доступних регулярних напрямків. Залиште заявку на
            індивідуальний трансфер.
          </p>
        )}
      </section>
      <section className={styles.destinations} id="destinations">
        <div className={styles.sectionIntro}>
          <h2>
            Плани змінюються.
            <br />
            <span>Напрямок — ваш.</span>
          </h2>
          <p>
            Оберіть міста, а далі — зручну дату.
            <br />
            Актуальні рейси, вартість і вільні місця
            <br />
            побачите у результатах пошуку.
          </p>
        </div>
        <div className={styles.routeList}>
          {catalog?.routes.map((route) => (
            <button
              key={`${route.origin}-${route.destination}`}
              type="button"
              onClick={() => chooseRoute(route.origin, route.destination)}
            >
              <MapPin size={22} />
              <span>{route.origin}</span>
              <ArrowRight className={styles.routeArrow} />
              <span>{route.destination}</span>
              <ArrowUpRight className={styles.routeOpen} />
            </button>
          ))}
        </div>
        {!catalog && (
          <p className={styles.routeNotice}>
            {error || "Завантажуємо напрямки…"}
          </p>
        )}
        {catalog && !catalog.routes.length && (
          <a className={styles.textLink} href="#transfer">
            Замовити індивідуальний трансфер <ArrowUpRight size={20} />
          </a>
        )}
      </section>
      <section className={styles.fleetSection} id="fleet">
        <div>
          <h2>
            Менше автобуса.
            <br />
            <em>Більше подорожі.</em>
          </h2>
          <p>
            Volkswagen Crafter та Mercedes-Benz Sprinter — наш формат поїздок.
            Для кожного рейсу підбираємо автомобіль, а ви обираєте напрямок.
          </p>
          <a className={styles.darkLink} href="#journey-search">
            Знайти свою поїздку <ArrowUpRight />
          </a>
        </div>
        <div className={styles.fleetNames}>
          <span>Volkswagen</span>
          <strong>
            Crafter<span>↗</span>
          </strong>
          <span>Mercedes-Benz</span>
          <strong>
            Sprinter<span>↗</span>
          </strong>
          <p>Салон і кількість місць залежать від конкретного автомобіля.</p>
        </div>
      </section>
      <section className={styles.seating}>
        <div className={styles.seatArt} aria-hidden="true">
          <div className={styles.seatHalo} />
          <Armchair strokeWidth={0.75} />
          <span>Ваше місце у наступній історії.</span>
        </div>
        <div>
          <h2>
            Ваше місце.
            <br />
            <em>Ваш вибір.</em>
          </h2>
          <p>
            Для рейсів із вибором місць відкрийте схему салону: одразу видно,
            які місця вільні та чи є доплата. Остаточна сума — до підтвердження
            бронювання.
          </p>
          <p className={styles.smallCopy}>
            Якщо вибір місць для рейсу недоступний, просто вкажіть кількість
            пасажирів.
          </p>
          <a href="#journey-search" className={styles.lightLink}>
            Переглянути рейси <ArrowUpRight />
          </a>
        </div>
      </section>
      <section className={styles.steps}>
        <h2>
          До подорожі —<br />
          кілька простих кроків.
        </h2>
        <ol>
          <li>
            <span>01</span>
            <div>
              <h3>Оберіть напрямок і дату</h3>
              <p>Знайдіть рейс і перевірте доступні місця та вартість.</p>
            </div>
          </li>
          <li>
            <span>02</span>
            <div>
              <h3>Додайте пасажирів</h3>
              <p>
                Заповніть дані тих, хто їде. Перевірте поїздку перед
                підтвердженням.
              </p>
            </div>
          </li>
          <li>
            <span>03</span>
            <div>
              <h3>Збережіть підтвердження</h3>
              <p>
                Деталі бронювання завжди поруч. Додайте поїздку до особистого
                кабінету.
              </p>
            </div>
          </li>
        </ol>
      </section>
      <section className={styles.accountSection}>
        <div>
          <h2>
            Поїздки минають.
            <br />
            <em>Історія залишається.</em>
          </h2>
          <p>
            Ваші бронювання, деталі маршрутів та історія подорожей — в
            особистому кабінеті.
          </p>
        </div>
        <Link href={`/site/${slug}/account`}>
          Мої поїздки <ArrowUpRight size={30} />
        </Link>
      </section>
      <section className={styles.transfer} id="transfer">
        <div>
          <h2>
            Ваш маршрут.
            <br />
            <span>Ваші правила.</span>
          </h2>
          <p>
            Їдете своєю компанією або плануєте окрему поїздку? Розкажіть нам,
            куди і коли. Узгодимо деталі індивідуального трансферу.
          </p>
        </div>
        <PassengerTransferRequest slug={slug} />
      </section>
      <section className={styles.faq}>
        <h2>Перед дорогою</h2>
        <div>
          <details>
            <summary>Чи можу я обрати конкретне місце?</summary>
            <p>
              Так, якщо для обраного рейсу налаштовано вибір місць. Схема салону
              та доплати відображаються під час бронювання. Якщо схеми немає, ви
              бронюєте необхідну кількість місць.
            </p>
          </details>
          <details>
            <summary>Де знайти точне місце посадки?</summary>
            <p>
              Перевірте деталі обраного рейсу та підтвердження бронювання. Назва
              напрямку позначає міста; місце посадки — конкретну адресу.
            </p>
          </details>
          <details>
            <summary>Як переглядати свої бронювання?</summary>
            <p>
              Створіть особистий кабінет і додайте бронювання за даними
              підтвердження. У розділі «Мої поїздки» зберігатиметься ваша
              історія.
            </p>
          </details>
          <details>
            <summary>Як замовити індивідуальний трансфер?</summary>
            <p>
              Залиште заявку вище: напрямок, дату, кількість пасажирів і
              контактний номер. Заявка не є підтвердженим бронюванням — спершу
              потрібно узгодити деталі.
            </p>
          </details>
        </div>
      </section>
      <footer className={styles.footer}>
        <Link href={`/site/${slug}`} className={styles.brand}>
          VIVAT<span>BUS</span>
          <i />
        </Link>
        <p>До зустрічі в дорозі.</p>
        <Link href={`/site/${slug}/account`}>
          Особистий кабінет <ArrowUpRight size={16} />
        </Link>
        <span>
          © {new Date().getFullYear()} {catalog?.name || "Vivatbus"}
        </span>
      </footer>
    </main>
  )
}
