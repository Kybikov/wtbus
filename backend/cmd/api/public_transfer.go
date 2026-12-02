package main

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"github.com/jackc/pgx/v5"
	"net/http"
	"strings"
	"time"
)

func (app *application) publicTransferRequest(w http.ResponseWriter, r *http.Request) {
	company, ok := app.publicTenant(w, r)
	if !ok {
		return
	}
	var input struct {
		Name          string `json:"name"`
		Phone         string `json:"phone"`
		Origin        string `json:"origin"`
		Destination   string `json:"destination"`
		DepartureDate string `json:"departureDate"`
		Passengers    int    `json:"passengers"`
		Comment       string `json:"comment"`
		RequestID     string `json:"requestId"`
	}
	if !siteJSON(w, r, &input) {
		return
	}
	input.Name = strings.TrimSpace(input.Name)
	input.Phone = normalizePhone(input.Phone)
	input.Origin = strings.TrimSpace(input.Origin)
	input.Destination = strings.TrimSpace(input.Destination)
	input.Comment = strings.TrimSpace(input.Comment)
	loc, err := time.LoadLocation(company.Timezone)
	if err != nil {
		loc = time.UTC
	}
	departure, err := time.ParseInLocation("2006-01-02", input.DepartureDate, loc)
	now := time.Now().In(loc)
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, loc)
	if err != nil || departure.Before(today) || departure.After(today.AddDate(2, 0, 0)) || len(input.Name) < 2 || len(input.Name) > 160 || len(input.Phone) < 8 || len(input.Phone) > 20 || !strings.HasPrefix(input.Phone, "+") || len(input.Origin) < 2 || len(input.Origin) > 120 || len(input.Destination) < 2 || len(input.Destination) > 120 || input.Passengers < 1 || input.Passengers > 20 || len(input.Comment) > 2000 || !publicUUID.MatchString(input.RequestID) {
		http.Error(w, "Перевірте дату, маршрут і контактні дані.", 400)
		return
	}
	if !app.siteLimit(w, r, company.ID, "transfer:"+input.Phone, 10) || !app.siteLimit(w, r, company.ID, "transfer-total", 200) {
		return
	}
	raw, _ := json.Marshal(input)
	hash := sha256.Sum256(raw)
	tx, err := app.db.Begin(r.Context())
	if err != nil {
		app.publicFailure(w, err)
		return
	}
	defer tx.Rollback(r.Context())
	if _, err = tx.Exec(r.Context(), `SELECT pg_advisory_xact_lock(hashtextextended($1,0))`, company.ID+input.RequestID); err != nil {
		app.publicFailure(w, err)
		return
	}
	var id string
	var previous []byte
	err = tx.QueryRow(r.Context(), `SELECT request_id::text,request_hash FROM public_transfer_requests WHERE tenant_id=$1 AND request_key=$2`, company.ID, input.RequestID).Scan(&id, &previous)
	if err == nil {
		if string(previous) != string(hash[:]) {
			http.Error(w, "Заявка вже надіслана з іншими даними.", 409)
			return
		}
		writeJSON(w, 200, map[string]any{"id": id, "status": "new"})
		return
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		app.publicFailure(w, err)
		return
	}
	var customer string
	err = tx.QueryRow(r.Context(), `INSERT INTO customers(tenant_id,full_name,phone_e164) VALUES($1,$2,$3) ON CONFLICT(tenant_id,phone_e164) DO UPDATE SET phone_e164=EXCLUDED.phone_e164 RETURNING id::text`, company.ID, input.Name, input.Phone).Scan(&customer)
	if err != nil {
		app.publicFailure(w, err)
		return
	}
	err = tx.QueryRow(r.Context(), `INSERT INTO individual_transfer_requests(tenant_id,customer_id,origin_name,destination_name,requested_departure_at,passenger_name,passenger_phone_e164,seats,comment) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9) RETURNING id::text`, company.ID, customer, input.Origin, input.Destination, departure, input.Name, input.Phone, input.Passengers, input.Comment).Scan(&id)
	if err != nil {
		app.publicFailure(w, err)
		return
	}
	_, err = tx.Exec(r.Context(), `INSERT INTO public_transfer_requests VALUES($1,$2,$3,$4)`, company.ID, input.RequestID, hash[:], id)
	if err != nil {
		app.publicFailure(w, err)
		return
	}
	actor, err := ensureSystemActor(r.Context(), tx, company.ID)
	if err != nil {
		app.publicFailure(w, err)
		return
	}
	_, err = tx.Exec(r.Context(), `INSERT INTO activity_events(tenant_id,actor_membership_id,actor_kind,action,entity_type,entity_id,details) VALUES($1,$2,'system','public_transfer_requested','request',$3,'{"source":"web","actorLabel":"Пасажир · сайт"}')`, company.ID, actor, id)
	if err != nil {
		app.publicFailure(w, err)
		return
	}
	if err = tx.Commit(r.Context()); err != nil {
		app.publicFailure(w, err)
		return
	}
	writeJSON(w, 201, map[string]any{"id": id, "status": "new"})
}
