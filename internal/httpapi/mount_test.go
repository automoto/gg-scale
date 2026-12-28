package httpapi

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPasswordResetEnqueuer_should_give_the_job_the_address_in_one_form(t *testing.T) {
	// Arrange
	var got string
	enqueue := passwordResetEnqueuer(Deps{EnqueuePasswordReset: func(_ context.Context, _, email string) error {
		got = email
		return nil
	}}, "control_panel")

	// Act
	require.NoError(t, enqueue(context.Background(), " Victim@Example.TEST "))

	// Assert: the job is unique by its args, so letter case must not make a
	// new job.
	assert.Equal(t, "victim@example.test", got)
}

func TestPasswordResetEnqueuer_should_insert_the_job_when_the_client_is_gone(t *testing.T) {
	var insertErr error
	var limited bool
	enqueue := passwordResetEnqueuer(Deps{EnqueuePasswordReset: func(ctx context.Context, _, _ string) error {
		insertErr = ctx.Err()
		_, limited = ctx.Deadline()
		return insertErr
	}}, "control_panel")
	request, hangUp := context.WithCancel(context.Background())
	hangUp()

	_ = enqueue(request, "victim@example.test")

	assert.Equal(t, []any{nil, true}, []any{insertErr, limited})
}
