package httpapi

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/danielgtaylor/huma/v2"
	"github.com/stretchr/testify/assert"
)

func TestAuthSignup_should_return_403_when_player_signup_disabled(t *testing.T) {
	in := &signupInput{}
	in.Body.Email = "new@example.com"
	in.Body.Password = "correct-horse-battery"

	_, err := authSignup(Deps{PlayerSignupDisabled: true})(context.Background(), in)

	var se huma.StatusError
	if assert.True(t, errors.As(err, &se)) {
		assert.Equal(t, http.StatusForbidden, se.GetStatus())
	}
}
