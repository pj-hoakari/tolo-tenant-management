package db

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jmoiron/sqlx"
	internaljwt "github.com/pj-hoakari/internal-jwt-handling"
	infradb "github.com/pj-hoakari/tolo-tenant-management/internal/infra/db"
	"github.com/pj-hoakari/tolo-tenant-management/internal/onetimetoken"
	"github.com/pj-hoakari/tolo-tenant-management/internal/tenant/domain"
	repositorypkg "github.com/pj-hoakari/tolo-tenant-management/internal/tenant/repository"
	"github.com/pj-hoakari/tolo-tenant-management/internal/tenantctx"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/modules/postgres"
	"github.com/testcontainers/testcontainers-go/wait"
)

var testDB *sqlx.DB

// withTenant returns a context carrying verified claims that authenticate the
// given tenant, as the transport interceptor would.
func withTenant(ctx context.Context, tenantPublicID string) context.Context {
	return internaljwt.ContextWithClaims(ctx, internaljwt.Claims{TenantPublicID: tenantPublicID})
}

func TestMain(m *testing.M) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	container, err := postgres.Run(ctx, "postgres:17-alpine",
		postgres.WithDatabase("tenant_management"),
		postgres.WithUsername("tenant_management"),
		postgres.WithPassword("tenant_management"),
		postgres.WithInitScripts(migrationPaths()...),
		testcontainers.WithWaitStrategy(
			wait.ForLog("database system is ready to accept connections").
				WithOccurrence(2).
				WithStartupTimeout(2*time.Minute),
		),
	)
	if err != nil {
		fmt.Fprintf(os.Stderr, "start PostgreSQL test container: %v\n", err)
		os.Exit(1)
	}

	databaseURL, err := container.ConnectionString(ctx, "sslmode=disable")
	if err == nil {
		// Open is the same instrumented entry point the server uses, so the
		// repository tests also cover the OpenTelemetry driver wrapper.
		testDB, err = infradb.Open(ctx, databaseURL)
	}

	if err != nil {
		fmt.Fprintf(os.Stderr, "connect to PostgreSQL test container: %v\n", err)

		_ = container.Terminate(context.Background())

		os.Exit(1)
	}

	code := m.Run()
	_ = testDB.Close()
	_ = container.Terminate(context.Background())

	os.Exit(code)
}

func TestPostgresTenantRepositoryTenants(t *testing.T) {
	repository := newTestRepository(t)
	ctx := context.Background()
	tenant := newTenant(t, "00000000-0000-0000-0000-000000000001", "tenant-001", "Acme", false)

	if err := repository.CreateTenant(ctx, tenant); err != nil {
		t.Fatalf("CreateTenant() error = %v", err)
	}

	for _, find := range []struct {
		name string
		call func() (domain.Tenant, error)
	}{
		{"by ID", func() (domain.Tenant, error) { return repository.FindTenantByID(ctx, tenant.ID()) }},
		{"by public ID", func() (domain.Tenant, error) { return repository.FindTenantByPublicID(ctx, tenant.PublicID()) }},
	} {
		t.Run(find.name, func(t *testing.T) {
			got, err := find.call()
			if err != nil {
				t.Fatalf("find tenant: %v", err)
			}

			if got != tenant {
				t.Errorf("found tenant = %#v, want %#v", got, tenant)
			}
		})
	}

	if _, err := repository.FindTenantByPublicID(ctx, "tenant-999"); !errors.Is(err, repositorypkg.ErrTenantNotFound) {
		t.Errorf("FindTenantByPublicID() error = %v, want %v", err, repositorypkg.ErrTenantNotFound)
	}
}

func TestPostgresTenantRepositoryTenantErrors(t *testing.T) {
	repository := newTestRepository(t)
	ctx := context.Background()

	tenant := newTenant(t, "00000000-0000-0000-0000-000000000001", "tenant-001", "Acme", false)
	if err := repository.CreateTenant(ctx, tenant); err != nil {
		t.Fatalf("CreateTenant() error = %v", err)
	}

	if err := repository.CreateTenant(ctx, newTenant(t, "00000000-0000-0000-0000-000000000003", tenant.PublicID(), "Globex", false)); !errors.Is(err, repositorypkg.ErrTenantPublicIDExists) {
		t.Errorf("duplicate public ID error = %v, want %v", err, repositorypkg.ErrTenantPublicIDExists)
	}

	if _, err := repository.FindTenantByID(ctx, "00000000-0000-0000-0000-000000000099"); !errors.Is(err, repositorypkg.ErrTenantNotFound) {
		t.Errorf("FindTenantByID() error = %v, want %v", err, repositorypkg.ErrTenantNotFound)
	}
}

func TestPostgresTenantRepositoryTenantsMayShareAName(t *testing.T) {
	repository := newTestRepository(t)
	ctx := context.Background()

	first := newTenant(t, "00000000-0000-0000-0000-000000000001", "tenant-001", "Acme", false)
	second := newTenant(t, "00000000-0000-0000-0000-000000000002", "tenant-002", "Acme", false)

	for _, tenant := range []domain.Tenant{first, second} {
		if err := repository.CreateTenant(ctx, tenant); err != nil {
			t.Fatalf("CreateTenant(%q) error = %v", tenant.PublicID(), err)
		}
	}

	for _, tenant := range []domain.Tenant{first, second} {
		if got, err := repository.FindTenantByPublicID(ctx, tenant.PublicID()); err != nil || got != tenant {
			t.Errorf("FindTenantByPublicID(%q) = %#v, %v, want %#v", tenant.PublicID(), got, err, tenant)
		}
	}
}

func TestPostgresTenantRepositoryEvents(t *testing.T) {
	repository := newTestRepository(t)
	ctx := context.Background()

	tenant := newTenant(t, "00000000-0000-0000-0000-000000000001", "tenant-001", "Acme", false)
	if err := repository.CreateTenant(ctx, tenant); err != nil {
		t.Fatalf("CreateTenant() error = %v", err)
	}

	// The archived event sits between the other two by key, so a limited
	// listing that includes archived events differs from the default one.
	archivedEvent := newEvent("00000000-0000-0000-0000-000000000012", "event-002", tenant, "Festival 2", domain.EventStatusArchived)
	openEvent := newEvent("00000000-0000-0000-0000-000000000013", "event-003", tenant, "Festival 3", domain.EventStatusOpen)

	draftEvent := newEvent("00000000-0000-0000-0000-000000000011", "event-001", tenant, "Festival 1", domain.EventStatusDraft)
	for _, event := range []domain.Event{openEvent, archivedEvent, draftEvent} {
		if err := repository.CreateEvent(ctx, event); err != nil {
			t.Fatalf("CreateEvent(%q) error = %v", event.ID(), err)
		}
	}

	got, err := repository.FindEventByPublicID(ctx, draftEvent.PublicID())
	if err != nil {
		t.Fatalf("FindEventByPublicID() error = %v", err)
	}

	if got != draftEvent {
		t.Errorf("found event = %#v, want %#v", got, draftEvent)
	}

	// The listing is ordered by primary key byte order, not by the order the
	// rows were inserted in. These fixtures use hand-written UUIDs; production
	// keys are UUIDv7, which makes that order the creation order.
	listTests := []struct {
		name   string
		filter repositorypkg.ListEventsFilter
		want   []domain.Event
	}{
		{name: "default", filter: repositorypkg.ListEventsFilter{}, want: []domain.Event{draftEvent, openEvent}},
		{name: "include archived", filter: repositorypkg.ListEventsFilter{IncludeArchived: true}, want: []domain.Event{draftEvent, archivedEvent, openEvent}},
		{name: "limit", filter: repositorypkg.ListEventsFilter{Limit: 1}, want: []domain.Event{draftEvent}},
		{name: "limit within an archived listing", filter: repositorypkg.ListEventsFilter{IncludeArchived: true, Limit: 2}, want: []domain.Event{draftEvent, archivedEvent}},
		{name: "non-positive limit falls back to the cap", filter: repositorypkg.ListEventsFilter{Limit: -1}, want: []domain.Event{draftEvent, openEvent}},
		{name: "event IDs", filter: repositorypkg.ListEventsFilter{IncludeArchived: true, EventIDs: []string{openEvent.ID(), archivedEvent.ID()}}, want: []domain.Event{archivedEvent, openEvent}},
		{name: "event IDs keep the archived filter", filter: repositorypkg.ListEventsFilter{EventIDs: []string{archivedEvent.ID()}}, want: []domain.Event{}},
	}

	for _, tt := range listTests {
		t.Run(tt.name, func(t *testing.T) {
			events, err := repository.ListEventsByTenantID(ctx, tenant.ID(), tt.filter)
			if err != nil {
				t.Fatalf("ListEventsByTenantID() error = %v", err)
			}

			if !slices.Equal(events, tt.want) {
				t.Errorf("ListEventsByTenantID() = %#v, want %#v", events, tt.want)
			}
		})
	}

	updated, err := draftEvent.TransitionTo(domain.EventStatusOpen)
	if err != nil {
		t.Fatalf("TransitionTo() error = %v", err)
	}

	if err := repository.UpdateEventStatus(ctx, updated); err != nil {
		t.Fatalf("UpdateEventStatus() error = %v", err)
	}

	got, err = repository.FindEventByPublicID(ctx, updated.PublicID())
	if err != nil {
		t.Fatalf("FindEventByPublicID() after update error = %v", err)
	}

	if got != updated {
		t.Errorf("updated event = %#v, want %#v", got, updated)
	}
}

func TestPostgresTenantRepositoryEventErrors(t *testing.T) {
	repository := newTestRepository(t)
	ctx := context.Background()
	activeTenant := newTenant(t, "00000000-0000-0000-0000-000000000001", "tenant-001", "Acme", false)

	archivedTenant := newTenant(t, "00000000-0000-0000-0000-000000000002", "tenant-002", "Initech", true)
	for _, tenant := range []domain.Tenant{activeTenant, archivedTenant} {
		if err := repository.CreateTenant(ctx, tenant); err != nil {
			t.Fatalf("CreateTenant(%q) error = %v", tenant.ID(), err)
		}
	}

	event := newEvent("00000000-0000-0000-0000-000000000011", "event-001", activeTenant, "Festival", domain.EventStatusDraft)
	if err := repository.CreateEvent(ctx, event); err != nil {
		t.Fatalf("CreateEvent() error = %v", err)
	}

	if err := repository.CreateEvent(ctx, newEvent("00000000-0000-0000-0000-000000000012", event.PublicID(), activeTenant, "Other festival", domain.EventStatusDraft)); !errors.Is(err, repositorypkg.ErrEventPublicIDExists) {
		t.Errorf("duplicate event public ID error = %v, want %v", err, repositorypkg.ErrEventPublicIDExists)
	}

	if err := repository.CreateEvent(ctx, newEvent("00000000-0000-0000-0000-000000000013", "event-003", archivedTenant, "Archived festival", domain.EventStatusDraft)); !errors.Is(err, repositorypkg.ErrTenantArchived) {
		t.Errorf("archived tenant create error = %v, want %v", err, repositorypkg.ErrTenantArchived)
	}

	missingTenant := domain.NewTenant("00000000-0000-0000-0000-000000000099", "tenant-099", "", "", domain.TenantOwnershipStateOwned, domain.Subdomain{}, false)
	if err := repository.CreateEvent(ctx, newEvent("00000000-0000-0000-0000-000000000014", "event-004", missingTenant, "Missing tenant festival", domain.EventStatusDraft)); !errors.Is(err, repositorypkg.ErrTenantNotFound) {
		t.Errorf("missing tenant create error = %v, want %v", err, repositorypkg.ErrTenantNotFound)
	}

	if _, err := repository.FindEventByPublicID(ctx, "event-099"); !errors.Is(err, repositorypkg.ErrEventNotFound) {
		t.Errorf("FindEventByPublicID() error = %v, want %v", err, repositorypkg.ErrEventNotFound)
	}

	missingEvent := newEvent("00000000-0000-0000-0000-000000000099", "event-099", activeTenant, "Missing festival", domain.EventStatusDraft)
	if err := repository.UpdateEventStatus(ctx, missingEvent); !errors.Is(err, repositorypkg.ErrEventNotFound) {
		t.Errorf("missing event update error = %v, want %v", err, repositorypkg.ErrEventNotFound)
	}

	archivedEvent := newEvent("00000000-0000-0000-0000-000000000015", "event-005", archivedTenant, "Archived event", domain.EventStatusDraft)
	if _, err := testDB.ExecContext(ctx, `INSERT INTO events (id, public_id, tenant_id, tenant_public_id, name, status) VALUES ($1, $2, $3, $4, $5, $6)`, archivedEvent.ID(), archivedEvent.PublicID(), archivedEvent.TenantID(), archivedEvent.TenantPublicID(), archivedEvent.Name(), archivedEvent.Status().String()); err != nil {
		t.Fatalf("insert archived event fixture: %v", err)
	}

	if err := repository.UpdateEventStatus(ctx, archivedEvent); !errors.Is(err, repositorypkg.ErrTenantArchived) {
		t.Errorf("archived tenant update error = %v, want %v", err, repositorypkg.ErrTenantArchived)
	}

	// A row the repository cannot parse is reported without naming the event.
	brokenEvent := newEvent("00000000-0000-0000-0000-000000000016", "event-006", activeTenant, "Broken festival", domain.EventStatusDraft)
	if _, err := testDB.ExecContext(ctx, `INSERT INTO events (id, public_id, tenant_id, tenant_public_id, name, status) VALUES ($1, $2, $3, $4, $5, $6)`, brokenEvent.ID(), brokenEvent.PublicID(), brokenEvent.TenantID(), brokenEvent.TenantPublicID(), brokenEvent.Name(), "not-an-event-status"); err != nil {
		t.Fatalf("insert broken event fixture: %v", err)
	}

	_, parseErr := repository.FindEventByPublicID(ctx, brokenEvent.PublicID())
	if parseErr == nil {
		t.Fatalf("FindEventByPublicID(unparsable row) error = nil, want a parse error")
	}

	assertNoInternalIdentifier(t, parseErr, brokenEvent.ID(), activeTenant.ID(), activeTenant.Name())
}

// assertNoInternalIdentifier fails when the error message carries one of the
// given internal identifiers. Repository errors travel to the transport, so
// they must not name internal primary keys, tenant names, or user IDs
// (tenant_management_spec.md「エラー」).
func assertNoInternalIdentifier(t *testing.T, err error, identifiers ...string) {
	t.Helper()

	if err == nil {
		return
	}

	for _, identifier := range identifiers {
		if identifier == "" {
			continue
		}

		if strings.Contains(err.Error(), identifier) {
			t.Errorf("error = %q, want it to omit %q", err, identifier)
		}
	}
}

func TestPostgresTenantRepositoryRejectsForeignTenantOnReconstitution(t *testing.T) {
	repository := newTestRepository(t)
	ctx := context.Background()

	tenantA := newTenant(t, "00000000-0000-0000-0000-0000000000a1", "tenant-aaa", "Acme", false)
	tenantB := newTenant(t, "00000000-0000-0000-0000-0000000000b1", "tenant-bbb", "Beta", false)

	for _, tenant := range []domain.Tenant{tenantA, tenantB} {
		if err := repository.CreateTenant(ctx, tenant); err != nil {
			t.Fatalf("CreateTenant(%q) error = %v", tenant.ID(), err)
		}
	}

	eventB := newEvent("00000000-0000-0000-0000-0000000000b2", "event-bbb", tenantB, "Beta Festival", domain.EventStatusDraft)
	if err := repository.CreateEvent(ctx, eventB); err != nil {
		t.Fatalf("CreateEvent() error = %v", err)
	}

	// The caller is authenticated as tenant A, so loading any of tenant B's
	// records must be rejected even though the queries themselves succeed. This
	// is the safety net for a repository query that fails to scope by tenant.
	foreignCtx := withTenant(ctx, tenantA.PublicID())

	if _, err := repository.FindTenantByID(foreignCtx, tenantB.ID()); !errors.Is(err, tenantctx.ErrMismatch) {
		t.Errorf("FindTenantByID(foreign) error = %v, want %v", err, tenantctx.ErrMismatch)
	}

	if _, err := repository.FindTenantByPublicID(foreignCtx, tenantB.PublicID()); !errors.Is(err, tenantctx.ErrMismatch) {
		t.Errorf("FindTenantByPublicID(foreign) error = %v, want %v", err, tenantctx.ErrMismatch)
	}

	if _, err := repository.FindEventByPublicID(foreignCtx, eventB.PublicID()); !errors.Is(err, tenantctx.ErrMismatch) {
		t.Errorf("FindEventByPublicID(foreign) error = %v, want %v", err, tenantctx.ErrMismatch)
	}

	if _, err := repository.ListEventsByTenantID(foreignCtx, tenantB.ID(), repositorypkg.ListEventsFilter{}); !errors.Is(err, tenantctx.ErrMismatch) {
		t.Errorf("ListEventsByTenantID(foreign) error = %v, want %v", err, tenantctx.ErrMismatch)
	}

	// The caller may still load its own tenant's records.
	ownCtx := withTenant(ctx, tenantB.PublicID())
	if _, err := repository.FindEventByPublicID(ownCtx, eventB.PublicID()); err != nil {
		t.Errorf("FindEventByPublicID(own) error = %v, want nil", err)
	}

	// A context without an authenticated tenant (e.g. service-token reads) is
	// left unrestricted.
	if _, err := repository.FindTenantByID(ctx, tenantB.ID()); err != nil {
		t.Errorf("FindTenantByID(no tenant context) error = %v, want nil", err)
	}
}

func TestPostgresTenantRepositoryEventDetails(t *testing.T) {
	repository := newTestRepository(t)
	ctx := context.Background()
	tenant := newTenant(t, "00000000-0000-0000-0000-000000000001", "tenant-001", "Acme", false)

	if err := repository.CreateTenant(ctx, tenant); err != nil {
		t.Fatalf("CreateTenant() error = %v", err)
	}

	startsAt := time.Date(2026, 12, 20, 10, 0, 0, 123456789, time.FixedZone("JST", 9*60*60))

	event, err := newEvent("00000000-0000-0000-0000-000000000011", "event-001", tenant, "Festival", domain.EventStatusDraft).
		Revise("Festival", "Hall A", startsAt, startsAt.Add(8*time.Hour))
	if err != nil {
		t.Fatalf("Revise() error = %v", err)
	}

	if err := repository.CreateEvent(ctx, event); err != nil {
		t.Fatalf("CreateEvent() error = %v", err)
	}

	if got, err := repository.FindEventByPublicID(ctx, event.PublicID()); err != nil || got != event {
		t.Fatalf("FindEventByPublicID() = %#v, %v, want %#v", got, err, event)
	}

	cleared, err := event.Revise("Renamed", "", time.Time{}, time.Time{})
	if err != nil {
		t.Fatalf("Revise() error = %v", err)
	}

	if err := repository.UpdateEventDetails(ctx, cleared); err != nil {
		t.Fatalf("UpdateEventDetails() error = %v", err)
	}

	opened, err := event.TransitionTo(domain.EventStatusOpen)
	if err != nil {
		t.Fatalf("TransitionTo() error = %v", err)
	}

	if err := repository.UpdateEventStatus(ctx, opened); err != nil {
		t.Fatalf("UpdateEventStatus() error = %v", err)
	}

	want, err := cleared.TransitionTo(domain.EventStatusOpen)
	if err != nil {
		t.Fatalf("TransitionTo() error = %v", err)
	}

	if got, err := repository.FindEventByPublicID(ctx, event.PublicID()); err != nil || got != want {
		t.Fatalf("FindEventByPublicID() after updates = %#v, %v, want %#v", got, err, want)
	}

	if _, err := testDB.ExecContext(ctx, `UPDATE events SET status = $2 WHERE id = $1`, event.ID(), domain.EventStatusArchived.String()); err != nil {
		t.Fatalf("archive event fixture: %v", err)
	}

	if err := repository.UpdateEventDetails(ctx, event); !errors.Is(err, repositorypkg.ErrEventArchived) {
		t.Errorf("UpdateEventDetails(archived event) error = %v, want %v", err, repositorypkg.ErrEventArchived)
	}

	if _, err := testDB.ExecContext(ctx, `UPDATE events SET starts_at = $2, ends_at = $3 WHERE id = $1`, event.ID(), startsAt, startsAt.Add(-time.Hour)); err == nil {
		t.Error("storing an end before the start succeeded, want a check violation")
	}
}

func newTestRepository(t *testing.T) *PostgresTenantRepository {
	t.Helper()

	if _, err := testDB.Exec(`TRUNCATE events, tenants CASCADE`); err != nil {
		t.Fatalf("truncate test database: %v", err)
	}

	return NewPostgresTenantRepository(testDB)
}

func newTenant(t *testing.T, id, publicID, name string, archived bool) domain.Tenant {
	t.Helper()

	return domain.NewTenant(id, publicID, name, "standard", domain.TenantOwnershipStateOwned, mustParseSubdomain(t, "t-"+id[len(id)-12:]), archived)
}

func newEvent(id, publicID string, tenant domain.Tenant, name string, status domain.EventStatus) domain.Event {
	return domain.NewEvent(id, publicID, tenant.ID(), tenant.PublicID(), name, status)
}

func migrationPaths() []string {
	_, filename, _, ok := runtime.Caller(0)
	if !ok {
		panic("locate test source file")
	}

	paths, err := filepath.Glob(filepath.Join(filepath.Dir(filename), "..", "..", "..", "..", "migrations", "*.up.sql"))
	if err != nil || len(paths) == 0 {
		panic("locate migration files")
	}

	sort.Strings(paths)

	return paths
}

func TestPostgresTenantRepositoryWithinTransaction(t *testing.T) {
	repository := newTestRepository(t)
	ctx := context.Background()
	errAbort := errors.New("abort")

	rolledBack := newTenant(t, "00000000-0000-0000-0000-000000000001", "tenant-001", "Rolled Back", false)

	err := repository.WithinTransaction(ctx, func(ctx context.Context) error {
		if err := repository.CreateTenant(ctx, rolledBack); err != nil {
			return err
		}

		// Inside the transaction the row is visible to the same connection.
		if _, err := repository.FindTenantByID(ctx, rolledBack.ID()); err != nil {
			return err
		}

		return errAbort
	})
	if !errors.Is(err, errAbort) {
		t.Fatalf("WithinTransaction() error = %v, want %v", err, errAbort)
	}

	if _, err := repository.FindTenantByID(ctx, rolledBack.ID()); !errors.Is(err, repositorypkg.ErrTenantNotFound) {
		t.Errorf("FindTenantByID() after rollback error = %v, want %v", err, repositorypkg.ErrTenantNotFound)
	}

	committed := newTenant(t, "00000000-0000-0000-0000-000000000002", "tenant-002", "Committed", false)

	err = repository.WithinTransaction(ctx, func(ctx context.Context) error {
		// A nested call joins the surrounding transaction instead of opening
		// a second one.
		return repository.WithinTransaction(ctx, func(ctx context.Context) error {
			return repository.CreateTenant(ctx, committed)
		})
	})
	if err != nil {
		t.Fatalf("WithinTransaction() error = %v", err)
	}

	if _, err := repository.FindTenantByID(ctx, committed.ID()); err != nil {
		t.Errorf("FindTenantByID() after commit error = %v, want nil", err)
	}
}

func TestPostgresTenantRepositoryPendingTenants(t *testing.T) {
	repository := newTestRepository(t)
	ctx := context.Background()
	now := time.Date(2026, 8, 21, 12, 0, 0, 0, time.UTC)

	_, hash, err := onetimetoken.New()
	if err != nil {
		t.Fatalf("onetimetoken.New() error = %v", err)
	}

	expired := domain.NewTenant("00000000-0000-0000-0000-000000000001", "tenant-001", "Expired", "standard", domain.TenantOwnershipStatePendingOwner, domain.Subdomain{}, false)
	live := domain.NewTenant("00000000-0000-0000-0000-000000000002", "tenant-002", "Live", "standard", domain.TenantOwnershipStatePendingOwner, domain.Subdomain{}, false)
	owned := newTenant(t, "00000000-0000-0000-0000-000000000003", "tenant-003", "Owned", false)

	if err := repository.CreatePendingTenant(ctx, expired, domain.OwnershipClaim{TokenHash: hash, ExpiresAt: now.Add(-time.Minute)}); err != nil {
		t.Fatalf("CreatePendingTenant(expired) error = %v", err)
	}

	if err := repository.CreatePendingTenant(ctx, live, domain.OwnershipClaim{TokenHash: hash, ExpiresAt: now.Add(time.Minute)}); err != nil {
		t.Fatalf("CreatePendingTenant(live) error = %v", err)
	}

	if err := repository.CreateTenant(ctx, owned); err != nil {
		t.Fatalf("CreateTenant(owned) error = %v", err)
	}

	got, err := repository.FindTenantByPublicID(ctx, live.PublicID())
	if err != nil {
		t.Fatalf("FindTenantByPublicID(live) error = %v", err)
	}

	if got != live {
		t.Errorf("found tenant = %#v, want %#v", got, live)
	}

	if err := repository.CreatePendingTenant(ctx, owned, domain.OwnershipClaim{TokenHash: hash, ExpiresAt: now}); !errors.Is(err, domain.ErrTenantNotPendingOwner) {
		t.Errorf("CreatePendingTenant(owned tenant) error = %v, want %v", err, domain.ErrTenantNotPendingOwner)
	}

	deleted, err := repository.DeleteExpiredPendingTenants(ctx, now)
	if err != nil {
		t.Fatalf("DeleteExpiredPendingTenants() error = %v", err)
	}

	if deleted != 1 {
		t.Errorf("deleted = %d, want 1", deleted)
	}

	if _, err := repository.FindTenantByID(ctx, expired.ID()); !errors.Is(err, repositorypkg.ErrTenantNotFound) {
		t.Errorf("FindTenantByID(expired) error = %v, want %v", err, repositorypkg.ErrTenantNotFound)
	}

	for _, tenant := range []domain.Tenant{live, owned} {
		if _, err := repository.FindTenantByID(ctx, tenant.ID()); err != nil {
			t.Errorf("FindTenantByID(%q) error = %v, want nil", tenant.Name(), err)
		}
	}
}

func TestPostgresTenantRepositoryOwnershipClaim(t *testing.T) {
	repository := newTestRepository(t)
	ctx := context.Background()
	now := time.Date(2026, 8, 21, 12, 0, 0, 0, time.UTC)

	token, hash, err := onetimetoken.New()
	if err != nil {
		t.Fatalf("onetimetoken.New() error = %v", err)
	}

	pending := domain.NewTenant("00000000-0000-0000-0000-000000000001", "tenant-001", "Acme", "standard", domain.TenantOwnershipStatePendingOwner, domain.Subdomain{}, false)
	if err := repository.CreatePendingTenant(ctx, pending, domain.OwnershipClaim{TokenHash: hash, ExpiresAt: now}); err != nil {
		t.Fatalf("CreatePendingTenant() error = %v", err)
	}

	err = repository.WithinTransaction(ctx, func(ctx context.Context) error {
		tenant, claim, err := repository.FindTenantByPublicIDForUpdate(ctx, pending.PublicID())
		if err != nil {
			return err
		}

		if tenant != pending {
			t.Errorf("locked tenant = %#v, want %#v", tenant, pending)
		}

		if !claim.TokenHash.Matches(token) || !claim.ExpiresAt.Equal(now) {
			t.Errorf("locked claim = %#v, want hash of token expiring at %v", claim, now)
		}

		owned, err := tenant.ClaimOwnership(mustParseSubdomain(t, "acme"))
		if err != nil {
			return err
		}

		return repository.MarkTenantOwned(ctx, owned)
	})
	if err != nil {
		t.Fatalf("claim transaction error = %v", err)
	}

	tenant, claim, err := repository.FindTenantByPublicIDForUpdate(ctx, pending.PublicID())
	if err != nil {
		t.Fatalf("FindTenantByPublicIDForUpdate() after claim error = %v", err)
	}

	if got, want := tenant.OwnershipState(), domain.TenantOwnershipStateOwned; got != want {
		t.Errorf("OwnershipState() after claim = %v, want %v", got, want)
	}

	if got, want := tenant.Subdomain().String(), "acme"; got != want {
		t.Errorf("Subdomain() after claim = %q, want %q", got, want)
	}

	// The claim token is consumed: the stored claim is cleared.
	if claim != (domain.OwnershipClaim{}) {
		t.Errorf("claim after ownership = %#v, want zero", claim)
	}

	if err := repository.MarkTenantOwned(ctx, tenant); !errors.Is(err, domain.ErrTenantNotPendingOwner) {
		t.Errorf("second MarkTenantOwned() error = %v, want %v", err, domain.ErrTenantNotPendingOwner)
	}

	if _, _, err := repository.FindTenantByPublicIDForUpdate(ctx, "tenant-999"); !errors.Is(err, repositorypkg.ErrTenantNotFound) {
		t.Errorf("FindTenantByPublicIDForUpdate(unknown) error = %v, want %v", err, repositorypkg.ErrTenantNotFound)
	}
}

func TestPostgresTenantRepositoryFindTenantWithClaimByPublicID(t *testing.T) {
	repository := newTestRepository(t)
	ctx := context.Background()
	now := time.Date(2026, 8, 21, 12, 0, 0, 0, time.UTC)

	token, hash, err := onetimetoken.New()
	if err != nil {
		t.Fatalf("onetimetoken.New() error = %v", err)
	}

	pending := domain.NewTenant("00000000-0000-0000-0000-000000000001", "tenant-001", "Acme", "standard", domain.TenantOwnershipStatePendingOwner, domain.Subdomain{}, false)
	if err := repository.CreatePendingTenant(ctx, pending, domain.OwnershipClaim{TokenHash: hash, ExpiresAt: now}); err != nil {
		t.Fatalf("CreatePendingTenant() error = %v", err)
	}

	owned := newTenant(t, "00000000-0000-0000-0000-000000000002", "tenant-002", "Owned", false)
	if err := repository.CreateTenant(ctx, owned); err != nil {
		t.Fatalf("CreateTenant() error = %v", err)
	}

	tenant, claim, err := repository.FindTenantWithClaimByPublicID(ctx, pending.PublicID())
	if err != nil {
		t.Fatalf("FindTenantWithClaimByPublicID(pending) error = %v", err)
	}

	if tenant != pending {
		t.Errorf("pending tenant = %#v, want %#v", tenant, pending)
	}

	if !claim.TokenHash.Matches(token) || !claim.ExpiresAt.Equal(now) {
		t.Errorf("pending claim = %#v, want hash of token expiring at %v", claim, now)
	}

	tenant, claim, err = repository.FindTenantWithClaimByPublicID(ctx, owned.PublicID())
	if err != nil {
		t.Fatalf("FindTenantWithClaimByPublicID(owned) error = %v", err)
	}

	if tenant != owned || claim != (domain.OwnershipClaim{}) {
		t.Errorf("owned tenant, claim = %#v, %#v, want %#v with no claim", tenant, claim, owned)
	}

	if _, _, err := repository.FindTenantWithClaimByPublicID(ctx, "tenant-999"); !errors.Is(err, repositorypkg.ErrTenantNotFound) {
		t.Errorf("FindTenantWithClaimByPublicID(unknown) error = %v, want %v", err, repositorypkg.ErrTenantNotFound)
	}

	err = repository.WithinTransaction(ctx, func(locked context.Context) error {
		if _, _, err := repository.FindTenantByPublicIDForUpdate(locked, pending.PublicID()); err != nil {
			return err
		}

		readCtx, cancelRead := context.WithTimeout(ctx, 2*time.Second)
		defer cancelRead()

		if _, _, err := repository.FindTenantWithClaimByPublicID(readCtx, pending.PublicID()); err != nil {
			t.Errorf("FindTenantWithClaimByPublicID() while the row is locked error = %v, want nil", err)
		}

		lockCtx, cancelLock := context.WithTimeout(ctx, 200*time.Millisecond)
		defer cancelLock()

		if _, _, err := repository.FindTenantByPublicIDForUpdate(lockCtx, pending.PublicID()); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("FindTenantByPublicIDForUpdate() while the row is locked error = %v, want %v", err, context.DeadlineExceeded)
		}

		return nil
	})
	if err != nil {
		t.Fatalf("locking transaction error = %v", err)
	}
}

func TestPostgresTenantRepositorySubdomainIsNeverReused(t *testing.T) {
	repository := newTestRepository(t)
	ctx := context.Background()

	first, err := newPendingTenant(t, repository, "00000000-0000-0000-0000-000000000001", "tenant-001").ClaimOwnership(mustParseSubdomain(t, "acme"))
	if err != nil {
		t.Fatalf("ClaimOwnership() error = %v", err)
	}

	if err := repository.MarkTenantOwned(ctx, first); err != nil {
		t.Fatalf("MarkTenantOwned(first) error = %v", err)
	}

	archived, err := first.Archive()
	if err != nil {
		t.Fatalf("Archive() error = %v", err)
	}

	if err := repository.UpdateTenant(ctx, archived); err != nil {
		t.Fatalf("UpdateTenant(archive) error = %v", err)
	}

	pending := newPendingTenant(t, repository, "00000000-0000-0000-0000-000000000002", "tenant-002")

	taken, err := pending.ClaimOwnership(mustParseSubdomain(t, "acme"))
	if err != nil {
		t.Fatalf("ClaimOwnership() error = %v", err)
	}

	if err := repository.MarkTenantOwned(ctx, taken); !errors.Is(err, repositorypkg.ErrTenantSubdomainExists) {
		t.Fatalf("MarkTenantOwned(subdomain of an archived tenant) error = %v, want %v", err, repositorypkg.ErrTenantSubdomainExists)
	}

	stored, err := repository.FindTenantByPublicID(ctx, pending.PublicID())
	if err != nil {
		t.Fatalf("FindTenantByPublicID() error = %v", err)
	}

	if stored != pending {
		t.Errorf("tenant after the rejected claim = %#v, want it still pending %#v", stored, pending)
	}
}

func TestPostgresTenantRepositoryPendingTenantHasNoSubdomain(t *testing.T) {
	repository := newTestRepository(t)
	pending := newPendingTenant(t, repository, "00000000-0000-0000-0000-000000000001", "tenant-001")

	_, err := testDB.Exec(`UPDATE tenants SET subdomain = 'acme' WHERE id = $1`, pending.ID())

	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.ConstraintName != "tenants_subdomain_check" {
		t.Errorf("giving a pending_owner tenant a subdomain error = %v, want a violation of tenants_subdomain_check", err)
	}
}

func TestPostgresTenantRepositoryOwnedTenantHasSubdomain(t *testing.T) {
	repository := newTestRepository(t)

	owned := newTenant(t, "00000000-0000-0000-0000-000000000001", "tenant-001", "Acme", false)
	if err := repository.CreateTenant(context.Background(), owned); err != nil {
		t.Fatalf("CreateTenant() error = %v", err)
	}

	_, err := testDB.Exec(`UPDATE tenants SET subdomain = NULL WHERE id = $1`, owned.ID())

	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.ConstraintName != "tenants_subdomain_check" {
		t.Errorf("removing the subdomain of an owned tenant error = %v, want a violation of tenants_subdomain_check", err)
	}

	_, err = testDB.Exec(`INSERT INTO tenants (id, public_id, name, contract_plan, ownership_state, archived) VALUES ($1, 'tenant-002', 'Globex', 'standard', 'owned', false)`, "00000000-0000-0000-0000-000000000002")
	if !errors.As(err, &pgErr) || pgErr.ConstraintName != "tenants_subdomain_check" {
		t.Errorf("inserting an owned tenant without a subdomain error = %v, want a violation of tenants_subdomain_check", err)
	}
}

func newPendingTenant(t *testing.T, repository *PostgresTenantRepository, id, publicID string) domain.Tenant {
	t.Helper()

	_, hash, err := onetimetoken.New()
	if err != nil {
		t.Fatalf("onetimetoken.New() error = %v", err)
	}

	tenant := domain.NewTenant(id, publicID, "Acme", "standard", domain.TenantOwnershipStatePendingOwner, domain.Subdomain{}, false)
	if err := repository.CreatePendingTenant(context.Background(), tenant, domain.OwnershipClaim{TokenHash: hash, ExpiresAt: time.Now().Add(time.Hour)}); err != nil {
		t.Fatalf("CreatePendingTenant(%q) error = %v", publicID, err)
	}

	return tenant
}

func mustParseSubdomain(t *testing.T, s string) domain.Subdomain {
	t.Helper()

	subdomain, err := domain.ParseSubdomain(s)
	if err != nil {
		t.Fatalf("ParseSubdomain(%q) error = %v", s, err)
	}

	return subdomain
}

func TestPostgresTenantRepositoryUpdateTenant(t *testing.T) {
	repository := newTestRepository(t)
	ctx := context.Background()

	tenant := newTenant(t, "00000000-0000-0000-0000-000000000001", "tenant-001", "Acme", false)
	if err := repository.CreateTenant(ctx, tenant); err != nil {
		t.Fatalf("CreateTenant() error = %v", err)
	}

	updated, err := tenant.ChangeContractPlan("enterprise").Archive()
	if err != nil {
		t.Fatalf("Archive() error = %v", err)
	}

	if err := repository.UpdateTenant(ctx, updated); err != nil {
		t.Fatalf("UpdateTenant() error = %v", err)
	}

	got, err := repository.FindTenantByID(ctx, tenant.ID())
	if err != nil {
		t.Fatalf("FindTenantByID() after update error = %v", err)
	}

	if got != updated {
		t.Errorf("updated tenant = %#v, want %#v", got, updated)
	}

	missing := newTenant(t, "00000000-0000-0000-0000-000000000099", "tenant-099", "Missing", false)
	if err := repository.UpdateTenant(ctx, missing); !errors.Is(err, repositorypkg.ErrTenantNotFound) {
		t.Errorf("UpdateTenant(unknown) error = %v, want %v", err, repositorypkg.ErrTenantNotFound)
	}

	// The administrative write never touches the ownership columns, so a
	// pending_owner tenant keeps its state and its unconsumed claim.
	expiresAt := time.Date(2026, 8, 21, 12, 0, 0, 0, time.UTC)

	token, hash, err := onetimetoken.New()
	if err != nil {
		t.Fatalf("onetimetoken.New() error = %v", err)
	}

	pending := domain.NewTenant("00000000-0000-0000-0000-000000000002", "tenant-002", "Pending", "standard", domain.TenantOwnershipStatePendingOwner, domain.Subdomain{}, false)
	if err := repository.CreatePendingTenant(ctx, pending, domain.OwnershipClaim{TokenHash: hash, ExpiresAt: expiresAt}); err != nil {
		t.Fatalf("CreatePendingTenant() error = %v", err)
	}

	if err := repository.UpdateTenant(ctx, pending.ChangeContractPlan("enterprise")); err != nil {
		t.Fatalf("UpdateTenant(pending) error = %v", err)
	}

	storedPending, claim, err := repository.FindTenantByPublicIDForUpdate(ctx, pending.PublicID())
	if err != nil {
		t.Fatalf("FindTenantByPublicIDForUpdate() after update error = %v", err)
	}

	if got, want := storedPending.OwnershipState(), domain.TenantOwnershipStatePendingOwner; got != want {
		t.Errorf("OwnershipState() after update = %v, want %v", got, want)
	}

	if !claim.TokenHash.Matches(token) || !claim.ExpiresAt.Equal(expiresAt) {
		t.Errorf("claim after update = %#v, want hash of the token expiring at %v", claim, expiresAt)
	}
}
