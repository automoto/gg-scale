package turnstile

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

func newTestVerifier(t *testing.T, status int, body string) (*Verifier, *int) {
	t.Helper()
	calls := new(int)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		*calls++
		_ = r.ParseForm()
		assert.Equal(t, "secret", r.PostForm.Get("secret"))
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	v := New("site", "secret")
	v.endpoint = srv.URL
	return v, calls
}

func TestNew_should_return_nil_unless_both_keys_are_set(t *testing.T) {
	assert.Equal(t, []bool{true, true, true}, []bool{New("", "") == nil, New("site", "") == nil, New("", "secret") == nil})
}

func TestVerify_should_accept_when_verifier_is_nil(t *testing.T) {
	var v *Verifier

	assert.NoError(t, v.Verify(context.Background(), "", ""))
}

func TestKey_should_be_empty_when_verifier_is_nil(t *testing.T) {
	var v *Verifier

	assert.Empty(t, v.Key())
}

func TestVerify_should_accept_a_successful_token(t *testing.T) {
	v, _ := newTestVerifier(t, http.StatusOK, `{"success":true}`)

	assert.NoError(t, v.Verify(context.Background(), "tok", "203.0.113.1"))
}

func TestVerify_should_fail_a_rejected_token(t *testing.T) {
	v, _ := newTestVerifier(t, http.StatusOK, `{"success":false,"error-codes":["invalid-input-response"]}`)

	assert.ErrorIs(t, v.Verify(context.Background(), "tok", ""), ErrFailed)
}

func TestVerify_should_fail_without_a_call_for_a_bad_token(t *testing.T) {
	v, calls := newTestVerifier(t, http.StatusOK, `{"success":true}`)

	errs := []error{v.Verify(context.Background(), "", ""), v.Verify(context.Background(), strings.Repeat("a", 2049), "")}

	assert.Equal(t, []any{true, true, 0}, []any{errs[0] == ErrFailed, errs[1] == ErrFailed, *calls})
}

func TestVerify_should_treat_internal_error_as_unavailable(t *testing.T) {
	v, _ := newTestVerifier(t, http.StatusOK, `{"success":false,"error-codes":["internal-error"]}`)

	err := v.Verify(context.Background(), "tok", "")

	assert.Equal(t, []bool{true, false}, []bool{err != nil, errors.Is(err, ErrFailed)})
}

func TestVerify_should_fail_closed_when_siteverify_errors(t *testing.T) {
	v, _ := newTestVerifier(t, http.StatusInternalServerError, ``)

	err := v.Verify(context.Background(), "tok", "")

	assert.Equal(t, []bool{true, false}, []bool{err != nil, err == ErrFailed})
}

func TestVerify_should_fail_closed_when_siteverify_is_unreachable(t *testing.T) {
	v := New("site", "secret")
	v.endpoint = "http://127.0.0.1:1"

	err := v.Verify(context.Background(), "tok", "")

	assert.Equal(t, []bool{true, false}, []bool{err != nil, err == ErrFailed})
}

func postedForm(token string) *http.Request {
	r := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(ResponseField+"="+token))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	_ = r.ParseForm()
	return r
}

func TestCheck_should_map_results_to_status(t *testing.T) {
	ok, _ := newTestVerifier(t, http.StatusOK, `{"success":true}`)
	down, _ := newTestVerifier(t, http.StatusInternalServerError, ``)
	cases := map[string]struct {
		v     *Verifier
		token string
		want  int
	}{
		"off":     {nil, "", 0},
		"passed":  {ok, "tok", 0},
		"missing": {ok, "", http.StatusForbidden},
		"down":    {down, "tok", http.StatusServiceUnavailable},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			status, _ := c.v.Check(postedForm(c.token), "")

			assert.Equal(t, c.want, status)
		})
	}
}
