package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/vivat-bus/tms/internal/bookingrules"
	"github.com/vivat-bus/tms/internal/ibanpayment"
)

// This predicate is shared by discovery and checkout. No private transfers,
// drafts, disabled routes/vehicles, departed trips or blocked departures are sold.
const publicSalePredicate = bookingrules.SalePredicate

const publicSegmentColumns = `t.id::text,s.origin,s.destination,s.starts_at,s.ends_at,s.price_minor,t.currency,
 ` + publicSegmentAvailabilitySQL + ` AS available_seats,s.pickup,s.dropoff,s.from_stop<>0 OR s.to_stop<>jsonb_array_length(t.itinerary->'stops')+1 AS partial`

var publicUUID = regexp.MustCompile(`(?i)^[a-f0-9]{8}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{12}$`)

type publicRoute struct {
	Origin      string `json:"origin"`
	Destination string `json:"destination"`
}
type publicField struct {
	Key     string   `json:"key"`
	Label   string   `json:"label"`
	Type    string   `json:"type"`
	Options []string `json:"options"`
}
type publicTrip struct {
	ID             string    `json:"id"`
	Origin         string    `json:"origin"`
	Destination    string    `json:"destination"`
	StartsAt       time.Time `json:"startsAt"`
	EndsAt         time.Time `json:"endsAt"`
	PriceMinor     int64     `json:"priceMinor"`
	Currency       string    `json:"currency"`
	AvailableSeats int       `json:"availableSeats"`
	Pickup         string    `json:"pickup,omitempty"`
	Dropoff        string    `json:"dropoff,omitempty"`
	Partial        bool      `json:"partial,omitempty"`
}

func (app *application) publicTenant(w http.ResponseWriter, r *http.Request) (tenant, bool) {
	w.Header().Set("Cache-Control", "no-store")
	result, ok := app.loadTenant(w, r, strings.ToLower(strings.TrimSpace(r.PathValue("slug"))))
	if !ok {
		return result, false
	}
	if !subscriptionAllowsOperations(result.SubscriptionStatus) {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "Онлайн-бронювання тимчасово недоступне. Зверніться до перевізника."})
		return result, false
	}
	return result, true
}

func (app *application) publicFailure(w http.ResponseWriter, err error) {
	app.log.Error("public booking operation", "error", err)
	writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "Не вдалося завантажити дані. Спробуйте ще раз."})
}

func (app *application) publicCatalog(w http.ResponseWriter, r *http.Request) {
	company, ok := app.publicTenant(w, r)
	if !ok {
		return
	}
	rows, err := app.db.Query(r.Context(), `SELECT origin_name,destination_name FROM routes WHERE tenant_id=$1 AND is_active
 UNION SELECT s.origin,s.destination FROM trips t CROSS JOIN LATERAL trip_sale_segments(t) s WHERE t.tenant_id=$1 AND `+publicSalePredicate+`
 ORDER BY 1,2`, company.ID)
	if err != nil {
		app.publicFailure(w, err)
		return
	}
	routes := make([]publicRoute, 0)
	for rows.Next() {
		var route publicRoute
		if err = rows.Scan(&route.Origin, &route.Destination); err != nil {
			rows.Close()
			app.publicFailure(w, err)
			return
		}
		routes = append(routes, route)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		app.publicFailure(w, err)
		return
	}
	fields := make([]publicField, 0)
	fieldRows, err := app.db.Query(r.Context(), `SELECT field_key,label,field_type,options FROM custom_field_definitions WHERE tenant_id=$1 AND entity_type='booking' AND is_active AND is_required ORDER BY position,created_at`, company.ID)
	if err != nil {
		app.publicFailure(w, err)
		return
	}
	defer fieldRows.Close()
	for fieldRows.Next() {
		var field publicField
		var options []byte
		if err = fieldRows.Scan(&field.Key, &field.Label, &field.Type, &options); err != nil {
			app.publicFailure(w, err)
			return
		}
		if err = json.Unmarshal(options, &field.Options); err != nil {
			app.publicFailure(w, err)
			return
		}
		fields = append(fields, field)
	}
	if err = fieldRows.Err(); err != nil {
		app.publicFailure(w, err)
		return
	}
	var bankTransferAvailable bool
	if err := app.db.QueryRow(r.Context(), `SELECT EXISTS(SELECT 1 FROM tenant_payment_configs WHERE tenant_id=$1 AND is_enabled)`, company.ID).Scan(&bankTransferAvailable); err != nil {
		app.publicFailure(w, err)
		return
	}
	var logoURL string
	if err := app.db.QueryRow(r.Context(), "SELECT COALESCE((SELECT logo_url FROM tenant_branding WHERE tenant_id=$1),'')", company.ID).Scan(&logoURL); err != nil {
		app.publicFailure(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"logoUrl": logoURL, "name": company.Name, "timezone": company.Timezone, "routes": routes, "fields": fields, "payment": map[string]bool{"bankTransferAvailable": bankTransferAvailable}})
}

func (app *application) publicTrips(w http.ResponseWriter, r *http.Request) {
	company, ok := app.publicTenant(w, r)
	if !ok {
		return
	}
	seats, err := strconv.Atoi(r.URL.Query().Get("seats"))
	if err != nil || seats < 1 || seats > 20 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "Оберіть від 1 до 20 пасажирів."})
		return
	}
	origin, destination := strings.TrimSpace(r.URL.Query().Get("origin")), strings.TrimSpace(r.URL.Query().Get("destination"))
	date, err := time.Parse("2006-01-02", r.URL.Query().Get("date"))
	location, zoneErr := time.LoadLocation(company.Timezone)
	if err != nil || zoneErr != nil || origin == "" || destination == "" || origin == destination || len([]rune(origin)) > 120 || len([]rune(destination)) > 120 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "Оберіть міста та дату поїздки."})
		return
	}
	start := time.Date(date.Year(), date.Month(), date.Day(), 0, 0, 0, 0, location)
	rows, err := app.db.Query(r.Context(), `SELECT `+publicSegmentColumns+` FROM trips t CROSS JOIN LATERAL trip_sale_segments(t) s
 WHERE t.tenant_id=$1 AND s.origin=$2 AND s.destination=$3 AND s.starts_at>=$4 AND s.starts_at<$5 AND `+publicSalePredicate+`
 ORDER BY s.starts_at LIMIT 200`, company.ID, origin, destination, start, start.AddDate(0, 0, 1))
	if err != nil {
		app.publicFailure(w, err)
		return
	}
	defer rows.Close()
	items := make([]publicTrip, 0)
	available := false
	for rows.Next() {
		var item publicTrip
		if err = rows.Scan(&item.ID, &item.Origin, &item.Destination, &item.StartsAt, &item.EndsAt, &item.PriceMinor, &item.Currency, &item.AvailableSeats, &item.Pickup, &item.Dropoff, &item.Partial); err != nil {
			app.publicFailure(w, err)
			return
		}
		item.AvailableSeats = max(0, item.AvailableSeats)
		available = available || item.AvailableSeats >= seats
		items = append(items, item)
	}
	if err = rows.Err(); err != nil {
		app.publicFailure(w, err)
		return
	}
	rows.Close()
	before, after := make([]publicTrip, 0), make([]publicTrip, 0)
	if !available {
		// Suggest only real, still saleable departures with enough seats. The
		// preceding side never includes departed trips; each side is bounded.
		nearby, queryErr := app.db.Query(r.Context(), `WITH eligible AS (
 SELECT `+publicSegmentColumns+` FROM trips t CROSS JOIN LATERAL trip_sale_segments(t) s
 WHERE t.tenant_id=$1 AND s.origin=$2 AND s.destination=$3 AND `+publicSalePredicate+`
 AND `+publicSegmentAvailabilitySQL+` >= $6)
 (SELECT * FROM eligible WHERE starts_at<$4 ORDER BY starts_at DESC,id LIMIT 3)
 UNION ALL
 (SELECT * FROM eligible WHERE starts_at>=$5 ORDER BY starts_at,id LIMIT 3)`, company.ID, origin, destination, start, start.AddDate(0, 0, 1), seats)
		if queryErr != nil {
			app.publicFailure(w, queryErr)
			return
		}
		defer nearby.Close()
		for nearby.Next() {
			var item publicTrip
			if err = nearby.Scan(&item.ID, &item.Origin, &item.Destination, &item.StartsAt, &item.EndsAt, &item.PriceMinor, &item.Currency, &item.AvailableSeats, &item.Pickup, &item.Dropoff, &item.Partial); err != nil {
				app.publicFailure(w, err)
				return
			}
			if item.StartsAt.Before(start) {
				before = append(before, item)
			} else {
				after = append(after, item)
			}
		}
		if err = nearby.Err(); err != nil {
			app.publicFailure(w, err)
			return
		}
		sort.Slice(before, func(i, j int) bool { return before[i].StartsAt.After(before[j].StartsAt) })
		sort.Slice(after, func(i, j int) bool { return after[i].StartsAt.Before(after[j].StartsAt) })
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items, "before": before, "after": after, "timezone": company.Timezone})
}

type publicBookingInput struct {
	SeatIDs            []string          `json:"seatIds,omitempty"`
	ExpectedTotalMinor *int64            `json:"expectedTotalMinor,omitempty"`
	Origin             string            `json:"origin,omitempty"`
	Destination        string            `json:"destination,omitempty"`
	RequestKey         string            `json:"requestKey"`
	TripID             string            `json:"tripId"`
	QuotedPriceMinor   int64             `json:"quotedPriceMinor"`
	Seats              int16             `json:"seats"`
	PassengerPhone     string            `json:"passengerPhone"`
	Passengers         []publicPassenger `json:"passengers"`
	PaymentMethod      string            `json:"paymentMethod"`
	CustomData         map[string]any    `json:"customData"`
	Consent            bool              `json:"consent"`
}

type publicPassenger struct {
	FirstName string `json:"firstName"`
	LastName  string `json:"lastName"`
	BirthDate string `json:"birthDate"`
}

var publicLatinName = regexp.MustCompile(`^[A-Za-z]+([ '-][A-Za-z]+)*$`)

func normalizePublicPassengers(input *publicBookingInput, now time.Time) (bookingPassengerDetails, error) {
	if input.PaymentMethod != "cash_on_boarding" && input.PaymentMethod != "bank_transfer" {
		return bookingPassengerDetails{}, errors.New("Оберіть спосіб оплати.")
	}
	if len(input.Passengers) != int(input.Seats) || input.Seats < 1 || input.Seats > 20 {
		return bookingPassengerDetails{}, errors.New("Вкажіть дані кожного пасажира відповідно до кількості місць.")
	}
	var contact bookingPassengerDetails
	for index := range input.Passengers {
		person := &input.Passengers[index]
		person.FirstName = strings.TrimSpace(person.FirstName)
		person.LastName = strings.TrimSpace(person.LastName)
		if len(person.FirstName) > 80 || len(person.LastName) > 80 || !publicLatinName.MatchString(person.FirstName) || !publicLatinName.MatchString(person.LastName) {
			return bookingPassengerDetails{}, fmt.Errorf("Пасажир %d: ім’я та прізвище мають бути латиницею, як у документі.", index+1)
		}
		details, err := normalizeBookingPassengerDetails(person.FirstName+" "+person.LastName, input.PassengerPhone, person.BirthDate, now)
		if err != nil {
			return bookingPassengerDetails{}, fmt.Errorf("Пасажир %d: перевірте дату народження та контактний телефон.", index+1)
		}
		person.BirthDate = details.BirthDate
		if index == 0 {
			contact = details
		}
	}
	input.PassengerPhone = contact.Phone
	return contact, nil
}

type publicConfirmation struct {
	ClaimToken         string                     `json:"claimToken,omitempty"`
	SeatLabels         []string                   `json:"seatLabels"`
	SeatSurchargeMinor int64                      `json:"seatSurchargeMinor"`
	RecordNumber       string                     `json:"recordNumber"`
	Reference          string                     `json:"reference"`
	Status             string                     `json:"status"`
	Seats              int16                      `json:"seats"`
	PriceMinor         int64                      `json:"priceMinor"`
	Currency           string                     `json:"currency"`
	Payment            *publicPaymentConfirmation `json:"payment,omitempty"`
}

type publicPaymentConfirmation struct {
	Status        string     `json:"status"`
	CheckoutToken string     `json:"checkoutToken"`
	ExpiresAt     *time.Time `json:"expiresAt,omitempty"`
	MerchantName  string     `json:"merchantName"`
	IBAN          string     `json:"iban"`
	EDRPOU        string     `json:"edrpou"`
	BankName      string     `json:"bankName"`
	BankMFO       string     `json:"bankMfo,omitempty"`
	BankEDRPOU    string     `json:"bankEdrpou,omitempty"`
	Purpose       string     `json:"purpose"`
	PaymentURL    string     `json:"paymentUrl"`
}

func loadPublicPaymentConfirmation(ctx context.Context, tx pgx.Tx, tenantID, bookingID string) (*publicPaymentConfirmation, error) {
	var paymentID string
	var payment publicPaymentConfirmation
	var amount int64
	var currency string
	err := tx.QueryRow(ctx, `
		SELECT payment.id::text,payment.status,payment.amount_minor,payment.currency,
			booking.payment_hold_expires_at,
			config.merchant_name,config.iban,config.edrpou,config.bank_name,config.bank_mfo,config.bank_edrpou
		FROM payments payment
		JOIN bookings booking ON booking.id=payment.booking_id
		JOIN tenant_payment_configs config ON config.tenant_id=payment.tenant_id
		WHERE payment.tenant_id=$1 AND payment.booking_id=$2 AND payment.provider='internal' AND payment.payment_method='bank_transfer'
		ORDER BY payment.created_at DESC LIMIT 1
	`, tenantID, bookingID).Scan(&paymentID, &payment.Status, &amount, &currency, &payment.ExpiresAt, &payment.MerchantName, &payment.IBAN, &payment.EDRPOU, &payment.BankName, &payment.BankMFO, &payment.BankEDRPOU)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	// Rotate the public status token on an idempotent checkout replay. Only its
	// hash is persisted, so a database read cannot expose a usable payment URL.
	tokenBytes := make([]byte, 32)
	if _, err := rand.Read(tokenBytes); err != nil {
		return nil, err
	}
	payment.CheckoutToken = base64.RawURLEncoding.EncodeToString(tokenBytes)
	checkoutHash := sha256.Sum256([]byte(payment.CheckoutToken))
	if _, err := tx.Exec(ctx, `UPDATE payments SET checkout_token_hash=$1,updated_at=now() WHERE id=$2 AND tenant_id=$3`, checkoutHash[:], paymentID, tenantID); err != nil {
		return nil, err
	}
	details := ibanpayment.Details{PaymentID: paymentID, Merchant: payment.MerchantName, IBAN: payment.IBAN, EDRPOU: payment.EDRPOU, Bank: payment.BankName, AmountMinor: amount, Currency: currency}
	payment.Purpose = ibanpayment.Purpose(paymentID)
	payment.PaymentURL = ibanpayment.QRURL(details, time.Now())
	return &payment, nil
}

func (app *application) publicCreateBooking(w http.ResponseWriter, r *http.Request) {
	company, ok := app.publicTenant(w, r)
	if !ok {
		return
	}
	var input publicBookingInput
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&input); err != nil || decoder.Decode(new(any)) != io.EOF || !publicUUID.MatchString(input.RequestKey) || !publicUUID.MatchString(input.TripID) || input.Seats < 1 || input.Seats > 20 || !input.Consent {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "Перевірте дані бронювання та підтвердіть їх обробку."})
		return
	}
	passenger, err := normalizePublicPassengers(&input, time.Now().UTC())
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	input.RequestKey, input.TripID = strings.ToLower(input.RequestKey), strings.ToLower(input.TripID)
	// Atomic fixed windows, scoped by a hashed phone (never log passenger data)
	// and by tenant. Do not trust caller-supplied forwarded-IP headers.
	for _, limit := range []struct {
		key   string
		count int
	}{{fmt.Sprintf("public:phone:%s:%x", company.ID, sha256.Sum256([]byte(passenger.Phone))), 10}, {"public:tenant:" + company.ID, 200}} {
		count, err := app.redis.Eval(r.Context(), `local n=redis.call('INCR',KEYS[1]); if n==1 then redis.call('EXPIRE',KEYS[1],900) end; return n`, []string{limit.key}).Int()
		if err != nil {
			app.publicFailure(w, err)
			return
		}
		if count > limit.count {
			w.Header().Set("Retry-After", "900")
			writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": "Забагато спроб. Спробуйте пізніше."})
			return
		}
	}
	canonical, _ := json.Marshal(input)
	hash := sha256.Sum256(canonical)
	tx, err := app.db.Begin(r.Context())
	if err != nil {
		app.publicFailure(w, err)
		return
	}
	defer tx.Rollback(r.Context())
	if _, err = tx.Exec(r.Context(), `SELECT pg_advisory_xact_lock(hashtextextended($1,0))`, company.ID+input.RequestKey); err != nil {
		app.publicFailure(w, err)
		return
	}
	var previousHash []byte
	var result publicConfirmation
	err = tx.QueryRow(r.Context(), `SELECT p.request_hash,b.id::text,b.status::text,b.seats,b.price_minor,b.currency FROM public_booking_requests p JOIN bookings b ON b.id=p.booking_id WHERE p.tenant_id=$1 AND p.request_key=$2`, company.ID, input.RequestKey).Scan(&previousHash, &result.Reference, &result.Status, &result.Seats, &result.PriceMinor, &result.Currency)
	if err == nil {
		if string(previousHash) != string(hash[:]) {
			writeJSON(w, http.StatusConflict, map[string]string{"error": "Дані змінились. Почніть нове бронювання."})
			return
		}
		if err = tx.QueryRow(r.Context(), "SELECT number FROM record_numbers WHERE tenant_id=$1 AND entity='bookings' AND record_id=$2", company.ID, result.Reference).Scan(&result.RecordNumber); err != nil {
			app.publicFailure(w, err)
			return
		}
		result.Payment, err = loadPublicPaymentConfirmation(r.Context(), tx, company.ID, result.Reference)
		if err != nil {
			app.publicFailure(w, err)
			return
		}
		if err = fillPassengerConfirmation(r.Context(), tx, &result); err != nil {
			app.publicFailure(w, err)
			return
		}
		if err = tx.Commit(r.Context()); err != nil {
			app.publicFailure(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"item": result})
		return
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		app.publicFailure(w, err)
		return
	}
	custom, err := app.validateCustomData(r.Context(), company.ID, "booking", input.CustomData)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "Перевірте додаткові обов’язкові поля бронювання."})
		return
	}
	var capacity int16
	var currency string
	var saleable bool
	err = tx.QueryRow(r.Context(), `SELECT t.capacity,t.currency,(`+publicSalePredicate+`) FROM trips t WHERE t.id=$1 AND t.tenant_id=$2 FOR UPDATE OF t`, input.TripID, company.ID).Scan(&capacity, &currency, &saleable)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && !saleable) {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "Рейс уже недоступний. Оберіть інший."})
		return
	}
	if err != nil {
		app.publicFailure(w, err)
		return
	}
	segment, err := bookingrules.FindSegment(r.Context(), tx, company.ID, input.TripID, input.Origin, input.Destination)
	if errors.Is(err, pgx.ErrNoRows) {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "Ця ділянка вже недоступна. Оновіть пошук."})
		return
	}
	if err != nil {
		app.publicFailure(w, err)
		return
	}
	price := segment.Price
	if price != input.QuotedPriceMinor {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "Ціна рейсу змінилася. Оновіть пошук і перевірте нову ціну."})
		return
	}
	if segment.Occupied+int(input.Seats) > int(capacity) {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "Недостатньо вільних місць. Оновіть результати пошуку."})
		return
	}
	total, valid := priceForBooking(price, input.Seats, "per_passenger")
	if !valid {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "Ціна рейсу потребує уточнення у перевізника."})
		return
	}
	surcharge, seatLabels, seatErr := quoteSelectedSeats(r.Context(), tx, company.ID, input)
	if seatErr != nil {
		writeJSON(w, 409, map[string]string{"error": seatErr.Error()})
		return
	}
	total += surcharge
	if input.ExpectedTotalMinor != nil && *input.ExpectedTotalMinor != total {
		writeJSON(w, 409, map[string]string{"error": "Ціна змінилася. Перевірте підсумок бронювання."})
		return
	}
	var merchantName, iban, edrpou, bankName, bankMFO, bankEDRPOU string
	if input.PaymentMethod == "bank_transfer" {
		if currency != "UAH" {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "Переказ за IBAN доступний лише для рейсів у гривні."})
			return
		}
		err = tx.QueryRow(r.Context(), `
			SELECT merchant_name,iban,edrpou,bank_name,bank_mfo,bank_edrpou
			FROM tenant_payment_configs WHERE tenant_id=$1 AND is_enabled
		`, company.ID).Scan(&merchantName, &iban, &edrpou, &bankName, &bankMFO, &bankEDRPOU)
		if errors.Is(err, pgx.ErrNoRows) {
			writeJSON(w, http.StatusConflict, map[string]string{"error": "Оплата за IBAN ще не налаштована. Оберіть готівку при посадці."})
			return
		}
		if err != nil {
			app.publicFailure(w, err)
			return
		}
	}
	var customerID string
	// Reusing a phone must not overwrite an existing customer's identity.
	err = tx.QueryRow(r.Context(), `INSERT INTO customers(tenant_id,full_name,phone_e164) VALUES($1,$2,$3) ON CONFLICT(tenant_id,phone_e164) DO UPDATE SET phone_e164=EXCLUDED.phone_e164 RETURNING id::text`, company.ID, passenger.Name, passenger.Phone).Scan(&customerID)
	if err != nil {
		app.publicFailure(w, err)
		return
	}
	var duplicate bool
	if err = tx.QueryRow(r.Context(), `SELECT EXISTS(SELECT 1 FROM bookings WHERE trip_id=$1 AND customer_id=$2 AND (workflow_status_phase(tenant_id,'bookings',status) IN ('pending','confirmed') OR (workflow_status_phase(tenant_id,'bookings',status)='awaiting_payment' AND payment_hold_expires_at>now())))`, input.TripID, customerID).Scan(&duplicate); err != nil {
		app.publicFailure(w, err)
		return
	}
	if duplicate {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "Для цього телефону вже є бронювання на рейс. Зверніться до перевізника для змін."})
		return
	}
	// Expired bank holds no longer occupy seats or the unique active-booking key.
	if _, err = tx.Exec(r.Context(), `UPDATE bookings SET status='expired',updated_at=now() WHERE trip_id=$1 AND customer_id=$2 AND status='awaiting_payment' AND payment_hold_expires_at<=now()`, input.TripID, customerID); err != nil {
		app.publicFailure(w, err)
		return
	}
	custom["passenger_name"], custom["passenger_phone"], custom["passenger_birth_date"] = passenger.Name, passenger.Phone, passenger.BirthDate
	custom["passengers"], custom["payment_method"] = input.Passengers, input.PaymentMethod
	delete(custom, "seat_ids")
	custom["seat_surcharge_minor"] = surcharge
	if len(seatLabels) > 0 {
		custom["seat_labels"] = seatLabels
	} else {
		delete(custom, "seat_labels")
	}
	if len(input.SeatIDs) > 0 {
		custom["seat_ids"] = input.SeatIDs
	}
	data, _ := json.Marshal(custom)
	bookingStatus := "cash_on_boarding"
	var holdExpiresAt *time.Time
	if input.PaymentMethod == "bank_transfer" {
		bookingStatus = "awaiting_payment"
		expires := time.Now().UTC().Add(30 * time.Minute)
		holdExpiresAt = &expires
	}
	err = tx.QueryRow(r.Context(), `
		INSERT INTO bookings(tenant_id,trip_id,customer_id,status,seats,price_minor,currency,source,custom_data,payment_hold_expires_at,segment_from,segment_to,segment_origin,segment_destination,segment_pickup,segment_dropoff)
		VALUES($1,$2,$3,$4,$5,$6,$7,'web',$8,$9,$10,$11,$12,$13,$14,$15)
		RETURNING id::text,status::text,seats,price_minor,currency
	`, company.ID, input.TripID, customerID, bookingStatus, input.Seats, total, currency, data, holdExpiresAt, segment.From, segment.To, segment.Origin, segment.Destination, segment.Pickup, segment.Dropoff).Scan(&result.Reference, &result.Status, &result.Seats, &result.PriceMinor, &result.Currency)
	if err != nil {
		app.publicFailure(w, err)
		return
	}
	if err = tx.QueryRow(r.Context(), "SELECT number FROM record_numbers WHERE tenant_id=$1 AND entity='bookings' AND record_id=$2", company.ID, result.Reference).Scan(&result.RecordNumber); err != nil {
		app.publicFailure(w, err)
		return
	}
	if input.PaymentMethod == "bank_transfer" {
		tokenBytes := make([]byte, 32)
		if _, err = rand.Read(tokenBytes); err != nil {
			app.publicFailure(w, err)
			return
		}
		checkoutToken := base64.RawURLEncoding.EncodeToString(tokenBytes)
		checkoutHash := sha256.Sum256([]byte(checkoutToken))
		var paymentID string
		err = tx.QueryRow(r.Context(), `
			INSERT INTO payments(tenant_id,booking_id,provider,status,amount_minor,currency,idempotency_key,payment_method,checkout_token_hash,provider_payload)
			VALUES($1,$2,'internal','pending',$3,$4,$5,'bank_transfer',$6,jsonb_build_object('checkout','web'))
			RETURNING id::text
		`, company.ID, result.Reference, total, currency, "public:"+result.Reference, checkoutHash[:]).Scan(&paymentID)
		if err != nil {
			app.publicFailure(w, err)
			return
		}
		details := ibanpayment.Details{PaymentID: paymentID, Merchant: merchantName, IBAN: iban, EDRPOU: edrpou, Bank: bankName, AmountMinor: total, Currency: currency}
		result.Payment = &publicPaymentConfirmation{Status: "pending", CheckoutToken: checkoutToken, ExpiresAt: holdExpiresAt, MerchantName: merchantName, IBAN: iban, EDRPOU: edrpou, BankName: bankName, BankMFO: bankMFO, BankEDRPOU: bankEDRPOU, Purpose: ibanpayment.Purpose(paymentID), PaymentURL: ibanpayment.QRURL(details, time.Now())}
	}
	if _, err = tx.Exec(r.Context(), `INSERT INTO public_booking_requests(tenant_id,request_key,request_hash,booking_id) VALUES($1,$2,$3,$4)`, company.ID, input.RequestKey, hash[:], result.Reference); err != nil {
		app.publicFailure(w, err)
		return
	}
	actor, err := ensureSystemActor(r.Context(), tx, company.ID)
	if err != nil {
		app.publicFailure(w, err)
		return
	}
	if _, err = tx.Exec(r.Context(), `INSERT INTO activity_events(tenant_id,actor_membership_id,actor_kind,action,entity_type,entity_id,details) SELECT $1,$2,'system','public_booking_created','booking',$3,jsonb_build_object('source','web','actorLabel','Пассажир · сайт','amountMinor',b.price_minor,'currency',b.currency,'changes',jsonb_build_array(jsonb_build_object('field','status','before',NULL,'after',b.status),jsonb_build_object('field','seats','before',NULL,'after',b.seats))) FROM bookings b WHERE b.id::text=$3 AND b.tenant_id=$1`, company.ID, actor, result.Reference); err != nil {
		app.publicFailure(w, err)
		return
	}
	if err = fillPassengerConfirmation(r.Context(), tx, &result); err != nil {
		app.publicFailure(w, err)
		return
	}
	if err = tx.Commit(r.Context()); err != nil {
		app.publicFailure(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"item": result})
}

type publicPaymentAccess struct {
	Details       ibanpayment.Details
	BookingStatus string
	PaymentStatus string
	ExpiresAt     *time.Time
	PaidAt        *time.Time
}

func (app *application) loadPublicPaymentAccess(ctx context.Context, tenantID, bookingID, token string) (publicPaymentAccess, error) {
	var result publicPaymentAccess
	hash := sha256.Sum256([]byte(token))
	err := app.db.QueryRow(ctx, `
		SELECT payment.id::text,payment.amount_minor,payment.currency,payment.status,booking.status,
			booking.payment_hold_expires_at,payment.paid_at,config.merchant_name,config.iban,config.edrpou,config.bank_name
		FROM payments payment
		JOIN bookings booking ON booking.id=payment.booking_id
		JOIN tenant_payment_configs config ON config.tenant_id=payment.tenant_id
		WHERE payment.tenant_id=$1 AND payment.booking_id=$2 AND payment.checkout_token_hash=$3
		  AND payment.provider='internal' AND payment.payment_method='bank_transfer'
	`, tenantID, bookingID, hash[:]).Scan(&result.Details.PaymentID, &result.Details.AmountMinor, &result.Details.Currency, &result.PaymentStatus, &result.BookingStatus, &result.ExpiresAt, &result.PaidAt, &result.Details.Merchant, &result.Details.IBAN, &result.Details.EDRPOU, &result.Details.Bank)
	return result, err
}

func (app *application) publicPaymentStatus(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	tenant, ok := app.loadTenant(w, r, strings.ToLower(strings.TrimSpace(r.PathValue("slug"))))
	if !ok {
		return
	}
	bookingID, token := strings.TrimSpace(r.PathValue("bookingID")), strings.TrimSpace(r.URL.Query().Get("token"))
	if !publicUUID.MatchString(bookingID) || len(token) < 32 || len(token) > 128 {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "Платіж не знайдено."})
		return
	}
	payment, err := app.loadPublicPaymentAccess(r.Context(), tenant.ID, bookingID, token)
	if errors.Is(err, pgx.ErrNoRows) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "Платіж не знайдено."})
		return
	}
	if err != nil {
		app.publicFailure(w, err)
		return
	}
	if payment.PaymentStatus != "paid" && payment.BookingStatus == "awaiting_payment" && payment.ExpiresAt != nil && !payment.ExpiresAt.After(time.Now()) {
		payment.BookingStatus, payment.PaymentStatus = "expired", "cancelled"
	}
	writeJSON(w, http.StatusOK, map[string]any{"bookingStatus": payment.BookingStatus, "paymentStatus": payment.PaymentStatus, "expiresAt": payment.ExpiresAt, "paidAt": payment.PaidAt})
}

func (app *application) publicPaymentQR(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "private, no-store")
	tenant, ok := app.loadTenant(w, r, strings.ToLower(strings.TrimSpace(r.PathValue("slug"))))
	if !ok {
		return
	}
	bookingID, token := strings.TrimSpace(r.PathValue("bookingID")), strings.TrimSpace(r.URL.Query().Get("token"))
	if !publicUUID.MatchString(bookingID) || len(token) < 32 || len(token) > 128 {
		http.NotFound(w, r)
		return
	}
	payment, err := app.loadPublicPaymentAccess(r.Context(), tenant.ID, bookingID, token)
	if errors.Is(err, pgx.ErrNoRows) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		app.log.Error("load public payment QR", "error", err, "tenant", r.PathValue("slug"))
		http.Error(w, "QR unavailable", http.StatusServiceUnavailable)
		return
	}
	if payment.PaymentStatus != "pending" || payment.BookingStatus != "awaiting_payment" || (payment.ExpiresAt != nil && !payment.ExpiresAt.After(time.Now())) {
		http.Error(w, "Payment expired", http.StatusGone)
		return
	}
	png, err := ibanpayment.PNG(payment.Details, time.Now(), 512)
	if err != nil {
		app.log.Error("generate public payment QR", "error", err, "tenant", r.PathValue("slug"))
		http.Error(w, "QR unavailable", http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Content-Type", "image/png")
	w.Header().Set("Content-Length", strconv.Itoa(len(png)))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(png)
}
