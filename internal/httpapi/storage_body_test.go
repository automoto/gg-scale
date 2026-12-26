package httpapi

import (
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
