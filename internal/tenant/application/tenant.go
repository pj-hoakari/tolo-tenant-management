// Package application contains use cases for the tenant context.
package application

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/pj-hoakari/tolo-tenant-management/internal/identifier"
	"github.com/pj-hoakari/tolo-tenant-management/internal/onetimetoken"
	relationdomain "github.com/pj-hoakari/tolo-tenant-management/internal/relation/domain"
	"github.com/pj-hoakari/tolo-tenant-management/internal/tenant/domain"
	"github.com/pj-hoakari/tolo-tenant-management/internal/tenant/repository"
	"github.com/pj-hoakari/tolo-tenant-management/internal/tenantctx"
)

var (
	ErrTenantNameRequired         = errors.New("tenant name is required")
	ErrTenantContractPlanRequired = errors.New("tenant contract plan is required")
	ErrTenantIDRequired           = errors.New("tenant ID is required")
	ErrEventNameRequired          = errors.New("event name is required")
	ErrEventIDRequired            = errors.New("event ID is required")
	ErrEventStatusRequired        = errors.New("event status is required")
	ErrSubdomainRequired          = errors.New("subdomain is required")
	// ErrTenantPendingOwner rejects business operations on a tenant whose
	// owner has not claimed it yet.
	ErrTenantPendingOwner = errors.New("tenant is pending an owner")
	// ErrOwnershipClaimTokenRequired rejects a claim without a token.
	ErrOwnershipClaimTokenRequired = errors.New("ownership claim token is required")
	// ErrOwnershipClaimRejected covers every way a claim can fail to match:
	// the tenant is not pending, the token is wrong, expired, or already used.
	// The reasons are deliberately not distinguished.
	ErrOwnershipClaimRejected = errors.New("ownership claim rejected")
	ErrCreatorNotMember       = errors.New("event creator does not belong to the tenant")
)

// DefaultOwnershipClaimTTL is how long a pending_owner tenant waits for
// ClaimTenantOwnership before it expires.
const DefaultOwnershipClaimTTL = time.Hour

// StartTenantRegistrationInput contains the values accepted by the
// StartTenantRegistration use case.
type StartTenantRegistrationInput struct {
	Name         string
	ContractPlan string
}

// TenantRegistration is the outcome of StartTenantRegistration. ClaimToken is
// the plaintext one-time token; it is returned here and nowhere else.
type TenantRegistration struct {
	Tenant     domain.Tenant
	ClaimToken string
	ExpiresAt  time.Time
}

// CreateEventInput contains the values accepted by the CreateEvent use case.
// TenantPublicID is the target tenant taken from the request; it is
// cross-checked against the authenticated tenant carried in the context.
type CreateEventInput struct {
	TenantPublicID string
	Name           string
	VenueName      string
	StartsAt       time.Time
	EndsAt         time.Time
}

type UpdateEventInput struct {
	EventPublicID string
	Name          string
	VenueName     string
	StartsAt      time.Time
	EndsAt        time.Time
}

// TransitionEventStatusInput contains the requested event status change.
type TransitionEventStatusInput struct {
	EventPublicID string
	To            domain.EventStatus
}

// StartTenantRegistrationUseCase creates a pending_owner tenant without
// authentication.
type StartTenantRegistrationUseCase interface {
	StartTenantRegistration(context.Context, StartTenantRegistrationInput) (TenantRegistration, error)
}

// ClaimTenantOwnershipInput contains the values accepted by the
// ClaimTenantOwnership use case. The claiming user is the authenticated
// subject carried in the context.
type ClaimTenantOwnershipInput struct {
	TenantPublicID string
	ClaimToken     string
	Subdomain      string
	DisplayName    string
}

// ClaimTenantOwnershipUseCase turns a pending_owner tenant into an owned one.
type ClaimTenantOwnershipUseCase interface {
	ClaimTenantOwnership(context.Context, ClaimTenantOwnershipInput) (domain.Tenant, error)
}

type GetTenantUseCase interface {
	GetTenant(context.Context, string) (domain.Tenant, error)
}

type ResolveTenantSubdomainUseCase interface {
	ResolveTenantSubdomain(context.Context, string) (string, error)
}

// ChangeTenantContractInput contains the values accepted by the
// ChangeTenantContract use case.
type ChangeTenantContractInput struct {
	TenantPublicID string
	ContractPlan   string
}

// ArchiveTenantInput names the tenant the ArchiveTenant use case archives.
type ArchiveTenantInput struct {
	TenantPublicID string
}

// ChangeTenantContractUseCase moves a tenant to another contract plan.
type ChangeTenantContractUseCase interface {
	ChangeTenantContract(context.Context, ChangeTenantContractInput) (domain.Tenant, error)
}

// ArchiveTenantUseCase soft-deletes a tenant.
type ArchiveTenantUseCase interface {
	ArchiveTenant(context.Context, ArchiveTenantInput) (domain.Tenant, error)
}

// CreateEventUseCase creates an event for a tenant.
type CreateEventUseCase interface {
	CreateEvent(context.Context, CreateEventInput) (domain.Event, error)
}

// TransitionEventStatusUseCase changes an event's lifecycle status.
type TransitionEventStatusUseCase interface {
	TransitionEventStatus(context.Context, TransitionEventStatusInput) (domain.Event, error)
}

type UpdateEventUseCase interface {
	UpdateEvent(context.Context, UpdateEventInput) (domain.Event, error)
}

// GetEventUseCase retrieves one event by its public ID.
type GetEventUseCase interface {
	GetEvent(ctx context.Context, tenantPublicID, eventPublicID string) (domain.Event, error)
}

// ListEventsUseCase lists events belonging to the requested tenant. The bool
// argument asks for archived events to be included.
type ListEventsUseCase interface {
	ListEvents(context.Context, string, bool) ([]domain.Event, error)
}

// TenantUseCases groups the tenant operations exposed by the Connect
// transport.
type TenantUseCases interface {
	StartTenantRegistrationUseCase
	ClaimTenantOwnershipUseCase
	ResolveTenantSubdomainUseCase
	GetTenantUseCase
	ChangeTenantContractUseCase
	ArchiveTenantUseCase
	CreateEventUseCase
	TransitionEventStatusUseCase
	UpdateEventUseCase
	GetEventUseCase
	ListEventsUseCase
}

// TenantService implements tenant use cases.
type TenantService struct {
	tenantRepository  repository.TenantRepository
	transactor        repository.Transactor
	memberships       MembershipWriter
	permissions       CurrentPermissionChecker
	now               func() time.Time
	ownershipClaimTTL time.Duration
}

// Option configures a TenantService.
type Option func(*TenantService)

// WithClock replaces the wall clock, so tests can move time.
func WithClock(now func() time.Time) Option {
	return func(s *TenantService) { s.now = now }
}

// WithOwnershipClaimTTL sets how long a pending_owner tenant can be claimed.
func WithOwnershipClaimTTL(ttl time.Duration) Option {
	return func(s *TenantService) { s.ownershipClaimTTL = ttl }
}

func NewTenantService(tenantRepository repository.TenantRepository, transactor repository.Transactor, memberships MembershipWriter, permissions CurrentPermissionChecker, options ...Option) *TenantService {
	service := &TenantService{
		tenantRepository:  tenantRepository,
		transactor:        transactor,
		memberships:       memberships,
		permissions:       permissions,
		now:               time.Now,
		ownershipClaimTTL: DefaultOwnershipClaimTTL,
	}

	for _, option := range options {
		option(service)
	}

	return service
}

// StartTenantRegistration creates a pending_owner tenant and hands out the
// one-time claim token. Expired pending tenants are swept first.
func (s *TenantService) StartTenantRegistration(ctx context.Context, input StartTenantRegistrationInput) (TenantRegistration, error) {
	if input.Name == "" {
		return TenantRegistration{}, ErrTenantNameRequired
	}

	if input.ContractPlan == "" {
		return TenantRegistration{}, ErrTenantContractPlanRequired
	}

	now := s.now()

	if _, err := s.tenantRepository.DeleteExpiredPendingTenants(ctx, now); err != nil {
		return TenantRegistration{}, fmt.Errorf("sweep expired pending tenants: %w", err)
	}

	tenantID, err := identifier.NewUUIDv7()
	if err != nil {
		return TenantRegistration{}, err
	}

	publicID, err := identifier.NewPublicID()
	if err != nil {
		return TenantRegistration{}, err
	}

	claimToken, tokenHash, err := onetimetoken.New()
	if err != nil {
		return TenantRegistration{}, err
	}

	tenant := domain.NewTenant(tenantID, publicID, input.Name, input.ContractPlan, domain.TenantOwnershipStatePendingOwner, domain.Subdomain{}, false)
	claim := domain.OwnershipClaim{TokenHash: tokenHash, ExpiresAt: now.Add(s.ownershipClaimTTL)}

	if err := s.tenantRepository.CreatePendingTenant(ctx, tenant, claim); err != nil {
		return TenantRegistration{}, err
	}

	return TenantRegistration{Tenant: tenant, ClaimToken: claimToken, ExpiresAt: claim.ExpiresAt}, nil
}

// ClaimTenantOwnership verifies the one-time claim token and, in one
// transaction, records the authenticated subject as owner, moves the tenant to
// owned, and consumes the token. TenantRegistered is established by the commit
// of this transaction.
func (s *TenantService) ClaimTenantOwnership(ctx context.Context, input ClaimTenantOwnershipInput) (domain.Tenant, error) {
	if input.TenantPublicID == "" {
		return domain.Tenant{}, ErrTenantIDRequired
	}

	if input.ClaimToken == "" {
		return domain.Tenant{}, ErrOwnershipClaimTokenRequired
	}

	subdomain, err := domain.ParseSubdomain(input.Subdomain)
	if err != nil {
		return domain.Tenant{}, err
	}

	displayName, err := relationdomain.ParseDisplayName(input.DisplayName)
	if err != nil {
		return domain.Tenant{}, err
	}

	subject, ok := tenantctx.SubjectFromContext(ctx)
	if !ok {
		return domain.Tenant{}, tenantctx.ErrSubjectMissing
	}

	var owned domain.Tenant

	err = s.transactor.WithinTransaction(ctx, func(ctx context.Context) error {
		tenant, claim, err := s.tenantRepository.FindTenantByPublicIDForUpdate(ctx, input.TenantPublicID)
		if err != nil {
			return err
		}

		if !tenant.AdmitsOwnershipClaim(claim, input.ClaimToken, s.now()) {
			return ErrOwnershipClaimRejected
		}

		owned, err = tenant.ClaimOwnership(subdomain)
		if err != nil {
			return err
		}

		if err := s.memberships.AddOwner(ctx, tenant.ID(), subject, displayName); err != nil {
			return fmt.Errorf("add owner membership: %w", err)
		}

		return s.tenantRepository.MarkTenantOwned(ctx, owned)
	})
	if err != nil {
		return domain.Tenant{}, err
	}

	return owned, nil
}

func (s *TenantService) GetTenant(ctx context.Context, tenantPublicID string) (domain.Tenant, error) {
	return s.resolveTenant(ctx, tenantPublicID)
}

func (s *TenantService) ResolveTenantSubdomain(ctx context.Context, subdomain string) (string, error) {
	if subdomain == "" {
		return "", ErrSubdomainRequired
	}

	return s.tenantRepository.FindTenantPublicIDBySubdomain(ctx, subdomain)
}

// ChangeTenantContract moves the tenant to another contract plan.
func (s *TenantService) ChangeTenantContract(ctx context.Context, input ChangeTenantContractInput) (domain.Tenant, error) {
	if input.ContractPlan == "" {
		return domain.Tenant{}, ErrTenantContractPlanRequired
	}

	return s.administerTenant(ctx, input.TenantPublicID, func(tenant domain.Tenant) (domain.Tenant, error) {
		return tenant.ChangeContractPlan(input.ContractPlan), nil
	})
}

// ArchiveTenant soft-deletes the tenant: it keeps its identifier, its name,
// its events (whose status is unchanged) and its memberships, and from now on
// refuses writes while reads keep working.
func (s *TenantService) ArchiveTenant(ctx context.Context, input ArchiveTenantInput) (domain.Tenant, error) {
	return s.administerTenant(ctx, input.TenantPublicID, func(tenant domain.Tenant) (domain.Tenant, error) {
		return tenant.Archive()
	})
}

// administerTenant runs one of the administrative tenant writes. In one
// transaction it locks the tenant row, refuses a tenant that is not usable
// (still pending an owner, or already archived), re-reads the caller's current
// permission from the database
// (tenant_management_spec.md「管理系書き込みの現在権限確認」) and finally
// persists the mutation. Sharing the transaction with the write is what keeps
// the verdict from going stale: a revoked or downgraded caller cannot slip a
// write past the check.
func (s *TenantService) administerTenant(ctx context.Context, tenantPublicID string, mutate func(domain.Tenant) (domain.Tenant, error)) (domain.Tenant, error) {
	if tenantPublicID == "" {
		return domain.Tenant{}, ErrTenantIDRequired
	}

	if err := tenantctx.Ensure(ctx, tenantPublicID); err != nil {
		return domain.Tenant{}, err
	}

	var updated domain.Tenant

	err := s.transactor.WithinTransaction(ctx, func(ctx context.Context) error {
		tenant, _, err := s.tenantRepository.FindTenantByPublicIDForUpdate(ctx, tenantPublicID)
		if err != nil {
			return err
		}

		if !tenant.Owned() {
			return ErrTenantPendingOwner
		}

		if tenant.Archived() {
			return repository.ErrTenantArchived
		}

		allowed, err := s.permissions.Allowed(ctx, tenant.ID(), ScopeTenantWrite)
		if err != nil {
			return err
		}

		if !allowed {
			return ErrPermissionDenied
		}

		updated, err = mutate(tenant)
		if err != nil {
			return err
		}

		return s.tenantRepository.UpdateTenant(ctx, updated)
	})
	if err != nil {
		return domain.Tenant{}, err
	}

	return updated, nil
}

// resolveTenant loads the tenant named in the request after verifying that it
// is the tenant the caller is authenticated for. The request carries the
// target explicitly; the claim is only used to confirm it. A pending_owner
// tenant accepts no business operation until its owner has claimed it.
func (s *TenantService) resolveTenant(ctx context.Context, tenantPublicID string) (domain.Tenant, error) {
	if tenantPublicID == "" {
		return domain.Tenant{}, ErrTenantIDRequired
	}

	if err := tenantctx.Ensure(ctx, tenantPublicID); err != nil {
		return domain.Tenant{}, err
	}

	tenant, err := s.tenantRepository.FindTenantByPublicID(ctx, tenantPublicID)
	if err != nil {
		return domain.Tenant{}, err
	}

	if !tenant.Owned() {
		return domain.Tenant{}, ErrTenantPendingOwner
	}

	return tenant, nil
}

// resolveEvent loads the event named in the request and verifies that it
// belongs to the tenant the caller is authenticated for. The tenant is only
// known once the event is loaded, so the check happens here.
func (s *TenantService) resolveEvent(ctx context.Context, eventPublicID string) (domain.Event, error) {
	event, err := s.tenantRepository.FindEventByPublicID(ctx, eventPublicID)
	if err != nil {
		return domain.Event{}, err
	}

	if err := tenantctx.Ensure(ctx, event.TenantPublicID()); err != nil {
		return domain.Event{}, err
	}

	return event, nil
}

func (s *TenantService) CreateEvent(ctx context.Context, input CreateEventInput) (domain.Event, error) {
	if input.Name == "" {
		return domain.Event{}, ErrEventNameRequired
	}

	tenant, err := s.resolveTenant(ctx, input.TenantPublicID)
	if err != nil {
		return domain.Event{}, err
	}

	if tenant.Archived() {
		return domain.Event{}, repository.ErrTenantArchived
	}

	subject, ok := tenantctx.SubjectFromContext(ctx)
	if !ok {
		return domain.Event{}, tenantctx.ErrSubjectMissing
	}

	eventID, err := identifier.NewUUIDv7()
	if err != nil {
		return domain.Event{}, err
	}

	publicID, err := identifier.NewPublicID()
	if err != nil {
		return domain.Event{}, err
	}

	event, err := domain.NewEvent(eventID, publicID, tenant.ID(), tenant.PublicID(), "", domain.EventStatusDraft).
		Revise(input.Name, input.VenueName, input.StartsAt, input.EndsAt)
	if err != nil {
		return domain.Event{}, err
	}

	err = s.transactor.WithinTransaction(ctx, func(ctx context.Context) error {
		role, member, err := s.permissions.CurrentRole(ctx, tenant.ID())
		if err != nil {
			return err
		}

		if !member {
			return ErrCreatorNotMember
		}

		if err := s.tenantRepository.CreateEvent(ctx, event); err != nil {
			return err
		}

		_, err = s.memberships.GrantEventRole(ctx, event.ID(), subject, role)

		return err
	})
	if err != nil {
		return domain.Event{}, err
	}

	return event, nil
}

func (s *TenantService) TransitionEventStatus(ctx context.Context, input TransitionEventStatusInput) (domain.Event, error) {
	if input.EventPublicID == "" {
		return domain.Event{}, ErrEventIDRequired
	}

	if input.To == domain.EventStatusUnspecified {
		return domain.Event{}, ErrEventStatusRequired
	}

	event, err := s.resolveEvent(ctx, input.EventPublicID)
	if err != nil {
		return domain.Event{}, err
	}

	if err := s.requireEventAccess(ctx, event); err != nil {
		return domain.Event{}, err
	}

	updatedEvent, err := event.TransitionTo(input.To)
	if err != nil {
		return domain.Event{}, err
	}

	if err := s.tenantRepository.UpdateEventStatus(ctx, updatedEvent); err != nil {
		return domain.Event{}, err
	}

	return updatedEvent, nil
}

func (s *TenantService) UpdateEvent(ctx context.Context, input UpdateEventInput) (domain.Event, error) {
	if input.EventPublicID == "" {
		return domain.Event{}, ErrEventIDRequired
	}

	if input.Name == "" {
		return domain.Event{}, ErrEventNameRequired
	}

	event, err := s.resolveEvent(ctx, input.EventPublicID)
	if err != nil {
		return domain.Event{}, err
	}

	if err := s.requireEventAccess(ctx, event); err != nil {
		return domain.Event{}, err
	}

	if event.Status() == domain.EventStatusArchived {
		return domain.Event{}, repository.ErrEventArchived
	}

	updatedEvent, err := event.Revise(input.Name, input.VenueName, input.StartsAt, input.EndsAt)
	if err != nil {
		return domain.Event{}, err
	}

	if err := s.tenantRepository.UpdateEventDetails(ctx, updatedEvent); err != nil {
		return domain.Event{}, err
	}

	return updatedEvent, nil
}

// GetEvent serves the service-to-service referential-integrity read. It
// enforces the tenant boundary: the caller's tenant context (from the service
// token's tenant_id claim, or the request when the token has none) must match
// the event's tenant.
func (s *TenantService) GetEvent(ctx context.Context, tenantPublicID, eventPublicID string) (domain.Event, error) {
	if eventPublicID == "" {
		return domain.Event{}, ErrEventIDRequired
	}

	if tenantPublicID == "" {
		return s.resolveEvent(ctx, eventPublicID)
	}

	if _, ok := tenantctx.TenantPublicIDFromContext(ctx); ok {
		if err := tenantctx.Ensure(ctx, tenantPublicID); err != nil {
			return domain.Event{}, err
		}
	}

	event, err := s.tenantRepository.FindEventByPublicID(ctx, eventPublicID)
	if err != nil {
		return domain.Event{}, err
	}

	if event.TenantPublicID() != tenantPublicID {
		return domain.Event{}, tenantctx.ErrMismatch
	}

	return event, nil
}

// ListEvents returns the tenant's events in creation order. Archived events
// are left out unless includeArchived asks for them, and the list is capped at
// repository.MaxListEvents.
func (s *TenantService) ListEvents(ctx context.Context, tenantPublicID string, includeArchived bool) ([]domain.Event, error) {
	tenant, err := s.resolveTenant(ctx, tenantPublicID)
	if err != nil {
		return nil, err
	}

	membership, err := s.callerMembership(ctx, tenant.ID())
	if err != nil {
		return nil, err
	}

	filter := repository.ListEventsFilter{IncludeArchived: includeArchived, Limit: repository.MaxListEvents, EventIDs: nil}

	if !seesAllEvents(membership) {
		for _, eventRole := range membership.EventRoles() {
			filter.EventIDs = append(filter.EventIDs, eventRole.EventID())
		}

		if len(filter.EventIDs) == 0 {
			return []domain.Event{}, nil
		}
	}

	return s.tenantRepository.ListEventsByTenantID(ctx, tenant.ID(), filter)
}

func (s *TenantService) requireEventAccess(ctx context.Context, event domain.Event) error {
	membership, err := s.callerMembership(ctx, event.TenantID())
	if err != nil {
		return err
	}

	if seesAllEvents(membership) || slices.ContainsFunc(membership.EventRoles(), func(eventRole relationdomain.EventRole) bool {
		return eventRole.EventID() == event.ID()
	}) {
		return nil
	}

	return ErrPermissionDenied
}

func (s *TenantService) callerMembership(ctx context.Context, tenantID string) (relationdomain.Membership, error) {
	membership, member, err := s.permissions.CurrentMembership(ctx, tenantID)
	if err != nil {
		return relationdomain.Membership{}, err
	}

	if !member {
		return relationdomain.Membership{}, ErrPermissionDenied
	}

	return membership, nil
}

func seesAllEvents(membership relationdomain.Membership) bool {
	return membership.TenantRole().Grants(ScopeTenantWrite)
}
