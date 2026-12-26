package httpapi

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/danielgtaylor/huma/v2"
	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"

	"github.com/automoto/gg-scale/internal/ratelimit"
)

func TestServerError_status(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want int
	}{
		{"nul_byte_is_client_input", fmt.Errorf("wrap: %w", &pgconn.PgError{Code: "22021"}), http.StatusBadRequest},
		{"json_nul_escape_is_client_input", fmt.Errorf("wrap: %w", &pgconn.PgError{Code: "22P05"}), http.StatusBadRequest},
		{"number_out_of_range_is_client_input", fmt.Errorf("wrap: %w", &pgconn.PgError{Code: "22003"}), http.StatusBadRequest},
		{"other_pg_error", &pgconn.PgError{Code: "40001"}, http.StatusInternalServerError},
		{"plain_error", errors.New("boom"), http.StatusInternalServerError},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var se huma.StatusError
			errors.As(serverError(context.Background(), "test", tt.err), &se)
			assert.Equal(t, tt.want, se.GetStatus())
		})
	}
}

func TestWithClientIP_should_give_the_handler_the_source_address(t *testing.T) {
	// The test request comes from 192.0.2.1 and names 203.0.113.9 in the header.
	tests := []struct {
		name  string
		trust *ratelimit.ProxyTrust
		want  string
	}{
		{"the_peer_when_no_proxy_is_trusted", nil, "192.0.2.1"},
		{"the_forwarded_address_when_the_peer_is_a_trusted_proxy",
			ratelimit.NewProxyTrust("X-Forwarded-For", []string{"192.0.2.0/24"}), "203.0.113.9"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Arrange
			var got string
			r := chi.NewRouter()
			huma.Register(groupAPI(r, newHumaConfig("test")), huma.Operation{
				OperationID: "address", Method: http.MethodGet, Path: "/address",
				Middlewares: huma.Middlewares{withClientIP(Deps{ProxyTrust: tt.trust})},
			}, func(ctx context.Context, _ *struct{}) (*struct{}, error) {
				got = clientIPFromContext(ctx)
				return nil, nil
			})
			req := httptest.NewRequest(http.MethodGet, "/address", nil)
			req.Header.Set("X-Forwarded-For", "203.0.113.9")

			// Act
			r.ServeHTTP(httptest.NewRecorder(), req)

			// Assert
			assert.Equal(t, tt.want, got)
		})
	}
}
