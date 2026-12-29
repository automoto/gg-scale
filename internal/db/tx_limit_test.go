package db

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestTxLimit(t *testing.T) {
	tests := []struct {
		name    string
		row     int64
		release bool
		want    error
	}{
		{name: "should_wait_when_the_row_has_no_free_place", row: 1, want: context.DeadlineExceeded},
		{name: "should_give_a_place_of_another_row", row: 2},
		{name: "should_give_a_place_after_a_release", row: 1, release: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			l := NewTxLimit(1)
			release, err := takePlaces(l.Context(context.Background(), int64(1)))
			require.NoError(t, err)
			if tc.release {
				release()
			}
			ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
			defer cancel()

			_, err = takePlaces(l.Context(ctx, tc.row))

			assert.ErrorIs(t, err, tc.want)
		})
	}
}

func TestTxLimit_should_give_the_first_place_back_when_the_second_one_is_not_free(t *testing.T) {
	users, tenants := NewTxLimit(1), NewTxLimit(1)
	_, err := takePlaces(tenants.Context(context.Background(), int64(1)))
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()

	_, err = takePlaces(tenants.Context(users.Context(ctx, int64(1)), int64(1)))

	require.ErrorIs(t, err, context.DeadlineExceeded)
	assert.Empty(t, users.rows)
}

// A row can come from a cookie that anyone can send.
func TestTxLimit_should_keep_no_entry_of_a_row_that_nobody_uses(t *testing.T) {
	l := NewTxLimit(1)
	release, err := takePlaces(l.Context(context.Background(), "row"))
	require.NoError(t, err)

	release()

	assert.Empty(t, l.rows)
}

func TestWithoutTxCheck_should_take_no_place(t *testing.T) {
	l := NewTxLimit(1)
	_, err := takePlaces(l.Context(context.Background(), "row"))
	require.NoError(t, err)

	_, err = takePlaces(WithoutTxCheck(l.Context(context.Background(), "row")))

	assert.NoError(t, err)
}
