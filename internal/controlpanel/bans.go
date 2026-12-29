package controlpanel

import (
	"context"
	"net/http"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/automoto/gg-scale/internal/auditlog"
	"github.com/automoto/gg-scale/internal/cacheinvalidation"
	"github.com/automoto/gg-scale/internal/db"
	sqlcgen "github.com/automoto/gg-scale/internal/db/sqlc"
	"github.com/automoto/gg-scale/internal/rbac"
	"github.com/automoto/gg-scale/internal/webutil"
)

const (
	blockedAccount = "account" // a ban of a player account across the tenant
	blockedPlayer  = "player"  // a deleted player that an admin had disabled
)

// BansView is the page of the people who cannot sign in, also after the purge
// of their player.
type BansView struct {
	UserEmail string
	CSRFToken string
	TenantID  int64
	ProjectID int64
	Search    string
	Blocked   []BlockedView
	Page      int
	HasNext   bool
	Message   string
}

// BlockedView is one row of the page. Ref is the account ID or the player ID.
type BlockedView struct {
	Kind, Ref, Email, Reason string
	Since                    time.Time
}

func bansPath(tenantID, projectID int64) string {
	return pathTenantsPrefix + strconv.FormatInt(tenantID, 10) + "/projects/" + strconv.FormatInt(projectID, 10) + "/players/bans"
}

// liftAccountBan returns 0 when the account has no ban in the tenant.
func liftAccountBan(ctx context.Context, tx pgx.Tx, tenantID int64, account pgtype.UUID, actor int64) (int64, []int64, error) {
	q := sqlcgen.New(tx)
	if err := q.LockPlayerAccount(ctx, account); err != nil {
		return 0, nil, err
	}
	n, err := q.DeleteTenantPlayerBan(ctx, sqlcgen.DeleteTenantPlayerBanParams{TenantID: tenantID, PlayerAccountID: account})
	if err != nil || n == 0 {
		return n, nil, err
	}
	ids, err := q.BumpAccountPlayerEpochsInTenant(ctx, sqlcgen.BumpAccountPlayerEpochsInTenantParams{TenantID: tenantID, PlayerAccountID: account})
	if err != nil {
		return 0, nil, err
	}
	if err := auditlog.WritePlatform(ctx, tx, actor, "control_panel.player.tenant_unban",
		"player_account:"+uuid.UUID(account.Bytes).String(), map[string]any{"tenant_id": tenantID}); err != nil {
		return 0, nil, err
	}
	return n, ids, cacheinvalidation.NotifySessionEpochs(ctx, tx, ids...)
}

func (h *Handler) bansPage(w http.ResponseWriter, r *http.Request) {
	tenantID, projectID, ok := h.parseTenantAndProject(w, r)
	if !ok {
		return
	}
	session, _ := sessionFromContext(r.Context())
	vm := BansView{
		UserEmail: session.User.Email, CSRFToken: session.CSRFToken, TenantID: tenantID, ProjectID: projectID,
		Search: r.URL.Query().Get("q"), Page: pageParam(r), Message: flashMessage(r),
	}
	var search *string
	if vm.Search != "" {
		search = &vm.Search
	}
	ctx := db.WithTenant(r.Context(), tenantID)
	err := h.pool.Q(ctx, func(tx pgx.Tx) error {
		rows, err := sqlcgen.New(tx).ListBlockedPeople(ctx, sqlcgen.ListBlockedPeopleParams{
			TenantID: tenantID, ProjectID: projectID, Search: search,
			Lim: controlPanelPageLimit(playersPerPage), Off: controlPanelPageOffset(vm.Page, playersPerPage),
		})
		for _, row := range rows {
			vm.Blocked = append(vm.Blocked, BlockedView{Kind: row.Kind, Ref: row.Ref, Email: row.Email, Reason: row.Reason, Since: row.CreatedAt.Time})
		}
		return err
	})
	if err != nil {
		webutil.InternalError(w, "ban list", err)
		return
	}
	if len(vm.Blocked) > playersPerPage {
		vm.Blocked, vm.HasNext = vm.Blocked[:playersPerPage], true
	}
	webutil.Render(r, w, BansPage(vm))
}

// liftBanHandler lifts a ban from the list. The page of a player does the same
// for a player that is not deleted (playerToggleBanHandler).
func (h *Handler) liftBanHandler(w http.ResponseWriter, r *http.Request) {
	tenantID, projectID, ok := h.parseTenantAndProject(w, r)
	if !ok {
		return
	}
	if !h.requireControlPanelPermission(w, r, tenantID, rbac.ProjectPlayersObject(projectID), rbac.ActionManage) {
		return
	}
	if !webutil.ParseForm(w, r) {
		return
	}
	ctx := db.WithTenant(r.Context(), tenantID)
	session, _ := sessionFromContext(ctx)
	ref := r.Form.Get("ref")
	var bumped []int64
	var lift func(tx pgx.Tx) (int64, error)
	switch r.Form.Get("kind") {
	case blockedAccount:
		id, err := uuid.Parse(ref)
		if err != nil {
			http.Error(w, "bad account id", http.StatusBadRequest)
			return
		}
		lift = func(tx pgx.Tx) (n int64, err error) {
			n, bumped, err = liftAccountBan(ctx, tx, tenantID, pgtype.UUID{Bytes: id, Valid: true}, session.User.ID)
			return n, err
		}
	case blockedPlayer:
		id, err := strconv.ParseInt(ref, 10, 64)
		if err != nil {
			http.Error(w, "bad player id", http.StatusBadRequest)
			return
		}
		lift = func(tx pgx.Tx) (int64, error) {
			n, err := sqlcgen.New(tx).LiftPurgedPlayerBlock(ctx, sqlcgen.LiftPurgedPlayerBlockParams{TenantID: tenantID, ProjectID: projectID, PlayerID: id})
			if err != nil || n == 0 {
				return n, err
			}
			return n, auditlog.WritePlatform(ctx, tx, session.User.ID, "control_panel.player.purged_unblock", ref,
				map[string]any{"tenant_id": tenantID, "project_id": projectID})
		}
	default:
		http.Error(w, "bad kind", http.StatusBadRequest)
		return
	}
	var lifted int64
	err := h.pool.Q(ctx, func(tx pgx.Tx) (err error) {
		lifted, err = lift(tx)
		return err
	})
	if err != nil {
		webutil.InternalError(w, "lift ban", err)
		return
	}
	if lifted == 0 {
		http.NotFound(w, r)
		return
	}
	for _, id := range bumped {
		h.epochCache.Invalidate(id)
	}
	redirectFlash(w, r, bansPath(tenantID, projectID), flashPlayerUnbanned)
}
