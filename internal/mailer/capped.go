package mailer

import (
	"context"
	"errors"
	"time"

	"golang.org/x/time/rate"
)

// ErrSendLimit is returned when the hourly mail ceiling is reached.
var ErrSendLimit = errors.New("mailer: hourly send limit reached")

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
	return &cappedMailer{inner: inner, limit: rate.NewLimiter(rate.Every(time.Hour/time.Duration(perHour)), perHour)}
}

type cappedMailer struct {
	inner Mailer
	limit *rate.Limiter
}

func (m *cappedMailer) Send(ctx context.Context, msg Message) error {
	if !m.limit.Allow() {
		return ErrSendLimit
	}
	return m.inner.Send(ctx, msg)
}
