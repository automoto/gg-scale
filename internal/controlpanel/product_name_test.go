package controlpanel

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/config"
	sqlcgen "github.com/automoto/gg-scale/internal/db/sqlc"
	"github.com/automoto/gg-scale/internal/mailer"
)

func TestEmitBootstrapToken_should_name_the_product_in_the_stderr_line(t *testing.T) {
	var out bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&strings.Builder{}, nil))

	require.NoError(t, emitBootstrapToken("tok", config.BootstrapTokenOutputLog, "", logger, &out))

	assert.Contains(t, out.String(), "GG Scale bootstrap token: tok")
}

func TestTwoFactorIssuer_should_use_the_product_name(t *testing.T) {
	assert.Equal(t, "GG Scale control panel", twoFactorIssuer)
}

func TestControlPanelMail_should_use_the_product_name(t *testing.T) {
	deniedSubject, _ := changeRequestDecisionEmail(sqlcgen.GetTenantChangeRequestByIDRow{}, false)
	recorder := &mailer.Recorder{}
	h := &Handler{cfg: Config{BaseURL: "https://example.com", MailFrom: "a@example.com"}, mailer: recorder}
	require.NoError(t, h.sendSignupApprovalEmail(context.Background(), "d@example.com", "Abyssal", "code", time.Unix(0, 0)))
	h.sendSignupDenialEmail(context.Background(), "d@example.com", "")
	require.Len(t, recorder.Sent, 2)

	assert.Equal(t, "About your GG Scale change request", deniedSubject)
	assert.Equal(t, "Your GG Scale Account Tenant request was approved", recorder.Sent[0].Subject)
	assert.Contains(t, recorder.Sent[0].Body, "Your GG Scale Account Tenant request for")
	assert.Equal(t, "About your GG Scale Account Tenant request", recorder.Sent[1].Subject)
	assert.Contains(t, recorder.Sent[1].Body, "interest in GG Scale.")
	assert.Equal(t, "Your GG Scale verification code", verifyCodeSubject)
	assert.Equal(t, "Your GG Scale verification code is 00012345 (valid 15 minutes). Type it only in the GG Scale control panel. Do not type it in a game, and do not give it to anyone.",
		fmt.Sprintf(verifyCodeBodyTmpl, "00012345"))
	assert.Equal(t, "You've been invited to GG Scale", inviteEmailSubjectControlPanel)
	assert.Equal(t, "You've been invited as a GG Scale platform admin", inviteEmailSubjectPlatform)
}
