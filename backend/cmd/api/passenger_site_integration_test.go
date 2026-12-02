package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"io"
	"log/slog"
	"net/http/httptest"
	"os"
	"sync"
	"testing"
	"time"
)

type siteTest struct {
	app                             *application
	t                               *testing.T
	tenant, trip, vehicle, customer string
}

func newSiteTest(t *testing.T) *siteTest {
	db := deliveryTestDatabase(t)
	cache := redis.NewClient(&redis.Options{Addr: miniredis.RunT(t).Addr()})
	t.Cleanup(func() { cache.Close() })
	f := &siteTest{t: t, app: &application{db: db, redis: cache, log: slog.New(slog.NewTextHandler(io.Discard, nil))}}
	f.tenant = f.row(`INSERT INTO tenants(slug,name) VALUES('site-test','Vivat') RETURNING id::text`)
	f.vehicle = f.row(`INSERT INTO vehicles(tenant_id,name,registration_number,vehicle_class,capacity) VALUES($1,'Sprinter','SITE-TEST','bus',3) RETURNING id::text`, f.tenant)
	f.trip = f.row(`INSERT INTO trips(tenant_id,vehicle_id,kind,status,origin_name,destination_name,starts_at,ends_at,capacity,price_minor,currency) VALUES($1,$2,'regular','new','Kyiv','Berlin',now()+interval '10 days',now()+interval '11 days',3,10000,'EUR') RETURNING id::text`, f.tenant, f.vehicle)
	f.customer = f.row(`INSERT INTO customers(tenant_id,full_name,phone_e164) VALUES($1,'Legacy passenger','+380501111111') RETURNING id::text`, f.tenant)
	_, err := db.Exec(context.Background(), `INSERT INTO vehicle_seat_layouts(vehicle_id,tenant_id,enabled,currency,seats) VALUES($1,$2,true,'EUR','[{"id":"1","label":"1","row":0,"column":0,"kind":"front","surchargeMinor":2000,"blocked":false},{"id":"2","label":"2","row":1,"column":0,"kind":"standard","surchargeMinor":0,"blocked":false},{"id":"3","label":"3","row":1,"column":1,"kind":"standard","surchargeMinor":0,"blocked":false}]')`, f.vehicle, f.tenant)
	if err != nil {
		t.Fatal(err)
	}
	return f
}
func (f *siteTest) row(sql string, args ...any) string {
	f.t.Helper()
	var id string
	if err := f.app.db.QueryRow(context.Background(), sql, args...).Scan(&id); err != nil {
		f.t.Fatal(err)
	}
	return id
}
func (f *siteTest) call(method, path string, body any, token string, want int) map[string]any {
	f.t.Helper()
	raw, _ := json.Marshal(body)
	r := httptest.NewRequest(method, "/api/v1/public/site-test"+path, bytes.NewReader(raw))
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	w := httptest.NewRecorder()
	f.app.routes().ServeHTTP(w, r)
	if w.Code != want {
		f.t.Fatalf("%s %s: got %d want %d body %s", method, path, w.Code, want, w.Body.String())
	}
	var result map[string]any
	json.Unmarshal(w.Body.Bytes(), &result)
	return result
}
func (f *siteTest) booking(key, phone, seat string, total int64) map[string]any {
	return map[string]any{"requestKey": key, "tripId": f.trip, "quotedPriceMinor": 10000, "seats": 1, "passengerPhone": phone, "passengers": []any{map[string]string{"firstName": "Ivan", "lastName": "Test", "birthDate": "1990-01-01"}}, "paymentMethod": "cash_on_boarding", "customData": map[string]any{}, "consent": true, "seatIds": []string{seat}, "expectedTotalMinor": total}
}
func TestPublicSeatBookingAtomic(t *testing.T) {
	f := newSiteTest(t)
	ctx := context.Background()
	m := f.call("GET", "/seats?tripId="+f.trip, nil, "", 200)
	if m["enabled"] != true || m["availableSeats"] != float64(3) {
		t.Fatal(m)
	}
	// The same seat cannot be sold by concurrent public checkouts.
	var wg sync.WaitGroup
	codes := make(chan int, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			body := f.booking(fmt.Sprintf("10000000-0000-4000-8000-%012d", i+1), fmt.Sprintf("+38050222222%d", i), "1", 12000)
			raw, _ := json.Marshal(body)
			r := httptest.NewRequest("POST", "/api/v1/public/site-test/bookings", bytes.NewReader(raw))
			w := httptest.NewRecorder()
			f.app.routes().ServeHTTP(w, r)
			codes <- w.Code
			if w.Code != 201 && w.Code != 409 {
				t.Errorf("checkout %d %s", w.Code, w.Body.String())
			}
		}(i)
	}
	wg.Wait()
	close(codes)
	success, conflict := 0, 0
	for c := range codes {
		if c == 201 {
			success++
		}
		if c == 409 {
			conflict++
		}
	}
	if success != 1 || conflict != 1 {
		t.Fatalf("success %d conflicts %d", success, conflict)
	}
	id := f.row(`SELECT id::text FROM bookings WHERE tenant_id=$1`, f.tenant)
	var amount int64
	if err := f.app.db.QueryRow(ctx, `SELECT price_minor FROM bookings WHERE id=$1`, id).Scan(&amount); err != nil || amount != 12000 {
		t.Fatalf("surcharge %d %v", amount, err)
	}
	// Legacy channel gets a real available seat with no unrequested premium.
	legacy := f.row(`INSERT INTO bookings(tenant_id,trip_id,customer_id,status,seats,price_minor,currency) VALUES($1,$2,$3,'confirmed',1,10000,'EUR') RETURNING id::text`, f.tenant, f.trip, f.customer)
	if got := f.row(`SELECT seat_id FROM booking_seat_assignments WHERE booking_id=$1`, legacy); got != "2" {
		t.Fatal(got)
	}
	if _, err := f.app.db.Exec(ctx, `UPDATE trips SET capacity=2 WHERE id=$1`, f.trip); err == nil {
		t.Fatal("reserved capacity edited")
	}
	if _, err := f.app.db.Exec(ctx, `UPDATE bookings SET status='cancelled' WHERE id=$1`, id); err != nil {
		t.Fatal(err)
	}
	m = f.call("GET", "/seats?tripId="+f.trip, nil, "", 200)
	if m["availableSeats"] != float64(2) {
		t.Fatal(m)
	}
	body := f.booking("20000000-0000-4000-8000-000000000001", "+380503333333", "1", 12000)
	result := f.call("POST", "/bookings", body, "", 201)["item"].(map[string]any)
	repeat := f.call("POST", "/bookings", body, "", 200)["item"].(map[string]any)
	if result["claimToken"] != repeat["claimToken"] || len(result["claimToken"].(string)) != 43 {
		t.Fatal("claim capability not stable")
	}
	f.call("POST", "/bookings", f.booking("30000000-0000-4000-8000-000000000001", "+380504444444", "3", 1), "", 409)
}
func TestPublicSeatExpiryAndSnapshot(t *testing.T) {
	f := newSiteTest(t)
	ctx := context.Background()
	hold := f.row(`INSERT INTO bookings(tenant_id,trip_id,customer_id,status,seats,price_minor,currency,payment_hold_expires_at,custom_data) VALUES($1,$2,$3,'awaiting_payment',1,12000,'EUR',now()+interval '1 minute','{"seat_ids":["1"]}') RETURNING id::text`, f.tenant, f.trip, f.customer)
	_, err := f.app.db.Exec(ctx, `UPDATE vehicle_seat_layouts SET seats=jsonb_set(seats,'{0,label}','"CHANGED"') WHERE vehicle_id=$1`, f.vehicle)
	if err != nil {
		t.Fatal(err)
	}
	if got := f.row(`SELECT label FROM trip_seat_inventory WHERE trip_id=$1 AND seat_id='1'`, f.trip); got != "1" {
		t.Fatal("snapshot mutated")
	}
	_, err = f.app.db.Exec(ctx, `UPDATE bookings SET payment_hold_expires_at=now()-interval '1 minute' WHERE id=$1`, hold)
	if err != nil {
		t.Fatal(err)
	}
	m := f.call("GET", "/seats?tripId="+f.trip, nil, "", 200)
	if m["availableSeats"] != float64(3) {
		t.Fatal(m)
	}
	// Cross-tenant IDs never reveal seats.
	other := f.row(`INSERT INTO tenants(slug,name) VALUES('other-site','Other') RETURNING id::text`)
	_ = other
	r := httptest.NewRequest("GET", "/api/v1/public/other-site/seats?tripId="+f.trip, nil)
	w := httptest.NewRecorder()
	f.app.routes().ServeHTTP(w, r)
	if w.Code != 409 {
		t.Fatal(w.Code)
	}
}
func TestPassengerPortalIsolationAndClaims(t *testing.T) {
	f := newSiteTest(t)
	registered := f.call("POST", "/portal/register", map[string]string{"email": "ivan@example.test", "password": "Long-password-123", "name": "Ivan"}, "", 200)
	token := registered["token"].(string)
	f.call("GET", "/portal/me", nil, token, 200)
	f.call("POST", "/portal/login", map[string]string{"email": "ivan@example.test", "password": "Wrong-password-123"}, "", 401)
	before := f.call("GET", "/portal/bookings", nil, token, 200)
	if len(before["items"].([]any)) != 0 {
		t.Fatal(before)
	}
	result := f.call("POST", "/bookings", f.booking("40000000-0000-4000-8000-000000000001", "+380505555555", "1", 12000), "", 201)["item"].(map[string]any)
	claim := map[string]any{"bookingId": result["reference"], "claimToken": result["claimToken"]}
	if _, err := f.app.db.Exec(context.Background(), `INSERT INTO driver_booking_checkins(tenant_id,booking_id,cash_minor) VALUES($1,$2,12000)`, f.tenant, result["reference"]); err != nil {
		t.Fatal(err)
	}
	if _, err := f.app.db.Exec(context.Background(), `UPDATE trips SET navigation='{"startLabel":"Kyiv station","endLabel":"Berlin station"}' WHERE id=$1`, f.trip); err != nil {
		t.Fatal(err)
	}

	f.call("POST", "/portal/claim", claim, token, 200)
	history := f.call("GET", "/portal/bookings", nil, token, 200)
	if len(history["items"].([]any)) != 1 {
		t.Fatal(history)
	}
	item := history["items"].([]any)[0].(map[string]any)
	if item["paidMinor"] != float64(12000) || item["outstandingMinor"] != float64(0) || item["pickup"] != "Kyiv station" {
		t.Fatal("cash receipt or pickup missing", item)
	}
	f.row(`INSERT INTO tenants(slug,name) VALUES('private-other','Other tenant') RETURNING id::text`)
	otherRequest := httptest.NewRequest("GET", "/api/v1/public/private-other/portal/bookings", nil)
	otherRequest.Header.Set("Authorization", "Bearer "+token)
	otherResponse := httptest.NewRecorder()
	f.app.routes().ServeHTTP(otherResponse, otherRequest)
	if otherResponse.Code != 401 {
		t.Fatal("session crossed tenant", otherResponse.Code)
	}

	second := f.call("POST", "/portal/register", map[string]string{"email": "other@example.test", "password": "Long-password-456", "name": "Other"}, "", 200)["token"].(string)
	f.call("POST", "/portal/claim", claim, second, 404)
	if len(f.call("GET", "/portal/bookings", nil, second, 200)["items"].([]any)) != 0 {
		t.Fatal("leaked history")
	}
	f.call("POST", "/portal/logout", nil, token, 200)
	f.call("GET", "/portal/me", nil, token, 401)
	f.call("POST", "/portal/login", map[string]string{"email": "ivan@example.test", "password": "Long-password-123"}, "", 200)
}
func TestPassengerPortalTransferRequest(t *testing.T) {
	f := newSiteTest(t)
	input := map[string]any{"requestId": "50000000-0000-4000-8000-000000000001", "name": "Test Passenger", "phone": "+380506666666", "origin": "Kyiv", "destination": "Warsaw", "departureDate": time.Now().AddDate(0, 0, 20).Format("2006-01-02"), "passengers": 2, "comment": "Two bags"}
	first := f.call("POST", "/transfer-requests", input, "", 201)
	second := f.call("POST", "/transfer-requests", input, "", 200)
	if first["id"] != second["id"] {
		t.Fatal("duplicate enquiry")
	}
	if got := f.row(`SELECT status FROM individual_transfer_requests WHERE id=$1 AND tenant_id=$2`, first["id"], f.tenant); got != "new" {
		t.Fatal(got)
	}
	input["passengers"] = 3
	f.call("POST", "/transfer-requests", input, "", 409)
	if _, err := f.app.db.Exec(context.Background(), `UPDATE tenants SET timezone='Europe/Kyiv' WHERE id=$1`, f.tenant); err != nil {
		t.Fatal(err)
	}
	loc, err := time.LoadLocation("Europe/Kyiv")
	if err != nil {
		t.Fatal(err)
	}
	input["requestId"] = "50000000-0000-4000-8000-000000000002"
	input["departureDate"] = time.Now().In(loc).Format("2006-01-02")
	f.call("POST", "/transfer-requests", input, "", 201)
}
func TestPublicSeatAdminLayoutAndPassengerAppend(t *testing.T) {
	f := newSiteTest(t)
	ctx := context.Background()
	user := f.row(`INSERT INTO users(email,display_name) VALUES('seat-owner@example.test','Seat owner') RETURNING id::text`)
	member := f.row(`INSERT INTO memberships(tenant_id,user_id,role) VALUES($1,$2,'owner') RETURNING id::text`, f.tenant, user)
	actor := identity{TenantID: f.tenant, TenantSlug: "site-test", MembershipID: member, UserID: user, Role: "owner"}
	session, err := f.app.createSession(ctx, actor)
	if err != nil {
		t.Fatal(err)
	}
	staffCall := func(method, path string, body any, want int) map[string]any {
		t.Helper()
		raw, _ := json.Marshal(body)
		r := httptest.NewRequest(method, "/api/v1/tenants/site-test"+path, bytes.NewReader(raw))
		r.Header.Set("Authorization", "Bearer "+session.SessionToken)
		w := httptest.NewRecorder()
		f.app.routes().ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("staff %s %s => %d %s", method, path, w.Code, w.Body.String())
		}
		var result map[string]any
		json.Unmarshal(w.Body.Bytes(), &result)
		return result
	}
	layout := staffCall("GET", "/seat-layouts?vehicleId="+f.vehicle, nil, 200)
	booking := f.call("POST", "/bookings", f.booking("60000000-0000-4000-8000-000000000001", "+380507777777", "1", 12000), "", 201)["item"].(map[string]any)
	layout["seats"].([]any)[0].(map[string]any)["label"] = "A1"
	staffCall("PUT", "/seat-layouts?vehicleId="+f.vehicle, layout, 200)
	if got := f.row(`SELECT label FROM trip_seat_inventory WHERE trip_id=$1 AND seat_id='1'`, f.trip); got != "1" {
		t.Fatal("layout edit corrupted reserved snapshot")
	}
	path := "/bookings/" + booking["reference"].(string) + "/passengers"
	added := staffCall("POST", path, map[string]any{"expectedSeats": 1, "passenger": map[string]string{"firstName": "Anna", "lastName": "Test", "phone": "+380507777778", "birthDate": "1992-02-02"}}, 200)
	if added["priceMinor"] != float64(22000) {
		t.Fatalf("premium duplicated while adding passenger: %v", added)
	}
	if got := f.row(`SELECT count(*)::text FROM booking_seat_assignments WHERE booking_id=$1`, booking["reference"]); got != "2" {
		t.Fatal("passenger seat not allocated", got)
	}
	layout["seats"].([]any)[1].(map[string]any)["id"] = "1"
	staffCall("PUT", "/seat-layouts?vehicleId="+f.vehicle, layout, 400)
}

func TestPassengerPortalMigrationRoundTrip(t *testing.T) {
	db := deliveryTestDatabase(t)
	ctx := context.Background()
	for _, path := range []string{"../../migrations/000061_passenger_site.down.sql", "../../migrations/000061_passenger_site.up.sql"} {
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = db.Exec(ctx, string(raw)); err != nil {
			t.Fatalf("%s: %v", path, err)
		}
	}
	var count int
	if err := db.QueryRow(ctx, `SELECT count(*) FROM passenger_accounts`).Scan(&count); err != nil {
		t.Fatal(err)
	}
}
func TestPublicSeatCurrencyMismatchAndLegacy(t *testing.T) {
	f := newSiteTest(t)
	ctx := context.Background()
	if _, err := f.app.db.Exec(ctx, `UPDATE vehicle_seat_layouts SET currency='PLN' WHERE vehicle_id=$1`, f.vehicle); err != nil {
		t.Fatal(err)
	}
	m := f.call("GET", "/seats?tripId="+f.trip, nil, "", 200)
	if m["enabled"] != false || len(m["seats"].([]any)) != 0 || m["currency"] != "EUR" || m["reason"] == nil {
		t.Fatal("wrong-currency premium exposed", m)
	}
	f.call("POST", "/bookings", f.booking("70000000-0000-4000-8000-000000000001", "+380508888888", "1", 12000), "", 409)
	// Quantity-only legacy checkout remains valid and receives automatic allocation, without currency conversion.
	input := f.booking("70000000-0000-4000-8000-000000000002", "+380508888889", "1", 10000)
	delete(input, "seatIds")
	item := f.call("POST", "/bookings", input, "", 201)["item"].(map[string]any)
	if item["priceMinor"] != float64(10000) || item["seatSurchargeMinor"] != float64(0) {
		t.Fatal(item)
	}
	var raw []byte
	if err := f.app.db.QueryRow(ctx, `SELECT custom_data FROM bookings WHERE id=$1`, item["reference"]).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(raw, []byte(item["claimToken"].(string))) {
		t.Fatal("claim capability leaked through staff custom data")
	}
}
func TestPublicSeatSegmentsReuseAndAuthoritativeFare(t *testing.T) {
	f := newSiteTest(t)
	ctx := context.Background()
	_, err := f.app.db.Exec(ctx, `UPDATE trips SET itinerary='{"stops":[{"city":"Warsaw","address":"Warsaw station","minutes":120}],"fares":[{"from":0,"to":1,"priceMinor":4000},{"from":1,"to":2,"priceMinor":6000}]}' WHERE id=$1`, f.trip)
	if err != nil {
		t.Fatal(err)
	}
	book := func(key, phone, seat, origin, destination string, base, total int64, want int) map[string]any {
		input := f.booking(key, phone, seat, total)
		input["origin"] = origin
		input["destination"] = destination
		input["quotedPriceMinor"] = base
		result := f.call("POST", "/bookings", input, "", want)
		if want == 201 {
			return result["item"].(map[string]any)
		}
		return result
	}
	mapFor := func(origin, destination string) map[string]any {
		return f.call("GET", "/seats?tripId="+f.trip+"&origin="+origin+"&destination="+destination, nil, "", 200)
	}
	first := book("81000000-0000-4000-8000-000000000001", "+380509111111", "1", "Kyiv", "Warsaw", 4000, 6000, 201)
	m := mapFor("Warsaw", "Berlin")
	if m["basePriceMinor"] != float64(6000) || m["seats"].([]any)[0].(map[string]any)["status"] != "available" {
		t.Fatal("later leg should be free at segment fare", m)
	}
	second := book("81000000-0000-4000-8000-000000000002", "+380509111112", "1", "Warsaw", "Berlin", 6000, 8000, 201)
	if second["priceMinor"] != float64(8000) {
		t.Fatal(second)
	}
	book("81000000-0000-4000-8000-000000000003", "+380509111113", "1", "Warsaw", "Berlin", 6000, 8000, 409)
	// Different seats occupied on adjacent legs leave no continuous full-journey seat.
	book("81000000-0000-4000-8000-000000000004", "+380509111114", "2", "Warsaw", "Berlin", 6000, 6000, 201)
	book("81000000-0000-4000-8000-000000000005", "+380509111115", "3", "Kyiv", "Warsaw", 4000, 4000, 201)
	if got := mapFor("Kyiv", "Berlin")["availableSeats"]; got != float64(0) {
		t.Fatal("fragmented through seat sold", got)
	}
	var departure time.Time
	if err = f.app.db.QueryRow(ctx, `SELECT starts_at FROM trips WHERE id=$1`, f.trip).Scan(&departure); err != nil {
		t.Fatal(err)
	}
	search := f.call("GET", "/trips?origin=Kyiv&destination=Berlin&seats=1&date="+departure.UTC().Format("2006-01-02"), nil, "", 200)
	if got := search["items"].([]any)[0].(map[string]any)["availableSeats"]; got != float64(0) {
		t.Fatal("discovery ignored seat continuity", search)
	}
	registered := f.call("POST", "/portal/register", map[string]string{"email": "segments@example.test", "password": "Segment-Password-123", "name": "Segment passenger"}, "", 200)
	token := registered["token"].(string)
	f.call("POST", "/portal/claim", map[string]any{"bookingId": second["reference"], "claimToken": second["claimToken"]}, token, 200)
	history := f.call("GET", "/portal/bookings", nil, token, 200)["items"].([]any)[0].(map[string]any)
	actual, _ := time.Parse(time.RFC3339Nano, history["startsAt"].(string))
	if history["origin"] != "Warsaw" || history["destination"] != "Berlin" || history["pickup"] != "Warsaw station" || !actual.Equal(departure.Add(2*time.Hour)) {
		t.Fatal("history lost actual boarding segment", history)
	}
	if _, err = f.app.db.Exec(ctx, `UPDATE bookings SET status='cancelled' WHERE id=$1`, first["reference"]); err != nil {
		t.Fatal(err)
	}
	if status := mapFor("Kyiv", "Warsaw")["seats"].([]any)[0].(map[string]any)["status"]; status != "available" {
		t.Fatal("first leg not released", status)
	}
	if status := mapFor("Warsaw", "Berlin")["seats"].([]any)[0].(map[string]any)["status"]; status != "occupied" {
		t.Fatal("other passenger seat released", status)
	}
	// A layout's stop ordinals cannot silently change underneath pinned seats.
	if _, err = f.app.db.Exec(ctx, `UPDATE trips SET itinerary='{"stops":[],"fares":[]}' WHERE id=$1`, f.trip); err == nil {
		t.Fatal("reserved stop order changed")
	}
}
func TestPublicSeatLegacySegmentsSharePhysicalSeat(t *testing.T) {
	f := newSiteTest(t)
	ctx := context.Background()
	if _, err := f.app.db.Exec(ctx, `UPDATE trips SET capacity=1,itinerary='{"stops":[{"city":"Warsaw","address":"Station","minutes":120}],"fares":[]}' WHERE id=$1`, f.trip); err != nil {
		t.Fatal(err)
	}
	if _, err := f.app.db.Exec(ctx, `UPDATE vehicle_seat_layouts SET seats=jsonb_build_array(seats->0) WHERE vehicle_id=$1`, f.vehicle); err != nil {
		t.Fatal(err)
	}
	first := f.row(`INSERT INTO bookings(tenant_id,trip_id,customer_id,status,seats,price_minor,currency,segment_from,segment_to) VALUES($1,$2,$3,'confirmed',1,4000,'EUR',0,1) RETURNING id::text`, f.tenant, f.trip, f.customer)
	customer := f.row(`INSERT INTO customers(tenant_id,full_name,phone_e164) VALUES($1,'Second leg','+380509111119') RETURNING id::text`, f.tenant)
	second := f.row(`INSERT INTO bookings(tenant_id,trip_id,customer_id,status,seats,price_minor,currency,segment_from,segment_to) VALUES($1,$2,$3,'confirmed',1,6000,'EUR',1,2) RETURNING id::text`, f.tenant, f.trip, customer)
	if f.row(`SELECT seat_id FROM booking_seat_assignments WHERE booking_id=$1`, first) != "1" || f.row(`SELECT seat_id FROM booking_seat_assignments WHERE booking_id=$1`, second) != "1" {
		t.Fatal("legacy allocation failed to reuse disjoint seat")
	}
	// Moving a booking across its neighbour must never silently overlap a physical seat.
	if _, err := f.app.db.Exec(ctx, `UPDATE bookings SET segment_from=0 WHERE id=$1`, second); err == nil {
		t.Fatal("legacy overlapping interval accepted")
	}
}
