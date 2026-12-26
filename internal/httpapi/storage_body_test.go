package httpapi

import (
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/assert"
)

func putStorageValue(h http.Handler, contentType, value string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPut, "/v1/storage/objects/k", strings.NewReader(value))
	req.Header.Set("Content-Type", contentType)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func newStorageRoutes() http.Handler {
	r := chi.NewRouter()
	r.Route("/v1", func(r chi.Router) {
		registerStorageRoutes(groupAPI(r, newHumaConfig("test")), Deps{})
	})
	return r
}

// A value that is decoded into Go values takes up to 40 times its size in
// memory. Each element of the array would then be an allocation.
func TestStoragePut_should_not_decode_the_value(t *testing.T) {
	h := newStorageRoutes()
	value := "[" + strings.Repeat("{},", 50000) + "{}]"

	allocs := testing.AllocsPerRun(1, func() { putStorageValue(h, "application/json", value) })

	assert.Less(t, allocs, float64(5000))
}

func TestStoragePut_should_refuse_other_content_types(t *testing.T) {
	h := newStorageRoutes()

	got := putStorageValue(h, "text/plain", `{"valid":true}`)

	assert.Equal(t, http.StatusUnsupportedMediaType, got.Code, got.Body.String())
}

func TestStorageValue_storedSize_should_count_all_digits(t *testing.T) {
	tests := []struct {
		name, value string
		want        int64
	}{
		{"no_exponent", `{"a":[true,false,null,1.5]}`, 27},
		{"large_exponent", `1e308`, 309},
		{"plus_sign", `1E+10`, 11},
		{"zero_exponent", `15e0`, 2},
		{"fraction_becomes_whole", `-1.5e3`, 5},
		{"fraction_stays", `1.2345e2`, 6},
		{"negative_exponent", `[2.5e-7,1]`, 14},
		{"negative_exponent_inside_the_whole_part", `1234e-2`, 5},
		{"zero_with_an_exponent", `0e1000`, 1},
		{"leading_zeros_in_the_fraction", `0.001e2`, 3},
		{"text", `{"a1e99":"1e99 \" 2e99"}`, 24},
		{"text_that_ends_with_a_backslash", `["\\",1e9]`, 17},
		{"exponent_that_no_number_has", `1e99999999999`, math.MaxInt64},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, storageValue(tt.value).storedSize())
		})
	}
}
