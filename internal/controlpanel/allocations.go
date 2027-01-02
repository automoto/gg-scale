package controlpanel

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/automoto/gg-scale/internal/db"
	sqlcgen "github.com/automoto/gg-scale/internal/db/sqlc"
	"github.com/automoto/gg-scale/internal/fleet"
	"github.com/automoto/gg-scale/internal/projectadmin"
	"github.com/automoto/gg-scale/internal/rbac"
	"github.com/automoto/gg-scale/internal/webutil"
)

const (
	fleetPageSize       = 25
	fleetEventLimit     = 50
	matchmakerMaxRows   = 100
	maxControlPanelPage = 100
)

// fleetEnabled is true when a backend was wired at startup. The pages render
// a "not configured" empty state otherwise so operators know the manager is
// dormant rather than seeing a misleading "no allocations" message.
func (h *Handler) fleetEnabled() bool { return h.fleet != nil }

func (h *Handler) allocationsListPage(w http.ResponseWriter, r *http.Request) {
	tenantID, projectID, ok := h.parseTenantAndProject(w, r)
	if !ok {
		return
	}
	includeTerminal := r.URL.Query().Get("all") == "1"
	page := pageParam(r)

	allocs, total, err := h.loadAllocations(r.Context(), tenantID, projectID, includeTerminal, page)
	if err != nil {
		http.Error(w, "fleet list failed", http.StatusInternalServerError)
		return
	}
	session, _ := sessionFromContext(r.Context())
	conns := h.projectConnections(r.Context(), tenantID, projectID).choices()
	webutil.Render(r, w, FleetPage(FleetView{
		UserEmail:       session.User.Email,
		CSRFToken:       session.CSRFToken,
		TenantID:        tenantID,
		ProjectID:       projectID,
		BackendName:     h.fleetBackendName(),
		Enabled:         h.fleetEnabled(),
		IncludeTerminal: includeTerminal,
		Connections:     connectionRows(conns),
		Allocations:     allocs,
		Total:           total,
		Page:            page,
		HasPrev:         page > 1,
		HasNext:         int64(page*fleetPageSize) < total,
		Message:         flashMessage(r),
	}))
}

// connectionRows are the rows of conns with their stored health.
func connectionRows(conns []*fleet.Connection) []ConnectionRowView {
	out := make([]ConnectionRowView, 0, len(conns))
	for _, c := range conns {
		out = append(out, ConnectionRowView{ID: c.ID, Name: c.Name, Plugin: c.Plugin, Health: connectionHealth(c.HealthClass, c.HealthCheckedAt)})
	}
	return out
}

// allocationsListFragment serves the polled body of the fleet list. Same view model
// as the full page; the template renders only the table when invoked through
// this entry point.
func (h *Handler) allocationsListFragment(w http.ResponseWriter, r *http.Request) {
	tenantID, projectID, ok := h.parseTenantAndProject(w, r)
	if !ok {
		return
	}
	includeTerminal := r.URL.Query().Get("all") == "1"
	page := pageParam(r)
	allocs, total, err := h.loadAllocations(r.Context(), tenantID, projectID, includeTerminal, page)
	if err != nil {
		http.Error(w, "fleet list failed", http.StatusInternalServerError)
		return
	}
	webutil.Render(r, w, FleetTableFragment(FleetView{
		TenantID:        tenantID,
		ProjectID:       projectID,
		IncludeTerminal: includeTerminal,
		Allocations:     allocs,
		Total:           total,
		Page:            page,
		HasPrev:         page > 1,
		HasNext:         int64(page*fleetPageSize) < total,
	}))
}

func (h *Handler) allocationsDetailPage(w http.ResponseWriter, r *http.Request) {
	tenantID, projectID, ok := h.parseTenantAndProject(w, r)
	if !ok {
		return
	}
	if !h.fleetEnabled() {
		h.noFleetBackendPage(w, r, tenantID, projectID, "Allocation", navAllocations)
		return
	}
	allocID, ok := parsePathID(w, r, "allocID")
	if !ok {
		return
	}
	alloc, events, err := h.loadAllocationDetail(r.Context(), tenantID, projectID, allocID)
	if errors.Is(err, fleet.ErrNotFound) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		http.Error(w, msgFleetDetailFailed, http.StatusInternalServerError)
		return
	}
	session, _ := sessionFromContext(r.Context())
	webutil.Render(r, w, FleetDetailPage(FleetDetailView{
		UserEmail:  session.User.Email,
		CSRFToken:  session.CSRFToken,
		TenantID:   tenantID,
		ProjectID:  projectID,
		Allocation: allocToView(alloc),
		Events:     events,
		Message:    flashMessage(r),
	}))
}

func (h *Handler) allocationsDetailFragment(w http.ResponseWriter, r *http.Request) {
	tenantID, projectID, ok := h.parseTenantAndProject(w, r)
	if !ok {
		return
	}
	allocID, ok := parsePathID(w, r, "allocID")
	if !ok {
		return
	}
	alloc, events, err := h.loadAllocationDetail(r.Context(), tenantID, projectID, allocID)
	if errors.Is(err, fleet.ErrNotFound) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		http.Error(w, msgFleetDetailFailed, http.StatusInternalServerError)
		return
	}
	webutil.Render(r, w, FleetDetailFragment(FleetDetailView{
		TenantID:   tenantID,
		ProjectID:  projectID,
		Allocation: allocToView(alloc),
		Events:     events,
	}))
}

func (h *Handler) allocationsNewPage(w http.ResponseWriter, r *http.Request) {
	tenantID, projectID, ok := h.parseTenantAndProject(w, r)
	if !ok {
		return
	}
	session, _ := sessionFromContext(r.Context())
	view := NewAllocationView{
		UserEmail:   session.User.Email,
		CSRFToken:   session.CSRFToken,
		TenantID:    tenantID,
		ProjectID:   projectID,
		BackendName: h.fleetBackendName(),
		Enabled:     h.fleetEnabled(),
	}
	if h.fleetEnabled() {
		view.Fleets = h.loadFleetOptions(r.Context(), tenantID, projectID)
	}
	webutil.Render(r, w, NewFleetAllocationPage(view))
}

func (h *Handler) allocationsAllocateHandler(w http.ResponseWriter, r *http.Request) {
	tenantID, projectID, ok := h.parseTenantAndProject(w, r)
	if !ok {
		return
	}
	if !h.fleetEnabled() {
		http.Error(w, msgNoFleetBackend, http.StatusServiceUnavailable)
		return
	}
	if !webutil.ParseForm(w, r) {
		return
	}
	// The check runs before the form-error page, which lists the fleets.
	if !h.requireControlPanelAllocationMutation(w, r, tenantID, projectID, rbac.ActionAllocate) {
		return
	}
	session, _ := sessionFromContext(r.Context())
	fleetName := strings.TrimSpace(r.Form.Get("fleet"))
	region := strings.TrimSpace(r.Form.Get("region"))
	gameMode := strings.TrimSpace(r.Form.Get("game_mode"))
	capacity, _ := strconv.Atoi(r.Form.Get("capacity"))
	if capacity <= 0 {
		capacity = 1
	}
	tenantCtx := db.WithTenant(r.Context(), tenantID)
	view := NewAllocationView{
		UserEmail: session.User.Email, CSRFToken: session.CSRFToken,
		TenantID: tenantID, ProjectID: projectID, BackendName: h.fleetBackendName(),
		Enabled: true, Fleet: fleetName, Region: region, GameMode: gameMode, Capacity: capacity,
		Fleets: h.loadFleetOptions(r.Context(), tenantID, projectID),
	}
	fieldErrors := map[string]string{}
	switch {
	case fleetName == "":
		fieldErrors["fleet"] = "Fleet is required."
	case !fleet.ValidText(fleetName):
		fieldErrors["fleet"] = "Fleet is not valid or too long."
	}
	if region == "" {
		fieldErrors["region"] = "Region is required."
	}
	if len(fieldErrors) > 0 {
		view.FieldErrors = fieldErrors
		webutil.RenderStatus(r, w, http.StatusUnprocessableEntity, NewFleetAllocationPage(view))
		return
	}

	f, ferr := h.fleet.Fleets().GetByName(tenantCtx, projectID, fleetName)
	if errors.Is(ferr, fleet.ErrFleetNotFound) {
		view.FieldErrors = map[string]string{"fleet": "Unknown fleet for this Game Project."}
		webutil.RenderStatus(r, w, http.StatusUnprocessableEntity, NewFleetAllocationPage(view))
		return
	}
	if ferr != nil {
		slog.ErrorContext(r.Context(), msgFleetLookupFailed, "err", ferr, "tenant", tenantID, "project", projectID)
		view.Error = "Fleet lookup failed."
		webutil.RenderStatus(r, w, http.StatusInternalServerError, NewFleetAllocationPage(view))
		return
	}
	if !h.requireControlPanelBackendFeature(w, r, tenantID, projectID, f.Backend) {
		return
	}

	alloc, err := fleet.AllocateServer(r.Context(), h.fleet, tenantID, fleet.ServerAllocate{
		Fleet: f, Region: region, GameMode: gameMode, Capacity: capacity,
	}, projectadmin.Actor{UserID: session.User.ID})
	if err != nil {
		slog.ErrorContext(r.Context(), "manual allocate failed", "err", err, "tenant", tenantID, "project", projectID)
		var status int
		view.Error, status = fleetFormError("Allocate failed", err)
		webutil.RenderStatus(r, w, status, NewFleetAllocationPage(view))
		return
	}
	id := strconv.FormatInt(int64(alloc.ID), 10)
	redirectFlash(w, r, allocationsBasePath(tenantID, projectID)+"/"+id, flashAllocationCreated)
}

// loadFleetOptions fetches active fleet templates for the project so the
// manual-allocate form can render a dropdown. Returns an empty slice on
// error so the form still renders (with no fleets to pick from).
func (h *Handler) loadFleetOptions(ctx context.Context, tenantID, projectID int64) []FleetOption {
	if h.fleet == nil {
		return nil
	}
	tenantCtx := db.WithTenant(ctx, tenantID)
	rows, err := h.fleet.Fleets().ListForProject(tenantCtx, projectID)
	if err != nil {
		slog.ErrorContext(ctx, "list fleets for allocation form", "err", err)
		return nil
	}
	out := make([]FleetOption, 0, len(rows))
	backend := h.fleetBackendName()
	cv := h.projectConnections(ctx, tenantID, projectID)
	for _, f := range rows {
		opt := FleetOption{
			ID:                f.ID,
			Name:              f.Name,
			Backend:           f.Backend,
			BackendMatches:    fleet.BackendMatches(f.Backend, backend),
			BackendConfigured: backend,
		}
		// A fleet on a connection starts on the connection, never on the
		// platform default. A user who may not read the connections sees
		// no connection name and may pick the fleet: the start checks the
		// connection. Without the grants the fleet is not available.
		if f.ConnectionID != nil {
			target := runsOn(f, cv)
			opt.BackendMatches = cv.startable(target)
			opt.Note = target.Note
			if target.Live && opt.BackendMatches {
				opt.Connection = target.Name
			}
		}
		out = append(out, opt)
	}
	return out
}

func (h *Handler) allocationsDeallocatePage(w http.ResponseWriter, r *http.Request) {
	tenantID, projectID, ok := h.parseTenantAndProject(w, r)
	if !ok {
		return
	}
	allocID, ok := parsePathID(w, r, "allocID")
	if !ok {
		return
	}
	alloc, _, err := h.loadAllocationDetail(r.Context(), tenantID, projectID, allocID)
	if errors.Is(err, fleet.ErrNotFound) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		http.Error(w, msgFleetDetailFailed, http.StatusInternalServerError)
		return
	}
	session, _ := sessionFromContext(r.Context())
	webutil.Render(r, w, DeallocateConfirmPage(DeallocateConfirmView{
		UserEmail:  session.User.Email,
		CSRFToken:  session.CSRFToken,
		TenantID:   tenantID,
		ProjectID:  projectID,
		Allocation: allocToView(alloc),
	}))
}

func (h *Handler) allocationsDeallocateHandler(w http.ResponseWriter, r *http.Request) {
	tenantID, projectID, ok := h.parseTenantAndProject(w, r)
	if !ok {
		return
	}
	allocID, ok := parsePathID(w, r, "allocID")
	if !ok {
		return
	}
	if !h.fleetEnabled() {
		http.Error(w, msgNoFleetBackend, http.StatusServiceUnavailable)
		return
	}
	if !webutil.ParseForm(w, r) {
		return
	}
	// The check runs before the form-error page, which shows the allocation.
	if !h.requireControlPanelAllocationMutation(w, r, tenantID, projectID, rbac.ActionDeallocate) {
		return
	}
	typed := strings.TrimSpace(r.Form.Get("confirm_id"))
	if typed != strconv.FormatInt(allocID, 10) {
		h.renderDeallocateError(w, r, tenantID, projectID, allocID, "Typed ID did not match. Type the allocation ID exactly to confirm.")
		return
	}

	session, _ := sessionFromContext(r.Context())
	_, err := fleet.DeallocateServer(r.Context(), h.fleet, tenantID, projectID, fleet.AllocationID(allocID), projectadmin.Actor{UserID: session.User.ID})
	if errors.Is(err, fleet.ErrNotFound) {
		http.NotFound(w, r)
		return
	}
	var invalid fleet.InvalidError
	if errors.As(err, &invalid) {
		h.renderDeallocateError(w, r, tenantID, projectID, allocID, "Deallocate failed: "+invalid.Error())
		return
	}
	if text, ok := fleet.StopRefusalText(err); ok {
		h.renderDeallocateErrorStatus(w, r, http.StatusConflict, tenantID, projectID, allocID, "Deallocate failed: "+text)
		return
	}
	if err != nil {
		slog.ErrorContext(r.Context(), "manual deallocate failed", "err", err, "alloc", allocID)
		http.Error(w, "deallocate failed", http.StatusInternalServerError)
		return
	}
	redirectFlash(w, r, allocationsBasePath(tenantID, projectID), flashAllocationDeallocated)
}

// renderDeallocateError shows the confirm page again with msg and a 422.
func (h *Handler) renderDeallocateError(w http.ResponseWriter, r *http.Request, tenantID, projectID, allocID int64, msg string) {
	h.renderDeallocateErrorStatus(w, r, http.StatusUnprocessableEntity, tenantID, projectID, allocID, msg)
}

// renderDeallocateErrorStatus shows the confirm page again with msg and status.
func (h *Handler) renderDeallocateErrorStatus(w http.ResponseWriter, r *http.Request, status int, tenantID, projectID, allocID int64, msg string) {
	session, _ := sessionFromContext(r.Context())
	alloc, _, err := h.loadAllocationDetail(r.Context(), tenantID, projectID, allocID)
	if err != nil {
		http.Error(w, msgFleetDetailFailed, http.StatusInternalServerError)
		return
	}
	webutil.RenderStatus(r, w, status, DeallocateConfirmPage(DeallocateConfirmView{
		UserEmail: session.User.Email, CSRFToken: session.CSRFToken,
		TenantID: tenantID, ProjectID: projectID, Allocation: allocToView(alloc),
		Error: msg,
	}))
}

// fleetBackendsPage shows the backends seen across this tenant's allocations
// and the configured manager's health probe.
func (h *Handler) fleetBackendsPage(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := parsePathID(w, r, "tenantID")
	if !ok {
		return
	}
	// The page is not about one project. Roles are for the whole tenant, so
	// each project ID gives the same answer.
	if !h.requireControlPanelPermission(w, r, tenantID, rbac.ProjectFleetObject(0), rbac.ActionRead) {
		return
	}
	session, _ := sessionFromContext(r.Context())
	view := FleetBackendsView{
		UserEmail:      session.User.Email,
		CSRFToken:      session.CSRFToken,
		TenantID:       tenantID,
		ConfiguredName: h.fleetBackendName(),
		Enabled:        h.fleetEnabled(),
	}
	if !h.fleetEnabled() {
		webutil.Render(r, w, FleetBackendsPage(view))
		return
	}
	tenantCtx := db.WithTenant(r.Context(), tenantID)
	backends, err := h.fleet.BackendsForTenant(tenantCtx)
	if err != nil {
		http.Error(w, "backend list failed", http.StatusInternalServerError)
		return
	}
	for _, b := range backends {
		view.Backends = append(view.Backends, BackendRowView{Name: b.Name, AllocationCount: b.AllocationCount})
	}
	probeCtx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	if b := h.fleet.DefaultBackend(); b == nil {
		view.HealthErr = "this server has no platform default fleet backend."
	} else if err := b.HealthCheck(probeCtx, nil); err != nil {
		// The error can have internal addresses of the cluster.
		slog.WarnContext(r.Context(), "fleet backend health check failed", "err", err)
		view.HealthErr = "the cluster does not answer. The server log has the details."
	}
	view.Connections = h.tenantConnections(r.Context(), tenantID)
	webutil.Render(r, w, FleetBackendsPage(view))
}

// tenantConnections are the backend connections of each project of the
// tenant that the user may read, with their stored health, when the tenant
// has the grants. It calls no connection. A read error is logged and shows
// none.
func (h *Handler) tenantConnections(ctx context.Context, tenantID int64) []ProjectConnectionsView {
	if !h.featureEnabledByEnv(string(rbac.FeatureFleetConnections)) || h.connectionAdmin() == nil {
		return nil
	}
	projects, err := h.listProjects(ctx, tenantID)
	if err != nil {
		slog.ErrorContext(ctx, "fleet connections: project list failed", "err", err)
		return nil
	}
	var out []ProjectConnectionsView
	for _, p := range projects {
		conns := h.projectConnections(ctx, tenantID, p.ID).choices()
		if len(conns) == 0 {
			continue
		}
		out = append(out, ProjectConnectionsView{ProjectID: p.ID, ProjectName: p.Name, Connections: connectionRows(conns)})
	}
	return out
}

func (h *Handler) matchmakerQueuePage(w http.ResponseWriter, r *http.Request) {
	tenantID, projectID, ok := h.parseTenantAndProject(w, r)
	if !ok {
		return
	}
	buckets, matches, err := h.loadMatchmakerBuckets(r.Context(), tenantID, projectID)
	if err != nil {
		http.Error(w, "matchmaker queue failed", http.StatusInternalServerError)
		return
	}
	session, _ := sessionFromContext(r.Context())
	webutil.Render(r, w, MatchmakerQueuePage(MatchmakerQueueView{
		UserEmail: session.User.Email,
		CSRFToken: session.CSRFToken,
		TenantID:  tenantID,
		ProjectID: projectID,
		Buckets:   buckets,
		Matches:   matches,
	}))
}

func (h *Handler) matchmakerQueueFragment(w http.ResponseWriter, r *http.Request) {
	tenantID, projectID, ok := h.parseTenantAndProject(w, r)
	if !ok {
		return
	}
	buckets, matches, err := h.loadMatchmakerBuckets(r.Context(), tenantID, projectID)
	if err != nil {
		http.Error(w, "matchmaker queue failed", http.StatusInternalServerError)
		return
	}
	webutil.Render(r, w, MatchmakerTableFragment(MatchmakerQueueView{
		TenantID: tenantID, ProjectID: projectID, Buckets: buckets, Matches: matches,
	}))
}

func (h *Handler) platformPluginsPage(w http.ResponseWriter, r *http.Request) {
	session, _ := sessionFromContext(r.Context())
	view := PlatformPluginsView{
		UserEmail: session.User.Email,
		CSRFToken: session.CSRFToken,
	}
	if h.pluginInfo != nil {
		view.Snapshot = h.pluginInfo()
	}
	webutil.Render(r, w, PlatformPluginsPage(view))
}

// loadAllocations runs the paginated fleet list inside a tenant-scoped tx.
func (h *Handler) loadAllocations(ctx context.Context, tenantID, projectID int64, includeTerminal bool, page int) ([]AllocationView, int64, error) {
	if !h.fleetEnabled() {
		return nil, 0, nil
	}
	tenantCtx := db.WithTenant(ctx, tenantID)
	offset := (page - 1) * fleetPageSize
	allocs, total, err := h.fleet.List(tenantCtx, projectID, includeTerminal, fleetPageSize+1, offset)
	if err != nil {
		return nil, 0, err
	}
	if len(allocs) > fleetPageSize {
		allocs = allocs[:fleetPageSize]
		total = int64(offset + fleetPageSize + 1)
	}
	out := make([]AllocationView, 0, len(allocs))
	for _, a := range allocs {
		out = append(out, allocToView(a))
	}
	return out, total, nil
}

// noFleetBackendPage answers a fleet detail page when no fleet backend is set:
// the app layout with a "not configured" state and 503. Callers check the
// project first, so a foreign project still gets 404.
func (h *Handler) noFleetBackendPage(w http.ResponseWriter, r *http.Request, tenantID, projectID int64, title string, active navDestination) {
	session, _ := sessionFromContext(r.Context())
	webutil.RenderStatus(r, w, http.StatusServiceUnavailable, NoFleetBackendPage(NoFleetBackendView{
		UserEmail: session.User.Email,
		CSRFToken: session.CSRFToken,
		TenantID:  tenantID,
		ProjectID: projectID,
		Title:     title,
		Active:    active,
	}))
}

func (h *Handler) loadAllocationDetail(ctx context.Context, tenantID, projectID, allocID int64) (*fleet.Allocation, []EventView, error) {
	if !h.fleetEnabled() {
		return nil, nil, errors.New("fleet not configured")
	}
	tenantCtx := db.WithTenant(ctx, tenantID)
	alloc, err := h.fleet.Get(tenantCtx, fleet.AllocationID(allocID))
	if err != nil {
		return nil, nil, err
	}
	if alloc.ProjectID != projectID {
		return nil, nil, fleet.ErrNotFound
	}
	events, err := h.fleet.ListEvents(tenantCtx, fleet.AllocationID(allocID), fleetEventLimit)
	if err != nil {
		return nil, nil, err
	}
	views := make([]EventView, 0, len(events))
	for _, e := range events {
		views = append(views, EventView{
			ID:         e.ID,
			Status:     e.Status.String(),
			Address:    e.Address,
			ErrMessage: e.ErrMessage,
			CreatedAt:  e.CreatedAt,
		})
	}
	return alloc, views, nil
}

func (h *Handler) loadMatchmakerBuckets(ctx context.Context, tenantID, projectID int64) ([]MatchmakerBucketView, []MatchmakerMatchCountView, error) {
	tenantCtx := db.WithTenant(ctx, tenantID)
	var out []MatchmakerBucketView
	var matches []MatchmakerMatchCountView
	err := h.pool.Q(tenantCtx, func(tx pgx.Tx) error {
		q := sqlcgen.New(tx)
		rows, qerr := q.ListMatchmakerBucketsForProject(ctx, projectID)
		if qerr != nil {
			return qerr
		}
		for _, row := range rows {
			out = append(out, MatchmakerBucketView{
				Mode:     row.Mode,
				Region:   row.Region,
				GameMode: row.GameMode,
				Status:   row.Status,
				Count:    row.TicketCount,
				Oldest:   row.Oldest.Time,
				MinCount: int(row.MinCountLow),
				MaxCount: int(row.MaxCountHigh),
			})
			if len(out) >= matchmakerMaxRows {
				break
			}
		}
		counts, qerr := q.CountMatchmakerMatchesByMode(ctx, projectID)
		if qerr != nil {
			return qerr
		}
		for _, c := range counts {
			matches = append(matches, MatchmakerMatchCountView{Mode: c.Mode, Count: c.MatchCount})
		}
		return nil
	})
	return out, matches, err
}

// fleetBackendName returns the backend display name, or "" if no manager.
func (h *Handler) fleetBackendName() string {
	if h.fleet == nil {
		return ""
	}
	if b := h.fleet.DefaultBackend(); b != nil {
		return b.Name()
	}
	return ""
}

func (h *Handler) parseTenantAndProject(w http.ResponseWriter, r *http.Request) (int64, int64, bool) {
	tenantID, ok := parsePathID(w, r, "tenantID")
	if !ok {
		return 0, 0, false
	}
	projectID, ok := parsePathID(w, r, "projectID")
	if !ok {
		return 0, 0, false
	}
	ok, err := h.projectBelongsToTenant(r.Context(), tenantID, projectID)
	if err != nil {
		slog.ErrorContext(r.Context(), "project ownership check failed", "err", err, "tenant", tenantID, "project", projectID)
		http.Error(w, "Game Project lookup failed", http.StatusInternalServerError)
		return 0, 0, false
	}
	if !ok {
		http.NotFound(w, r)
		return 0, 0, false
	}
	return tenantID, projectID, true
}

func pageParam(r *http.Request) int {
	p, err := strconv.Atoi(r.URL.Query().Get("page"))
	if err != nil || p <= 0 {
		return 1
	}
	if p > maxControlPanelPage {
		return maxControlPanelPage
	}
	return p
}

func controlPanelPageOffset(page, pageSize int) int32 {
	offset := (page - 1) * pageSize
	if offset <= 0 {
		return 0
	}
	// #nosec G115 -- pageParam clamps page to maxControlPanelPage and control panel page sizes are small constants.
	return int32(offset)
}

func controlPanelPageLimit(pageSize int) int32 {
	// #nosec G115 -- control panel page sizes are small constants and +1 is the LIMIT+1 sentinel.
	return int32(pageSize + 1)
}

func (h *Handler) projectBelongsToTenant(ctx context.Context, tenantID, projectID int64) (bool, error) {
	var belongs bool
	err := h.pool.BootstrapQ(ctx, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "SELECT set_config('app.tenant_id', $1, true)", stringFromInt(tenantID)); err != nil {
			return err
		}
		row, err := sqlcgen.New(tx).GetProjectTenant(ctx, projectID)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		belongs = row.TenantID == tenantID
		return nil
	})
	return belongs, err
}

func allocationsBasePath(tenantID, projectID int64) string {
	return pathTenantsPrefix + strconv.FormatInt(tenantID, 10) +
		"/projects/" + strconv.FormatInt(projectID, 10) + "/allocations"
}

func fleetsBasePath(tenantID, projectID int64) string {
	return pathTenantsPrefix + strconv.FormatInt(tenantID, 10) +
		"/projects/" + strconv.FormatInt(projectID, 10) + "/fleets"
}

func allocToView(a *fleet.Allocation) AllocationView {
	if a == nil {
		return AllocationView{}
	}
	return AllocationView{
		ID:         int64(a.ID),
		ProjectID:  a.ProjectID,
		Backend:    a.Backend,
		BackendRef: a.BackendRef,
		Region:     a.Region,
		Address:    a.Address,
		Status:     a.Status.String(),
	}
}
