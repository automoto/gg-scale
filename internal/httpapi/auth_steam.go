package httpapi

import (
	"context"
	"errors"
	"log/slog"
	"strconv"

	"github.com/danielgtaylor/huma/v2"
	"github.com/jackc/pgx/v5"

	"github.com/automoto/gg-scale/internal/auth"
	sqlcgen "github.com/automoto/gg-scale/internal/db/sqlc"
	"github.com/automoto/gg-scale/internal/projectadmin"
	"github.com/automoto/gg-scale/internal/quota"
	"github.com/automoto/gg-scale/internal/steamauth"
)

type steamAuthRequest struct {
	Ticket string `json:"ticket" minLength:"20" maxLength:"8192" pattern:"^[0-9a-fA-F]+$" example:"14000000048bcd42aabbccdd"`
}

type steamAuthInput struct {
	Body steamAuthRequest
}

var errSteamNotConfigured = errors.New("auth: steam sign-in not configured")

func registerAuthSteam(api huma.API, d Deps) {
	huma.Register(api, huma.Operation{
		OperationID: "authSteam",
		Method:      "POST",
		Path:        "/v1/auth/steam",
		Summary:     "Exchange a Steam session ticket for a session",
		Description: "Verifies a Steamworks session ticket with Valve and signs the " +
			"player in, creating the player on first sign-in. Obtain the ticket " +
			"with ISteamUser::GetAuthTicketForWebApi(\"" + steamauth.WebAPIIdentity + "\") " +
			"and hex-encode it. Requires the project's Steam credentials to be " +
			"configured in the control panel. 401 means Valve rejected the " +
			"ticket (fetch a fresh one); 502 means Valve was unreachable (retry " +
			"with backoff). A ticket opens only a Steam player: 403 when a " +
			"custom-token player from before the reserved ids holds this steam: id.",
		Tags:     []string{"Authentication"},
		Security: apiKeySecurity,
	}, authSteam(d))
}

// verifySteamTicketForProject loads the project's Steam credentials and
// verifies the ticket with Valve, mapping every failure to its wire error:
// 400 unconfigured, 401 invalid ticket, 403 VAC/publisher banned, 502
// Valve unavailable. No DB transaction is open during the Valve round-trip.
// Shared by native Steam sign-in and Steam identity linking.
func verifySteamTicketForProject(ctx context.Context, d Deps, projectID int64, ticket string) (steamauth.Result, error) {
	var appID string
	var webAPIKey []byte
	// Primary read: this is an authentication gate — clearing or rotating
	// the Steam config must take effect immediately, not after replication.
	err := d.Pool.Q(ctx, func(tx pgx.Tx) error {
		cfg, qerr := sqlcgen.New(tx).GetProjectSteamAuthConfig(ctx, projectID)
		if qerr != nil {
			return qerr
		}
		if cfg.SteamAppID == "" || len(cfg.SteamWebAPIKey) == 0 {
			return errSteamNotConfigured
		}
		appID = cfg.SteamAppID
		var oerr error
		webAPIKey, oerr = projectadmin.OpenSteamKey(d.CredentialCipher, projectID, cfg.SteamWebAPIKey)
		return oerr
	})
	switch {
	case errors.Is(err, errSteamNotConfigured), errors.Is(err, pgx.ErrNoRows):
		return steamauth.Result{}, huma.Error400BadRequest("steam sign-in not configured for this project")
	case err != nil:
		return steamauth.Result{}, serverError(ctx, "steam auth: config", err)
	}

	res, err := d.SteamAuth.Verify(ctx, appID, string(webAPIKey), ticket)
	switch {
	case errors.Is(err, steamauth.ErrInvalidTicket):
		return steamauth.Result{}, huma.Error401Unauthorized("invalid steam session ticket")
	case err != nil:
		slog.ErrorContext(ctx, "steam auth: verify", "error", err)
		return steamauth.Result{}, huma.Error502BadGateway("steam verification is temporarily unavailable")
	}
	if res.VACBanned || res.PublisherBanned {
		return steamauth.Result{}, huma.Error403Forbidden("steam account banned")
	}
	// Identity keys on the playing account, never ownersteamid: under
	// Family Sharing the borrower is a distinct player from the owner.
	if !validSteamID(res.SteamID) {
		slog.ErrorContext(ctx, "steam auth: unexpected steamid", "steamid", res.SteamID)
		return steamauth.Result{}, huma.Error502BadGateway("steam verification is temporarily unavailable")
	}
	return res, nil
}

func authSteam(d Deps) func(context.Context, *steamAuthInput) (*sessionOutput, error) {
	return func(ctx context.Context, in *steamAuthInput) (*sessionOutput, error) {
		projectID, tenantID, err := pinnedProject(ctx)
		if err != nil {
			return nil, err
		}
		sess, err := makeSession()
		if err != nil {
			return nil, serverError(ctx, "steam auth: rand", err)
		}
		now := apiNow(d)

		res, err := verifySteamTicketForProject(ctx, d, projectID, in.Body.Ticket)
		if err != nil {
			return nil, err
		}
		externalID := "steam:" + res.SteamID

		var playerID, sessionEpoch int64
		err = d.signInTx(ctx, func(tx pgx.Tx, create bool) error {
			var err error
			playerID, sessionEpoch, err = signInExternalPlayer(ctx, tx, create, projectID, externalID, "auth.steam", identitySteam, sess, now)
			return err
		})
		switch {
		case errors.Is(err, errIdentityKindMismatch):
			return nil, huma.Error403Forbidden("the player with this steam id does not sign in with steam")
		case errors.Is(err, errPlayerBanned):
			return nil, huma.Error403Forbidden("account banned")
		case errors.Is(err, errPlayerDisabled):
			return nil, huma.Error403Forbidden("account disabled")
		case isPlayerQuotaError(err):
			d.Metrics.QuotaRejection(quota.AxisPlayers)
			return nil, huma.Error403Forbidden("player creation is disabled: the tenant has reached its registered-player limit")
		case err != nil:
			return nil, serverError(ctx, "steam auth: tx", err)
		}

		return mintSession(ctx, d, "steam", auth.Claims{
			PlayerID: playerID, TenantID: tenantID, ProjectID: projectID,
			SessionEpoch: sessionEpoch,
			ExpiresAt:    now.Add(accessTokenTTL),
		}, sess)
	}
}

// validSteamID sanity-checks Valve's steamid before it becomes an external
// identity: SteamID64s are 17-digit decimal numbers.
func validSteamID(s string) bool {
	if len(s) < 15 || len(s) > 20 {
		return false
	}
	_, err := strconv.ParseUint(s, 10, 64)
	return err == nil
}
