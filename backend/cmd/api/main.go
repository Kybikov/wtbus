package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"math/big"
	"net"
	"net/http"
	"net/mail"
	"os"
	"os/signal"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
	_ "time/tzdata"
	"unicode"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"
	"github.com/vivat-bus/tms/internal/bookingrules"
	"github.com/vivat-bus/tms/internal/customerexport"
	"github.com/vivat-bus/tms/internal/customerimport"
	"github.com/vivat-bus/tms/internal/ibanpayment"
	"github.com/vivat-bus/tms/internal/telegramoutbox"
	"golang.org/x/crypto/bcrypt"
)

type application struct {
	bankHTTPClient      *http.Client
	bankBaseURL         string
	db                  *pgxpool.Pool
	redis               *redis.Client
	log                 *slog.Logger
	saasControlSecret   string
	bootstrapEmail      string
	bootstrapPassword   string
	bootstrapTenant     string
	bootstrapReset      bool
	seedDemoData        bool
	pushPublicKey       string
	pushPrivateKey      string
	notificationContext context.Context
}

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	databaseURL := requiredEnv("DATABASE_URL")
	redisURL := requiredEnv("REDIS_URL")

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	db, err := pgxpool.New(ctx, databaseURL)
	if err != nil {
		logger.Error("open postgres pool", "error", err)
		os.Exit(1)
	}
	defer db.Close()

	if err := db.Ping(ctx); err != nil {
		logger.Error("ping postgres", "error", err)
		os.Exit(1)
	}

	redisOptions, err := redis.ParseURL(redisURL)
	if err != nil {
		logger.Error("parse redis URL", "error", err)
		os.Exit(1)
	}
	redisClient := redis.NewClient(redisOptions)
	defer redisClient.Close()

	if err := redisClient.Ping(ctx).Err(); err != nil {
		logger.Error("ping redis", "error", err)
		os.Exit(1)
	}

	app := &application{
		db:                db,
		redis:             redisClient,
		log:               logger,
		saasControlSecret: optionalEnv("SAAS_CONTROL_SECRET", ""),
		bootstrapEmail:    optionalEnv("BOOTSTRAP_OWNER_EMAIL", ""),
		bootstrapPassword: optionalEnv("BOOTSTRAP_OWNER_PASSWORD", ""),
		bootstrapTenant:   optionalEnv("BOOTSTRAP_TENANT_SLUG", "vivat-bus"),
		bootstrapReset:    explicitlyEnabled(optionalEnv("BOOTSTRAP_OWNER_RESET_PASSWORD", "")),
		seedDemoData:      explicitlyEnabled(optionalEnv("SEED_DEMO_DATA", "")),
	}
	if err := app.ensureBootstrapOwner(ctx); err != nil {
		logger.Error("ensure bootstrap owner", "error", err)
		os.Exit(1)
	}
	if err := app.ensureSystemActors(ctx); err != nil {
		logger.Error("ensure system actors", "error", err)
		os.Exit(1)
	}
	if app.seedDemoData {
		if err := app.ensureLocalDemoTrips(ctx); err != nil {
			logger.Error("ensure local demo trips", "error", err)
			os.Exit(1)
		}
	}
	if err := app.ensurePushKeys(ctx); err != nil {
		logger.Error("initialize push keys (run database migrations first)", "error", err)
		os.Exit(1)
	}
	signalContext, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	app.notificationContext = signalContext
	workerDone := make(chan struct{})
	go func() { defer close(workerDone); app.notificationWorker(signalContext) }()
	bankDone := make(chan struct{})
	go func() { defer close(bankDone); app.bankWorker(signalContext) }()
	currencyDone := make(chan struct{})
	go func() { defer close(currencyDone); app.currencyWorker(signalContext) }()
	server := &http.Server{
		Addr:              ":8080",
		Handler:           app.routes(),
		ReadHeaderTimeout: 5 * time.Second,
	}

	go func() {
		logger.Info("api started", "addr", server.Addr)
		if err := server.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			logger.Error("serve api", "error", err)
			os.Exit(1)
		}
	}()

	<-signalContext.Done()

	shutdownContext, shutdownCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer shutdownCancel()
	if err := server.Shutdown(shutdownContext); err != nil {
		logger.Error("shutdown api", "error", err)
	}
	select {
	case <-workerDone:
	case <-shutdownContext.Done():
	}
	select {
	case <-currencyDone:
	case <-shutdownContext.Done():
	}
	select {
	case <-bankDone:
	case <-shutdownContext.Done():
	}
}

func (app *application) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", app.health)
	mux.HandleFunc("GET /readyz", app.ready)
	mux.HandleFunc("POST /api/v1/auth/login", app.login)
	mux.HandleFunc("POST /api/v1/auth/select-company", app.selectCompany)
	mux.HandleFunc("GET /api/v1/auth/me", app.me)
	mux.HandleFunc("GET /api/v1/auth/workspaces", app.workspaces)
	mux.HandleFunc("POST /api/v1/auth/workspaces", app.workspaces)
	mux.HandleFunc("POST /api/v1/auth/invitations/preview", app.redeemWorkspaceInvitation)
	mux.HandleFunc("POST /api/v1/auth/invitations/accept", app.redeemWorkspaceInvitation)
	mux.HandleFunc("GET /api/v1/platform/plan", app.requirePlatformAdmin(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]any{"monthlyMinor": workspaceMonthlyMinor, "currency": "UAH"})
	}))
	mux.HandleFunc("GET /api/v1/platform/workspaces", app.requirePlatformAdmin(app.platformWorkspaces))
	mux.HandleFunc("POST /api/v1/platform/workspaces", app.requirePlatformAdmin(app.provisionTenant))
	mux.HandleFunc("GET /api/v1/platform/workspaces/{slug}", app.requirePlatformAdmin(app.platformWorkspace))
	mux.HandleFunc("PATCH /api/v1/platform/workspaces/{slug}", app.requirePlatformAdmin(app.platformWorkspace))
	mux.HandleFunc("POST /api/v1/platform/workspaces/{slug}/payments", app.requirePlatformAdmin(app.platformWorkspacePayment))
	mux.HandleFunc("PATCH /api/v1/platform/workspaces/{slug}/owner", app.requirePlatformAdmin(app.setPlatformWorkspaceOwner))
	mux.HandleFunc("GET /api/v1/platform/clients", app.requirePlatformAdmin(app.platformClients))
	mux.HandleFunc("PATCH /api/v1/platform/clients/{owner}", app.requirePlatformAdmin(app.updatePlatformClient))
	mux.HandleFunc("PATCH /api/v1/auth/me", app.updateProfile)
	mux.HandleFunc("POST /api/v1/auth/logout", app.logout)
	mux.HandleFunc("GET /api/v1/public/{slug}/catalog", app.publicCatalog)
	mux.HandleFunc("GET /api/v1/public/{slug}/seats", app.publicSeats)
	mux.HandleFunc("POST /api/v1/public/{slug}/portal/register", app.passengerAuth)
	mux.HandleFunc("POST /api/v1/public/{slug}/portal/login", app.passengerAuth)
	for _, endpoint := range []string{"GET /me", "GET /bookings", "POST /claim", "POST /logout"} {
		parts := strings.SplitN(endpoint, " ", 2)
		mux.HandleFunc(parts[0]+" /api/v1/public/{slug}/portal"+parts[1], app.passengerPortal)
	}
	mux.HandleFunc("POST /api/v1/public/{slug}/transfer-requests", app.publicTransferRequest)
	mux.HandleFunc("GET /api/v1/public/{slug}/trips", app.publicTrips)
	mux.HandleFunc("POST /api/v1/public/{slug}/bookings", app.publicCreateBooking)
	mux.HandleFunc("GET /api/v1/public/{slug}/payments/{bookingID}", app.publicPaymentStatus)
	mux.HandleFunc("GET /api/v1/public/{slug}/payments/{bookingID}/qr", app.publicPaymentQR)
	staff := app.requireRoles("owner", "admin", "dispatcher", "driver", "accountant")
	mux.HandleFunc("GET /api/v1/realtime", app.realtime)
	for _, method := range []string{"GET", "POST", "PATCH", "DELETE"} {
		mux.HandleFunc(method+" /api/v1/me/notifications", staff(app.notifications))
		mux.HandleFunc(method+" /api/v1/me/push", staff(app.pushSettings))
	}
	for _, method := range []string{"GET", "POST", "DELETE"} {
		mux.HandleFunc(method+" /api/v1/me/telegram", staff(app.staffTelegramSettings))
	}
	mux.HandleFunc("GET /api/v1/me/notification-preferences", staff(app.notificationDeliverySettings))
	mux.HandleFunc("PATCH /api/v1/me/notification-preferences", staff(app.notificationDeliverySettings))
	operations := app.requireRoles("owner", "admin", "dispatcher")
	managers := app.requireRoles("owner", "admin")
	mux.HandleFunc("GET /api/v1/tenants/{slug}/seat-layouts", operations(app.seatLayouts))
	mux.HandleFunc("PUT /api/v1/tenants/{slug}/seat-layouts", operations(app.requireActiveSubscription(app.seatLayouts)))
	mux.HandleFunc("GET /api/v1/tenants/{slug}/record-number-settings", managers(app.recordNumberSettings))
	mux.HandleFunc("PATCH /api/v1/tenants/{slug}/record-number-settings", managers(app.recordNumberSettings))
	owners := app.requireRoles("owner")
	mux.HandleFunc("GET /api/v1/tenants/{slug}/entity-details/{entity}/{recordID}", operations(app.entityDetails))
	mux.HandleFunc("GET /api/v1/tenants/{slug}/record-number-search", operations(app.searchRecordNumbers))
	for _, method := range []string{"GET", "DELETE"} {
		mux.HandleFunc(method+" /api/v1/tenants/{slug}/entity-details/{entity}/{recordID}/deletion", owners(app.entityDeletion))
	}
	for _, method := range []string{"GET", "POST", "PATCH", "DELETE"} {
		mux.HandleFunc(method+" /api/v1/tenants/{slug}/entity-views", operations(app.entityViews))
	}
	finance := app.requireRoles("owner", "admin", "accountant")
	drivers := app.requireRoles("driver")
	tripOperators := staff
	mux.HandleFunc("GET /api/v1/tenants/{slug}/finance/workspace", staff(app.moneyWorkspace))
	mux.HandleFunc("POST /api/v1/tenants/{slug}/finance/workspace", staff(app.moneyWorkspace))
	mux.HandleFunc("GET /api/v1/tenants/{slug}/finance/booking-payments", staff(app.bookingPayments))
	mux.HandleFunc("GET /api/v1/tenants/{slug}/finance/trips", staff(app.tripMoney))
	mux.HandleFunc("GET /api/v1/tenants/{slug}/trips/{tripID}/crew", staff(app.tripCrew))
	mux.HandleFunc("PATCH /api/v1/tenants/{slug}/trips/{tripID}/crew", staff(app.tripCrew))
	mux.HandleFunc("GET /api/v1/tenants/{slug}/me/trips", staff(app.myCrewTrips))
	mux.HandleFunc("GET /api/v1/tenants/{slug}/crew-payroll", staff(app.crewPayroll))
	mux.HandleFunc("POST /api/v1/tenants/{slug}/crew-payroll", staff(app.crewPayroll))
	mux.HandleFunc("GET /api/v1/me/preferences", staff(app.getUserPreferences))
	mux.HandleFunc("PATCH /api/v1/me/preferences", staff(app.updateUserPreferences))
	mux.HandleFunc("GET /api/v1/tenants/{slug}/trips", operations(app.listTrips))
	mux.HandleFunc("GET /api/v1/tenants/{slug}/dashboard", operations(app.dashboardSummary))
	mux.HandleFunc("GET /api/v1/tenants/{slug}/statistics", app.requireRoles("owner", "admin", "dispatcher", "accountant")(app.statistics))
	mux.HandleFunc("POST /api/v1/tenants/{slug}/trips", operations(app.createTrip))
	mux.HandleFunc("POST /api/v1/tenants/{slug}/trips/schedule", operations(app.createTripSchedule))
	mux.HandleFunc("PATCH /api/v1/tenants/{slug}/trips/{tripID}", tripOperators(app.changeTripStatus))
	mux.HandleFunc("PUT /api/v1/tenants/{slug}/trips/{tripID}", operations(app.updateTrip))
	mux.HandleFunc("POST /api/v1/tenants/{slug}/trips/{tripID}/route", operations(app.createRouteFromTrip))
	mux.HandleFunc("GET /api/v1/tenants/{slug}/trip-resources", operations(app.listTripResources))
	mux.HandleFunc("GET /api/v1/tenants/{slug}/routes", operations(app.listRoutes))
	mux.HandleFunc("POST /api/v1/tenants/{slug}/routes", operations(app.createRoute))
	mux.HandleFunc("PATCH /api/v1/tenants/{slug}/routes/{routeID}", operations(app.updateRoute))
	for _, record := range []string{"routes/{routeID}", "trips/{tripID}"} {
		mux.HandleFunc("GET /api/v1/tenants/{slug}/"+record+"/itinerary", operations(app.tripItinerary))
		mux.HandleFunc("PATCH /api/v1/tenants/{slug}/"+record+"/itinerary", operations(app.tripItinerary))
	}
	mux.HandleFunc("GET /api/v1/tenants/{slug}/routes/{routeID}/itinerary/apply", operations(app.applyRouteItinerary))
	mux.HandleFunc("POST /api/v1/tenants/{slug}/routes/{routeID}/itinerary/apply", operations(app.applyRouteItinerary))
	mux.HandleFunc("GET /api/v1/tenants/{slug}/routes/{routeID}/navigation", operations(app.routeNavigation))
	mux.HandleFunc("GET /api/v1/tenants/{slug}/navigation-places", operations(app.navigationPlaces))
	mux.HandleFunc("POST /api/v1/tenants/{slug}/navigation-preview", operations(app.previewRouteNavigation))
	mux.HandleFunc("PATCH /api/v1/tenants/{slug}/routes/{routeID}/navigation", operations(app.routeNavigation))
	mux.HandleFunc("GET /api/v1/tenants/{slug}/trips/{tripID}/navigation", operations(app.routeNavigation))
	mux.HandleFunc("PATCH /api/v1/tenants/{slug}/trips/{tripID}/navigation", operations(app.routeNavigation))
	mux.HandleFunc("GET /api/v1/tenants/{slug}/route-statuses", operations(app.listRouteStatuses))
	mux.HandleFunc("POST /api/v1/tenants/{slug}/route-statuses", managers(app.createRouteStatus))
	mux.HandleFunc("PATCH /api/v1/tenants/{slug}/route-statuses/{statusKey}", managers(app.updateRouteStatus))
	mux.HandleFunc("GET /api/v1/tenants/{slug}/workflow-statuses", operations(app.listWorkflowStatuses))
	mux.HandleFunc("POST /api/v1/tenants/{slug}/workflow-statuses", managers(app.createWorkflowStatus))
	mux.HandleFunc("PATCH /api/v1/tenants/{slug}/workflow-statuses/{statusKey}", managers(app.updateWorkflowStatus))
	mux.HandleFunc("GET /api/v1/tenants/{slug}/availability-blocks", operations(app.listAvailabilityBlocks))
	mux.HandleFunc("POST /api/v1/tenants/{slug}/availability-blocks", operations(app.createAvailabilityBlock))
	mux.HandleFunc("DELETE /api/v1/tenants/{slug}/availability-blocks/{blockID}", operations(app.deleteAvailabilityBlock))
	mux.HandleFunc("GET /api/v1/tenants/{slug}/fleet", app.requireRoles("owner", "admin", "dispatcher", "driver")(app.listFleet))
	mux.HandleFunc("POST /api/v1/tenants/{slug}/fleet", managers(app.createVehicle))
	mux.HandleFunc("PATCH /api/v1/tenants/{slug}/fleet/{vehicleID}", managers(app.updateVehicle))
	mux.HandleFunc("GET /api/v1/tenants/{slug}/customers", operations(app.listCustomers))
	mux.HandleFunc("GET /api/v1/tenants/{slug}/customers/{customerID}", operations(app.getCustomer))
	mux.HandleFunc("GET /api/v1/tenants/{slug}/customers/export", operations(app.exportCustomers))
	mux.HandleFunc("POST /api/v1/tenants/{slug}/customers", operations(app.createCustomer))
	mux.HandleFunc("PATCH /api/v1/tenants/{slug}/customers/{customerID}", operations(app.updateCustomer))
	mux.HandleFunc("GET /api/v1/tenants/{slug}/customers/import", operations(app.customerImportTemplate))
	mux.HandleFunc("POST /api/v1/tenants/{slug}/customers/import", operations(app.importCustomers))
	mux.HandleFunc("GET /api/v1/tenants/{slug}/custom-fields", operations(app.listCustomFields))
	mux.HandleFunc("POST /api/v1/tenants/{slug}/custom-fields", managers(app.createCustomField))
	mux.HandleFunc("PATCH /api/v1/tenants/{slug}/custom-fields/{fieldID}", managers(app.updateCustomField))
	mux.HandleFunc("GET /api/v1/tenants/{slug}/bookings", operations(app.listBookings))
	mux.HandleFunc("POST /api/v1/tenants/{slug}/bookings", operations(app.createBooking))
	mux.HandleFunc("PATCH /api/v1/tenants/{slug}/bookings/{bookingID}", operations(app.updateBooking))
	mux.HandleFunc("GET /api/v1/tenants/{slug}/bookings/{bookingID}/passengers", operations(app.bookingPassengers))
	mux.HandleFunc("PATCH /api/v1/tenants/{slug}/bookings/{bookingID}/passengers", operations(app.bookingPassengers))
	mux.HandleFunc("POST /api/v1/tenants/{slug}/bookings/{bookingID}/passengers", operations(app.bookingPassengers))
	mux.HandleFunc("POST /api/v1/tenants/{slug}/bookings/{bookingID}/payment-confirmation", managers(app.confirmBookingPayment))
	mux.HandleFunc("GET /api/v1/tenants/{slug}/individual-transfer-requests", operations(app.listIndividualTransferRequests))
	mux.HandleFunc("PATCH /api/v1/tenants/{slug}/individual-transfer-requests/{requestID}", operations(app.updateIndividualTransferRequest))
	mux.HandleFunc("POST /api/v1/tenants/{slug}/gps-points", tripOperators(app.recordGPSPoint))
	mux.HandleFunc("GET /api/v1/tenants/{slug}/driver/cash-summary", drivers(app.driverCashSummary))
	mux.HandleFunc("GET /api/v1/tenants/{slug}/driver/passengers", staff(app.driverPassengers))
	mux.HandleFunc("POST /api/v1/tenants/{slug}/driver/checkin", staff(app.driverCheckin))
	mux.HandleFunc("POST /api/v1/tenants/{slug}/driver/cash-received", drivers(app.confirmDriverCashReceived))
	mux.HandleFunc("GET /api/v1/tenants/{slug}/finance/summary", finance(app.financeSummary))
	mux.HandleFunc("GET /api/v1/tenants/{slug}/finance/accounting", finance(app.accountingSnapshot))
	mux.HandleFunc("GET /api/v1/tenants/{slug}/finance/report", finance(app.accountingReport))
	mux.HandleFunc("GET /api/v1/tenants/{slug}/finance/ledger", finance(app.accountingLedger))
	mux.HandleFunc("POST /api/v1/tenants/{slug}/finance/operations", finance(app.accountingOperation))
	mux.HandleFunc("GET /api/v1/tenants/{slug}/finance/booking-cash", app.requireRoles("owner")(app.driverPassengers))
	mux.HandleFunc("POST /api/v1/tenants/{slug}/finance/booking-cash", app.requireRoles("owner")(app.driverCheckin))
	mux.HandleFunc("PATCH /api/v1/tenants/{slug}/finance/review", finance(app.reviewFinanceEntry))
	mux.HandleFunc("GET /api/v1/tenants/{slug}/finance/settings", finance(app.accountingSettings))
	mux.HandleFunc("PATCH /api/v1/tenants/{slug}/finance/settings", finance(app.accountingSettings))
	mux.HandleFunc("GET /api/v1/tenants/{slug}/driver/wallet", drivers(app.accountingSnapshot))
	mux.HandleFunc("POST /api/v1/tenants/{slug}/driver/handovers", drivers(app.accountingOperation))
	mux.HandleFunc("GET /api/v1/tenants/{slug}/finance/exchange-rates/monobank", owners(app.monobankExchangeRates))
	mux.HandleFunc("GET /api/v1/tenants/{slug}/finance/exchange-rates", owners(app.getExchangeRates))
	mux.HandleFunc("PATCH /api/v1/tenants/{slug}/finance/exchange-rates", owners(app.updateExchangeRates))
	mux.HandleFunc("POST /api/v1/tenants/{slug}/finance/driver-cash", finance(app.recordDriverCash))
	mux.HandleFunc("POST /api/v1/tenants/{slug}/finance/expenses", finance(app.recordOperationalExpense))
	mux.HandleFunc("GET /api/v1/tenants/{slug}/branding", staff(app.getBranding))
	mux.HandleFunc("PATCH /api/v1/tenants/{slug}/branding", managers(app.updateBranding))
	mux.HandleFunc("GET /api/v1/tenants/{slug}/payment-config", owners(app.getPaymentConfig))
	mux.HandleFunc("PATCH /api/v1/tenants/{slug}/payment-config", owners(app.updatePaymentConfig))
	mux.HandleFunc("GET /api/v1/tenants/{slug}/integration-secrets", owners(app.getIntegrationSecrets))
	mux.HandleFunc("POST /api/v1/tenants/{slug}/integration-secrets/test", owners(app.testIntegration))
	mux.HandleFunc("PATCH /api/v1/tenants/{slug}/integration-secrets", owners(app.updateIntegrationSecrets))
	mux.HandleFunc("GET /api/v1/tenants/{slug}/activity", managers(app.activityHistory))
	mux.HandleFunc("GET /api/v1/tenants/{slug}/team/invitations", managers(app.workspaceInvitations))
	mux.HandleFunc("POST /api/v1/tenants/{slug}/team/invitations", managers(app.workspaceInvitations))
	mux.HandleFunc("DELETE /api/v1/tenants/{slug}/team/invitations/{id}", managers(app.workspaceInvitations))
	mux.HandleFunc("GET /api/v1/tenants/{slug}/team", managers(app.listTeam))
	mux.HandleFunc("POST /api/v1/tenants/{slug}/team", managers(app.createTeamMember))
	mux.HandleFunc("PATCH /api/v1/tenants/{slug}/team/{membershipID}", managers(app.updateTeamMember))
	mux.HandleFunc("DELETE /api/v1/tenants/{slug}/team/{membershipID}", managers(app.deleteTeamMember))
	mux.HandleFunc("POST /api/v1/control/tenants", app.provisionTenant)
	mux.HandleFunc("PUT /api/v1/tenants/{slug}/subscription", app.updateSubscription)
	return app.securityHeaders(app.cors(app.requestAudit(app.recover(mux))))
}

type tenantContextKey struct{}

func (app *application) requireActiveSubscription(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		slug := strings.ToLower(strings.TrimSpace(r.PathValue("slug")))
		tenant, ok := app.loadTenant(w, r, slug)
		if !ok {
			return
		}
		if !subscriptionAllowsOperations(tenant.SubscriptionStatus) {
			writeJSON(w, http.StatusPaymentRequired, map[string]string{
				"error":              "Срок доступа истёк или подписка приостановлена. Рабочее пространство доступно только для просмотра.",
				"code":               "subscription_inactive",
				"subscriptionStatus": tenant.SubscriptionStatus,
			})
			return
		}
		next(w, r.WithContext(context.WithValue(r.Context(), tenantContextKey{}, tenant)))
	}
}

func isWorkspaceMutation(r *http.Request) bool {
	if r.Pattern == "POST /api/v1/tenants/{slug}/navigation-preview" {
		return false
	}
	switch r.Method {
	case http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
		return true
	default:
		return false
	}
}

func subscriptionAllowsOperations(status string) bool {
	return status == "trial" || status == "active"
}

const sessionLifetime = 30 * 24 * time.Hour

const (
	loginFailureLimit        = 8
	loginFailureWindow       = 15 * time.Minute
	companySelectionLifetime = 10 * time.Minute
)

type identity struct {
	UserID         string
	MembershipID   string
	TenantID       string
	TenantSlug     string
	Role           string
	DisplayName    string
	Email          string
	PlatformAdmin  bool
	PlatformAccess bool
}

type loginRequest struct {
	Email      string `json:"email"`
	Password   string `json:"password"`
	AutoSelect bool   `json:"autoSelect,omitempty"`
}

type companyChoice struct {
	Slug string `json:"slug"`
	Name string `json:"name"`
	Role string `json:"role"`
}

type selectCompanyRequest struct {
	SelectionToken string `json:"selectionToken"`
	TenantSlug     string `json:"tenantSlug"`
}

type loginResponse struct {
	SessionToken             string          `json:"sessionToken,omitempty"`
	ExpiresAt                *time.Time      `json:"expiresAt,omitempty"`
	TenantSlug               string          `json:"tenantSlug,omitempty"`
	Role                     string          `json:"role,omitempty"`
	DisplayName              string          `json:"displayName,omitempty"`
	RequiresCompanySelection bool            `json:"requiresCompanySelection,omitempty"`
	Companies                []companyChoice `json:"companies,omitempty"`
	SelectionToken           string          `json:"selectionToken,omitempty"`
}

func (app *application) ensureBootstrapOwner(ctx context.Context) error {
	if app.bootstrapEmail == "" && app.bootstrapPassword == "" {
		return nil
	}
	if app.bootstrapEmail == "" || app.bootstrapPassword == "" || len([]rune(app.bootstrapPassword)) < 12 {
		return errors.New("bootstrap owner requires an email and a password of at least 12 characters")
	}
	email := strings.ToLower(strings.TrimSpace(app.bootstrapEmail))
	parsed, err := mail.ParseAddress(email)
	if err != nil || parsed.Address != email {
		return errors.New("bootstrap owner email is invalid")
	}
	passwordHash, err := bcrypt.GenerateFromPassword([]byte(app.bootstrapPassword), bcrypt.DefaultCost)
	if err != nil {
		return fmt.Errorf("hash bootstrap password: %w", err)
	}
	tx, err := app.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	var tenantID string
	if err := tx.QueryRow(ctx, `SELECT id::text FROM tenants WHERE slug = $1`, strings.ToLower(strings.TrimSpace(app.bootstrapTenant))).Scan(&tenantID); err != nil {
		return fmt.Errorf("load bootstrap tenant: %w", err)
	}
	// Bootstrap is initial setup. A later email/role change must survive restart;
	// only the explicit recovery flag may recreate/reset a configured owner.
	if !app.bootstrapReset {
		var initialized bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM memberships m JOIN users u ON u.id=m.user_id WHERE m.tenant_id=$1 AND m.is_active AND m.role IN ('owner','developer') AND NOT u.is_system)`, tenantID).Scan(&initialized); err != nil {
			return err
		}
		if initialized {
			return nil
		}
	}
	var userID string
	if err := tx.QueryRow(ctx, `
		INSERT INTO users (email, display_name) VALUES ($1, 'Local owner')
		ON CONFLICT (email) DO UPDATE SET email = EXCLUDED.email
		RETURNING id::text
	`, email).Scan(&userID); err != nil {
		return fmt.Errorf("create bootstrap user: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO memberships (tenant_id, user_id, role, is_active)
		VALUES ($1, $2, 'owner', true)
		ON CONFLICT (tenant_id, user_id) DO UPDATE
		SET role = CASE WHEN memberships.role::text = 'developer' THEN memberships.role ELSE 'owner'::membership_role END, is_active = true
	`, tenantID, userID); err != nil {
		return fmt.Errorf("create bootstrap membership: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO user_credentials (user_id, password_hash) VALUES ($1, $2)
		ON CONFLICT (user_id) DO UPDATE SET password_hash = EXCLUDED.password_hash
		WHERE $3
	`, userID, string(passwordHash), app.bootstrapReset); err != nil {
		return fmt.Errorf("create bootstrap credentials: %w", err)
	}
	if app.bootstrapReset {
		if _, err := tx.Exec(ctx, `DELETE FROM user_sessions WHERE user_id = $1`, userID); err != nil {
			return fmt.Errorf("revoke bootstrap user sessions: %w", err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return err
	}
	if app.bootstrapReset {
		app.log.Info("bootstrap owner password reset")
	}
	return nil
}

type systemActorStore interface {
	QueryRow(context.Context, string, ...any) pgx.Row
	Exec(context.Context, string, ...any) (pgconn.CommandTag, error)
}

func systemActorEmail(tenantID string) string {
	return "automation+" + strings.ReplaceAll(tenantID, "-", "") + "@system.local"
}

const systemActorDisplayName = "Vivat Pilot"

func ensureSystemActor(ctx context.Context, store systemActorStore, tenantID string) (string, error) {
	var userID string
	if err := store.QueryRow(ctx, `
		INSERT INTO users (email, display_name, is_system)
		VALUES ($1, $2, true)
		ON CONFLICT (email) DO UPDATE
		SET display_name = EXCLUDED.display_name, is_system = true, updated_at = now()
		RETURNING id::text
	`, systemActorEmail(tenantID), systemActorDisplayName).Scan(&userID); err != nil {
		return "", fmt.Errorf("create system user: %w", err)
	}
	var membershipID string
	if err := store.QueryRow(ctx, `
		INSERT INTO memberships (tenant_id, user_id, role, is_active)
		VALUES ($1, $2, 'admin', true)
		ON CONFLICT (tenant_id, user_id) DO UPDATE SET role = 'admin', is_active = true
		RETURNING id::text
	`, tenantID, userID).Scan(&membershipID); err != nil {
		return "", fmt.Errorf("create system membership: %w", err)
	}
	return membershipID, nil
}

func (app *application) ensureSystemActors(ctx context.Context) error {
	rows, err := app.db.Query(ctx, `SELECT id::text FROM tenants`)
	if err != nil {
		return err
	}
	defer rows.Close()
	tenantIDs := make([]string, 0)
	for rows.Next() {
		var tenantID string
		if err := rows.Scan(&tenantID); err != nil {
			return err
		}
		tenantIDs = append(tenantIDs, tenantID)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, tenantID := range tenantIDs {
		if _, err := ensureSystemActor(ctx, app.db, tenantID); err != nil {
			return err
		}
	}
	return nil
}

func explicitlyEnabled(value string) bool {
	return strings.EqualFold(strings.TrimSpace(value), "true")
}

func (app *application) ensureLocalDemoTrips(ctx context.Context) error {
	tenantSlug := strings.ToLower(strings.TrimSpace(app.bootstrapTenant))
	tx, err := app.db.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin demo trip seed: %w", err)
	}
	defer tx.Rollback(ctx)

	var tenantID, timezone string
	if err := tx.QueryRow(ctx, `SELECT id::text, timezone FROM tenants WHERE slug = $1`, tenantSlug).Scan(&tenantID, &timezone); err != nil {
		return fmt.Errorf("load demo tenant: %w", err)
	}
	var futureTrips int
	if err := tx.QueryRow(ctx, `
		SELECT count(*)
		FROM trips
		WHERE tenant_id = $1 AND starts_at >= now() AND status <> 'cancelled'
	`, tenantID).Scan(&futureTrips); err != nil {
		return fmt.Errorf("check future demo trips: %w", err)
	}
	if futureTrips > 0 {
		return tx.Commit(ctx)
	}

	location, err := time.LoadLocation(timezone)
	if err != nil {
		return fmt.Errorf("load demo tenant timezone: %w", err)
	}
	var vehicleID, driverID string
	if err := tx.QueryRow(ctx, `
		INSERT INTO vehicles (tenant_id, name, registration_number, vehicle_class, capacity, is_active)
		VALUES ($1, 'Демо Mercedes Sprinter', 'DEMO-001', 'microbus', 17, true)
		ON CONFLICT (tenant_id, registration_number) DO UPDATE SET is_active = true
		RETURNING id::text
	`, tenantID).Scan(&vehicleID); err != nil {
		return fmt.Errorf("ensure demo vehicle: %w", err)
	}
	if err := tx.QueryRow(ctx, `
		INSERT INTO drivers (tenant_id, full_name, phone_e164, is_active)
		VALUES ($1, 'Демо-диспетчер', '+380000000001', true)
		ON CONFLICT (tenant_id, phone_e164) DO UPDATE SET is_active = true
		RETURNING id::text
	`, tenantID).Scan(&driverID); err != nil {
		return fmt.Errorf("ensure demo driver: %w", err)
	}

	type demoTrip struct {
		routeName   string
		origin      string
		destination string
		currency    string
		priceMinor  int64
		startOffset int
		startHour   int
		travelTime  time.Duration
	}
	demoTrips := []demoTrip{
		{routeName: "Варшава — Киев", origin: "Варшава", destination: "Киев", currency: "EUR", priceMinor: 7900, startOffset: 1, startHour: 9, travelTime: 9 * time.Hour},
		{routeName: "Краков — Львов", origin: "Краков", destination: "Львов", currency: "EUR", priceMinor: 6500, startOffset: 2, startHour: 10, travelTime: 7*time.Hour + 30*time.Minute},
		{routeName: "Львов — Киев", origin: "Львов", destination: "Киев", currency: "UAH", priceMinor: 120000, startOffset: 3, startHour: 8, travelTime: 8 * time.Hour},
	}
	today := time.Now().In(location)
	dayStart := time.Date(today.Year(), today.Month(), today.Day(), 0, 0, 0, 0, location)
	for _, demo := range demoTrips {
		var routeID string
		err := tx.QueryRow(ctx, `
			SELECT id::text FROM routes
			WHERE tenant_id = $1 AND name = $2
			ORDER BY created_at ASC
			LIMIT 1
		`, tenantID, demo.routeName).Scan(&routeID)
		if errors.Is(err, pgx.ErrNoRows) {
			err = tx.QueryRow(ctx, `
				INSERT INTO routes (tenant_id, name, origin_name, destination_name, currency, default_price_minor, default_pricing_mode)
				VALUES ($1, $2, $3, $4, $5, $6, 'per_passenger')
				RETURNING id::text
			`, tenantID, demo.routeName, demo.origin, demo.destination, demo.currency, demo.priceMinor).Scan(&routeID)
		}
		if err != nil {
			return fmt.Errorf("ensure demo route %q: %w", demo.routeName, err)
		}
		startsAt := dayStart.AddDate(0, 0, demo.startOffset).Add(time.Duration(demo.startHour) * time.Hour)
		if _, err := tx.Exec(ctx, `
			INSERT INTO trips (
				tenant_id, route_id, vehicle_id, driver_id, kind, status, origin_name, destination_name,
				starts_at, ends_at, capacity, price_minor, pricing_mode, currency, notes
			)
			VALUES ($1, $2, $3, $4, 'regular', 'new', $5, $6, $7, $8, 17, $9, 'per_passenger', $10, 'Локальный демо-рейс: можно использовать для теста бронирования в боте.')
		`, tenantID, routeID, vehicleID, driverID, demo.origin, demo.destination, startsAt, startsAt.Add(demo.travelTime), demo.priceMinor, demo.currency); err != nil {
			return fmt.Errorf("create demo trip %q: %w", demo.routeName, err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit demo trip seed: %w", err)
	}
	app.log.Info("local demo trips ensured", "tenant", tenantSlug, "count", len(demoTrips))
	return nil
}

func sessionToken() (string, []byte, error) {
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", nil, err
	}
	token := base64.RawURLEncoding.EncodeToString(raw)
	hash := sha256.Sum256([]byte(token))
	return token, hash[:], nil
}

func sessionTokenFromRequest(r *http.Request) (string, bool) {
	authorization := strings.TrimSpace(r.Header.Get("Authorization"))
	if !strings.HasPrefix(authorization, "Bearer ") {
		return "", false
	}
	token := strings.TrimSpace(strings.TrimPrefix(authorization, "Bearer "))
	return token, token != ""
}

func loginThrottleKey(r *http.Request, email string) string {
	remoteAddress := strings.TrimSpace(r.RemoteAddr)
	if host, _, err := net.SplitHostPort(remoteAddress); err == nil {
		remoteAddress = host
	}
	sum := sha256.Sum256([]byte(strings.Join([]string{remoteAddress, email}, "\x00")))
	return fmt.Sprintf("auth:login:%x", sum[:])
}

func companySelectionKey(tokenHash []byte) string {
	return "auth:company-selection:" + base64.RawURLEncoding.EncodeToString(tokenHash)
}

func (app *application) createSession(ctx context.Context, result identity) (loginResponse, error) {
	return createSessionWith(ctx, app.db, result)
}

func createSessionWith(ctx context.Context, db interface {
	Exec(context.Context, string, ...any) (pgconn.CommandTag, error)
}, result identity) (loginResponse, error) {
	if capture, ok := ctx.Value(auditContextKey{}).(*auditCapture); ok {
		capture.actor = &result
	}
	token, tokenHash, err := sessionToken()
	if err != nil {
		return loginResponse{}, fmt.Errorf("create session token: %w", err)
	}
	expiresAt := time.Now().UTC().Add(sessionLifetime)
	if _, err := db.Exec(ctx, `
		INSERT INTO user_sessions (user_id, membership_id, token_hash, expires_at, platform_access)
		VALUES ($1, $2, $3, $4, $5)
	`, result.UserID, result.MembershipID, tokenHash, expiresAt, result.PlatformAccess); err != nil {
		return loginResponse{}, fmt.Errorf("store session: %w", err)
	}
	return loginResponse{
		SessionToken: token,
		ExpiresAt:    &expiresAt,
		TenantSlug:   result.TenantSlug,
		Role:         result.Role,
		DisplayName:  result.DisplayName,
	}, nil
}

func (app *application) loginIsLimited(ctx context.Context, key string) (bool, error) {
	count, err := app.redis.Get(ctx, key).Int()
	if errors.Is(err, redis.Nil) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return count >= loginFailureLimit, nil
}

func (app *application) recordFailedLogin(ctx context.Context, key string) (bool, error) {
	count, err := app.redis.Incr(ctx, key).Result()
	if err != nil {
		return false, err
	}
	if count == 1 {
		if err := app.redis.Expire(ctx, key, loginFailureWindow).Err(); err != nil {
			return false, err
		}
	}
	return count >= loginFailureLimit, nil
}

func (app *application) authenticate(r *http.Request) (identity, string, error) {
	token, ok := sessionTokenFromRequest(r)
	if !ok {
		return identity{}, "", pgx.ErrNoRows
	}
	hash := sha256.Sum256([]byte(token))
	var result identity
	err := app.db.QueryRow(r.Context(), `
		SELECT u.id::text, m.id::text, t.id::text, t.slug, CASE WHEN s.platform_access THEN 'developer' ELSE m.role::text END,
		       u.display_name, u.email, u.is_platform_admin AND NOT u.is_system, s.platform_access
		FROM user_sessions s
		JOIN users u ON u.id = s.user_id
		JOIN memberships m ON m.id = s.membership_id AND m.user_id = u.id
		JOIN tenants t ON t.id = m.tenant_id
		WHERE s.token_hash = $1 AND s.revoked_at IS NULL AND s.expires_at > now()
		  AND ((NOT s.platform_access AND m.is_active) OR (s.platform_access AND u.is_platform_admin AND NOT u.is_system))
	`, hash[:]).Scan(&result.UserID, &result.MembershipID, &result.TenantID, &result.TenantSlug, &result.Role, &result.DisplayName, &result.Email, &result.PlatformAdmin, &result.PlatformAccess)
	if err != nil {
		return identity{}, "", err
	}
	if capture, ok := r.Context().Value(auditContextKey{}).(*auditCapture); ok {
		capture.actor = &result
	}
	return result, token, nil
}

func (app *application) requireRoles(roles ...string) func(http.HandlerFunc) http.HandlerFunc {
	allowed := make(map[string]struct{}, len(roles))
	for _, role := range roles {
		allowed[role] = struct{}{}
	}
	allowed["developer"] = struct{}{}
	return func(next http.HandlerFunc) http.HandlerFunc {
		audited := func(w http.ResponseWriter, r *http.Request) {
			actor, _ := identityFromContext(r.Context())
			app.beginAudit(r, actor)
			next(w, r)
		}
		mutation := app.requireActiveSubscription(audited)
		return func(w http.ResponseWriter, r *http.Request) {
			identity, _, err := app.authenticate(r)
			if err != nil {
				writeAuthenticationError(w, err)
				return
			}
			slug := strings.ToLower(strings.TrimSpace(r.PathValue("slug")))
			if slug != "" && identity.TenantSlug != slug {
				writeJSON(w, http.StatusForbidden, map[string]string{"error": "tenant access is denied"})
				return
			}
			if _, ok := allowed[identity.Role]; !ok {
				writeJSON(w, http.StatusForbidden, map[string]string{"error": "role access is denied"})
				return
			}
			r = r.WithContext(context.WithValue(r.Context(), identityContextKey{}, identity))
			if slug != "" && isWorkspaceMutation(r) {
				mutation(w, r)
				return
			}
			audited(w, r)
		}
	}
}

type identityContextKey struct{}

func (app *application) login(w http.ResponseWriter, r *http.Request) {
	var input loginRequest
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&input); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid login payload"})
		return
	}
	input.Email = strings.ToLower(strings.TrimSpace(input.Email))
	if input.Email == "" || input.Password == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "email and password are required"})
		return
	}
	throttleKey := loginThrottleKey(r, input.Email)
	limited, err := app.loginIsLimited(r.Context(), throttleKey)
	if err != nil {
		app.log.Error("check login rate limit", "error", err)
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "authentication is temporarily unavailable"})
		return
	}
	if limited {
		w.Header().Set("Retry-After", strconv.Itoa(int(loginFailureWindow.Seconds())))
		writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": "too many failed attempts; try again later"})
		return
	}
	var userID, displayName, email, passwordHash string
	err = app.db.QueryRow(r.Context(), `
		SELECT u.id::text, u.display_name, u.email, c.password_hash
		FROM users u
		JOIN user_credentials c ON c.user_id = u.id
		WHERE u.email = $1
	`, input.Email).Scan(&userID, &displayName, &email, &passwordHash)
	if err != nil || bcrypt.CompareHashAndPassword([]byte(passwordHash), []byte(input.Password)) != nil {
		limited, limiterErr := app.recordFailedLogin(r.Context(), throttleKey)
		if limiterErr != nil {
			app.log.Error("record failed login", "error", limiterErr)
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "authentication is temporarily unavailable"})
			return
		}
		if limited {
			w.Header().Set("Retry-After", strconv.Itoa(int(loginFailureWindow.Seconds())))
			writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": "too many failed attempts; try again later"})
			return
		}
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "invalid email or password"})
		return
	}

	rows, err := app.db.Query(r.Context(), `
		SELECT m.id::text, t.id::text, t.slug, t.name, m.role::text
		FROM memberships m
		JOIN tenants t ON t.id = m.tenant_id
		WHERE m.user_id = $1 AND m.is_active
		ORDER BY t.name ASC, t.slug ASC
	`, userID)
	if err != nil {
		app.log.Error("load user companies", "error", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not load companies"})
		return
	}
	defer rows.Close()

	companies := make([]companyChoice, 0, 2)
	identities := make([]identity, 0, 2)
	for rows.Next() {
		var membership identity
		var company companyChoice
		if err := rows.Scan(&membership.MembershipID, &membership.TenantID, &membership.TenantSlug, &company.Name, &membership.Role); err != nil {
			app.log.Error("scan user company", "error", err)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not load companies"})
			return
		}
		membership.UserID = userID
		membership.DisplayName = displayName
		membership.Email = email
		company.Slug = membership.TenantSlug
		company.Role = membership.Role
		companies = append(companies, company)
		identities = append(identities, membership)
	}
	if err := rows.Err(); err != nil {
		app.log.Error("iterate user companies", "error", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not load companies"})
		return
	}
	if len(identities) == 0 {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "invalid email or password"})
		return
	}
	if err := app.redis.Del(r.Context(), throttleKey).Err(); err != nil {
		app.log.Warn("clear failed login rate limit", "error", err)
	}
	if len(identities) == 1 || input.AutoSelect {
		chosen := identities[0]
		if len(identities) > 1 {
			var last string
			err = app.db.QueryRow(r.Context(), `SELECT s.membership_id::text FROM user_sessions s
				JOIN memberships m ON m.id=s.membership_id AND m.user_id=s.user_id AND m.is_active
				WHERE s.user_id=$1 ORDER BY s.created_at DESC,s.id DESC LIMIT 1`, userID).Scan(&last)
			if err != nil && !errors.Is(err, pgx.ErrNoRows) {
				app.publicFailure(w, err)
				return
			}
			for _, membership := range identities {
				if membership.MembershipID == last {
					chosen = membership
					break
				}
			}
		}
		response, err := app.createSession(r.Context(), chosen)
		if err != nil {
			app.log.Error("create session", "error", err)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not create session"})
			return
		}
		writeJSON(w, http.StatusOK, response)
		return
	}

	selectionToken, tokenHash, err := sessionToken()
	if err != nil {
		app.log.Error("create company selection token", "error", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not prepare company selection"})
		return
	}
	if err := app.redis.Set(r.Context(), companySelectionKey(tokenHash), userID, companySelectionLifetime).Err(); err != nil {
		app.log.Error("store company selection", "error", err)
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "authentication is temporarily unavailable"})
		return
	}
	writeJSON(w, http.StatusOK, loginResponse{
		RequiresCompanySelection: true,
		Companies:                companies,
		SelectionToken:           selectionToken,
	})
}

func (app *application) selectCompany(w http.ResponseWriter, r *http.Request) {
	var input selectCompanyRequest
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&input); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid company selection payload"})
		return
	}
	input.SelectionToken = strings.TrimSpace(input.SelectionToken)
	input.TenantSlug = strings.ToLower(strings.TrimSpace(input.TenantSlug))
	if input.SelectionToken == "" || !tenantSlugPattern.MatchString(input.TenantSlug) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "company selection is required"})
		return
	}
	tokenHash := sha256.Sum256([]byte(input.SelectionToken))
	userID, err := app.redis.Get(r.Context(), companySelectionKey(tokenHash[:])).Result()
	if errors.Is(err, redis.Nil) {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "company selection has expired; sign in again"})
		return
	}
	if err != nil {
		app.log.Error("load company selection", "error", err)
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "authentication is temporarily unavailable"})
		return
	}

	var result identity
	err = app.db.QueryRow(r.Context(), `
		SELECT u.id::text, m.id::text, t.id::text, t.slug, m.role::text, u.display_name, u.email
		FROM users u
		JOIN memberships m ON m.user_id = u.id AND m.is_active
		JOIN tenants t ON t.id = m.tenant_id
		WHERE u.id = $1 AND t.slug = $2
	`, userID, input.TenantSlug).Scan(&result.UserID, &result.MembershipID, &result.TenantID, &result.TenantSlug, &result.Role, &result.DisplayName, &result.Email)
	if errors.Is(err, pgx.ErrNoRows) {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "company access is denied"})
		return
	}
	if err != nil {
		app.log.Error("load selected company", "error", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not select company"})
		return
	}
	response, err := app.createSession(r.Context(), result)
	if err != nil {
		app.log.Error("create selected company session", "error", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not create session"})
		return
	}
	if err := app.redis.Del(r.Context(), companySelectionKey(tokenHash[:])).Err(); err != nil {
		app.log.Warn("clear company selection", "error", err)
	}
	writeJSON(w, http.StatusOK, response)
}

func (app *application) me(w http.ResponseWriter, r *http.Request) {
	identity, _, err := app.authenticate(r)
	if err != nil {
		writeAuthenticationError(w, err)
		return
	}
	company, ok := app.loadTenant(w, r, identity.TenantSlug)
	if !ok {
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"workspaceReadOnly": !subscriptionAllowsOperations(company.SubscriptionStatus), "subscriptionThrough": company.SubscriptionThrough, "tenantSlug": identity.TenantSlug, "membershipId": identity.MembershipID, "role": identity.Role, "displayName": identity.DisplayName, "email": identity.Email, "platformAdmin": identity.PlatformAdmin})
}

func (app *application) logout(w http.ResponseWriter, r *http.Request) {
	identity, token, err := app.authenticate(r)
	if err != nil {
		writeAuthenticationError(w, err)
		return
	}
	hash := sha256.Sum256([]byte(token))
	if _, err := app.db.Exec(r.Context(), `UPDATE user_sessions SET revoked_at = now() WHERE token_hash = $1 AND user_id = $2`, hash[:], identity.UserID); err != nil {
		app.log.Error("revoke session", "error", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not close session"})
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

type userPreferencesResponse struct {
	Configured     bool   `json:"configured"`
	Theme          string `json:"theme"`
	Accent         string `json:"accent"`
	Density        string `json:"density"`
	Radius         string `json:"radius"`
	Scale          string `json:"scale"`
	SidebarVariant string `json:"sidebarVariant"`
	SidebarMode    string `json:"sidebarMode"`
}

func defaultUserPreferences() userPreferencesResponse {
	return userPreferencesResponse{
		Theme:          "dark",
		Accent:         "company",
		Density:        "comfortable",
		Radius:         "lg",
		Scale:          "md",
		SidebarVariant: "floating",
		SidebarMode:    "full",
	}
}

func validUserPreferences(preferences userPreferencesResponse) bool {
	if preferences.Theme != "light" && preferences.Theme != "dark" && preferences.Theme != "system" {
		return false
	}
	if preferences.Accent != "company" && preferences.Accent != "gold" && preferences.Accent != "ocean" && preferences.Accent != "emerald" && preferences.Accent != "violet" {
		return false
	}
	if preferences.Density != "comfortable" && preferences.Density != "compact" {
		return false
	}
	if preferences.Radius != "sm" && preferences.Radius != "md" && preferences.Radius != "lg" {
		return false
	}
	if preferences.Scale != "xs" && preferences.Scale != "sm" && preferences.Scale != "md" && preferences.Scale != "lg" && preferences.Scale != "xl" {
		return false
	}
	if preferences.SidebarVariant != "default" && preferences.SidebarVariant != "inset" && preferences.SidebarVariant != "floating" {
		return false
	}
	return preferences.SidebarMode == "default" || preferences.SidebarMode == "icon" || preferences.SidebarMode == "full"
}

func (app *application) getUserPreferences(w http.ResponseWriter, r *http.Request) {
	actor, ok := identityFromContext(r.Context())
	if !ok {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "authentication is required"})
		return
	}
	response := defaultUserPreferences()
	err := app.db.QueryRow(r.Context(), `
		SELECT theme, accent, density, radius, scale, sidebar_variant, sidebar_mode
		FROM user_preferences
		WHERE membership_id = $1
	`, actor.MembershipID).Scan(
		&response.Theme,
		&response.Accent,
		&response.Density,
		&response.Radius,
		&response.Scale,
		&response.SidebarVariant,
		&response.SidebarMode,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		writeJSON(w, http.StatusOK, response)
		return
	}
	if err != nil {
		app.log.Error("load user preferences", "error", err, "membership", actor.MembershipID)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not load user preferences"})
		return
	}
	response.Configured = true
	writeJSON(w, http.StatusOK, response)
}

func (app *application) updateUserPreferences(w http.ResponseWriter, r *http.Request) {
	actor, ok := identityFromContext(r.Context())
	if !ok {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "authentication is required"})
		return
	}
	var input userPreferencesResponse
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&input); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid user preferences"})
		return
	}
	input.Theme = strings.TrimSpace(input.Theme)
	input.Accent = strings.TrimSpace(input.Accent)
	input.Density = strings.TrimSpace(input.Density)
	input.Radius = strings.TrimSpace(input.Radius)
	input.Scale = strings.TrimSpace(input.Scale)
	input.SidebarVariant = strings.TrimSpace(input.SidebarVariant)
	input.SidebarMode = strings.TrimSpace(input.SidebarMode)
	if !validUserPreferences(input) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid user preferences"})
		return
	}
	input.Configured = true
	if _, err := app.db.Exec(r.Context(), `
		INSERT INTO user_preferences (membership_id, theme, accent, density, radius, scale, sidebar_variant, sidebar_mode)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
		ON CONFLICT (membership_id) DO UPDATE SET
			theme = EXCLUDED.theme,
			accent = EXCLUDED.accent,
			density = EXCLUDED.density,
			radius = EXCLUDED.radius,
			scale = EXCLUDED.scale,
			sidebar_variant = EXCLUDED.sidebar_variant,
			sidebar_mode = EXCLUDED.sidebar_mode,
			updated_at = now()
	`, actor.MembershipID, input.Theme, input.Accent, input.Density, input.Radius, input.Scale, input.SidebarVariant, input.SidebarMode); err != nil {
		app.log.Error("update user preferences", "error", err, "membership", actor.MembershipID)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not save user preferences"})
		return
	}
	writeJSON(w, http.StatusOK, input)
}

type teamMemberResponse struct {
	MembershipID           string         `json:"membershipId"`
	UserID                 string         `json:"userId"`
	DisplayName            string         `json:"displayName"`
	Email                  string         `json:"email"`
	Role                   string         `json:"role"`
	IsActive               bool           `json:"isActive"`
	IsSystem               bool           `json:"isSystem"`
	PasswordResetProtected bool           `json:"passwordResetProtected,omitempty"`
	CreatedAt              time.Time      `json:"createdAt"`
	LastSeenAt             *time.Time     `json:"lastSeenAt,omitempty"`
	DriverID               *string        `json:"driverId,omitempty"`
	DriverStatus           *string        `json:"driverStatus,omitempty"`
	ActionCount            int64          `json:"actionCount"`
	LastActionAt           *time.Time     `json:"lastActionAt,omitempty"`
	CashBalances           []moneyBalance `json:"cashBalances"`
}

type createTeamMemberRequest struct {
	DisplayName string `json:"displayName"`
	Email       string `json:"email"`
	Password    string `json:"password"`
	Role        string `json:"role"`
	DriverPhone string `json:"driverPhone"`
	DriverID    string `json:"driverId"`
}

type updateTeamMemberRequest struct {
	Role         *string `json:"role"`
	IsActive     *bool   `json:"isActive"`
	Password     *string `json:"password"`
	DriverStatus *string `json:"driverStatus"`
}

var teamRoles = map[string]struct{}{"developer": {}, "owner": {}, "admin": {}, "dispatcher": {}, "driver": {}, "accountant": {}}

func identityFromContext(ctx context.Context) (identity, bool) {
	value, ok := ctx.Value(identityContextKey{}).(identity)
	return value, ok
}

func validateTeamRole(role string) bool {
	_, ok := teamRoles[role]
	return ok
}

func canManageTeamRole(actorRole, memberRole, nextRole string) bool {
	if actorRole == "developer" {
		return validateTeamRole(memberRole) && validateTeamRole(nextRole)
	}
	if memberRole == "developer" || nextRole == "developer" {
		return false
	}
	if actorRole == "owner" {
		return validateTeamRole(memberRole) && validateTeamRole(nextRole)
	}
	return actorRole == "admin" && (memberRole == "dispatcher" || memberRole == "driver") && (nextRole == "dispatcher" || nextRole == "driver")
}

func canDeleteTeamMember(actorRole, memberRole string, memberActive bool) bool {
	if actorRole == "developer" {
		return validateTeamRole(memberRole)
	}
	if memberRole == "developer" {
		return false
	}
	if actorRole == "owner" {
		return validateTeamRole(memberRole)
	}
	if actorRole != "admin" {
		return false
	}
	return !memberActive || memberRole == "dispatcher" || memberRole == "driver"
}

func (app *application) activeDriverID(ctx context.Context, tenantID, membershipID string) (string, error) {
	var driverID string
	err := app.db.QueryRow(ctx, `
		SELECT driver.id::text FROM drivers driver
		JOIN memberships membership ON membership.id=driver.membership_id AND membership.tenant_id=driver.tenant_id
		WHERE driver.tenant_id = $1 AND driver.membership_id = $2 AND membership.is_active
	`, tenantID, membershipID).Scan(&driverID)
	return driverID, err
}

func (app *application) listTeam(w http.ResponseWriter, r *http.Request) {
	slug := strings.ToLower(strings.TrimSpace(r.PathValue("slug")))
	tenant, ok := app.loadTenant(w, r, slug)
	if !ok {
		return
	}
	rows, err := app.db.Query(r.Context(), `
		SELECT m.id::text, u.id::text, u.display_name, u.email, m.role::text, m.is_active, u.is_system, m.created_at,
			(SELECT max(s.last_seen_at) FROM user_sessions s WHERE s.membership_id = m.id AND s.revoked_at IS NULL AND s.expires_at > now())
			, (SELECT d.id::text FROM drivers d WHERE d.membership_id = m.id),
			(SELECT d.status FROM drivers d WHERE d.membership_id = m.id),
			(SELECT count(*) FROM activity_events event WHERE event.actor_membership_id = m.id),
			(SELECT max(event.created_at) FROM activity_events event WHERE event.actor_membership_id = m.id),
			(u.is_platform_admin OR EXISTS(SELECT 1 FROM memberships other WHERE other.user_id=u.id AND other.tenant_id<>m.tenant_id))
		FROM memberships m
		JOIN users u ON u.id = m.user_id
		WHERE m.tenant_id = $1
		ORDER BY m.is_active DESC, u.display_name, u.email
	`, tenant.ID)
	if err != nil {
		app.log.Error("list team", "error", err, "tenant", slug)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not load team"})
		return
	}
	defer rows.Close()
	items := make([]teamMemberResponse, 0)
	for rows.Next() {
		var item teamMemberResponse
		if err := rows.Scan(&item.MembershipID, &item.UserID, &item.DisplayName, &item.Email, &item.Role, &item.IsActive, &item.IsSystem, &item.CreatedAt, &item.LastSeenAt, &item.DriverID, &item.DriverStatus, &item.ActionCount, &item.LastActionAt, &item.PasswordResetProtected); err != nil {
			app.log.Error("scan team", "error", err, "tenant", slug)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not load team"})
			return
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		app.log.Error("iterate team", "error", err, "tenant", slug)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not load team"})
		return
	}
	rows.Close()
	balances, balanceErr := app.driverCashBalances(r.Context(), tenant.ID, "")
	if balanceErr != nil {
		app.publicFailure(w, balanceErr)
		return
	}
	for i := range items {
		items[i].CashBalances = []moneyBalance{}
		if items[i].DriverID != nil {
			for _, b := range balances {
				if b.DriverID == *items[i].DriverID {
					items[i].CashBalances = append(items[i].CashBalances, moneyBalance{Currency: b.Currency, BalanceMinor: b.BalanceMinor})
				}
			}
		}
	}
	unlinked, listErr := app.unlinkedDriverProfiles(r.Context(), tenant.ID)
	if listErr != nil {
		app.publicFailure(w, listErr)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items, "unlinkedDrivers": unlinked})
}

func (app *application) createTeamMember(w http.ResponseWriter, r *http.Request) {
	actor, ok := identityFromContext(r.Context())
	if !ok {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "authentication is required"})
		return
	}
	var input createTeamMemberRequest
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&input); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid team member payload"})
		return
	}
	input.DisplayName = strings.TrimSpace(input.DisplayName)
	input.Email = strings.ToLower(strings.TrimSpace(input.Email))
	input.Role = strings.TrimSpace(input.Role)
	input.DriverPhone = normalizePhone(input.DriverPhone)
	parsed, err := mail.ParseAddress(input.Email)
	if input.DisplayName == "" || len([]rune(input.DisplayName)) > 120 || err != nil || parsed.Address != input.Email || !validateTeamRole(input.Role) || !canManageTeamRole(actor.Role, input.Role, input.Role) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "check name, email and role"})
		return
	}
	if input.Role == "driver" && input.DriverPhone == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "a driver needs a valid international phone number"})
		return
	}
	slug := strings.ToLower(strings.TrimSpace(r.PathValue("slug")))
	tenant, ok := app.loadTenant(w, r, slug)
	if !ok {
		return
	}
	tx, err := app.db.Begin(r.Context())
	if err != nil {
		app.log.Error("start team transaction", "error", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not create team member"})
		return
	}
	defer tx.Rollback(r.Context())
	var userID string
	err = tx.QueryRow(r.Context(), `SELECT id::text FROM users WHERE email = $1`, input.Email).Scan(&userID)
	isNewUser := errors.Is(err, pgx.ErrNoRows)
	if err != nil && !isNewUser {
		app.log.Error("find team user", "error", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not create team member"})
		return
	}
	if isNewUser {
		if len([]rune(input.Password)) < 12 || len(input.Password) > 72 {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "Пароль: от 12 символов, не более 72 байт."})
			return
		}
		passwordHash, err := bcrypt.GenerateFromPassword([]byte(input.Password), bcrypt.DefaultCost)
		if err != nil {
			app.log.Error("hash team password", "error", err)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not create team member"})
			return
		}
		if err := tx.QueryRow(r.Context(), `INSERT INTO users (email, display_name) VALUES ($1, $2) RETURNING id::text`, input.Email, input.DisplayName).Scan(&userID); err != nil {
			app.log.Error("create team user", "error", err)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not create team member"})
			return
		}
		if _, err := tx.Exec(r.Context(), `INSERT INTO user_credentials (user_id, password_hash) VALUES ($1, $2)`, userID, string(passwordHash)); err != nil {
			app.log.Error("create team credentials", "error", err)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not create team member"})
			return
		}
	}
	var item teamMemberResponse
	err = tx.QueryRow(r.Context(), `
		INSERT INTO memberships (tenant_id, user_id, role, is_active)
		VALUES ($1, $2, $3::membership_role, true)
		RETURNING id::text, user_id::text, (SELECT display_name FROM users WHERE id = user_id), (SELECT email FROM users WHERE id = user_id), role::text, is_active, created_at
	`, tenant.ID, userID, input.Role).Scan(&item.MembershipID, &item.UserID, &item.DisplayName, &item.Email, &item.Role, &item.IsActive, &item.CreatedAt)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			writeJSON(w, http.StatusConflict, map[string]string{"error": "this user is already in the company"})
			return
		}
		var pgError *pgconn.PgError
		if errors.As(err, &pgError) && pgError.Code == "23505" {
			writeJSON(w, http.StatusConflict, map[string]string{"error": "this user is already in the company"})
			return
		}
		app.log.Error("create membership", "error", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not create team member"})
		return
	}
	if input.Role == "driver" {
		var driverID string
		var driverErr error
		if input.DriverID != "" {
			driverErr = tx.QueryRow(r.Context(), `UPDATE drivers SET membership_id=$3,full_name=$4,phone_e164=$5,is_active=true,status='ready',updated_at=now()
              WHERE id=$1 AND tenant_id=$2 AND membership_id IS NULL RETURNING id::text`, input.DriverID, tenant.ID, item.MembershipID, input.DisplayName, input.DriverPhone).Scan(&driverID)
		} else {
			driverErr = tx.QueryRow(r.Context(), `INSERT INTO drivers(tenant_id,membership_id,full_name,phone_e164,is_active,status)
              VALUES($1,$2,$3,$4,true,'ready') RETURNING id::text`, tenant.ID, item.MembershipID, input.DisplayName, input.DriverPhone).Scan(&driverID)
		}
		if driverErr != nil {
			if errors.Is(driverErr, pgx.ErrNoRows) {
				writeJSON(w, http.StatusConflict, map[string]string{"error": "Этот водитель уже связан с другим сотрудником или недоступен."})
				return
			}
			var pgError *pgconn.PgError
			if errors.As(driverErr, &pgError) && pgError.Code == "23505" {
				writeJSON(w, http.StatusConflict, map[string]string{"error": "Водитель с этим телефоном уже существует. Выберите его профиль."})
				return
			}
			app.publicFailure(w, driverErr)
			return
		}
		item.DriverID = &driverID
	}
	if err := tx.Commit(r.Context()); err != nil {
		app.log.Error("commit team member", "error", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not create team member"})
		return
	}
	writeJSON(w, http.StatusCreated, item)
}

func (app *application) updateTeamMember(w http.ResponseWriter, r *http.Request) {
	actor, ok := identityFromContext(r.Context())
	if !ok {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "authentication is required"})
		return
	}
	var input updateTeamMemberRequest
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&input); err != nil || (input.Role == nil && input.IsActive == nil && input.Password == nil && input.DriverStatus == nil) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "provide a role, active status or password"})
		return
	}
	if input.Role != nil {
		role := strings.TrimSpace(*input.Role)
		input.Role = &role
		if !validateTeamRole(role) {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid role"})
			return
		}
	}
	if input.Password != nil && (len([]rune(*input.Password)) < 12 || len(*input.Password) > 72) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "Пароль: от 12 символов, не более 72 байт."})
		return
	}
	if input.DriverStatus != nil {
		status := strings.TrimSpace(*input.DriverStatus)
		input.DriverStatus = &status
		if !routeStatusKeyPattern.MatchString(status) {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid driver status"})
			return
		}
	}
	slug := strings.ToLower(strings.TrimSpace(r.PathValue("slug")))
	tenant, ok := app.loadTenant(w, r, slug)
	if !ok {
		return
	}
	var requestedDriverStatus workflowStatusMeta
	if input.DriverStatus != nil {
		var exists bool
		var statusErr error
		requestedDriverStatus, exists, statusErr = app.workflowStatus(r.Context(), tenant.ID, "drivers", *input.DriverStatus)
		if statusErr != nil {
			app.publicFailure(w, statusErr)
			return
		}
		if !exists {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "driver status does not exist"})
			return
		}
	}
	membershipID := strings.TrimSpace(r.PathValue("membershipID"))
	tx, err := app.db.Begin(r.Context())
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not update team member"})
		return
	}
	defer tx.Rollback(r.Context())
	var current teamMemberResponse
	err = tx.QueryRow(r.Context(), `
		SELECT m.id::text, u.id::text, u.display_name, u.email, m.role::text, m.is_active, u.is_system, m.created_at,
			(SELECT d.id::text FROM drivers d WHERE d.membership_id = m.id),
			(SELECT d.status FROM drivers d WHERE d.membership_id = m.id)
		FROM memberships m JOIN users u ON u.id = m.user_id
		WHERE m.id = $1 AND m.tenant_id = $2 FOR UPDATE
	`, membershipID, tenant.ID).Scan(&current.MembershipID, &current.UserID, &current.DisplayName, &current.Email, &current.Role, &current.IsActive, &current.IsSystem, &current.CreatedAt, &current.DriverID, &current.DriverStatus)
	if errors.Is(err, pgx.ErrNoRows) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "team member not found"})
		return
	}
	if err != nil {
		app.log.Error("load team member", "error", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not update team member"})
		return
	}
	nextRole := current.Role
	if input.Role != nil {
		nextRole = *input.Role
	}
	nextActive := current.IsActive
	if input.IsActive != nil {
		nextActive = *input.IsActive
	}
	if current.IsSystem || !canManageTeamRole(actor.Role, current.Role, nextRole) || (current.MembershipID == actor.MembershipID && !nextActive) {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "you cannot make this access change"})
		return
	}
	if input.Password != nil && actor.Role != "owner" && actor.Role != "developer" && actor.Role != "admin" {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "Недостаточно прав для сброса пароля."})
		return
	}
	if input.Password != nil {
		// A company administrator may only manage credentials confined to that company.
		// The user row is already locked by the membership query.
		var protected bool
		err = tx.QueryRow(r.Context(), `SELECT is_platform_admin OR EXISTS(
			SELECT 1 FROM memberships other WHERE other.user_id=users.id AND other.tenant_id<>$2
		) FROM users WHERE id=$1`, current.UserID, tenant.ID).Scan(&protected)
		if err != nil {
			app.publicFailure(w, err)
			return
		}
		if protected {
			writeJSON(w, 403, map[string]string{"error": "Пароль общего или платформенного аккаунта меняется в личном профиле."})
			return
		}
	}
	if nextRole == "driver" && current.DriverID == nil {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "create a new driver account with a phone number instead of changing this role"})
		return
	}
	if actor.Role != "developer" && current.Role == "owner" && current.IsActive && (nextRole != "owner" || !nextActive) {
		var owners int
		if err := tx.QueryRow(r.Context(), `SELECT count(*) FROM memberships WHERE tenant_id = $1 AND role = 'owner' AND is_active`, tenant.ID).Scan(&owners); err != nil {
			app.log.Error("count owners", "error", err)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not update team member"})
			return
		}
		if owners <= 1 {
			writeJSON(w, http.StatusConflict, map[string]string{"error": "В команде должен остаться хотя бы один активный владелец."})
			return
		}
	}
	var item teamMemberResponse
	err = tx.QueryRow(r.Context(), `
		UPDATE memberships SET role = $3::membership_role, is_active = $4
		WHERE id = $1 AND tenant_id = $2
		RETURNING id::text, user_id::text, (SELECT display_name FROM users WHERE id = user_id), (SELECT email FROM users WHERE id = user_id), role::text, is_active, (SELECT is_system FROM users WHERE id = user_id), created_at,
			(SELECT d.id::text FROM drivers d WHERE d.membership_id = memberships.id),
			(SELECT d.status FROM drivers d WHERE d.membership_id = memberships.id)
	`, membershipID, tenant.ID, nextRole, nextActive).Scan(&item.MembershipID, &item.UserID, &item.DisplayName, &item.Email, &item.Role, &item.IsActive, &item.IsSystem, &item.CreatedAt, &item.DriverID, &item.DriverStatus)
	if err != nil {
		app.log.Error("update team membership", "error", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not update team member"})
		return
	}
	if input.Password != nil {
		passwordHash, err := bcrypt.GenerateFromPassword([]byte(*input.Password), bcrypt.DefaultCost)
		if err != nil {
			app.log.Error("hash team password", "error", err)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not update team member"})
			return
		}
		if _, err := tx.Exec(r.Context(), `
			INSERT INTO user_credentials (user_id, password_hash) VALUES ($1, $2)
			ON CONFLICT (user_id) DO UPDATE SET password_hash = EXCLUDED.password_hash, updated_at = now()
		`, current.UserID, string(passwordHash)); err != nil {
			app.log.Error("update team password", "error", err)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not update team member"})
			return
		}
	}
	if !nextActive || input.Password != nil {
		if _, err := tx.Exec(r.Context(), `UPDATE user_sessions SET revoked_at = now() WHERE revoked_at IS NULL AND (membership_id = $1 OR ($2 AND user_id = $3))`, membershipID, input.Password != nil, current.UserID); err != nil {
			app.log.Error("revoke member sessions", "error", err)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not update team member"})
			return
		}
	}
	if current.DriverID != nil {
		driverStatus := "ready"
		driverAvailable := nextActive
		if current.DriverStatus != nil {
			driverStatus = *current.DriverStatus
		}
		if !nextActive {
			driverStatus = "inactive"
			driverAvailable = false
		} else if input.DriverStatus != nil {
			driverStatus = *input.DriverStatus
			driverAvailable = requestedDriverStatus.Available
		}
		if _, err := tx.Exec(r.Context(), `UPDATE drivers SET is_active = $2, status = $3, updated_at = now() WHERE id = $1`, *current.DriverID, driverAvailable, driverStatus); err != nil {
			app.log.Error("sync driver profile", "error", err)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not update team member"})
			return
		}
		item.DriverStatus = &driverStatus
	}
	if err := tx.Commit(r.Context()); err != nil {
		app.log.Error("commit team change", "error", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not update team member"})
		return
	}
	writeJSON(w, http.StatusOK, item)
}

func (app *application) deleteTeamMember(w http.ResponseWriter, r *http.Request) {
	actor, authenticated := identityFromContext(r.Context())
	if !authenticated {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "authentication is required"})
		return
	}
	tenant, ok := app.loadTenant(w, r, strings.ToLower(strings.TrimSpace(r.PathValue("slug"))))
	if !ok {
		return
	}
	membershipID := strings.TrimSpace(r.PathValue("membershipID"))
	if membershipID == actor.MembershipID {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "you cannot delete your own access"})
		return
	}

	tx, err := app.db.Begin(r.Context())
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not delete team member"})
		return
	}
	defer tx.Rollback(r.Context())

	var memberRole string
	var memberActive, memberSystem bool
	err = tx.QueryRow(r.Context(), `
		SELECT membership.role::text, membership.is_active, app_user.is_system
		FROM memberships membership
		JOIN users app_user ON app_user.id = membership.user_id
		WHERE membership.id = $1 AND membership.tenant_id = $2
		FOR UPDATE
	`, membershipID, tenant.ID).Scan(&memberRole, &memberActive, &memberSystem)
	if errors.Is(err, pgx.ErrNoRows) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "team member not found"})
		return
	}
	if err != nil {
		app.log.Error("load team member for deletion", "error", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not delete team member"})
		return
	}
	if memberSystem || !canDeleteTeamMember(actor.Role, memberRole, memberActive) {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "you cannot delete this team member"})
		return
	}
	if actor.Role != "developer" && memberRole == "owner" && memberActive {
		var activeOwners int
		if err := tx.QueryRow(r.Context(), `SELECT count(*) FROM memberships WHERE tenant_id = $1 AND role = 'owner' AND is_active`, tenant.ID).Scan(&activeOwners); err != nil {
			app.log.Error("count owners before deletion", "error", err)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not delete team member"})
			return
		}
		if activeOwners <= 1 {
			writeJSON(w, http.StatusConflict, map[string]string{"error": "В команде должен остаться хотя бы один активный владелец."})
			return
		}
	}
	if _, err := tx.Exec(r.Context(), `
		UPDATE drivers SET is_active = false, updated_at = now()
		WHERE tenant_id = $1 AND membership_id = $2
	`, tenant.ID, membershipID); err != nil {
		app.log.Error("deactivate deleted team driver", "error", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not delete team member"})
		return
	}
	command, err := tx.Exec(r.Context(), `DELETE FROM memberships WHERE id = $1 AND tenant_id = $2`, membershipID, tenant.ID)
	if err != nil {
		app.log.Error("delete team membership", "error", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not delete team member"})
		return
	}
	if command.RowsAffected() != 1 {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "team member not found"})
		return
	}
	if err := tx.Commit(r.Context()); err != nil {
		app.log.Error("commit team member deletion", "error", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not delete team member"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"id": membershipID})
}

type tenant struct {
	SubscriptionThrough          *string
	ConfiguredSubscriptionStatus string
	ID                           string
	Name                         string
	Timezone                     string
	BaseCurrency                 string
	SubscriptionStatus           string
}

type tripResponse struct {
	Operations      *tripOperations `json:"operations,omitempty"`
	ID              string          `json:"id"`
	Kind            string          `json:"kind"`
	Status          string          `json:"status"`
	Origin          string          `json:"origin"`
	Destination     string          `json:"destination"`
	StartsAt        time.Time       `json:"startsAt"`
	EndsAt          time.Time       `json:"endsAt"`
	Capacity        int16           `json:"capacity"`
	AvailableSeats  int             `json:"availableSeats"`
	PriceMinor      int64           `json:"priceMinor"`
	PricingMode     string          `json:"pricingMode"`
	Currency        string          `json:"currency"`
	RouteID         *string         `json:"routeId,omitempty"`
	VehicleID       *string         `json:"vehicleId,omitempty"`
	DriverID        *string         `json:"driverId,omitempty"`
	Notes           string          `json:"notes,omitempty"`
	Vehicle         string          `json:"vehicle"`
	Driver          string          `json:"driver"`
	DriverConnected *bool           `json:"driverConnected,omitempty"`
	CustomData      map[string]any  `json:"customData,omitempty"`
}

type dashboardTripResponse struct {
	Operations  *tripOperations `json:"operations,omitempty"`
	ID          string          `json:"id"`
	Origin      string          `json:"origin"`
	Destination string          `json:"destination"`
	StartsAt    time.Time       `json:"startsAt"`
	Status      string          `json:"status"`
	Vehicle     string          `json:"vehicle"`
	Driver      string          `json:"driver"`
	Capacity    int16           `json:"capacity"`
	BookedSeats int64           `json:"bookedSeats"`
}

type dashboardVehicleResponse struct {
	ID               string `json:"id"`
	Name             string `json:"name"`
	Route            string `json:"route"`
	TripStatus       string `json:"tripStatus,omitempty"`
	Capacity         int16  `json:"capacity"`
	BookedSeats      int64  `json:"bookedSeats"`
	OccupancyPercent int64  `json:"occupancyPercent"`
}

type dashboardResponse struct {
	Date                 string                     `json:"date"`
	Timezone             string                     `json:"timezone"`
	Currency             string                     `json:"currency"`
	TripCount            int64                      `json:"tripCount"`
	PassengerCount       int64                      `json:"passengerCount"`
	VehiclesOnLine       int64                      `json:"vehiclesOnLine"`
	ActiveVehicleCount   int64                      `json:"activeVehicleCount"`
	ExpectedRevenueMinor int64                      `json:"expectedRevenueMinor"`
	Trips                []dashboardTripResponse    `json:"trips"`
	Vehicles             []dashboardVehicleResponse `json:"vehicles"`
}

func (app *application) dashboardSummary(w http.ResponseWriter, r *http.Request) {
	slug := strings.ToLower(strings.TrimSpace(r.PathValue("slug")))
	tenant, ok := app.loadTenant(w, r, slug)
	if !ok {
		return
	}

	location, err := time.LoadLocation(tenant.Timezone)
	if err != nil {
		app.log.Error("load tenant timezone", "error", err, "tenant", slug, "timezone", tenant.Timezone)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not load dashboard"})
		return
	}
	now := time.Now().In(location)
	dayStart := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, location)
	dayEnd := dayStart.AddDate(0, 0, 1)
	response := dashboardResponse{
		Date:     dayStart.Format("2006-01-02"),
		Timezone: tenant.Timezone,
		Currency: tenant.BaseCurrency,
		Trips:    make([]dashboardTripResponse, 0),
		Vehicles: make([]dashboardVehicleResponse, 0),
	}

	err = app.db.QueryRow(r.Context(), `
		WITH today_trips AS (
			SELECT id, status FROM trips
			WHERE tenant_id = $1 AND starts_at >= $2 AND starts_at < $3 AND status <> 'cancelled'
		)
		SELECT
			COUNT(DISTINCT tt.id)::bigint,
			COALESCE(SUM(b.seats) FILTER (WHERE workflow_status_phase(b.tenant_id,'bookings',b.status) IN ('pending','confirmed','completed') OR (workflow_status_phase(b.tenant_id,'bookings',b.status)='awaiting_payment' AND b.payment_hold_expires_at > now())), 0)::bigint,
			COALESCE(SUM(b.price_minor) FILTER (WHERE workflow_status_phase(b.tenant_id,'bookings',b.status) IN ('pending','confirmed','completed') OR (workflow_status_phase(b.tenant_id,'bookings',b.status)='awaiting_payment' AND b.payment_hold_expires_at > now())), 0)::bigint,
			(SELECT COUNT(DISTINCT t.vehicle_id)::bigint FROM trips t WHERE t.tenant_id = $1 AND t.starts_at >= $2 AND t.starts_at < $3 AND workflow_status_phase(t.tenant_id,'trips',t.status) IN ('planned','assigned','in_progress') AND t.vehicle_id IS NOT NULL),
			(SELECT COUNT(*)::bigint FROM vehicles v WHERE v.tenant_id = $1 AND v.is_active)
		FROM today_trips tt
		LEFT JOIN bookings b ON b.trip_id = tt.id AND b.tenant_id = $1
	`, tenant.ID, dayStart, dayEnd).Scan(
		&response.TripCount,
		&response.PassengerCount,
		&response.ExpectedRevenueMinor,
		&response.VehiclesOnLine,
		&response.ActiveVehicleCount,
	)
	if err != nil {
		app.log.Error("load dashboard totals", "error", err, "tenant", slug)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not load dashboard"})
		return
	}

	trips, err := app.db.Query(r.Context(), `
		SELECT t.id::text, t.origin_name, t.destination_name, t.starts_at, t.status::text,
			COALESCE(v.name, ''), COALESCE(d.full_name, ''), t.capacity,trip_occupied_seats(t,0,NULL,true)
		FROM trips t
		LEFT JOIN vehicles v ON v.id = t.vehicle_id
		LEFT JOIN drivers d ON d.id = t.driver_id
		WHERE t.tenant_id = $1 AND t.starts_at >= $2 AND t.starts_at < $3 AND t.status <> 'cancelled'
		ORDER BY t.starts_at
		LIMIT 6
	`, tenant.ID, dayStart, dayEnd)
	if err != nil {
		app.log.Error("load dashboard trips", "error", err, "tenant", slug)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not load dashboard"})
		return
	}
	defer trips.Close()
	for trips.Next() {
		var trip dashboardTripResponse
		if err := trips.Scan(&trip.ID, &trip.Origin, &trip.Destination, &trip.StartsAt, &trip.Status, &trip.Vehicle, &trip.Driver, &trip.Capacity, &trip.BookedSeats); err != nil {
			app.log.Error("scan dashboard trip", "error", err, "tenant", slug)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not load dashboard"})
			return
		}
		response.Trips = append(response.Trips, trip)
	}
	if err := trips.Err(); err != nil {
		app.log.Error("iterate dashboard trips", "error", err, "tenant", slug)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not load dashboard"})
		return
	}

	vehicles, err := app.db.Query(r.Context(), `
		SELECT v.id::text, v.name, COALESCE(t.origin_name || ' → ' || t.destination_name, ''),
			COALESCE(t.status::text, ''), v.capacity,
			COALESCE(t.booked_seats, 0)::bigint,
			CASE WHEN v.capacity > 0 THEN LEAST(100, (COALESCE(t.booked_seats, 0) * 100 / v.capacity)) ELSE 0 END::bigint
		FROM vehicles v
		LEFT JOIN LATERAL (
			SELECT trip.origin_name, trip.destination_name, trip.status,trip_occupied_seats(trip,0,NULL,true) AS booked_seats
			FROM trips trip
			WHERE trip.vehicle_id = v.id AND trip.tenant_id = v.tenant_id
				AND trip.starts_at >= $2 AND trip.starts_at < $3 AND trip.status <> 'cancelled'
			ORDER BY trip.starts_at
			LIMIT 1
		) t ON true
		WHERE v.tenant_id = $1 AND v.is_active
		ORDER BY (t.status IS NULL), t.status = 'in_progress' DESC, v.name
		LIMIT 5
	`, tenant.ID, dayStart, dayEnd)
	if err != nil {
		app.log.Error("load dashboard vehicles", "error", err, "tenant", slug)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not load dashboard"})
		return
	}
	defer vehicles.Close()
	for vehicles.Next() {
		var vehicle dashboardVehicleResponse
		if err := vehicles.Scan(&vehicle.ID, &vehicle.Name, &vehicle.Route, &vehicle.TripStatus, &vehicle.Capacity, &vehicle.BookedSeats, &vehicle.OccupancyPercent); err != nil {
			app.log.Error("scan dashboard vehicle", "error", err, "tenant", slug)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not load dashboard"})
			return
		}
		response.Vehicles = append(response.Vehicles, vehicle)
	}
	if err := vehicles.Err(); err != nil {
		app.log.Error("iterate dashboard vehicles", "error", err, "tenant", slug)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not load dashboard"})
		return
	}

	vehicles.Close()
	ids := []string{}
	for _, trip := range response.Trips {
		ids = append(ids, trip.ID)
	}
	operations, err := readTripOperations(r.Context(), app.db, tenant.ID, ids)
	if err != nil {
		app.publicFailure(w, err)
		return
	}
	for i := range response.Trips {
		response.Trips[i].Operations = operations[response.Trips[i].ID]
	}
	writeJSON(w, http.StatusOK, response)
}

func (app *application) listTrips(w http.ResponseWriter, r *http.Request) {
	slug := strings.ToLower(r.PathValue("slug"))
	if slug == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "tenant slug is required"})
		return
	}

	tenant, ok := app.loadTenant(w, r, slug)
	if !ok {
		return
	}

	location, err := time.LoadLocation(tenant.Timezone)
	if err != nil {
		app.log.Error("load tenant timezone", "error", err, "tenant", slug, "timezone", tenant.Timezone)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not load trips"})
		return
	}

	var startsFrom, startsUntil *time.Time
	if rawDay := r.URL.Query().Get("date"); rawDay != "" {
		parsedDay, err := time.ParseInLocation("2006-01-02", rawDay, location)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "date must use YYYY-MM-DD"})
			return
		}
		until := parsedDay.AddDate(0, 0, 1)
		startsFrom, startsUntil = &parsedDay, &until
	}

	rows, err := app.db.Query(r.Context(), `
		SELECT
			t.id::text, t.kind::text, t.status::text, t.origin_name, t.destination_name,
			t.starts_at, t.ends_at, t.capacity, t.price_minor, t.pricing_mode, t.currency, t.custom_data, t.route_id::text, t.vehicle_id::text, t.driver_id::text, COALESCE(t.notes, ''),
			COALESCE(v.name, ''), COALESCE(d.full_name, ''), EXISTS(SELECT 1 FROM memberships m WHERE m.id=d.membership_id AND m.tenant_id=t.tenant_id AND m.is_active AND m.role::text IN ('driver','developer')),
			GREATEST(0,t.capacity-trip_occupied_seats(t,0,NULL,true))
		FROM trips t
		JOIN tenants tenant ON tenant.id = t.tenant_id
		LEFT JOIN vehicles v ON v.id = t.vehicle_id
		LEFT JOIN drivers d ON d.id = t.driver_id
		WHERE t.tenant_id = $1
		  AND ($2::timestamptz IS NULL OR t.starts_at >= $2)
		  AND ($3::timestamptz IS NULL OR t.starts_at < $3)
		ORDER BY t.starts_at ASC, t.id ASC
	`, tenant.ID, startsFrom, startsUntil)
	if err != nil {
		app.log.Error("list trips", "error", err, "tenant", slug)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not load trips"})
		return
	}
	defer rows.Close()

	trips := make([]tripResponse, 0)
	for rows.Next() {
		var trip tripResponse
		var customData []byte
		if err := rows.Scan(
			&trip.ID, &trip.Kind, &trip.Status, &trip.Origin, &trip.Destination,
			&trip.StartsAt, &trip.EndsAt, &trip.Capacity, &trip.PriceMinor, &trip.PricingMode, &trip.Currency,
			&customData, &trip.RouteID, &trip.VehicleID, &trip.DriverID, &trip.Notes, &trip.Vehicle, &trip.Driver, &trip.DriverConnected, &trip.AvailableSeats,
		); err != nil {
			app.log.Error("scan trip", "error", err)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not load trips"})
			return
		}
		trip.CustomData, err = decodeCustomData(customData)
		if err != nil {
			app.log.Error("decode trip custom data", "error", err)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not load trips"})
			return
		}
		trips = append(trips, trip)
	}
	if err := rows.Err(); err != nil {
		app.log.Error("iterate trips", "error", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not load trips"})
		return
	}

	rows.Close()
	tripIDs := make([]string, 0, len(trips))
	for _, trip := range trips {
		tripIDs = append(tripIDs, trip.ID)
	}
	operations, err := readTripOperations(r.Context(), app.db, tenant.ID, tripIDs)
	if err != nil {
		app.publicFailure(w, err)
		return
	}
	for i := range trips {
		trips[i].Operations = operations[trips[i].ID]
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": trips, "timezone": tenant.Timezone})
}

type tripResourceResponse struct {
	ID           string `json:"id"`
	Name         string `json:"name"`
	Capacity     int16  `json:"capacity,omitempty"`
	VehicleClass string `json:"vehicleClass,omitempty"`
}

type routeResourceResponse struct {
	DefaultDriverID    string           `json:"defaultDriverId"`
	ID                 string           `json:"id"`
	Name               string           `json:"name"`
	Origin             string           `json:"origin"`
	Destination        string           `json:"destination"`
	Currency           string           `json:"currency"`
	DefaultPriceMinor  int64            `json:"defaultPriceMinor"`
	DefaultPricingMode string           `json:"defaultPricingMode"`
	DriverPayMinor     int64            `json:"driverPayMinor"`
	TariffMode         string           `json:"tariffMode"`
	DistanceKM         float64          `json:"distanceKm"`
	VehicleClassRates  map[string]int64 `json:"vehicleClassRates"`
}

type routeResponse struct {
	DefaultDriverID    string           `json:"defaultDriverId"`
	ID                 string           `json:"id"`
	Name               string           `json:"name"`
	Origin             string           `json:"origin"`
	Destination        string           `json:"destination"`
	Currency           string           `json:"currency"`
	DefaultPriceMinor  int64            `json:"defaultPriceMinor"`
	DefaultPricingMode string           `json:"defaultPricingMode"`
	DriverPayMinor     int64            `json:"driverPayMinor"`
	IsActive           bool             `json:"isActive"`
	Status             string           `json:"status"`
	TariffMode         string           `json:"tariffMode"`
	DistanceKM         float64          `json:"distanceKm"`
	VehicleClassRates  map[string]int64 `json:"vehicleClassRates"`
}

type routeStatusResponse struct {
	Key           string `json:"key"`
	Label         string `json:"label"`
	Tone          string `json:"tone"`
	SemanticPhase string `json:"semanticPhase"`
	IsAvailable   bool   `json:"isAvailable"`
	IsTerminal    bool   `json:"isTerminal"`
	IsSystem      bool   `json:"isSystem"`
}

type workflowStatusMeta struct {
	Phase     string
	Available bool
	Terminal  bool
}

func (app *application) workflowStatus(ctx context.Context, tenantID, entity, key string) (workflowStatusMeta, bool, error) {
	var status workflowStatusMeta
	err := app.db.QueryRow(ctx, `
		SELECT semantic_phase, is_available, is_terminal
		FROM workflow_statuses
		WHERE tenant_id=$1 AND entity_type=$2 AND key=$3
	`, tenantID, entity, strings.TrimSpace(key)).Scan(&status.Phase, &status.Available, &status.Terminal)
	if errors.Is(err, pgx.ErrNoRows) {
		return workflowStatusMeta{}, false, nil
	}
	return status, err == nil, err
}

func (app *application) listRoutes(w http.ResponseWriter, r *http.Request) {
	slug := strings.ToLower(r.PathValue("slug"))
	tenant, ok := app.loadTenant(w, r, slug)
	if !ok {
		return
	}
	rows, err := app.db.Query(r.Context(), `
		SELECT id::text, name, origin_name, destination_name, currency, default_price_minor, default_pricing_mode, driver_pay_minor, is_active, status, tariff_mode, distance_km::float8, vehicle_class_rates, COALESCE(default_driver_id::text,'')
		FROM routes WHERE tenant_id = $1 ORDER BY is_active DESC, name
	`, tenant.ID)
	if err != nil {
		app.log.Error("list routes", "error", err, "tenant", slug)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not load routes"})
		return
	}
	defer rows.Close()
	items := make([]routeResponse, 0)
	for rows.Next() {
		var item routeResponse
		var rates []byte
		if err := rows.Scan(&item.ID, &item.Name, &item.Origin, &item.Destination, &item.Currency, &item.DefaultPriceMinor, &item.DefaultPricingMode, &item.DriverPayMinor, &item.IsActive, &item.Status, &item.TariffMode, &item.DistanceKM, &rates, &item.DefaultDriverID); err != nil {
			app.log.Error("scan route", "error", err)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not load routes"})
			return
		}
		if err := json.Unmarshal(rates, &item.VehicleClassRates); err != nil {
			app.publicFailure(w, err)
			return
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		app.log.Error("iterate routes", "error", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not load routes"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items, "currency": tenant.BaseCurrency})
}

type routeInput struct {
	DefaultDriverID    *string          `json:"defaultDriverId,omitempty"`
	Navigation         *routeNavigation `json:"navigation,omitempty"`
	Name               string           `json:"name"`
	Origin             string           `json:"origin"`
	Destination        string           `json:"destination"`
	Currency           string           `json:"currency"`
	DefaultPriceMinor  int64            `json:"defaultPriceMinor"`
	DefaultPricingMode string           `json:"defaultPricingMode"`
	DriverPayMinor     int64            `json:"driverPayMinor"`
	IsActive           *bool            `json:"isActive,omitempty"`
	Status             string           `json:"status"`
	TariffMode         string           `json:"tariffMode"`
	DistanceKM         float64          `json:"distanceKm"`
	VehicleClassRates  map[string]int64 `json:"vehicleClassRates"`
}

func validateRouteInput(input *routeInput, fallbackCurrency string) bool {
	input.Name = strings.TrimSpace(input.Name)
	input.Origin = strings.TrimSpace(input.Origin)
	input.Destination = strings.TrimSpace(input.Destination)
	input.Currency = strings.ToUpper(strings.TrimSpace(input.Currency))
	input.DefaultPricingMode = normalizePricingMode(input.DefaultPricingMode)
	input.Status = strings.ToLower(strings.TrimSpace(input.Status))
	input.TariffMode = strings.ToLower(strings.TrimSpace(input.TariffMode))
	if input.TariffMode == "" {
		input.TariffMode = "fixed"
	}
	if input.Status == "" {
		if input.IsActive != nil && !*input.IsActive {
			input.Status = "inactive"
		} else {
			input.Status = "active"
		}
	}
	if input.Currency == "" {
		input.Currency = fallbackCurrency
	}
	if input.TariffMode != "fixed" && input.TariffMode != "per_km" {
		return false
	}
	if math.IsNaN(input.DistanceKM) || math.IsInf(input.DistanceKM, 0) || input.DistanceKM < 0 || input.DistanceKM > 100000 {
		return false
	}
	if input.VehicleClassRates == nil {
		input.VehicleClassRates = map[string]int64{}
	}
	normalizedRates := make(map[string]int64, len(input.VehicleClassRates))
	for class, rate := range input.VehicleClassRates {
		class = strings.ToLower(strings.TrimSpace(class))
		if class == "" || len(class) > 64 || rate < 0 || rate > 1_000_000_000 {
			return false
		}
		normalizedRates[class] = rate
	}
	input.VehicleClassRates = normalizedRates
	if input.TariffMode == "per_km" && (input.DistanceKM <= 0 || len(input.VehicleClassRates) == 0) {
		return false
	}
	return input.Name != "" && input.Origin != "" && input.Destination != "" && len([]rune(input.Name)) <= 160 && len([]rune(input.Origin)) <= 120 && len([]rune(input.Destination)) <= 120 && validBookingCurrency(input.Currency) && input.DefaultPriceMinor >= 0 && input.DefaultPriceMinor <= 10_000_000_000 && input.DriverPayMinor >= 0 && input.DriverPayMinor <= 10_000_000_000 && isPricingMode(input.DefaultPricingMode) && routeStatusKeyPattern.MatchString(input.Status)
}

var routeStatusKeyPattern = regexp.MustCompile(`^[a-z0-9_]{2,64}$`)

func (app *application) routeStatusAvailability(r *http.Request, tenantID, status string) (bool, bool, error) {
	meta, exists, err := app.workflowStatus(r.Context(), tenantID, "routes", status)
	return meta.Available, exists, err
}

func normalizePricingMode(value string) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return "per_passenger"
	}
	return value
}

func isPricingMode(value string) bool {
	return value == "per_passenger" || value == "per_booking"
}

func priceForBooking(unitPrice int64, seats int16, pricingMode string) (int64, bool) {
	if pricingMode == "per_booking" {
		return unitPrice, true
	}
	if unitPrice > (1<<63-1)/int64(seats) {
		return 0, false
	}
	return unitPrice * int64(seats), true
}

func (app *application) createRoute(w http.ResponseWriter, r *http.Request) {
	slug := strings.ToLower(r.PathValue("slug"))
	tenant, ok := app.loadTenant(w, r, slug)
	if !ok {
		return
	}
	var input routeInput
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&input); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "Проверьте поля маршрута."})
		return
	}
	if input.Navigation != nil {
		built, err := prepareRouteNavigation(r.Context(), *input.Navigation)
		if err != nil {
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": "Не удалось построить дорогу. Уточните точки или повторите попытку."})
			return
		}
		input.Navigation = &built
		input.DistanceKM = math.Round(built.DistanceMeters/10) / 100
	}
	if !validateRouteInput(&input, tenant.BaseCurrency) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "route name, cities, tariff and a supported currency are required"})
		return
	}
	available, exists, statusErr := app.routeStatusAvailability(r, tenant.ID, input.Status)
	if statusErr != nil {
		app.publicFailure(w, statusErr)
		return
	}
	if !exists {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "route status does not exist"})
		return
	}
	if !app.validateRouteDefaultDriver(w, r, tenant.ID, input.DefaultDriverID) {
		return
	}
	var item routeResponse
	ratesJSON, _ := json.Marshal(input.VehicleClassRates)
	var navigationJSON any
	if input.Navigation != nil {
		navigationJSON, _ = json.Marshal(input.Navigation)
	}
	err := app.db.QueryRow(r.Context(), `
		INSERT INTO routes (tenant_id, name, origin_name, destination_name, currency, default_price_minor, default_pricing_mode, driver_pay_minor, is_active, status, tariff_mode, distance_km, vehicle_class_rates, navigation, default_driver_id)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, NULLIF($15,'')::uuid)
		RETURNING id::text, name, origin_name, destination_name, currency, default_price_minor, default_pricing_mode, driver_pay_minor, is_active, status, tariff_mode, distance_km::float8, vehicle_class_rates, COALESCE(default_driver_id::text,'')
	`, tenant.ID, input.Name, input.Origin, input.Destination, input.Currency, input.DefaultPriceMinor, input.DefaultPricingMode, input.DriverPayMinor, available, input.Status, input.TariffMode, input.DistanceKM, ratesJSON, navigationJSON, routeDefaultDriverValue(input.DefaultDriverID)).Scan(&item.ID, &item.Name, &item.Origin, &item.Destination, &item.Currency, &item.DefaultPriceMinor, &item.DefaultPricingMode, &item.DriverPayMinor, &item.IsActive, &item.Status, &item.TariffMode, &item.DistanceKM, &ratesJSON, &item.DefaultDriverID)
	if err != nil {
		app.log.Error("create route", "error", err, "tenant", slug)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not create route"})
		return
	}
	if err := json.Unmarshal(ratesJSON, &item.VehicleClassRates); err != nil {
		app.publicFailure(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"item": item})
}

func (app *application) updateRoute(w http.ResponseWriter, r *http.Request) {
	slug := strings.ToLower(r.PathValue("slug"))
	routeID := strings.TrimSpace(r.PathValue("routeID"))
	tenant, ok := app.loadTenant(w, r, slug)
	if !ok {
		return
	}
	var input routeInput
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&input); err != nil || !validateRouteInput(&input, tenant.BaseCurrency) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "route name, cities and 3-letter currency are required"})
		return
	}
	available, exists, statusErr := app.routeStatusAvailability(r, tenant.ID, input.Status)
	if statusErr != nil {
		app.publicFailure(w, statusErr)
		return
	}
	if !exists {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "route status does not exist"})
		return
	}
	if !app.validateRouteDefaultDriver(w, r, tenant.ID, input.DefaultDriverID) {
		return
	}
	var item routeResponse
	ratesJSON, _ := json.Marshal(input.VehicleClassRates)
	err := app.db.QueryRow(r.Context(), `
		UPDATE routes SET name = $1, origin_name = $2, destination_name = $3, currency = $4, default_price_minor = $5, default_pricing_mode = $6, driver_pay_minor=$7, is_active = $8, status = $9, tariff_mode=$10, distance_km=$11, vehicle_class_rates=$12, default_driver_id=CASE WHEN $15 THEN NULLIF($16,'')::uuid ELSE default_driver_id END, updated_at = now()
		WHERE id = $13 AND tenant_id = $14
		RETURNING id::text, name, origin_name, destination_name, currency, default_price_minor, default_pricing_mode, driver_pay_minor, is_active, status, tariff_mode, distance_km::float8, vehicle_class_rates, COALESCE(default_driver_id::text,'')
	`, input.Name, input.Origin, input.Destination, input.Currency, input.DefaultPriceMinor, input.DefaultPricingMode, input.DriverPayMinor, available, input.Status, input.TariffMode, input.DistanceKM, ratesJSON, routeID, tenant.ID, input.DefaultDriverID != nil, routeDefaultDriverValue(input.DefaultDriverID)).Scan(&item.ID, &item.Name, &item.Origin, &item.Destination, &item.Currency, &item.DefaultPriceMinor, &item.DefaultPricingMode, &item.DriverPayMinor, &item.IsActive, &item.Status, &item.TariffMode, &item.DistanceKM, &ratesJSON, &item.DefaultDriverID)
	if errors.Is(err, pgx.ErrNoRows) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "route not found"})
		return
	}
	if err != nil {
		app.log.Error("update route", "error", err, "tenant", slug)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not update route"})
		return
	}
	if err := json.Unmarshal(ratesJSON, &item.VehicleClassRates); err != nil {
		app.publicFailure(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"item": item})
}

func (app *application) listRouteStatuses(w http.ResponseWriter, r *http.Request) {
	app.listStatusesForEntity(w, r, "routes")
}

var workflowEntities = map[string]bool{"routes": true, "vehicles": true, "drivers": true, "trips": true, "requests": true, "bookings": true, "payments": true}

func (app *application) listWorkflowStatuses(w http.ResponseWriter, r *http.Request) {
	entity := strings.TrimSpace(r.URL.Query().Get("entity"))
	if !workflowEntities[entity] {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "workflow entity is invalid"})
		return
	}
	app.listStatusesForEntity(w, r, entity)
}

func (app *application) listStatusesForEntity(w http.ResponseWriter, r *http.Request, entity string) {
	tenant, ok := app.loadTenant(w, r, strings.ToLower(r.PathValue("slug")))
	if !ok {
		return
	}
	rows, err := app.db.Query(r.Context(), `SELECT key,label,tone,semantic_phase,is_available,is_terminal,is_system FROM workflow_statuses WHERE tenant_id=$1 AND entity_type=$2 ORDER BY position,created_at`, tenant.ID, entity)
	if err != nil {
		app.publicFailure(w, err)
		return
	}
	defer rows.Close()
	items := make([]routeStatusResponse, 0)
	for rows.Next() {
		var item routeStatusResponse
		if err := rows.Scan(&item.Key, &item.Label, &item.Tone, &item.SemanticPhase, &item.IsAvailable, &item.IsTerminal, &item.IsSystem); err != nil {
			app.publicFailure(w, err)
			return
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		app.publicFailure(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

type routeStatusInput struct {
	Entity        string `json:"entity"`
	Label         string `json:"label"`
	Tone          string `json:"tone"`
	SemanticPhase string `json:"semanticPhase"`
	IsAvailable   bool   `json:"isAvailable"`
	IsTerminal    bool   `json:"isTerminal"`
}

func (app *application) createRouteStatus(w http.ResponseWriter, r *http.Request) {
	app.createStatusForEntity(w, r, "routes")
}

func (app *application) createWorkflowStatus(w http.ResponseWriter, r *http.Request) {
	app.createStatusForEntity(w, r, "")
}

func (app *application) createStatusForEntity(w http.ResponseWriter, r *http.Request, fallbackEntity string) {
	tenant, ok := app.loadTenant(w, r, strings.ToLower(r.PathValue("slug")))
	if !ok {
		return
	}
	var input routeStatusInput
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&input); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid route status"})
		return
	}
	input.Label = strings.TrimSpace(input.Label)
	input.Tone = strings.TrimSpace(input.Tone)
	input.Entity = strings.TrimSpace(input.Entity)
	if input.Entity == "" {
		input.Entity = fallbackEntity
	}
	input.SemanticPhase = strings.TrimSpace(input.SemanticPhase)
	if input.SemanticPhase == "" {
		input.SemanticPhase = "active"
	}
	if input.Tone == "" {
		input.Tone = "neutral"
	}
	if !workflowEntities[input.Entity] || len([]rune(input.Label)) < 1 || len([]rune(input.Label)) > 80 || !routeStatusKeyPattern.MatchString(input.SemanticPhase) || !map[string]bool{"success": true, "warning": true, "danger": true, "info": true, "neutral": true, "violet": true}[input.Tone] {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "status name and tone are invalid"})
		return
	}
	var item routeStatusResponse
	err := app.db.QueryRow(r.Context(), `INSERT INTO workflow_statuses(tenant_id,entity_type,key,label,tone,semantic_phase,is_available,is_terminal,position) VALUES($1,$2,'custom_'||replace(gen_random_uuid()::text,'-',''),$3,$4,$5,$6,$7,1000) RETURNING key,label,tone,semantic_phase,is_available,is_terminal,is_system`, tenant.ID, input.Entity, input.Label, input.Tone, input.SemanticPhase, input.IsAvailable, input.IsTerminal).Scan(&item.Key, &item.Label, &item.Tone, &item.SemanticPhase, &item.IsAvailable, &item.IsTerminal, &item.IsSystem)
	if err != nil {
		app.publicFailure(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"item": item})
}

func (app *application) updateRouteStatus(w http.ResponseWriter, r *http.Request) {
	app.updateStatusForEntity(w, r, "routes")
}

func (app *application) updateWorkflowStatus(w http.ResponseWriter, r *http.Request) {
	app.updateStatusForEntity(w, r, "")
}

func (app *application) updateStatusForEntity(w http.ResponseWriter, r *http.Request, fallbackEntity string) {
	tenant, ok := app.loadTenant(w, r, strings.ToLower(r.PathValue("slug")))
	if !ok {
		return
	}
	statusKey := strings.TrimSpace(r.PathValue("statusKey"))
	var input routeStatusInput
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&input); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid route status"})
		return
	}
	input.Label = strings.TrimSpace(input.Label)
	input.Tone = strings.TrimSpace(input.Tone)
	input.Entity = strings.TrimSpace(input.Entity)
	if input.Entity == "" {
		input.Entity = fallbackEntity
	}
	if !workflowEntities[input.Entity] || len([]rune(input.Label)) < 1 || len([]rune(input.Label)) > 80 || !map[string]bool{"success": true, "warning": true, "danger": true, "info": true, "neutral": true, "violet": true}[input.Tone] {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "status name and tone are invalid"})
		return
	}
	tx, err := app.db.Begin(r.Context())
	if err != nil {
		app.publicFailure(w, err)
		return
	}
	defer tx.Rollback(r.Context())
	var item routeStatusResponse
	err = tx.QueryRow(r.Context(), `
		UPDATE workflow_statuses
		SET label=$1,tone=$2,is_available=$3,updated_at=now()
		WHERE tenant_id=$4 AND entity_type=$5 AND key=$6
		RETURNING key,label,tone,semantic_phase,is_available,is_terminal,is_system
	`, input.Label, input.Tone, input.IsAvailable, tenant.ID, input.Entity, statusKey).Scan(&item.Key, &item.Label, &item.Tone, &item.SemanticPhase, &item.IsAvailable, &item.IsTerminal, &item.IsSystem)
	if errors.Is(err, pgx.ErrNoRows) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "route status not found"})
		return
	}
	if err != nil {
		app.publicFailure(w, err)
		return
	}
	table := map[string]string{"routes": "routes", "vehicles": "vehicles", "drivers": "drivers"}[input.Entity]
	if table != "" {
		query := `UPDATE ` + table + ` SET is_active=$1,updated_at=now() WHERE tenant_id=$2 AND status=$3`
		if _, err := tx.Exec(r.Context(), query, item.IsAvailable, tenant.ID, item.Key); err != nil {
			app.publicFailure(w, err)
			return
		}
	}
	if err := tx.Commit(r.Context()); err != nil {
		app.publicFailure(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"item": item})
}

type availabilityBlockResponse struct {
	ID        string    `json:"id"`
	RouteID   *string   `json:"routeId,omitempty"`
	RouteName string    `json:"routeName,omitempty"`
	StartsAt  time.Time `json:"startsAt"`
	EndsAt    time.Time `json:"endsAt"`
	Reason    string    `json:"reason,omitempty"`
}

type availabilityBlockInput struct {
	RouteID  string `json:"routeId"`
	StartsAt string `json:"startsAt"`
	EndsAt   string `json:"endsAt"`
	Reason   string `json:"reason"`
}

func (app *application) listAvailabilityBlocks(w http.ResponseWriter, r *http.Request) {
	slug := strings.ToLower(strings.TrimSpace(r.PathValue("slug")))
	tenant, ok := app.loadTenant(w, r, slug)
	if !ok {
		return
	}
	location, err := time.LoadLocation(tenant.Timezone)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not load availability"})
		return
	}
	from := time.Now().In(location).Truncate(24 * time.Hour)
	to := from.AddDate(0, 2, 0)
	if value := r.URL.Query().Get("from"); value != "" {
		parsed, err := time.ParseInLocation("2006-01-02", value, location)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "from must use YYYY-MM-DD"})
			return
		}
		from = parsed
	}
	if value := r.URL.Query().Get("to"); value != "" {
		parsed, err := time.ParseInLocation("2006-01-02", value, location)
		if err != nil || !parsed.After(from) {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "to must use YYYY-MM-DD and be after from"})
			return
		}
		to = parsed.AddDate(0, 0, 1)
	}
	rows, err := app.db.Query(r.Context(), `
		SELECT b.id::text, b.route_id::text, COALESCE(route.name, ''), b.starts_at, b.ends_at, COALESCE(b.reason, '')
		FROM availability_blocks b
		LEFT JOIN routes route ON route.id = b.route_id
		WHERE b.tenant_id = $1 AND b.starts_at < $3 AND b.ends_at > $2
		ORDER BY b.starts_at
	`, tenant.ID, from, to)
	if err != nil {
		app.log.Error("list availability blocks", "error", err, "tenant", slug)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not load availability"})
		return
	}
	defer rows.Close()
	items := make([]availabilityBlockResponse, 0)
	for rows.Next() {
		var item availabilityBlockResponse
		if err := rows.Scan(&item.ID, &item.RouteID, &item.RouteName, &item.StartsAt, &item.EndsAt, &item.Reason); err != nil {
			app.log.Error("scan availability block", "error", err, "tenant", slug)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not load availability"})
			return
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		app.log.Error("iterate availability blocks", "error", err, "tenant", slug)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not load availability"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items, "timezone": tenant.Timezone})
}

func (app *application) createAvailabilityBlock(w http.ResponseWriter, r *http.Request) {
	slug := strings.ToLower(strings.TrimSpace(r.PathValue("slug")))
	tenant, ok := app.loadTenant(w, r, slug)
	if !ok {
		return
	}
	var input availabilityBlockInput
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&input); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid availability block"})
		return
	}
	input.RouteID = strings.TrimSpace(input.RouteID)
	input.Reason = strings.TrimSpace(input.Reason)
	if len([]rune(input.Reason)) > 500 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "reason is too long"})
		return
	}
	location, err := time.LoadLocation(tenant.Timezone)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not create availability block"})
		return
	}
	startsAt, err := time.ParseInLocation("2006-01-02T15:04", input.StartsAt, location)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "start time must use local format YYYY-MM-DDTHH:MM"})
		return
	}
	endsAt, err := time.ParseInLocation("2006-01-02T15:04", input.EndsAt, location)
	if err != nil || !endsAt.After(startsAt) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "end time must be later than start time"})
		return
	}
	if input.RouteID != "" {
		if err := app.db.QueryRow(r.Context(), `SELECT id FROM routes WHERE id = $1 AND tenant_id = $2`, input.RouteID, tenant.ID).Scan(new(string)); err != nil {
			app.writeResourceLookupError(w, err, "route")
			return
		}
	}
	var item availabilityBlockResponse
	err = app.db.QueryRow(r.Context(), `
		WITH created AS (
			INSERT INTO availability_blocks (tenant_id, route_id, starts_at, ends_at, reason)
			VALUES ($1, NULLIF($2, '')::uuid, $3, $4, NULLIF($5, ''))
			RETURNING id, route_id, starts_at, ends_at, reason
		)
		SELECT created.id::text, created.route_id::text, COALESCE(route.name, ''), created.starts_at, created.ends_at, COALESCE(created.reason, '')
		FROM created LEFT JOIN routes route ON route.id = created.route_id
	`, tenant.ID, input.RouteID, startsAt, endsAt, input.Reason).Scan(&item.ID, &item.RouteID, &item.RouteName, &item.StartsAt, &item.EndsAt, &item.Reason)
	if err != nil {
		app.log.Error("create availability block", "error", err, "tenant", slug)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not create availability block"})
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"item": item, "timezone": tenant.Timezone})
}

func (app *application) deleteAvailabilityBlock(w http.ResponseWriter, r *http.Request) {
	slug := strings.ToLower(strings.TrimSpace(r.PathValue("slug")))
	blockID := strings.TrimSpace(r.PathValue("blockID"))
	tenant, ok := app.loadTenant(w, r, slug)
	if !ok {
		return
	}
	var deletedID string
	err := app.db.QueryRow(r.Context(), `
		DELETE FROM availability_blocks WHERE id = $1 AND tenant_id = $2 RETURNING id::text
	`, blockID, tenant.ID).Scan(&deletedID)
	if errors.Is(err, pgx.ErrNoRows) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "availability block not found"})
		return
	}
	if err != nil {
		var pgError *pgconn.PgError
		if errors.As(err, &pgError) && pgError.Code == "22P02" {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "availability block id is invalid"})
			return
		}
		app.log.Error("delete availability block", "error", err, "tenant", slug)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not delete availability block"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"id": deletedID})
}

type fleetLocationResponse struct {
	Latitude       float64   `json:"latitude"`
	Longitude      float64   `json:"longitude"`
	AccuracyMeters *float64  `json:"accuracyMeters,omitempty"`
	RecordedAt     time.Time `json:"recordedAt"`
}

type fleetTripResponse struct {
	Operations        *tripOperations `json:"operations,omitempty"`
	ActualStartedAt   *time.Time      `json:"actualStartedAt,omitempty"`
	ActualCompletedAt *time.Time      `json:"actualCompletedAt,omitempty"`
	StatusPhase       string          `json:"statusPhase"`
	Progress          roadProgress    `json:"progress"`
	ID                string          `json:"id"`
	Status            string          `json:"status"`
	Origin            string          `json:"origin"`
	Destination       string          `json:"destination"`
	StartsAt          time.Time       `json:"startsAt"`
	EndsAt            time.Time       `json:"endsAt"`
}

type fleetVehicleResponse struct {
	ID                 string                 `json:"id"`
	Name               string                 `json:"name"`
	RegistrationNumber string                 `json:"registrationNumber"`
	VehicleClass       string                 `json:"vehicleClass"`
	Capacity           int16                  `json:"capacity"`
	IsActive           bool                   `json:"isActive"`
	Status             string                 `json:"status"`
	Driver             string                 `json:"driver,omitempty"`
	ActiveTrip         *fleetTripResponse     `json:"activeTrip,omitempty"`
	LastLocation       *fleetLocationResponse `json:"lastLocation,omitempty"`
}

func (app *application) listFleet(w http.ResponseWriter, r *http.Request) {
	slug := strings.ToLower(r.PathValue("slug"))
	tenant, ok := app.loadTenant(w, r, slug)
	if !ok {
		return
	}
	driverID := ""
	includeInactive := true
	if actor, authenticated := identityFromContext(r.Context()); authenticated && actor.Role == "driver" {
		includeInactive = false
		var err error
		driverID, err = app.activeDriverID(r.Context(), tenant.ID, actor.MembershipID)
		if errors.Is(err, pgx.ErrNoRows) {
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "Доступ к рейсам водителя ещё не настроен."})
			return
		}
		if err != nil {
			app.log.Error("load driver profile", "error", err, "tenant", slug)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not load fleet"})
			return
		}
	}

	rows, err := app.db.Query(r.Context(), `
		SELECT
			v.id::text, v.name, v.registration_number, v.vehicle_class, v.capacity, v.is_active, v.status,
			COALESCE(active_driver.full_name, ''),
			active_trip.id::text, active_trip.status::text, active_trip.origin_name,
			active_trip.destination_name, active_trip.starts_at, active_trip.ends_at, active_trip.navigation, active_trip.actual_started_at,active_trip.actual_completed_at,active_trip.phase,
			latest.latitude, latest.longitude, latest.accuracy_meters, latest.recorded_at
		FROM vehicles v
		LEFT JOIN LATERAL (
			SELECT t.id, t.status, t.origin_name, t.destination_name, t.starts_at, t.ends_at, t.driver_id, to_jsonb(t)->'navigation' AS navigation,t.actual_started_at,t.actual_completed_at,workflow_status_phase(t.tenant_id,'trips',t.status) AS phase
			FROM trips t
			WHERE t.tenant_id = $1 AND t.vehicle_id = v.id
			  AND EXISTS (SELECT 1 FROM workflow_statuses ws WHERE ws.tenant_id=t.tenant_id AND ws.entity_type='trips' AND ws.key=t.status AND ws.semantic_phase IN ('assigned','in_progress'))
			  AND ($2 = '' OR t.driver_id = NULLIF($2, '')::uuid)
			ORDER BY CASE WHEN workflow_status_phase(t.tenant_id,'trips',t.status) = 'in_progress' THEN 0 WHEN t.status='boarding' THEN 1 ELSE 2 END, t.starts_at ASC
			LIMIT 1
		) active_trip ON true
		LEFT JOIN drivers active_driver ON active_driver.id = active_trip.driver_id
		LEFT JOIN LATERAL (
			SELECT latitude, longitude, accuracy_meters, recorded_at
			FROM gps_points p
			WHERE p.tenant_id = $1 AND p.vehicle_id = v.id AND (active_trip.id IS NULL OR p.trip_id = active_trip.id)
			ORDER BY p.recorded_at DESC
			LIMIT 1
		) latest ON true
		WHERE v.tenant_id = $1 AND (v.is_active OR $3)
		  AND ($2 = '' OR EXISTS (
			SELECT 1 FROM trips own_trip
			WHERE own_trip.tenant_id = v.tenant_id AND own_trip.vehicle_id = v.id
			  AND own_trip.driver_id = NULLIF($2, '')::uuid
			  AND EXISTS (SELECT 1 FROM workflow_statuses ws WHERE ws.tenant_id=own_trip.tenant_id AND ws.entity_type='trips' AND ws.key=own_trip.status AND ws.semantic_phase IN ('assigned','in_progress'))
		  ))
		ORDER BY v.name
	`, tenant.ID, driverID, includeInactive)
	if err != nil {
		app.log.Error("list fleet", "error", err, "tenant", slug)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not load fleet"})
		return
	}
	defer rows.Close()

	items := make([]fleetVehicleResponse, 0)
	for rows.Next() {
		var item fleetVehicleResponse
		var tripID, tripStatus, tripOrigin, tripDestination *string
		var tripStartsAt, tripEndsAt, actualStartedAt, actualCompletedAt *time.Time
		var tripPhase *string
		var navigationJSON []byte
		var latitude, longitude *float64
		var accuracy *float64
		var recordedAt *time.Time
		if err := rows.Scan(
			&item.ID, &item.Name, &item.RegistrationNumber, &item.VehicleClass, &item.Capacity, &item.IsActive, &item.Status,
			&item.Driver, &tripID, &tripStatus, &tripOrigin, &tripDestination, &tripStartsAt, &tripEndsAt, &navigationJSON, &actualStartedAt, &actualCompletedAt, &tripPhase,
			&latitude, &longitude, &accuracy, &recordedAt,
		); err != nil {
			app.log.Error("scan fleet", "error", err)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not load fleet"})
			return
		}
		if tripID != nil {
			item.ActiveTrip = &fleetTripResponse{
				ID: *tripID, Status: *tripStatus, Origin: *tripOrigin, Destination: *tripDestination,
				StartsAt: *tripStartsAt, EndsAt: *tripEndsAt, ActualStartedAt: actualStartedAt, ActualCompletedAt: actualCompletedAt, StatusPhase: *tripPhase,
			}
		}
		if latitude != nil && longitude != nil && recordedAt != nil {
			item.LastLocation = &fleetLocationResponse{
				Latitude: *latitude, Longitude: *longitude, AccuracyMeters: accuracy, RecordedAt: *recordedAt,
			}
		}
		if item.ActiveTrip != nil {
			var nav *routeNavigation
			if len(navigationJSON) > 0 {
				_ = json.Unmarshal(navigationJSON, &nav)
			}
			item.ActiveTrip.Progress = matchRoadProgress(nav, item.LastLocation, time.Now())
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		app.log.Error("iterate fleet", "error", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not load fleet"})
		return
	}

	rows.Close()
	tripIDs := []string{}
	for _, item := range items {
		if item.ActiveTrip != nil {
			tripIDs = append(tripIDs, item.ActiveTrip.ID)
		}
	}
	operations, err := readTripOperations(r.Context(), app.db, tenant.ID, tripIDs)
	if err != nil {
		app.publicFailure(w, err)
		return
	}
	for i := range items {
		if items[i].ActiveTrip != nil {
			items[i].ActiveTrip.Operations = operations[items[i].ActiveTrip.ID]
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items, "timezone": tenant.Timezone})
}

type vehicleInput struct {
	Name               string `json:"name"`
	RegistrationNumber string `json:"registrationNumber"`
	VehicleClass       string `json:"vehicleClass"`
	Capacity           int16  `json:"capacity"`
	IsActive           bool   `json:"isActive"`
	Status             string `json:"status"`
}

type vehicleResponse struct {
	ID                 string `json:"id"`
	Name               string `json:"name"`
	RegistrationNumber string `json:"registrationNumber"`
	VehicleClass       string `json:"vehicleClass"`
	Capacity           int16  `json:"capacity"`
	IsActive           bool   `json:"isActive"`
	Status             string `json:"status"`
}

func validateVehicleInput(input *vehicleInput) bool {
	input.Name = strings.TrimSpace(input.Name)
	input.RegistrationNumber = strings.ToUpper(strings.TrimSpace(input.RegistrationNumber))
	input.VehicleClass = strings.TrimSpace(input.VehicleClass)
	input.Status = strings.TrimSpace(input.Status)
	if input.Status == "" {
		if input.IsActive {
			input.Status = "ready"
		} else {
			input.Status = "archived"
		}
	}
	return input.Name != "" && input.RegistrationNumber != "" && input.VehicleClass != "" &&
		len([]rune(input.Name)) <= 160 && len([]rune(input.RegistrationNumber)) <= 64 &&
		len([]rune(input.VehicleClass)) <= 80 && input.Capacity > 0 && input.Capacity <= 150
}

func decodeVehicleInput(w http.ResponseWriter, r *http.Request, input *vehicleInput) bool {
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(input); err != nil || !validateVehicleInput(input) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "vehicle name, registration number, class and capacity from 1 to 150 are required"})
		return false
	}
	return true
}

func (app *application) createVehicle(w http.ResponseWriter, r *http.Request) {
	slug := strings.ToLower(strings.TrimSpace(r.PathValue("slug")))
	tenant, ok := app.loadTenant(w, r, slug)
	if !ok {
		return
	}
	var input vehicleInput
	if !decodeVehicleInput(w, r, &input) {
		return
	}
	status, exists, err := app.workflowStatus(r.Context(), tenant.ID, "vehicles", input.Status)
	if err != nil {
		app.publicFailure(w, err)
		return
	}
	if !exists {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "vehicle status does not exist"})
		return
	}
	input.IsActive = status.Available
	var item vehicleResponse
	err = app.db.QueryRow(r.Context(), `
		INSERT INTO vehicles (tenant_id, name, registration_number, vehicle_class, capacity, is_active, status)
		VALUES ($1, $2, $3, $4, $5, $6, $7)
		RETURNING id::text, name, registration_number, vehicle_class, capacity, is_active, status
	`, tenant.ID, input.Name, input.RegistrationNumber, input.VehicleClass, input.Capacity, input.IsActive, input.Status).Scan(
		&item.ID, &item.Name, &item.RegistrationNumber, &item.VehicleClass, &item.Capacity, &item.IsActive, &item.Status,
	)
	if err != nil {
		var pgError *pgconn.PgError
		if errors.As(err, &pgError) && pgError.Code == "23505" {
			writeJSON(w, http.StatusConflict, map[string]string{"error": "vehicle registration number already exists"})
			return
		}
		app.log.Error("create vehicle", "error", err, "tenant", slug)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not create vehicle"})
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"item": item})
}

func (app *application) updateVehicle(w http.ResponseWriter, r *http.Request) {
	slug := strings.ToLower(strings.TrimSpace(r.PathValue("slug")))
	vehicleID := strings.TrimSpace(r.PathValue("vehicleID"))
	tenant, ok := app.loadTenant(w, r, slug)
	if !ok {
		return
	}
	var input vehicleInput
	if !decodeVehicleInput(w, r, &input) {
		return
	}
	status, exists, err := app.workflowStatus(r.Context(), tenant.ID, "vehicles", input.Status)
	if err != nil {
		app.publicFailure(w, err)
		return
	}
	if !exists {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "vehicle status does not exist"})
		return
	}
	input.IsActive = status.Available
	if !input.IsActive && status.Phase != "on_route" {
		var hasActiveTrip bool
		err := app.db.QueryRow(r.Context(), `
			SELECT EXISTS(
				SELECT 1 FROM trips t
				WHERE t.tenant_id = $1 AND t.vehicle_id = $2
				  AND EXISTS (SELECT 1 FROM workflow_statuses ws WHERE ws.tenant_id=t.tenant_id AND ws.entity_type='trips' AND ws.key=t.status AND ws.semantic_phase IN ('assigned','in_progress'))
			)
		`, tenant.ID, vehicleID).Scan(&hasActiveTrip)
		if err != nil {
			app.log.Error("check vehicle trips", "error", err, "tenant", slug)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not update vehicle"})
			return
		}
		if hasActiveTrip {
			writeJSON(w, http.StatusConflict, map[string]string{"error": "finish or reassign active trips before deactivating this vehicle"})
			return
		}
	}
	var item vehicleResponse
	err = app.db.QueryRow(r.Context(), `
		UPDATE vehicles
		SET name = $1, registration_number = $2, vehicle_class = $3, capacity = $4, is_active = $5, status = $6, updated_at = now()
		WHERE id = $7 AND tenant_id = $8
		RETURNING id::text, name, registration_number, vehicle_class, capacity, is_active, status
	`, input.Name, input.RegistrationNumber, input.VehicleClass, input.Capacity, input.IsActive, input.Status, vehicleID, tenant.ID).Scan(
		&item.ID, &item.Name, &item.RegistrationNumber, &item.VehicleClass, &item.Capacity, &item.IsActive, &item.Status,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "vehicle not found"})
		return
	}
	if err != nil {
		var pgError *pgconn.PgError
		if errors.As(err, &pgError) && pgError.Code == "23505" {
			writeJSON(w, http.StatusConflict, map[string]string{"error": "vehicle registration number already exists"})
			return
		}
		app.log.Error("update vehicle", "error", err, "tenant", slug)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not update vehicle"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"item": item})
}

func (app *application) listTripResources(w http.ResponseWriter, r *http.Request) {
	slug := strings.ToLower(r.PathValue("slug"))
	if slug == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "tenant slug is required"})
		return
	}
	tenant, ok := app.loadTenant(w, r, slug)
	if !ok {
		return
	}

	vehicles, err := app.db.Query(r.Context(), `
		SELECT id::text, name, capacity, vehicle_class
		FROM vehicles
		WHERE tenant_id = $1 AND is_active
		ORDER BY name
	`, tenant.ID)
	if err != nil {
		app.log.Error("list vehicles", "error", err, "tenant", slug)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not load trip resources"})
		return
	}
	defer vehicles.Close()

	vehicleItems := make([]tripResourceResponse, 0)
	for vehicles.Next() {
		var item tripResourceResponse
		if err := vehicles.Scan(&item.ID, &item.Name, &item.Capacity, &item.VehicleClass); err != nil {
			app.log.Error("scan vehicle", "error", err)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not load trip resources"})
			return
		}
		vehicleItems = append(vehicleItems, item)
	}
	if err := vehicles.Err(); err != nil {
		app.log.Error("iterate vehicles", "error", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not load trip resources"})
		return
	}

	drivers, err := app.db.Query(r.Context(), `
		SELECT d.id::text, d.full_name
		FROM drivers d JOIN memberships m ON m.id=d.membership_id AND m.tenant_id=d.tenant_id JOIN users u ON u.id=m.user_id
		WHERE d.tenant_id = $1 AND d.is_active AND m.is_active AND m.role::text IN ('driver','developer') AND NOT u.is_system
		ORDER BY d.full_name
	`, tenant.ID)
	if err != nil {
		app.log.Error("list drivers", "error", err, "tenant", slug)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not load trip resources"})
		return
	}
	defer drivers.Close()

	driverItems := make([]tripResourceResponse, 0)
	for drivers.Next() {
		var item tripResourceResponse
		if err := drivers.Scan(&item.ID, &item.Name); err != nil {
			app.log.Error("scan driver", "error", err)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not load trip resources"})
			return
		}
		driverItems = append(driverItems, item)
	}
	if err := drivers.Err(); err != nil {
		app.log.Error("iterate drivers", "error", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not load trip resources"})
		return
	}

	routes, err := app.db.Query(r.Context(), `
		SELECT id::text, name, origin_name, destination_name, currency, default_price_minor, default_pricing_mode, driver_pay_minor, tariff_mode, distance_km::float8, vehicle_class_rates, COALESCE(default_driver_id::text,'')
		FROM routes WHERE tenant_id = $1 AND is_active ORDER BY name
	`, tenant.ID)
	if err != nil {
		app.log.Error("list routes", "error", err, "tenant", slug)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not load trip resources"})
		return
	}
	defer routes.Close()
	routeItems := make([]routeResourceResponse, 0)
	for routes.Next() {
		var item routeResourceResponse
		var rates []byte
		if err := routes.Scan(&item.ID, &item.Name, &item.Origin, &item.Destination, &item.Currency, &item.DefaultPriceMinor, &item.DefaultPricingMode, &item.DriverPayMinor, &item.TariffMode, &item.DistanceKM, &rates, &item.DefaultDriverID); err != nil {
			app.log.Error("scan route", "error", err)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not load trip resources"})
			return
		}
		if err := json.Unmarshal(rates, &item.VehicleClassRates); err != nil {
			app.publicFailure(w, err)
			return
		}
		routeItems = append(routeItems, item)
	}
	if err := routes.Err(); err != nil {
		app.log.Error("iterate routes", "error", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not load trip resources"})
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{"vehicles": vehicleItems, "drivers": driverItems, "routes": routeItems, "currency": tenant.BaseCurrency})
}

type createTripRequest struct {
	Currency       string           `json:"currency,omitempty"`
	Capacity       *int16           `json:"capacity,omitempty"`
	DriverPayMinor *int64           `json:"driverPayMinor,omitempty"`
	Navigation     *routeNavigation `json:"navigation,omitempty"`
	Kind           string           `json:"kind"`
	RouteID        string           `json:"routeId"`
	Origin         string           `json:"origin"`
	Destination    string           `json:"destination"`
	StartsAt       string           `json:"startsAt"`
	EndsAt         string           `json:"endsAt"`
	VehicleID      string           `json:"vehicleId"`
	DriverID       string           `json:"driverId"`
	Notes          string           `json:"notes"`
	PriceMinor     int64            `json:"priceMinor"`
	PricingMode    string           `json:"pricingMode"`
	CustomData     map[string]any   `json:"customData"`
}

type createTripScheduleRequest struct {
	createTripRequest
	RepeatUntil string `json:"repeatUntil"`
	Weekdays    []int  `json:"weekdays"`
	Frequency   string `json:"frequency"`
	Interval    int    `json:"interval"`
	MonthDay    int    `json:"monthDay"`
}

type tripScheduleResponse struct {
	CreatedCount  int       `json:"createdCount"`
	FirstStartsAt time.Time `json:"firstStartsAt"`
	LastStartsAt  time.Time `json:"lastStartsAt"`
}

type scheduledTripInstance struct {
	startsAt time.Time
	endsAt   time.Time
}

func expandWeeklyTripSchedule(startsAt, endsAt, repeatUntil time.Time, weekdays map[time.Weekday]struct{}) []scheduledTripInstance {
	return expandTripRecurrence(startsAt, endsAt, repeatUntil, weekdays, "weekly", 1, 0)
}

func (app *application) createTripSchedule(w http.ResponseWriter, r *http.Request) {
	slug := strings.ToLower(strings.TrimSpace(r.PathValue("slug")))
	tenant, ok := app.loadTenant(w, r, slug)
	if !ok {
		return
	}

	var request createTripScheduleRequest
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&request); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid trip schedule payload"})
		return
	}
	input := request.createTripRequest
	input.Kind = strings.TrimSpace(input.Kind)
	input.RouteID = strings.TrimSpace(input.RouteID)
	input.Origin = strings.TrimSpace(input.Origin)
	input.Destination = strings.TrimSpace(input.Destination)
	input.VehicleID = strings.TrimSpace(input.VehicleID)
	input.DriverID = strings.TrimSpace(input.DriverID)
	input.Notes = strings.TrimSpace(input.Notes)
	input.PricingMode = strings.TrimSpace(input.PricingMode)
	if !app.fillTripDefaultDriver(w, r, tenant.ID, &input) {
		return
	}
	if input.Kind != "regular" || input.RouteID == "" || input.VehicleID == "" || input.DriverID == "" || input.PriceMinor < 0 || input.PriceMinor > 10_000_000_000 || (input.PricingMode != "" && !isPricingMode(input.PricingMode)) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "fill in a regular route, vehicle and driver"})
		return
	}

	var defaultPriceMinor int64
	var defaultPricingMode string
	var tripCurrency string
	var tripDriverPayMinor int64
	if err := app.db.QueryRow(r.Context(), `SELECT COALESCE(NULLIF($3,''),origin_name), COALESCE(NULLIF($4,''),destination_name), default_price_minor, default_pricing_mode, currency, driver_pay_minor FROM routes WHERE id = $1 AND tenant_id = $2 AND is_active`, input.RouteID, tenant.ID, input.Origin, input.Destination).Scan(&input.Origin, &input.Destination, &defaultPriceMinor, &defaultPricingMode, &tripCurrency, &tripDriverPayMinor); err != nil {
		app.writeResourceLookupError(w, err, "route")
		return
	}
	if input.PriceMinor == 0 && defaultPriceMinor > 0 {
		input.PriceMinor = defaultPriceMinor
	}
	if input.PricingMode == "" {
		input.PricingMode = defaultPricingMode
	}
	if input.Currency != "" {
		tripCurrency = strings.ToUpper(strings.TrimSpace(input.Currency))
	}
	if !validBookingCurrency(tripCurrency) {
		writeJSON(w, 400, map[string]string{"error": "Выберите валюту UAH, PLN, EUR или USD."})
		return
	}
	input.PricingMode = normalizePricingMode(input.PricingMode)
	if len([]rune(input.Origin)) > 120 || len([]rune(input.Destination)) > 120 || len([]rune(input.Notes)) > 2000 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "trip notes are too long"})
		return
	}
	customData, err := app.validateCustomData(r.Context(), tenant.ID, "trip", input.CustomData)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	encodedCustomData, err := json.Marshal(customData)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "custom field data are invalid"})
		return
	}

	location, err := time.LoadLocation(tenant.Timezone)
	if err != nil {
		app.log.Error("load tenant timezone", "error", err, "tenant", slug, "timezone", tenant.Timezone)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not create trip schedule"})
		return
	}
	startsAt, err := time.ParseInLocation("2006-01-02T15:04", input.StartsAt, location)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "start time must use local format YYYY-MM-DDTHH:MM"})
		return
	}
	endsAt, err := time.ParseInLocation("2006-01-02T15:04", input.EndsAt, location)
	if err != nil || !endsAt.After(startsAt) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "end time must be later than start time"})
		return
	}
	repeatUntil, err := time.ParseInLocation("2006-01-02", strings.TrimSpace(request.RepeatUntil), location)
	if err != nil || repeatUntil.Before(time.Date(startsAt.Year(), startsAt.Month(), startsAt.Day(), 0, 0, 0, 0, location)) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "repeat end date must not be earlier than the first trip"})
		return
	}
	if repeatUntil.After(startsAt.AddDate(1, 0, 0)) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "a schedule can cover at most one year"})
		return
	}
	weekdays := make(map[time.Weekday]struct{}, len(request.Weekdays))
	for _, weekday := range request.Weekdays {
		if weekday < int(time.Sunday) || weekday > int(time.Saturday) {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "weekdays must use values from 0 to 6"})
			return
		}
		weekdays[time.Weekday(weekday)] = struct{}{}
	}
	if request.Frequency == "" {
		request.Frequency = "weekly"
	}
	if request.Interval == 0 {
		request.Interval = 1
	}
	if (request.Frequency != "daily" && request.Frequency != "weekly" && request.Frequency != "monthly") || request.Interval < 1 || request.Interval > 12 || request.MonthDay < -1 || request.MonthDay > 31 {
		writeJSON(w, 400, map[string]string{"error": "Выберите период повторения от 1 до 12 и корректный день месяца."})
		return
	}
	if request.Frequency == "weekly" && len(weekdays) == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "choose at least one weekday"})
		return
	}

	var capacity int16
	if err := app.db.QueryRow(r.Context(), `SELECT capacity FROM vehicles WHERE id = $1 AND tenant_id = $2 AND is_active`, input.VehicleID, tenant.ID).Scan(&capacity); err != nil {
		app.writeResourceLookupError(w, err, "vehicle")
		return
	}
	if err := app.db.QueryRow(r.Context(), `SELECT d.id FROM drivers d JOIN memberships m ON m.id=d.membership_id AND m.tenant_id=d.tenant_id JOIN users u ON u.id=m.user_id WHERE d.id=$1 AND d.tenant_id=$2 AND d.is_active AND m.is_active AND m.role::text IN ('driver','developer') AND NOT u.is_system`, input.DriverID, tenant.ID).Scan(new(string)); err != nil {
		app.writeResourceLookupError(w, err, "driver")
		return
	}

	instances := expandTripRecurrence(startsAt, endsAt, repeatUntil, weekdays, request.Frequency, request.Interval, request.MonthDay)
	if len(instances) == 0 || len(instances) > 90 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "the selected period must create from 1 to 90 trips"})
		return
	}

	road, err := prepareTripNavigation(r.Context(), input.Navigation)
	if err != nil {
		writeJSON(w, 422, map[string]string{"error": "Не удалось построить дорогу для рейса. Уточните места посадки и высадки."})
		return
	}
	tx, err := app.db.Begin(r.Context())
	if err != nil {
		app.log.Error("begin trip schedule", "error", err, "tenant", slug)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not create trip schedule"})
		return
	}
	defer tx.Rollback(r.Context())
	for _, instance := range instances {
		var blocked bool
		if err := tx.QueryRow(r.Context(), `
			SELECT EXISTS(
				SELECT 1 FROM availability_blocks
				WHERE tenant_id = $1 AND starts_at < $3 AND ends_at > $2
					AND (route_id IS NULL OR route_id = $4)
			)
		`, tenant.ID, instance.startsAt, instance.endsAt, input.RouteID).Scan(&blocked); err != nil {
			app.log.Error("check schedule availability", "error", err, "tenant", slug)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not create trip schedule"})
			return
		}
		if blocked {
			writeJSON(w, http.StatusConflict, map[string]string{"error": "one or more planned departures fall into an unavailable period"})
			return
		}
		var createdID string
		err := tx.QueryRow(r.Context(), `
			INSERT INTO trips (
				tenant_id, route_id, vehicle_id, driver_id, kind, status, origin_name, destination_name,
				starts_at, ends_at, capacity, price_minor, currency, pricing_mode, notes, custom_data, driver_pay_minor
			) VALUES ($1, $2, $3, $4, 'regular', 'assigned', $5, $6, $7, $8, $9, $10, $11, $12, NULLIF($13, ''), $14, $15) RETURNING id::text
		`, tenant.ID, input.RouteID, input.VehicleID, input.DriverID, input.Origin, input.Destination, instance.startsAt, instance.endsAt, capacity, input.PriceMinor, tripCurrency, input.PricingMode, input.Notes, encodedCustomData, tripDriverPayMinor).Scan(&createdID)
		if err != nil {
			var pgError *pgconn.PgError
			if errors.As(err, &pgError) && pgError.Code == "23P01" {
				writeJSON(w, http.StatusConflict, map[string]string{"error": "one or more departures conflict with the selected vehicle or driver"})
				return
			}
			app.log.Error("insert scheduled trip", "error", err, "tenant", slug)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not create trip schedule"})
			return
		}
		if !app.validateTripItinerarySchedule(w, r, tx, tenant.ID, createdID) {
			return
		}
		if err := persistTripNavigation(r.Context(), tx, tenant.ID, createdID, road); err != nil {
			app.publicFailure(w, err)
			return
		}
		actor, _ := identityFromContext(r.Context())
		if err := recordTripCreation(r.Context(), tx, tenant.ID, createdID, actor); err != nil {
			app.publicFailure(w, err)
			return
		}
	}
	if err := tx.Commit(r.Context()); err != nil {
		app.log.Error("commit trip schedule", "error", err, "tenant", slug)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not create trip schedule"})
		return
	}

	tripActionAuditDone(r)
	writeJSON(w, http.StatusCreated, tripScheduleResponse{
		CreatedCount:  len(instances),
		FirstStartsAt: instances[0].startsAt,
		LastStartsAt:  instances[len(instances)-1].startsAt,
	})
}

func (app *application) createTrip(w http.ResponseWriter, r *http.Request) {
	slug := strings.ToLower(r.PathValue("slug"))
	if slug == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "tenant slug is required"})
		return
	}
	tenant, ok := app.loadTenant(w, r, slug)
	if !ok {
		return
	}

	var input createTripRequest
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&input); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid trip payload"})
		return
	}

	input.Kind = strings.TrimSpace(input.Kind)
	input.RouteID = strings.TrimSpace(input.RouteID)
	input.Origin = strings.TrimSpace(input.Origin)
	input.Destination = strings.TrimSpace(input.Destination)
	input.VehicleID = strings.TrimSpace(input.VehicleID)
	input.DriverID = strings.TrimSpace(input.DriverID)
	input.Notes = strings.TrimSpace(input.Notes)
	input.PricingMode = strings.TrimSpace(input.PricingMode)
	if !app.fillTripDefaultDriver(w, r, tenant.ID, &input) {
		return
	}
	if (input.Kind != "regular" && input.Kind != "individual") || ((input.Origin == "" || input.Destination == "") && input.RouteID == "") || input.VehicleID == "" || input.DriverID == "" || (input.Kind != "regular" && input.RouteID != "") || input.PriceMinor < 0 || input.PriceMinor > 10_000_000_000 || (input.PricingMode != "" && !isPricingMode(input.PricingMode)) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "fill in trip type, route, vehicle and driver"})
		return
	}
	tripCurrency := tenant.BaseCurrency
	var tripDriverPayMinor int64
	if input.RouteID != "" {
		var defaultPriceMinor int64
		var defaultPricingMode string
		if err := app.db.QueryRow(r.Context(), `SELECT COALESCE(NULLIF($3,''),origin_name), COALESCE(NULLIF($4,''),destination_name), default_price_minor, default_pricing_mode, currency, driver_pay_minor FROM routes WHERE id = $1 AND tenant_id = $2 AND is_active`, input.RouteID, tenant.ID, input.Origin, input.Destination).Scan(&input.Origin, &input.Destination, &defaultPriceMinor, &defaultPricingMode, &tripCurrency, &tripDriverPayMinor); err != nil {
			app.writeResourceLookupError(w, err, "route")
			return
		}
		if input.PriceMinor == 0 && defaultPriceMinor > 0 {
			input.PriceMinor = defaultPriceMinor
		}
		if strings.TrimSpace(input.PricingMode) == "" {
			input.PricingMode = defaultPricingMode
		}
	}
	if input.Currency != "" {
		tripCurrency = strings.ToUpper(strings.TrimSpace(input.Currency))
	}
	if !validBookingCurrency(tripCurrency) {
		writeJSON(w, 400, map[string]string{"error": "Выберите валюту UAH, PLN, EUR или USD."})
		return
	}
	input.PricingMode = normalizePricingMode(input.PricingMode)
	if len([]rune(input.Origin)) > 120 || len([]rune(input.Destination)) > 120 || len([]rune(input.Notes)) > 2000 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "trip fields are too long"})
		return
	}
	customData, err := app.validateCustomData(r.Context(), tenant.ID, "trip", input.CustomData)
	if err != nil {
		app.log.Warn("invalid trip custom data", "error", err, "tenant", slug)
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	encodedCustomData, err := json.Marshal(customData)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "custom field data are invalid"})
		return
	}

	location, err := time.LoadLocation(tenant.Timezone)
	if err != nil {
		app.log.Error("load tenant timezone", "error", err, "tenant", slug, "timezone", tenant.Timezone)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not create trip"})
		return
	}
	startsAt, err := time.ParseInLocation("2006-01-02T15:04", input.StartsAt, location)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "start time must use local format YYYY-MM-DDTHH:MM"})
		return
	}
	endsAt, err := time.ParseInLocation("2006-01-02T15:04", input.EndsAt, location)
	if err != nil || !endsAt.After(startsAt) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "end time must be later than start time"})
		return
	}
	var isBlocked bool
	if err := app.db.QueryRow(r.Context(), `
		SELECT EXISTS(
			SELECT 1 FROM availability_blocks
			WHERE tenant_id = $1
			  AND starts_at < $3 AND ends_at > $2
			  AND (route_id IS NULL OR route_id = NULLIF($4, '')::uuid)
		)
	`, tenant.ID, startsAt, endsAt, input.RouteID).Scan(&isBlocked); err != nil {
		app.log.Error("check availability blocks", "error", err, "tenant", slug)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not create trip"})
		return
	}
	if isBlocked {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "this time is unavailable for the selected route"})
		return
	}

	var capacity int16
	if err := app.db.QueryRow(r.Context(), `
		SELECT capacity FROM vehicles WHERE id = $1 AND tenant_id = $2 AND is_active
	`, input.VehicleID, tenant.ID).Scan(&capacity); err != nil {
		app.writeResourceLookupError(w, err, "vehicle")
		return
	}
	if err := app.db.QueryRow(r.Context(), `
		SELECT d.id FROM drivers d JOIN memberships m ON m.id=d.membership_id AND m.tenant_id=d.tenant_id JOIN users u ON u.id=m.user_id WHERE d.id=$1 AND d.tenant_id=$2 AND d.is_active AND m.is_active AND m.role::text IN ('driver','developer') AND NOT u.is_system
	`, input.DriverID, tenant.ID).Scan(new(string)); err != nil {
		app.writeResourceLookupError(w, err, "driver")
		return
	}

	road, err := prepareTripNavigation(r.Context(), input.Navigation)
	if err != nil {
		writeJSON(w, 422, map[string]string{"error": "Не удалось построить дорогу для рейса. Уточните места посадки и высадки."})
		return
	}
	tx, err := app.db.Begin(r.Context())
	if err != nil {
		app.publicFailure(w, err)
		return
	}
	defer tx.Rollback(r.Context())
	var trip tripResponse
	err = tx.QueryRow(r.Context(), `
		WITH created AS (
			INSERT INTO trips (
				tenant_id, route_id, vehicle_id, driver_id, kind, status, origin_name, destination_name,
			starts_at, ends_at, capacity, price_minor, currency, pricing_mode, notes, custom_data, driver_pay_minor
		) VALUES ($1, NULLIF($2, '')::uuid, $3, $4, $5::trip_kind, 'assigned', $6, $7, $8, $9, $10, $11, $12, $13, NULLIF($14, ''), $15, $16)
			RETURNING id, kind::text, status::text, origin_name, destination_name, starts_at, ends_at, capacity, price_minor, pricing_mode, currency, custom_data, vehicle_id, driver_id
		)
		SELECT c.id::text, c.kind, c.status, c.origin_name, c.destination_name,
			c.starts_at, c.ends_at, c.capacity, c.price_minor, c.pricing_mode, c.currency,
			c.custom_data, v.name, d.full_name
		FROM created c
		JOIN vehicles v ON v.id = c.vehicle_id
		JOIN drivers d ON d.id = c.driver_id
	`, tenant.ID, input.RouteID, input.VehicleID, input.DriverID, input.Kind, input.Origin, input.Destination, startsAt, endsAt, capacity, input.PriceMinor, tripCurrency, input.PricingMode, input.Notes, encodedCustomData, tripDriverPayMinor).Scan(
		&trip.ID, &trip.Kind, &trip.Status, &trip.Origin, &trip.Destination,
		&trip.StartsAt, &trip.EndsAt, &trip.Capacity, &trip.PriceMinor, &trip.PricingMode, &trip.Currency,
		&encodedCustomData, &trip.Vehicle, &trip.Driver,
	)
	if err != nil {
		var pgError *pgconn.PgError
		if errors.As(err, &pgError) && pgError.Code == "23P01" {
			message := "Выбранный транспорт или водитель уже заняты в этот период"
			if pgError.ConstraintName == "trips_vehicle_no_overlap" {
				message = "Выбранный транспорт уже занят в этот период"
			}
			if pgError.ConstraintName == "trips_driver_no_overlap" {
				message = "Выбранный водитель уже занят в этот период"
			}
			writeJSON(w, http.StatusConflict, map[string]string{"error": message})
			return
		}
		app.log.Error("create trip", "error", err, "tenant", slug)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not create trip"})
		return
	}
	trip.CustomData, err = decodeCustomData(encodedCustomData)
	if err != nil {
		app.log.Error("decode created trip custom data", "error", err, "tenant", slug)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not create trip"})
		return
	}

	if !app.validateTripItinerarySchedule(w, r, tx, tenant.ID, trip.ID) {
		return
	}
	if err = persistTripNavigation(r.Context(), tx, tenant.ID, trip.ID, road); err != nil {
		app.publicFailure(w, err)
		return
	}
	actor, _ := identityFromContext(r.Context())
	if err = recordTripCreation(r.Context(), tx, tenant.ID, trip.ID, actor); err != nil {
		app.publicFailure(w, err)
		return
	}
	if err = tx.Commit(r.Context()); err != nil {
		app.publicFailure(w, err)
		return
	}
	tripActionAuditDone(r)
	writeJSON(w, http.StatusCreated, map[string]any{"item": trip, "timezone": tenant.Timezone})
}

func (app *application) updateTrip(w http.ResponseWriter, r *http.Request) {
	slug := strings.ToLower(strings.TrimSpace(r.PathValue("slug")))
	tripID := strings.TrimSpace(r.PathValue("tripID"))
	tenant, ok := app.loadTenant(w, r, slug)
	if !ok {
		return
	}

	var input createTripRequest
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&input); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid trip payload"})
		return
	}
	input.Kind, input.RouteID = strings.TrimSpace(input.Kind), strings.TrimSpace(input.RouteID)
	input.Origin, input.Destination = strings.TrimSpace(input.Origin), strings.TrimSpace(input.Destination)
	input.VehicleID, input.DriverID, input.Notes = strings.TrimSpace(input.VehicleID), strings.TrimSpace(input.DriverID), strings.TrimSpace(input.Notes)
	input.PricingMode = normalizePricingMode(input.PricingMode)
	if !app.fillTripDefaultDriver(w, r, tenant.ID, &input) {
		return
	}
	if (input.Kind != "regular" && input.Kind != "individual") || ((input.Origin == "" || input.Destination == "") && input.RouteID == "") || input.VehicleID == "" || input.DriverID == "" || (input.Kind != "regular" && input.RouteID != "") || input.PriceMinor < 0 || input.PriceMinor > 10_000_000_000 || !isPricingMode(input.PricingMode) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "fill in trip type, route, vehicle and driver"})
		return
	}
	tripCurrency := tenant.BaseCurrency
	var tripDriverPayMinor int64
	if input.RouteID != "" {
		if err := app.db.QueryRow(r.Context(), `SELECT COALESCE(NULLIF($3,''),origin_name), COALESCE(NULLIF($4,''),destination_name), currency, driver_pay_minor FROM routes WHERE id = $1 AND tenant_id = $2 AND is_active`, input.RouteID, tenant.ID, input.Origin, input.Destination).Scan(&input.Origin, &input.Destination, &tripCurrency, &tripDriverPayMinor); err != nil {
			app.writeResourceLookupError(w, err, "route")
			return
		}
	}
	if len([]rune(input.Origin)) > 120 || len([]rune(input.Destination)) > 120 || len([]rune(input.Notes)) > 2000 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "trip fields are too long"})
		return
	}
	customData, err := app.validateCustomData(r.Context(), tenant.ID, "trip", input.CustomData)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	encodedCustomData, err := json.Marshal(customData)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "custom field data are invalid"})
		return
	}
	location, err := time.LoadLocation(tenant.Timezone)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not update trip"})
		return
	}
	startsAt, err := time.ParseInLocation("2006-01-02T15:04", input.StartsAt, location)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "start time must use local format YYYY-MM-DDTHH:MM"})
		return
	}
	endsAt, err := time.ParseInLocation("2006-01-02T15:04", input.EndsAt, location)
	if err != nil || !endsAt.After(startsAt) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "end time must be later than start time"})
		return
	}
	var isBlocked bool
	if err := app.db.QueryRow(r.Context(), `SELECT EXISTS(SELECT 1 FROM availability_blocks WHERE tenant_id = $1 AND starts_at < $3 AND ends_at > $2 AND (route_id IS NULL OR route_id = NULLIF($4, '')::uuid))`, tenant.ID, startsAt, endsAt, input.RouteID).Scan(&isBlocked); err != nil {
		app.log.Error("check availability blocks", "error", err, "tenant", slug)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not update trip"})
		return
	}
	if isBlocked {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "this time is unavailable for the selected route"})
		return
	}
	road, err := prepareTripNavigation(r.Context(), input.Navigation)
	if err != nil {
		writeJSON(w, 422, map[string]string{"error": "Не удалось построить дорогу для рейса. Уточните места посадки и высадки."})
		return
	}
	tx, err := app.db.Begin(r.Context())
	if err != nil {
		app.publicFailure(w, err)
		return
	}
	defer tx.Rollback(r.Context())
	var oldVehicle, oldDriver, oldCurrency string
	var oldCapacity int16
	var oldPay int64
	var phase string
	var terminal bool
	if err = tx.QueryRow(r.Context(), `SELECT COALESCE(vehicle_id::text,''),COALESCE(driver_id::text,''),capacity,driver_pay_minor,currency,
		COALESCE(workflow_status_phase(tenant_id,'trips',status),''),
		COALESCE((SELECT is_terminal FROM workflow_statuses s WHERE s.tenant_id=trips.tenant_id AND s.entity_type='trips' AND s.key=trips.status),true)
		FROM trips WHERE id=$1 AND tenant_id=$2 FOR UPDATE`, tripID, tenant.ID).Scan(&oldVehicle, &oldDriver, &oldCapacity, &oldPay, &oldCurrency, &phase, &terminal); err != nil {
		app.writeResourceLookupError(w, err, "trip")
		return
	}
	actor, _ := identityFromContext(r.Context())
	if restriction := tripEditRestriction(actor.Role, phase, terminal); restriction != "" {
		writeJSON(w, http.StatusConflict, map[string]string{"error": restriction})
		return
	}
	// An existing assignment may outlive an account's availability. Validate a
	// replacement, without making unrelated edits depend on reactivating history.
	if input.DriverID != oldDriver {
		if err = tx.QueryRow(r.Context(), `SELECT d.id FROM drivers d
			JOIN memberships m ON m.id=d.membership_id AND m.tenant_id=d.tenant_id
			JOIN users u ON u.id=m.user_id
			WHERE d.id=$1 AND d.tenant_id=$2 AND d.is_active AND m.is_active
			AND m.role::text IN ('driver','developer') AND NOT u.is_system`, input.DriverID, tenant.ID).Scan(new(string)); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				writeJSON(w, 400, map[string]string{"error": "Выбранный водитель недоступен для нового назначения. Выберите активного водителя из команды."})
			} else {
				app.writeResourceLookupError(w, err, "driver")
			}
			return
		}
	}
	var vehicleCapacity int16
	var vehicleName string
	if err = tx.QueryRow(r.Context(), `SELECT capacity,name FROM vehicles
		WHERE id=$1 AND tenant_id=$2 AND (is_active OR id::text=$3)`, input.VehicleID, tenant.ID, oldVehicle).Scan(&vehicleCapacity, &vehicleName); err != nil {
		app.writeResourceLookupError(w, err, "vehicle")
		return
	}
	capacity := vehicleCapacity
	if oldVehicle == input.VehicleID {
		capacity = oldCapacity
		if input.Capacity != nil {
			capacity = *input.Capacity
		}
		// Repair an inherited over-capacity snapshot on the next save. Explicit
		// changes still validate normally; occupied bookings are checked below.
		if capacity == oldCapacity && oldCapacity > vehicleCapacity {
			capacity = vehicleCapacity
		}
	}
	if capacity < 1 {
		writeJSON(w, 400, map[string]string{"error": "Укажите не меньше одного места."})
		return
	}
	tripCurrency = oldCurrency
	if input.Currency != "" {
		tripCurrency = strings.ToUpper(strings.TrimSpace(input.Currency))
	}
	if !validBookingCurrency(tripCurrency) {
		writeJSON(w, 400, map[string]string{"error": "Выберите поддерживаемую валюту."})
		return
	}
	if tripCurrency != oldCurrency {
		var hasBookings bool
		if err = tx.QueryRow(r.Context(), "SELECT EXISTS(SELECT 1 FROM bookings WHERE trip_id=$1 AND tenant_id=$2)", tripID, tenant.ID).Scan(&hasBookings); err != nil {
			app.publicFailure(w, err)
			return
		}
		if hasBookings {
			writeJSON(w, 409, map[string]string{"error": "В рейсе уже есть бронирования. Валюту можно изменить только до первой брони."})
			return
		}
	}
	var occupied int
	if err = tx.QueryRow(r.Context(), "SELECT trip_occupied_seats(t,0,NULL,true) FROM trips t WHERE id=$1 AND tenant_id=$2", tripID, tenant.ID).Scan(&occupied); err != nil {
		app.publicFailure(w, err)
		return
	}
	if capacity > vehicleCapacity {
		writeJSON(w, 409, map[string]string{"error": fmt.Sprintf("В рейсе указано %d мест, а в автомобиле «%s» — %d. Уменьшите число мест в рейсе или выберите автомобиль большей вместимости.", capacity, vehicleName, vehicleCapacity)})
		return
	}
	if int(capacity) < occupied {
		writeJSON(w, 409, map[string]string{"error": fmt.Sprintf("Занято мест по бронированиям: %d. Доступно в рейсе: %d. Выберите автомобиль большей вместимости или увеличьте число мест в пределах вместимости автомобиля.", occupied, capacity)})
		return
	}
	tripDriverPayMinor = oldPay
	if input.DriverPayMinor != nil {
		tripDriverPayMinor = *input.DriverPayMinor
	}
	if tripDriverPayMinor < 0 || tripDriverPayMinor > 10_000_000_000 {
		writeJSON(w, 400, map[string]string{"error": "Укажите корректную зарплату водителя."})
		return
	}
	var trip tripResponse
	var responseCustomData []byte
	err = tx.QueryRow(r.Context(), `
		WITH updated AS (
			UPDATE trips SET route_id = NULLIF($1, '')::uuid, vehicle_id = $2, driver_id = $3, kind = $4::trip_kind,
				origin_name = $5, destination_name = $6, starts_at = $7, ends_at = $8, capacity = $9, price_minor = $10, pricing_mode = $11,
				currency = $12, notes = NULLIF($13, ''), custom_data = $14, driver_pay_minor=$15, updated_at = now()
			WHERE id = $16 AND tenant_id = $17
			RETURNING id, kind::text, status::text, origin_name, destination_name, starts_at, ends_at, capacity, price_minor, pricing_mode, currency, custom_data, vehicle_id, driver_id
		)
		SELECT u.id::text, u.kind, u.status, u.origin_name, u.destination_name, u.starts_at, u.ends_at, u.capacity, u.price_minor, u.pricing_mode, u.currency, u.custom_data, v.name, d.full_name
		FROM updated u JOIN vehicles v ON v.id = u.vehicle_id JOIN drivers d ON d.id = u.driver_id
	`, input.RouteID, input.VehicleID, input.DriverID, input.Kind, input.Origin, input.Destination, startsAt, endsAt, capacity, input.PriceMinor, input.PricingMode, tripCurrency, input.Notes, encodedCustomData, tripDriverPayMinor, tripID, tenant.ID).Scan(&trip.ID, &trip.Kind, &trip.Status, &trip.Origin, &trip.Destination, &trip.StartsAt, &trip.EndsAt, &trip.Capacity, &trip.PriceMinor, &trip.PricingMode, &trip.Currency, &responseCustomData, &trip.Vehicle, &trip.Driver)
	if err != nil {
		var pgError *pgconn.PgError
		if errors.As(err, &pgError) && pgError.Code == "23P01" {
			writeJSON(w, http.StatusConflict, map[string]string{"error": "selected vehicle or driver is busy during this period"})
			return
		}
		app.log.Error("update trip", "error", err, "tenant", slug)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not update trip"})
		return
	}
	trip.CustomData, err = decodeCustomData(responseCustomData)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not update trip"})
		return
	}
	if !app.validateTripItinerarySchedule(w, r, tx, tenant.ID, trip.ID) {
		return
	}
	if err = persistTripNavigation(r.Context(), tx, tenant.ID, trip.ID, road); err != nil {
		app.publicFailure(w, err)
		return
	}
	if err = tx.Commit(r.Context()); err != nil {
		app.publicFailure(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"item": trip, "timezone": tenant.Timezone})
}

type changeTripStatusRequest struct {
	Status string `json:"status"`
	Action string `json:"action,omitempty"`
}

var allowedTripTransitions = map[string]map[string]bool{
	"draft":       {"planned": true, "cancelled": true},
	"planned":     {"assigned": true, "cancelled": true},
	"assigned":    {"in_progress": true, "cancelled": true},
	"in_progress": {"completed": true, "cancelled": true},
}

func (app *application) changeTripStatus(w http.ResponseWriter, r *http.Request) {
	slug := strings.ToLower(r.PathValue("slug"))
	tripID := strings.TrimSpace(r.PathValue("tripID"))
	if slug == "" || tripID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "tenant and trip are required"})
		return
	}
	tenant, ok := app.loadTenant(w, r, slug)
	if !ok {
		return
	}

	var input changeTripStatusRequest
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&input); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid status payload"})
		return
	}
	input.Status = strings.TrimSpace(input.Status)
	if input.Status == "" && input.Action != "approve_early_departure" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "status is required"})
		return
	}
	actor, _ := identityFromContext(r.Context())
	driverID := "" // authorization follows the crew assignment, not the driver's company role.
	crewOperator := !crewCompanyManager(actor)
	if crewOperator {
		allowed, e := tripCrewCan(r.Context(), app.db, tenant.ID, tripID, actor.MembershipID, "manage")
		if e != nil {
			app.publicFailure(w, e)
			return
		}
		if !allowed {
			writeJSON(w, 403, map[string]string{"error": "У вас нет права управлять этим рейсом."})
			return
		}
	}

	tx, err := app.db.Begin(r.Context())
	if err != nil {
		app.log.Error("start trip status transaction", "error", err, "tenant", slug)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not change trip status"})
		return
	}
	defer tx.Rollback(r.Context())

	if _, err = tx.Exec(r.Context(), `SELECT id FROM tenants WHERE id=$1 FOR UPDATE`, tenant.ID); err != nil {
		app.publicFailure(w, err)
		return
	}
	if crewOperator {
		allowed, e := tripCrewCan(r.Context(), tx, tenant.ID, tripID, actor.MembershipID, "manage")
		if e != nil {
			app.publicFailure(w, e)
			return
		}
		if !allowed {
			writeJSON(w, 403, map[string]string{"error": "Право управления рейсом изменилось. Обновите назначения."})
			return
		}
	}
	// Serialize actual departures with receipts/handovers and other starts by this driver.
	var resource string
	err = tx.QueryRow(r.Context(), `SELECT d.id::text FROM drivers d WHERE d.tenant_id=$1 AND d.id=(SELECT driver_id FROM trips WHERE id=$2 AND tenant_id=$1) FOR UPDATE`, tenant.ID, tripID).Scan(&resource)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		app.publicFailure(w, err)
		return
	}
	err = tx.QueryRow(r.Context(), `SELECT v.id::text FROM vehicles v WHERE v.tenant_id=$1 AND v.id=(SELECT vehicle_id FROM trips WHERE id=$2 AND tenant_id=$1) FOR UPDATE`, tenant.ID, tripID).Scan(&resource)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		app.publicFailure(w, err)
		return
	}
	var trip tripResponse
	var driverPhone string
	if err := tx.QueryRow(r.Context(), `
		SELECT t.id::text,t.kind::text,t.status::text,t.origin_name,t.destination_name,
		       t.starts_at,t.ends_at,t.capacity,t.price_minor,t.currency,
		       COALESCE(v.name,''),COALESCE(d.full_name,''),COALESCE(d.phone_e164,'')
		FROM trips t
		LEFT JOIN vehicles v ON v.id=t.vehicle_id
		LEFT JOIN drivers d ON d.id=t.driver_id
		WHERE t.id = $1 AND t.tenant_id = $2
		  AND (NULLIF($3, '')::uuid IS NULL OR t.driver_id = NULLIF($3, '')::uuid)
		FOR UPDATE OF t
	`, tripID, tenant.ID, driverID).Scan(&trip.ID, &trip.Kind, &trip.Status, &trip.Origin, &trip.Destination,
		&trip.StartsAt, &trip.EndsAt, &trip.Capacity, &trip.PriceMinor, &trip.Currency, &trip.Vehicle, &trip.Driver, &driverPhone); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "trip not found"})
			return
		}
		var pgError *pgconn.PgError
		if errors.As(err, &pgError) && pgError.Code == "22P02" {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "trip id is invalid"})
			return
		}
		app.log.Error("load trip status", "error", err, "tenant", slug)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not change trip status"})
		return
	}
	currentStatus := trip.Status
	currentMeta, currentExists, err := app.workflowStatus(r.Context(), tenant.ID, "trips", currentStatus)
	if err != nil {
		app.publicFailure(w, err)
		return
	}
	if input.Action != "" {
		if input.Action != "approve_early_departure" || input.Status != "" {
			writeJSON(w, 400, map[string]string{"error": "Выберите одно действие с рейсом."})
			return
		}
		if actor.Role != "owner" && actor.Role != "admin" && actor.Role != "dispatcher" && actor.Role != "developer" {
			writeJSON(w, 403, map[string]string{"error": "Ранний выезд разрешает диспетчер, администратор или владелец компании."})
			return
		}
		ops, err := readTripOperations(r.Context(), tx, tenant.ID, []string{tripID})
		if err != nil {
			app.publicFailure(w, err)
			return
		}
		op := ops[tripID]
		if op == nil || !op.BeforeDeparture || currentMeta.Terminal {
			writeJSON(w, 409, map[string]string{"error": "Разрешение доступно до планового выезда, пока рейс ещё не начался."})
			return
		}
		if !op.EarlyDepartureApproved {
			_, err = tx.Exec(r.Context(), `UPDATE trips SET early_departure_approved_at=now(),early_departure_approved_by=$3,
			 early_departure_approval_key=trip_departure_manifest_key(tenant_id,id) WHERE tenant_id=$1 AND id=$2`, tenant.ID, tripID, actor.MembershipID)
			if err == nil {
				_, err = tx.Exec(r.Context(), `INSERT INTO activity_events(tenant_id,actor_membership_id,actor_kind,action,entity_type,entity_id,details)
			 VALUES($1,$2,'human','trip.early_departure_approved','trips',$3,jsonb_build_object('scheduledDeparture',$4::timestamptz,'activeSeats',$5::int))`, tenant.ID, actor.MembershipID, tripID, trip.StartsAt, op.ActiveSeats)
			}
			if err != nil {
				app.publicFailure(w, err)
				return
			}
		}
		if err = tx.Commit(r.Context()); err != nil {
			app.publicFailure(w, err)
			return
		}
		tripActionAuditDone(r)
		writeJSON(w, 200, map[string]any{"item": trip, "timezone": tenant.Timezone})
		return
	}
	nextMeta, nextExists, err := app.workflowStatus(r.Context(), tenant.ID, "trips", input.Status)
	if err != nil {
		app.publicFailure(w, err)
		return
	}
	if !currentExists || !nextExists {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "trip status does not exist"})
		return
	}
	if crewOperator && nextMeta.Phase != "in_progress" && nextMeta.Phase != "completed" && input.Status != "boarding" {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "Водителю доступны начало посадки, выезд и завершение своего рейса."})
		return
	}
	// Retries must return the persisted trip without repeating side effects. In
	// particular, completed bookings no longer participate in the cash-due sum.
	if currentStatus == input.Status {
		writeJSON(w, http.StatusOK, map[string]any{"item": trip, "timezone": tenant.Timezone})
		return
	}
	if currentMeta.Terminal && currentStatus != input.Status {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "a completed trip status cannot be changed"})
		return
	}
	if currentMeta.Phase != nextMeta.Phase && !allowedTripTransitions[currentMeta.Phase][nextMeta.Phase] {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "this status transition is not allowed"})
		return
	}
	if nextMeta.Phase == "in_progress" && currentMeta.Phase != "in_progress" {
		ops, err := readTripOperations(r.Context(), tx, tenant.ID, []string{tripID})
		if err != nil {
			app.publicFailure(w, err)
			return
		}
		if op := ops[tripID]; op != nil && op.BeforeDeparture && !op.AllPassengersBoarded && !op.EarlyDepartureApproved {
			writeJSON(w, 409, map[string]string{"error": "До времени отправления выехать можно, только если все пассажиры на месте или диспетчер разрешил ранний выезд."})
			return
		}
		{
			var waiting bool
			err = tx.QueryRow(r.Context(), `SELECT EXISTS(SELECT 1 FROM bookings b LEFT JOIN driver_booking_checkins c ON c.booking_id=b.id AND c.tenant_id=b.tenant_id WHERE b.tenant_id=$1 AND b.trip_id=$2 AND COALESCE(b.segment_from,0)=0 AND workflow_status_phase(b.tenant_id,'bookings',b.status)='confirmed' AND EXISTS(SELECT 1 FROM generate_series(0,b.seats-1) i WHERE COALESCE(c.boarding->>i::text,'waiting') NOT IN ('boarded','absent')))`, tenant.ID, tripID).Scan(&waiting)
			if err != nil {
				app.publicFailure(w, err)
				return
			}
			if waiting {
				writeJSON(w, 409, map[string]string{"error": "Перед выездом подтвердите, кто пришёл и кто не пришёл."})
				return
			}
		}
	}
	if (nextMeta.Phase == "in_progress" && currentMeta.Phase != "in_progress") || input.Status == "boarding" {
		reason, err := tripBoardingReadiness(r.Context(), tx, tenant.ID, tripID)
		if err != nil {
			app.publicFailure(w, err)
			return
		}
		if reason != "" {
			writeJSON(w, 409, map[string]string{"error": reason})
			return
		}
	}
	if nextMeta.Phase == "completed" {
		var unresolved bool
		err = tx.QueryRow(r.Context(), `SELECT EXISTS(SELECT 1 FROM driver_booking_checkins c JOIN bookings b ON b.id=c.booking_id WHERE b.tenant_id=$1 AND b.trip_id=$2) AND EXISTS(
 SELECT 1 FROM bookings b LEFT JOIN driver_booking_checkins c ON c.booking_id=b.id AND c.tenant_id=b.tenant_id
 WHERE b.tenant_id=$1 AND b.trip_id=$2 AND workflow_status_phase(b.tenant_id,'bookings',b.status)='confirmed'
 AND EXISTS(SELECT 1 FROM generate_series(0,b.seats-1) i WHERE COALESCE(c.boarding->>i::text,'waiting') NOT IN ('boarded','absent')))`, tenant.ID, tripID).Scan(&unresolved)
		if err != nil {
			app.publicFailure(w, err)
			return
		}
		if unresolved {
			writeJSON(w, 409, map[string]string{"error": "Отметьте посадку или отсутствие каждого пассажира."})
			return
		}
		// No-shows without collected cash are cancelled atomically with completion.
		_, err = tx.Exec(r.Context(), `UPDATE bookings b SET status='cancelled',updated_at=now()
 FROM driver_booking_checkins c WHERE c.booking_id=b.id AND c.tenant_id=b.tenant_id AND b.tenant_id=$1 AND b.trip_id=$2 AND c.cash_minor=0
 AND workflow_status_phase(b.tenant_id,'bookings',b.status)='confirmed'
 AND (SELECT count(*) FROM jsonb_each_text(c.boarding) item WHERE item.value='absent')=b.seats
 AND NOT EXISTS(SELECT 1 FROM payments p WHERE p.tenant_id=b.tenant_id AND p.booking_id=b.id AND workflow_status_phase(p.tenant_id,'payments',p.status)='paid')`, tenant.ID, tripID)
		if err != nil {
			app.publicFailure(w, err)
			return
		}
		// Completing transport does not forgive an outstanding booking debt.

	}

	err = tx.QueryRow(r.Context(), `
		WITH updated AS (
			UPDATE trips
			SET status = $1, updated_at = now()
			WHERE id = $2 AND tenant_id = $3 AND status = $4
			  AND (NULLIF($5, '')::uuid IS NULL OR driver_id = NULLIF($5, '')::uuid)
			RETURNING id, kind::text, status::text, origin_name, destination_name,
				starts_at, ends_at, capacity, price_minor, currency, vehicle_id, driver_id
		)
		SELECT u.id::text, u.kind, u.status, u.origin_name, u.destination_name,
			u.starts_at, u.ends_at, u.capacity, u.price_minor, u.currency,
			COALESCE(v.name, ''), COALESCE(d.full_name, ''), COALESCE(d.phone_e164, '')
		FROM updated u
		LEFT JOIN vehicles v ON v.id = u.vehicle_id
		LEFT JOIN drivers d ON d.id = u.driver_id
	`, input.Status, tripID, tenant.ID, currentStatus, driverID).Scan(
		&trip.ID, &trip.Kind, &trip.Status, &trip.Origin, &trip.Destination,
		&trip.StartsAt, &trip.EndsAt, &trip.Capacity, &trip.PriceMinor, &trip.Currency,
		&trip.Vehicle, &trip.Driver, &driverPhone,
	)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			writeJSON(w, http.StatusConflict, map[string]string{"error": "trip was changed by another dispatcher; refresh the schedule"})
			return
		}
		app.log.Error("change trip status", "error", err, "tenant", slug, "trip", tripID)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not change trip status"})
		return
	}
	payload, err := json.Marshal(telegramoutbox.TripStatusPayload{
		Status:      trip.Status,
		Origin:      trip.Origin,
		Destination: trip.Destination,
		StartsAt:    trip.StartsAt,
		Vehicle:     trip.Vehicle,
		Driver:      trip.Driver,
		DriverPhone: driverPhone,
	})
	if err != nil {
		app.log.Error("encode trip status notification", "error", err, "tenant", slug, "trip", tripID)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not change trip status"})
		return
	}
	if _, err := tx.Exec(r.Context(), `
		INSERT INTO telegram_notification_outbox (tenant_id, chat_id, kind, payload)
		SELECT $1, customer.telegram_id, $3, $4::jsonb
		FROM bookings booking
		JOIN customers customer ON customer.id = booking.customer_id
		WHERE booking.tenant_id = $1
		  AND booking.trip_id = $2
		  AND customer.telegram_id IS NOT NULL
		  AND booking.status IN ('cash_on_boarding', 'confirmed')
	`, tenant.ID, trip.ID, telegramoutbox.KindTripStatus, payload); err != nil {
		app.log.Error("queue trip status notifications", "error", err, "tenant", slug, "trip", tripID)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not change trip status"})
		return
	}
	if nextMeta.Phase == "completed" {
		if _, err := tx.Exec(r.Context(), `
			UPDATE bookings
			SET status = 'completed', updated_at = now()
			WHERE tenant_id = $1 AND trip_id = $2
			  AND workflow_status_phase(tenant_id,'bookings',status)='confirmed'
		`, tenant.ID, trip.ID); err != nil {
			app.log.Error("complete trip bookings", "error", err, "tenant", slug, "trip", tripID)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not complete trip bookings"})
			return
		}
		customCrewPay, payErr := tripCrewOwnsPrimaryPayroll(r.Context(), tx, tenant.ID, trip.ID)
		if payErr != nil {
			app.publicFailure(w, payErr)
			return
		}
		if !customCrewPay {
			if _, err := tx.Exec(r.Context(), `
			INSERT INTO operational_expenses(tenant_id,trip_id,category,amount_minor,currency,description,occurred_at,actor_membership_id)
			SELECT tenant_id,id,'driver_pay',driver_pay_minor,currency,'Зарплата водителя за рейс',now(),NULLIF($3,'')::uuid
			FROM trips WHERE id=$1 AND tenant_id=$2 AND driver_pay_minor>0
			ON CONFLICT (tenant_id,trip_id) WHERE category='driver_pay' AND trip_id IS NOT NULL DO NOTHING
		`, trip.ID, tenant.ID, actor.MembershipID); err != nil {
				app.log.Error("record trip driver pay", "error", err, "tenant", slug, "trip", tripID)
				writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not record driver pay"})
				return
			}
			var expenseID string
			payrollErr := tx.QueryRow(r.Context(), "SELECT id::text FROM operational_expenses WHERE tenant_id=$1 AND trip_id=$2 AND category='driver_pay'", tenant.ID, trip.ID).Scan(&expenseID)
			if payrollErr == nil {
				payrollErr = app.ensurePayrollAccrual(r.Context(), tx, tenant.ID, expenseID)
			}
			if payrollErr != nil && !errors.Is(payrollErr, pgx.ErrNoRows) {
				app.publicFailure(w, payrollErr)
				return
			}
		}
		if err := app.accrueTripCrewPay(r.Context(), tx, tenant.ID, trip.ID, actor); err != nil {
			app.publicFailure(w, err)
			return
		}

	}
	if err := recordAutomaticStatus(r.Context(), tx, tenant.ID, "trips", tripID, currentStatus, input.Status, actor.MembershipID); err != nil {
		app.publicFailure(w, err)
		return
	}
	if err := tx.Commit(r.Context()); err != nil {
		app.log.Error("commit trip status transaction", "error", err, "tenant", slug, "trip", tripID)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not change trip status"})
		return
	}

	tripActionAuditDone(r)
	writeJSON(w, http.StatusOK, map[string]any{"item": trip, "timezone": tenant.Timezone})
}

func (app *application) loadTenant(w http.ResponseWriter, r *http.Request, slug string) (tenant, bool) {
	if cached, ok := r.Context().Value(tenantContextKey{}).(tenant); ok {
		return cached, true
	}
	var result tenant
	if err := app.db.QueryRow(r.Context(), `SELECT id::text, name, timezone, base_currency,
		effective_workspace_status(subscription_status,subscription_through,(now() AT TIME ZONE timezone)::date),
		subscription_status,subscription_through::text FROM tenants WHERE slug = $1`, slug).Scan(&result.ID, &result.Name, &result.Timezone, &result.BaseCurrency, &result.SubscriptionStatus, &result.ConfiguredSubscriptionStatus, &result.SubscriptionThrough); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "tenant not found"})
			return tenant{}, false
		}
		app.log.Error("load tenant", "error", err, "tenant", slug)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not load tenant"})
		return tenant{}, false
	}
	return result, true
}

type updateSubscriptionRequest struct {
	Status          string `json:"status"`
	Reason          string `json:"reason"`
	ExternalEventID string `json:"externalEventId"`
}

type provisionTenantRequest struct {
	SubscriptionThrough string  `json:"subscriptionThrough"`
	Slug                string  `json:"slug"`
	Name                string  `json:"name"`
	Timezone            string  `json:"timezone"`
	BaseCurrency        string  `json:"baseCurrency"`
	SubscriptionStatus  string  `json:"subscriptionStatus"`
	OwnerEmail          string  `json:"ownerEmail"`
	OwnerDisplayName    string  `json:"ownerDisplayName"`
	OwnerPassword       string  `json:"ownerPassword"`
	PrimaryColor        string  `json:"primaryColor"`
	DefaultTheme        string  `json:"defaultTheme"`
	LogoURL             *string `json:"logoUrl"`
}

type provisionTenantResponse struct {
	Slug               string `json:"slug"`
	Name               string `json:"name"`
	SubscriptionStatus string `json:"subscriptionStatus"`
	OwnerEmail         string `json:"ownerEmail"`
	Replayed           bool   `json:"replayed"`
}

var tenantSlugPattern = regexp.MustCompile(`^[a-z0-9-]{3,63}$`)

func (app *application) authorizedSaaSControl(r *http.Request) bool {
	return app.saasControlSecret != "" && subtle.ConstantTimeCompare([]byte(app.saasControlSecret), []byte(r.Header.Get("X-SaaS-Control-Token"))) == 1
}

func normalizeProvisionTenantRequest(input *provisionTenantRequest) error {
	input.Slug = strings.ToLower(strings.TrimSpace(input.Slug))
	input.Name = strings.TrimSpace(input.Name)
	input.Timezone = strings.TrimSpace(input.Timezone)
	input.BaseCurrency = strings.ToUpper(strings.TrimSpace(input.BaseCurrency))
	input.SubscriptionStatus = strings.TrimSpace(input.SubscriptionStatus)
	input.OwnerEmail = strings.ToLower(strings.TrimSpace(input.OwnerEmail))
	input.OwnerDisplayName = strings.TrimSpace(input.OwnerDisplayName)
	input.PrimaryColor = strings.ToUpper(strings.TrimSpace(input.PrimaryColor))
	input.DefaultTheme = strings.TrimSpace(input.DefaultTheme)
	if input.SubscriptionStatus == "" {
		input.SubscriptionStatus = "trial"
	}
	if input.BaseCurrency == "" {
		input.BaseCurrency = "EUR"
	}
	if input.PrimaryColor == "" {
		input.PrimaryColor = "#E9B74D"
	}
	if input.DefaultTheme == "" {
		input.DefaultTheme = "dark"
	}
	if !tenantSlugPattern.MatchString(input.Slug) || len([]rune(input.Name)) < 2 || len([]rune(input.Name)) > 160 || input.Timezone == "" || !validFinanceCurrency(input.BaseCurrency) || !isSubscriptionStatus(input.SubscriptionStatus) || len([]rune(input.OwnerDisplayName)) < 2 || len([]rune(input.OwnerDisplayName)) > 160 || !isHexColor(input.PrimaryColor) || (input.DefaultTheme != "light" && input.DefaultTheme != "dark" && input.DefaultTheme != "system") {
		return errors.New("invalid tenant provision request")
	}
	if _, err := time.LoadLocation(input.Timezone); err != nil {
		return errors.New("tenant timezone is invalid")
	}
	parsed, err := mail.ParseAddress(input.OwnerEmail)
	if err != nil || parsed.Address != input.OwnerEmail {
		return errors.New("owner email is invalid")
	}
	if input.LogoURL != nil {
		value := strings.TrimSpace(*input.LogoURL)
		if value == "" {
			input.LogoURL = nil
		} else if !validBrandLogo(value) {
			return errors.New("logo URL is invalid")
		} else {
			input.LogoURL = &value
		}
	}
	return nil
}

func (app *application) provisionTenant(w http.ResponseWriter, r *http.Request) {
	actor, _ := identityFromContext(r.Context())
	if !actor.PlatformAdmin && !app.authorizedSaaSControl(r) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "tenant control is unavailable"})
		return
	}
	var input provisionTenantRequest
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&input); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid tenant provision payload"})
		return
	}
	if input.SubscriptionThrough != "" && !validSubscriptionDate(input.SubscriptionThrough) {
		writeJSON(w, 400, map[string]string{"error": "Укажите корректную дату окончания доступа."})
		return
	}
	if err := normalizeProvisionTenantRequest(&input); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}

	tx, err := app.db.Begin(r.Context())
	if err != nil {
		app.log.Error("start tenant provision", "error", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not provision tenant"})
		return
	}
	defer tx.Rollback(r.Context())

	var tenantID string
	err = tx.QueryRow(r.Context(), `
		INSERT INTO tenants (slug, name, timezone, base_currency, subscription_status,platform_created_by,subscription_through)
		VALUES ($1, $2, $3, $4, $5,NULLIF($6,'')::uuid,
			COALESCE(NULLIF($7,'')::date, CASE WHEN $8::boolean THEN (now() AT TIME ZONE $3)::date - 1 END))
		ON CONFLICT (slug) DO NOTHING
		RETURNING id::text
	`, input.Slug, input.Name, input.Timezone, input.BaseCurrency, input.SubscriptionStatus, actor.UserID, input.SubscriptionThrough, actor.PlatformAdmin).Scan(&tenantID)
	if errors.Is(err, pgx.ErrNoRows) {
		if actor.PlatformAdmin {
			writeJSON(w, 409, map[string]string{"error": "Компания с таким адресом уже существует."})
			return
		}
		var existingName, existingSubscriptionStatus string
		if err := tx.QueryRow(r.Context(), `SELECT name, subscription_status FROM tenants WHERE slug = $1`, input.Slug).Scan(&existingName, &existingSubscriptionStatus); err != nil {
			app.log.Error("load replayed tenant", "error", err, "tenant", input.Slug)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not provision tenant"})
			return
		}
		if err := tx.Commit(r.Context()); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not provision tenant"})
			return
		}
		writeJSON(w, http.StatusOK, provisionTenantResponse{Slug: input.Slug, Name: existingName, SubscriptionStatus: existingSubscriptionStatus, OwnerEmail: input.OwnerEmail, Replayed: true})
		return
	}
	if err != nil {
		app.log.Error("create tenant", "error", err, "tenant", input.Slug)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not provision tenant"})
		return
	}
	if _, err := tx.Exec(r.Context(), `
		INSERT INTO tenant_branding (tenant_id, logo_url, primary_color, default_theme)
		VALUES ($1, $2, $3, $4)
	`, tenantID, input.LogoURL, input.PrimaryColor, input.DefaultTheme); err != nil {
		app.log.Error("create tenant branding", "error", err, "tenant", input.Slug)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not provision tenant"})
		return
	}

	var userID string
	err = tx.QueryRow(r.Context(), `
		INSERT INTO users (email, display_name)
		VALUES ($1, $2)
		ON CONFLICT (email) DO NOTHING
		RETURNING id::text
	`, input.OwnerEmail, input.OwnerDisplayName).Scan(&userID)
	if errors.Is(err, pgx.ErrNoRows) {
		if err := tx.QueryRow(r.Context(), `SELECT id::text FROM users WHERE email = $1`, input.OwnerEmail).Scan(&userID); err != nil {
			app.log.Error("load tenant owner", "error", err, "tenant", input.Slug)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not provision tenant"})
			return
		}
	} else if err != nil {
		app.log.Error("create tenant owner", "error", err, "tenant", input.Slug)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not provision tenant"})
		return
	} else {
		if len([]rune(input.OwnerPassword)) < 12 || len(input.OwnerPassword) > 72 {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "Укажите пароль владельца от 12 символов и до 72 байт."})
			return
		}
		passwordHash, err := bcrypt.GenerateFromPassword([]byte(input.OwnerPassword), bcrypt.DefaultCost)
		if err != nil {
			app.log.Error("hash tenant owner password", "error", err, "tenant", input.Slug)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not provision tenant"})
			return
		}
		if _, err := tx.Exec(r.Context(), `INSERT INTO user_credentials (user_id, password_hash) VALUES ($1, $2)`, userID, string(passwordHash)); err != nil {
			app.log.Error("create tenant owner credentials", "error", err, "tenant", input.Slug)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not provision tenant"})
			return
		}
	}
	if _, err := tx.Exec(r.Context(), `INSERT INTO memberships (tenant_id, user_id, role) VALUES ($1, $2, 'owner')`, tenantID, userID); err != nil {
		app.log.Error("create tenant owner membership", "error", err, "tenant", input.Slug)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not provision tenant"})
		return
	}
	if _, err := tx.Exec(r.Context(), `UPDATE tenants SET billing_owner_id=$2 WHERE id=$1`, tenantID, userID); err != nil {
		app.publicFailure(w, err)
		return
	}
	if actor.PlatformAdmin && actor.UserID != userID {
		if _, err := tx.Exec(r.Context(), `INSERT INTO memberships(tenant_id,user_id,role) VALUES($1,$2,'developer')`, tenantID, actor.UserID); err != nil {
			app.publicFailure(w, err)
			return
		}
	}
	if _, err := ensureSystemActor(r.Context(), tx, tenantID); err != nil {
		app.log.Error("create tenant system actor", "error", err, "tenant", input.Slug)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not provision tenant"})
		return
	}
	if err := tx.Commit(r.Context()); err != nil {
		app.log.Error("commit tenant provision", "error", err, "tenant", input.Slug)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not provision tenant"})
		return
	}
	writeJSON(w, http.StatusCreated, provisionTenantResponse{Slug: input.Slug, Name: input.Name, SubscriptionStatus: input.SubscriptionStatus, OwnerEmail: input.OwnerEmail})
}

func (app *application) updateSubscription(w http.ResponseWriter, r *http.Request) {
	if !app.authorizedSaaSControl(r) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "subscription control is unavailable"})
		return
	}

	slug := strings.ToLower(strings.TrimSpace(r.PathValue("slug")))
	tenant, ok := app.loadTenant(w, r, slug)
	if !ok {
		return
	}

	var input updateSubscriptionRequest
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&input); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid subscription payload"})
		return
	}
	input.Status = strings.TrimSpace(input.Status)
	input.Reason = strings.TrimSpace(input.Reason)
	input.ExternalEventID = strings.TrimSpace(input.ExternalEventID)
	if !isSubscriptionStatus(input.Status) || len([]rune(input.Reason)) > 1_000 || len([]rune(input.ExternalEventID)) > 200 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "valid subscription status, reason and event id are required"})
		return
	}

	tx, err := app.db.Begin(r.Context())
	if err != nil {
		app.log.Error("start subscription update", "error", err, "tenant", slug)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not update subscription"})
		return
	}
	defer tx.Rollback(r.Context())

	if input.ExternalEventID != "" {
		var existingStatus string
		err = tx.QueryRow(r.Context(), `
			SELECT next_status FROM subscription_events
			WHERE tenant_id = $1 AND external_event_id = $2
		`, tenant.ID, input.ExternalEventID).Scan(&existingStatus)
		if err == nil {
			if err := tx.Commit(r.Context()); err != nil {
				writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not update subscription"})
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"subscriptionStatus": existingStatus, "replayed": true})
			return
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			app.log.Error("check subscription event", "error", err, "tenant", slug)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not update subscription"})
			return
		}
	}

	if _, err := tx.Exec(r.Context(), `UPDATE tenants SET subscription_status = $1, updated_at = now() WHERE id = $2`, input.Status, tenant.ID); err != nil {
		app.log.Error("set subscription status", "error", err, "tenant", slug)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not update subscription"})
		return
	}
	if _, err := tx.Exec(r.Context(), `
		INSERT INTO subscription_events (tenant_id, external_event_id, previous_status, next_status, reason)
		VALUES ($1, NULLIF($2, ''), $3, $4, NULLIF($5, ''))
	`, tenant.ID, input.ExternalEventID, tenant.ConfiguredSubscriptionStatus, input.Status, input.Reason); err != nil {
		app.log.Error("record subscription event", "error", err, "tenant", slug)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not update subscription"})
		return
	}
	if err := tx.Commit(r.Context()); err != nil {
		app.log.Error("commit subscription update", "error", err, "tenant", slug)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not update subscription"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"subscriptionStatus": input.Status, "replayed": false})
}

func isSubscriptionStatus(status string) bool {
	return status == "trial" || status == "active" || status == "past_due" || status == "suspended"
}

func (app *application) writeResourceLookupError(w http.ResponseWriter, err error, resource string) {
	if errors.Is(err, pgx.ErrNoRows) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": fmt.Sprintf("selected %s is unavailable", resource)})
		return
	}
	var pgError *pgconn.PgError
	if errors.As(err, &pgError) && pgError.Code == "22P02" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": fmt.Sprintf("selected %s is invalid", resource)})
		return
	}
	app.log.Error("load trip resource", "error", err, "resource", resource)
	writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not create trip"})
}

type customerResponse struct {
	ID            string                    `json:"id"`
	FullName      string                    `json:"fullName"`
	Phone         string                    `json:"phone"`
	Email         string                    `json:"email,omitempty"`
	TelegramID    *int64                    `json:"telegramId,omitempty"`
	Notes         string                    `json:"notes,omitempty"`
	CustomData    map[string]any            `json:"customData,omitempty"`
	CreatedAt     time.Time                 `json:"createdAt"`
	TripCount     int64                     `json:"tripCount"`
	LifetimeValue []customerRevenueResponse `json:"lifetimeValue"`
}

type customerRevenueResponse struct {
	Currency    string `json:"currency"`
	AmountMinor int64  `json:"amountMinor"`
}

type customerBookingHistoryResponse struct {
	ID          string    `json:"id"`
	Status      string    `json:"status"`
	Origin      string    `json:"origin"`
	Destination string    `json:"destination"`
	StartsAt    time.Time `json:"startsAt"`
	Seats       int16     `json:"seats"`
	PriceMinor  int64     `json:"priceMinor"`
	Currency    string    `json:"currency"`
}

type customFieldResponse struct {
	ID         string   `json:"id"`
	EntityType string   `json:"entityType"`
	Key        string   `json:"key"`
	Label      string   `json:"label"`
	FieldType  string   `json:"fieldType"`
	Options    []string `json:"options"`
	IsRequired bool     `json:"isRequired"`
	IsActive   bool     `json:"isActive"`
	Position   int16    `json:"position"`
}

type customFieldInput struct {
	EntityType string   `json:"entityType"`
	Key        string   `json:"key"`
	Label      string   `json:"label"`
	FieldType  string   `json:"fieldType"`
	Options    []string `json:"options"`
	IsRequired bool     `json:"isRequired"`
	IsActive   bool     `json:"isActive"`
}

var customFieldKeyPattern = regexp.MustCompile(`^[a-z][a-z0-9_]{1,62}$`)

var reservedBookingCustomFieldKeys = map[string]struct{}{
	"passenger_name":       {},
	"passenger_phone":      {},
	"passenger_birth_date": {},
	"passengers":           {},
	"payment_method":       {},
	"seat_ids":             {},
	"seat_labels":          {},
	"seat_surcharge_minor": {},
}

func isCustomFieldEntity(entity string) bool {
	return entity == "customer" || entity == "trip" || entity == "booking"
}

func isCustomFieldType(fieldType string) bool {
	return fieldType == "text" || fieldType == "number" || fieldType == "date" || fieldType == "boolean" || fieldType == "select"
}

func normalizeCustomFieldInput(input *customFieldInput) bool {
	input.EntityType = strings.TrimSpace(input.EntityType)
	input.Key = strings.ToLower(strings.TrimSpace(input.Key))
	input.Label = strings.TrimSpace(input.Label)
	input.FieldType = strings.TrimSpace(input.FieldType)
	if !isCustomFieldEntity(input.EntityType) || isReservedBookingCustomFieldKey(input.EntityType, input.Key) || !customFieldKeyPattern.MatchString(input.Key) || len([]rune(input.Label)) == 0 || len([]rune(input.Label)) > 120 || !isCustomFieldType(input.FieldType) || len(input.Options) > 40 {
		return false
	}
	seen := make(map[string]struct{}, len(input.Options))
	normalizedOptions := make([]string, 0, len(input.Options))
	for _, option := range input.Options {
		option = strings.TrimSpace(option)
		if option == "" || len([]rune(option)) > 120 {
			return false
		}
		key := strings.ToLower(option)
		if _, exists := seen[key]; exists {
			return false
		}
		seen[key] = struct{}{}
		normalizedOptions = append(normalizedOptions, option)
	}
	input.Options = normalizedOptions
	return (input.FieldType == "select" && len(input.Options) >= 1) || (input.FieldType != "select" && len(input.Options) == 0)
}

func isReservedBookingCustomFieldKey(entity, key string) bool {
	if entity != "booking" {
		return false
	}
	_, reserved := reservedBookingCustomFieldKeys[key]
	return reserved
}

func scanCustomField(row pgx.Row) (customFieldResponse, error) {
	var field customFieldResponse
	var options []byte
	err := row.Scan(&field.ID, &field.EntityType, &field.Key, &field.Label, &field.FieldType, &options, &field.IsRequired, &field.IsActive, &field.Position)
	if err != nil {
		return customFieldResponse{}, err
	}
	if err := json.Unmarshal(options, &field.Options); err != nil {
		return customFieldResponse{}, err
	}
	return field, nil
}

func (app *application) listCustomFields(w http.ResponseWriter, r *http.Request) {
	slug := strings.ToLower(strings.TrimSpace(r.PathValue("slug")))
	tenant, ok := app.loadTenant(w, r, slug)
	if !ok {
		return
	}
	entity := strings.TrimSpace(r.URL.Query().Get("entity"))
	if entity == "" {
		entity = "customer"
	}
	if !isCustomFieldEntity(entity) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "entity must be customer, trip or booking"})
		return
	}

	rows, err := app.db.Query(r.Context(), `
		SELECT id::text, entity_type, field_key, label, field_type, options, is_required, is_active, position
		FROM custom_field_definitions
		WHERE tenant_id = $1 AND entity_type = $2
		ORDER BY position, created_at
	`, tenant.ID, entity)
	if err != nil {
		app.log.Error("list custom fields", "error", err, "tenant", slug)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not load custom fields"})
		return
	}
	defer rows.Close()
	items := make([]customFieldResponse, 0)
	for rows.Next() {
		field, err := scanCustomField(rows)
		if err != nil {
			app.log.Error("scan custom field", "error", err, "tenant", slug)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not load custom fields"})
			return
		}
		items = append(items, field)
	}
	if err := rows.Err(); err != nil {
		app.log.Error("iterate custom fields", "error", err, "tenant", slug)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not load custom fields"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (app *application) createCustomField(w http.ResponseWriter, r *http.Request) {
	slug := strings.ToLower(strings.TrimSpace(r.PathValue("slug")))
	tenant, ok := app.loadTenant(w, r, slug)
	if !ok {
		return
	}
	var input customFieldInput
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&input); err != nil || !normalizeCustomFieldInput(&input) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "valid custom field data are required"})
		return
	}
	options, _ := json.Marshal(input.Options)
	field, err := scanCustomField(app.db.QueryRow(r.Context(), `
		INSERT INTO custom_field_definitions (tenant_id, entity_type, field_key, label, field_type, options, is_required, is_active, position)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, COALESCE((SELECT MAX(position) + 1 FROM custom_field_definitions WHERE tenant_id = $1 AND entity_type = $2), 0))
		RETURNING id::text, entity_type, field_key, label, field_type, options, is_required, is_active, position
	`, tenant.ID, input.EntityType, input.Key, input.Label, input.FieldType, options, input.IsRequired, input.IsActive))
	if err != nil {
		var pgError *pgconn.PgError
		if errors.As(err, &pgError) && pgError.Code == "23505" {
			writeJSON(w, http.StatusConflict, map[string]string{"error": "custom field key already exists for this entity"})
			return
		}
		app.log.Error("create custom field", "error", err, "tenant", slug)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not create custom field"})
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"item": field})
}

func (app *application) updateCustomField(w http.ResponseWriter, r *http.Request) {
	slug := strings.ToLower(strings.TrimSpace(r.PathValue("slug")))
	fieldID := strings.TrimSpace(r.PathValue("fieldID"))
	tenant, ok := app.loadTenant(w, r, slug)
	if !ok {
		return
	}
	var input customFieldInput
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&input); err != nil || !normalizeCustomFieldInput(&input) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "valid custom field data are required"})
		return
	}
	var existingType string
	err := app.db.QueryRow(r.Context(), `
		SELECT field_type FROM custom_field_definitions WHERE id = $1 AND tenant_id = $2 AND entity_type = $3 AND field_key = $4
	`, fieldID, tenant.ID, input.EntityType, input.Key).Scan(&existingType)
	if errors.Is(err, pgx.ErrNoRows) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "custom field not found"})
		return
	}
	if err != nil {
		app.log.Error("load custom field", "error", err, "tenant", slug)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not update custom field"})
		return
	}
	if existingType != input.FieldType {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "field type cannot change after creation"})
		return
	}
	options, _ := json.Marshal(input.Options)
	field, err := scanCustomField(app.db.QueryRow(r.Context(), `
		UPDATE custom_field_definitions
		SET label = $1, options = $2, is_required = $3, is_active = $4, updated_at = now()
		WHERE id = $5 AND tenant_id = $6
		RETURNING id::text, entity_type, field_key, label, field_type, options, is_required, is_active, position
	`, input.Label, options, input.IsRequired, input.IsActive, fieldID, tenant.ID))
	if err != nil {
		app.log.Error("update custom field", "error", err, "tenant", slug)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not update custom field"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"item": field})
}

type customFieldDefinition struct {
	Key        string
	Label      string
	FieldType  string
	Options    []string
	IsRequired bool
}

func normalizeImportHeader(value string) string {
	value = strings.TrimPrefix(value, "\ufeff")
	return strings.Join(strings.Fields(strings.ToLower(strings.TrimSpace(value))), " ")
}

func (app *application) loadCustomerImportFields(ctx context.Context, tenantID string) ([]customFieldDefinition, error) {
	rows, err := app.db.Query(ctx, `
		SELECT field_key, label, field_type, options, is_required
		FROM custom_field_definitions
		WHERE tenant_id = $1 AND entity_type = 'customer' AND is_active
		ORDER BY position, created_at
	`, tenantID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	definitions := make([]customFieldDefinition, 0)
	for rows.Next() {
		var definition customFieldDefinition
		var options []byte
		if err := rows.Scan(&definition.Key, &definition.Label, &definition.FieldType, &options, &definition.IsRequired); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(options, &definition.Options); err != nil {
			return nil, err
		}
		definitions = append(definitions, definition)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return definitions, nil
}

func importCustomerCustomData(row customerimport.Row, definitions []customFieldDefinition) (map[string]any, error) {
	data := make(map[string]any)
	for _, definition := range definitions {
		value := strings.TrimSpace(row.Columns[normalizeImportHeader(definition.Key)])
		if value == "" {
			value = strings.TrimSpace(row.Columns[normalizeImportHeader(definition.Label)])
		}
		if value == "" {
			if definition.IsRequired {
				return nil, fmt.Errorf("обязательное поле %q не заполнено", definition.Label)
			}
			continue
		}
		switch definition.FieldType {
		case "text":
			if len([]rune(value)) > 4_000 {
				return nil, fmt.Errorf("поле %q длиннее 4000 символов", definition.Label)
			}
			data[definition.Key] = value
		case "number":
			parsed, parseErr := strconv.ParseFloat(strings.ReplaceAll(value, ",", "."), 64)
			if parseErr != nil || math.IsNaN(parsed) || math.IsInf(parsed, 0) {
				return nil, fmt.Errorf("поле %q должно быть числом", definition.Label)
			}
			data[definition.Key] = parsed
		case "date":
			parsed, parseErr := time.Parse("2006-01-02", value)
			if parseErr != nil {
				parsed, parseErr = time.Parse("02.01.2006", value)
			}
			if parseErr != nil {
				return nil, fmt.Errorf("поле %q должно быть датой", definition.Label)
			}
			data[definition.Key] = parsed.Format("2006-01-02")
		case "boolean":
			switch strings.ToLower(value) {
			case "true", "1", "да", "yes", "y":
				data[definition.Key] = true
			case "false", "0", "нет", "no", "n":
				data[definition.Key] = false
			default:
				return nil, fmt.Errorf("поле %q должно быть да или нет", definition.Label)
			}
		case "select":
			matched := ""
			for _, option := range definition.Options {
				if strings.EqualFold(value, option) {
					matched = option
					break
				}
			}
			if matched == "" {
				return nil, fmt.Errorf("поле %q содержит недопустимый вариант", definition.Label)
			}
			data[definition.Key] = matched
		}
	}
	return data, nil
}

func (app *application) validateCustomData(ctx context.Context, tenantID, entity string, data map[string]any) (map[string]any, error) {
	if !isCustomFieldEntity(entity) {
		return nil, fmt.Errorf("custom field entity is invalid")
	}
	if data == nil {
		data = map[string]any{}
	}
	rows, err := app.db.Query(ctx, `
		SELECT field_key, label, field_type, options, is_required
		FROM custom_field_definitions
		WHERE tenant_id = $1 AND entity_type = $2 AND is_active
	`, tenantID, entity)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	definitions := make(map[string]customFieldDefinition)
	for rows.Next() {
		var definition customFieldDefinition
		var options []byte
		if err := rows.Scan(&definition.Key, &definition.Label, &definition.FieldType, &options, &definition.IsRequired); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(options, &definition.Options); err != nil {
			return nil, err
		}
		definitions[definition.Key] = definition
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	validated := make(map[string]any, len(data))
	for key, value := range data {
		if isReservedBookingCustomFieldKey(entity, key) {
			return nil, fmt.Errorf("custom field %q is reserved", key)
		}
		definition, exists := definitions[key]
		if !exists {
			return nil, fmt.Errorf("custom field %q is unavailable", key)
		}
		switch definition.FieldType {
		case "text":
			text, ok := value.(string)
			if !ok || len([]rune(strings.TrimSpace(text))) > 4_000 {
				return nil, fmt.Errorf("custom field %q must be text", key)
			}
			validated[key] = strings.TrimSpace(text)
		case "number":
			if _, ok := value.(float64); !ok {
				return nil, fmt.Errorf("custom field %q must be a number", key)
			}
			validated[key] = value
		case "date":
			date, ok := value.(string)
			if !ok {
				return nil, fmt.Errorf("custom field %q must be a date", key)
			}
			if _, err := time.Parse("2006-01-02", date); err != nil {
				return nil, fmt.Errorf("custom field %q must use YYYY-MM-DD", key)
			}
			validated[key] = date
		case "boolean":
			if _, ok := value.(bool); !ok {
				return nil, fmt.Errorf("custom field %q must be true or false", key)
			}
			validated[key] = value
		case "select":
			option, ok := value.(string)
			if !ok {
				return nil, fmt.Errorf("custom field %q must be selected", key)
			}
			matchesOption := false
			for _, available := range definition.Options {
				if option == available {
					matchesOption = true
					break
				}
			}
			if !matchesOption {
				return nil, fmt.Errorf("custom field %q has an invalid option", key)
			}
			validated[key] = option
		}
	}
	for key, definition := range definitions {
		if definition.IsRequired {
			value, exists := validated[key]
			if !exists || (definition.FieldType == "text" && value == "") {
				return nil, fmt.Errorf("custom field %q is required", key)
			}
		}
	}
	return validated, nil
}

func decodeCustomData(raw []byte) (map[string]any, error) {
	result := make(map[string]any)
	if err := json.Unmarshal(raw, &result); err != nil {
		return nil, err
	}
	return result, nil
}

func decodeCustomerLifetimeValue(raw []byte) ([]customerRevenueResponse, error) {
	items := make([]customerRevenueResponse, 0)
	if len(raw) == 0 || string(raw) == "null" {
		return items, nil
	}
	if err := json.Unmarshal(raw, &items); err != nil {
		return nil, err
	}
	for _, item := range items {
		if !validFinanceCurrency(item.Currency) || item.AmountMinor < 0 {
			return nil, errors.New("customer lifetime value is invalid")
		}
	}
	return items, nil
}

func (app *application) listCustomers(w http.ResponseWriter, r *http.Request) {
	slug := strings.ToLower(r.PathValue("slug"))
	if slug == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "tenant slug is required"})
		return
	}
	tenant, ok := app.loadTenant(w, r, slug)
	if !ok {
		return
	}

	query := strings.TrimSpace(r.URL.Query().Get("q"))
	if len([]rune(query)) > 120 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "search query is too long"})
		return
	}
	limit := boundedQueryInt(r, "limit", 25, 1, 100)
	offset := boundedQueryInt(r, "offset", 0, 0, 100_000)

	var total int
	if err := app.db.QueryRow(r.Context(), `
		SELECT count(*)
		FROM customers
		WHERE tenant_id = $1
		  AND ($2 = '' OR COALESCE(full_name, '') ILIKE '%' || $2 || '%' OR phone_e164 ILIKE '%' || $2 || '%' OR COALESCE(email, '') ILIKE '%' || $2 || '%')
	`, tenant.ID, query).Scan(&total); err != nil {
		app.log.Error("count customers", "error", err, "tenant", slug)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not load customers"})
		return
	}

	rows, err := app.db.Query(r.Context(), `
		SELECT c.id::text, COALESCE(c.full_name, ''), c.phone_e164, COALESCE(c.email, ''), c.telegram_id, COALESCE(c.notes, ''), c.custom_data, c.created_at,
			COALESCE(trips.trip_count, 0), COALESCE(ltv.lifetime_value, '[]'::jsonb)
		FROM customers c
		LEFT JOIN LATERAL (
			SELECT COUNT(*) FILTER (WHERE status NOT IN ('cancelled', 'expired'))::bigint AS trip_count
			FROM bookings
			WHERE tenant_id = c.tenant_id AND customer_id = c.id
		) trips ON true
		LEFT JOIN LATERAL (
			SELECT COALESCE(jsonb_agg(jsonb_build_object('currency', totals.currency, 'amountMinor', totals.amount_minor) ORDER BY totals.currency), '[]'::jsonb) AS lifetime_value
			FROM (
				SELECT currency, SUM(booking_received_minor(tenant_id,id))::bigint AS amount_minor
				FROM bookings
				WHERE tenant_id = c.tenant_id AND customer_id = c.id AND workflow_status_phase(tenant_id,'bookings',status) IN ('confirmed','completed')
				GROUP BY currency HAVING SUM(booking_received_minor(tenant_id,id))>0
			) totals
		) ltv ON true
		WHERE c.tenant_id = $1
		  AND ($2 = '' OR COALESCE(full_name, '') ILIKE '%' || $2 || '%' OR phone_e164 ILIKE '%' || $2 || '%' OR COALESCE(email, '') ILIKE '%' || $2 || '%')
		ORDER BY c.created_at DESC, c.id DESC
		LIMIT $3 OFFSET $4
	`, tenant.ID, query, limit, offset)
	if err != nil {
		app.log.Error("list customers", "error", err, "tenant", slug)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not load customers"})
		return
	}
	defer rows.Close()

	items := make([]customerResponse, 0)
	for rows.Next() {
		var customer customerResponse
		var customData []byte
		var lifetimeValue []byte
		if err := rows.Scan(&customer.ID, &customer.FullName, &customer.Phone, &customer.Email, &customer.TelegramID, &customer.Notes, &customData, &customer.CreatedAt, &customer.TripCount, &lifetimeValue); err != nil {
			app.log.Error("scan customer", "error", err)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not load customers"})
			return
		}
		customer.CustomData, err = decodeCustomData(customData)
		if err != nil {
			app.log.Error("decode customer custom data", "error", err)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not load customers"})
			return
		}
		customer.LifetimeValue, err = decodeCustomerLifetimeValue(lifetimeValue)
		if err != nil {
			app.log.Error("decode customer lifetime value", "error", err, "customer", customer.ID)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not load customers"})
			return
		}
		items = append(items, customer)
	}
	if err := rows.Err(); err != nil {
		app.log.Error("iterate customers", "error", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not load customers"})
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{"items": items, "total": total, "limit": limit, "offset": offset})
}

func (app *application) getCustomer(w http.ResponseWriter, r *http.Request) {
	slug := strings.ToLower(r.PathValue("slug"))
	customerID := strings.TrimSpace(r.PathValue("customerID"))
	tenant, ok := app.loadTenant(w, r, slug)
	if !ok {
		return
	}
	if customerID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "customer is required"})
		return
	}

	var customer customerResponse
	var customData []byte
	err := app.db.QueryRow(r.Context(), `
		SELECT id::text, COALESCE(full_name, ''), phone_e164, COALESCE(email, ''), telegram_id, COALESCE(notes, ''), custom_data, created_at
		FROM customers WHERE id = $1 AND tenant_id = $2
	`, customerID, tenant.ID).Scan(&customer.ID, &customer.FullName, &customer.Phone, &customer.Email, &customer.TelegramID, &customer.Notes, &customData, &customer.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "customer not found"})
		return
	}
	if err != nil {
		app.log.Error("load customer", "error", err, "tenant", slug, "customer", customerID)
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "customer is invalid"})
		return
	}
	customer.CustomData, err = decodeCustomData(customData)
	if err != nil {
		app.log.Error("decode customer custom data", "error", err, "tenant", slug, "customer", customerID)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not load customer"})
		return
	}

	if err := app.db.QueryRow(r.Context(), `
		SELECT COUNT(*) FILTER (WHERE status NOT IN ('cancelled', 'expired'))::bigint
		FROM bookings WHERE tenant_id = $1 AND customer_id = $2
	`, tenant.ID, customerID).Scan(&customer.TripCount); err != nil {
		app.log.Error("load customer trip count", "error", err, "tenant", slug, "customer", customerID)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not load customer"})
		return
	}
	var lifetimeValue []byte
	if err := app.db.QueryRow(r.Context(), `
		SELECT COALESCE(jsonb_agg(jsonb_build_object('currency', totals.currency, 'amountMinor', totals.amount_minor) ORDER BY totals.currency), '[]'::jsonb)
		FROM (
			SELECT currency, SUM(booking_received_minor(tenant_id,id))::bigint AS amount_minor
			FROM bookings
			WHERE tenant_id = $1 AND customer_id = $2 AND workflow_status_phase(tenant_id,'bookings',status) IN ('confirmed','completed')
			GROUP BY currency HAVING SUM(booking_received_minor(tenant_id,id))>0
		) totals
	`, tenant.ID, customerID).Scan(&lifetimeValue); err != nil {
		app.log.Error("load customer lifetime value", "error", err, "tenant", slug, "customer", customerID)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not load customer"})
		return
	}
	customer.LifetimeValue, err = decodeCustomerLifetimeValue(lifetimeValue)
	if err != nil {
		app.log.Error("decode customer lifetime value", "error", err, "tenant", slug, "customer", customerID)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not load customer"})
		return
	}

	rows, err := app.db.Query(r.Context(), `
		SELECT b.id::text, b.status::text, COALESCE(b.segment_origin,t.origin_name), COALESCE(b.segment_destination,t.destination_name), booking_departure_time(t,b), b.seats, b.price_minor, b.currency
		FROM bookings b
		JOIN trips t ON t.id = b.trip_id AND t.tenant_id = b.tenant_id
		WHERE b.tenant_id = $1 AND b.customer_id = $2
		ORDER BY t.starts_at DESC, b.created_at DESC
		LIMIT 100
	`, tenant.ID, customerID)
	if err != nil {
		app.log.Error("load customer booking history", "error", err, "tenant", slug, "customer", customerID)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not load customer"})
		return
	}
	defer rows.Close()
	history := make([]customerBookingHistoryResponse, 0)
	for rows.Next() {
		var booking customerBookingHistoryResponse
		if err := rows.Scan(&booking.ID, &booking.Status, &booking.Origin, &booking.Destination, &booking.StartsAt, &booking.Seats, &booking.PriceMinor, &booking.Currency); err != nil {
			app.log.Error("scan customer booking history", "error", err, "tenant", slug, "customer", customerID)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not load customer"})
			return
		}
		history = append(history, booking)
	}
	if err := rows.Err(); err != nil {
		app.log.Error("iterate customer booking history", "error", err, "tenant", slug, "customer", customerID)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not load customer"})
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{"item": customer, "bookingHistory": history})
}

func (app *application) exportCustomers(w http.ResponseWriter, r *http.Request) {
	slug := strings.ToLower(r.PathValue("slug"))
	if slug == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "tenant slug is required"})
		return
	}
	tenant, ok := app.loadTenant(w, r, slug)
	if !ok {
		return
	}

	fields, err := app.loadCustomerExportFields(r.Context(), tenant.ID)
	if err != nil {
		app.log.Error("load customer export fields", "error", err, "tenant", slug)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not prepare customer export"})
		return
	}
	records, err := app.loadCustomerExportRecords(r.Context(), tenant.ID)
	if err != nil {
		app.log.Error("load customer export records", "error", err, "tenant", slug)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not prepare customer export"})
		return
	}
	workbook, err := customerexport.XLSX(fields, records)
	if err != nil {
		app.log.Error("build customer export", "error", err, "tenant", slug)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not build customer export"})
		return
	}
	filename := fmt.Sprintf("%s-customers-%s.xlsx", slug, time.Now().UTC().Format("20060102"))
	w.Header().Set("Content-Type", "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", filename))
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	if _, err := w.Write(workbook); err != nil {
		app.log.Warn("write customer export", "error", err, "tenant", slug)
	}
}

func (app *application) loadCustomerExportFields(ctx context.Context, tenantID string) ([]customerexport.Field, error) {
	rows, err := app.db.Query(ctx, `
		SELECT field_key, label
		FROM custom_field_definitions
		WHERE tenant_id = $1 AND entity_type = 'customer'
		ORDER BY position, created_at
	`, tenantID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	fields := make([]customerexport.Field, 0)
	for rows.Next() {
		var field customerexport.Field
		if err := rows.Scan(&field.Key, &field.Label); err != nil {
			return nil, err
		}
		fields = append(fields, field)
	}
	return fields, rows.Err()
}

func (app *application) loadCustomerExportRecords(ctx context.Context, tenantID string) ([]customerexport.Record, error) {
	rows, err := app.db.Query(ctx, `
		SELECT COALESCE(full_name, ''), phone_e164, COALESCE(email, ''), COALESCE(telegram_id::text, ''), COALESCE(notes, ''), custom_data, created_at
		FROM customers
		WHERE tenant_id = $1
		ORDER BY created_at DESC, id DESC
	`, tenantID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	records := make([]customerexport.Record, 0)
	for rows.Next() {
		var record customerexport.Record
		var customData []byte
		if err := rows.Scan(&record.FullName, &record.Phone, &record.Email, &record.TelegramID, &record.Notes, &customData, &record.CreatedAt); err != nil {
			return nil, err
		}
		data, err := decodeCustomData(customData)
		if err != nil {
			return nil, fmt.Errorf("decode customer custom data: %w", err)
		}
		record.CustomData = data
		records = append(records, record)
	}
	return records, rows.Err()
}

type createCustomerRequest struct {
	FullName   string         `json:"fullName"`
	Phone      string         `json:"phone"`
	Email      string         `json:"email"`
	TelegramID *int64         `json:"telegramId"`
	Notes      string         `json:"notes"`
	CustomData map[string]any `json:"customData"`
}

func (app *application) createCustomer(w http.ResponseWriter, r *http.Request) {
	slug := strings.ToLower(r.PathValue("slug"))
	if slug == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "tenant slug is required"})
		return
	}
	tenant, ok := app.loadTenant(w, r, slug)
	if !ok {
		return
	}

	var input createCustomerRequest
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&input); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid customer payload"})
		return
	}
	input.FullName = strings.TrimSpace(input.FullName)
	input.Phone = normalizePhone(input.Phone)
	input.Email = strings.TrimSpace(strings.ToLower(input.Email))
	input.Notes = strings.TrimSpace(input.Notes)
	if input.Phone == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "phone must be a valid international number"})
		return
	}
	if len([]rune(input.FullName)) > 160 || len([]rune(input.Email)) > 320 || len([]rune(input.Notes)) > 4000 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "customer fields are too long"})
		return
	}
	if input.Email != "" {
		parsed, err := mail.ParseAddress(input.Email)
		if err != nil || parsed.Address != input.Email {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "email is invalid"})
			return
		}
	}
	customData, err := app.validateCustomData(r.Context(), tenant.ID, "customer", input.CustomData)
	if err != nil {
		app.log.Warn("invalid customer custom data", "error", err, "tenant", slug)
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	encodedCustomData, err := json.Marshal(customData)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "custom field data are invalid"})
		return
	}

	var customer customerResponse
	var responseCustomData []byte
	err = app.db.QueryRow(r.Context(), `
		INSERT INTO customers (tenant_id, full_name, phone_e164, email, telegram_id, notes, custom_data)
		VALUES ($1, NULLIF($2, ''), $3, NULLIF($4, ''), $5, NULLIF($6, ''), $7)
		RETURNING id::text, COALESCE(full_name, ''), phone_e164, COALESCE(email, ''), telegram_id, COALESCE(notes, ''), custom_data, created_at
	`, tenant.ID, input.FullName, input.Phone, input.Email, input.TelegramID, input.Notes, encodedCustomData).Scan(
		&customer.ID, &customer.FullName, &customer.Phone, &customer.Email, &customer.TelegramID, &customer.Notes, &responseCustomData, &customer.CreatedAt,
	)
	if err != nil {
		var pgError *pgconn.PgError
		if errors.As(err, &pgError) && pgError.Code == "23505" {
			writeJSON(w, http.StatusConflict, map[string]string{"error": "customer with this phone already exists"})
			return
		}
		app.log.Error("create customer", "error", err, "tenant", slug)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not create customer"})
		return
	}
	customer.CustomData, err = decodeCustomData(responseCustomData)
	if err != nil {
		app.log.Error("decode created customer custom data", "error", err, "tenant", slug)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not create customer"})
		return
	}

	writeJSON(w, http.StatusCreated, map[string]any{"item": customer})
}

func (app *application) updateCustomer(w http.ResponseWriter, r *http.Request) {
	slug := strings.ToLower(strings.TrimSpace(r.PathValue("slug")))
	customerID := strings.TrimSpace(r.PathValue("customerID"))
	tenant, ok := app.loadTenant(w, r, slug)
	if !ok {
		return
	}

	var input createCustomerRequest
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&input); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid customer payload"})
		return
	}
	input.FullName = strings.TrimSpace(input.FullName)
	input.Phone = normalizePhone(input.Phone)
	input.Email = strings.TrimSpace(strings.ToLower(input.Email))
	input.Notes = strings.TrimSpace(input.Notes)
	if input.Phone == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "phone must be a valid international number"})
		return
	}
	if len([]rune(input.FullName)) > 160 || len([]rune(input.Email)) > 320 || len([]rune(input.Notes)) > 4000 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "customer fields are too long"})
		return
	}
	if input.Email != "" {
		parsed, err := mail.ParseAddress(input.Email)
		if err != nil || parsed.Address != input.Email {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "email is invalid"})
			return
		}
	}
	customData, err := app.validateCustomData(r.Context(), tenant.ID, "customer", input.CustomData)
	if err != nil {
		app.log.Warn("invalid customer custom data", "error", err, "tenant", slug)
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	encodedCustomData, err := json.Marshal(customData)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "custom field data are invalid"})
		return
	}

	var customer customerResponse
	var responseCustomData []byte
	err = app.db.QueryRow(r.Context(), `
		UPDATE customers
		SET full_name = NULLIF($1, ''), phone_e164 = $2, email = NULLIF($3, ''), telegram_id = $4,
			notes = NULLIF($5, ''), custom_data = $6, updated_at = now()
		WHERE id = $7 AND tenant_id = $8
		RETURNING id::text, COALESCE(full_name, ''), phone_e164, COALESCE(email, ''), telegram_id, COALESCE(notes, ''), custom_data, created_at
	`, input.FullName, input.Phone, input.Email, input.TelegramID, input.Notes, encodedCustomData, customerID, tenant.ID).Scan(
		&customer.ID, &customer.FullName, &customer.Phone, &customer.Email, &customer.TelegramID, &customer.Notes, &responseCustomData, &customer.CreatedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "customer not found"})
		return
	}
	if err != nil {
		var pgError *pgconn.PgError
		if errors.As(err, &pgError) && pgError.Code == "23505" {
			writeJSON(w, http.StatusConflict, map[string]string{"error": "customer with this phone already exists"})
			return
		}
		app.log.Error("update customer", "error", err, "tenant", slug)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not update customer"})
		return
	}
	customer.CustomData, err = decodeCustomData(responseCustomData)
	if err != nil {
		app.log.Error("decode updated customer custom data", "error", err, "tenant", slug)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not update customer"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"item": customer})
}

type createBookingRequest struct {
	QuotedPriceMinor   *int64         `json:"quotedPriceMinor,omitempty"`
	Origin             string         `json:"origin"`
	Destination        string         `json:"destination"`
	TripID             string         `json:"tripId"`
	CustomerID         string         `json:"customerId"`
	Seats              int16          `json:"seats"`
	PassengerName      string         `json:"passengerName"`
	PassengerPhone     string         `json:"passengerPhone"`
	PassengerBirthDate string         `json:"passengerBirthDate"`
	CustomData         map[string]any `json:"customData"`
	RequestID          string         `json:"requestId"`
}

type bookingPassengerDetails struct {
	Name      string
	Phone     string
	BirthDate string
}

const maximumPassengerAgeYears = 125

func normalizeBookingPassengerDetails(name, phone, birthDate string, now time.Time) (bookingPassengerDetails, error) {
	name = strings.TrimSpace(name)
	phone = normalizePhone(phone)
	birthDate = strings.TrimSpace(birthDate)
	if name == "" || len([]rune(name)) > 160 || phone == "" {
		return bookingPassengerDetails{}, errors.New("passenger name and international phone are required")
	}
	parsedBirthDate, err := time.Parse("2006-01-02", birthDate)
	if err != nil {
		return bookingPassengerDetails{}, errors.New("passenger birth date must use YYYY-MM-DD")
	}
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	if parsedBirthDate.After(today) || parsedBirthDate.Before(today.AddDate(-maximumPassengerAgeYears, 0, 0)) {
		return bookingPassengerDetails{}, errors.New("passenger birth date is invalid")
	}
	return bookingPassengerDetails{
		Name:      name,
		Phone:     phone,
		BirthDate: parsedBirthDate.Format("2006-01-02"),
	}, nil
}

type bookingResponse struct {
	ID                   string         `json:"id"`
	TripID               string         `json:"tripId"`
	CustomerID           string         `json:"customerId"`
	Seats                int16          `json:"seats"`
	Status               string         `json:"status"`
	PriceMinor           int64          `json:"priceMinor"`
	Currency             string         `json:"currency"`
	PaymentHoldExpiresAt *time.Time     `json:"paymentHoldExpiresAt,omitempty"`
	CustomData           map[string]any `json:"customData,omitempty"`
	RequestID            string         `json:"requestId,omitempty"`
}

type bookingListItem struct {
	ID                   string         `json:"id"`
	Status               string         `json:"status"`
	Seats                int16          `json:"seats"`
	PriceMinor           int64          `json:"priceMinor"`
	Currency             string         `json:"currency"`
	Source               string         `json:"source"`
	CreatedAt            time.Time      `json:"createdAt"`
	CustomerName         string         `json:"customerName"`
	CustomerPhone        string         `json:"customerPhone"`
	TripID               string         `json:"tripId"`
	TripStatus           string         `json:"tripStatus"`
	Origin               string         `json:"origin"`
	Destination          string         `json:"destination"`
	StartsAt             time.Time      `json:"startsAt"`
	Capacity             int16          `json:"capacity"`
	AvailableSeats       int            `json:"availableSeats"`
	PaymentID            string         `json:"paymentId,omitempty"`
	PaymentStatus        string         `json:"paymentStatus,omitempty"`
	PaymentMethod        string         `json:"paymentMethod,omitempty"`
	PaymentHoldExpiresAt *time.Time     `json:"paymentHoldExpiresAt,omitempty"`
	CustomData           map[string]any `json:"customData,omitempty"`
	RequestID            string         `json:"requestId,omitempty"`
}

type updateBookingRequest struct {
	Status string `json:"status"`
}

type individualTransferRequestListItem struct {
	ID                   string     `json:"id"`
	CustomerID           string     `json:"customerId"`
	TelegramID           *int64     `json:"telegramId,omitempty"`
	Status               string     `json:"status"`
	Origin               string     `json:"origin"`
	Destination          string     `json:"destination"`
	RequestedDepartureAt time.Time  `json:"requestedDepartureAt"`
	PassengerName        string     `json:"passengerName"`
	PassengerPhone       string     `json:"passengerPhone"`
	PassengerBirthDate   *time.Time `json:"passengerBirthDate"`
	Seats                int16      `json:"seats"`
	Comment              string     `json:"comment,omitempty"`
	OperatorNote         string     `json:"operatorNote,omitempty"`
	CreatedAt            time.Time  `json:"createdAt"`
	UpdatedAt            time.Time  `json:"updatedAt"`
	BookingID            *string    `json:"bookingId,omitempty"`
}

type updateIndividualTransferRequestRequest struct {
	Status       string `json:"status"`
	OperatorNote string `json:"operatorNote"`
}

func validIndividualTransferRequestStatus(status string) bool {
	return status == "new" || status == "in_progress" || status == "awaiting_trip" || status == "booking_created" || status == "closed" || status == "cancelled"
}

func canTransitionIndividualTransferRequest(current, next string) bool {
	if current == next {
		return true
	}
	return (current == "new" && (next == "in_progress" || next == "cancelled")) ||
		(current == "in_progress" && (next == "awaiting_trip" || next == "closed" || next == "cancelled")) ||
		(current == "awaiting_trip" && (next == "in_progress" || next == "closed" || next == "cancelled"))
}

func (app *application) listIndividualTransferRequests(w http.ResponseWriter, r *http.Request) {
	slug := strings.ToLower(strings.TrimSpace(r.PathValue("slug")))
	tenant, ok := app.loadTenant(w, r, slug)
	if !ok {
		return
	}
	status := strings.TrimSpace(r.URL.Query().Get("status"))
	if status != "" {
		_, exists, err := app.workflowStatus(r.Context(), tenant.ID, "requests", status)
		if err != nil {
			app.publicFailure(w, err)
			return
		}
		if !exists {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "transfer request status is invalid"})
			return
		}
	}
	query := strings.TrimSpace(r.URL.Query().Get("q"))
	if len([]rune(query)) > 120 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "search query is too long"})
		return
	}
	limit := 100
	if rawLimit := strings.TrimSpace(r.URL.Query().Get("limit")); rawLimit != "" {
		parsed, err := strconv.Atoi(rawLimit)
		if err != nil || parsed < 1 || parsed > 200 {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "limit must be between 1 and 200"})
			return
		}
		limit = parsed
	}
	rows, err := app.db.Query(r.Context(), `
		SELECT request.id::text, request.customer_id::text, request.telegram_id, request.status, request.origin_name, request.destination_name,
			request.requested_departure_at, request.passenger_name, request.passenger_phone_e164, request.passenger_birth_date,
			request.seats, COALESCE(request.comment, ''), COALESCE(request.operator_note, ''), request.created_at, request.updated_at, request.booking_id::text, count(*) OVER()
		FROM individual_transfer_requests request
		LEFT JOIN workflow_statuses workflow ON workflow.tenant_id=request.tenant_id AND workflow.entity_type='requests' AND workflow.key=request.status
		WHERE request.tenant_id = $1
		  AND ($2 = '' OR request.status = $2)
		  AND ($3 = '' OR origin_name ILIKE '%' || $3 || '%' OR destination_name ILIKE '%' || $3 || '%' OR passenger_name ILIKE '%' || $3 || '%' OR passenger_phone_e164 ILIKE '%' || $3 || '%')
		ORDER BY COALESCE(workflow.position,1000), requested_departure_at ASC, request.created_at DESC
		LIMIT $4
	`, tenant.ID, status, query, limit)
	if err != nil {
		app.log.Error("list individual transfer requests", "error", err, "tenant", slug)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not load individual transfer requests"})
		return
	}
	defer rows.Close()
	items := make([]individualTransferRequestListItem, 0)
	total := 0
	for rows.Next() {
		var item individualTransferRequestListItem
		if err := rows.Scan(&item.ID, &item.CustomerID, &item.TelegramID, &item.Status, &item.Origin, &item.Destination, &item.RequestedDepartureAt, &item.PassengerName, &item.PassengerPhone, &item.PassengerBirthDate, &item.Seats, &item.Comment, &item.OperatorNote, &item.CreatedAt, &item.UpdatedAt, &item.BookingID, &total); err != nil {
			app.log.Error("scan individual transfer request", "error", err, "tenant", slug)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not load individual transfer requests"})
			return
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		app.log.Error("iterate individual transfer requests", "error", err, "tenant", slug)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not load individual transfer requests"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items, "total": total, "timezone": tenant.Timezone})
}

func (app *application) updateIndividualTransferRequest(w http.ResponseWriter, r *http.Request) {
	slug := strings.ToLower(strings.TrimSpace(r.PathValue("slug")))
	requestID := strings.TrimSpace(r.PathValue("requestID"))
	if requestID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "transfer request is required"})
		return
	}
	tenant, ok := app.loadTenant(w, r, slug)
	if !ok {
		return
	}
	var input updateIndividualTransferRequestRequest
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&input); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "transfer request payload is invalid"})
		return
	}
	input.Status = strings.TrimSpace(input.Status)
	input.OperatorNote = strings.TrimSpace(input.OperatorNote)
	if !routeStatusKeyPattern.MatchString(input.Status) || len([]rune(input.OperatorNote)) > 2000 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "transfer request update is invalid"})
		return
	}
	tx, err := app.db.Begin(r.Context())
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not update transfer request"})
		return
	}
	defer tx.Rollback(r.Context())
	var currentStatus string
	if err := tx.QueryRow(r.Context(), `SELECT status FROM individual_transfer_requests WHERE id = $1 AND tenant_id = $2 FOR UPDATE`, requestID, tenant.ID).Scan(&currentStatus); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "transfer request not found"})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "transfer request id is invalid"})
		return
	}
	currentMeta, currentExists, err := app.workflowStatus(r.Context(), tenant.ID, "requests", currentStatus)
	if err != nil {
		app.publicFailure(w, err)
		return
	}
	nextMeta, nextExists, err := app.workflowStatus(r.Context(), tenant.ID, "requests", input.Status)
	if err != nil {
		app.publicFailure(w, err)
		return
	}
	if !currentExists || !nextExists {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "transfer request status does not exist"})
		return
	}
	if currentMeta.Terminal && currentStatus != input.Status {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "a completed transfer request cannot be reopened"})
		return
	}
	if currentMeta.Phase != nextMeta.Phase && !canTransitionIndividualTransferRequest(currentMeta.Phase, nextMeta.Phase) {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "transfer request status cannot be changed this way"})
		return
	}
	statusChanged := currentStatus != input.Status
	var item individualTransferRequestListItem
	err = tx.QueryRow(r.Context(), `
		UPDATE individual_transfer_requests
		SET status = $1, operator_note = NULLIF($2, ''),
			processed_at = CASE WHEN $5 THEN now() ELSE processed_at END,
			updated_at = now()
		WHERE id = $3 AND tenant_id = $4
		RETURNING id::text, customer_id::text, telegram_id, status, origin_name, destination_name,
			requested_departure_at, passenger_name, passenger_phone_e164, passenger_birth_date,
			seats, COALESCE(comment, ''), COALESCE(operator_note, ''), created_at, updated_at, booking_id::text
	`, input.Status, input.OperatorNote, requestID, tenant.ID, nextMeta.Terminal).Scan(&item.ID, &item.CustomerID, &item.TelegramID, &item.Status, &item.Origin, &item.Destination, &item.RequestedDepartureAt, &item.PassengerName, &item.PassengerPhone, &item.PassengerBirthDate, &item.Seats, &item.Comment, &item.OperatorNote, &item.CreatedAt, &item.UpdatedAt, &item.BookingID)
	if err != nil {
		app.log.Error("update individual transfer request", "error", err, "tenant", slug)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not update transfer request"})
		return
	}
	if statusChanged && item.TelegramID != nil {
		payload, err := json.Marshal(telegramoutbox.IndividualTransferRequestPayload{
			Status:               item.Status,
			Origin:               item.Origin,
			Destination:          item.Destination,
			RequestedDepartureAt: item.RequestedDepartureAt,
		})
		if err != nil {
			app.log.Error("encode individual transfer request notification", "error", err, "tenant", slug)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not update transfer request"})
			return
		}
		if _, err := tx.Exec(r.Context(), `
			INSERT INTO telegram_notification_outbox (tenant_id, chat_id, kind, payload)
			VALUES ($1, $2, $3, $4::jsonb)
		`, tenant.ID, *item.TelegramID, telegramoutbox.KindIndividualTransferRequest, payload); err != nil {
			app.log.Error("queue individual transfer request notification", "error", err, "tenant", slug)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not update transfer request"})
			return
		}
	}
	if err := tx.Commit(r.Context()); err != nil {
		app.log.Error("commit individual transfer request", "error", err, "tenant", slug)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not update transfer request"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"item": item})
}

func (app *application) listBookings(w http.ResponseWriter, r *http.Request) {
	slug := strings.ToLower(strings.TrimSpace(r.PathValue("slug")))
	tenant, ok := app.loadTenant(w, r, slug)
	if !ok {
		return
	}
	status := strings.TrimSpace(r.URL.Query().Get("status"))
	if status != "" && status != "pending" && status != "awaiting_payment" && status != "cash_on_boarding" && status != "confirmed" && status != "cancelled" && status != "completed" && status != "expired" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "booking status is invalid"})
		return
	}
	query := strings.TrimSpace(r.URL.Query().Get("q"))
	if len([]rune(query)) > 120 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "search query is too long"})
		return
	}
	day := strings.TrimSpace(r.URL.Query().Get("date"))
	if day != "" {
		if _, err := time.Parse("2006-01-02", day); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "date must use YYYY-MM-DD"})
			return
		}
	}
	source := strings.TrimSpace(r.URL.Query().Get("source"))
	if source != "" && source != "telegram" && source != "dispatcher" && source != "import" && source != "web" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "booking source is invalid"})
		return
	}
	tripStatus := strings.TrimSpace(r.URL.Query().Get("trip_status"))
	if tripStatus != "" && tripStatus != "draft" && tripStatus != "new" && tripStatus != "assigned" && tripStatus != "in_progress" && tripStatus != "completed" && tripStatus != "cancelled" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "trip status is invalid"})
		return
	}
	paymentMethod := strings.TrimSpace(r.URL.Query().Get("payment_method"))
	if paymentMethod != "" && paymentMethod != "cash_on_boarding" && paymentMethod != "cash" && paymentMethod != "bank_transfer" && paymentMethod != "none" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "payment method is invalid"})
		return
	}
	offset := boundedQueryInt(r, "offset", 0, 0, 100_000)
	limit := 100
	if rawLimit := strings.TrimSpace(r.URL.Query().Get("limit")); rawLimit != "" {
		parsed, err := strconv.Atoi(rawLimit)
		if err != nil || parsed < 1 || parsed > 200 {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "limit must be between 1 and 200"})
			return
		}
		limit = parsed
	}
	if _, err := app.db.Exec(r.Context(), `WITH expired AS (UPDATE bookings SET status='expired',updated_at=now() WHERE tenant_id=$1 AND status='awaiting_payment' AND payment_hold_expires_at<=now() RETURNING id) INSERT INTO activity_events(tenant_id,actor_kind,action,entity_type,entity_id,details) SELECT $1,'system','booking.holds.expired','bookings',id::text,jsonb_build_object('changes',jsonb_build_array(jsonb_build_object('field','status','before','awaiting_payment','after','expired'))) FROM expired`, tenant.ID); err != nil {
		app.log.Error("expire booking holds", "error", err, "tenant", slug)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not load bookings"})
		return
	}
	rows, err := app.db.Query(r.Context(), `
		SELECT b.id::text, b.status::text, b.seats, b.price_minor, b.currency, b.source, b.created_at, b.custom_data,
			COALESCE(c.full_name, ''), c.phone_e164,
			t.id::text, t.status::text, COALESCE(b.segment_origin,t.origin_name), COALESCE(b.segment_destination,t.destination_name), booking_departure_time(t,b), t.capacity,
			GREATEST(t.capacity - trip_occupied_seats(t,COALESCE(b.segment_from,0),b.segment_to,true),0),
			COALESCE(payment.id::text, ''), CASE WHEN ci.cash_minor>0 THEN CASE WHEN ci.cash_minor>=b.price_minor THEN 'paid' ELSE 'partial' END ELSE COALESCE(payment.status::text,'') END, COALESCE(payment.payment_method,CASE WHEN ci.cash_minor>0 OR b.status='cash_on_boarding' THEN 'cash_on_boarding' ELSE '' END), b.payment_hold_expires_at,
			COALESCE(request.id::text, ''), count(*) OVER()
		FROM bookings b
		JOIN customers c ON c.id = b.customer_id
		JOIN trips t ON t.id = b.trip_id
		LEFT JOIN driver_booking_checkins ci ON ci.booking_id=b.id AND ci.tenant_id=b.tenant_id
 LEFT JOIN individual_transfer_requests request ON request.booking_id = b.id AND request.tenant_id = b.tenant_id
		LEFT JOIN LATERAL (
			SELECT id, status, payment_method FROM payments
			WHERE booking_id = b.id ORDER BY created_at DESC LIMIT 1
		) payment ON true
		WHERE b.tenant_id = $1
		  AND ($2 = '' OR b.status::text = $2)
		  AND ($3 = '' OR b.id::text ILIKE '%' || $3 || '%' OR COALESCE(c.full_name, '') ILIKE '%' || $3 || '%' OR c.phone_e164 ILIKE '%' || $3 || '%' OR COALESCE(b.segment_origin,t.origin_name) ILIKE '%' || $3 || '%' OR COALESCE(b.segment_destination,t.destination_name) ILIKE '%' || $3 || '%'
		    OR COALESCE(b.custom_data->>'passenger_name','') ILIKE '%' || $3 || '%' OR COALESCE(b.custom_data->>'passenger_phone','') ILIKE '%' || $3 || '%'
		    OR EXISTS (SELECT 1 FROM jsonb_array_elements(CASE WHEN jsonb_typeof(b.custom_data->'passengers')='array' THEN b.custom_data->'passengers' ELSE '[]'::jsonb END) person WHERE concat_ws(' ',person->>'firstName',person->>'lastName') ILIKE '%' || $3 || '%'))
		  AND ($4 = '' OR (booking_departure_time(t,b) AT TIME ZONE $5)::date = $4::date)
		  AND ($6 = '' OR b.source = $6)
		  AND ($7 = '' OR t.status::text = $7)
		  AND ($8 = ''
		    OR ($8 IN ('cash','cash_on_boarding') AND (ci.cash_minor>0 OR b.status = 'cash_on_boarding' OR COALESCE(b.custom_data->>'payment_method', '') = 'cash_on_boarding'))
		    OR ($8 = 'none' AND COALESCE(ci.cash_minor,0)=0 AND b.status<>'cash_on_boarding' AND COALESCE(b.custom_data->>'payment_method', payment.payment_method, '') = '')
		    OR COALESCE(b.custom_data->>'payment_method', payment.payment_method, '') = $8)
		ORDER BY t.starts_at DESC, b.created_at DESC, b.id DESC
		LIMIT $9 OFFSET $10
	`, tenant.ID, status, query, day, tenant.Timezone, source, tripStatus, paymentMethod, limit, offset)
	if err != nil {
		app.log.Error("list bookings", "error", err, "tenant", slug)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not load bookings"})
		return
	}
	defer rows.Close()
	items := make([]bookingListItem, 0)
	var total int
	for rows.Next() {
		var item bookingListItem
		var customData []byte
		if err := rows.Scan(&item.ID, &item.Status, &item.Seats, &item.PriceMinor, &item.Currency, &item.Source, &item.CreatedAt, &customData, &item.CustomerName, &item.CustomerPhone, &item.TripID, &item.TripStatus, &item.Origin, &item.Destination, &item.StartsAt, &item.Capacity, &item.AvailableSeats, &item.PaymentID, &item.PaymentStatus, &item.PaymentMethod, &item.PaymentHoldExpiresAt, &item.RequestID, &total); err != nil {
			app.log.Error("scan booking", "error", err, "tenant", slug)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not load bookings"})
			return
		}
		item.CustomData, err = decodeCustomData(customData)
		if err != nil {
			app.log.Error("decode booking custom data", "error", err, "tenant", slug)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not load bookings"})
			return
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		app.log.Error("iterate bookings", "error", err, "tenant", slug)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not load bookings"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items, "timezone": tenant.Timezone, "total": total})
}

func (app *application) createBooking(w http.ResponseWriter, r *http.Request) {
	slug := strings.ToLower(r.PathValue("slug"))
	tenant, ok := app.loadTenant(w, r, slug)
	if !ok {
		return
	}
	var input createBookingRequest
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&input); err != nil || strings.TrimSpace(input.TripID) == "" || strings.TrimSpace(input.CustomerID) == "" || input.Seats < 1 || input.Seats > 20 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "trip, customer and seats are required"})
		return
	}
	passenger, err := normalizeBookingPassengerDetails(input.PassengerName, input.PassengerPhone, input.PassengerBirthDate, time.Now().UTC())
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	customData, err := app.validateCustomData(r.Context(), tenant.ID, "booking", input.CustomData)
	if err != nil {
		app.log.Warn("invalid booking custom data", "error", err, "tenant", slug)
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	customData["passenger_name"] = passenger.Name
	customData["passenger_phone"] = passenger.Phone
	customData["passenger_birth_date"] = passenger.BirthDate
	encodedCustomData, err := json.Marshal(customData)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "custom field data are invalid"})
		return
	}
	tx, err := app.db.Begin(r.Context())
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not create booking"})
		return
	}
	defer tx.Rollback(r.Context())
	input.RequestID = strings.TrimSpace(input.RequestID)
	var capacity int16
	var status string
	var priceMinor int64
	var pricingMode string
	var currency string
	err = tx.QueryRow(r.Context(), `SELECT capacity, status::text, price_minor, currency, pricing_mode FROM trips WHERE id=$1 AND tenant_id=$2 FOR UPDATE`, input.TripID, tenant.ID).Scan(&capacity, &status, &priceMinor, &currency, &pricingMode)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "trip not found"})
		} else {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "trip id is invalid"})
		}
		return
	}
	tripMeta, tripStatusExists, statusErr := app.workflowStatus(r.Context(), tenant.ID, "trips", status)
	if statusErr != nil {
		app.publicFailure(w, statusErr)
		return
	}
	if !tripStatusExists || !canCreateBookingForTripStatus(tripMeta.Phase) {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "booking is unavailable for this trip"})
		return
	}
	var customerExists bool
	if err := tx.QueryRow(r.Context(), `SELECT EXISTS(SELECT 1 FROM customers WHERE id=$1 AND tenant_id=$2)`, input.CustomerID, tenant.ID).Scan(&customerExists); err != nil || !customerExists {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "customer is unavailable"})
		return
	}
	if input.RequestID != "" {
		var requestCustomerID, requestStatus string
		var existingBookingID *string
		err := tx.QueryRow(r.Context(), `
			SELECT customer_id::text, status, booking_id::text
			FROM individual_transfer_requests
			WHERE id=$1 AND tenant_id=$2
			FOR UPDATE
		`, input.RequestID, tenant.ID).Scan(&requestCustomerID, &requestStatus, &existingBookingID)
		if errors.Is(err, pgx.ErrNoRows) {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "transfer request not found"})
			return
		}
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "transfer request id is invalid"})
			return
		}
		if requestCustomerID != input.CustomerID {
			writeJSON(w, http.StatusConflict, map[string]string{"error": "booking customer must match transfer request customer"})
			return
		}
		if existingBookingID != nil || requestStatus == "booking_created" {
			writeJSON(w, http.StatusConflict, map[string]string{"error": "transfer request already has a booking"})
			return
		}
		if requestStatus != "new" && requestStatus != "in_progress" && requestStatus != "awaiting_trip" {
			writeJSON(w, http.StatusConflict, map[string]string{"error": "transfer request cannot be converted to a booking"})
			return
		}
	}
	var duplicateBooking bool
	if err := tx.QueryRow(r.Context(), `
		SELECT EXISTS(
			SELECT 1 FROM bookings
			WHERE tenant_id=$1 AND trip_id=$2 AND customer_id=$3
			  AND (workflow_status_phase(tenant_id,'bookings',status) IN ('pending','confirmed')
			    OR (workflow_status_phase(tenant_id,'bookings',status)='awaiting_payment' AND payment_hold_expires_at>now()))
		)
	`, tenant.ID, input.TripID, input.CustomerID).Scan(&duplicateBooking); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not create booking"})
		return
	}
	if duplicateBooking {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "customer already has an active booking for this trip"})
		return
	}
	if input.RequestID != "" && (input.Origin != "" || input.Destination != "") {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "Для заявки на индивидуальный трансфер выберите весь маршрут."})
		return
	}
	segment, err := bookingrules.FindSegment(r.Context(), tx, tenant.ID, input.TripID, input.Origin, input.Destination)
	if errors.Is(err, pgx.ErrNoRows) {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "Участок больше не продаётся. Обновите список рейсов."})
		return
	}
	if err != nil {
		app.publicFailure(w, err)
		return
	}
	priceMinor = segment.Price
	if input.QuotedPriceMinor != nil && *input.QuotedPriceMinor != priceMinor {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "Цена участка изменилась. Выберите рейс заново."})
		return
	}
	if segment.Occupied+int(input.Seats) > int(capacity) {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "not enough available seats"})
		return
	}
	bookingPrice, ok := priceForBooking(priceMinor, input.Seats, pricingMode)
	if !ok {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "booking price is too large"})
		return
	}
	var booking bookingResponse
	var responseCustomData []byte
	err = tx.QueryRow(r.Context(), `INSERT INTO bookings (tenant_id,trip_id,customer_id,status,seats,price_minor,currency,source,custom_data,segment_from,segment_to,segment_origin,segment_destination,segment_pickup,segment_dropoff) VALUES ($1,$2,$3,'cash_on_boarding',$4,$5,$6,'dispatcher',$7,$8,$9,$10,$11,$12,$13) RETURNING id::text,trip_id::text,customer_id::text,seats,status::text,price_minor,currency,custom_data`, tenant.ID, input.TripID, input.CustomerID, input.Seats, bookingPrice, currency, encodedCustomData, segment.From, segment.To, segment.Origin, segment.Destination, segment.Pickup, segment.Dropoff).Scan(&booking.ID, &booking.TripID, &booking.CustomerID, &booking.Seats, &booking.Status, &booking.PriceMinor, &booking.Currency, &responseCustomData)
	if err != nil {
		var pgError *pgconn.PgError
		if errors.As(err, &pgError) && pgError.Code == "23505" && pgError.ConstraintName == "bookings_one_active_per_customer_trip_idx" {
			writeJSON(w, http.StatusConflict, map[string]string{"error": "customer already has an active booking for this trip"})
			return
		}
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not create booking"})
		return
	}
	if input.RequestID != "" {
		if _, err := tx.Exec(r.Context(), `
			UPDATE individual_transfer_requests
			SET booking_id=$1, status='booking_created', processed_at=now(), updated_at=now()
			WHERE id=$2 AND tenant_id=$3
		`, booking.ID, input.RequestID, tenant.ID); err != nil {
			app.log.Error("link booking to transfer request", "error", err, "tenant", slug)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not link booking to transfer request"})
			return
		}
		booking.RequestID = input.RequestID
	}
	if err := tx.Commit(r.Context()); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not create booking"})
		return
	}
	booking.CustomData, err = decodeCustomData(responseCustomData)
	if err != nil {
		app.log.Error("decode created booking custom data", "error", err, "tenant", slug)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not create booking"})
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"item": booking, "availableSeats": int(capacity) - segment.Occupied - int(input.Seats)})
}

func canCreateBookingForTripStatus(status string) bool {
	return status == "new" || status == "planned" || status == "assigned"
}

func (app *application) updateBooking(w http.ResponseWriter, r *http.Request) {
	slug := strings.ToLower(strings.TrimSpace(r.PathValue("slug")))
	bookingID := strings.TrimSpace(r.PathValue("bookingID"))
	if bookingID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "booking is required"})
		return
	}
	tenant, ok := app.loadTenant(w, r, slug)
	if !ok {
		return
	}
	var input updateBookingRequest
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&input); err != nil || !routeStatusKeyPattern.MatchString(strings.TrimSpace(input.Status)) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "booking status is invalid"})
		return
	}
	input.Status = strings.TrimSpace(input.Status)
	tx, err := app.db.Begin(r.Context())
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not update booking"})
		return
	}
	defer tx.Rollback(r.Context())
	var currentStatus, tripStatus, tripID string
	var capacity int16
	err = tx.QueryRow(r.Context(), `
		SELECT b.status::text, t.status::text, t.id::text, t.capacity
		FROM bookings b JOIN trips t ON t.id = b.trip_id
		WHERE b.id = $1 AND b.tenant_id = $2
		FOR UPDATE OF b, t
	`, bookingID, tenant.ID).Scan(&currentStatus, &tripStatus, &tripID, &capacity)
	if errors.Is(err, pgx.ErrNoRows) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "booking not found"})
		return
	}
	if err != nil {
		var pgError *pgconn.PgError
		if errors.As(err, &pgError) && pgError.Code == "22P02" {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "booking id is invalid"})
		} else {
			app.log.Error("load booking", "error", err, "tenant", slug)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not update booking"})
		}
		return
	}
	currentMeta, currentExists, err := app.workflowStatus(r.Context(), tenant.ID, "bookings", currentStatus)
	if err != nil {
		app.publicFailure(w, err)
		return
	}
	nextMeta, nextExists, err := app.workflowStatus(r.Context(), tenant.ID, "bookings", input.Status)
	if err != nil {
		app.publicFailure(w, err)
		return
	}
	if !currentExists || !nextExists {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "booking status does not exist"})
		return
	}
	if currentMeta.Terminal && currentStatus != input.Status {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "a completed booking status cannot be changed"})
		return
	}
	if currentStatus == input.Status {
		writeJSON(w, http.StatusOK, map[string]any{"item": bookingResponse{ID: bookingID, Status: currentStatus}})
		return
	}
	if nextMeta.Phase != "cancelled" {
		var booking bookingResponse
		err = tx.QueryRow(r.Context(), `
			UPDATE bookings SET status=$1, updated_at=now()
			WHERE id=$2 AND tenant_id=$3
			RETURNING id::text,trip_id::text,customer_id::text,seats,status::text,price_minor,currency
		`, input.Status, bookingID, tenant.ID).Scan(&booking.ID, &booking.TripID, &booking.CustomerID, &booking.Seats, &booking.Status, &booking.PriceMinor, &booking.Currency)
		if err != nil {
			app.publicFailure(w, err)
			return
		}
		if err := tx.Commit(r.Context()); err != nil {
			app.publicFailure(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"item": booking})
		return
	}
	if currentMeta.Phase == "cancelled" {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "booking is already cancelled"})
		return
	}
	tripMeta, tripExists, err := app.workflowStatus(r.Context(), tenant.ID, "trips", tripStatus)
	if err != nil {
		app.publicFailure(w, err)
		return
	}
	if currentMeta.Phase == "completed" || (tripExists && (tripMeta.Phase == "in_progress" || tripMeta.Phase == "completed")) {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "booking cannot be cancelled after the trip has started"})
		return
	}
	if _, err := tx.Exec(r.Context(), `
		UPDATE payments SET status = 'cancelled', updated_at = now()
		WHERE booking_id = $1 AND tenant_id = $2 AND status IN ('pending', 'authorized')
	`, bookingID, tenant.ID); err != nil {
		app.log.Error("cancel pending booking payments", "error", err, "tenant", slug)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not update booking"})
		return
	}
	var booking bookingResponse
	err = tx.QueryRow(r.Context(), `
		UPDATE bookings SET status = $3, payment_hold_expires_at = NULL, updated_at = now()
		WHERE id = $1 AND tenant_id = $2
		RETURNING id::text, trip_id::text, customer_id::text, seats, status::text, price_minor, currency
	`, bookingID, tenant.ID, input.Status).Scan(&booking.ID, &booking.TripID, &booking.CustomerID, &booking.Seats, &booking.Status, &booking.PriceMinor, &booking.Currency)
	if err != nil {
		app.log.Error("cancel booking", "error", err, "tenant", slug)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not update booking"})
		return
	}
	var occupied int
	if err := tx.QueryRow(r.Context(), `SELECT trip_occupied_seats(t,COALESCE(b.segment_from,0),b.segment_to) FROM trips t JOIN bookings b ON b.trip_id=t.id AND b.tenant_id=t.tenant_id WHERE b.id=$1 AND t.tenant_id=$2`, bookingID, tenant.ID).Scan(&occupied); err != nil {
		app.log.Error("count booking seats", "error", err, "tenant", slug)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not update booking"})
		return
	}
	if err := tx.Commit(r.Context()); err != nil {
		app.log.Error("commit cancelled booking", "error", err, "tenant", slug)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not update booking"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"item": booking, "availableSeats": int(capacity) - occupied})
}

func (app *application) confirmBookingPayment(w http.ResponseWriter, r *http.Request) {
	slug := strings.ToLower(strings.TrimSpace(r.PathValue("slug")))
	bookingID := strings.TrimSpace(r.PathValue("bookingID"))
	if bookingID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "booking is required"})
		return
	}
	tenant, ok := app.loadTenant(w, r, slug)
	if !ok {
		return
	}
	tx, err := app.db.Begin(r.Context())
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not confirm payment"})
		return
	}
	defer tx.Rollback(r.Context())
	if _, err := tx.Exec(r.Context(), `
		UPDATE bookings SET status = 'expired', updated_at = now()
		WHERE id = $1 AND tenant_id = $2 AND status = 'awaiting_payment' AND payment_hold_expires_at <= now()
	`, bookingID, tenant.ID); err != nil {
		app.log.Error("expire booking payment hold", "error", err, "tenant", slug)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not confirm payment"})
		return
	}
	var status string
	var expiresAt *time.Time
	if err := tx.QueryRow(r.Context(), `SELECT status::text,payment_hold_expires_at FROM bookings WHERE id = $1 AND tenant_id = $2 FOR UPDATE`, bookingID, tenant.ID).Scan(&status, &expiresAt); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "booking not found"})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "booking id is invalid"})
		return
	}
	if status != "awaiting_payment" || expiresAt == nil || !expiresAt.After(time.Now()) {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "only an active bank-transfer hold can be confirmed"})
		return
	}
	var paymentID string
	err = tx.QueryRow(r.Context(), `
		UPDATE payments
		SET status = 'paid', paid_at = now(), updated_at = now()
		WHERE booking_id = $1 AND tenant_id = $2 AND provider = 'internal'
		  AND status = 'pending' AND payment_method = 'bank_transfer'
		RETURNING id::text
	`, bookingID, tenant.ID).Scan(&paymentID)
	if errors.Is(err, pgx.ErrNoRows) {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "a pending bank transfer was not found for this booking"})
		return
	}
	if err != nil {
		app.log.Error("mark booking payment paid", "error", err, "tenant", slug)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not confirm payment"})
		return
	}
	var booking bookingResponse
	err = tx.QueryRow(r.Context(), `
		UPDATE bookings SET status = 'confirmed', payment_hold_expires_at = NULL, updated_at = now()
		WHERE id = $1 AND tenant_id = $2
		RETURNING id::text, trip_id::text, customer_id::text, seats, status::text, price_minor, currency, payment_hold_expires_at
	`, bookingID, tenant.ID).Scan(&booking.ID, &booking.TripID, &booking.CustomerID, &booking.Seats, &booking.Status, &booking.PriceMinor, &booking.Currency, &booking.PaymentHoldExpiresAt)
	if err != nil {
		app.log.Error("confirm booking", "error", err, "tenant", slug)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not confirm payment"})
		return
	}
	if err := tx.Commit(r.Context()); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not confirm payment"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"item": booking, "paymentId": paymentID})
}

type gpsPointRequest struct {
	ClientPointID  string     `json:"clientPointId"`
	MembershipID   string     `json:"membershipId"`
	VehicleID      string     `json:"vehicleId"`
	TripID         string     `json:"tripId"`
	Latitude       float64    `json:"latitude"`
	Longitude      float64    `json:"longitude"`
	AccuracyMeters *float64   `json:"accuracyMeters"`
	RecordedAt     *time.Time `json:"recordedAt"`
}

func (app *application) recordGPSPoint(w http.ResponseWriter, r *http.Request) {
	slug := strings.ToLower(r.PathValue("slug"))
	tenant, ok := app.loadTenant(w, r, slug)
	if !ok {
		return
	}
	var input gpsPointRequest
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&input); err != nil || !validGPSPoint(input, time.Now()) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "vehicle and valid coordinates are required"})
		return
	}
	tx, err := app.db.Begin(r.Context())
	if err != nil {
		app.publicFailure(w, err)
		return
	}
	defer tx.Rollback(r.Context())
	if _, err = tx.Exec(r.Context(), `SELECT id FROM tenants WHERE id=$1 FOR UPDATE`, tenant.ID); err != nil {
		app.publicFailure(w, err)
		return
	}
	actor, _ := identityFromContext(r.Context())
	if input.MembershipID != "" && input.MembershipID != actor.MembershipID {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "GPS membership no longer matches the session"})
		return
	}
	var vehicleExists bool
	if err := tx.QueryRow(r.Context(), `SELECT EXISTS(SELECT 1 FROM vehicles WHERE id=$1 AND tenant_id=$2 AND is_active)`, input.VehicleID, tenant.ID).Scan(&vehicleExists); err != nil {
		app.log.Error("check GPS vehicle", "error", err)
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "could not check GPS vehicle; retry later"})
		return
	}
	if !vehicleExists {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "vehicle is unavailable"})
		return
	}
	if input.TripID == "" && !crewCompanyManager(actor) {
		writeJSON(w, 400, map[string]string{"error": "Выберите назначенный рейс для передачи GPS."})
		return
	}
	if input.TripID != "" {
		allowed, e := tripCrewCan(r.Context(), tx, tenant.ID, input.TripID, actor.MembershipID, "gps")
		if e != nil {
			app.publicFailure(w, e)
			return
		}
		if !allowed {
			writeJSON(w, 403, map[string]string{"error": "GPS передаёт назначенный ответственный участник команды."})
			return
		}
		var exists bool
		if e = tx.QueryRow(r.Context(), `SELECT EXISTS(SELECT 1 FROM trips WHERE tenant_id=$1 AND id=$2 AND vehicle_id=$3 AND workflow_status_phase(tenant_id,'trips',status) IN ('planned','assigned','in_progress'))`, tenant.ID, input.TripID, input.VehicleID).Scan(&exists); e != nil {
			app.publicFailure(w, e)
			return
		}
		if !exists {
			writeJSON(w, 409, map[string]string{"error": "Рейс завершён или автомобиль изменён. Обновите список рейсов."})
			return
		}
	}
	recordedAt := time.Now().UTC()
	if input.RecordedAt != nil {
		recordedAt = input.RecordedAt.UTC()
		if recordedAt.After(time.Now().Add(5 * time.Minute)) {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "recorded time cannot be in the future"})
			return
		}
	}
	var id int64
	err = tx.QueryRow(r.Context(), `
		INSERT INTO gps_points (tenant_id,vehicle_id,trip_id,recorded_at,latitude,longitude,accuracy_meters,client_point_id,membership_id)
		VALUES ($1,$2,NULLIF($3,'')::uuid,$4,$5,$6,$7,NULLIF($8,'')::uuid,NULLIF($9,'')::uuid)
		ON CONFLICT (tenant_id, client_point_id) WHERE client_point_id IS NOT NULL
		DO UPDATE SET client_point_id = EXCLUDED.client_point_id
		WHERE gps_points.vehicle_id = EXCLUDED.vehicle_id
		  AND gps_points.trip_id IS NOT DISTINCT FROM EXCLUDED.trip_id
		  AND gps_points.membership_id IS NOT DISTINCT FROM EXCLUDED.membership_id
		  AND gps_points.recorded_at = EXCLUDED.recorded_at
		  AND gps_points.latitude = EXCLUDED.latitude AND gps_points.longitude = EXCLUDED.longitude
		  AND gps_points.accuracy_meters IS NOT DISTINCT FROM EXCLUDED.accuracy_meters
		RETURNING id
	`, tenant.ID, input.VehicleID, input.TripID, recordedAt, input.Latitude, input.Longitude, input.AccuracyMeters, input.ClientPointID, actor.MembershipID).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "GPS point identifier was already used for different data"})
		return
	}
	if err != nil {
		app.log.Error("record gps", "error", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not record location"})
		return
	}
	if err = tx.Commit(r.Context()); err != nil {
		app.publicFailure(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"id": id, "recordedAt": recordedAt})
}

type brandingResponse struct {
	CompanyName        string  `json:"companyName"`
	LogoURL            *string `json:"logoUrl,omitempty"`
	PrimaryColor       string  `json:"primaryColor"`
	DefaultTheme       string  `json:"defaultTheme"`
	DispatcherContact  string  `json:"dispatcherContact"`
	SubscriptionStatus string  `json:"subscriptionStatus"`
}

func (app *application) getBranding(w http.ResponseWriter, r *http.Request) {
	slug := strings.ToLower(r.PathValue("slug"))
	tenant, ok := app.loadTenant(w, r, slug)
	if !ok {
		return
	}
	response := brandingResponse{CompanyName: tenant.Name, SubscriptionStatus: tenant.SubscriptionStatus}
	err := app.db.QueryRow(r.Context(), `
		SELECT logo_url, primary_color, default_theme, dispatcher_contact
		FROM tenant_branding WHERE tenant_id = $1
	`, tenant.ID).Scan(&response.LogoURL, &response.PrimaryColor, &response.DefaultTheme, &response.DispatcherContact)
	if errors.Is(err, pgx.ErrNoRows) {
		response.PrimaryColor, response.DefaultTheme = "#E9B74D", "dark"
	} else if err != nil {
		app.log.Error("load branding", "error", err, "tenant", slug)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not load branding"})
		return
	}
	writeJSON(w, http.StatusOK, response)
}

type updateBrandingRequest struct {
	LogoURL           *string `json:"logoUrl"`
	PrimaryColor      string  `json:"primaryColor"`
	DefaultTheme      string  `json:"defaultTheme"`
	DispatcherContact string  `json:"dispatcherContact"`
}

func (app *application) updateBranding(w http.ResponseWriter, r *http.Request) {
	slug := strings.ToLower(r.PathValue("slug"))
	tenant, ok := app.loadTenant(w, r, slug)
	if !ok {
		return
	}
	var input updateBrandingRequest
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&input); err != nil || !isHexColor(input.PrimaryColor) || (input.DefaultTheme != "light" && input.DefaultTheme != "dark" && input.DefaultTheme != "system") {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "valid primary color and default theme are required"})
		return
	}
	if input.LogoURL != nil {
		value := strings.TrimSpace(*input.LogoURL)
		if value == "" {
			input.LogoURL = nil
		} else if !validBrandLogo(value) {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "logo must be a PNG/JPG upload, HTTPS URL or local path"})
			return
		} else {
			input.LogoURL = &value
		}
	}
	input.DispatcherContact = strings.TrimSpace(input.DispatcherContact)
	if len([]rune(input.DispatcherContact)) > 160 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "dispatcher contact is too long"})
		return
	}
	response := brandingResponse{CompanyName: tenant.Name, SubscriptionStatus: tenant.SubscriptionStatus}
	err := app.db.QueryRow(r.Context(), `
		INSERT INTO tenant_branding (tenant_id, logo_url, primary_color, default_theme, dispatcher_contact)
		VALUES ($1, $2, $3, $4, $5)
		ON CONFLICT (tenant_id) DO UPDATE SET logo_url = EXCLUDED.logo_url, primary_color = EXCLUDED.primary_color, default_theme = EXCLUDED.default_theme, dispatcher_contact = EXCLUDED.dispatcher_contact, updated_at = now()
		RETURNING logo_url, primary_color, default_theme, dispatcher_contact
	`, tenant.ID, input.LogoURL, strings.ToUpper(input.PrimaryColor), input.DefaultTheme, input.DispatcherContact).Scan(&response.LogoURL, &response.PrimaryColor, &response.DefaultTheme, &response.DispatcherContact)
	if err != nil {
		app.log.Error("update branding", "error", err, "tenant", slug)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not update branding"})
		return
	}
	writeJSON(w, http.StatusOK, response)
}

func isHexColor(value string) bool {
	if len(value) != 7 || value[0] != '#' {
		return false
	}
	for _, character := range value[1:] {
		if !((character >= '0' && character <= '9') || (character >= 'a' && character <= 'f') || (character >= 'A' && character <= 'F')) {
			return false
		}
	}
	return true
}

type paymentConfigResponse struct {
	Provider     string `json:"provider"`
	MerchantName string `json:"merchantName"`
	IBAN         string `json:"iban"`
	EDRPOU       string `json:"edrpou"`
	BankName     string `json:"bankName"`
	BankMFO      string `json:"bankMfo"`
	BankEDRPOU   string `json:"bankEdrpou"`
	LogoURL      string `json:"logoUrl"`
	IsEnabled    bool   `json:"isEnabled"`
}

type updatePaymentConfigRequest struct {
	MerchantName string `json:"merchantName"`
	IBAN         string `json:"iban"`
	EDRPOU       string `json:"edrpou"`
	BankName     string `json:"bankName"`
	BankMFO      string `json:"bankMfo"`
	BankEDRPOU   string `json:"bankEdrpou"`
	LogoURL      string `json:"logoUrl"`
	IsEnabled    bool   `json:"isEnabled"`
}

func validatePaymentConfigInput(input *updatePaymentConfigRequest) error {
	input.MerchantName = strings.TrimSpace(input.MerchantName)
	input.IBAN = strings.ToUpper(strings.ReplaceAll(strings.TrimSpace(input.IBAN), " ", ""))
	input.EDRPOU = strings.TrimSpace(input.EDRPOU)
	input.BankName = strings.TrimSpace(input.BankName)
	input.BankMFO = strings.TrimSpace(input.BankMFO)
	input.BankEDRPOU = strings.TrimSpace(input.BankEDRPOU)
	input.LogoURL = strings.TrimSpace(input.LogoURL)
	if ((input.IsEnabled || input.MerchantName != "") && len([]rune(input.MerchantName)) < 2) || len([]rune(input.MerchantName)) > 160 {
		return errors.New("Укажите имя получателя: от 2 до 160 символов.")
	}
	if (input.IsEnabled || input.IBAN != "") && !ibanpayment.ValidUAIBAN(input.IBAN) {
		return errors.New("Укажите корректный украинский IBAN.")
	}
	if (input.IsEnabled || input.EDRPOU != "") && !regexp.MustCompile(`^[0-9]{8,10}$`).MatchString(input.EDRPOU) {
		return errors.New("ЕГРПОУ / ИНН должен содержать от 8 до 10 цифр.")
	}
	if ((input.IsEnabled || input.BankName != "") && len([]rune(input.BankName)) < 2) || len([]rune(input.BankName)) > 120 {
		return errors.New("Укажите название банка: от 2 до 120 символов.")
	}
	if input.BankMFO != "" && !regexp.MustCompile(`^[0-9]{6}$`).MatchString(input.BankMFO) {
		return errors.New("bank MFO must contain 6 digits")
	}
	if input.BankEDRPOU != "" && !regexp.MustCompile(`^[0-9]{8,10}$`).MatchString(input.BankEDRPOU) {
		return errors.New("bank EDRPOU must contain 8 to 10 digits")
	}
	if input.LogoURL != "" && !validBrandLogo(input.LogoURL) {
		return errors.New("logo must be a PNG/JPG upload, HTTPS URL or local path")
	}
	return nil
}

func (app *application) getPaymentConfig(w http.ResponseWriter, r *http.Request) {
	slug := strings.ToLower(strings.TrimSpace(r.PathValue("slug")))
	tenant, ok := app.loadTenant(w, r, slug)
	if !ok {
		return
	}
	response := paymentConfigResponse{Provider: "internal"}
	err := app.db.QueryRow(r.Context(), `
		SELECT provider, merchant_name, iban, edrpou, bank_name, bank_mfo, bank_edrpou, COALESCE(logo_url, ''), is_enabled
		FROM tenant_payment_configs WHERE tenant_id = $1
	`, tenant.ID).Scan(&response.Provider, &response.MerchantName, &response.IBAN, &response.EDRPOU, &response.BankName, &response.BankMFO, &response.BankEDRPOU, &response.LogoURL, &response.IsEnabled)
	if errors.Is(err, pgx.ErrNoRows) {
		writeJSON(w, http.StatusOK, response)
		return
	}
	if err != nil {
		app.log.Error("load payment config", "error", err, "tenant", slug)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not load payment settings"})
		return
	}
	writeJSON(w, http.StatusOK, response)
}

func (app *application) updatePaymentConfig(w http.ResponseWriter, r *http.Request) {
	slug := strings.ToLower(strings.TrimSpace(r.PathValue("slug")))
	tenant, ok := app.loadTenant(w, r, slug)
	if !ok {
		return
	}
	var input updatePaymentConfigRequest
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&input); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid payment settings payload"})
		return
	}
	if err := validatePaymentConfigInput(&input); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	response := paymentConfigResponse{Provider: "internal"}
	err := app.db.QueryRow(r.Context(), `
		INSERT INTO tenant_payment_configs (tenant_id, provider, merchant_name, iban, edrpou, bank_name, bank_mfo, bank_edrpou, logo_url, is_enabled)
		VALUES ($1, 'internal', $2, $3, $4, $5, $6, $7, NULLIF($8, ''), $9)
		ON CONFLICT (tenant_id) DO UPDATE SET
			provider = 'internal', merchant_name = EXCLUDED.merchant_name, iban = EXCLUDED.iban, edrpou = EXCLUDED.edrpou,
			bank_name = EXCLUDED.bank_name, bank_mfo=EXCLUDED.bank_mfo, bank_edrpou=EXCLUDED.bank_edrpou,
			logo_url = EXCLUDED.logo_url, is_enabled = EXCLUDED.is_enabled, updated_at = now()
		RETURNING provider, merchant_name, iban, edrpou, bank_name, bank_mfo, bank_edrpou, COALESCE(logo_url, ''), is_enabled
	`, tenant.ID, input.MerchantName, input.IBAN, input.EDRPOU, input.BankName, input.BankMFO, input.BankEDRPOU, input.LogoURL, input.IsEnabled).Scan(&response.Provider, &response.MerchantName, &response.IBAN, &response.EDRPOU, &response.BankName, &response.BankMFO, &response.BankEDRPOU, &response.LogoURL, &response.IsEnabled)
	if err != nil {
		app.log.Error("update payment config", "error", err, "tenant", slug)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not save payment settings"})
		return
	}
	writeJSON(w, http.StatusOK, response)
}

type integrationSecretsResponse struct {
	MonobankHealth        integrationHealth `json:"monobankHealth"`
	TelegramHealth        integrationHealth `json:"telegramHealth"`
	MonobankConfigured    bool              `json:"monobankConfigured"`
	TelegramBotConfigured bool              `json:"telegramBotConfigured"`
	MonobankPreview       string            `json:"monobankPreview,omitempty"`
	TelegramBotPreview    string            `json:"telegramBotPreview,omitempty"`
	MonobankLastAttemptAt *time.Time        `json:"monobankLastAttemptAt,omitempty"`
	MonobankLastSuccessAt *time.Time        `json:"monobankLastSuccessAt,omitempty"`
	MonobankLastError     string            `json:"monobankLastError,omitempty"`
}

type updateIntegrationSecretsRequest struct {
	MonobankToken    *string `json:"monobankToken"`
	TelegramBotToken *string `json:"telegramBotToken"`
	ClearMonobank    bool    `json:"clearMonobank"`
	ClearTelegramBot bool    `json:"clearTelegramBot"`
}

func (app *application) getIntegrationSecrets(w http.ResponseWriter, r *http.Request) {
	tenant, ok := app.loadTenant(w, r, strings.ToLower(strings.TrimSpace(r.PathValue("slug"))))
	if !ok {
		return
	}
	w.Header().Set("Cache-Control", "private, no-store")
	var mono, telegram string
	var response integrationSecretsResponse
	err := app.db.QueryRow(r.Context(), `
		SELECT COALESCE(secret.monobank_token,''), COALESCE(secret.telegram_bot_token,''),
			state.last_attempt_at,state.last_success_at,COALESCE(state.last_error,'')
		FROM tenant_integration_secrets secret
		LEFT JOIN payment_reconciliation_state state ON state.tenant_id=secret.tenant_id
		WHERE secret.tenant_id=$1
	`, tenant.ID).Scan(&mono, &telegram, &response.MonobankLastAttemptAt, &response.MonobankLastSuccessAt, &response.MonobankLastError)
	if errors.Is(err, pgx.ErrNoRows) {
		writeJSON(w, http.StatusOK, response)
		return
	}
	if err != nil {
		app.publicFailure(w, err)
		return
	}
	response.MonobankHealth = app.loadIntegrationHealth(r.Context(), tenant.ID, "monobank", mono)
	response.TelegramHealth = app.loadIntegrationHealth(r.Context(), tenant.ID, "telegram", telegram)
	response.MonobankConfigured = mono != ""
	response.TelegramBotConfigured = telegram != ""
	response.MonobankPreview = maskedIntegrationSecret(mono)
	response.TelegramBotPreview = maskedIntegrationSecret(telegram)
	writeJSON(w, http.StatusOK, response)
}

func (app *application) updateIntegrationSecrets(w http.ResponseWriter, r *http.Request) {
	tenant, ok := app.loadTenant(w, r, strings.ToLower(strings.TrimSpace(r.PathValue("slug"))))
	if !ok {
		return
	}
	var input updateIntegrationSecretsRequest
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&input); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid integration settings payload"})
		return
	}
	trimSecret := func(value *string) *string {
		if value == nil {
			return nil
		}
		trimmed := strings.TrimSpace(*value)
		return &trimmed
	}
	input.MonobankToken = trimSecret(input.MonobankToken)
	input.TelegramBotToken = trimSecret(input.TelegramBotToken)
	if input.MonobankToken != nil && (*input.MonobankToken == "" || len(*input.MonobankToken) > 1000) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "monobank token is invalid"})
		return
	}
	if input.TelegramBotToken != nil && (*input.TelegramBotToken == "" || len(*input.TelegramBotToken) > 1000 || !regexp.MustCompile(`^[0-9]+:[A-Za-z0-9_-]+$`).MatchString(*input.TelegramBotToken)) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "Telegram bot token is invalid"})
		return
	}
	var response integrationSecretsResponse
	err := app.db.QueryRow(r.Context(), `
		INSERT INTO tenant_integration_secrets(tenant_id,monobank_token,telegram_bot_token)
		VALUES($1,CASE WHEN $4 THEN NULL ELSE $2 END,CASE WHEN $5 THEN NULL ELSE $3 END)
		ON CONFLICT(tenant_id) DO UPDATE SET
			monobank_token=CASE WHEN $4 THEN NULL WHEN $2 IS NOT NULL THEN $2 ELSE tenant_integration_secrets.monobank_token END,
			telegram_bot_token=CASE WHEN $5 THEN NULL WHEN $3 IS NOT NULL THEN $3 ELSE tenant_integration_secrets.telegram_bot_token END,
			updated_at=now()
		RETURNING COALESCE(monobank_token,'')<>'', COALESCE(telegram_bot_token,'')<>''
	`, tenant.ID, input.MonobankToken, input.TelegramBotToken, input.ClearMonobank, input.ClearTelegramBot).Scan(&response.MonobankConfigured, &response.TelegramBotConfigured)
	if err != nil {
		app.publicFailure(w, err)
		return
	}
	app.getIntegrationSecrets(w, r)
}

type financeSummaryResponse struct {
	From                     string                   `json:"from"`
	To                       string                   `json:"to"`
	Timezone                 string                   `json:"timezone"`
	Currency                 string                   `json:"currency"`
	ConfirmedRevenueMinor    int64                    `json:"confirmedRevenueMinor"`
	PendingRevenueMinor      int64                    `json:"pendingRevenueMinor"`
	ConfirmedBookings        int                      `json:"confirmedBookings"`
	CashCollectedMinor       int64                    `json:"cashCollectedMinor"`
	CashHandedInMinor        int64                    `json:"cashHandedInMinor"`
	DriverCashBalanceMinor   int64                    `json:"driverCashBalanceMinor"`
	OperationalExpensesMinor int64                    `json:"operationalExpensesMinor"`
	NetProfitMinor           int64                    `json:"netProfitMinor"`
	Currencies               []financeCurrencySummary `json:"currencies"`
	DriverCashBalances       []driverCashBalance      `json:"driverCashBalances"`
	ConversionComplete       bool                     `json:"conversionComplete"`
	MissingExchangeRates     []string                 `json:"missingExchangeRates"`
}

type financeCurrencySummary struct {
	Currency                 string `json:"currency"`
	ConfirmedRevenueMinor    int64  `json:"confirmedRevenueMinor"`
	PendingRevenueMinor      int64  `json:"pendingRevenueMinor"`
	ConfirmedBookings        int    `json:"confirmedBookings"`
	CashCollectedMinor       int64  `json:"cashCollectedMinor"`
	CashHandedInMinor        int64  `json:"cashHandedInMinor"`
	DriverCashBalanceMinor   int64  `json:"driverCashBalanceMinor"`
	OperationalExpensesMinor int64  `json:"operationalExpensesMinor"`
	NetProfitMinor           int64  `json:"netProfitMinor"`
}

type driverCashBalance struct {
	DriverID     string `json:"driverId"`
	DriverName   string `json:"driverName"`
	Currency     string `json:"currency"`
	BalanceMinor int64  `json:"balanceMinor"`
}

func convertFinanceMinor(value int64, rate string) (int64, bool) {
	parsedRate, ok := new(big.Rat).SetString(strings.TrimSpace(rate))
	if !ok || parsedRate.Sign() <= 0 {
		return 0, false
	}
	numerator := new(big.Int).Mul(big.NewInt(value), parsedRate.Num())
	denominator := parsedRate.Denom()
	quotient, remainder := new(big.Int), new(big.Int)
	quotient.QuoRem(numerator, denominator, remainder)
	doubledRemainder := new(big.Int).Lsh(new(big.Int).Abs(remainder), 1)
	if doubledRemainder.Cmp(denominator) >= 0 {
		if numerator.Sign() >= 0 {
			quotient.Add(quotient, big.NewInt(1))
		} else {
			quotient.Sub(quotient, big.NewInt(1))
		}
	}
	if !quotient.IsInt64() {
		return 0, false
	}
	return quotient.Int64(), true
}

func (app *application) financeSummary(w http.ResponseWriter, r *http.Request) {
	slug := strings.ToLower(r.PathValue("slug"))
	tenant, ok := app.loadTenant(w, r, slug)
	if !ok {
		return
	}
	location, err := time.LoadLocation(tenant.Timezone)
	if err != nil {
		app.log.Error("load finance timezone", "error", err, "tenant", slug)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not load finance summary"})
		return
	}
	from, to, ok := financeRange(w, r, location)
	if !ok {
		return
	}
	response := financeSummaryResponse{
		From:                 from.Format("2006-01-02"),
		To:                   to.AddDate(0, 0, -1).Format("2006-01-02"),
		Timezone:             tenant.Timezone,
		Currency:             tenant.BaseCurrency,
		DriverCashBalances:   make([]driverCashBalance, 0),
		ConversionComplete:   true,
		MissingExchangeRates: make([]string, 0),
	}
	rates := map[string]string{tenant.BaseCurrency: "1"}
	rateRows, err := app.db.Query(r.Context(), `SELECT currency,rate_to_base::text FROM tenant_exchange_rates WHERE tenant_id=$1`, tenant.ID)
	if err != nil {
		app.log.Error("load exchange rates", "error", err, "tenant", slug)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not load finance summary"})
		return
	}
	for rateRows.Next() {
		var currency string
		var rate string
		if err = rateRows.Scan(&currency, &rate); err != nil {
			rateRows.Close()
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not load finance summary"})
			return
		}
		rates[currency] = rate
	}
	if err = rateRows.Err(); err != nil {
		rateRows.Close()
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not load finance summary"})
		return
	}
	rateRows.Close()
	rows, err := app.db.Query(r.Context(), `
		WITH currencies AS (
			SELECT $4::text AS currency
			UNION
			SELECT currency FROM payments
			WHERE tenant_id=$1 AND ((paid_at >= $2 AND paid_at < $3) OR (workflow_status_phase(tenant_id,'payments',status)='refunded' AND updated_at >= $2 AND updated_at < $3))
			UNION
			SELECT currency FROM bookings WHERE tenant_id=$1 AND created_at >= $2 AND created_at < $3
			UNION
			SELECT currency FROM company_cash_receipts WHERE tenant_id=$1
 UNION
 SELECT currency FROM driver_cash_ledger WHERE tenant_id = $1
			UNION
			SELECT currency FROM operational_expenses WHERE tenant_id = $1 AND occurred_at >= $2 AND occurred_at < $3
		), payment_totals AS (
			SELECT currency,
				COALESCE(SUM(
					CASE WHEN paid_at >= $2 AND paid_at < $3 AND workflow_status_phase(tenant_id,'payments',status) IN ('paid','refunded') THEN amount_minor ELSE 0 END
					- CASE WHEN workflow_status_phase(tenant_id,'payments',status)='refunded' AND updated_at >= $2 AND updated_at < $3 THEN amount_minor ELSE 0 END
				),0) AS bank_revenue_minor,
				COUNT(DISTINCT booking_id) FILTER (WHERE paid_at >= $2 AND paid_at < $3 AND workflow_status_phase(tenant_id,'payments',status)='paid') AS paid_bookings
			FROM payments WHERE tenant_id=$1
			GROUP BY currency
		), pending_totals AS (
			SELECT booking.currency, COALESCE(SUM(GREATEST(booking.price_minor-COALESCE(checkin.cash_minor,0),0)),0) AS pending_revenue_minor
			FROM bookings booking LEFT JOIN driver_booking_checkins checkin ON checkin.booking_id=booking.id AND checkin.tenant_id=booking.tenant_id
			WHERE booking.tenant_id=$1 AND booking.created_at >= $2 AND booking.created_at < $3
			  AND (workflow_status_phase(booking.tenant_id,'bookings',booking.status) IN ('pending','confirmed')
			    OR (workflow_status_phase(booking.tenant_id,'bookings',booking.status)='awaiting_payment' AND booking.payment_hold_expires_at>now()))
			  AND NOT EXISTS (SELECT 1 FROM payments payment WHERE payment.booking_id=booking.id AND workflow_status_phase(payment.tenant_id,'payments',payment.status) IN ('paid','refunded'))
			  AND (checkin.id IS NOT NULL OR NOT EXISTS (SELECT 1 FROM driver_cash_ledger ledger WHERE ledger.tenant_id=booking.tenant_id AND ledger.trip_id=booking.trip_id AND ledger.kind='cash_collected' AND ledger.source_key IS NULL))
			GROUP BY booking.currency
		), cash_booking_counts AS (
			SELECT ledger.currency, COUNT(DISTINCT booking.id) AS paid_bookings
			FROM driver_cash_ledger ledger
			JOIN bookings booking ON booking.tenant_id=ledger.tenant_id AND booking.trip_id=ledger.trip_id
			WHERE ledger.tenant_id=$1 AND ledger.kind='cash_collected' AND ledger.occurred_at >= $2 AND ledger.occurred_at < $3
			  AND workflow_status_phase(booking.tenant_id,'bookings',booking.status) IN ('confirmed','completed')
			  AND NOT EXISTS (SELECT 1 FROM payments payment WHERE payment.booking_id=booking.id AND payment.payment_method='bank_transfer')
 AND (EXISTS(SELECT 1 FROM driver_booking_checkins ci WHERE ci.booking_id=booking.id AND ci.cash_minor>=booking.price_minor) OR ledger.source_key IS NULL)
			GROUP BY ledger.currency
		), cash_period AS (
			SELECT currency,
				COALESCE(SUM(amount_minor) FILTER (WHERE kind = 'cash_collected'), 0) AS cash_collected_minor,
				COALESCE(SUM(amount_minor) FILTER (WHERE kind = 'collection'), 0) AS cash_handed_in_minor
			FROM driver_cash_ledger
			WHERE tenant_id = $1 AND occurred_at >= $2 AND occurred_at < $3
			GROUP BY currency
		), cash_balances AS (
			SELECT currency, COALESCE(SUM(CASE WHEN kind='cash_collected' THEN amount_minor ELSE -amount_minor END),0) AS balance_minor
			FROM driver_cash_ledger WHERE tenant_id=$1 GROUP BY currency
		), expense_totals AS (
			SELECT currency, COALESCE(SUM(amount_minor), 0) AS operational_expenses_minor
			FROM operational_expenses
			WHERE tenant_id = $1 AND occurred_at >= $2 AND occurred_at < $3
			GROUP BY currency
		)
		SELECT c.currency,
			COALESCE(payment.bank_revenue_minor,0)+COALESCE(cash.cash_collected_minor,0)+coalesce((SELECT sum(amount_minor) FROM company_cash_receipts receipt WHERE receipt.tenant_id=$1 AND receipt.currency=c.currency AND receipt.kind='income' AND receipt.occurred_at>=$2 AND receipt.occurred_at<$3),0), COALESCE(pending.pending_revenue_minor,0),
			COALESCE(payment.paid_bookings,0)+COALESCE(cash_bookings.paid_bookings,0),
			COALESCE(cash.cash_collected_minor, 0), COALESCE(cash.cash_handed_in_minor, 0),
			COALESCE(balance.balance_minor,0), COALESCE(exp.operational_expenses_minor, 0)
		FROM currencies c
		LEFT JOIN payment_totals payment ON payment.currency=c.currency
		LEFT JOIN pending_totals pending ON pending.currency=c.currency
		LEFT JOIN cash_booking_counts cash_bookings ON cash_bookings.currency=c.currency
		LEFT JOIN cash_period cash ON cash.currency = c.currency
		LEFT JOIN cash_balances balance ON balance.currency=c.currency
		LEFT JOIN expense_totals exp ON exp.currency = c.currency
		ORDER BY c.currency
	`, tenant.ID, from, to, tenant.BaseCurrency)
	if err != nil {
		app.log.Error("load finance summary", "error", err, "tenant", slug)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not load finance summary"})
		return
	}
	defer rows.Close()
	for rows.Next() {
		var item financeCurrencySummary
		if err := rows.Scan(&item.Currency, &item.ConfirmedRevenueMinor, &item.PendingRevenueMinor, &item.ConfirmedBookings, &item.CashCollectedMinor, &item.CashHandedInMinor, &item.DriverCashBalanceMinor, &item.OperationalExpensesMinor); err != nil {
			app.log.Error("scan finance summary", "error", err, "tenant", slug)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not load finance summary"})
			return
		}
		item.NetProfitMinor = item.ConfirmedRevenueMinor - item.OperationalExpensesMinor
		response.Currencies = append(response.Currencies, item)
		response.ConfirmedBookings += item.ConfirmedBookings
		rate, exists := rates[item.Currency]
		if !exists {
			response.ConversionComplete = false
			response.MissingExchangeRates = append(response.MissingExchangeRates, item.Currency)
			continue
		}
		converted := make([]int64, 7)
		values := []int64{item.ConfirmedRevenueMinor, item.PendingRevenueMinor, item.CashCollectedMinor, item.CashHandedInMinor, item.DriverCashBalanceMinor, item.OperationalExpensesMinor, item.NetProfitMinor}
		validRate := true
		for index, value := range values {
			converted[index], validRate = convertFinanceMinor(value, rate)
			if !validRate {
				break
			}
		}
		if !validRate {
			response.ConversionComplete = false
			response.MissingExchangeRates = append(response.MissingExchangeRates, item.Currency)
			continue
		}
		response.ConfirmedRevenueMinor += converted[0]
		response.PendingRevenueMinor += converted[1]
		response.CashCollectedMinor += converted[2]
		response.CashHandedInMinor += converted[3]
		response.DriverCashBalanceMinor += converted[4]
		response.OperationalExpensesMinor += converted[5]
		response.NetProfitMinor += converted[6]
	}
	if err := rows.Err(); err != nil {
		app.log.Error("iterate finance summary", "error", err, "tenant", slug)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not load finance summary"})
		return
	}
	balanceRows, err := app.db.Query(r.Context(), `
		SELECT driver.id::text, driver.full_name, ledger.currency,
			SUM(CASE WHEN ledger.kind = 'cash_collected' THEN ledger.amount_minor ELSE -ledger.amount_minor END)::bigint
		FROM driver_cash_ledger ledger
		JOIN drivers driver ON driver.id = ledger.driver_id
		WHERE ledger.tenant_id = $1
		GROUP BY driver.id, driver.full_name, ledger.currency
		HAVING SUM(CASE WHEN ledger.kind = 'cash_collected' THEN ledger.amount_minor ELSE -ledger.amount_minor END) <> 0
		ORDER BY driver.full_name, ledger.currency
	`, tenant.ID)
	if err != nil {
		app.log.Error("load driver cash balances", "error", err, "tenant", slug)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not load finance summary"})
		return
	}
	defer balanceRows.Close()
	for balanceRows.Next() {
		var item driverCashBalance
		if err := balanceRows.Scan(&item.DriverID, &item.DriverName, &item.Currency, &item.BalanceMinor); err != nil {
			app.log.Error("scan driver cash balance", "error", err, "tenant", slug)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not load finance summary"})
			return
		}
		response.DriverCashBalances = append(response.DriverCashBalances, item)
	}
	if err := balanceRows.Err(); err != nil {
		app.log.Error("iterate driver cash balances", "error", err, "tenant", slug)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not load finance summary"})
		return
	}
	writeJSON(w, http.StatusOK, response)
}

type recordDriverCashRequest struct {
	DriverID    string `json:"driverId"`
	TripID      string `json:"tripId"`
	AmountMinor int64  `json:"amountMinor"`
	Kind        string `json:"kind"`
	Currency    string `json:"currency"`
}

type driverCashSummaryItem struct {
	TripID         string `json:"tripId"`
	AmountMinor    int64  `json:"amountMinor"`
	Currency       string `json:"currency"`
	CollectedMinor int64  `json:"collectedMinor"`
}

type confirmDriverCashReceivedRequest struct {
	TripID string `json:"tripId"`
}

func (app *application) driverCashSummary(w http.ResponseWriter, r *http.Request) {
	slug := strings.ToLower(r.PathValue("slug"))
	tenant, ok := app.loadTenant(w, r, slug)
	if !ok {
		return
	}
	actor, authenticated := identityFromContext(r.Context())
	if !authenticated {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "authentication is required"})
		return
	}
	driverID, err := app.activeDriverID(r.Context(), tenant.ID, actor.MembershipID)
	if errors.Is(err, pgx.ErrNoRows) {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "Доступ к рейсам водителя ещё не настроен."})
		return
	}
	if err != nil {
		app.log.Error("load driver cash summary", "error", err, "tenant", slug)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not load driver cash summary"})
		return
	}

	var item driverCashSummaryItem
	err = app.db.QueryRow(r.Context(), `
		SELECT t.id::text, t.currency,
			COALESCE((
				SELECT SUM(price_minor) FROM bookings b
				WHERE b.tenant_id = t.tenant_id AND b.trip_id = t.id
				  AND workflow_status_phase(b.tenant_id,'bookings',b.status) = 'confirmed'
 AND NOT EXISTS(SELECT 1 FROM driver_booking_checkins ci WHERE ci.booking_id=b.id AND ci.cash_minor=0 AND (SELECT count(*) FROM jsonb_each_text(ci.boarding) item WHERE item.value='absent')=b.seats)
				  AND NOT EXISTS (
					SELECT 1 FROM payments payment
					WHERE payment.tenant_id=b.tenant_id AND payment.booking_id=b.id AND payment.payment_method='bank_transfer'
				  )
			), 0),
			COALESCE((
				SELECT SUM(amount_minor) FROM driver_cash_ledger ledger
				WHERE ledger.tenant_id = t.tenant_id AND ledger.trip_id = t.id AND ledger.kind = 'cash_collected'
			), 0)
		FROM trips t
		WHERE t.tenant_id = $1 AND t.driver_id = $2
		  AND workflow_status_phase(t.tenant_id,'trips',t.status) = 'in_progress'
		ORDER BY t.starts_at DESC
		LIMIT 1
	`, tenant.ID, driverID).Scan(&item.TripID, &item.Currency, &item.AmountMinor, &item.CollectedMinor)
	if errors.Is(err, pgx.ErrNoRows) {
		writeJSON(w, http.StatusOK, map[string]any{"item": nil})
		return
	}
	if err != nil {
		app.log.Error("query driver cash summary", "error", err, "tenant", slug)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not load driver cash summary"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"item": item})
}

func (app *application) confirmDriverCashReceived(w http.ResponseWriter, r *http.Request) {
	slug := strings.ToLower(r.PathValue("slug"))
	tenant, ok := app.loadTenant(w, r, slug)
	if !ok {
		return
	}
	var input confirmDriverCashReceivedRequest
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&input); err != nil || strings.TrimSpace(input.TripID) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "trip is required"})
		return
	}
	actor, authenticated := identityFromContext(r.Context())
	if !authenticated {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "authentication is required"})
		return
	}
	driverID, err := app.activeDriverID(r.Context(), tenant.ID, actor.MembershipID)
	if errors.Is(err, pgx.ErrNoRows) {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "Доступ к рейсам водителя ещё не настроен."})
		return
	}
	if err != nil {
		app.log.Error("load driver for cash receipt", "error", err, "tenant", slug)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not confirm cash receipt"})
		return
	}

	tx, err := app.db.Begin(r.Context())
	if err != nil {
		app.log.Error("start cash receipt transaction", "error", err, "tenant", slug)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not confirm cash receipt"})
		return
	}
	defer tx.Rollback(r.Context())
	var lockedDriverID string
	if err := tx.QueryRow(r.Context(), `SELECT id::text FROM drivers WHERE id=$1 AND tenant_id=$2 FOR UPDATE`, driverID, tenant.ID).Scan(&lockedDriverID); err != nil {
		app.log.Error("lock driver cash balance", "error", err, "tenant", slug, "driver", driverID)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not confirm cash receipt"})
		return
	}

	var currency string
	if err := tx.QueryRow(r.Context(), `
		SELECT currency FROM trips
		WHERE id = $1 AND tenant_id = $2 AND driver_id = $3
		  AND workflow_status_phase(tenant_id,'trips',status) = 'in_progress'
		FOR UPDATE
	`, input.TripID, tenant.ID, driverID).Scan(&currency); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			writeJSON(w, http.StatusConflict, map[string]string{"error": "only an active assigned trip can receive cash"})
			return
		}
		app.log.Error("lock trip cash receipt", "error", err, "tenant", slug, "trip", input.TripID)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not confirm cash receipt"})
		return
	}
	var individualCount int
	if err := tx.QueryRow(r.Context(), `SELECT count(*) FROM driver_booking_checkins c JOIN bookings b ON b.id=c.booking_id WHERE b.tenant_id=$1 AND b.trip_id=$2 `, tenant.ID, input.TripID).Scan(&individualCount); err != nil {
		app.publicFailure(w, err)
		return
	}
	var legacyReceipt bool
	if err := tx.QueryRow(r.Context(), `SELECT EXISTS(SELECT 1 FROM driver_cash_ledger WHERE tenant_id=$1 AND trip_id=$2 AND kind='cash_collected' AND source_key IS NULL)`, tenant.ID, input.TripID).Scan(&legacyReceipt); err != nil {
		app.publicFailure(w, err)
		return
	}
	if individualCount > 0 && !legacyReceipt {
		writeJSON(w, 409, map[string]string{"error": "Оплаты уже отмечаются по пассажирам. Продолжите в списке посадки."})
		return
	}
	var amountMinor int64
	if err := tx.QueryRow(r.Context(), `
		SELECT COALESCE(SUM(price_minor), 0)
		FROM bookings booking
		WHERE booking.tenant_id = $1 AND booking.trip_id = $2
		  AND workflow_status_phase(booking.tenant_id,'bookings',booking.status) = 'confirmed'
		  AND NOT EXISTS (
			SELECT 1 FROM payments payment
			WHERE payment.tenant_id=booking.tenant_id AND payment.booking_id=booking.id AND payment.payment_method='bank_transfer'
		  )
	`, tenant.ID, input.TripID).Scan(&amountMinor); err != nil {
		app.log.Error("sum trip cash due", "error", err, "tenant", slug, "trip", input.TripID)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not confirm cash receipt"})
		return
	}
	if amountMinor < 1 {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "there are no cash payments to confirm for this trip"})
		return
	}

	var ledgerID string
	err = tx.QueryRow(r.Context(), `
		INSERT INTO driver_cash_ledger (tenant_id, driver_id, trip_id, amount_minor, currency, kind,actor_membership_id)
		VALUES ($1, $2, $3, $4, $5, 'cash_collected',NULLIF($6,'')::uuid)
		ON CONFLICT (tenant_id, trip_id, currency) WHERE kind = 'cash_collected' AND trip_id IS NOT NULL AND source_key IS NULL
		DO NOTHING
		RETURNING id::text
	`, tenant.ID, driverID, input.TripID, amountMinor, currency, actor.MembershipID).Scan(&ledgerID)
	if errors.Is(err, pgx.ErrNoRows) {
		var recordedAmount int64
		err = tx.QueryRow(r.Context(), `
			SELECT amount_minor FROM driver_cash_ledger
			WHERE tenant_id = $1 AND trip_id = $2 AND currency = $3 AND kind = 'cash_collected'
		`, tenant.ID, input.TripID, currency).Scan(&recordedAmount)
		if err != nil {
			app.log.Error("load existing trip cash receipt", "error", err, "tenant", slug, "trip", input.TripID)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not confirm cash receipt"})
			return
		}
		if recordedAmount != amountMinor {
			writeJSON(w, http.StatusConflict, map[string]string{"error": "the existing cash amount differs from the amount due; ask the dispatcher to reconcile it"})
			return
		}
	} else if err != nil {
		app.log.Error("record trip cash receipt", "error", err, "tenant", slug, "trip", input.TripID)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not confirm cash receipt"})
		return
	}
	// Legacy whole-trip clients remain idempotent and seed individual paid states.
	if _, err := tx.Exec(r.Context(), `INSERT INTO driver_booking_checkins(tenant_id,booking_id,cash_minor,boarding,actor_membership_id)
 SELECT b.tenant_id,b.id,b.price_minor,(SELECT jsonb_object_agg(i::text,'boarded'::text) FROM generate_series(0,b.seats-1) i),NULLIF($3,'')::uuid
 FROM bookings b WHERE b.tenant_id=$1 AND b.trip_id=$2 AND workflow_status_phase(b.tenant_id,'bookings',b.status)='confirmed'
 AND NOT EXISTS(SELECT 1 FROM payments p WHERE p.tenant_id=b.tenant_id AND p.booking_id=b.id AND p.payment_method='bank_transfer')
 ON CONFLICT(booking_id) DO NOTHING`, tenant.ID, input.TripID, actor.MembershipID); err != nil {
		app.publicFailure(w, err)
		return
	}
	if _, err := tx.Exec(r.Context(), `WITH corrected AS (
 UPDATE bookings b SET status='confirmed',updated_at=now() FROM driver_booking_checkins c
 WHERE b.tenant_id=$1 AND b.trip_id=$2 AND b.status='cash_on_boarding' AND c.tenant_id=b.tenant_id AND c.booking_id=b.id AND c.cash_minor>=b.price_minor AND c.cash_minor>0 RETURNING b.id,b.tenant_id)
 INSERT INTO activity_events(tenant_id,actor_membership_id,actor_kind,action,entity_type,entity_id,details)
 SELECT tenant_id,NULLIF($3,'')::uuid,'human','record_updated','bookings',id,'{"changes":[{"field":"status","before":"cash_on_boarding","after":"confirmed"}]}'::jsonb FROM corrected`, tenant.ID, input.TripID, actor.MembershipID); err != nil {
		app.publicFailure(w, err)
		return
	}
	if ledgerID != "" {
		if err := writeFinanceActivity(r.Context(), tx, actor, "finance.driver_cash_received", ledgerID, map[string]any{"tripId": input.TripID, "driverId": driverID, "amountMinor": amountMinor, "currency": currency}); err != nil {
			app.publicFailure(w, err)
			return
		}
	}
	financeAuditDone(r)
	if err := tx.Commit(r.Context()); err != nil {
		app.log.Error("commit trip cash receipt", "error", err, "tenant", slug, "trip", input.TripID)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not confirm cash receipt"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"item": driverCashSummaryItem{
			TripID:         input.TripID,
			AmountMinor:    amountMinor,
			Currency:       currency,
			CollectedMinor: amountMinor,
		},
	})
}

func (app *application) recordDriverCash(w http.ResponseWriter, r *http.Request) {
	slug := strings.ToLower(r.PathValue("slug"))
	tenant, ok := app.loadTenant(w, r, slug)
	if !ok {
		return
	}
	var input recordDriverCashRequest
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&input); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid cash operation payload"})
		return
	}
	input.Currency = normalizedFinanceCurrency(input.Currency, tenant.BaseCurrency)
	if strings.TrimSpace(input.DriverID) == "" || input.AmountMinor < 1 || input.AmountMinor > 1_000_000_000 || (input.Kind != "cash_collected" && input.Kind != "collection") || !validBookingCurrency(input.Currency) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "driver, positive amount, cash operation and a supported currency are required"})
		return
	}
	tx, err := app.db.Begin(r.Context())
	if err != nil {
		app.log.Error("start driver cash transaction", "error", err, "tenant", slug)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not record cash operation"})
		return
	}
	defer tx.Rollback(r.Context())
	if _, err = tx.Exec(r.Context(), `SELECT id FROM tenants WHERE id=$1 FOR UPDATE`, tenant.ID); err != nil {
		app.publicFailure(w, err)
		return
	}
	var driverExists bool
	if err := tx.QueryRow(r.Context(), `SELECT is_active FROM drivers WHERE id = $1 AND tenant_id = $2 FOR UPDATE`, input.DriverID, tenant.ID).Scan(&driverExists); err != nil || (!driverExists && input.Kind != "collection") {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "driver is unavailable"})
		return
	}
	if input.TripID != "" {
		var tripMatchesDriver bool
		if err := tx.QueryRow(r.Context(), `SELECT EXISTS(SELECT 1 FROM trips WHERE id = $1 AND tenant_id = $2 AND driver_id = $3)`, input.TripID, tenant.ID, input.DriverID).Scan(&tripMatchesDriver); err != nil || !tripMatchesDriver {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "trip is unavailable for this driver"})
			return
		}
	}
	if input.Kind == "collection" {
		var availableMinor int64
		availableMinor, err = moneyDriverAvailable(r.Context(), tx, tenant.ID, input.DriverID, input.Currency)
		if err != nil {
			app.publicFailure(w, err)
			return
		}

		if input.AmountMinor > availableMinor {
			writeJSON(w, http.StatusConflict, map[string]string{"error": "cash hand-in exceeds the driver's available balance"})
			return
		}
	}
	actor, _ := identityFromContext(r.Context())
	var id string
	err = tx.QueryRow(r.Context(), `
		INSERT INTO driver_cash_ledger (tenant_id, driver_id, trip_id, amount_minor, currency, kind,actor_membership_id)
		VALUES ($1, $2, NULLIF($3, '')::uuid, $4, $5, $6,NULLIF($7,'')::uuid) RETURNING id::text
	`, tenant.ID, input.DriverID, input.TripID, input.AmountMinor, input.Currency, input.Kind, actor.MembershipID).Scan(&id)
	if err != nil {
		app.log.Error("record driver cash", "error", err, "tenant", slug)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not record cash operation"})
		return
	}
	if err := writeFinanceActivity(r.Context(), tx, actor, "finance.driver_cash", id, input); err != nil {
		app.publicFailure(w, err)
		return
	}
	financeAuditDone(r)
	if err := tx.Commit(r.Context()); err != nil {
		app.log.Error("commit driver cash transaction", "error", err, "tenant", slug)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not record cash operation"})
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"id": id, "currency": input.Currency})
}

type recordOperationalExpenseRequest struct {
	TripID      string `json:"tripId"`
	Category    string `json:"category"`
	AmountMinor int64  `json:"amountMinor"`
	Description string `json:"description"`
	Currency    string `json:"currency"`
}

func validExpenseCategory(category string) bool {
	switch category {
	case "fuel", "driver_pay", "taxes", "amortization", "marketing", "other":
		return true
	default:
		return false
	}
}

func (app *application) recordOperationalExpense(w http.ResponseWriter, r *http.Request) {
	slug := strings.ToLower(r.PathValue("slug"))
	tenant, ok := app.loadTenant(w, r, slug)
	if !ok {
		return
	}
	var input recordOperationalExpenseRequest
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&input); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid expense payload"})
		return
	}
	input.TripID = strings.TrimSpace(input.TripID)
	input.Category = strings.TrimSpace(input.Category)
	input.Description = strings.TrimSpace(input.Description)
	input.Currency = normalizedFinanceCurrency(input.Currency, tenant.BaseCurrency)
	if !validExpenseCategory(input.Category) || input.AmountMinor < 1 || input.AmountMinor > 1_000_000_000 || len([]rune(input.Description)) > 500 || !validFinanceCurrency(input.Currency) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "category, amount and description are invalid"})
		return
	}
	if input.TripID != "" {
		var tripExists bool
		if err := app.db.QueryRow(r.Context(), `SELECT EXISTS(SELECT 1 FROM trips WHERE id = $1 AND tenant_id = $2)`, input.TripID, tenant.ID).Scan(&tripExists); err != nil || !tripExists {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "trip is unavailable for this expense"})
			return
		}
	}
	actor, _ := identityFromContext(r.Context())
	tx, err := app.db.Begin(r.Context())
	if err != nil {
		app.publicFailure(w, err)
		return
	}
	defer tx.Rollback(r.Context())
	if input.Category == "driver_pay" && input.TripID == "" {
		writeJSON(w, 400, map[string]string{"error": "Для начисления зарплаты выберите рейс или используйте расчёты с водителем."})
		return
	}
	var id string
	err = tx.QueryRow(r.Context(), `
		INSERT INTO operational_expenses (tenant_id, trip_id, category, amount_minor, currency, description,actor_membership_id)
		VALUES ($1, NULLIF($2, '')::uuid, $3, $4, $5, $6,NULLIF($7,'')::uuid)
		RETURNING id::text
	`, tenant.ID, input.TripID, input.Category, input.AmountMinor, input.Currency, input.Description, actor.MembershipID).Scan(&id)
	if err != nil {
		app.log.Error("record operational expense", "error", err, "tenant", slug)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not record expense"})
		return
	}
	if input.Category == "driver_pay" {
		err = app.ensurePayrollAccrual(r.Context(), tx, tenant.ID, id)
	}
	if err == nil {
		err = writeFinanceActivity(r.Context(), tx, actor, "finance.expense", id, input)
	}
	if err == nil {
		err = tx.Commit(r.Context())
	}
	if err != nil {
		app.publicFailure(w, err)
		return
	}
	financeAuditDone(r)
	writeJSON(w, http.StatusCreated, map[string]any{"id": id, "currency": input.Currency})
}

var financeCurrencyPattern = regexp.MustCompile(`^[A-Z]{3}$`)

func normalizedFinanceCurrency(value, fallback string) string {
	value = strings.ToUpper(strings.TrimSpace(value))
	if value == "" {
		return fallback
	}
	return value
}

type exchangeRatesResponse struct {
	BaseCurrency  string             `json:"baseCurrency"`
	Rates         map[string]float64 `json:"rates"`
	Quotes        []currencyQuote    `json:"quotes"`
	QuoteCurrency string             `json:"quoteCurrency"`
	Source        string             `json:"source"`
	Stale         bool               `json:"stale"`
}

type updateExchangeRatesRequest struct {
	Rates map[string]float64 `json:"rates"`
}

func (app *application) getExchangeRates(w http.ResponseWriter, r *http.Request) {
	tenant, ok := app.loadTenant(w, r, strings.ToLower(strings.TrimSpace(r.PathValue("slug"))))
	if !ok {
		return
	}
	response := exchangeRatesResponse{BaseCurrency: tenant.BaseCurrency, Rates: map[string]float64{tenant.BaseCurrency: 1}}
	response.QuoteCurrency = "UAH"
	response.Source = "Monobank"
	response.Quotes = make([]currencyQuote, 0)
	items, stale, marketErr := app.loadMonobankRates(r.Context(), false)
	response.Stale = stale || marketErr != nil
	if marketErr == nil {
		response.Quotes = monobankQuotes(items)
		if !stale {
			if err := app.storeMonobankRates(r.Context(), tenant.ID, tenant.BaseCurrency, items); err != nil {
				app.publicFailure(w, err)
				return
			}
		}
	}
	w.Header().Set("Cache-Control", "private, no-store")
	rows, err := app.db.Query(r.Context(), `SELECT currency,rate_to_base::float8 FROM tenant_exchange_rates WHERE tenant_id=$1 ORDER BY currency`, tenant.ID)
	if err != nil {
		app.publicFailure(w, err)
		return
	}
	defer rows.Close()
	for rows.Next() {
		var currency string
		var rate float64
		if err = rows.Scan(&currency, &rate); err != nil {
			app.publicFailure(w, err)
			return
		}
		response.Rates[currency] = rate
	}
	if err = rows.Err(); err != nil {
		app.publicFailure(w, err)
		return
	}
	writeJSON(w, http.StatusOK, response)
}

func (app *application) updateExchangeRates(w http.ResponseWriter, r *http.Request) {
	tenant, ok := app.loadTenant(w, r, strings.ToLower(strings.TrimSpace(r.PathValue("slug"))))
	if !ok {
		return
	}
	var input updateExchangeRatesRequest
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&input); err != nil || len(input.Rates) > 32 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "exchange rates are invalid"})
		return
	}
	if input.Rates == nil {
		input.Rates = make(map[string]float64)
	}
	input.Rates[tenant.BaseCurrency] = 1
	for currency, rate := range input.Rates {
		if !validFinanceCurrency(currency) || math.IsNaN(rate) || math.IsInf(rate, 0) || rate <= 0 || rate > 1_000_000 {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "every exchange rate must be a positive three-letter currency rate"})
			return
		}
	}
	tx, err := app.db.Begin(r.Context())
	if err != nil {
		app.publicFailure(w, err)
		return
	}
	defer tx.Rollback(r.Context())
	currencies := make([]string, 0, len(input.Rates))
	for code := range input.Rates {
		currencies = append(currencies, code)
	}
	sort.Strings(currencies)
	for _, currency := range currencies {
		rate := input.Rates[currency]
		if _, err = tx.Exec(r.Context(), `INSERT INTO tenant_exchange_rates(tenant_id,currency,rate_to_base) VALUES($1,$2,$3) ON CONFLICT(tenant_id,currency) DO UPDATE SET rate_to_base=EXCLUDED.rate_to_base,updated_at=now()`, tenant.ID, currency, rate); err != nil {
			app.publicFailure(w, err)
			return
		}
	}
	if err = tx.Commit(r.Context()); err != nil {
		app.publicFailure(w, err)
		return
	}
	app.getExchangeRates(w, r)
}

func validFinanceCurrency(value string) bool {
	return financeCurrencyPattern.MatchString(value)
}

func validBookingCurrency(value string) bool {
	return value == "UAH" || value == "EUR" || value == "USD" || value == "PLN"
}

func financeRange(w http.ResponseWriter, r *http.Request, location *time.Location) (time.Time, time.Time, bool) {
	now := time.Now().In(location)
	from := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, location)
	to := from.AddDate(0, 1, 0)
	if value := r.URL.Query().Get("from"); value != "" {
		parsed, err := time.ParseInLocation("2006-01-02", value, location)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "from must use YYYY-MM-DD"})
			return time.Time{}, time.Time{}, false
		}
		from = parsed
	}
	if value := r.URL.Query().Get("to"); value != "" {
		parsed, err := time.ParseInLocation("2006-01-02", value, location)
		if err != nil || !parsed.After(from) && !parsed.Equal(from) {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "to must use YYYY-MM-DD and not be before from"})
			return time.Time{}, time.Time{}, false
		}
		to = parsed.AddDate(0, 0, 1)
	}
	if to.Sub(from) > 366*24*time.Hour {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "finance range cannot exceed 366 days"})
		return time.Time{}, time.Time{}, false
	}
	return from, to, true
}

func boundedQueryInt(r *http.Request, key string, fallback, minimum, maximum int) int {
	raw := r.URL.Query().Get(key)
	if raw == "" {
		return fallback
	}
	value, err := strconv.Atoi(raw)
	if err != nil || value < minimum {
		return minimum
	}
	if value > maximum {
		return maximum
	}
	return value
}

func normalizePhone(value string) string {
	value = strings.TrimSpace(value)
	var digits strings.Builder
	for _, character := range value {
		if unicode.IsDigit(character) {
			digits.WriteRune(character)
		}
	}
	number := digits.String()
	if strings.HasPrefix(number, "00") {
		number = number[2:]
	}
	if !strings.HasPrefix(value, "+") && !strings.HasPrefix(value, "00") {
		return ""
	}
	if len(number) < 7 || len(number) > 15 || strings.HasPrefix(number, "0") {
		return ""
	}
	return "+" + number
}

func (app *application) health(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (app *application) ready(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()

	if err := app.db.Ping(ctx); err != nil {
		app.log.Error("postgres readiness failed", "error", err)
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"status": "not ready"})
		return
	}
	if err := app.redis.Ping(ctx).Err(); err != nil {
		app.log.Error("redis readiness failed", "error", err)
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"status": "not ready"})
		return
	}

	writeJSON(w, http.StatusOK, map[string]string{"status": "ready"})
}

func (app *application) cors(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", os.Getenv("CORS_ORIGIN"))
		w.Header().Add("Vary", "Origin")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization, X-Request-ID")
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PATCH, DELETE, OPTIONS")
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (app *application) securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("Permissions-Policy", "geolocation=(self), camera=(), microphone=()")
		w.Header().Set("Cross-Origin-Resource-Policy", "same-site")
		if r.TLS != nil {
			w.Header().Set("Strict-Transport-Security", "max-age=31536000; includeSubDomains")
		}
		next.ServeHTTP(w, r)
	})
}

func (app *application) recover(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if recovered := recover(); recovered != nil {
				app.log.Error("panic", "error", recovered)
				writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal server error"})
			}
		}()
		next.ServeHTTP(w, r)
	})
}

func requiredEnv(key string) string {
	value := os.Getenv(key)
	if value == "" {
		panic(key + " must be set")
	}
	return value
}

func optionalEnv(key, fallback string) string {
	if value := strings.TrimSpace(os.Getenv(key)); value != "" {
		return value
	}
	return fallback
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(payload); err != nil {
		return
	}
}
