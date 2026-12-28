package players

// Player invite acceptance for global accounts. An admin invites an email; the
// magic link delivered to that inbox proves email ownership. Accepting it links
// (or creates) the invitee's GLOBAL gg-scale
// account to the project. It signs in only to an account that it made: the link
// is open for days, and it must not replace the password of an account that
// exists. Invites bypass the public-join
// toggles by design. A tenant-banned account cannot be re-linked via invite.

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"golang.org/x/crypto/bcrypt"

	sqlcgen "github.com/automoto/gg-scale/internal/db/sqlc"
	"github.com/automoto/gg-scale/internal/quota"
	"github.com/automoto/gg-scale/internal/verifycode"
	"github.com/automoto/gg-scale/internal/webutil"
)

// InviteAcceptView is the data rendered by the player invite-accept page.
type InviteAcceptView struct {
	TenantID    int64
	ProjectID   int64
	Code        string
	Email       string
	ProjectName string
	Error       string
	FieldErrors map[string]string
	CSRFToken   string
	// NewAccount is true when no gg-scale account exists yet for the invited
	// email, so the form must collect a password to create one.
	NewAccount bool
}

var (
	errInviteNotFound = errors.New("players: invite not found")
	errInviteExpired  = errors.New("players: invite expired")
	errInviteBanned   = errors.New("players: account is banned in this tenant")
)

func (h *Handler) inviteAcceptPage(w http.ResponseWriter, r *http.Request) {
	projectID, ok := parseProjectID(w, r)
	if !ok {
		return
	}
	code := r.URL.Query().Get("code")
	view, err := h.lookupPlayerInvite(r.Context(), projectID, code)
	if err != nil {
		h.renderInviteLookupError(w, r, projectID, err)
		return
	}
	view.Code = code
	view.CSRFToken = h.csrf(r)
	webutil.Render(r, w, InviteAcceptPage(view))
}

func (h *Handler) inviteAcceptHandler(w http.ResponseWriter, r *http.Request) {
	projectID, ok := parseProjectID(w, r)
	if !ok {
		return
	}
	if !webutil.ParseForm(w, r) {
		return
	}
	code := r.Form.Get("code")
	password := r.Form.Get("password")

	view, err := h.lookupPlayerInvite(r.Context(), projectID, code)
	if err != nil {
		h.renderInviteLookupError(w, r, projectID, err)
		return
	}
	view.Code = code
	view.CSRFToken = h.csrf(r)

	var accountID pgtype.UUID
	var epoch int32
	var newAccount bool
	err = h.pool.BootstrapQ(h.tenantWrites.Context(r.Context(), view.TenantID), func(tx pgx.Tx) error {
		q := sqlcgen.New(tx)
		// Re-validate the invite inside the tx (SECURITY DEFINER lookup).
		row, qerr := q.PlayerInviteLookup(r.Context(), verifycode.HashToken(code))
		if errors.Is(qerr, pgx.ErrNoRows) {
			return errInviteNotFound
		}
		if qerr != nil {
			return qerr
		}
		if row.ProjectID != projectID {
			return errInviteNotFound
		}
		if verifycode.Expired(row.ExpiresAt.Time, h.now()) {
			return errInviteExpired
		}

		// Resolve, create or claim the invitee's global account. The invited
		// email is the account email; the magic link proves ownership of it,
		// so an unverified row (never proven) is claimed with the new password.
		acc, aerr := q.FindVerifiedAccountIDByEmail(r.Context(), row.Email)
		switch {
		case aerr == nil:
			accountID = acc
		case errors.Is(aerr, pgx.ErrNoRows):
			newAccount = true
			if !validPlayerPassword(password) {
				return errInviteNeedsPassword
			}
			hash, herr := bcrypt.GenerateFromPassword([]byte(password), bcryptCost)
			if herr != nil {
				return herr
			}
			if _, cerr := q.ClaimVerifiedPlayerAccount(r.Context(), sqlcgen.ClaimVerifiedPlayerAccountParams{
				Email:        row.Email,
				PasswordHash: hash,
			}); cerr != nil {
				return cerr
			}
			accountID, aerr = q.FindAccountIDByEmail(r.Context(), row.Email)
			if aerr != nil {
				return aerr
			}
		default:
			return aerr
		}

		// A tenant-banned account cannot be re-linked via invite. The row
		// lock makes a ban of the account wait until this accept ends.
		if err := q.LockPlayerAccount(r.Context(), accountID); err != nil {
			return err
		}
		account, err := q.GetPlayerAccountByID(r.Context(), accountID)
		if err != nil {
			return err
		}
		epoch = account.SessionEpoch
		if _, berr := q.IsAccountBannedInTenant(r.Context(), sqlcgen.IsAccountBannedInTenantParams{
			TenantID: row.TenantID, PlayerAccountID: accountID,
		}); berr == nil {
			return errInviteBanned
		} else if !errors.Is(berr, pgx.ErrNoRows) {
			return berr
		}

		// Switch into the invite's tenant so RLS admits the player work.
		if _, err := tx.Exec(r.Context(), "SELECT set_config('app.tenant_id', $1, true)", strconv.FormatInt(row.TenantID, 10)); err != nil {
			return err
		}
		// Rollout: the invite proves the address, so it leaves the rows of the
		// previous release that did not prove it (ClearUnverifiedPlayerEmail).
		if _, err := q.ClearUnverifiedPlayerEmail(r.Context(), sqlcgen.ClearUnverifiedPlayerEmailParams{
			ProjectID: projectID, Email: &row.Email,
		}); err != nil {
			return err
		}
		if row.ProjectPlayerID != 0 {
			// Admin "link player" invite: bind the proven email + account onto
			// the exact target row instead of find-or-create-by-email. A unique
			// violation (email taken since invite) surfaces as a conflict.
			n, berr := q.BindPlayerLinkedEmail(r.Context(), sqlcgen.BindPlayerLinkedEmailParams{
				ID:              row.ProjectPlayerID,
				Email:           &row.Email,
				PlayerAccountID: accountID,
			})
			if berr != nil {
				if webutil.IsUniqueViolation(berr) {
					return errInvitePlayerExists
				}
				return berr
			}
			if n == 0 {
				// 0 rows means the guards in BindPlayerLinkedEmail rejected the
				// bind. Tell a vanished/soft-deleted target row (the invite is
				// dead) apart from a live row that genuinely conflicts (already
				// linked to another account, or verified under a different email).
				exists, xerr := q.PlayerLinkTargetExists(r.Context(), row.ProjectPlayerID)
				if xerr != nil {
					return xerr
				}
				if !exists {
					return errInviteNotFound
				}
				return errInvitePlayerExists
			}
			if err := refuseBannedPlayer(r.Context(), q, row.ProjectPlayerID); err != nil {
				return err
			}
			return markPlayerInviteAccepted(r.Context(), q, row.ID)
		}
		qc, qerr := q.GetTenantQuotaContext(r.Context())
		if qerr != nil {
			return fmt.Errorf("tenant quota context: %w", qerr)
		}
		limits, qerr := quota.ResolveSnapshot(int(qc.Tier), qc.Overrides)
		if qerr != nil {
			return qerr
		}
		created := false
		emailPtr := &row.Email
		existing, eerr := q.GetPlayerForAccountLink(r.Context(), sqlcgen.GetPlayerForAccountLinkParams{
			ProjectID: projectID, Email: emailPtr,
		})
		createPlayer := func() error {
			if qc.EnforceQuotas {
				if cerr := limits.CheckPlayers(qc.PlayerCount); cerr != nil {
					return cerr
				}
			}
			externalID, xerr := webutil.RandomHex("user_", 16)
			if xerr != nil {
				return xerr
			}
			player, cerr := q.CreateLinkedPlayer(r.Context(), sqlcgen.CreateLinkedPlayerParams{
				ProjectID:       projectID,
				ExternalID:      externalID,
				Email:           emailPtr,
				PlayerAccountID: accountID,
			})
			if webutil.IsUniqueViolation(cerr) {
				return errInvitePlayerExists
			}
			if cerr != nil {
				return cerr
			}
			created = true
			return refuseBannedPlayer(r.Context(), q, player)
		}
		switch {
		case eerr == nil:
			// A row has an email only after proof, so this is the invitee's
			// player.
			if existing.PlayerAccountID.Valid && existing.PlayerAccountID != accountID {
				return errInvitePlayerExists
			}
			if lerr := q.LinkPlayerToAccount(r.Context(), sqlcgen.LinkPlayerToAccountParams{
				ID: existing.ID, PlayerAccountID: accountID,
			}); lerr != nil {
				return lerr
			}
			if berr := refuseBannedPlayer(r.Context(), q, existing.ID); berr != nil {
				return berr
			}
		case errors.Is(eerr, pgx.ErrNoRows):
			if cerr := createPlayer(); cerr != nil {
				return cerr
			}
		default:
			return eerr
		}
		if merr := markPlayerInviteAccepted(r.Context(), q, row.ID); merr != nil {
			return merr
		}
		if !created {
			return nil
		}
		// Authoritative quota gate, last so the tenant-row lock spans a
		// single round trip; also counts unenforced tenants so the counter
		// stays exact (see httpapi.reservePlayerSlot).
		rows, rerr := q.ReserveTenantPlayerSlot(r.Context(), limits.Players)
		if rerr != nil {
			return fmt.Errorf("reserve player slot: %w", rerr)
		}
		if rows == 0 {
			return &quota.ErrQuotaExceeded{Axis: quota.AxisPlayers, Limit: limits.Players, Current: qc.PlayerCount}
		}
		return nil
	})
	switch {
	case errors.Is(err, errInviteNotFound), errors.Is(err, errInviteExpired):
		h.renderInviteLookupError(w, r, projectID, err)
		return
	case errors.Is(err, errInviteNeedsPassword):
		view.NewAccount = true
		view.FieldErrors = map[string]string{"password": "Set a password (8–72 characters) to create your account. Accented letters and emoji count as more than one."}
		webutil.RenderStatus(r, w, http.StatusUnprocessableEntity, InviteAcceptPage(view))
		return
	case errors.Is(err, errInviteBanned):
		view.Error = "This account is banned from this game."
		webutil.RenderStatus(r, w, http.StatusForbidden, InviteAcceptPage(view))
		return
	case errors.Is(err, errInvitePlayerExists):
		view.Error = "That game profile is already linked to a different account."
		webutil.RenderStatus(r, w, http.StatusConflict, InviteAcceptPage(view))
		return
	case playerQuotaExceeded(err):
		h.metrics.QuotaRejection(quota.AxisPlayers)
		view.Error = "This game has reached its registered-player limit."
		webutil.RenderStatus(r, w, http.StatusForbidden, InviteAcceptPage(view))
		return
	case err != nil:
		webutil.InternalError(w, "player invite: accept", err)
		return
	}

	if !newAccount {
		h.endInviteOfKnownAccount(w, r, accountID)
		return
	}
	// Sign the invitee into their global account through the shared 2FA gate
	// so an enrolled account is still challenged for its second factor.
	h.finishAccountLogin(w, r, accountID, view.Email, epoch)
}

// endInviteOfKnownAccount sends a person who is signed in to the account home,
// and each other person to the sign-in page.
func (h *Handler) endInviteOfKnownAccount(w http.ResponseWriter, r *http.Request, accountID pgtype.UUID) {
	sess, err := h.accountSessionFromRequest(r)
	if err == nil && sess.AccountID == fromPgUUID(accountID) {
		redirectAccountHome(w, r, flashInviteAccepted)
		return
	}
	redirectFlash(w, r, accountBasePath+"/login", flashInviteSignIn)
}

func playerQuotaExceeded(err error) bool {
	var qe *quota.ErrQuotaExceeded
	return errors.As(err, &qe) && qe.Axis == quota.AxisPlayers
}

var (
	errInviteNeedsPassword = errors.New("players: invite needs a password to create account")
	errInvitePlayerExists  = errors.New("players: player already linked to another account")
)

func (h *Handler) lookupPlayerInvite(ctx context.Context, projectID int64, code string) (InviteAcceptView, error) {
	if code == "" {
		return InviteAcceptView{}, errInviteNotFound
	}
	codeHash := verifycode.HashToken(code)
	var out InviteAcceptView
	err := h.pool.BootstrapQ(ctx, func(tx pgx.Tx) error {
		q := sqlcgen.New(tx)
		row, qerr := q.PlayerInviteLookup(ctx, codeHash)
		if errors.Is(qerr, pgx.ErrNoRows) {
			return errInviteNotFound
		}
		if qerr != nil {
			return qerr
		}
		if row.ProjectID != projectID {
			return errInviteNotFound
		}
		if verifycode.Expired(row.ExpiresAt.Time, h.now()) {
			return errInviteExpired
		}
		out.TenantID = row.TenantID
		out.ProjectID = projectID
		out.Email = row.Email
		out.ProjectName = row.ProjectName
		// A password field is only needed when no verified account exists yet.
		if _, aerr := q.FindVerifiedAccountIDByEmail(ctx, row.Email); errors.Is(aerr, pgx.ErrNoRows) {
			out.NewAccount = true
		} else if aerr != nil {
			return aerr
		}
		return nil
	})
	if err != nil {
		return InviteAcceptView{}, err
	}
	return out, nil
}

// refuseBannedPlayer returns errInviteBanned when the player could not sign in
// to the game: a ban also applies to the address of a purged player.
func refuseBannedPlayer(ctx context.Context, q *sqlcgen.Queries, playerID int64) error {
	_, err := q.IsPlayerBannedByTenant(ctx, playerID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	return errInviteBanned
}

// markPlayerInviteAccepted fails the transaction when a revoke or another accept
// committed after the lookup, so the invitee gets no access.
func markPlayerInviteAccepted(ctx context.Context, q *sqlcgen.Queries, id int64) error {
	n, err := q.MarkPlayerInvitationAccepted(ctx, id)
	if err != nil {
		return err
	}
	if n == 0 {
		return errInviteNotFound
	}
	return nil
}

func (h *Handler) renderInviteLookupError(w http.ResponseWriter, r *http.Request, projectID int64, err error) {
	var status int
	var msg string
	switch {
	case errors.Is(err, errInviteExpired):
		status, msg = http.StatusGone, "This invite has expired."
	case errors.Is(err, errInviteNotFound):
		status, msg = http.StatusNotFound, "Invite not found or already used."
	default:
		status, msg = http.StatusInternalServerError, "Could not load invite."
	}
	webutil.RenderStatus(r, w, status, InviteAcceptPage(InviteAcceptView{ProjectID: projectID, Error: msg, CSRFToken: h.csrf(r)}))
}
