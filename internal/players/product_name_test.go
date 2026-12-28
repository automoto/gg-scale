package players

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/mailer"
)

func TestPlayerTwoFactorIssuer_should_use_the_product_name(t *testing.T) {
	assert.Equal(t, "GG Scale", playerTwoFactorIssuer)
}

func TestAccountMail_should_use_the_product_name(t *testing.T) {
	rec := &mailer.Recorder{}
	h := &Handler{mailer: rec, mailFrom: "a@example.com"}
	require.NoError(t, h.sendAccountVerifyEmail(context.Background(), "p@example.com", verifyBodyTmpl, "00012345"))
	require.NoError(t, h.sendAccountExistsEmail(context.Background(), "p@example.com"))
	require.Len(t, rec.Sent, 2)

	assert.Equal(t, "Your GG Scale verification code", rec.Sent[0].Subject)
	assert.Equal(t, "Your GG Scale verification code is 00012345 (valid 15 minutes). Type it only on the GG Scale player website. Do not type it in a game, and do not give it to anyone.", rec.Sent[0].Body)
	assert.Equal(t, "GG Scale account", rec.Sent[1].Subject)
}
