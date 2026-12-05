package mailer

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

func sendN(m Mailer, n int) []error {
	errs := make([]error, n)
	for i := range errs {
		errs[i] = m.Send(context.Background(), Message{})
	}
	return errs
}

// cappedAt returns a capped mailer whose clock the test sets.
func cappedAt(perHour int, now *time.Time) Mailer {
	m := Capped(stubMailer{}, perHour).(*cappedMailer)
	m.now = func() time.Time { return *now }
	return m
}

func TestCapped_should_refuse_sends_above_the_hourly_ceiling(t *testing.T) {
	errs := sendN(Capped(stubMailer{}, 2), 3)

	assert.Equal(t, []error{nil, nil, ErrSendLimit}, errs)
}

func TestCapped_should_allow_one_more_send_after_one_refill_interval(t *testing.T) {
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	m := cappedAt(2, &now)
	sendN(m, 3)

	now = now.Add(30 * time.Minute)

	assert.Equal(t, []error{nil, ErrSendLimit}, sendN(m, 2))
}

func TestCapped_should_not_refill_before_the_interval(t *testing.T) {
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	m := cappedAt(2, &now)
	sendN(m, 2)

	now = now.Add(29 * time.Minute)

	assert.Equal(t, []error{ErrSendLimit}, sendN(m, 1))
}

func TestCapped_should_allow_exactly_the_ceiling_under_concurrent_sends(t *testing.T) {
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	m := cappedAt(10, &now)
	var ok atomic.Int64
	var wg sync.WaitGroup

	for range 50 {
		wg.Go(func() {
			if m.Send(context.Background(), Message{}) == nil {
				ok.Add(1)
			}
		})
	}
	wg.Wait()

	assert.Equal(t, int64(10), ok.Load())
}

func TestCapped_should_not_limit_when_ceiling_is_zero(t *testing.T) {
	inner := stubMailer{}

	assert.Equal(t, Mailer(inner), Capped(inner, 0))
}

func TestMetered_should_record_limited_for_a_capped_send(t *testing.T) {
	rec := &recorder{}

	sendN(Metered(Capped(stubMailer{}, 1), rec), 2)

	assert.Equal(t, []string{sendResultOK, sendResultLimited}, rec.results)
}
