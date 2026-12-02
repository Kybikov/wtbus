package main

import (
	"context"
	"encoding/json"
	"golang.org/x/crypto/bcrypt"
	"log/slog"
	"net/http"
	"os"
	"testing"
	"time"
)

// Explicitly opt-in, disposable database/schema only. Never seeds the application database.
func TestPassengerSiteBrowserFixture(t *testing.T) {
	if os.Getenv("PASSENGER_SITE_BROWSER_QA") != "1" {
		t.Skip("local passenger browser fixture only")
	}
	f := newSiteTest(t)
	ctx := context.Background()
	f.app.log = slog.Default()
	if _, err := f.app.db.Exec(ctx, `UPDATE tenants SET slug='fixture-seed-original' WHERE slug='vivat-bus'`); err != nil {
		t.Fatal(err)
	}
	if _, err := f.app.db.Exec(ctx, `UPDATE tenants SET slug='vivat-bus',name='Vivat Bus',subscription_status='active' WHERE id=$1;`, f.tenant); err != nil {
		t.Fatal(err)
	}
	route := f.row(`INSERT INTO routes(tenant_id,name,origin_name,destination_name,currency,default_price_minor) VALUES($1,'Київ → Варшава','Київ','Варшава','EUR',10000) RETURNING id::text`, f.tenant)
	if _, err := f.app.db.Exec(ctx, `UPDATE routes SET itinerary='{"stops":[{"city":"Люблін","address":"Люблін, автовокзал","minutes":120}],"fares":[{"from":0,"to":1,"priceMinor":6000},{"from":1,"to":2,"priceMinor":4000}]}' WHERE id=$1`, route); err != nil {
		t.Fatal(err)
	}
	_, err := f.app.db.Exec(ctx, `UPDATE trips SET route_id=$1,origin_name='Київ',destination_name='Варшава',starts_at='2026-12-20 09:00:00+02',ends_at='2026-12-20 21:00:00+01',navigation='{"startLabel":"Київ, Центральний автовокзал","endLabel":"Варшава, Західний автовокзал"}' WHERE id=$2`, route, f.trip)
	if err != nil {
		t.Fatal(err)
	}
	hash, _ := bcrypt.GenerateFromPassword([]byte("Only-Local-Site-2026"), bcrypt.DefaultCost)
	user := f.row(`INSERT INTO users(email,display_name) VALUES('site-owner@test.invalid','Site owner') RETURNING id::text`)
	if _, err := f.app.db.Exec(ctx, `INSERT INTO user_credentials(user_id,password_hash) VALUES($1,$2)`, user, string(hash)); err != nil {
		t.Fatal(err)
	}
	member := f.row(`INSERT INTO memberships(tenant_id,user_id,role) VALUES($1,$2,'owner') RETURNING id::text`, f.tenant, user)
	session, err := f.app.createSession(ctx, identity{TenantID: f.tenant, TenantSlug: "vivat-bus", MembershipID: member, UserID: user, Role: "owner"})
	if err != nil {
		t.Fatal(err)
	}
	if err = f.app.ensurePushKeys(ctx); err != nil {
		t.Fatal(err)
	}
	data, _ := json.Marshal(map[string]any{"staffToken": session.SessionToken, "tenantId": f.tenant, "vehicleId": f.vehicle, "tripId": f.trip, "routeId": route, "slug": "vivat-bus", "email": "site-owner@test.invalid", "password": "Only-Local-Site-2026", "date": "2026-12-20", "api": "http://127.0.0.1:18081"})
	if path := os.Getenv("PASSENGER_SITE_FIXTURE_FILE"); path != "" {
		if err = os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	server := &http.Server{Addr: "127.0.0.1:18081", Handler: f.app.routes(), ReadHeaderTimeout: 5 * time.Second}
	t.Cleanup(func() { server.Close() })
	go func() {
		if err := server.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			t.Error(err)
		}
	}()
	t.Log("PASSENGER_SITE_BROWSER_READY")
	select {
	case <-time.After(60 * time.Minute):
	}
}
