package httpapi

import (
	"net/http"
	"testing"

	"github.com/danielgtaylor/huma/v2"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Postgres uses SQLSTATE 54000 for a value that is too long for an index, and
// also for limits of the server itself.
func TestServerError_should_blame_the_client_only_for_a_value_that_is_too_long(t *testing.T) {
	for message, want := range map[string]int{
		`index row size 5480 exceeds btree version 4 maximum 2704 for index "x"`: http.StatusBadRequest,
		"index row requires 10936 bytes, maximum size is 8191":                   http.StatusBadRequest,
		"too many notifications in the NOTIFY queue":                             http.StatusInternalServerError,
	} {
		t.Run(message, func(t *testing.T) {
			err := serverError(t.Context(), "test", &pgconn.PgError{Code: "54000", Message: message})

			var status huma.StatusError
			require.ErrorAs(t, err, &status)
			assert.Equal(t, want, status.GetStatus())
		})
	}
}
