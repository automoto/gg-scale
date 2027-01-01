package controlpanel

import (
	"cmp"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/automoto/gg-scale/internal/fleet"
	"github.com/automoto/gg-scale/internal/projectadmin"
	"github.com/automoto/gg-scale/internal/rbac"
	"github.com/automoto/gg-scale/internal/webutil"
)

// The fixed texts of the connection pages that no fleet error gives.
const (
	textConnectionFailed   = "The connection change failed. The server log has the details."
	textConnectionTestFail = "The connection test did not pass."
	textConnectionsOff     = "Fleet connections are not enabled for this Account Tenant."
	textPluginChoice       = "Pick a plugin from the list."
	textValuesPassed       = "The connection test passed. Nothing was saved."
	textCheckFields        = "A value is not valid. See the marked field."
)

// errPluginChoice is a plugin of a form that is not in the plugin list of
// the server: a mistake of the caller, not a plugin that does not answer.
var errPluginChoice = errors.New("controlpanel: the plugin is not in the list")

// pluginFields returns the field list of a plugin that a form sent.
func pluginFields(admin *fleet.ConnectionAdmin, plugin string) ([]fleet.ConnectionField, error) {
	if !slices.Contains(admin.Plugins(), plugin) {
		return nil, errPluginChoice
	}
	return admin.Fields(plugin)
}

// Input name prefixes of the connection form. A field key of a plugin is
// ^[a-z][a-z0-9_]{0,63}$, so a prefixed name cannot be _csrf, name or
// version.
const (
	inputSetting     = "setting_"
	inputSecret      = "secret_"
	inputClearSecret = "clear_secret"
)

// connectionClasses are the fixed connection errors, one for each stored
// health class.
var connectionClasses = []*fleet.ConnectionError{
	fleet.ErrConnectionAddressRefused, fleet.ErrConnectionUnreachable, fleet.ErrConnectionCredentials,
	fleet.ErrConnectionPermissions, fleet.ErrConnectionTLS, fleet.ErrConnectionTimeout, fleet.ErrConnectionPlugin,
}

// requireConnectionsSwitch hides the fleet connection routes (404) when the
// server cannot serve them: the fleet switch is off or FLEET_PROJECT_PLUGINS
// is empty.
func (h *Handler) requireConnectionsSwitch(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !h.featureEnabledByEnv(string(rbac.FeatureFleetConnections)) {
			http.NotFound(w, r)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// connectionsPath is the base path of the connection pages of a project.
func connectionsPath(tenantID, projectID int64) string {
	return fleetsBasePath(tenantID, projectID) + "/connections"
}

func connectionPath(tenantID, projectID, id int64) string {
	return connectionsPath(tenantID, projectID) + "/" + strconv.FormatInt(id, 10)
}

// connectionScope is a checked connection route: the project is a project of
// the tenant of the URL, which requireTenantAccess matched to the session.
type connectionScope struct {
	tenantID  int64
	projectID int64
	admin     *fleet.ConnectionAdmin
	session   controlPanelSession
	// missing are the grants that the tenant does not have. A page shows
	// the locked section when it is not empty.
	missing []rbac.Feature
}

func (s connectionScope) actor() projectadmin.Actor {
	return projectadmin.Actor{UserID: s.session.User.ID}
}

// connectionPage checks a connection page: the project (404), the
// connection admin (503), and reads the grants through the cache. The read
// pair was checked by requireProjectRead.
func (h *Handler) connectionPage(w http.ResponseWriter, r *http.Request) (connectionScope, bool) {
	tenantID, projectID, ok := h.parseTenantAndProject(w, r)
	if !ok {
		return connectionScope{}, false
	}
	admin := h.connectionAdmin()
	if admin == nil {
		http.Error(w, msgNoFleetBackend, http.StatusServiceUnavailable)
		return connectionScope{}, false
	}
	missing, err := h.missingGrants(r.Context(), tenantID, projectID, rbac.FeatureFleetConnections)
	if err != nil {
		http.Error(w, "feature check failed", http.StatusInternalServerError)
		return connectionScope{}, false
	}
	session, _ := sessionFromContext(r.Context())
	return connectionScope{tenantID: tenantID, projectID: projectID, admin: admin, session: session, missing: missing}, true
}

// connectionWrite checks a connection write: the project (404), the
// connection admin (503), the manage pair (403), and both grants through
// the cache (403), then reads the form. The store reads the
// fleet_connections grant again, with no cache, where a rule needs it.
func (h *Handler) connectionWrite(w http.ResponseWriter, r *http.Request) (connectionScope, bool) {
	tenantID, projectID, ok := h.parseTenantAndProject(w, r)
	if !ok {
		return connectionScope{}, false
	}
	admin := h.connectionAdmin()
	if admin == nil {
		http.Error(w, msgNoFleetBackend, http.StatusServiceUnavailable)
		return connectionScope{}, false
	}
	if !h.requireControlPanelPermission(w, r, tenantID, rbac.ProjectFleetConnectionObject(projectID), rbac.ActionManage) {
		return connectionScope{}, false
	}
	missing, err := h.missingGrants(r.Context(), tenantID, projectID, rbac.FeatureFleetConnections)
	if err != nil {
		http.Error(w, "feature check failed", http.StatusInternalServerError)
		return connectionScope{}, false
	}
	if len(missing) > 0 {
		http.Error(w, textConnectionsOff, http.StatusForbidden)
		return connectionScope{}, false
	}
	if !webutil.ParseForm(w, r) {
		return connectionScope{}, false
	}
	session, _ := sessionFromContext(r.Context())
	return connectionScope{tenantID: tenantID, projectID: projectID, admin: admin, session: session}, true
}

func (h *Handler) connectionAdmin() *fleet.ConnectionAdmin {
	if h.fleet == nil {
		return nil
	}
	return h.fleet.ConnectionAdmin()
}

// canManageConnections reports whether the user passes the manage pair of
// the connections of the project. Pages use it to show the write controls
// only; each write checks the pair again.
func (h *Handler) canManageConnections(ctx context.Context, tenantID, projectID int64) bool {
	return h.canDo(ctx, tenantID, rbac.ProjectFleetConnectionObject(projectID), rbac.ActionManage)
}

// canDo reports whether the session user passes (obj, act) in the tenant.
// An error counts as no.
func (h *Handler) canDo(ctx context.Context, tenantID int64, obj, act string) bool {
	session, ok := sessionFromContext(ctx)
	if !ok || h.rbac == nil {
		return false
	}
	allowed, err := h.rbac.CanControlPanel(session.User.ID, tenantID, obj, act)
	return err == nil && allowed
}

// lockedView returns the locked section of a tenant without the grants:
// the features to request, each only when the server can serve it.
func (h *Handler) lockedView(missing []rbac.Feature) []FeatureOptionView {
	var out []FeatureOptionView
	for _, f := range requestableFeatures {
		if !slices.Contains(missing, rbac.Feature(f.Value)) || !h.featureEnabledByEnv(f.Value) {
			continue
		}
		out = append(out, FeatureOptionView{Value: f.Value, Label: f.Label})
	}
	return out
}

func (s connectionScope) base(r *http.Request) ConnectionsBase {
	return ConnectionsBase{
		UserEmail: s.session.User.Email, CSRFToken: s.session.CSRFToken,
		TenantID: s.tenantID, ProjectID: s.projectID, Message: flashMessage(r),
	}
}

// connectionsListPage lists the connections of the project, or shows the
// locked section when the tenant does not have the grants.
func (h *Handler) connectionsListPage(w http.ResponseWriter, r *http.Request) {
	s, ok := h.connectionPage(w, r)
	if !ok {
		return
	}
	view := ConnectionsListView{ConnectionsBase: s.base(r)}
	if len(s.missing) > 0 {
		view.Locked = true
		view.Request = h.lockedView(s.missing)
		webutil.Render(r, w, ConnectionsListPage(view))
		return
	}
	conns, err := s.admin.List(r.Context(), s.tenantID, s.projectID)
	if err != nil {
		slog.ErrorContext(r.Context(), "fleet connections list failed", "err", err)
		http.Error(w, "fleet connections list failed", http.StatusInternalServerError)
		return
	}
	view.CanManage = h.canManageConnections(r.Context(), s.tenantID, s.projectID)
	for _, c := range conns {
		view.Connections = append(view.Connections, ConnectionRowView{
			ID: c.ID, Name: c.Name, Plugin: c.Plugin, Health: connectionHealth(c.HealthClass, c.HealthCheckedAt),
		})
	}
	webutil.Render(r, w, ConnectionsListPage(view))
}

// connectionsNewPage shows the create form. The fields of the first plugin
// are shown; a change of the plugin swaps them (connectionsNewFormFragment).
func (h *Handler) connectionsNewPage(w http.ResponseWriter, r *http.Request) {
	s, ok := h.connectionPage(w, r)
	if !ok {
		return
	}
	if len(s.missing) > 0 {
		h.renderLockedList(w, r, s)
		return
	}
	plugins := s.admin.Plugins()
	plugin := ""
	if len(plugins) > 0 {
		plugin = plugins[0]
	}
	view := ConnectionFormView{
		ConnectionsBase: s.base(r), Plugins: plugins, Plugin: plugin,
		CanManage: h.canManageConnections(r.Context(), s.tenantID, s.projectID),
	}
	if plugin != "" {
		fields, err := s.admin.Fields(plugin)
		if err != nil {
			view.Error, _ = connectionError(fleet.TestResult{}, err, false, false)
		}
		view.Fields = connectionFieldViews(fields, nil, nil, nil)
	}
	webutil.Render(r, w, NewConnectionPage(view))
}

// connectionsNewFormFragment is the htmx fragment with the fields of the
// plugin of the query.
func (h *Handler) connectionsNewFormFragment(w http.ResponseWriter, r *http.Request) {
	s, ok := h.connectionPage(w, r)
	if !ok {
		return
	}
	if len(s.missing) > 0 {
		http.Error(w, textConnectionsOff, http.StatusForbidden)
		return
	}
	fields, err := pluginFields(s.admin, strings.TrimSpace(r.URL.Query().Get("plugin")))
	if err != nil {
		text, status := connectionError(fleet.TestResult{}, err, false, false)
		http.Error(w, text, status)
		return
	}
	webutil.Render(r, w, ConnectionFieldsFragment(connectionFieldViews(fields, nil, nil, nil)))
}

// connectionDetailPage shows a connection and its change form. A connection
// of another project or tenant is not found, as a missing one.
func (h *Handler) connectionDetailPage(w http.ResponseWriter, r *http.Request) {
	s, ok := h.connectionPage(w, r)
	if !ok {
		return
	}
	if len(s.missing) > 0 {
		h.renderLockedList(w, r, s)
		return
	}
	id, ok := parsePathID(w, r, "connectionID")
	if !ok {
		return
	}
	c, err := s.admin.Get(r.Context(), s.tenantID, s.projectID, id)
	if err != nil {
		h.connectionFailure(w, r, err)
		return
	}
	view := h.detailView(r, s, c)
	webutil.Render(r, w, ConnectionDetailPage(view))
}

// renderLockedList shows the locked section on a connection page of a tenant
// without the grants.
func (h *Handler) renderLockedList(w http.ResponseWriter, r *http.Request, s connectionScope) {
	webutil.Render(r, w, ConnectionsListPage(ConnectionsListView{
		ConnectionsBase: s.base(r), Locked: true, Request: h.lockedView(s.missing),
	}))
}

// detailView is the change form of c with its stored values: plain settings
// as they are, and for each secret only whether it is set.
func (h *Handler) detailView(r *http.Request, s connectionScope, c *fleet.Connection) ConnectionFormView {
	view := ConnectionFormView{
		ConnectionsBase: s.base(r), ConnectionID: c.ID, Version: c.Version, Name: c.Name, Plugin: c.Plugin,
		Health:    connectionHealth(c.HealthClass, c.HealthCheckedAt),
		CanManage: h.canManageConnections(r.Context(), s.tenantID, s.projectID),
	}
	fields, err := s.admin.Fields(c.Plugin)
	if err != nil {
		view.PluginMissing = true
		return view
	}
	view.Fields = connectionFieldViews(fields, c.Settings, c.SecretKeys, nil)
	return view
}

// connOutcome is the end of one call of the connection admin: the result of
// its test, its error, and whether a plugin test started.
type connOutcome struct {
	res    fleet.TestResult
	err    error
	called bool
}

// createForm reads the create form: the plugin, the name and the values.
// view has the typed values, with every secret input empty.
func (h *Handler) createForm(r *http.Request, s connectionScope) (ConnectionFormView, fleet.ConnectionCreate, error) {
	in := fleet.ConnectionCreate{
		ProjectID: s.projectID, Plugin: strings.TrimSpace(r.Form.Get("plugin")), Name: strings.TrimSpace(r.Form.Get("name")),
	}
	view := ConnectionFormView{
		ConnectionsBase: s.base(r), Plugins: s.admin.Plugins(), Plugin: in.Plugin, Name: in.Name, CanManage: true,
	}
	fields, err := pluginFields(s.admin, in.Plugin)
	if err != nil {
		return view, in, err
	}
	in.Settings, in.Secrets = connectionFormValues(fields, r.Form)
	view.Fields = connectionFieldViews(fields, in.Settings, nil, nil)
	return view, in, nil
}

// connectionCreateHandler checks the values, runs the connection test, and
// saves the connection only when the test passed.
func (h *Handler) connectionCreateHandler(w http.ResponseWriter, r *http.Request) {
	s, ok := h.connectionWrite(w, r)
	if !ok {
		return
	}
	view, in, err := h.createForm(r, s)
	if err != nil {
		h.renderConnectionForm(w, r, view, connOutcome{err: err}, true)
		return
	}
	ctx, called := pluginCall(r.Context())
	c, res, err := s.admin.CreateConnection(ctx, s.tenantID, in, s.actor())
	if err != nil {
		h.renderConnectionForm(w, r, view, connOutcome{res, err, called()}, true)
		return
	}
	redirectFlash(w, r, connectionPath(s.tenantID, s.projectID, c.ID), flashConnectionSaved)
}

// connectionTestValuesHandler tests the values of the create form and saves
// nothing. The page shows the fixed text of the result only.
func (h *Handler) connectionTestValuesHandler(w http.ResponseWriter, r *http.Request) {
	s, ok := h.connectionWrite(w, r)
	if !ok {
		return
	}
	view, in, err := h.createForm(r, s)
	if err != nil {
		h.renderConnectionForm(w, r, view, connOutcome{err: err}, false)
		return
	}
	ctx, called := pluginCall(r.Context())
	res, err := s.admin.TestCreateValues(ctx, s.tenantID, in)
	if err == nil && res.Passed() {
		view.Message = textValuesPassed
		webutil.Render(r, w, NewConnectionPage(view))
		return
	}
	h.renderConnectionForm(w, r, view, connOutcome{res, err, called()}, false)
}

// changeForm reads the change form of connection id: the version, the name,
// the typed values and the secrets to remove. view has the typed values,
// with every secret input empty.
func (h *Handler) changeForm(w http.ResponseWriter, r *http.Request, s connectionScope) (ConnectionFormView, int64, int64, fleet.ConnectionChange, bool) {
	id, ok := parsePathID(w, r, "connectionID")
	if !ok {
		return ConnectionFormView{}, 0, 0, fleet.ConnectionChange{}, false
	}
	c, err := s.admin.Get(r.Context(), s.tenantID, s.projectID, id)
	if err != nil {
		h.connectionFailure(w, r, err)
		return ConnectionFormView{}, 0, 0, fleet.ConnectionChange{}, false
	}
	fields, err := s.admin.Fields(c.Plugin)
	if err != nil {
		h.connectionFailure(w, r, err)
		return ConnectionFormView{}, 0, 0, fleet.ConnectionChange{}, false
	}
	// A version that does not parse is no version: the store refuses it as
	// a stale one.
	version, _ := strconv.ParseInt(r.Form.Get("version"), 10, 64)
	name := strings.TrimSpace(r.Form.Get("name"))
	ch := fleet.ConnectionChange{Name: &name, ClearSecrets: r.Form[inputClearSecret]}
	ch.Settings, ch.Secrets = connectionFormValues(fields, r.Form)
	view := h.detailView(r, s, c)
	view.Version, view.Name = version, name
	view.Fields = connectionFieldViews(fields, ch.Settings, c.SecretKeys, ch.ClearSecrets)
	return view, id, version, ch, true
}

// connectionUpdateHandler changes a connection of the version that the form
// carries. An empty secret input keeps the stored secret.
func (h *Handler) connectionUpdateHandler(w http.ResponseWriter, r *http.Request) {
	s, ok := h.connectionWrite(w, r)
	if !ok {
		return
	}
	view, id, version, ch, ok := h.changeForm(w, r, s)
	if !ok {
		return
	}
	ctx, called := pluginCall(r.Context())
	_, res, err := s.admin.UpdateConnection(ctx, s.tenantID, s.projectID, id, version, ch, s.actor())
	if err != nil {
		h.renderConnectionDetail(w, r, view, connOutcome{res, err, called()}, true)
		return
	}
	redirectFlash(w, r, connectionPath(s.tenantID, s.projectID, id), flashConnectionSaved)
}

// connectionTestChangeHandler tests the values of the change form over the
// stored ones and changes nothing.
func (h *Handler) connectionTestChangeHandler(w http.ResponseWriter, r *http.Request) {
	s, ok := h.connectionWrite(w, r)
	if !ok {
		return
	}
	view, id, _, ch, ok := h.changeForm(w, r, s)
	if !ok {
		return
	}
	ctx, called := pluginCall(r.Context())
	res, err := s.admin.TestChangeValues(ctx, s.tenantID, s.projectID, id, ch)
	if err == nil && res.Passed() {
		view.Message = textValuesPassed
		webutil.Render(r, w, ConnectionDetailPage(view))
		return
	}
	h.renderConnectionDetail(w, r, view, connOutcome{res, err, called()}, false)
}

// connectionTestHandler tests the stored values of a connection and stores
// the result as its health.
func (h *Handler) connectionTestHandler(w http.ResponseWriter, r *http.Request) {
	s, ok := h.connectionWrite(w, r)
	if !ok {
		return
	}
	id, ok := parsePathID(w, r, "connectionID")
	if !ok {
		return
	}
	ctx, called := pluginCall(r.Context())
	res, err := s.admin.TestSavedConnection(ctx, s.tenantID, s.projectID, id)
	if err == nil && res.Passed() {
		redirectFlash(w, r, connectionPath(s.tenantID, s.projectID, id), flashConnectionTestPassed)
		return
	}
	h.renderSavedConnectionError(w, r, s, id, connOutcome{res, err, called()})
}

// connectionDeleteHandler deletes a connection that no server and no live
// fleet uses.
func (h *Handler) connectionDeleteHandler(w http.ResponseWriter, r *http.Request) {
	s, ok := h.connectionWrite(w, r)
	if !ok {
		return
	}
	id, ok := parsePathID(w, r, "connectionID")
	if !ok {
		return
	}
	if err := s.admin.DeleteConnection(r.Context(), s.tenantID, s.projectID, id, s.actor()); err != nil {
		h.renderSavedConnectionError(w, r, s, id, connOutcome{err: err})
		return
	}
	redirectFlash(w, r, connectionsPath(s.tenantID, s.projectID), flashConnectionDeleted)
}

// renderSavedConnectionError shows the detail page of a saved connection
// again with the fixed text of the outcome.
func (h *Handler) renderSavedConnectionError(w http.ResponseWriter, r *http.Request, s connectionScope, id int64, o connOutcome) {
	if isConnectionNotFound(o.err) {
		http.NotFound(w, r)
		return
	}
	c, gerr := s.admin.Get(r.Context(), s.tenantID, s.projectID, id)
	if gerr != nil {
		h.connectionFailure(w, r, gerr)
		return
	}
	h.renderConnectionDetail(w, r, h.detailView(r, s, c), o, false)
}

// renderConnectionForm shows the create form again with the fixed text of
// the outcome. The secret inputs are empty: a typed secret is never shown
// again.
func (h *Handler) renderConnectionForm(w http.ResponseWriter, r *http.Request, view ConnectionFormView, o connOutcome, saving bool) {
	if isConnectionNotFound(o.err) {
		http.NotFound(w, r)
		return
	}
	status := fillFormError(r, &view, o, saving)
	webutil.RenderStatus(r, w, status, NewConnectionPage(view))
}

// renderConnectionDetail shows the detail page with the fixed text of the
// outcome.
func (h *Handler) renderConnectionDetail(w http.ResponseWriter, r *http.Request, view ConnectionFormView, o connOutcome, saving bool) {
	if isConnectionNotFound(o.err) {
		http.NotFound(w, r)
		return
	}
	status := fillFormError(r, &view, o, saving)
	webutil.RenderStatus(r, w, status, ConnectionDetailPage(view))
}

// fillFormError puts the fixed text of the outcome in the form: next to its
// input for a refused value, else at the top. It returns the status.
func fillFormError(r *http.Request, view *ConnectionFormView, o connOutcome, saving bool) int {
	text, status := connectionError(o.res, o.err, o.called, saving)
	logConnectionError(r, status, o.err)
	if placeFieldError(view, o.err) {
		text = textCheckFields
	}
	view.Error = text
	return status
}

// connectionFailure answers an error of a read with its fixed text and
// status, with no page.
func (h *Handler) connectionFailure(w http.ResponseWriter, r *http.Request, err error) {
	if isConnectionNotFound(err) {
		http.NotFound(w, r)
		return
	}
	text, status := connectionError(fleet.TestResult{}, err, false, false)
	logConnectionError(r, status, err)
	http.Error(w, text, status)
}

// logConnectionError logs an error that has no fixed text of its own. The
// errors of the connection admin have fixed texts: no plugin text and no
// secret reaches them.
func logConnectionError(r *http.Request, status int, err error) {
	if status == http.StatusInternalServerError {
		slog.ErrorContext(r.Context(), "fleet connection request failed", "err", err)
	}
}

func isConnectionNotFound(err error) bool {
	return errors.Is(err, fleet.ErrConnectionNotFound) || errors.Is(err, fleet.ErrProjectNotFound)
}

// pluginCall returns ctx for one call of the connection admin and a
// function that reports whether a plugin call started under it. With a zero
// time limit, fleet.WithJobCall only counts the calls. A refusal before the
// plugin call (the grant, the test limit, a busy connection) keeps its own
// status; each error after the call is the class of the test.
func pluginCall(ctx context.Context) (context.Context, func() bool) {
	return fleet.WithJobCall(ctx, 0)
}

// connectionError returns the fixed text and HTTP status of an error of a
// connection write or test, or of a test that did not pass. called says
// that a plugin test started; saving says that the test stopped a save. The
// text never comes from the returned error, which can wrap other errors: it
// is a fixed text of the fleet package or of this page.
func connectionError(res fleet.TestResult, err error, called, saving bool) (string, int) {
	if errors.Is(err, errPluginChoice) {
		return textPluginChoice, http.StatusUnprocessableEntity
	}
	var fieldErr fleet.ConnectionFieldError
	if errors.As(err, &fieldErr) {
		return fieldErr.Error(), http.StatusUnprocessableEntity
	}
	// A test that ran and did not pass stops a save before any write, so the
	// error is the failure of the test: its fixed class only.
	if called && !res.Passed() {
		testErr := err
		if errors.Is(err, fleet.ErrConnectionTestFailed) {
			testErr = nil
		}
		prefix := textConnectionTestFail
		if saving {
			prefix, _, _ = fleet.ConnectionWriteText(fleet.ErrConnectionTestFailed)
		}
		return prefix + " " + connectionClassText(fleet.HealthClass(res, testErr)), http.StatusUnprocessableEntity
	}
	if text, status, ok := fleet.ConnectionWriteText(err); ok {
		return text, status
	}
	if isConnectionNotFound(err) {
		return http.StatusText(http.StatusNotFound), http.StatusNotFound
	}
	// A value refused before the plugin call, such as an address.
	var ce *fleet.ConnectionError
	if errors.As(err, &ce) {
		return ce.Error(), http.StatusUnprocessableEntity
	}
	if text, status, ok := fleet.ConnectionErrorText(err); ok {
		return text, status
	}
	return textConnectionFailed, http.StatusInternalServerError
}

// connectionClassText is the fixed text of a health class: the text of the
// connection error of the class.
func connectionClassText(class string) string {
	for _, ce := range connectionClasses {
		if ce.Class() == class {
			return ce.Error()
		}
	}
	return "The last check did not pass."
}

// connectionHealth is the stored health of a connection as the pages show
// it: the fixed text of its class and the time of the check.
func connectionHealth(class string, checkedAt *time.Time) ConnectionHealthView {
	v := ConnectionHealthView{Class: class, CheckedAt: checkedAt}
	switch class {
	case "":
		v.Text = "Not checked yet."
	case "ok":
		v.Text = "The last check passed."
	default:
		v.Text = connectionClassText(class)
	}
	return v
}

// placeFieldError puts the text of a refused value next to its input: the
// name, or the field whose key the fixed text names. It reports false when
// no input matches, and the page shows the text at the top then.
func placeFieldError(view *ConnectionFormView, err error) bool {
	var fe fleet.ConnectionFieldError
	if !errors.As(err, &fe) {
		return false
	}
	if errors.Is(err, fleet.ErrConnectionNameInvalid) || errors.Is(err, fleet.ErrConnectionNameTaken) {
		view.NameError = fe.Error()
		return true
	}
	for i := range view.Fields {
		if strings.HasPrefix(fe.Error(), "Field "+view.Fields[i].Key+": ") {
			view.Fields[i].Error = fe.Error()
			return true
		}
	}
	return false
}

// projectConnectionsView is what the fleet and allocation pages of a
// project show of its connections.
type projectConnectionsView struct {
	// conns are the live connections, sorted by id. They are set only when
	// read is set.
	conns []*fleet.Connection
	// read means the server serves connections and the user may read them.
	// The pages show the names of the connections only then.
	read bool
	// locked means the server serves connections and the tenant does not
	// have both grants: no fleet on a connection can start.
	locked bool
}

// open reports whether the pages show the health of the connections, their
// links and the connection choice of the fleet forms.
func (v projectConnectionsView) open() bool { return v.read && !v.locked }

// choices are the connections that a fleet form may offer.
func (v projectConnectionsView) choices() []*fleet.Connection {
	if !v.open() {
		return nil
	}
	return v.conns
}

// startable reports whether a fleet on the connection t can start, as the
// pages show it. A user who may not read the connections is not told
// whether the connection is live: the start checks it.
func (v projectConnectionsView) startable(t FleetTargetView) bool {
	return !v.locked && (t.Live || !v.read)
}

// projectConnections returns what the fleet and allocation pages of the
// project show of its connections. It reads the grants through the cache,
// as the connection pages do. A read error is logged and shows no
// connection; a grant read error locks them.
func (h *Handler) projectConnections(ctx context.Context, tenantID, projectID int64) projectConnectionsView {
	if !h.featureEnabledByEnv(string(rbac.FeatureFleetConnections)) || h.connectionAdmin() == nil {
		return projectConnectionsView{}
	}
	var v projectConnectionsView
	missing, err := h.missingGrants(ctx, tenantID, projectID, rbac.FeatureFleetConnections)
	if err != nil {
		slog.ErrorContext(ctx, "fleet connections: grant check failed", "err", err)
	}
	v.locked = err != nil || len(missing) > 0
	if !h.canDo(ctx, tenantID, rbac.ProjectFleetConnectionObject(projectID), rbac.ActionRead) {
		return v
	}
	conns, err := h.connectionAdmin().List(ctx, tenantID, projectID)
	if err != nil {
		slog.ErrorContext(ctx, "fleet connections list failed", "err", err)
		return v
	}
	slices.SortFunc(conns, func(a, b *fleet.Connection) int { return cmp.Compare(a.ID, b.ID) })
	v.conns, v.read = conns, true
	return v
}

// connectionByID returns the connection with id, or nil.
func connectionByID(conns []*fleet.Connection, id *int64) *fleet.Connection {
	if id == nil {
		return nil
	}
	for _, c := range conns {
		if c.ID == *id {
			return c
		}
	}
	return nil
}

// runsOn is where a fleet starts its game servers, as the pages show it:
// the platform default, or its connection with the stored health. Without
// the grants it shows only the name of the connection, with the fixed note.
func runsOn(f *fleet.Fleet, v projectConnectionsView) FleetTargetView {
	if f.ConnectionID == nil {
		return FleetTargetView{Name: "Platform default"}
	}
	t := FleetTargetView{Name: "A connection that is deleted or not shown", OnConnection: true}
	if v.locked {
		t.Note = textConnectionsOff
	}
	c := connectionByID(v.conns, f.ConnectionID)
	if c == nil {
		return t
	}
	t.Name, t.Live = c.Name, true
	if !v.locked {
		h := connectionHealth(c.HealthClass, c.HealthCheckedAt)
		t.Health = &h
	}
	return t
}

// connectionOptions are the connections that a fleet of backend can use:
// each whose plugin is the backend. An empty backend gives each connection.
func connectionOptions(conns []*fleet.Connection, backend string) []ConnectionOptionView {
	var out []ConnectionOptionView
	for _, c := range conns {
		if backend != "" && "plugin:"+c.Plugin != backend {
			continue
		}
		out = append(out, ConnectionOptionView{ID: c.ID, Name: c.Name, Plugin: c.Plugin})
	}
	return out
}

// editConnectionOptions are the choices of the edit form of a fleet. A
// fleet on a connection that is not a choice (deleted, or of another
// plugin) keeps it as a choice, so a save of the form does not move it.
func editConnectionOptions(vm EditFleetView) []ConnectionOptionView {
	if vm.ConnectionID == "" || slices.ContainsFunc(vm.Connections, func(o ConnectionOptionView) bool { return idOrEmpty(&o.ID) == vm.ConnectionID }) {
		return vm.Connections
	}
	id, err := strconv.ParseInt(vm.ConnectionID, 10, 64)
	if err != nil {
		return vm.Connections
	}
	return append(slices.Clone(vm.Connections), ConnectionOptionView{ID: id, Name: "that is deleted or not shown", Plugin: strings.TrimPrefix(vm.Backend, "plugin:")})
}

// parseConnectionChoice reads the connection_id field of a fleet form: ""
// is the platform default (nil). Any other value must be a live connection
// of the project whose plugin is backend; else it returns a field error.
func parseConnectionChoice(value string, conns []*fleet.Connection, backend string) (*int64, string) {
	value = strings.TrimSpace(value)
	if value == "" {
		return nil, ""
	}
	id, err := strconv.ParseInt(value, 10, 64)
	if err != nil {
		return nil, "Pick a backend connection of this Game Project."
	}
	c := connectionByID(conns, &id)
	switch {
	case c == nil:
		return nil, "Pick a backend connection of this Game Project."
	case "plugin:"+c.Plugin != backend:
		return nil, "The connection is of another plugin than the fleet backend."
	}
	return &id, ""
}

// connectionFormValues reads the values of the fields from the form: the
// plain value of each field that has one, and the secret of each secret and
// key pair field. A name that is not a field is not read.
func connectionFormValues(fields []fleet.ConnectionField, form url.Values) (map[string]string, fleet.Secrets) {
	settings := map[string]string{}
	secrets := fleet.Secrets{}
	for _, f := range fields {
		if f.Type == fleet.FieldSecret || f.Type == fleet.FieldKeyPair {
			secrets[f.Key] = form.Get(inputSecret + f.Key)
		}
		if f.Type == fleet.FieldSecret {
			continue
		}
		v := form.Get(inputSetting + f.Key)
		if f.Type != fleet.FieldCertificate {
			v = strings.TrimSpace(v)
		}
		settings[f.Key] = v
	}
	return settings, secrets
}

// connectionFieldViews returns the form fields of a plugin field list with
// the plain values of settings. A secret value is never in a view: stored
// tells only which secrets are set, and cleared which remove boxes are
// checked.
func connectionFieldViews(fields []fleet.ConnectionField, settings map[string]string, stored, cleared []string) []ConnectionFieldView {
	out := make([]ConnectionFieldView, 0, len(fields))
	for _, f := range fields {
		v := ConnectionFieldView{
			Key: f.Key, Label: f.Label, Help: f.Help, Type: f.Type.String(), Required: f.Required,
			LockedWhileActive: f.LockedWhileActive, Options: f.Options, MaxLength: f.MaxLength,
		}
		if f.Type != fleet.FieldSecret {
			v.Value = settings[f.Key]
		}
		if f.Type == fleet.FieldSecret || f.Type == fleet.FieldKeyPair {
			v.SecretSet = slices.Contains(stored, f.Key)
			v.CanClear = v.SecretSet && !f.Required
			v.Clear = slices.Contains(cleared, f.Key)
		}
		out = append(out, v)
	}
	return out
}
