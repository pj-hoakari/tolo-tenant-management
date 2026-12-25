//go:generate go tool mockgen -source=../repository/tenant.go -destination=mock_tenant_repository_test.go -package=application_test

package application_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	internaljwt "github.com/pj-hoakari/internal-jwt-handling"
	"github.com/pj-hoakari/tolo-tenant-management/internal/onetimetoken"
	relationdomain "github.com/pj-hoakari/tolo-tenant-management/internal/relation/domain"
	"github.com/pj-hoakari/tolo-tenant-management/internal/tenant/application"
	"github.com/pj-hoakari/tolo-tenant-management/internal/tenant/domain"
	"github.com/pj-hoakari/tolo-tenant-management/internal/tenant/repository"
	"github.com/pj-hoakari/tolo-tenant-management/internal/tenantctx"
	"go.uber.org/mock/gomock"
)

// withTenant returns a context carrying verified claims that authenticate the
// given tenant, as the transport interceptor would.
func withTenant(ctx context.Context, tenantPublicID string) context.Context {
	return internaljwt.ContextWithClaims(ctx, internaljwt.Claims{TenantPublicID: tenantPublicID})
}

// withSubject returns a context carrying verified claims that authenticate the
// given subject but no tenant.
func withSubject(ctx context.Context, subject string) context.Context {
	return internaljwt.ContextWithClaims(ctx, internaljwt.Claims{
		RegisteredClaims: jwt.RegisteredClaims{Subject: subject},
	})
}

func withTenantSubject(ctx context.Context, tenantPublicID, subject string) context.Context {
	return internaljwt.ContextWithClaims(ctx, internaljwt.Claims{
		TenantPublicID:   tenantPublicID,
		RegisteredClaims: jwt.RegisteredClaims{Subject: subject},
	})
}

// passthroughTransactor runs the unit of work directly; the repository mocks
// do not observe transactions.
type passthroughTransactor struct{}

func (passthroughTransactor) WithinTransaction(ctx context.Context, fn func(context.Context) error) error {
	return fn(ctx)
}

// membershipRecorder records owner memberships and can be made to fail.
type membershipRecorder struct {
	err         error
	tenantID    string
	userID      string
	displayName relationdomain.DisplayName
	calls       int
	eventID     string
	role        relationdomain.Role
	grants      int
}

func (r *membershipRecorder) AddOwner(_ context.Context, tenantID, userID string, displayName relationdomain.DisplayName) error {
	r.calls++
	r.tenantID, r.userID, r.displayName = tenantID, userID, displayName

	return r.err
}

func (r *membershipRecorder) GrantEventRole(_ context.Context, eventID, userID string, role relationdomain.Role) (relationdomain.Membership, error) {
	r.grants++
	r.eventID, r.userID, r.role = eventID, userID, role

	return relationdomain.Membership{}, r.err
}

// permissionStub stands in for the relation side's current-permission check.
type permissionStub struct {
	err        error
	tenantID   string
	scope      string
	calls      int
	allowed    bool
	role       relationdomain.Role
	notMember  bool
	staff      bool
	eventRoles []relationdomain.EventRole
}

func (s *permissionStub) Allowed(_ context.Context, tenantID, scope string) (bool, error) {
	s.calls++
	s.tenantID, s.scope = tenantID, scope

	return s.allowed, s.err
}

func (s *permissionStub) CurrentRole(_ context.Context, tenantID string) (relationdomain.Role, bool, error) {
	s.tenantID = tenantID

	return s.role, !s.notMember, s.err
}

func (s *permissionStub) CurrentMembership(_ context.Context, tenantID string) (relationdomain.Membership, bool, error) {
	role := relationdomain.RoleOwner
	if s.staff {
		role = relationdomain.RoleStaff
	}

	return relationdomain.NewMembership("user-id", tenantID, "tenant-public-id", role, relationdomain.DisplayName{}, time.Time{}, s.eventRoles), !s.notMember, s.err
}

func newService(repo *MockTenantRepository, options ...application.Option) *application.TenantService {
	return application.NewTenantService(repo, passthroughTransactor{}, &membershipRecorder{}, &permissionStub{allowed: true}, options...)
}

func TestCreateEvent(t *testing.T) {
	t.Parallel()

	for _, role := range []relationdomain.Role{relationdomain.RoleOwner, relationdomain.RoleStaff} {
		t.Run(role.String(), func(t *testing.T) {
			t.Parallel()

			tenant := domain.NewTenant("tenant-id", "tenant-public-id", "Acme", "standard", domain.TenantOwnershipStateOwned, domain.Subdomain{}, false)
			ctrl := gomock.NewController(t)
			repo := NewMockTenantRepository(ctrl)
			repo.EXPECT().FindTenantByPublicID(gomock.Any(), tenant.PublicID()).Return(tenant, nil)

			var createdEvent domain.Event

			repo.EXPECT().CreateEvent(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, event domain.Event) error {
				createdEvent = event

				return nil
			})

			memberships := &membershipRecorder{}
			permissions := &permissionStub{role: role}
			service := application.NewTenantService(repo, passthroughTransactor{}, memberships, permissions)

			ctx := withTenantSubject(context.Background(), tenant.PublicID(), "user-1")

			event, err := service.CreateEvent(ctx, application.CreateEventInput{
				TenantPublicID: tenant.PublicID(),
				Name:           "Festival",
			})
			if err != nil {
				t.Fatalf("CreateEvent() error = %v", err)
			}

			if got, want := event.TenantID(), tenant.ID(); got != want {
				t.Errorf("TenantID() = %q, want %q", got, want)
			}

			if got, want := event.TenantPublicID(), tenant.PublicID(); got != want {
				t.Errorf("TenantPublicID() = %q, want %q", got, want)
			}

			if got, want := event.Status(), domain.EventStatusDraft; got != want {
				t.Errorf("Status() = %q, want %q", got, want)
			}

			if got, want := createdEvent, event; got != want {
				t.Errorf("created event = %#v, want %#v", got, want)
			}

			if got, want := permissions.tenantID, tenant.ID(); got != want {
				t.Errorf("current role looked up in tenant %q, want %q", got, want)
			}

			if memberships.grants != 1 || memberships.eventID != event.ID() || memberships.userID != "user-1" || memberships.role != role {
				t.Errorf("event role grants = %d (event %q, user %q, role %v), want one %v grant to user-1 on %q", memberships.grants, memberships.eventID, memberships.userID, memberships.role, role, event.ID())
			}
		})
	}
}

func TestCreateEventRejectsCreatorWithoutMembership(t *testing.T) {
	t.Parallel()

	tenant := domain.NewTenant("tenant-id", "tenant-public-id", "Acme", "standard", domain.TenantOwnershipStateOwned, domain.Subdomain{}, false)
	ctrl := gomock.NewController(t)
	repo := NewMockTenantRepository(ctrl)
	repo.EXPECT().FindTenantByPublicID(gomock.Any(), tenant.PublicID()).Return(tenant, nil)

	memberships := &membershipRecorder{}
	service := application.NewTenantService(repo, passthroughTransactor{}, memberships, &permissionStub{notMember: true})

	ctx := withTenantSubject(context.Background(), tenant.PublicID(), "user-1")

	_, err := service.CreateEvent(ctx, application.CreateEventInput{TenantPublicID: tenant.PublicID(), Name: "Festival"})
	if !errors.Is(err, application.ErrCreatorNotMember) {
		t.Fatalf("CreateEvent() error = %v, want %v", err, application.ErrCreatorNotMember)
	}

	if memberships.grants != 0 {
		t.Errorf("event role grants = %d, want none", memberships.grants)
	}
}

func TestCreateEventRequiresTenantID(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	service := newService(NewMockTenantRepository(ctrl))

	ctx := withTenant(context.Background(), "tenant-public-id")

	_, err := service.CreateEvent(ctx, application.CreateEventInput{Name: "Festival"})
	if !errors.Is(err, application.ErrTenantIDRequired) {
		t.Fatalf("CreateEvent() error = %v, want %v", err, application.ErrTenantIDRequired)
	}
}

func TestCreateEventRejectsPendingOwnerTenant(t *testing.T) {
	t.Parallel()

	tenant := domain.NewTenant("tenant-id", "tenant-public-id", "Acme", "standard", domain.TenantOwnershipStatePendingOwner, domain.Subdomain{}, false)
	ctrl := gomock.NewController(t)
	repo := NewMockTenantRepository(ctrl)
	repo.EXPECT().FindTenantByPublicID(gomock.Any(), tenant.PublicID()).Return(tenant, nil)
	service := newService(repo)

	ctx := withTenant(context.Background(), tenant.PublicID())

	_, err := service.CreateEvent(ctx, application.CreateEventInput{TenantPublicID: tenant.PublicID(), Name: "Festival"})
	if !errors.Is(err, application.ErrTenantPendingOwner) {
		t.Fatalf("CreateEvent() error = %v, want %v", err, application.ErrTenantPendingOwner)
	}
}

func TestCreateEventRejectsMissingContextTenant(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	// A tenant-scoped operation cannot proceed without a verified JWT tenant.
	service := newService(NewMockTenantRepository(ctrl))

	_, err := service.CreateEvent(context.Background(), application.CreateEventInput{
		TenantPublicID: "tenant-public-id",
		Name:           "Festival",
	})
	if !errors.Is(err, tenantctx.ErrMissing) {
		t.Fatalf("CreateEvent() error = %v, want %v", err, tenantctx.ErrMissing)
	}
}

func TestCreateEventRejectsMismatchedRequestTenant(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	// The requested tenant differs from the authenticated one, so the use case
	// refuses before touching the repository.
	service := newService(NewMockTenantRepository(ctrl))

	ctx := withTenant(context.Background(), "tenant-public-id")

	_, err := service.CreateEvent(ctx, application.CreateEventInput{
		TenantPublicID: "other-tenant-public-id",
		Name:           "Festival",
	})
	if !errors.Is(err, tenantctx.ErrMismatch) {
		t.Fatalf("CreateEvent() error = %v, want %v", err, tenantctx.ErrMismatch)
	}
}

func TestTransitionEventStatusRejectsMismatchedContextTenant(t *testing.T) {
	t.Parallel()

	event := domain.NewEvent("event-id", "event-public-id", "tenant-id", "tenant-public-id", "Festival", domain.EventStatusDraft)
	ctrl := gomock.NewController(t)
	repo := NewMockTenantRepository(ctrl)
	repo.EXPECT().FindEventByPublicID(gomock.Any(), event.PublicID()).Return(event, nil)
	service := newService(repo)

	ctx := withTenant(context.Background(), "other-tenant-public-id")

	_, err := service.TransitionEventStatus(ctx, application.TransitionEventStatusInput{
		EventPublicID: event.PublicID(),
		To:            domain.EventStatusOpen,
	})
	if !errors.Is(err, tenantctx.ErrMismatch) {
		t.Fatalf("TransitionEventStatus() error = %v, want %v", err, tenantctx.ErrMismatch)
	}
}

func TestTransitionEventStatus(t *testing.T) {
	t.Parallel()

	event := domain.NewEvent("event-id", "event-public-id", "tenant-id", "tenant-public-id", "Festival", domain.EventStatusDraft)
	ctrl := gomock.NewController(t)
	repo := NewMockTenantRepository(ctrl)
	repo.EXPECT().FindEventByPublicID(gomock.Any(), event.PublicID()).Return(event, nil)

	var updatedEventFromRepository domain.Event

	repo.EXPECT().UpdateEventStatus(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, updatedEvent domain.Event) error {
		updatedEventFromRepository = updatedEvent

		return nil
	})
	service := newService(repo)

	ctx := withTenant(context.Background(), event.TenantPublicID())

	updatedEvent, err := service.TransitionEventStatus(ctx, application.TransitionEventStatusInput{
		EventPublicID: event.PublicID(),
		To:            domain.EventStatusOpen,
	})
	if err != nil {
		t.Fatalf("TransitionEventStatus() error = %v", err)
	}

	if got, want := updatedEvent.Status(), domain.EventStatusOpen; got != want {
		t.Errorf("updated status = %q, want %q", got, want)
	}

	if got, want := updatedEventFromRepository, updatedEvent; got != want {
		t.Errorf("updated event = %#v, want %#v", got, want)
	}
}

func TestTransitionEventStatusValidatesInput(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	service := newService(NewMockTenantRepository(ctrl))
	ctx := withTenant(context.Background(), "tenant-public-id")

	_, err := service.TransitionEventStatus(ctx, application.TransitionEventStatusInput{To: domain.EventStatusOpen})
	if !errors.Is(err, application.ErrEventIDRequired) {
		t.Errorf("TransitionEventStatus() error = %v, want %v", err, application.ErrEventIDRequired)
	}

	_, err = service.TransitionEventStatus(ctx, application.TransitionEventStatusInput{EventPublicID: "event-public-id"})
	if !errors.Is(err, application.ErrEventStatusRequired) {
		t.Errorf("TransitionEventStatus() error = %v, want %v", err, application.ErrEventStatusRequired)
	}
}

func TestGetEvent(t *testing.T) {
	t.Parallel()

	event := domain.NewEvent("event-id", "event-public-id", "tenant-id", "tenant-public-id", "Festival", domain.EventStatusDraft)
	ctrl := gomock.NewController(t)
	repository := NewMockTenantRepository(ctrl)
	repository.EXPECT().FindEventByPublicID(gomock.Any(), event.PublicID()).Return(event, nil)
	service := newService(repository)

	ctx := withTenant(context.Background(), event.TenantPublicID())

	found, err := service.GetEvent(ctx, "", event.PublicID())
	if err != nil {
		t.Fatalf("GetEvent() error = %v", err)
	}

	if got, want := found, event; got != want {
		t.Errorf("GetEvent() = %#v, want %#v", got, want)
	}
}

func TestGetEventEnforcesTenantBoundary(t *testing.T) {
	t.Parallel()

	event := domain.NewEvent("event-id", "event-public-id", "tenant-id", "tenant-public-id", "Festival", domain.EventStatusDraft)

	tests := []struct {
		name string
		ctx  context.Context
		want error
	}{
		{name: "other tenant", ctx: withTenant(context.Background(), "other-tenant-public-id"), want: tenantctx.ErrMismatch},
		{name: "no tenant context", ctx: context.Background(), want: tenantctx.ErrMissing},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			ctrl := gomock.NewController(t)
			repository := NewMockTenantRepository(ctrl)
			repository.EXPECT().FindEventByPublicID(gomock.Any(), event.PublicID()).Return(event, nil)
			service := newService(repository)

			if _, err := service.GetEvent(tt.ctx, "", event.PublicID()); !errors.Is(err, tt.want) {
				t.Fatalf("GetEvent() error = %v, want %v", err, tt.want)
			}
		})
	}
}

func TestListEvents(t *testing.T) {
	t.Parallel()

	tenant := domain.NewTenant("tenant-id", "tenant-public-id", "Acme", "standard", domain.TenantOwnershipStateOwned, domain.Subdomain{}, false)
	events := []domain.Event{
		domain.NewEvent("event-1", "event-public-id-1", tenant.ID(), tenant.PublicID(), "Festival 1", domain.EventStatusDraft),
		domain.NewEvent("event-2", "event-public-id-2", tenant.ID(), tenant.PublicID(), "Festival 2", domain.EventStatusDraft),
	}

	for _, includeArchived := range []bool{false, true} {
		t.Run(fmt.Sprintf("include archived = %t", includeArchived), func(t *testing.T) {
			t.Parallel()

			// The caller's flag reaches the repository unchanged, and the
			// listing is always capped at the limit the spec sets.
			wantFilter := repository.ListEventsFilter{IncludeArchived: includeArchived, Limit: repository.MaxListEvents}

			ctrl := gomock.NewController(t)
			repo := NewMockTenantRepository(ctrl)
			repo.EXPECT().FindTenantByPublicID(gomock.Any(), tenant.PublicID()).Return(tenant, nil)
			repo.EXPECT().ListEventsByTenantID(gomock.Any(), tenant.ID(), wantFilter).Return(events, nil)
			service := newService(repo)

			ctx := withTenant(context.Background(), tenant.PublicID())

			got, err := service.ListEvents(ctx, tenant.PublicID(), includeArchived)
			if err != nil {
				t.Fatalf("ListEvents() error = %v", err)
			}

			if want := events; !slices.Equal(got, want) {
				t.Errorf("ListEvents() = %#v, want %#v", got, want)
			}
		})
	}
}

func TestListEventsForStaff(t *testing.T) {
	t.Parallel()

	tenant := domain.NewTenant("tenant-id", "tenant-public-id", "Acme", "standard", domain.TenantOwnershipStateOwned, domain.Subdomain{}, false)
	assigned := domain.NewEvent("event-1", "event-public-id-1", tenant.ID(), tenant.PublicID(), "Festival 1", domain.EventStatusDraft)

	t.Run("assigned events only", func(t *testing.T) {
		t.Parallel()

		ctrl := gomock.NewController(t)
		repo := NewMockTenantRepository(ctrl)
		repo.EXPECT().FindTenantByPublicID(gomock.Any(), tenant.PublicID()).Return(tenant, nil)

		wantFilter := repository.ListEventsFilter{Limit: repository.MaxListEvents, EventIDs: []string{assigned.ID()}}
		repo.EXPECT().ListEventsByTenantID(gomock.Any(), tenant.ID(), wantFilter).Return([]domain.Event{assigned}, nil)
		permissions := &permissionStub{staff: true, eventRoles: []relationdomain.EventRole{relationdomain.NewEventRole(assigned.ID(), assigned.PublicID(), relationdomain.RoleStaff)}}
		service := application.NewTenantService(repo, passthroughTransactor{}, &membershipRecorder{}, permissions)

		got, err := service.ListEvents(withTenant(context.Background(), tenant.PublicID()), tenant.PublicID(), false)
		if err != nil {
			t.Fatalf("ListEvents() error = %v", err)
		}

		if want := []domain.Event{assigned}; !slices.Equal(got, want) {
			t.Errorf("ListEvents() = %#v, want %#v", got, want)
		}
	})

	t.Run("no event roles", func(t *testing.T) {
		t.Parallel()

		ctrl := gomock.NewController(t)
		repo := NewMockTenantRepository(ctrl)
		repo.EXPECT().FindTenantByPublicID(gomock.Any(), tenant.PublicID()).Return(tenant, nil)
		service := application.NewTenantService(repo, passthroughTransactor{}, &membershipRecorder{}, &permissionStub{staff: true})

		got, err := service.ListEvents(withTenant(context.Background(), tenant.PublicID()), tenant.PublicID(), false)
		if err != nil {
			t.Fatalf("ListEvents() error = %v", err)
		}

		if len(got) != 0 {
			t.Errorf("ListEvents() = %#v, want none", got)
		}
	})

	t.Run("not a member", func(t *testing.T) {
		t.Parallel()

		ctrl := gomock.NewController(t)
		repo := NewMockTenantRepository(ctrl)
		repo.EXPECT().FindTenantByPublicID(gomock.Any(), tenant.PublicID()).Return(tenant, nil)
		service := application.NewTenantService(repo, passthroughTransactor{}, &membershipRecorder{}, &permissionStub{notMember: true})

		_, err := service.ListEvents(withTenant(context.Background(), tenant.PublicID()), tenant.PublicID(), false)
		if !errors.Is(err, application.ErrPermissionDenied) {
			t.Fatalf("ListEvents() error = %v, want %v", err, application.ErrPermissionDenied)
		}
	})
}

func TestTransitionEventStatusRequiresOwnerOrEventRole(t *testing.T) {
	t.Parallel()

	event := domain.NewEvent("event-id", "event-public-id", "tenant-id", "tenant-public-id", "Festival", domain.EventStatusDraft)
	otherRole := relationdomain.NewEventRole("other-event-id", "other-event-public-id", relationdomain.RoleStaff)
	ownRole := relationdomain.NewEventRole(event.ID(), event.PublicID(), relationdomain.RoleStaff)

	tests := []struct {
		name        string
		permissions *permissionStub
		wantErr     error
	}{
		{name: "staff with the event role", permissions: &permissionStub{staff: true, eventRoles: []relationdomain.EventRole{otherRole, ownRole}}},
		{name: "staff without the event role", permissions: &permissionStub{staff: true, eventRoles: []relationdomain.EventRole{otherRole}}, wantErr: application.ErrPermissionDenied},
		{name: "owner without the event role", permissions: &permissionStub{}},
		{name: "not a member", permissions: &permissionStub{notMember: true}, wantErr: application.ErrPermissionDenied},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			ctrl := gomock.NewController(t)
			repo := NewMockTenantRepository(ctrl)
			repo.EXPECT().FindEventByPublicID(gomock.Any(), event.PublicID()).Return(event, nil)

			if tt.wantErr == nil {
				repo.EXPECT().UpdateEventStatus(gomock.Any(), gomock.Any()).Return(nil)
			}

			service := application.NewTenantService(repo, passthroughTransactor{}, &membershipRecorder{}, tt.permissions)

			_, err := service.TransitionEventStatus(withTenant(context.Background(), event.TenantPublicID()), application.TransitionEventStatusInput{
				EventPublicID: event.PublicID(),
				To:            domain.EventStatusOpen,
			})
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("TransitionEventStatus() error = %v, want %v", err, tt.wantErr)
			}
		})
	}
}

func TestUpdateEvent(t *testing.T) {
	t.Parallel()

	startsAt := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
	endsAt := time.Date(2026, 12, 20, 18, 0, 0, 0, time.UTC)

	described, err := domain.NewEvent("event-id", "event-public-id", "tenant-id", "tenant-public-id", "Festival", domain.EventStatusOpen).
		Revise("Festival", "Hall A", startsAt, endsAt)
	if err != nil {
		t.Fatalf("Revise() error = %v", err)
	}

	tests := []struct {
		name  string
		input application.UpdateEventInput
	}{
		{name: "replaces every detail", input: application.UpdateEventInput{EventPublicID: described.PublicID(), Name: "Winter Festival", VenueName: "Hall B", StartsAt: startsAt.Add(time.Hour), EndsAt: endsAt.Add(time.Hour)}},
		{name: "clears omitted details", input: application.UpdateEventInput{EventPublicID: described.PublicID(), Name: "Winter Festival"}},
		{name: "keeps an open-ended schedule", input: application.UpdateEventInput{EventPublicID: described.PublicID(), Name: "Festival", StartsAt: startsAt}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			ctrl := gomock.NewController(t)
			repo := NewMockTenantRepository(ctrl)
			repo.EXPECT().FindEventByPublicID(gomock.Any(), described.PublicID()).Return(described, nil)

			var stored domain.Event

			repo.EXPECT().UpdateEventDetails(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, event domain.Event) error {
				stored = event

				return nil
			})

			updated, err := newService(repo).UpdateEvent(withTenant(context.Background(), described.TenantPublicID()), tt.input)
			if err != nil {
				t.Fatalf("UpdateEvent() error = %v", err)
			}

			if updated.Name() != tt.input.Name || updated.VenueName() != tt.input.VenueName || !updated.StartsAt().Equal(tt.input.StartsAt) || !updated.EndsAt().Equal(tt.input.EndsAt) {
				t.Errorf("updated details = (%q, %q, %v, %v), want (%q, %q, %v, %v)", updated.Name(), updated.VenueName(), updated.StartsAt(), updated.EndsAt(), tt.input.Name, tt.input.VenueName, tt.input.StartsAt, tt.input.EndsAt)
			}

			if updated.Status() != described.Status() {
				t.Errorf("status = %v, want unchanged %v", updated.Status(), described.Status())
			}

			if stored != updated {
				t.Errorf("stored event = %#v, want %#v", stored, updated)
			}
		})
	}
}

func TestUpdateEventRejects(t *testing.T) {
	t.Parallel()

	event := domain.NewEvent("event-id", "event-public-id", "tenant-id", "tenant-public-id", "Festival", domain.EventStatusDraft)
	archived := domain.NewEvent("event-id", "event-public-id", "tenant-id", "tenant-public-id", "Festival", domain.EventStatusArchived)
	otherRole := relationdomain.NewEventRole("other-event-id", "other-event-public-id", relationdomain.RoleStaff)
	ownRole := relationdomain.NewEventRole(event.ID(), event.PublicID(), relationdomain.RoleStaff)
	startsAt := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)

	tests := []struct {
		name        string
		stored      domain.Event
		permissions *permissionStub
		input       application.UpdateEventInput
		wantErr     error
	}{
		{name: "missing event ID", input: application.UpdateEventInput{Name: "Festival"}, wantErr: application.ErrEventIDRequired},
		{name: "missing name", input: application.UpdateEventInput{EventPublicID: event.PublicID()}, wantErr: application.ErrEventNameRequired},
		{name: "staff without the event role", stored: event, permissions: &permissionStub{staff: true, eventRoles: []relationdomain.EventRole{otherRole}}, input: application.UpdateEventInput{EventPublicID: event.PublicID(), Name: "Festival"}, wantErr: application.ErrPermissionDenied},
		{name: "not a member", stored: event, permissions: &permissionStub{notMember: true}, input: application.UpdateEventInput{EventPublicID: event.PublicID(), Name: "Festival"}, wantErr: application.ErrPermissionDenied},
		{name: "archived event", stored: archived, permissions: &permissionStub{staff: true, eventRoles: []relationdomain.EventRole{ownRole}}, input: application.UpdateEventInput{EventPublicID: event.PublicID(), Name: "Festival"}, wantErr: repository.ErrEventArchived},
		{name: "ends before it starts", stored: event, permissions: &permissionStub{}, input: application.UpdateEventInput{EventPublicID: event.PublicID(), Name: "Festival", StartsAt: startsAt, EndsAt: startsAt.Add(-time.Minute)}, wantErr: domain.ErrEventEndsBeforeStart},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			ctrl := gomock.NewController(t)
			repo := NewMockTenantRepository(ctrl)

			if tt.permissions != nil {
				repo.EXPECT().FindEventByPublicID(gomock.Any(), event.PublicID()).Return(tt.stored, nil)
			}

			permissions := tt.permissions
			if permissions == nil {
				permissions = &permissionStub{}
			}

			service := application.NewTenantService(repo, passthroughTransactor{}, &membershipRecorder{}, permissions)

			_, err := service.UpdateEvent(withTenant(context.Background(), event.TenantPublicID()), tt.input)
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("UpdateEvent() error = %v, want %v", err, tt.wantErr)
			}
		})
	}
}

func TestCreateEventStoresDetails(t *testing.T) {
	t.Parallel()

	tenant := domain.NewTenant("tenant-id", "tenant-public-id", "Acme", "standard", domain.TenantOwnershipStateOwned, domain.Subdomain{}, false)
	startsAt := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
	ctx := withTenantSubject(context.Background(), tenant.PublicID(), "user-1")

	t.Run("stores the venue and the schedule", func(t *testing.T) {
		t.Parallel()

		ctrl := gomock.NewController(t)
		repo := NewMockTenantRepository(ctrl)
		repo.EXPECT().FindTenantByPublicID(gomock.Any(), tenant.PublicID()).Return(tenant, nil)

		var stored domain.Event

		repo.EXPECT().CreateEvent(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, event domain.Event) error {
			stored = event

			return nil
		})

		_, err := newService(repo).CreateEvent(ctx, application.CreateEventInput{TenantPublicID: tenant.PublicID(), Name: "Festival", VenueName: "Hall A", StartsAt: startsAt, EndsAt: startsAt.Add(8 * time.Hour)})
		if err != nil {
			t.Fatalf("CreateEvent() error = %v", err)
		}

		if stored.VenueName() != "Hall A" || !stored.StartsAt().Equal(startsAt) || !stored.EndsAt().Equal(startsAt.Add(8*time.Hour)) {
			t.Errorf("stored details = (%q, %v, %v), want (Hall A, %v, %v)", stored.VenueName(), stored.StartsAt(), stored.EndsAt(), startsAt, startsAt.Add(8*time.Hour))
		}
	})

	t.Run("rejects an end before the start", func(t *testing.T) {
		t.Parallel()

		ctrl := gomock.NewController(t)
		repo := NewMockTenantRepository(ctrl)
		repo.EXPECT().FindTenantByPublicID(gomock.Any(), tenant.PublicID()).Return(tenant, nil)

		_, err := newService(repo).CreateEvent(ctx, application.CreateEventInput{TenantPublicID: tenant.PublicID(), Name: "Festival", StartsAt: startsAt, EndsAt: startsAt.Add(-time.Hour)})
		if !errors.Is(err, domain.ErrEventEndsBeforeStart) {
			t.Fatalf("CreateEvent() error = %v, want %v", err, domain.ErrEventEndsBeforeStart)
		}
	})
}

func TestListEventsCapMatchesTheSpec(t *testing.T) {
	t.Parallel()

	if got, want := repository.MaxListEvents, 1000; got != want {
		t.Errorf("MaxListEvents = %d, want %d", got, want)
	}
}

func TestListEventsRejectsMismatchedRequestTenant(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	service := newService(NewMockTenantRepository(ctrl))

	ctx := withTenant(context.Background(), "tenant-public-id")

	_, err := service.ListEvents(ctx, "other-tenant-public-id", false)
	if !errors.Is(err, tenantctx.ErrMismatch) {
		t.Fatalf("ListEvents() error = %v, want %v", err, tenantctx.ErrMismatch)
	}
}

func TestStartTenantRegistration(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 8, 21, 12, 0, 0, 0, time.UTC)
	ctrl := gomock.NewController(t)
	repo := NewMockTenantRepository(ctrl)

	var (
		createdTenant domain.Tenant
		createdClaim  domain.OwnershipClaim
	)

	gomock.InOrder(
		// Expired registrations are swept before the new one is stored.
		repo.EXPECT().DeleteExpiredPendingTenants(gomock.Any(), now).Return(int64(0), nil),
		repo.EXPECT().CreatePendingTenant(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, tenant domain.Tenant, claim domain.OwnershipClaim) error {
			createdTenant, createdClaim = tenant, claim

			return nil
		}),
	)
	service := newService(repo, application.WithClock(func() time.Time { return now }), application.WithOwnershipClaimTTL(time.Hour))

	registration, err := service.StartTenantRegistration(context.Background(), application.StartTenantRegistrationInput{Name: "Acme", ContractPlan: "standard"})
	if err != nil {
		t.Fatalf("StartTenantRegistration() error = %v", err)
	}

	if got, want := registration.Tenant, createdTenant; got != want {
		t.Errorf("registration tenant = %#v, want stored %#v", got, want)
	}

	if got, want := createdTenant.OwnershipState(), domain.TenantOwnershipStatePendingOwner; got != want {
		t.Errorf("OwnershipState() = %v, want %v", got, want)
	}

	if !createdClaim.TokenHash.Matches(registration.ClaimToken) {
		t.Error("stored token hash does not match the returned claim token")
	}

	if got, want := registration.ExpiresAt, now.Add(time.Hour); !got.Equal(want) {
		t.Errorf("ExpiresAt = %v, want %v", got, want)
	}

	if got, want := createdClaim.ExpiresAt, registration.ExpiresAt; !got.Equal(want) {
		t.Errorf("stored ExpiresAt = %v, want %v", got, want)
	}
}

func TestStartTenantRegistrationValidatesInput(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	service := newService(NewMockTenantRepository(ctrl))

	_, err := service.StartTenantRegistration(context.Background(), application.StartTenantRegistrationInput{ContractPlan: "standard"})
	if !errors.Is(err, application.ErrTenantNameRequired) {
		t.Errorf("StartTenantRegistration() error = %v, want %v", err, application.ErrTenantNameRequired)
	}

	_, err = service.StartTenantRegistration(context.Background(), application.StartTenantRegistrationInput{Name: "Acme"})
	if !errors.Is(err, application.ErrTenantContractPlanRequired) {
		t.Errorf("StartTenantRegistration() error = %v, want %v", err, application.ErrTenantContractPlanRequired)
	}
}

func TestClaimTenantOwnership(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 8, 21, 12, 0, 0, 0, time.UTC)

	token, hash, err := onetimetoken.New()
	if err != nil {
		t.Fatalf("onetimetoken.New() error = %v", err)
	}

	pending := domain.NewTenant("tenant-id", "tenant-public-id", "Acme", "standard", domain.TenantOwnershipStatePendingOwner, domain.Subdomain{}, false)
	claim := domain.OwnershipClaim{TokenHash: hash, ExpiresAt: now.Add(time.Hour)}
	ctrl := gomock.NewController(t)
	repo := NewMockTenantRepository(ctrl)
	memberships := &membershipRecorder{}

	var marked domain.Tenant

	gomock.InOrder(
		repo.EXPECT().FindTenantByPublicIDForUpdate(gomock.Any(), pending.PublicID()).Return(pending, claim, nil),
		repo.EXPECT().MarkTenantOwned(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, tenant domain.Tenant) error {
			marked = tenant

			if memberships.calls != 1 {
				t.Error("MarkTenantOwned() called before the owner membership was recorded")
			}

			return nil
		}),
	)
	service := application.NewTenantService(repo, passthroughTransactor{}, memberships, &permissionStub{allowed: true}, application.WithClock(func() time.Time { return now }))

	ctx := withSubject(context.Background(), "user-1")

	owned, err := service.ClaimTenantOwnership(ctx, application.ClaimTenantOwnershipInput{TenantPublicID: pending.PublicID(), ClaimToken: token, Subdomain: "acme", DisplayName: " Hanako "})
	if err != nil {
		t.Fatalf("ClaimTenantOwnership() error = %v", err)
	}

	if got, want := owned.OwnershipState(), domain.TenantOwnershipStateOwned; got != want {
		t.Errorf("OwnershipState() = %v, want %v", got, want)
	}

	if got, want := owned.Subdomain().String(), "acme"; got != want {
		t.Errorf("Subdomain() = %q, want %q", got, want)
	}

	if got, want := marked, owned; got != want {
		t.Errorf("marked tenant = %#v, want %#v", got, want)
	}

	if memberships.tenantID != pending.ID() || memberships.userID != "user-1" {
		t.Errorf("owner membership = (%q, %q), want (%q, %q)", memberships.tenantID, memberships.userID, pending.ID(), "user-1")
	}

	if got, want := memberships.displayName.String(), "Hanako"; got != want {
		t.Errorf("owner display name = %q, want %q", got, want)
	}
}

func TestClaimTenantOwnershipRejections(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 8, 21, 12, 0, 0, 0, time.UTC)

	token, hash, err := onetimetoken.New()
	if err != nil {
		t.Fatalf("onetimetoken.New() error = %v", err)
	}

	pending := domain.NewTenant("tenant-id", "tenant-public-id", "Acme", "standard", domain.TenantOwnershipStatePendingOwner, domain.Subdomain{}, false)
	owned := domain.NewTenant("tenant-id", "tenant-public-id", "Acme", "standard", domain.TenantOwnershipStateOwned, domain.Subdomain{}, false)
	live := domain.OwnershipClaim{TokenHash: hash, ExpiresAt: now.Add(time.Hour)}
	subject := withSubject(context.Background(), "user-1")

	tests := []struct {
		name        string
		ctx         context.Context
		tenant      domain.Tenant
		claim       domain.OwnershipClaim
		token       string
		subdomain   string
		displayName string
		lookup      bool
		want        error
	}{
		{name: "wrong token", ctx: subject, tenant: pending, claim: live, token: token + "x", subdomain: "acme", displayName: "Hanako", lookup: true, want: application.ErrOwnershipClaimRejected},
		{name: "expired claim", ctx: subject, tenant: pending, claim: domain.OwnershipClaim{TokenHash: hash, ExpiresAt: now}, token: token, subdomain: "acme", displayName: "Hanako", lookup: true, want: application.ErrOwnershipClaimRejected},
		{name: "already owned", ctx: subject, tenant: owned, claim: domain.OwnershipClaim{}, token: token, subdomain: "acme", displayName: "Hanako", lookup: true, want: application.ErrOwnershipClaimRejected},
		{name: "no subject", ctx: context.Background(), tenant: pending, claim: live, token: token, subdomain: "acme", displayName: "Hanako", lookup: false, want: tenantctx.ErrSubjectMissing},
		{name: "no token", ctx: subject, tenant: pending, claim: live, token: "", subdomain: "acme", displayName: "Hanako", lookup: false, want: application.ErrOwnershipClaimTokenRequired},
		{name: "no subdomain", ctx: subject, tenant: pending, claim: live, token: token, subdomain: "", displayName: "Hanako", lookup: false, want: domain.ErrInvalidSubdomain},
		{name: "invalid subdomain", ctx: subject, tenant: pending, claim: live, token: token, subdomain: "www", displayName: "Hanako", lookup: false, want: domain.ErrInvalidSubdomain},
		{name: "no display name", ctx: subject, tenant: pending, claim: live, token: token, subdomain: "acme", displayName: " ", lookup: false, want: relationdomain.ErrDisplayNameRequired},
		{name: "display name too long", ctx: subject, tenant: pending, claim: live, token: token, subdomain: "acme", displayName: strings.Repeat("a", 65), lookup: false, want: relationdomain.ErrDisplayNameTooLong},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			ctrl := gomock.NewController(t)
			repo := NewMockTenantRepository(ctrl)
			memberships := &membershipRecorder{}

			if tt.lookup {
				repo.EXPECT().FindTenantByPublicIDForUpdate(gomock.Any(), pending.PublicID()).Return(tt.tenant, tt.claim, nil)
			}

			service := application.NewTenantService(repo, passthroughTransactor{}, memberships, &permissionStub{allowed: true}, application.WithClock(func() time.Time { return now }))

			_, err := service.ClaimTenantOwnership(tt.ctx, application.ClaimTenantOwnershipInput{TenantPublicID: pending.PublicID(), ClaimToken: tt.token, Subdomain: tt.subdomain, DisplayName: tt.displayName})
			if !errors.Is(err, tt.want) {
				t.Fatalf("ClaimTenantOwnership() error = %v, want %v", err, tt.want)
			}

			if memberships.calls != 0 {
				t.Errorf("owner membership recorded %d times on a rejected claim, want 0", memberships.calls)
			}
		})
	}
}

func TestClaimTenantOwnershipDoesNotMarkOwnedWhenMembershipFails(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 8, 21, 12, 0, 0, 0, time.UTC)

	token, hash, err := onetimetoken.New()
	if err != nil {
		t.Fatalf("onetimetoken.New() error = %v", err)
	}

	pending := domain.NewTenant("tenant-id", "tenant-public-id", "Acme", "standard", domain.TenantOwnershipStatePendingOwner, domain.Subdomain{}, false)
	ctrl := gomock.NewController(t)
	repo := NewMockTenantRepository(ctrl)
	repo.EXPECT().FindTenantByPublicIDForUpdate(gomock.Any(), pending.PublicID()).Return(pending, domain.OwnershipClaim{TokenHash: hash, ExpiresAt: now.Add(time.Hour)}, nil)
	// MarkTenantOwned must not be called: the transaction fails before it.
	errStore := errors.New("membership store down")
	service := application.NewTenantService(repo, passthroughTransactor{}, &membershipRecorder{err: errStore}, &permissionStub{allowed: true}, application.WithClock(func() time.Time { return now }))

	_, err = service.ClaimTenantOwnership(withSubject(context.Background(), "user-1"), application.ClaimTenantOwnershipInput{TenantPublicID: pending.PublicID(), ClaimToken: token, Subdomain: "acme", DisplayName: "Hanako"})
	if !errors.Is(err, errStore) {
		t.Fatalf("ClaimTenantOwnership() error = %v, want %v", err, errStore)
	}
}

func TestChangeTenantContract(t *testing.T) {
	t.Parallel()

	tenant := domain.NewTenant("tenant-id", "tenant-public-id", "Acme", "standard", domain.TenantOwnershipStateOwned, domain.Subdomain{}, false)
	ctrl := gomock.NewController(t)
	repo := NewMockTenantRepository(ctrl)
	permissions := &permissionStub{allowed: true}

	var stored domain.Tenant

	gomock.InOrder(
		repo.EXPECT().FindTenantByPublicIDForUpdate(gomock.Any(), tenant.PublicID()).Return(tenant, domain.OwnershipClaim{}, nil),
		repo.EXPECT().UpdateTenant(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, updated domain.Tenant) error {
			stored = updated

			if permissions.calls != 1 {
				t.Error("UpdateTenant() called before the caller's current permission was checked")
			}

			return nil
		}),
	)
	service := application.NewTenantService(repo, passthroughTransactor{}, &membershipRecorder{}, permissions)

	ctx := withTenant(context.Background(), tenant.PublicID())

	updated, err := service.ChangeTenantContract(ctx, application.ChangeTenantContractInput{TenantPublicID: tenant.PublicID(), ContractPlan: "enterprise"})
	if err != nil {
		t.Fatalf("ChangeTenantContract() error = %v", err)
	}

	if got, want := updated.ContractPlan(), "enterprise"; got != want {
		t.Errorf("ContractPlan() = %q, want %q", got, want)
	}

	if got, want := stored, updated; got != want {
		t.Errorf("stored tenant = %#v, want %#v", got, want)
	}

	// The permission is re-checked for the tenant's internal ID and the scope
	// the administrative writes require.
	if permissions.tenantID != tenant.ID() || permissions.scope != application.ScopeTenantWrite {
		t.Errorf("permission check = (%q, %q), want (%q, %q)", permissions.tenantID, permissions.scope, tenant.ID(), application.ScopeTenantWrite)
	}
}

func TestChangeTenantContractRequiresContractPlan(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	// The plan is validated before the tenant is even looked up.
	service := newService(NewMockTenantRepository(ctrl))

	ctx := withTenant(context.Background(), "tenant-public-id")

	_, err := service.ChangeTenantContract(ctx, application.ChangeTenantContractInput{TenantPublicID: "tenant-public-id"})
	if !errors.Is(err, application.ErrTenantContractPlanRequired) {
		t.Fatalf("ChangeTenantContract() error = %v, want %v", err, application.ErrTenantContractPlanRequired)
	}
}

func TestArchiveTenant(t *testing.T) {
	t.Parallel()

	tenant := domain.NewTenant("tenant-id", "tenant-public-id", "Acme", "standard", domain.TenantOwnershipStateOwned, domain.Subdomain{}, false)
	ctrl := gomock.NewController(t)
	repo := NewMockTenantRepository(ctrl)
	permissions := &permissionStub{allowed: true}

	var stored domain.Tenant

	gomock.InOrder(
		repo.EXPECT().FindTenantByPublicIDForUpdate(gomock.Any(), tenant.PublicID()).Return(tenant, domain.OwnershipClaim{}, nil),
		repo.EXPECT().UpdateTenant(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, updated domain.Tenant) error {
			stored = updated

			if permissions.calls != 1 {
				t.Error("UpdateTenant() called before the caller's current permission was checked")
			}

			return nil
		}),
	)
	service := application.NewTenantService(repo, passthroughTransactor{}, &membershipRecorder{}, permissions)

	ctx := withTenant(context.Background(), tenant.PublicID())

	archived, err := service.ArchiveTenant(ctx, application.ArchiveTenantInput{TenantPublicID: tenant.PublicID()})
	if err != nil {
		t.Fatalf("ArchiveTenant() error = %v", err)
	}

	if !archived.Archived() {
		t.Error("Archived() = false, want true")
	}

	// The soft delete keeps the identifier, the name and the plan.
	if got, want := archived, domain.NewTenant(tenant.ID(), tenant.PublicID(), tenant.Name(), tenant.ContractPlan(), tenant.OwnershipState(), tenant.Subdomain(), true); got != want {
		t.Errorf("archived tenant = %#v, want %#v", got, want)
	}

	if got, want := stored, archived; got != want {
		t.Errorf("stored tenant = %#v, want %#v", got, want)
	}
}

// TestAdministrativeTenantWriteRejections covers the gates both administrative
// writes share: the state of the tenant and the caller's current permission.
// UpdateTenant is expected on none of them, so a rejected write reaching the
// repository fails the test.
func TestAdministrativeTenantWriteRejections(t *testing.T) {
	t.Parallel()

	owned := domain.NewTenant("tenant-id", "tenant-public-id", "Acme", "standard", domain.TenantOwnershipStateOwned, domain.Subdomain{}, false)
	pending := domain.NewTenant("tenant-id", "tenant-public-id", "Acme", "standard", domain.TenantOwnershipStatePendingOwner, domain.Subdomain{}, false)
	archived := domain.NewTenant("tenant-id", "tenant-public-id", "Acme", "standard", domain.TenantOwnershipStateOwned, domain.Subdomain{}, true)
	errPermissions := errors.New("membership store down")

	rpcs := []struct {
		name string
		call func(context.Context, *application.TenantService, string) error
	}{
		{name: "ChangeTenantContract", call: func(ctx context.Context, service *application.TenantService, tenantPublicID string) error {
			_, err := service.ChangeTenantContract(ctx, application.ChangeTenantContractInput{TenantPublicID: tenantPublicID, ContractPlan: "enterprise"})

			return err
		}},
		{name: "ArchiveTenant", call: func(ctx context.Context, service *application.TenantService, tenantPublicID string) error {
			_, err := service.ArchiveTenant(ctx, application.ArchiveTenantInput{TenantPublicID: tenantPublicID})

			return err
		}},
	}

	tests := []struct {
		name          string
		tenant        domain.Tenant
		permissionErr error
		requestID     string
		allowed       bool
		lookup        bool
		want          error
	}{
		{name: "pending owner", tenant: pending, requestID: owned.PublicID(), allowed: true, lookup: true, want: application.ErrTenantPendingOwner},
		{name: "archived tenant", tenant: archived, requestID: owned.PublicID(), allowed: true, lookup: true, want: repository.ErrTenantArchived},
		{name: "revoked or downgraded caller", tenant: owned, requestID: owned.PublicID(), allowed: false, lookup: true, want: application.ErrPermissionDenied},
		{name: "permission check fails", tenant: owned, permissionErr: errPermissions, requestID: owned.PublicID(), allowed: false, lookup: true, want: errPermissions},
		{name: "tenant other than the authenticated one", tenant: owned, requestID: "other-tenant-public-id", allowed: true, lookup: false, want: tenantctx.ErrMismatch},
		{name: "missing tenant ID", tenant: owned, requestID: "", allowed: true, lookup: false, want: application.ErrTenantIDRequired},
	}

	for _, tt := range tests {
		for _, rpc := range rpcs {
			t.Run(tt.name+"/"+rpc.name, func(t *testing.T) {
				t.Parallel()

				ctrl := gomock.NewController(t)
				repo := NewMockTenantRepository(ctrl)

				if tt.lookup {
					repo.EXPECT().FindTenantByPublicIDForUpdate(gomock.Any(), owned.PublicID()).Return(tt.tenant, domain.OwnershipClaim{}, nil)
				}

				service := application.NewTenantService(repo, passthroughTransactor{}, &membershipRecorder{}, &permissionStub{allowed: tt.allowed, err: tt.permissionErr})
				ctx := withTenant(context.Background(), owned.PublicID())

				if err := rpc.call(ctx, service, tt.requestID); !errors.Is(err, tt.want) {
					t.Fatalf("%s() error = %v, want %v", rpc.name, err, tt.want)
				}
			})
		}
	}
}
