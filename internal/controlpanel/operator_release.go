package controlpanel

import (
	"errors"
	"log/slog"
	"math"
	"net/http"
	"time"

	"github.com/automoto/gg-scale/internal/fleet"
	"github.com/automoto/gg-scale/internal/projectadmin"
	"github.com/automoto/gg-scale/internal/webutil"
)

// operatorReleasePath is the platform admin page of the servers that no
// backend of this server can stop.
const operatorReleasePath = "/v1/control-panel/admin/fleet-release"

// The fixed texts of the release page that no fleet error gives.
const (
	textReleaseFailed     = "The release failed. The server log has the details."
	textReleaseListFailed = "The list of servers could not be read. The server log has the details."
	textReleaseOff        = "This server has no fleet backend, so it has no server to release."
	textReleaseListCut    = "More servers wait than this list shows."
)

// operatorReleaseActor is the platform admin of the session.
func operatorReleaseActor(r *http.Request) projectadmin.Actor {
	session, _ := sessionFromContext(r.Context())
	return projectadmin.Actor{UserID: session.User.ID}
}

// operatorReleasePage lists the unreleased servers that no backend of this
// server may be able to stop. It shows no connection setting, no address,
// no backend reference and no secret.
func (h *Handler) operatorReleasePage(w http.ResponseWriter, r *http.Request) {
	session, _ := sessionFromContext(r.Context())
	view := OperatorReleaseView{UserEmail: session.User.Email, CSRFToken: session.CSRFToken, Message: flashMessage(r)}
	if h.operatorRelease == nil {
		view.Off = true
		webutil.Render(r, w, OperatorReleasePage(view))
		return
	}
	// List cuts the limit to FLEET_RELEASE_CANDIDATES_MAX.
	rows, cut, err := h.operatorRelease.List(r.Context(), operatorReleaseActor(r), math.MaxInt)
	if err != nil {
		h.operatorReleaseListFailure(w, r, err)
		return
	}
	view.Cut = cut
	now := h.now()
	for _, c := range rows {
		view.Rows = append(view.Rows, OperatorReleaseRowView{
			AllocationID: int64(c.ID), TenantID: c.TenantID, ProjectID: c.ProjectID, ConnectionID: c.ConnectionID,
			Backend: c.Backend, Status: c.Status, Reason: string(c.Reason), StopFailures: int64(c.StopFailures),
			RequestedAt: c.RequestedAt, Age: now.Sub(c.RequestedAt).Truncate(time.Minute).String(),
		})
	}
	webutil.Render(r, w, OperatorReleasePage(view))
}

// operatorReleaseHandler releases one server after the confirm step of the
// page. The fleet package checks the platform admin again, with no cache,
// and decides the row again under the project lock.
func (h *Handler) operatorReleaseHandler(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := parsePathID(w, r, "tenantID")
	if !ok {
		return
	}
	allocationID, ok := parsePathID(w, r, "allocationID")
	if !ok {
		return
	}
	if h.operatorRelease == nil {
		http.Error(w, textReleaseOff, http.StatusServiceUnavailable)
		return
	}
	reason, err := h.operatorRelease.Release(r.Context(), tenantID, fleet.AllocationID(allocationID), operatorReleaseActor(r))
	if err != nil {
		h.operatorReleaseFailure(w, r, err)
		return
	}
	code := flashServerReleased
	if reason == fleet.ReasonStoppedNormally {
		code = flashServerStopped
	}
	redirectFlash(w, r, operatorReleasePath, code)
}

// operatorReleaseFailure answers an error of the operator release with its
// fixed text. The error itself goes to the log only.
func (h *Handler) operatorReleaseFailure(w http.ResponseWriter, r *http.Request, err error) {
	text, status := operatorReleaseError(err)
	if status == http.StatusInternalServerError {
		slog.ErrorContext(r.Context(), "fleet operator release failed", "err", err)
	}
	http.Error(w, text, status)
}

// operatorReleaseListFailure answers an error of the list with its own fixed
// text: a refused caller is 403, each other error is the list text.
func (h *Handler) operatorReleaseListFailure(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, fleet.ErrNotPlatformAdmin) {
		text, status, _ := fleet.ReleaseErrorText(err)
		http.Error(w, text, status)
		return
	}
	slog.ErrorContext(r.Context(), "fleet operator release list failed", "err", err)
	http.Error(w, textReleaseListFailed, http.StatusInternalServerError)
}

// operatorReleaseError returns the fixed text and status of an error of the
// operator release: the release texts of the fleet package first.
func operatorReleaseError(err error) (string, int) {
	if text, status, ok := fleet.ReleaseErrorText(err); ok {
		return text, status
	}
	if text, status, ok := fleet.ConnectionWriteText(err); ok {
		return text, status
	}
	return textReleaseFailed, http.StatusInternalServerError
}
