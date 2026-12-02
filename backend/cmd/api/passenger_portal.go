package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"github.com/jackc/pgx/v5"
	"golang.org/x/crypto/bcrypt"
	"io"
	"net/http"
	"net/mail"
	"strings"
	"time"
)

type passengerUser struct {
	ID    string `json:"id"`
	Email string `json:"email"`
	Name  string `json:"name"`
}

func siteToken() string {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return base64.RawURLEncoding.EncodeToString(b)
}
func siteJSON(w http.ResponseWriter, r *http.Request, target any) bool {
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16384))
	d.DisallowUnknownFields()
	if d.Decode(target) != nil || d.Decode(&struct{}{}) != io.EOF {
		http.Error(w, "Перевірте введені дані.", 400)
		return false
	}
	return true
}
func (app *application) siteLimit(w http.ResponseWriter, r *http.Request, tenant, key string, limit int64) bool {
	h := sha256.Sum256([]byte(tenant + ":" + key))
	k := "passenger-site:" + hex.EncodeToString(h[:])
	n, err := app.redis.Incr(r.Context(), k).Result()
	if err != nil {
		http.Error(w, "Спробуйте пізніше.", 503)
		return false
	}
	if n == 1 {
		app.redis.Expire(r.Context(), k, 15*time.Minute)
	}
	if n > limit {
		http.Error(w, "Забагато спроб. Спробуйте через 15 хвилин.", 429)
		return false
	}
	return true
}
func (app *application) passengerAuth(w http.ResponseWriter, r *http.Request) {
	company, ok := app.loadTenant(w, r, r.PathValue("slug"))
	if !ok {
		return
	}
	var input struct {
		Email    string `json:"email"`
		Password string `json:"password"`
		Name     string `json:"name"`
	}
	if !siteJSON(w, r, &input) {
		return
	}
	input.Email = strings.ToLower(strings.TrimSpace(input.Email))
	input.Name = strings.TrimSpace(input.Name)
	if !app.siteLimit(w, r, company.ID, "auth:"+input.Email, 20) || !app.siteLimit(w, r, company.ID, "auth-total", 500) {
		return
	}
	addr, err := mail.ParseAddress(input.Email)
	if err != nil || addr.Address != input.Email || len(input.Email) > 254 || len(input.Password) < 12 || len(input.Password) > 72 {
		http.Error(w, "Вкажіть email і пароль від 12 до 72 символів.", 400)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	u := passengerUser{Email: input.Email, Name: input.Name}
	if strings.HasSuffix(r.URL.Path, "/register") {
		if len(input.Name) < 1 || len(input.Name) > 120 {
			http.Error(w, "Вкажіть ім’я.", 400)
			return
		}
		hash, err := bcrypt.GenerateFromPassword([]byte(input.Password), bcrypt.DefaultCost)
		if err != nil {
			app.publicFailure(w, err)
			return
		}
		err = app.db.QueryRow(r.Context(), `INSERT INTO passenger_accounts(tenant_id,email,name,password_hash) VALUES($1,$2,$3,$4) ON CONFLICT(tenant_id,email) DO NOTHING RETURNING id::text`, company.ID, u.Email, u.Name, string(hash)).Scan(&u.ID)
		if err != nil {
			http.Error(w, "Не вдалося створити обліковий запис. Спробуйте увійти.", 409)
			return
		}
	} else {
		var hash string
		err = app.db.QueryRow(r.Context(), `SELECT id::text,name,password_hash FROM passenger_accounts WHERE tenant_id=$1 AND email=$2`, company.ID, u.Email).Scan(&u.ID, &u.Name, &hash)
		if err != nil {
			hash = "$2a$10$7EqJtq98hPqEX7fNZaFWoOhiN.aqjXxZRQsJQ5R23f3I5cYH5Cw2K"
		}
		check := bcrypt.CompareHashAndPassword([]byte(hash), []byte(input.Password))
		if err != nil || check != nil {
			http.Error(w, "Невірний email або пароль.", 401)
			return
		}
	}
	token := siteToken()
	hash := sha256.Sum256([]byte(token))
	expires := time.Now().Add(30 * 24 * time.Hour)
	if _, err = app.db.Exec(r.Context(), `INSERT INTO passenger_sessions(token_hash,account_id,expires_at) VALUES($1,$2,$3)`, hash[:], u.ID, expires); err != nil {
		app.publicFailure(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"token": token, "expiresAt": expires, "user": u})
}
func (app *application) passengerIdentity(w http.ResponseWriter, r *http.Request, tenant string) (passengerUser, bool) {
	var u passengerUser
	auth := r.Header.Get("Authorization")
	if !strings.HasPrefix(auth, "Bearer ") || len(auth) > 140 {
		http.Error(w, "Увійдіть у кабінет.", 401)
		return u, false
	}
	hash := sha256.Sum256([]byte(strings.TrimPrefix(auth, "Bearer ")))
	err := app.db.QueryRow(r.Context(), `SELECT a.id::text,a.email,a.name FROM passenger_sessions s JOIN passenger_accounts a ON a.id=s.account_id WHERE s.token_hash=$1 AND s.expires_at>now() AND a.tenant_id=$2`, hash[:], tenant).Scan(&u.ID, &u.Email, &u.Name)
	if err != nil {
		http.Error(w, "Увійдіть у кабінет.", 401)
		return u, false
	}
	return u, true
}
func (app *application) passengerPortal(w http.ResponseWriter, r *http.Request) {
	// Paid travel history remains accessible when the operator's sales subscription is inactive.
	company, ok := app.loadTenant(w, r, r.PathValue("slug"))
	if !ok {
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	u, ok := app.passengerIdentity(w, r, company.ID)
	if !ok {
		return
	}
	switch {
	case strings.HasSuffix(r.URL.Path, "/me"):
		writeJSON(w, 200, map[string]any{"user": u})
	case strings.HasSuffix(r.URL.Path, "/logout"):
		hash := sha256.Sum256([]byte(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")))
		_, err := app.db.Exec(r.Context(), `DELETE FROM passenger_sessions WHERE token_hash=$1`, hash[:])
		if err != nil {
			app.publicFailure(w, err)
			return
		}
		writeJSON(w, 200, map[string]bool{"ok": true})
	case strings.HasSuffix(r.URL.Path, "/claim"):
		var input struct {
			BookingID  string `json:"bookingId"`
			ClaimToken string `json:"claimToken"`
		}
		if !siteJSON(w, r, &input) {
			return
		}
		if !app.siteLimit(w, r, company.ID, "claim:"+u.ID, 30) {
			return
		}
		if !publicUUID.MatchString(input.BookingID) || len(input.ClaimToken) != 43 {
			http.Error(w, "Перевірте посилання бронювання.", 400)
			return
		}
		tag, err := app.db.Exec(r.Context(), `UPDATE passenger_booking_claims c SET account_id=$1,claimed_at=COALESCE(claimed_at,now()) FROM bookings b WHERE c.booking_id=b.id AND b.tenant_id=$2 AND c.booking_id=$3 AND c.claim_token=$4 AND (c.account_id IS NULL OR c.account_id=$1)`, u.ID, company.ID, input.BookingID, input.ClaimToken)
		if err != nil {
			app.publicFailure(w, err)
			return
		}
		if tag.RowsAffected() != 1 {
			http.Error(w, "Не вдалося додати бронювання. Перевірте підтвердження.", 404)
			return
		}
		writeJSON(w, 200, map[string]bool{"ok": true})
	case strings.HasSuffix(r.URL.Path, "/bookings"):
		app.passengerHistory(w, r, company.ID, u.ID, company.Timezone)
	}
}
func fillPassengerConfirmation(ctx context.Context, tx pgx.Tx, result *publicConfirmation) error {
	err := tx.QueryRow(ctx, `INSERT INTO passenger_booking_claims(booking_id,claim_token) VALUES($1,$2) ON CONFLICT(booking_id) DO UPDATE SET booking_id=EXCLUDED.booking_id RETURNING claim_token`, result.Reference, siteToken()).Scan(&result.ClaimToken)
	if err != nil {
		return err
	}
	result.SeatLabels = []string{}
	rows, err := tx.Query(ctx, `SELECT i.label FROM booking_seat_assignments a JOIN trip_seat_inventory i ON i.trip_id=a.trip_id AND i.seat_id=a.seat_id WHERE a.booking_id=$1 ORDER BY i.row_index,i.column_index`, result.Reference)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var label string
		if err = rows.Scan(&label); err != nil {
			return err
		}
		result.SeatLabels = append(result.SeatLabels, label)
	}
	if err = rows.Err(); err != nil {
		return err
	}
	return tx.QueryRow(ctx, `SELECT COALESCE((custom_data->>'seat_surcharge_minor')::bigint,0) FROM bookings WHERE id=$1`, result.Reference).Scan(&result.SeatSurchargeMinor)
}
func (app *application) passengerHistory(w http.ResponseWriter, r *http.Request, tenant, account, timezone string) {
	rows, err := app.db.Query(r.Context(), `SELECT b.id::text,COALESCE(n.number,''),b.status,t.status,COALESCE(b.segment_origin,t.origin_name),COALESCE(b.segment_destination,t.destination_name),booking_departure_time(t,b),CASE WHEN b.segment_to<=jsonb_array_length(t.itinerary->'stops') THEN t.starts_at+make_interval(mins=>(t.itinerary->'stops'->(b.segment_to-1)->>'minutes')::int) ELSE t.ends_at END,COALESCE(b.segment_pickup,t.navigation->>'startLabel',''),COALESCE(b.segment_dropoff,t.navigation->>'endLabel',''),b.seats,b.price_minor,b.currency,b.custom_data,COALESCE((SELECT sum(p.amount_minor) FROM payments p WHERE p.booking_id=b.id AND p.status='paid' AND p.currency=b.currency),0)+COALESCE((SELECT cash_minor FROM driver_booking_checkins ci WHERE ci.booking_id=b.id AND ci.tenant_id=b.tenant_id),0),COALESCE(b.custom_data->'seat_labels',(SELECT jsonb_agg(i.label ORDER BY i.row_index,i.column_index) FROM booking_seat_assignments a JOIN trip_seat_inventory i ON i.trip_id=a.trip_id AND i.seat_id=a.seat_id WHERE a.booking_id=b.id),'[]'::jsonb) FROM passenger_booking_claims c JOIN bookings b ON b.id=c.booking_id JOIN trips t ON t.id=b.trip_id AND t.tenant_id=b.tenant_id LEFT JOIN record_numbers n ON n.record_id=b.id AND n.tenant_id=b.tenant_id AND n.entity='bookings' WHERE c.account_id=$1 AND b.tenant_id=$2 ORDER BY t.starts_at DESC LIMIT 200`, account, tenant)
	if err != nil {
		app.publicFailure(w, err)
		return
	}
	defer rows.Close()
	items := []map[string]any{}
	for rows.Next() {
		var id, number, status, tripStatus, origin, destination, pickup, dropoff, currency string
		var starts, ends time.Time
		var seats int
		var price, paid int64
		var raw, labels []byte
		if err = rows.Scan(&id, &number, &status, &tripStatus, &origin, &destination, &starts, &ends, &pickup, &dropoff, &seats, &price, &currency, &raw, &paid, &labels); err != nil {
			app.publicFailure(w, err)
			return
		}
		custom := map[string]any{}
		json.Unmarshal(raw, &custom)
		seatLabels := []string{}
		json.Unmarshal(labels, &seatLabels)
		if seatLabels == nil {
			seatLabels = []string{}
		}
		passengers := []publicPassenger{}
		passengerJSON, _ := json.Marshal(custom["passengers"])
		_ = json.Unmarshal(passengerJSON, &passengers)
		if passengers == nil {
			passengers = []publicPassenger{}
		}
		outstanding := price - paid
		if outstanding < 0 {
			outstanding = 0
		}
		items = append(items, map[string]any{"id": id, "recordNumber": number, "status": status, "tripStatus": tripStatus, "origin": origin, "destination": destination, "startsAt": starts, "endsAt": ends, "pickup": pickup, "dropoff": dropoff, "timezone": timezone, "seats": seats, "seatLabels": seatLabels, "priceMinor": price, "currency": currency, "paidMinor": paid, "outstandingMinor": outstanding, "passengers": passengers, "paymentMethod": custom["payment_method"]})
	}
	if err = rows.Err(); err != nil {
		app.publicFailure(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"items": items})
}
