package mailer

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type stubMailer struct{ err error }

func (s stubMailer) Send(context.Context, Message) error { return s.err }

type recorder struct{ results []string }

func (r *recorder) MailSend(result string) { r.results = append(r.results, result) }

func TestMetered_records_ok_on_success(t *testing.T) {
	rec := &recorder{}
	m := Metered(stubMailer{}, rec)

	require.NoError(t, m.Send(context.Background(), Message{}))
	assert.Equal(t, []string{sendResultOK}, rec.results)
}

func TestMetered_records_error_and_propagates(t *testing.T) {
	rec := &recorder{}
	sendErr := errors.New("smtp down")
	m := Metered(stubMailer{err: sendErr}, rec)

	err := m.Send(context.Background(), Message{})
	assert.ErrorIs(t, err, sendErr, "the underlying error must still propagate")
	assert.Equal(t, []string{sendResultError}, rec.results)
}

func TestMetered_nil_recorder_returns_inner(t *testing.T) {
	inner := stubMailer{}
	assert.Equal(t, Mailer(inner), Metered(inner, nil), "nil recorder is a pass-through")
}

func TestMetered_logs_a_failed_send_without_the_address(t *testing.T) {
	var out bytes.Buffer
	before := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&out, nil)))
	t.Cleanup(func() { slog.SetDefault(before) })
	m := Metered(stubMailer{err: errors.New("server replied 550")}, &recorder{})

	_ = m.Send(t.Context(), Message{To: []string{"player@example.com"}, Subject: "Reset your password"})

	assert.Contains(t, out.String(), `subject="Reset your password" err="server replied 550"`)
	assert.NotContains(t, out.String(), "player@example.com")
}
