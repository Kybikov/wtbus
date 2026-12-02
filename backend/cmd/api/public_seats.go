package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/jackc/pgx/v5"
	"github.com/vivat-bus/tms/internal/bookingrules"
	"net/http"
	"regexp"
	"strings"
)

// Public search counts only usable configured seats, including layouts not yet snapshotted.
const publicSeatCapacitySQL = `LEAST(t.capacity,COALESCE(
 (SELECT count(*) FILTER(WHERE NOT i.blocked) FROM trip_seat_inventory i WHERE i.trip_id=t.id GROUP BY i.trip_id),
 (SELECT (SELECT count(*) FROM jsonb_array_elements(l.seats) s WHERE NOT COALESCE((s->>'blocked')::boolean,false)) FROM vehicle_seat_layouts l WHERE l.vehicle_id=t.vehicle_id AND l.tenant_id=t.tenant_id AND l.enabled),t.capacity))`

// A numbered seat must remain free throughout the selected interval, not merely
// on its busiest leg (different occupied seats on adjacent legs can fragment it).
const publicSegmentAvailabilitySQL = `GREATEST(0,LEAST(` + publicSeatCapacitySQL + `-` + bookingrules.SegmentOccupiedSQL + `,COALESCE(
 (SELECT count(*) FILTER(WHERE NOT i.blocked AND NOT EXISTS(SELECT 1 FROM booking_seat_assignments a JOIN bookings b ON b.id=a.booking_id WHERE a.trip_id=i.trip_id AND a.seat_id=i.seat_id AND a.leg_from<s.to_stop AND a.leg_to>s.from_stop AND (workflow_status_phase(b.tenant_id,'bookings',b.status) IN ('pending','confirmed') OR (workflow_status_phase(b.tenant_id,'bookings',b.status)='awaiting_payment' AND b.payment_hold_expires_at>now())))) FROM trip_seat_inventory i WHERE i.trip_id=t.id GROUP BY i.trip_id),t.capacity)))`

type siteSeat struct {
	ID             string `json:"id"`
	Label          string `json:"label"`
	Row            int    `json:"row"`
	Column         int    `json:"column"`
	Kind           string `json:"kind"`
	SurchargeMinor int64  `json:"surchargeMinor"`
	Blocked        bool   `json:"blocked"`
	Status         string `json:"status,omitempty"`
}
type siteLayout struct {
	VehicleID string     `json:"vehicleId"`
	Enabled   bool       `json:"enabled"`
	Currency  string     `json:"currency"`
	Seats     []siteSeat `json:"seats"`
}
type publicSeatMap struct {
	Enabled        bool       `json:"enabled"`
	Reason         string     `json:"reason,omitempty"`
	TripID         string     `json:"tripId"`
	VehicleName    string     `json:"vehicleName"`
	Currency       string     `json:"currency"`
	BasePriceMinor int64      `json:"basePriceMinor"`
	AvailableSeats int        `json:"availableSeats"`
	Seats          []siteSeat `json:"seats"`
}

func readSeatMap(ctx context.Context, tx pgx.Tx, tenant, trip, origin, destination string) (publicSeatMap, error) {
	result := publicSeatMap{TripID: trip, Seats: []siteSeat{}}
	var saleable bool
	var capacity int
	err := tx.QueryRow(ctx, `SELECT COALESCE(v.name,''),t.currency,t.capacity,(`+publicSalePredicate+`) FROM trips t LEFT JOIN vehicles v ON v.id=t.vehicle_id AND v.tenant_id=t.tenant_id WHERE t.id=$1 AND t.tenant_id=$2 FOR UPDATE OF t`, trip, tenant).Scan(&result.VehicleName, &result.Currency, &capacity, &saleable)
	if err != nil {
		return result, err
	}
	if !saleable {
		return result, errors.New("Цей рейс недоступний для бронювання.")
	}
	segment, err := bookingrules.FindSegment(ctx, tx, tenant, trip, origin, destination)
	if err != nil {
		return result, err
	}
	from, to := 0, 32767
	if segment.From != nil {
		from = *segment.From
	}
	if segment.To != nil {
		to = *segment.To
	}
	result.BasePriceMinor = segment.Price
	result.AvailableSeats = max(0, capacity-segment.Occupied)
	if _, err = tx.Exec(ctx, `SELECT refresh_trip_seats($1)`, trip); err != nil {
		return result, err
	}
	rows, err := tx.Query(ctx, `SELECT i.seat_id,i.label,i.row_index,i.column_index,i.kind,i.surcharge_minor,i.blocked,i.currency,EXISTS(SELECT 1 FROM booking_seat_assignments a WHERE a.trip_id=i.trip_id AND a.seat_id=i.seat_id AND a.leg_from<$3 AND a.leg_to>$2) FROM trip_seat_inventory i WHERE i.trip_id=$1 ORDER BY i.row_index,i.column_index`, trip, from, to)
	if err != nil {
		return result, err
	}
	defer rows.Close()
	free := 0
	for rows.Next() {
		var s siteSeat
		var currency string
		var occupied bool
		if err = rows.Scan(&s.ID, &s.Label, &s.Row, &s.Column, &s.Kind, &s.SurchargeMinor, &s.Blocked, &currency, &occupied); err != nil {
			return result, err
		}
		s.Status = "available"
		if s.Blocked {
			s.Status = "blocked"
		} else if occupied {
			s.Status = "occupied"
		} else {
			free++
		}
		if currency != result.Currency {
			result.Reason = "Валюта схеми місць відрізняється від валюти рейсу."
		}
		result.Seats = append(result.Seats, s)
	}
	result.Enabled = len(result.Seats) > 0 && result.Reason == ""
	if len(result.Seats) > 0 && free < result.AvailableSeats {
		result.AvailableSeats = free
	}
	if result.Reason != "" {
		result.Seats = []siteSeat{}
	}
	return result, rows.Err()
}
func (app *application) publicSeats(w http.ResponseWriter, r *http.Request) {
	company, ok := app.publicTenant(w, r)
	if !ok {
		return
	}
	trip := r.URL.Query().Get("tripId")
	if !publicUUID.MatchString(trip) {
		http.Error(w, "Оберіть рейс.", 400)
		return
	}
	tx, err := app.db.Begin(r.Context())
	if err != nil {
		app.publicFailure(w, err)
		return
	}
	defer tx.Rollback(r.Context())
	result, err := readSeatMap(r.Context(), tx, company.ID, trip, strings.TrimSpace(r.URL.Query().Get("origin")), strings.TrimSpace(r.URL.Query().Get("destination")))
	if err != nil {
		app.log.Error("public seat map", "error", err)
		http.Error(w, "Рейс або схема місць недоступні.", 409)
		return
	}
	if err = tx.Commit(r.Context()); err != nil {
		app.publicFailure(w, err)
		return
	}
	writeJSON(w, 200, result)
}
func (app *application) seatLayouts(w http.ResponseWriter, r *http.Request) {
	company, ok := app.loadTenant(w, r, r.PathValue("slug"))
	if !ok {
		return
	}
	actor, ok := identityFromContext(r.Context())
	if !ok || actor.TenantID != company.ID {
		http.Error(w, "Forbidden", 403)
		return
	}
	id := r.URL.Query().Get("vehicleId")
	if !publicUUID.MatchString(id) {
		http.Error(w, "Оберіть автомобіль.", 400)
		return
	}
	tx, err := app.db.Begin(r.Context())
	if err != nil {
		app.publicFailure(w, err)
		return
	}
	defer tx.Rollback(r.Context())
	var capacity int
	if err = tx.QueryRow(r.Context(), `SELECT capacity FROM vehicles WHERE id=$1 AND tenant_id=$2 FOR UPDATE`, id, company.ID).Scan(&capacity); err != nil {
		http.Error(w, "Автомобіль не знайдено.", 404)
		return
	}
	result := siteLayout{VehicleID: id, Currency: "EUR", Seats: []siteSeat{}}
	if r.Method == "PUT" {
		d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 65536))
		d.DisallowUnknownFields()
		if d.Decode(&result) != nil || result.VehicleID != id {
			http.Error(w, "Перевірте схему місць.", 400)
			return
		}
		for i := range result.Seats {
			result.Seats[i].Label = strings.TrimSpace(result.Seats[i].Label)
		}
		if err = validateSiteLayout(result, capacity); err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		var before []byte
		if err = tx.QueryRow(r.Context(), `SELECT COALESCE((SELECT jsonb_build_object('enabled',enabled,'currency',currency,'seats',seats) FROM vehicle_seat_layouts WHERE vehicle_id=$1),'{}'::jsonb)`, id).Scan(&before); err != nil {
			app.publicFailure(w, err)
			return
		}
		data, _ := json.Marshal(result.Seats)
		_, err = tx.Exec(r.Context(), `INSERT INTO vehicle_seat_layouts(vehicle_id,tenant_id,enabled,currency,seats) VALUES($1,$2,$3,$4,$5) ON CONFLICT(vehicle_id) DO UPDATE SET enabled=EXCLUDED.enabled,currency=EXCLUDED.currency,seats=EXCLUDED.seats,updated_at=now()`, id, company.ID, result.Enabled, result.Currency, data)
		if err == nil {
			_, err = tx.Exec(r.Context(), `DELETE FROM trip_seat_inventory i USING trips t WHERE i.trip_id=t.id AND t.vehicle_id=$1 AND NOT EXISTS(SELECT 1 FROM booking_seat_assignments a WHERE a.trip_id=t.id)`, id)
		}
		if err == nil {
			// Enabling a layout on an existing service must fit its existing sales.
			rows, e := tx.Query(r.Context(), `SELECT t.id::text FROM trips t WHERE t.vehicle_id=$1 AND t.tenant_id=$2 AND t.ends_at>now() AND EXISTS(SELECT 1 FROM bookings b WHERE b.trip_id=t.id AND (workflow_status_phase(b.tenant_id,'bookings',b.status) IN ('pending','confirmed') OR (workflow_status_phase(b.tenant_id,'bookings',b.status)='awaiting_payment' AND b.payment_hold_expires_at>now()))) ORDER BY t.id`, id, company.ID)
			if e != nil {
				app.publicFailure(w, e)
				return
			}
			trips := []string{}
			for rows.Next() {
				var trip string
				if e = rows.Scan(&trip); e != nil {
					break
				}
				trips = append(trips, trip)
			}
			if e == nil {
				e = rows.Err()
			}
			rows.Close()
			if e != nil {
				app.publicFailure(w, e)
				return
			}
			for _, trip := range trips {
				if _, e = tx.Exec(r.Context(), `SELECT refresh_trip_seats($1)`, trip); e != nil {
					http.Error(w, "Схема не вміщує вже заброньованих пасажирів. Додайте вільні місця.", 409)
					return
				}
			}
		}
		if err == nil {
			after, _ := json.Marshal(result)
			_, err = tx.Exec(r.Context(), `INSERT INTO activity_events(tenant_id,actor_membership_id,actor_kind,action,entity_type,entity_id,details) VALUES($1,$2,'human','vehicle.seat_layout_updated','vehicles',$3,jsonb_build_object('changes',jsonb_build_array(jsonb_build_object('field','seat_layout','before',$4::jsonb,'after',$5::jsonb))))`, company.ID, actor.MembershipID, id, before, after)
		}
	} else {
		var raw []byte
		err = tx.QueryRow(r.Context(), `SELECT enabled,currency,seats FROM vehicle_seat_layouts WHERE vehicle_id=$1 AND tenant_id=$2`, id, company.ID).Scan(&result.Enabled, &result.Currency, &raw)
		if errors.Is(err, pgx.ErrNoRows) {
			err = nil
		} else if err == nil {
			err = json.Unmarshal(raw, &result.Seats)
		}
	}
	if err != nil {
		app.publicFailure(w, err)
		return
	}
	if err = tx.Commit(r.Context()); err != nil {
		app.publicFailure(w, err)
		return
	}
	writeJSON(w, 200, result)
}

var siteSeatID = regexp.MustCompile(`^[A-Za-z0-9_-]{1,40}$`)

func validateSiteLayout(layout siteLayout, capacity int) error {
	if layout.Currency != "UAH" && layout.Currency != "EUR" && layout.Currency != "PLN" && layout.Currency != "USD" {
		return errors.New("Оберіть валюту.")
	}
	if len(layout.Seats) > capacity || len(layout.Seats) > 120 || (layout.Enabled && len(layout.Seats) == 0) {
		return errors.New("Кількість місць має відповідати місткості автомобіля.")
	}
	ids := map[string]bool{}
	positions := map[string]bool{}
	labels := map[string]bool{}
	for _, s := range layout.Seats {
		p := fmt.Sprintf("%d:%d", s.Row, s.Column)
		if !siteSeatID.MatchString(s.ID) || strings.TrimSpace(s.Label) == "" || len(s.Label) > 20 || s.Row < 0 || s.Row > 30 || s.Column < 0 || s.Column > 4 || s.SurchargeMinor < 0 || s.SurchargeMinor > 100000000 || ids[s.ID] || labels[s.Label] || positions[p] || (s.Kind != "standard" && s.Kind != "front" && s.Kind != "extra") {
			return errors.New("Перевірте номери, розташування та доплати місць.")
		}
		ids[s.ID] = true
		labels[s.Label] = true
		positions[p] = true
	}
	return nil
}
func quoteSelectedSeats(ctx context.Context, tx pgx.Tx, tenant string, input publicBookingInput) (int64, []string, error) {
	m, err := readSeatMap(ctx, tx, tenant, input.TripID, input.Origin, input.Destination)
	if err != nil {
		return 0, nil, err
	}
	if !m.Enabled {
		if len(input.SeatIDs) > 0 {
			return 0, nil, errors.New("Вибір місць недоступний.")
		}
		return 0, nil, nil
	}
	if len(input.SeatIDs) != int(input.Seats) {
		return 0, nil, errors.New("Оберіть місце для кожного пасажира.")
	}
	seen := map[string]bool{}
	labels := []string{}
	var surcharge int64
	for _, id := range input.SeatIDs {
		found := false
		for _, s := range m.Seats {
			if s.ID == id && s.Status == "available" && !seen[id] {
				found = true
				labels = append(labels, s.Label)
				surcharge += s.SurchargeMinor
				seen[id] = true
				break
			}
		}
		if !found {
			return 0, nil, errors.New("Обране місце вже зайняте. Оновіть схему місць.")
		}
	}
	return surcharge, labels, nil
}
