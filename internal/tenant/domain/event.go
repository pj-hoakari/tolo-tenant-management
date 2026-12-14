package domain

import (
	"errors"
	"fmt"
	"time"
)

//go:generate go tool stringer -type=EventStatus -trimprefix=Event -linecomment -output=event_enum_string.go

const (
	EventStatusUnspecified EventStatus = iota // unspecified
	EventStatusDraft                          // draft
	EventStatusOpen                           // open
	EventStatusLocked                         // locked
	EventStatusClosed                         // closed
	EventStatusArchived                       // archived
)

var (
	ErrInvalidEventStatusTransition = errors.New("invalid event status transition")
	ErrEventEndsBeforeStart         = errors.New("event ends before it starts")
)

// EventStatus is the lifecycle state of an event.
type EventStatus uint8

// ParseEventStatus maps a string representation (as produced by String) back to an EventStatus.
func ParseEventStatus(s string) (EventStatus, error) {
	for st := EventStatusUnspecified; st <= EventStatusArchived; st++ {
		if st.String() == s {
			return st, nil
		}
	}

	return EventStatusUnspecified, fmt.Errorf("invalid event status %q", s)
}

// Event is an immutable event model.
type Event struct {
	id             string
	publicID       string
	tenantID       string
	tenantPublicID string
	name           string
	status         EventStatus
	venueName      string
	startsAt       time.Time
	endsAt         time.Time
}

func NewEvent(id, publicID, tenantID, tenantPublicID, name string, status EventStatus) Event {
	return Event{
		id:             id,
		publicID:       publicID,
		tenantID:       tenantID,
		tenantPublicID: tenantPublicID,
		name:           name,
		status:         status,
		venueName:      "",
		startsAt:       time.Time{},
		endsAt:         time.Time{},
	}
}

func (e Event) ID() string             { return e.id }
func (e Event) PublicID() string       { return e.publicID }
func (e Event) TenantID() string       { return e.tenantID }
func (e Event) TenantPublicID() string { return e.tenantPublicID }
func (e Event) Name() string           { return e.name }
func (e Event) Status() EventStatus    { return e.status }
func (e Event) VenueName() string      { return e.venueName }
func (e Event) StartsAt() time.Time    { return e.startsAt }
func (e Event) EndsAt() time.Time      { return e.endsAt }

func (e Event) Revise(name, venueName string, startsAt, endsAt time.Time) (Event, error) {
	startsAt = startsAt.UTC().Truncate(time.Microsecond)
	endsAt = endsAt.UTC().Truncate(time.Microsecond)

	if !startsAt.IsZero() && !endsAt.IsZero() && endsAt.Before(startsAt) {
		return Event{}, ErrEventEndsBeforeStart
	}

	e.name = name
	e.venueName = venueName
	e.startsAt = startsAt
	e.endsAt = endsAt

	return e, nil
}

// TransitionTo returns a copy of the event in the requested status. The
// lifecycle permits its normal progression, discarding a draft, and the
// documented recovery paths.
func (e Event) TransitionTo(status EventStatus) (Event, error) {
	if !canTransitionEventStatus(e.status, status) {
		return Event{}, ErrInvalidEventStatusTransition
	}

	e.status = status

	return e, nil
}

func canTransitionEventStatus(from, to EventStatus) bool {
	switch from {
	case EventStatusUnspecified:
		return false
	case EventStatusDraft:
		// Archiving a draft discards it; archived events come back as closed,
		// never as drafts.
		return to == EventStatusOpen || to == EventStatusArchived
	case EventStatusOpen:
		return to == EventStatusLocked
	case EventStatusLocked:
		return to == EventStatusClosed || to == EventStatusOpen
	case EventStatusClosed:
		return to == EventStatusArchived || to == EventStatusOpen
	case EventStatusArchived:
		return to == EventStatusClosed
	default:
		return false
	}
}
