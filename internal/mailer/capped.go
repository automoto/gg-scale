package mailer

import (
	"context"
	"errors"
	"time"

	"golang.org/x/time/rate"
)

// ErrSendLimit is returned when the hourly mail ceiling is reached.
var ErrSendLimit = errors.New("mailer: hourly send limit reached")

// ErrDeliveryUnknown is returned when the connection ended before the answer to
// the message. The mail server can have it or not.
var ErrDeliveryUnknown = errors.New("mailer: delivery unknown")

// Capped limits inner to perHour sends, refilled evenly across the hour.
// perHour <= 0 returns inner unchanged.
//
// ponytail: per process, so the real ceiling is perHour times the API
// instances (more during a release overlap) and a restart refills it. Move the
// counter to Postgres if one shared ceiling is needed.
func Capped(inner Mailer, perHour int) Mailer {
	if perHour <= 0 {
		return inner
	}
	return &cappedMailer{inner: inner, limit: rate.NewLimiter(rate.Every(time.Hour/time.Duration(perHour)), perHour), now: time.Now}
}

type cappedMailer struct {
	inner Mailer
	limit *rate.Limiter
	now   func() time.Time
}

func (m *cappedMailer) Send(ctx context.Context, msg Message) error {
	if !m.limit.AllowN(m.now(), 1) {
		return ErrSendLimit
	}
	return m.inner.Send(ctx, msg)
}
