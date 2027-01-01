package fleet_test

import (
	"errors"
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"

	"github.com/automoto/gg-scale/internal/fleet"
)

func TestConnectionNameError(t *testing.T) {
	other := errors.New("other")
	tests := map[string]struct {
		in   error
		want error
	}{
		"should_give_the_fixed_error_for_the_name_index": {
			in:   fmt.Errorf("update: %w", &pgconn.PgError{Code: "23505", ConstraintName: "fleet_connections_project_name_live_uidx"}),
			want: fleet.ErrConnectionNameTaken,
		},
		"should_keep_a_unique_violation_of_another_index": {
			in:   &pgconn.PgError{Code: "23505", ConstraintName: "fleet_connections_pkey"},
			want: &pgconn.PgError{Code: "23505", ConstraintName: "fleet_connections_pkey"},
		},
		"should_keep_another_code_on_the_name_index": {
			in:   &pgconn.PgError{Code: "23514", ConstraintName: "fleet_connections_project_name_live_uidx"},
			want: &pgconn.PgError{Code: "23514", ConstraintName: "fleet_connections_project_name_live_uidx"},
		},
		"should_keep_another_error": {in: other, want: other},
		"should_keep_no_error":      {in: nil, want: nil},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			got := fleet.ConnectionNameErrorForTest(tt.in)

			assert.Equal(t, tt.want, got)
		})
	}
}

func TestConnectionWriteText_should_not_take_the_name_error(t *testing.T) {
	// The name error is a field error: the form shows it at the name field.
	_, _, ok := fleet.ConnectionWriteText(fleet.ErrConnectionNameTaken)

	assert.False(t, ok)
}
