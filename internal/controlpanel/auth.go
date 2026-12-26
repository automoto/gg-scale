package controlpanel

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/automoto/gg-scale/internal/auditlog"
	sqlcgen "github.com/automoto/gg-scale/internal/db/sqlc"
)

const (
	sessionCookieName = "ggscale_control_panel_session"
	sessionTTL        = 12 * time.Hour
	sessionSlideAfter = time.Hour
)

var (
	errInvalidSession = errors.New("control panel: invalid session")
	// errSignInEnded: a password change, a disable or the start of two-factor
	// sign-in came after the sign-in proved the user.
	errSignInEnded = errors.New("control panel: access ended during the sign-in")
	// errPasswordMoved: the password is not the one the request compared.
	errPasswordMoved = errors.New("control panel: password changed after the compare")
)

// issueSession makes the session and its login audit row, and sets the
// cookie. user.SessionEpoch is the epoch that the sign-in read with its proof.
func (h *Handler) issueSession(ctx context.Context, w http.ResponseWriter, user controlPanelUser, ip, userAgent string, auditPayload any) error {
	refreshToken, err := randomToken()
	if err != nil {
		return err
	}
	csrfSecret, err := randomTokenBytes()
	if err != nil {
		return err
	}
	refreshHash := sha256.Sum256([]byte(refreshToken))
	expires := h.now().Add(sessionTTL)

	err = h.pool.BootstrapQ(ctx, func(tx pgx.Tx) error {
		_, err := sqlcgen.New(tx).CreateControlPanelSession(ctx, sqlcgen.CreateControlPanelSessionParams{
			ControlPanelUserID: user.ID,
			SessionEpoch:       user.SessionEpoch,
			RefreshHash:        refreshHash[:],
			CsrfSecret:         csrfSecret,
			ExpiresAt:          pgtype.Timestamptz{Time: expires, Valid: true},
			Ip:                 optionalString(ip),
			UserAgent:          optionalString(userAgent),
		})
		if errors.Is(err, pgx.ErrNoRows) {
			return errSignInEnded
		}
		if err != nil {
			return fmt.Errorf("create control panel session: %w", err)
		}
		return auditlog.WritePlatform(ctx, tx, user.ID, "control_panel.login", user.Email, auditPayload)
	})
	if err != nil {
		return err
	}

	// Secure follows CONTROL_PANEL_COOKIE_SECURE: config.Validate requires it
	// in production, and a zero-config local install runs on plain HTTP.
	http.SetCookie(w, &http.Cookie{ //nolint:gosec // G124: see above
		Name:     sessionCookieName,
		Value:    refreshToken,
		Path:     pathControlPanel,
		Expires:  expires,
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   h.cfg.CookieSecure,
	})
	return nil
}

func (h *Handler) clearSessionCookie(w http.ResponseWriter) {
	http.SetCookie(w, &http.Cookie{ //nolint:gosec // G124: Secure follows CONTROL_PANEL_COOKIE_SECURE, as in issueSession
		Name:     sessionCookieName,
		Value:    "",
		Path:     pathControlPanel,
		MaxAge:   -1,
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   h.cfg.CookieSecure,
	})
}

func (h *Handler) lookupSession(ctx context.Context, cookieValue string) (controlPanelSession, error) {
	if cookieValue == "" {
		return controlPanelSession{}, errInvalidSession
	}
	refreshHash := sha256.Sum256([]byte(cookieValue))
	now := h.now()

	var out controlPanelSession
	err := h.pool.BootstrapQ(ctx, func(tx pgx.Tx) error {
		row, err := sqlcgen.New(tx).GetControlPanelSessionByRefreshHash(ctx, refreshHash[:])
		if err != nil {
			return err
		}
		if row.RevokedAt.Valid || !row.ExpiresAt.Valid || !now.Before(row.ExpiresAt.Time) {
			return errInvalidSession
		}
		out = controlPanelSession{
			ID: row.ID,
			User: controlPanelUser{
				ID:              row.ControlPanelUserID,
				Email:           row.Email,
				IsPlatformAdmin: row.IsPlatformAdmin,
			},
			CSRFToken:   base64.RawURLEncoding.EncodeToString(row.CsrfSecret),
			ExpiresAt:   row.ExpiresAt.Time,
			HasPassword: row.HasPassword,
		}
		if row.ExpiresAt.Time.Sub(now) > sessionSlideAfter {
			return nil
		}
		return sqlcgen.New(tx).TouchControlPanelSession(ctx, sqlcgen.TouchControlPanelSessionParams{
			ID:        row.ID,
			ExpiresAt: pgtype.Timestamptz{Time: now.Add(sessionTTL), Valid: true},
		})
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return controlPanelSession{}, errInvalidSession
	}
	if err != nil {
		return controlPanelSession{}, err
	}
	return out, nil
}

func (h *Handler) revokeSession(ctx context.Context, sessionID int64) error {
	return h.pool.BootstrapQ(ctx, func(tx pgx.Tx) error {
		return sqlcgen.New(tx).RevokeControlPanelSession(ctx, sessionID)
	})
}

func (h *Handler) sessionFromRequest(r *http.Request) (controlPanelSession, bool) {
	cookie, err := r.Cookie(sessionCookieName)
	if err != nil {
		return controlPanelSession{}, false
	}
	session, err := h.lookupSession(r.Context(), cookie.Value)
	return session, err == nil
}

func randomToken() (string, error) {
	b, err := randomTokenBytes()
	if err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

func randomTokenBytes() ([]byte, error) {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		return nil, fmt.Errorf("control panel token rand: %w", err)
	}
	return b[:], nil
}

func optionalString(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}
