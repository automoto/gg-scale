package mailer

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
)

func sendN(m Mailer, n int) []error {
	errs := make([]error, n)
	for i := range errs {
		errs[i] = m.Send(context.Background(), Message{})
	}
	return errs
}

func TestCapped_should_refuse_sends_above_the_hourly_ceiling(t *testing.T) {
	errs := sendN(Capped(stubMailer{}, 2), 3)

	assert.Equal(t, []error{nil, nil, ErrSendLimit}, errs)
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
