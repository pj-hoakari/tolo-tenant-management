package connect_test

import (
	"context"
	"errors"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	connectrpc "connectrpc.com/connect/v2"
	"google.golang.org/protobuf/types/known/timestamppb"

	relationv1 "github.com/pj-hoakari/tolo-tenant-management/gen/tolo/relation/v1"
	tenantv1 "github.com/pj-hoakari/tolo-tenant-management/gen/tolo/tenant/v1"
	relationdomain "github.com/pj-hoakari/tolo-tenant-management/internal/relation/domain"
	"github.com/pj-hoakari/tolo-tenant-management/internal/tenant/application"
	tenantdomain "github.com/pj-hoakari/tolo-tenant-management/internal/tenant/domain"
	tenantrepository "github.com/pj-hoakari/tolo-tenant-management/internal/tenant/repository"
)

var (
	publicIDPattern   = regexp.MustCompile(`^[0-9a-f]{16}$`)
	claimTokenPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{43}$`)
)

func TestStartTenantRegistrationOverTransport(t *testing.T) {
	now := time.Date(2026, 8, 21, 12, 0, 0, 0, time.UTC)
	p := newProcess(t, application.WithClock(func() time.Time { return now }))

	// The public RPC is served without a bearer token.
	res, err := p.tenantClient.StartTenantRegistration(context.Background(), &tenantv1.StartTenantRegistrationRequest{Name: "Acme", ContractPlan: "standard"})
	if err != nil {
		t.Fatalf("StartTenantRegistration() error = %v", err)
	}

	tenant := res.GetTenant()
	if got, want := tenant.GetOwnershipState(), tenantv1.TenantOwnershipState_TENANT_OWNERSHIP_STATE_PENDING_OWNER; got != want {
		t.Errorf("Tenant.OwnershipState = %v, want %v", got, want)
	}

	if got := tenant.GetTenantId(); !publicIDPattern.MatchString(got) {
		t.Errorf("Tenant.TenantId = %q, want 16-character hex", got)
	}

	if got := res.GetOwnershipClaimToken(); !claimTokenPattern.MatchString(got) {
		t.Errorf("OwnershipClaimToken = %q, want 43-character base64url", got)
	}

	if got, want := res.GetExpiresAt().AsTime(), now.Add(application.DefaultOwnershipClaimTTL); !got.Equal(want) {
		t.Errorf("ExpiresAt = %v, want %v", got, want)
	}

	t.Run("accepts a name another tenant already has", func(t *testing.T) {
		namesake := p.startRegistration(t, "Acme").GetTenant()
		if namesake.GetTenantId() == tenant.GetTenantId() {
			t.Fatalf("second registration of %q returned the first tenant %q", namesake.GetName(), tenant.GetTenantId())
		}
	})

	t.Run("rejects missing required fields", func(t *testing.T) {
		_, err := p.tenantClient.StartTenantRegistration(context.Background(), &tenantv1.StartTenantRegistrationRequest{Name: "Acme"})
		if got, want := connectrpc.CodeOf(err), connectrpc.CodeInvalidArgument; got != want {
			t.Fatalf("StartTenantRegistration() error code = %v, want %v", got, want)
		}
	})
}

func TestPendingOwnerTenantRejectsTenantScopedCalls(t *testing.T) {
	p := newProcess(t)

	tenantID := p.startRegistration(t, "Acme").GetTenant().GetTenantId()
	token := p.mintTenantAccessToken(t, tenantID)

	_, err := p.tenantClient.CreateEvent(authorized(context.Background(), token), &tenantv1.CreateEventRequest{TenantId: tenantID, Name: "Festival"})
	if got, want := connectrpc.CodeOf(err), connectrpc.CodeFailedPrecondition; got != want {
		t.Errorf("CreateEvent() error code = %v, want %v", got, want)
	}

	_, err = p.tenantClient.ListEvents(authorized(context.Background(), token), &tenantv1.ListEventsRequest{TenantId: tenantID})
	if got, want := connectrpc.CodeOf(err), connectrpc.CodeFailedPrecondition; got != want {
		t.Errorf("ListEvents() error code = %v, want %v", got, want)
	}
}

func TestStartTenantRegistrationOverTransportDeletesExpiredRegistrations(t *testing.T) {
	now := time.Date(2026, 8, 21, 12, 0, 0, 0, time.UTC)
	p := newProcess(t, application.WithClock(func() time.Time { return now }), application.WithOwnershipClaimTTL(time.Hour))

	first := p.startRegistration(t, "Acme")

	// Once the first registration expires, the next registration sweeps it.
	now = now.Add(2 * time.Hour)

	second := p.startRegistration(t, "Acme")

	if first.GetTenant().GetTenantId() == second.GetTenant().GetTenantId() {
		t.Error("second registration reused the expired tenant instead of creating a new one")
	}

	if _, err := p.tenants.FindTenantByPublicID(context.Background(), first.GetTenant().GetTenantId()); !errors.Is(err, tenantrepository.ErrTenantNotFound) {
		t.Errorf("expired tenant lookup error = %v, want %v", err, tenantrepository.ErrTenantNotFound)
	}
}

// TestClaimTenantOwnershipOverTransport walks the onboarding across both
// services: the claim made through TenantService leaves an owner membership
// that RelationAdminService lists for the claiming subject.
func TestClaimTenantOwnershipOverTransport(t *testing.T) {
	p := newProcess(t)
	registration := p.startRegistration(t, "Acme")
	tenantID := registration.GetTenant().GetTenantId()

	claimedAt := time.Now()

	owned, err := p.claim(t, internalJWTs(t).registration, tenantID, registration.GetOwnershipClaimToken(), "acme", "  Hanako  ")
	if err != nil {
		t.Fatalf("ClaimTenantOwnership() error = %v", err)
	}

	if got, want := owned.GetOwnershipState(), tenantv1.TenantOwnershipState_TENANT_OWNERSHIP_STATE_OWNED; got != want {
		t.Errorf("Tenant.OwnershipState = %v, want %v", got, want)
	}

	if got, want := owned.GetSubdomain(), "acme"; got != want {
		t.Errorf("Tenant.Subdomain = %q, want %q", got, want)
	}

	token := p.mintTenantAccessToken(t, tenantID)

	t.Run("the claiming subject owns the tenant", func(t *testing.T) {
		res, err := p.relationClient.ListMemberships(authorized(context.Background(), token), &relationv1.ListMembershipsRequest{Filter: &relationv1.ListMembershipsRequest_TenantId{TenantId: tenantID}})
		if err != nil {
			t.Fatalf("ListMemberships() error = %v", err)
		}

		memberships := res.GetMemberships()
		if len(memberships) != 1 || memberships[0].GetUserId() != callerSubject || memberships[0].GetTenantId() != tenantID || memberships[0].GetTenantRole() != relationv1.Role_ROLE_OWNER {
			t.Fatalf("ListMemberships() = %v, want %q as the owner of %q and nobody else", memberships, callerSubject, tenantID)
		}

		if got, want := memberships[0].GetDisplayName(), "Hanako"; got != want {
			t.Errorf("Membership.DisplayName = %q, want %q", got, want)
		}

		if joinedAt := memberships[0].GetJoinedAt().AsTime(); joinedAt.Before(claimedAt.Add(-time.Minute)) || joinedAt.After(time.Now().Add(time.Minute)) {
			t.Errorf("Membership.JoinedAt = %v, want the time of the claim (%v)", joinedAt, claimedAt)
		}
	})

	t.Run("the owned tenant accepts tenant-scoped calls", func(t *testing.T) {
		p.createEvent(t, token, tenantID, "Festival")
	})

	t.Run("the owner administers the tenant", func(t *testing.T) {
		// The administrative writes re-check the membership the claim recorded.
		if err := p.changeTenantContract(tenantID, "enterprise", token); err != nil {
			t.Fatalf("ChangeTenantContract() error = %v", err)
		}
	})

	t.Run("the claim token is consumed", func(t *testing.T) {
		_, err := p.claim(t, internalJWTs(t).registration, tenantID, registration.GetOwnershipClaimToken(), "globex", "Owner")
		if got, want := connectrpc.CodeOf(err), connectrpc.CodePermissionDenied; got != want {
			t.Fatalf("second ClaimTenantOwnership() error code = %v, want %v", got, want)
		}
	})
}

func TestClaimTenantOwnershipOverTransportRejections(t *testing.T) {
	p := newProcess(t)
	registration := p.startRegistration(t, "Acme")
	tenantID := registration.GetTenant().GetTenantId()
	claimToken := registration.GetOwnershipClaimToken()

	tests := []struct {
		name        string
		token       string
		tenantID    string
		claimToken  string
		subdomain   string
		displayName string
		want        connectrpc.Code
	}{
		{name: "missing bearer token", token: "", tenantID: tenantID, claimToken: claimToken, subdomain: "acme", displayName: "Owner", want: connectrpc.CodeUnauthenticated},
		{name: "tenant_access token", token: internalJWTs(t).tenantAccess, tenantID: tenantID, claimToken: claimToken, subdomain: "acme", displayName: "Owner", want: connectrpc.CodeUnauthenticated},
		{name: "wrong claim token", token: internalJWTs(t).registration, tenantID: tenantID, claimToken: claimToken + "x", subdomain: "acme", displayName: "Owner", want: connectrpc.CodePermissionDenied},
		{name: "unknown tenant", token: internalJWTs(t).registration, tenantID: "0000000000000000", claimToken: claimToken, subdomain: "acme", displayName: "Owner", want: connectrpc.CodeNotFound},
		{name: "missing claim token", token: internalJWTs(t).registration, tenantID: tenantID, claimToken: "", subdomain: "acme", displayName: "Owner", want: connectrpc.CodeInvalidArgument},
		{name: "missing subdomain", token: internalJWTs(t).registration, tenantID: tenantID, claimToken: claimToken, subdomain: "", displayName: "Owner", want: connectrpc.CodeInvalidArgument},
		{name: "subdomain outside the naming rules", token: internalJWTs(t).registration, tenantID: tenantID, claimToken: claimToken, subdomain: "Acme", displayName: "Owner", want: connectrpc.CodeInvalidArgument},
		{name: "reserved subdomain", token: internalJWTs(t).registration, tenantID: tenantID, claimToken: claimToken, subdomain: "admin", displayName: "Owner", want: connectrpc.CodeInvalidArgument},
		{name: "missing display name", token: internalJWTs(t).registration, tenantID: tenantID, claimToken: claimToken, subdomain: "acme", displayName: "", want: connectrpc.CodeInvalidArgument},
		{name: "blank display name", token: internalJWTs(t).registration, tenantID: tenantID, claimToken: claimToken, subdomain: "acme", displayName: "   ", want: connectrpc.CodeInvalidArgument},
		{name: "display name over 64 characters", token: internalJWTs(t).registration, tenantID: tenantID, claimToken: claimToken, subdomain: "acme", displayName: strings.Repeat("あ", 65), want: connectrpc.CodeInvalidArgument},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := p.claim(t, tt.token, tt.tenantID, tt.claimToken, tt.subdomain, tt.displayName)
			if got := connectrpc.CodeOf(err); got != tt.want {
				t.Fatalf("ClaimTenantOwnership() error code = %v, want %v", got, tt.want)
			}
		})
	}

	// None of the rejections consumed the token: the valid claim still works.
	if _, err := p.claim(t, internalJWTs(t).registration, tenantID, claimToken, "acme", "Owner"); err != nil {
		t.Fatalf("ClaimTenantOwnership() after rejections error = %v", err)
	}
}

func TestClaimTenantOwnershipOverTransportRejectsATakenSubdomain(t *testing.T) {
	p := newProcess(t)

	first := p.startRegistration(t, "Acme")
	firstID := first.GetTenant().GetTenantId()

	if _, err := p.claim(t, internalJWTs(t).registration, firstID, first.GetOwnershipClaimToken(), "acme", "Owner"); err != nil {
		t.Fatalf("ClaimTenantOwnership(first) error = %v", err)
	}

	if _, err := p.archiveTenant(firstID, p.mintTenantAccessToken(t, firstID)); err != nil {
		t.Fatalf("ArchiveTenant(first) error = %v", err)
	}

	second := p.startRegistration(t, "Acme")
	secondID := second.GetTenant().GetTenantId()

	_, err := p.claim(t, internalJWTs(t).registration, secondID, second.GetOwnershipClaimToken(), "acme", "Owner")
	if got, want := connectrpc.CodeOf(err), connectrpc.CodeAlreadyExists; got != want {
		t.Fatalf("ClaimTenantOwnership(subdomain of an archived tenant) error code = %v, want %v", got, want)
	}

	owned, err := p.claim(t, internalJWTs(t).registration, secondID, second.GetOwnershipClaimToken(), "acme-2", "Owner")
	if err != nil {
		t.Fatalf("ClaimTenantOwnership(another subdomain, same claim token) error = %v", err)
	}

	if got, want := owned.GetSubdomain(), "acme-2"; got != want {
		t.Errorf("Tenant.Subdomain = %q, want %q", got, want)
	}
}

func TestResolveTenantSubdomainOverTransport(t *testing.T) {
	p := newProcess(t)
	registration := p.startRegistration(t, "Acme")
	tenantID := registration.GetTenant().GetTenantId()

	if _, err := p.claim(t, internalJWTs(t).registration, tenantID, registration.GetOwnershipClaimToken(), "acme", "Owner"); err != nil {
		t.Fatalf("ClaimTenantOwnership() error = %v", err)
	}

	resolve := func(subdomain string) (string, error) {
		res, err := p.tenantClient.ResolveTenantSubdomain(context.Background(), &tenantv1.ResolveTenantSubdomainRequest{Subdomain: subdomain})

		return res.GetTenantId(), err
	}

	t.Run("returns the public ID of the owned tenant without a bearer token", func(t *testing.T) {
		got, err := resolve("acme")
		if err != nil {
			t.Fatalf("ResolveTenantSubdomain() error = %v", err)
		}

		if got != tenantID {
			t.Errorf("TenantId = %q, want %q", got, tenantID)
		}
	})

	for _, tt := range []struct {
		name      string
		subdomain string
		want      connectrpc.Code
	}{
		{name: "a subdomain no tenant has", subdomain: "globex", want: connectrpc.CodeNotFound},
		{name: "a name outside the naming rules", subdomain: "Acme", want: connectrpc.CodeNotFound},
		{name: "an empty subdomain", subdomain: "", want: connectrpc.CodeInvalidArgument},
	} {
		t.Run("answers "+tt.name+" with "+tt.want.String(), func(t *testing.T) {
			_, err := resolve(tt.subdomain)
			if got := connectrpc.CodeOf(err); got != tt.want {
				t.Fatalf("ResolveTenantSubdomain(%q) error code = %v, want %v", tt.subdomain, got, tt.want)
			}
		})
	}

	t.Run("keeps resolving the tenant after it is archived", func(t *testing.T) {
		if _, err := p.archiveTenant(tenantID, p.mintTenantAccessToken(t, tenantID)); err != nil {
			t.Fatalf("ArchiveTenant() error = %v", err)
		}

		got, err := resolve("acme")
		if err != nil {
			t.Fatalf("ResolveTenantSubdomain() error = %v", err)
		}

		if got != tenantID {
			t.Errorf("TenantId = %q, want %q", got, tenantID)
		}
	})
}

func TestGetTenantOverTransport(t *testing.T) {
	p := newProcess(t)
	tenant := p.createTenant(t, "0123456789abcdef", "Get Host")
	other := p.createTenant(t, "fedcba9876543210", "Other Tenant")
	p.addTenantMember(t, tenant.ID(), callerSubject, relationdomain.RoleOwner)

	get := func(token, tenantID string) (*tenantv1.Tenant, error) {
		res, err := p.tenantClient.GetTenant(authorized(context.Background(), token), &tenantv1.GetTenantRequest{TenantId: tenantID})

		return res.GetTenant(), err
	}

	t.Run("returns the tenant with tenant.read alone", func(t *testing.T) {
		got, err := get(p.mintTenantAccessTokenWithScope(t, tenant.PublicID(), "tenant.read"), tenant.PublicID())
		if err != nil {
			t.Fatalf("GetTenant() error = %v", err)
		}

		if got.GetTenantId() != tenant.PublicID() || got.GetName() != "Get Host" {
			t.Errorf("GetTenant() = (%q, %q), want (%q, %q)", got.GetTenantId(), got.GetName(), tenant.PublicID(), "Get Host")
		}
	})

	for _, tt := range []struct {
		name     string
		token    func(t *testing.T) string
		tenantID string
		want     connectrpc.Code
	}{
		{name: "a token without tenant.read", token: func(t *testing.T) string {
			return p.mintTenantAccessTokenWithScope(t, tenant.PublicID(), "events.read")
		}, tenantID: tenant.PublicID(), want: connectrpc.CodePermissionDenied},
		{name: "another tenant", token: func(t *testing.T) string {
			return p.mintTenantAccessToken(t, tenant.PublicID())
		}, tenantID: other.PublicID(), want: connectrpc.CodePermissionDenied},
		{name: "an empty tenant ID", token: func(t *testing.T) string {
			return p.mintTenantAccessToken(t, tenant.PublicID())
		}, tenantID: "", want: connectrpc.CodeInvalidArgument},
	} {
		t.Run("answers "+tt.name+" with "+tt.want.String(), func(t *testing.T) {
			_, err := get(tt.token(t), tt.tenantID)
			if got := connectrpc.CodeOf(err); got != tt.want {
				t.Fatalf("GetTenant() error code = %v, want %v", got, tt.want)
			}
		})
	}

	t.Run("keeps returning the tenant after it is archived", func(t *testing.T) {
		token := p.mintTenantAccessToken(t, tenant.PublicID())
		if _, err := p.archiveTenant(tenant.PublicID(), token); err != nil {
			t.Fatalf("ArchiveTenant() error = %v", err)
		}

		got, err := get(token, tenant.PublicID())
		if err != nil {
			t.Fatalf("GetTenant() error = %v", err)
		}

		if !got.GetArchived() {
			t.Errorf("Tenant.Archived = false, want true")
		}
	})
}

// TestClaimTenantOwnershipOverTransportRejectsMissingScope checks that a
// procedure whose policy names its own token_uses still has its required
// scopes enforced: the credential is of the accepted class (registration), but
// tenant.join was not granted to it.
func TestClaimTenantOwnershipOverTransportRejectsMissingScope(t *testing.T) {
	p := newProcess(t)
	registration := p.startRegistration(t, "Acme")

	token := p.mintRegistrationTokenWithScope(t, "tenant.read")

	_, err := p.claim(t, token, registration.GetTenant().GetTenantId(), registration.GetOwnershipClaimToken(), "acme", "Owner")
	if got, want := connectrpc.CodeOf(err), connectrpc.CodePermissionDenied; got != want {
		t.Fatalf("ClaimTenantOwnership() error code = %v, want %v", got, want)
	}
}

// TestClaimTenantOwnershipOverTransportRollsBackWhenMembershipFails makes the
// owner membership fail for real — the claiming subject already holds a
// membership of the pending tenant, which the relation model refuses to
// duplicate — and checks that the ownership transition of the same transaction
// is rolled back with it.
func TestClaimTenantOwnershipOverTransportRollsBackWhenMembershipFails(t *testing.T) {
	p := newProcess(t)
	registration := p.startRegistration(t, "Acme")
	tenantID := registration.GetTenant().GetTenantId()

	pending, err := p.tenants.FindTenantByPublicID(context.Background(), tenantID)
	if err != nil {
		t.Fatalf("FindTenantByPublicID() error = %v", err)
	}

	p.addTenantMember(t, pending.ID(), callerSubject, relationdomain.RoleStaff)

	_, err = p.claim(t, internalJWTs(t).registration, tenantID, registration.GetOwnershipClaimToken(), "acme", "Owner")
	if got, want := connectrpc.CodeOf(err), connectrpc.CodeInternal; got != want {
		t.Fatalf("ClaimTenantOwnership() error code = %v, want %v", got, want)
	}

	stored, err := p.tenants.FindTenantByPublicID(context.Background(), tenantID)
	if err != nil {
		t.Fatalf("FindTenantByPublicID() error = %v", err)
	}

	if got, want := stored.OwnershipState(), tenantdomain.TenantOwnershipStatePendingOwner; got != want {
		t.Fatalf("OwnershipState() after failed claim = %v, want %v", got, want)
	}

	// Once the obstacle is gone, the same token completes the claim.
	if err := p.memberships.RevokeTenantMembership(context.Background(), pending.ID(), callerSubject); err != nil {
		t.Fatalf("RevokeTenantMembership() error = %v", err)
	}

	if _, err := p.claim(t, internalJWTs(t).registration, tenantID, registration.GetOwnershipClaimToken(), "acme", "Owner"); err != nil {
		t.Fatalf("ClaimTenantOwnership() after recovery error = %v", err)
	}

	membership, err := p.memberships.FindMembership(context.Background(), pending.ID(), callerSubject)
	if err != nil {
		t.Fatalf("FindMembership() after recovery error = %v", err)
	}

	if got, want := membership.TenantRole(), relationdomain.RoleOwner; got != want {
		t.Errorf("TenantRole() after recovery = %v, want %v", got, want)
	}
}

func TestCreateEventOverTransport(t *testing.T) {
	for _, role := range []relationdomain.Role{relationdomain.RoleOwner, relationdomain.RoleStaff} {
		t.Run("created by "+role.String(), func(t *testing.T) {
			p := newProcess(t)
			tenant := p.createTenant(t, "0123456789abcdef", "Event Host")
			p.addTenantMember(t, tenant.ID(), callerSubject, role)
			token := p.mintTenantAccessToken(t, tenant.PublicID())

			res, err := p.tenantClient.CreateEvent(authorized(context.Background(), token), &tenantv1.CreateEventRequest{
				TenantId: tenant.PublicID(),
				Name:     "Summer Festival",
			})
			if err != nil {
				t.Fatalf("CreateEvent() error = %v", err)
			}

			event := res.GetEvent()
			if got, want := event.GetTenantId(), tenant.PublicID(); got != want {
				t.Errorf("Event.TenantId = %q, want %q", got, want)
			}

			if got, want := event.GetName(), "Summer Festival"; got != want {
				t.Errorf("Event.Name = %q, want %q", got, want)
			}

			if got, want := event.GetStatus(), tenantv1.EventStatus_EVENT_STATUS_DRAFT; got != want {
				t.Errorf("Event.Status = %v, want %v", got, want)
			}

			// Only the public ID is exposed; the internal UUIDv7 never leaves the
			// service.
			if got := event.GetEventId(); !publicIDPattern.MatchString(got) {
				t.Errorf("Event.EventId = %q, want 16-character hex", got)
			}

			status, body, raw := p.getMemberships(t, tenant.PublicID(), callerSubject)
			if status != http.StatusOK || len(body.Memberships) != 1 {
				t.Fatalf("GET memberships = %d %s, want the creator's membership", status, raw)
			}

			roles := body.Memberships[0].EventRoles
			if len(roles) != 1 || roles[0].EventID != event.GetEventId() || roles[0].Role != role.String() {
				t.Errorf("creator event roles = %s, want %s on %q", raw, role, event.GetEventId())
			}
		})
	}
}

func TestCreateEventOverTransportRejectsCreatorWhoLostMembership(t *testing.T) {
	p := newProcess(t)
	tenant := p.createTenant(t, "0123456789abcdef", "Event Host")
	p.addTenantMember(t, tenant.ID(), callerSubject, relationdomain.RoleOwner)
	token := p.mintTenantAccessToken(t, tenant.PublicID())

	if err := p.memberships.RevokeTenantMembership(context.Background(), tenant.ID(), callerSubject); err != nil {
		t.Fatalf("RevokeTenantMembership() error = %v", err)
	}

	_, err := p.tenantClient.CreateEvent(authorized(context.Background(), token), &tenantv1.CreateEventRequest{TenantId: tenant.PublicID(), Name: "Festival"})
	if got, want := connectrpc.CodeOf(err), connectrpc.CodeFailedPrecondition; got != want {
		t.Fatalf("CreateEvent() error code = %v, want %v", got, want)
	}

	events, err := p.tenants.ListEventsByTenantID(context.Background(), tenant.ID(), tenantrepository.ListEventsFilter{IncludeArchived: true})
	if err != nil {
		t.Fatalf("ListEventsByTenantID() error = %v", err)
	}

	if len(events) != 0 {
		t.Errorf("ListEventsByTenantID() = %v, want no event", events)
	}

	_, err = p.tenantClient.ListEvents(authorized(context.Background(), token), &tenantv1.ListEventsRequest{TenantId: tenant.PublicID(), IncludeArchived: true})
	if got, want := connectrpc.CodeOf(err), connectrpc.CodePermissionDenied; got != want {
		t.Fatalf("ListEvents() error code = %v, want %v", got, want)
	}
}

func TestEventsOverTransportAreLimitedToTheStaffsEventRoles(t *testing.T) {
	p := newProcess(t)
	tenant := p.createTenant(t, "0123456789abcdef", "Event Host")
	p.addTenantMember(t, tenant.ID(), callerSubject, relationdomain.RoleOwner)
	token := p.mintTenantAccessToken(t, tenant.PublicID())

	assigned := p.createEvent(t, token, tenant.PublicID(), "Festival 1")
	unassigned := p.createEvent(t, token, tenant.PublicID(), "Festival 2")

	unassignedEvent, err := p.tenants.FindEventByPublicID(context.Background(), unassigned.GetEventId())
	if err != nil {
		t.Fatalf("FindEventByPublicID() error = %v", err)
	}

	if err := p.memberships.RevokeEventRole(context.Background(), unassignedEvent.ID(), callerSubject); err != nil {
		t.Fatalf("RevokeEventRole() error = %v", err)
	}

	p.changeTenantRole(t, tenant.ID(), callerSubject, relationdomain.RoleStaff)

	res, err := p.tenantClient.ListEvents(authorized(context.Background(), token), &tenantv1.ListEventsRequest{TenantId: tenant.PublicID()})
	if err != nil {
		t.Fatalf("ListEvents() error = %v", err)
	}

	if got, want := eventIDs(res.GetEvents()), []string{assigned.GetEventId()}; !slices.Equal(got, want) {
		t.Errorf("ListEvents() = %v, want %v", got, want)
	}

	transition := func(eventID string) error {
		_, err := p.tenantClient.TransitionEventStatus(authorized(context.Background(), token), &tenantv1.TransitionEventStatusRequest{
			EventId: eventID,
			To:      tenantv1.EventStatus_EVENT_STATUS_OPEN,
		})

		return err
	}

	if got, want := connectrpc.CodeOf(transition(unassigned.GetEventId())), connectrpc.CodePermissionDenied; got != want {
		t.Errorf("TransitionEventStatus(unassigned) error code = %v, want %v", got, want)
	}

	if err := transition(assigned.GetEventId()); err != nil {
		t.Errorf("TransitionEventStatus(assigned) error = %v", err)
	}
}

func TestCreateEventOverTransportRejectsInvalidTenantSelection(t *testing.T) {
	p := newProcess(t)
	tenant := p.createTenant(t, "0123456789abcdef", "Own Tenant")
	other := p.createTenant(t, "fedcba9876543210", "Other Tenant")
	token := p.mintTenantAccessToken(t, tenant.PublicID())

	tests := []struct {
		name     string
		tenantID string
		token    string
		want     connectrpc.Code
	}{
		{name: "missing tenant_id", tenantID: "", token: token, want: connectrpc.CodeInvalidArgument},
		{name: "tenant_id of another tenant", tenantID: other.PublicID(), token: token, want: connectrpc.CodePermissionDenied},
		{name: "tenant_id of a nonexistent tenant", tenantID: "0000000000000000", token: token, want: connectrpc.CodePermissionDenied},
		{name: "token for a nonexistent tenant", tenantID: "0000000000000000", token: p.mintTenantAccessToken(t, "0000000000000000"), want: connectrpc.CodeNotFound},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := p.tenantClient.CreateEvent(authorized(context.Background(), tt.token), &tenantv1.CreateEventRequest{TenantId: tt.tenantID, Name: "Festival"})
			if got := connectrpc.CodeOf(err); got != tt.want {
				t.Fatalf("CreateEvent() error code = %v, want %v", got, tt.want)
			}
		})
	}
}

// TestCreateEventOverTransportRejectsMissingScope covers the scope half of the
// generated policy table: a caller authenticated for the tenant it names, but
// whose token was not granted the scope the procedure declares, is denied
// rather than left unauthenticated.
func TestCreateEventOverTransportRejectsMissingScope(t *testing.T) {
	p := newProcess(t)
	tenant := p.createTenant(t, "0123456789abcdef", "Scope Host")
	token := p.mintTenantAccessTokenWithScope(t, tenant.PublicID(), "events.read")

	_, err := p.tenantClient.CreateEvent(authorized(context.Background(), token), &tenantv1.CreateEventRequest{TenantId: tenant.PublicID(), Name: "Festival"})
	if got, want := connectrpc.CodeOf(err), connectrpc.CodePermissionDenied; got != want {
		t.Fatalf("CreateEvent() error code = %v, want %v", got, want)
	}
}

func TestListEventsOverTransport(t *testing.T) {
	p := newProcess(t)
	tenant := p.createTenant(t, "0123456789abcdef", "List Host")
	other := p.createTenant(t, "fedcba9876543210", "Other Tenant")
	p.addTenantMember(t, tenant.ID(), callerSubject, relationdomain.RoleOwner)
	p.addTenantMember(t, other.ID(), callerSubject, relationdomain.RoleOwner)
	token := p.mintTenantAccessToken(t, tenant.PublicID())
	otherToken := p.mintTenantAccessToken(t, other.PublicID())

	first := p.createEvent(t, token, tenant.PublicID(), "Festival 1")
	second := p.createEvent(t, token, tenant.PublicID(), "Festival 2")
	p.createEvent(t, otherToken, other.PublicID(), "Other Festival")

	list := func(t *testing.T, includeArchived bool) []*tenantv1.Event {
		t.Helper()

		res, err := p.tenantClient.ListEvents(authorized(context.Background(), token), &tenantv1.ListEventsRequest{
			TenantId:        tenant.PublicID(),
			IncludeArchived: includeArchived,
		})
		if err != nil {
			t.Fatalf("ListEvents(include_archived=%t) error = %v", includeArchived, err)
		}

		return res.GetEvents()
	}

	events := list(t, false)

	want := []string{first.GetEventId(), second.GetEventId()}
	if len(events) != len(want) {
		t.Fatalf("event count = %d, want %d", len(events), len(want))
	}

	for i, event := range events {
		if got := event.GetEventId(); got != want[i] {
			t.Errorf("Events[%d].EventId = %q, want %q", i, got, want[i])
		}

		if got := event.GetTenantId(); got != tenant.PublicID() {
			t.Errorf("Events[%d].TenantId = %q, want %q", i, got, tenant.PublicID())
		}
	}

	// Archiving the second event takes it out of the default listing; only
	// include_archived brings it back.
	if _, err := p.tenantClient.TransitionEventStatus(authorized(context.Background(), token), &tenantv1.TransitionEventStatusRequest{
		EventId: second.GetEventId(),
		To:      tenantv1.EventStatus_EVENT_STATUS_ARCHIVED,
	}); err != nil {
		t.Fatalf("TransitionEventStatus(archived) error = %v", err)
	}

	t.Run("omits archived events by default", func(t *testing.T) {
		want := []string{first.GetEventId()}
		if got := eventIDs(list(t, false)); !slices.Equal(got, want) {
			t.Errorf("ListEvents() = %v, want %v", got, want)
		}
	})

	t.Run("includes archived events when asked", func(t *testing.T) {
		want := []string{first.GetEventId(), second.GetEventId()}
		if got := eventIDs(list(t, true)); !slices.Equal(got, want) {
			t.Errorf("ListEvents(include_archived) = %v, want %v", got, want)
		}
	})

	_, err := p.tenantClient.ListEvents(authorized(context.Background(), token), &tenantv1.ListEventsRequest{TenantId: other.PublicID()})
	if got, want := connectrpc.CodeOf(err), connectrpc.CodePermissionDenied; got != want {
		t.Fatalf("ListEvents(foreign tenant) error code = %v, want %v", got, want)
	}
}

func TestUpdateEventOverTransport(t *testing.T) {
	p := newProcess(t)
	tenant := p.createTenant(t, "0123456789abcdef", "Update Host")
	p.addTenantMember(t, tenant.ID(), callerSubject, relationdomain.RoleOwner)
	token := p.mintTenantAccessToken(t, tenant.PublicID())
	startsAt := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
	endsAt := startsAt.Add(8 * time.Hour)

	created, err := p.tenantClient.CreateEvent(authorized(context.Background(), token), &tenantv1.CreateEventRequest{
		TenantId:  tenant.PublicID(),
		Name:      "Festival",
		VenueName: "Hall A",
		StartsAt:  timestamppb.New(startsAt),
		EndsAt:    timestamppb.New(endsAt),
	})
	if err != nil {
		t.Fatalf("CreateEvent() error = %v", err)
	}

	assertDetails(t, "CreateEvent", created.GetEvent(), "Festival", "Hall A", startsAt, endsAt)

	eventID := created.GetEvent().GetEventId()
	update := func(req *tenantv1.UpdateEventRequest) (*tenantv1.Event, error) {
		req.EventId = eventID
		res, err := p.tenantClient.UpdateEvent(authorized(context.Background(), token), req)

		return res.GetEvent(), err
	}
	listed := func(t *testing.T) *tenantv1.Event {
		t.Helper()

		res, err := p.tenantClient.ListEvents(authorized(context.Background(), token), &tenantv1.ListEventsRequest{TenantId: tenant.PublicID()})
		if err != nil || len(res.GetEvents()) != 1 {
			t.Fatalf("ListEvents() = %v, %v, want the one event", res.GetEvents(), err)
		}

		return res.GetEvents()[0]
	}

	t.Run("replaces every detail and ListEvents returns them", func(t *testing.T) {
		event, err := update(&tenantv1.UpdateEventRequest{Name: "Winter Festival", VenueName: "Hall B", StartsAt: timestamppb.New(startsAt.Add(time.Hour)), EndsAt: timestamppb.New(endsAt.Add(time.Hour))})
		if err != nil {
			t.Fatalf("UpdateEvent() error = %v", err)
		}

		assertDetails(t, "UpdateEvent", event, "Winter Festival", "Hall B", startsAt.Add(time.Hour), endsAt.Add(time.Hour))
		assertDetails(t, "ListEvents", listed(t), "Winter Festival", "Hall B", startsAt.Add(time.Hour), endsAt.Add(time.Hour))

		if got, want := event.GetStatus(), tenantv1.EventStatus_EVENT_STATUS_DRAFT; got != want {
			t.Errorf("Event.Status = %v, want %v", got, want)
		}
	})

	t.Run("clears omitted details", func(t *testing.T) {
		if _, err := update(&tenantv1.UpdateEventRequest{Name: "Winter Festival"}); err != nil {
			t.Fatalf("UpdateEvent() error = %v", err)
		}

		assertDetails(t, "ListEvents", listed(t), "Winter Festival", "", time.Time{}, time.Time{})
	})

	t.Run("rejects invalid requests", func(t *testing.T) {
		tests := []struct {
			name string
			req  *tenantv1.UpdateEventRequest
		}{
			{name: "missing name", req: &tenantv1.UpdateEventRequest{VenueName: "Hall A"}},
			{name: "ends before it starts", req: &tenantv1.UpdateEventRequest{Name: "Festival", StartsAt: timestamppb.New(endsAt), EndsAt: timestamppb.New(startsAt)}},
			{name: "invalid timestamp", req: &tenantv1.UpdateEventRequest{Name: "Festival", StartsAt: &timestamppb.Timestamp{Nanos: -1}}},
		}

		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				_, err := update(tt.req)
				if got, want := connectrpc.CodeOf(err), connectrpc.CodeInvalidArgument; got != want {
					t.Fatalf("UpdateEvent() error code = %v, want %v", got, want)
				}
			})
		}

		assertDetails(t, "ListEvents", listed(t), "Winter Festival", "", time.Time{}, time.Time{})
	})

	t.Run("CreateEvent rejects an end before the start", func(t *testing.T) {
		_, err := p.tenantClient.CreateEvent(authorized(context.Background(), token), &tenantv1.CreateEventRequest{TenantId: tenant.PublicID(), Name: "Festival", StartsAt: timestamppb.New(endsAt), EndsAt: timestamppb.New(startsAt)})
		if got, want := connectrpc.CodeOf(err), connectrpc.CodeInvalidArgument; got != want {
			t.Fatalf("CreateEvent() error code = %v, want %v", got, want)
		}
	})

	t.Run("requires events.manage", func(t *testing.T) {
		_, err := p.tenantClient.UpdateEvent(authorized(context.Background(), p.mintTenantAccessTokenWithScope(t, tenant.PublicID(), "events.read")), &tenantv1.UpdateEventRequest{EventId: eventID, Name: "Festival"})
		if got, want := connectrpc.CodeOf(err), connectrpc.CodePermissionDenied; got != want {
			t.Fatalf("UpdateEvent() error code = %v, want %v", got, want)
		}
	})
}

func TestUpdateEventOverTransportIsLimitedToTheStaffsEventRoles(t *testing.T) {
	p := newProcess(t)
	tenant := p.createTenant(t, "0123456789abcdef", "Event Host")
	p.addTenantMember(t, tenant.ID(), callerSubject, relationdomain.RoleOwner)
	token := p.mintTenantAccessToken(t, tenant.PublicID())

	assigned := p.createEvent(t, token, tenant.PublicID(), "Festival 1")
	unassigned := p.createEvent(t, token, tenant.PublicID(), "Festival 2")

	unassignedEvent, err := p.tenants.FindEventByPublicID(context.Background(), unassigned.GetEventId())
	if err != nil {
		t.Fatalf("FindEventByPublicID() error = %v", err)
	}

	if err := p.memberships.RevokeEventRole(context.Background(), unassignedEvent.ID(), callerSubject); err != nil {
		t.Fatalf("RevokeEventRole() error = %v", err)
	}

	p.changeTenantRole(t, tenant.ID(), callerSubject, relationdomain.RoleStaff)

	update := func(eventID string) error {
		_, err := p.tenantClient.UpdateEvent(authorized(context.Background(), token), &tenantv1.UpdateEventRequest{EventId: eventID, Name: "Renamed"})

		return err
	}

	if got, want := connectrpc.CodeOf(update(unassigned.GetEventId())), connectrpc.CodePermissionDenied; got != want {
		t.Errorf("UpdateEvent(unassigned) error code = %v, want %v", got, want)
	}

	if got, err := p.tenants.FindEventByPublicID(context.Background(), unassigned.GetEventId()); err != nil || got.Name() != "Festival 2" {
		t.Errorf("unassigned event name = %q, %v, want it unchanged", got.Name(), err)
	}

	if err := update(assigned.GetEventId()); err != nil {
		t.Errorf("UpdateEvent(assigned) error = %v", err)
	}
}

func TestUpdateEventOverTransportRejectsArchived(t *testing.T) {
	p := newProcess(t)
	tenant := p.createTenant(t, "0123456789abcdef", "Archive Host")
	p.addTenantMember(t, tenant.ID(), callerSubject, relationdomain.RoleOwner)
	token := p.mintTenantAccessToken(t, tenant.PublicID())

	archivedEvent := p.createEvent(t, token, tenant.PublicID(), "Archived Festival")
	if _, err := p.tenantClient.TransitionEventStatus(authorized(context.Background(), token), &tenantv1.TransitionEventStatusRequest{EventId: archivedEvent.GetEventId(), To: tenantv1.EventStatus_EVENT_STATUS_ARCHIVED}); err != nil {
		t.Fatalf("TransitionEventStatus(archived) error = %v", err)
	}

	liveEvent := p.createEvent(t, token, tenant.PublicID(), "Festival")

	update := func(eventID string) error {
		_, err := p.tenantClient.UpdateEvent(authorized(context.Background(), token), &tenantv1.UpdateEventRequest{EventId: eventID, Name: "Renamed"})

		return err
	}

	if got, want := connectrpc.CodeOf(update(archivedEvent.GetEventId())), connectrpc.CodeFailedPrecondition; got != want {
		t.Errorf("UpdateEvent(archived event) error code = %v, want %v", got, want)
	}

	if _, err := p.archiveTenant(tenant.PublicID(), token); err != nil {
		t.Fatalf("ArchiveTenant() error = %v", err)
	}

	if got, want := connectrpc.CodeOf(update(liveEvent.GetEventId())), connectrpc.CodeFailedPrecondition; got != want {
		t.Errorf("UpdateEvent(event of an archived tenant) error code = %v, want %v", got, want)
	}

	for _, eventID := range []string{archivedEvent.GetEventId(), liveEvent.GetEventId()} {
		if got, err := p.tenants.FindEventByPublicID(context.Background(), eventID); err != nil || got.Name() == "Renamed" {
			t.Errorf("event %q name = %q, %v, want it unchanged", eventID, got.Name(), err)
		}
	}
}

func assertDetails(t *testing.T, source string, event *tenantv1.Event, name, venueName string, startsAt, endsAt time.Time) {
	t.Helper()

	if event.GetName() != name || event.GetVenueName() != venueName {
		t.Errorf("%s name and venue = (%q, %q), want (%q, %q)", source, event.GetName(), event.GetVenueName(), name, venueName)
	}

	for _, tt := range []struct {
		field string
		got   *timestamppb.Timestamp
		want  time.Time
	}{{"starts_at", event.GetStartsAt(), startsAt}, {"ends_at", event.GetEndsAt(), endsAt}} {
		if tt.want.IsZero() != (tt.got == nil) || (tt.got != nil && !tt.got.AsTime().Equal(tt.want)) {
			t.Errorf("%s %s = %v, want %v", source, tt.field, tt.got, tt.want)
		}
	}
}

// eventIDs projects a listing onto the public IDs its order is asserted on.
func eventIDs(events []*tenantv1.Event) []string {
	ids := make([]string, 0, len(events))
	for _, event := range events {
		ids = append(ids, event.GetEventId())
	}

	return ids
}

func TestGetEventOverTransport(t *testing.T) {
	p := newProcess(t)
	tenant := p.createTenant(t, "0123456789abcdef", "Get Host")
	other := p.createTenant(t, "fedcba9876543210", "Other Tenant")
	p.addTenantMember(t, tenant.ID(), callerSubject, relationdomain.RoleOwner)
	token := p.mintTenantAccessToken(t, tenant.PublicID())
	created := p.createEvent(t, token, tenant.PublicID(), "Festival")

	t.Run("returns the event to a service token of its tenant", func(t *testing.T) {
		res, err := p.tenantClient.GetEvent(authorized(context.Background(), p.mintServiceToken(t, tenant.PublicID())), &tenantv1.GetEventRequest{EventId: created.GetEventId()})
		if err != nil {
			t.Fatalf("GetEvent() error = %v", err)
		}

		if got, want := res.GetEvent().GetEventId(), created.GetEventId(); got != want {
			t.Errorf("Event.EventId = %q, want %q", got, want)
		}

		if got, want := res.GetEvent().GetTenantId(), tenant.PublicID(); got != want {
			t.Errorf("Event.TenantId = %q, want %q", got, want)
		}
	})

	t.Run("returns the event to a service token without tenant context that names its tenant", func(t *testing.T) {
		res, err := p.tenantClient.GetEvent(authorized(context.Background(), internalJWTs(t).service), &tenantv1.GetEventRequest{EventId: created.GetEventId(), TenantId: tenant.PublicID()})
		if err != nil {
			t.Fatalf("GetEvent() error = %v", err)
		}

		if got, want := res.GetEvent().GetName(), "Festival"; got != want {
			t.Errorf("Event.Name = %q, want %q", got, want)
		}
	})

	tests := []struct {
		name     string
		eventID  string
		tenantID string
		token    string
		want     connectrpc.Code
	}{
		{name: "rejects tenant_access token", eventID: created.GetEventId(), token: token, want: connectrpc.CodeUnauthenticated},
		{name: "rejects service token without tenant context that names another tenant", eventID: created.GetEventId(), tenantID: other.PublicID(), token: internalJWTs(t).service, want: connectrpc.CodePermissionDenied},
		{name: "rejects service token of the event's tenant that names another tenant", eventID: created.GetEventId(), tenantID: other.PublicID(), token: p.mintServiceToken(t, tenant.PublicID()), want: connectrpc.CodePermissionDenied},
		{name: "rejects service token of another tenant that names the event's tenant", eventID: created.GetEventId(), tenantID: tenant.PublicID(), token: p.mintServiceToken(t, other.PublicID()), want: connectrpc.CodePermissionDenied},
		{name: "rejects service token without tenant context", eventID: created.GetEventId(), token: internalJWTs(t).service, want: connectrpc.CodeUnauthenticated},
		{name: "rejects service token of another tenant", eventID: created.GetEventId(), token: p.mintServiceToken(t, other.PublicID()), want: connectrpc.CodePermissionDenied},
		{name: "reports unknown public IDs as not found", eventID: "0000000000000000", token: p.mintServiceToken(t, tenant.PublicID()), want: connectrpc.CodeNotFound},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := p.tenantClient.GetEvent(authorized(context.Background(), tt.token), &tenantv1.GetEventRequest{EventId: tt.eventID, TenantId: tt.tenantID})
			if got := connectrpc.CodeOf(err); got != tt.want {
				t.Fatalf("GetEvent() error code = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestTransitionEventStatusOverTransport(t *testing.T) {
	p := newProcess(t)
	tenant := p.createTenant(t, "0123456789abcdef", "Status Host")
	p.addTenantMember(t, tenant.ID(), callerSubject, relationdomain.RoleOwner)
	token := p.mintTenantAccessToken(t, tenant.PublicID())
	eventID := p.createEvent(t, token, tenant.PublicID(), "Status Event").GetEventId()

	transition := func(eventID string, to tenantv1.EventStatus) (*tenantv1.Event, error) {
		t.Helper()

		response, err := p.tenantClient.TransitionEventStatus(authorized(context.Background(), token), &tenantv1.TransitionEventStatusRequest{EventId: eventID, To: to})
		if err != nil {
			return nil, err
		}

		return response.GetEvent(), nil
	}

	for _, want := range []tenantv1.EventStatus{
		tenantv1.EventStatus_EVENT_STATUS_OPEN,
		tenantv1.EventStatus_EVENT_STATUS_LOCKED,
		tenantv1.EventStatus_EVENT_STATUS_OPEN,
		tenantv1.EventStatus_EVENT_STATUS_LOCKED,
		tenantv1.EventStatus_EVENT_STATUS_CLOSED,
		tenantv1.EventStatus_EVENT_STATUS_OPEN,
		tenantv1.EventStatus_EVENT_STATUS_LOCKED,
		tenantv1.EventStatus_EVENT_STATUS_CLOSED,
		tenantv1.EventStatus_EVENT_STATUS_ARCHIVED,
		tenantv1.EventStatus_EVENT_STATUS_CLOSED,
	} {
		event, err := transition(eventID, want)
		if err != nil {
			t.Fatalf("TransitionEventStatus(%v) error = %v", want, err)
		}

		if got := event.GetStatus(); got != want {
			t.Errorf("Event.Status = %v, want %v", got, want)
		}
	}

	_, err := transition(eventID, tenantv1.EventStatus_EVENT_STATUS_LOCKED)
	if got, want := connectrpc.CodeOf(err), connectrpc.CodeFailedPrecondition; got != want {
		t.Errorf("invalid transition error code = %v, want %v", got, want)
	}

	t.Run("discards a draft event and restores it as closed", func(t *testing.T) {
		draftID := p.createEvent(t, token, tenant.PublicID(), "Discarded Event").GetEventId()

		for _, want := range []tenantv1.EventStatus{
			tenantv1.EventStatus_EVENT_STATUS_ARCHIVED,
			tenantv1.EventStatus_EVENT_STATUS_CLOSED,
		} {
			event, err := transition(draftID, want)
			if err != nil {
				t.Fatalf("TransitionEventStatus(%v) error = %v", want, err)
			}

			if got := event.GetStatus(); got != want {
				t.Errorf("Event.Status = %v, want %v", got, want)
			}
		}
	})
}

func TestTransitionEventStatusOverTransportRejectsForeignEvent(t *testing.T) {
	p := newProcess(t)
	tenant := p.createTenant(t, "0123456789abcdef", "Own Tenant")
	other := p.createTenant(t, "fedcba9876543210", "Other Tenant")
	p.addTenantMember(t, other.ID(), callerSubject, relationdomain.RoleOwner)
	otherEvent := p.createEvent(t, p.mintTenantAccessToken(t, other.PublicID()), other.PublicID(), "Other Festival")

	_, err := p.tenantClient.TransitionEventStatus(authorized(context.Background(), p.mintTenantAccessToken(t, tenant.PublicID())), &tenantv1.TransitionEventStatusRequest{
		EventId: otherEvent.GetEventId(),
		To:      tenantv1.EventStatus_EVENT_STATUS_OPEN,
	})
	if got, want := connectrpc.CodeOf(err), connectrpc.CodePermissionDenied; got != want {
		t.Fatalf("TransitionEventStatus(foreign event) error code = %v, want %v", got, want)
	}
}

func TestTransitionEventStatusOverTransportRejectsInvalidRequest(t *testing.T) {
	p := newProcess(t)

	_, err := p.tenantClient.TransitionEventStatus(authorized(context.Background(), internalJWTs(t).tenantAccess), &tenantv1.TransitionEventStatusRequest{})
	if got, want := connectrpc.CodeOf(err), connectrpc.CodeInvalidArgument; got != want {
		t.Fatalf("TransitionEventStatus() error code = %v, want %v", got, want)
	}

	_, err = p.tenantClient.TransitionEventStatus(authorized(context.Background(), internalJWTs(t).tenantAccess), &tenantv1.TransitionEventStatusRequest{
		EventId: "0000000000000000",
		To:      tenantv1.EventStatus_EVENT_STATUS_OPEN,
	})
	if got, want := connectrpc.CodeOf(err), connectrpc.CodeNotFound; got != want {
		t.Fatalf("TransitionEventStatus() error code = %v, want %v", got, want)
	}
}

func (p *process) changeTenantContract(tenantID, contractPlan, token string) error {
	_, err := p.tenantClient.ChangeTenantContract(authorized(context.Background(), token), &tenantv1.ChangeTenantContractRequest{TenantId: tenantID, ContractPlan: contractPlan})

	return err
}

func (p *process) archiveTenant(tenantID, token string) (*tenantv1.Tenant, error) {
	res, err := p.tenantClient.ArchiveTenant(authorized(context.Background(), token), &tenantv1.ArchiveTenantRequest{TenantId: tenantID})
	if err != nil {
		return nil, err
	}

	return res.GetTenant(), nil
}

func TestChangeTenantContractOverTransport(t *testing.T) {
	p := newProcess(t)
	tenant := p.createTenant(t, "0123456789abcdef", "Contract Host")
	p.addTenantMember(t, tenant.ID(), callerSubject, relationdomain.RoleOwner)
	token := p.mintTenantAccessToken(t, tenant.PublicID())

	res, err := p.tenantClient.ChangeTenantContract(authorized(context.Background(), token), &tenantv1.ChangeTenantContractRequest{TenantId: tenant.PublicID(), ContractPlan: "enterprise"})
	if err != nil {
		t.Fatalf("ChangeTenantContract() error = %v", err)
	}

	if got, want := res.GetTenant().GetContractPlan(), "enterprise"; got != want {
		t.Errorf("Tenant.ContractPlan = %q, want %q", got, want)
	}

	if got, want := res.GetTenant().GetTenantId(), tenant.PublicID(); got != want {
		t.Errorf("Tenant.TenantId = %q, want %q", got, want)
	}

	stored, err := p.tenants.FindTenantByPublicID(context.Background(), tenant.PublicID())
	if err != nil {
		t.Fatalf("FindTenantByPublicID() error = %v", err)
	}

	if got, want := stored.ContractPlan(), "enterprise"; got != want {
		t.Errorf("stored contract plan = %q, want %q", got, want)
	}

	if stored.Archived() {
		t.Error("stored tenant is archived after a contract change, want not archived")
	}
}

// TestArchiveTenantOverTransport covers the soft delete: the tenant keeps its
// identifier, name and events, writes are refused afterwards, and reads keep
// working.
func TestArchiveTenantOverTransport(t *testing.T) {
	p := newProcess(t)
	tenant := p.createTenant(t, "0123456789abcdef", "Archive Host")
	p.addTenantMember(t, tenant.ID(), callerSubject, relationdomain.RoleOwner)
	token := p.mintTenantAccessToken(t, tenant.PublicID())
	event := p.createEvent(t, token, tenant.PublicID(), "Festival")

	archived, err := p.archiveTenant(tenant.PublicID(), token)
	if err != nil {
		t.Fatalf("ArchiveTenant() error = %v", err)
	}

	if !archived.GetArchived() {
		t.Error("Tenant.Archived = false, want true")
	}

	// The identifier and the name survive the soft delete.
	if got, want := archived.GetTenantId(), tenant.PublicID(); got != want {
		t.Errorf("Tenant.TenantId = %q, want %q", got, want)
	}

	if got, want := archived.GetName(), tenant.Name(); got != want {
		t.Errorf("Tenant.Name = %q, want %q", got, want)
	}

	t.Run("writes are refused", func(t *testing.T) {
		_, err := p.tenantClient.CreateEvent(authorized(context.Background(), token), &tenantv1.CreateEventRequest{TenantId: tenant.PublicID(), Name: "Second Festival"})
		if got, want := connectrpc.CodeOf(err), connectrpc.CodeFailedPrecondition; got != want {
			t.Errorf("CreateEvent() error code = %v, want %v", got, want)
		}

		_, err = p.archiveTenant(tenant.PublicID(), token)
		if got, want := connectrpc.CodeOf(err), connectrpc.CodeFailedPrecondition; got != want {
			t.Errorf("second ArchiveTenant() error code = %v, want %v", got, want)
		}
	})

	t.Run("reads keep working", func(t *testing.T) {
		list, err := p.tenantClient.ListEvents(authorized(context.Background(), token), &tenantv1.ListEventsRequest{TenantId: tenant.PublicID()})
		if err != nil {
			t.Fatalf("ListEvents() after archiving error = %v", err)
		}

		if got, want := len(list.GetEvents()), 1; got != want {
			t.Fatalf("event count = %d, want %d", got, want)
		}

		got, err := p.tenantClient.GetEvent(authorized(context.Background(), p.mintServiceToken(t, tenant.PublicID())), &tenantv1.GetEventRequest{EventId: event.GetEventId()})
		if err != nil {
			t.Fatalf("GetEvent() after archiving error = %v", err)
		}

		// The events of an archived tenant keep their status.
		if got, want := got.GetEvent().GetStatus(), event.GetStatus(); got != want {
			t.Errorf("Event.Status after archiving = %v, want %v", got, want)
		}
	})
}

// TestAdministrativeTenantWritesOverTransportRejections covers the current
// permission check and the request-level gates of both administrative writes.
// The subtests run in order: they change the caller's membership as they go.
func TestAdministrativeTenantWritesOverTransportRejections(t *testing.T) {
	p := newProcess(t)
	tenant := p.createTenant(t, "0123456789abcdef", "Contract Host")
	other := p.createTenant(t, "fedcba9876543210", "Other Tenant")
	token := p.mintTenantAccessToken(t, tenant.PublicID())
	otherToken := p.mintTenantAccessToken(t, other.PublicID())
	pending := p.startRegistration(t, "Pending Tenant").GetTenant().GetTenantId()

	t.Run("subject without a membership", func(t *testing.T) {
		// The token's scope says tenant.write, but the caller belongs to no
		// tenant, so the current permission check refuses the write.
		err := p.changeTenantContract(tenant.PublicID(), "enterprise", token)
		if got, want := connectrpc.CodeOf(err), connectrpc.CodePermissionDenied; got != want {
			t.Errorf("ChangeTenantContract() error code = %v, want %v", got, want)
		}
	})

	t.Run("role that cannot issue tenant.write", func(t *testing.T) {
		p.addTenantMember(t, tenant.ID(), callerSubject, relationdomain.RoleOwner)
		p.changeTenantRole(t, tenant.ID(), callerSubject, relationdomain.RoleStaff)

		err := p.changeTenantContract(tenant.PublicID(), "enterprise", token)
		if got, want := connectrpc.CodeOf(err), connectrpc.CodePermissionDenied; got != want {
			t.Errorf("ChangeTenantContract() error code = %v, want %v", got, want)
		}

		_, err = p.archiveTenant(tenant.PublicID(), token)
		if got, want := connectrpc.CodeOf(err), connectrpc.CodePermissionDenied; got != want {
			t.Errorf("ArchiveTenant() error code = %v, want %v", got, want)
		}
	})

	// The caller owns the tenant from here on: what is left are the gates on
	// the request and on the tenant itself.
	p.changeTenantRole(t, tenant.ID(), callerSubject, relationdomain.RoleOwner)

	tests := []struct {
		name         string
		tenantID     string
		contractPlan string
		token        string
		want         connectrpc.Code
	}{
		{name: "missing contract plan", tenantID: tenant.PublicID(), contractPlan: "", token: token, want: connectrpc.CodeInvalidArgument},
		{name: "token of another tenant", tenantID: tenant.PublicID(), contractPlan: "enterprise", token: otherToken, want: connectrpc.CodePermissionDenied},
		{name: "pending_owner tenant", tenantID: pending, contractPlan: "enterprise", token: p.mintTenantAccessToken(t, pending), want: connectrpc.CodeFailedPrecondition},
		{name: "unknown tenant", tenantID: "0000000000000000", contractPlan: "enterprise", token: p.mintTenantAccessToken(t, "0000000000000000"), want: connectrpc.CodeNotFound},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := p.changeTenantContract(tt.tenantID, tt.contractPlan, tt.token)
			if got := connectrpc.CodeOf(err); got != tt.want {
				t.Fatalf("ChangeTenantContract() error code = %v, want %v", got, tt.want)
			}
		})
	}

	// None of the rejections changed the tenant.
	stored, err := p.tenants.FindTenantByPublicID(context.Background(), tenant.PublicID())
	if err != nil {
		t.Fatalf("FindTenantByPublicID() error = %v", err)
	}

	if got, want := stored.ContractPlan(), "standard"; got != want {
		t.Errorf("stored contract plan = %q, want %q", got, want)
	}

	if stored.Archived() {
		t.Error("stored tenant is archived after the rejected writes, want not archived")
	}
}
