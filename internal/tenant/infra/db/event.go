package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jmoiron/sqlx"
	"github.com/pj-hoakari/tolo-tenant-management/internal/tenant/domain"
	"github.com/pj-hoakari/tolo-tenant-management/internal/tenant/repository"
	"github.com/pj-hoakari/tolo-tenant-management/internal/tenantctx"
)

// The write reached no row even though the tenant is present and not archived,
// so the cause is unknown. The messages name no identifier: an error message
// carries no internal primary key, tenant name, or user ID
// (tenant_management_spec.md「エラー」). The transport logs the cause
// server-side and answers the client with a fixed message.
var (
	errCreateEventNoRow = errors.New("create event: no row inserted")
	errUpdateEventNoRow = errors.New("update event: no row updated")
)

func (r *PostgresTenantRepository) CreateEvent(ctx context.Context, event domain.Event) error {
	result, err := r.executor(ctx).ExecContext(ctx, `
		INSERT INTO events (id, public_id, tenant_id, tenant_public_id, name, status, venue_name, starts_at, ends_at)
		SELECT $1, $2, $3, $4, $5, $6, $7, $8, $9
		FROM tenants
		WHERE id = $3 AND archived = FALSE`,
		event.ID(), event.PublicID(), event.TenantID(), event.TenantPublicID(), event.Name(), event.Status().String(),
		event.VenueName(), nullTime(event.StartsAt()), nullTime(event.EndsAt()))
	if err != nil {
		return mapEventConstraintError(err)
	}

	rows, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("get created event row count: %w", err)
	}

	if rows != 0 {
		return nil
	}

	tenant, err := r.FindTenantByID(ctx, event.TenantID())
	if err != nil {
		return err
	}

	if tenant.Archived() {
		return repository.ErrTenantArchived
	}

	return errCreateEventNoRow
}

func (r *PostgresTenantRepository) FindEventByPublicID(ctx context.Context, publicID string) (domain.Event, error) {
	return r.findEvent(ctx, `
		SELECT id, public_id, tenant_id, tenant_public_id, name, status, venue_name, starts_at, ends_at
		FROM events WHERE public_id = $1`, publicID)
}

func (r *PostgresTenantRepository) findEventByID(ctx context.Context, eventID string) (domain.Event, error) {
	return r.findEvent(ctx, `
		SELECT id, public_id, tenant_id, tenant_public_id, name, status, venue_name, starts_at, ends_at
		FROM events WHERE id = $1`, eventID)
}

func (r *PostgresTenantRepository) findEvent(ctx context.Context, query, value string) (domain.Event, error) {
	var row eventRow
	if err := sqlx.GetContext(ctx, r.executor(ctx), &row, query, value); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return domain.Event{}, repository.ErrEventNotFound
		}

		return domain.Event{}, err
	}

	return row.domain(ctx)
}

func (r *PostgresTenantRepository) ListEventsByTenantID(ctx context.Context, tenantID string, filter repository.ListEventsFilter) ([]domain.Event, error) {
	// A filter that asks for no limit of its own still gets the cap, so that
	// no caller can trigger an unbounded scan of a tenant's events.
	limit := filter.Limit
	if limit <= 0 {
		limit = repository.MaxListEvents
	}

	// Events carry a UUIDv7 primary key, so ordering by id is creation order.
	var rows []eventRow
	if err := sqlx.SelectContext(ctx, r.executor(ctx), &rows, `
		SELECT id, public_id, tenant_id, tenant_public_id, name, status, venue_name, starts_at, ends_at
		FROM events WHERE tenant_id = $1 AND ($2 OR status <> $3) AND ($5::uuid[] IS NULL OR id = ANY($5::uuid[]))
		ORDER BY id LIMIT $4`,
		tenantID, filter.IncludeArchived, domain.EventStatusArchived.String(), limit, filter.EventIDs); err != nil {
		return nil, err
	}

	events := make([]domain.Event, len(rows))
	for i, row := range rows {
		event, err := row.domain(ctx)
		if err != nil {
			return nil, err
		}

		events[i] = event
	}

	return events, nil
}

func (r *PostgresTenantRepository) UpdateEventStatus(ctx context.Context, event domain.Event) error {
	result, err := r.executor(ctx).ExecContext(ctx, `
		UPDATE events AS e
		SET status = $2
		FROM tenants AS t
		WHERE e.id = $1 AND e.tenant_id = t.id AND t.archived = FALSE`,
		event.ID(), event.Status().String())
	if err != nil {
		return err
	}

	return r.explainUnupdatedEvent(ctx, result, event.ID())
}

func (r *PostgresTenantRepository) UpdateEventDetails(ctx context.Context, event domain.Event) error {
	result, err := r.executor(ctx).ExecContext(ctx, `
		UPDATE events AS e
		SET name = $2, venue_name = $3, starts_at = $4, ends_at = $5
		FROM tenants AS t
		WHERE e.id = $1 AND e.tenant_id = t.id AND t.archived = FALSE AND e.status <> $6`,
		event.ID(), event.Name(), event.VenueName(), nullTime(event.StartsAt()), nullTime(event.EndsAt()), domain.EventStatusArchived.String())
	if err != nil {
		return err
	}

	return r.explainUnupdatedEvent(ctx, result, event.ID())
}

func (r *PostgresTenantRepository) explainUnupdatedEvent(ctx context.Context, result sql.Result, eventID string) error {
	rows, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("get updated event row count: %w", err)
	}

	if rows != 0 {
		return nil
	}

	storedEvent, err := r.findEventByID(ctx, eventID)
	if err != nil {
		return err
	}

	tenant, err := r.FindTenantByID(ctx, storedEvent.TenantID())
	if err != nil {
		return err
	}

	if tenant.Archived() {
		return repository.ErrTenantArchived
	}

	if storedEvent.Status() == domain.EventStatusArchived {
		return repository.ErrEventArchived
	}

	return errUpdateEventNoRow
}

type eventRow struct {
	ID             string       `db:"id"`
	PublicID       string       `db:"public_id"`
	TenantID       string       `db:"tenant_id"`
	TenantPublicID string       `db:"tenant_public_id"`
	Name           string       `db:"name"`
	Status         string       `db:"status"`
	VenueName      string       `db:"venue_name"`
	StartsAt       sql.NullTime `db:"starts_at"`
	EndsAt         sql.NullTime `db:"ends_at"`
}

func (r eventRow) domain(ctx context.Context) (domain.Event, error) {
	status, err := domain.ParseEventStatus(r.Status)
	if err != nil {
		return domain.Event{}, fmt.Errorf("parse event status: %w", err)
	}

	// Defense in depth: never return an event that belongs to a tenant other
	// than the authenticated tenant carried in the context.
	if err := tenantctx.VerifyOwnership(ctx, r.TenantPublicID); err != nil {
		return domain.Event{}, err
	}

	return domain.NewEvent(r.ID, r.PublicID, r.TenantID, r.TenantPublicID, r.Name, status).
		Revise(r.Name, r.VenueName, r.StartsAt.Time, r.EndsAt.Time)
}

func nullTime(t time.Time) sql.NullTime {
	return sql.NullTime{Time: t, Valid: !t.IsZero()}
}

func mapEventConstraintError(err error) error {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23505" && pgErr.ConstraintName == "events_public_id_key" {
		return repository.ErrEventPublicIDExists
	}

	return err
}
