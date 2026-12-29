package players

// Global player-account auth for the player site. Accounts are
// platform-global (no tenant): every query runs through BootstrapQ against
// player_accounts / player_account_sessions.

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"golang.org/x/crypto/bcrypt"

	"github.com/automoto/gg-scale/internal/auditlog"
	"github.com/automoto/gg-scale/internal/cacheinvalidation"
	sqlcgen "github.com/automoto/gg-scale/internal/db/sqlc"
	"github.com/automoto/gg-scale/internal/mailer"
	"github.com/automoto/gg-scale/internal/observability"
	"github.com/automoto/gg-scale/internal/remoteaddr"
	"github.com/automoto/gg-scale/internal/turnstile"
	"github.com/automoto/gg-scale/internal/verifycode"
	"github.com/automoto/gg-scale/internal/webutil"
)

const (
	accountSessionCookieName = "ggscale_account_session"
	accountVerifyCookieName  = "ggscale_account_verify"
	accountBasePath          = "/v1/players/account"
)

var (
	errAccountVerificationDelivery = errors.New("player account: verification email delivery failed")
	errAccountVerifyResendTooSoon  = errors.New("player account: verification resend too soon")
	errNoAccountSession            = errors.New("player account: no live session")
)

func toPgUUID(u uuid.UUID) pgtype.UUID { return pgtype.UUID{Bytes: u, Valid: true} }
func fromPgUUID(p pgtype.UUID) uuid.UUID {
	return uuid.UUID(p.Bytes)
}

// accountSession is the public view of a signed-in global account.
type accountSession struct {
	AccountID   uuid.UUID
	SessionID   int64
	Email       string
	DisplayName string
	// HasPassword is false for an account that signs in only through a
	// provider.
	HasPassword bool
}

// --- page handlers ---------------------------------------------------------

func (h *Handler) accountLoginPage(w http.ResponseWriter, r *http.Request) {
	h.renderAccountLogin(w, r, http.StatusOK, "", "")
}

const signupClosedMessage = "New sign-ups are closed."

// refuseSignupWhenDisabled renders the closed message and reports true when
// signup is off.
func (h *Handler) refuseSignupWhenDisabled(w http.ResponseWriter, r *http.Request) bool {
	if !h.cfg.SignupDisabled {
		return false
	}
	h.renderAccountLogin(w, r, http.StatusForbidden, "", signupClosedMessage)
	return true
}

func (h *Handler) accountSignupPage(w http.ResponseWriter, r *http.Request) {
	if h.refuseSignupWhenDisabled(w, r) {
		return
	}
	webutil.Render(r, w, AccountSignupPage(AccountSignupView{CSRFToken: h.csrf(r), Providers: h.ssoButtons(), TurnstileSiteKey: h.turnstile.Key()}))
}

func (h *Handler) accountVerifyPage(w http.ResponseWriter, r *http.Request) {
	p, ok := h.accountVerifyCookie(r)
	if !ok {
		http.Redirect(w, r, accountBasePath+"/login", http.StatusSeeOther)
		return
	}
	webutil.Render(r, w, AccountVerifyPage(AccountVerifyView{Email: p.Email, CSRFToken: h.csrf(r)}))
}

func (h *Handler) accountHomePage(w http.ResponseWriter, r *http.Request) {
	sess, ok := h.requireAccountSession(w, r)
	if !ok {
		return
	}
	projects, err := h.listAccountLinkedProjects(r.Context(), sess.AccountID)
	if err != nil {
		webutil.InternalError(w, "account home: linked projects", err)
		return
	}
	var addrs sqlcgen.GetPlayerAccountRemoteAddrsRow
	if err := h.pool.BootstrapQ(r.Context(), func(tx pgx.Tx) error {
		var e error
		addrs, e = sqlcgen.New(tx).GetPlayerAccountRemoteAddrs(r.Context(), toPgUUID(sess.AccountID))
		return e
	}); err != nil {
		webutil.InternalError(w, "account home: remote addrs", err)
		return
	}
	methods, err := h.signInMethods(r.Context(), toPgUUID(sess.AccountID))
	if err != nil {
		webutil.InternalError(w, "account home: sign-in methods", err)
		return
	}
	totp, totpFound, err := h.getAccountTOTP(r.Context(), toPgUUID(sess.AccountID))
	if err != nil {
		webutil.InternalError(w, "account home: two-factor lookup", err)
		return
	}
	flash, flashErr := flashFromRequest(r)
	view := AccountHomeView{
		Email:            sess.Email,
		DisplayName:      sess.DisplayName,
		Projects:         projects,
		CSRFToken:        h.csrf(r),
		Flash:            flash,
		FlashError:       flashErr,
		RemoteAddrCount:  remoteAddrCount(addrs),
		HasPassword:      sess.HasPassword,
		TwoFactorEnabled: totpFound && totp.ConfirmedAt.Valid,
		SignInMethods:    methods,
	}
	webutil.Render(r, w, AccountHomePage(view))
}

// remoteAddrFormRows is the fixed row count on the account form: one input
// per slot (LAN IP, public IP, DNS, iroh).
const remoteAddrFormRows = 4

type connectionAddressSlot string

const (
	connectionSlotIPLAN    connectionAddressSlot = "ip-lan"
	connectionSlotIPPublic connectionAddressSlot = "ip-public"
	connectionSlotDNS      connectionAddressSlot = "dns"
	connectionSlotIroh     connectionAddressSlot = "iroh"
)

func (h *Handler) getAccountRemoteAddrs(ctx context.Context, accountID uuid.UUID) (sqlcgen.GetPlayerAccountRemoteAddrsRow, error) {
	var addrs sqlcgen.GetPlayerAccountRemoteAddrsRow
	err := h.pool.BootstrapQ(ctx, func(tx pgx.Tx) error {
		var qerr error
		addrs, qerr = sqlcgen.New(tx).GetPlayerAccountRemoteAddrs(ctx, toPgUUID(accountID))
		return qerr
	})
	return addrs, err
}

// errRemoteAddrSlotOccupied signals that a create/update would land on a slot
// that already holds an address; handlers turn it into a 422, not a 500.
var errRemoteAddrSlotOccupied = errors.New("players: connection address slot already set")

// mutateAccountRemoteAddrs runs a read-modify-write over the four address
// columns in a single transaction, locking the account row first so concurrent
// per-slot edits serialize instead of clobbering each other's columns.
func (h *Handler) mutateAccountRemoteAddrs(ctx context.Context, accountID uuid.UUID, mutate func(*sqlcgen.GetPlayerAccountRemoteAddrsRow) error) error {
	return h.pool.BootstrapQ(ctx, func(tx pgx.Tx) error {
		q := sqlcgen.New(tx)
		if _, err := tx.Exec(ctx, `SELECT 1 FROM player_accounts WHERE id = $1 FOR UPDATE`, toPgUUID(accountID)); err != nil {
			return err
		}
		addrs, err := q.GetPlayerAccountRemoteAddrs(ctx, toPgUUID(accountID))
		if err != nil {
			return err
		}
		if err := mutate(&addrs); err != nil {
			return err
		}
		return q.SetPlayerAccountRemoteAddrs(ctx, sqlcgen.SetPlayerAccountRemoteAddrsParams{
			ID:                 toPgUUID(accountID),
			RemoteAddrIpLan:    addrs.RemoteAddrIpLan,
			RemoteAddrIpPublic: addrs.RemoteAddrIpPublic,
			RemoteAddrDns:      addrs.RemoteAddrDns,
			RemoteAddrIroh:     addrs.RemoteAddrIroh,
		})
	})
}

func connectionAddressFromForm(form url.Values) (remoteaddr.Address, map[string]string, error) {
	t, ok := remoteaddr.ParseType(form.Get("addr_type"))
	if !ok {
		return remoteaddr.Address{}, map[string]string{"addr_type": "Pick an address type"}, fmt.Errorf("pick an address type")
	}
	raw := strings.TrimSpace(form.Get("addr_value"))
	addr, err := remoteaddr.Parse(t, raw)
	if err != nil {
		return remoteaddr.Address{}, map[string]string{"addr_value": err.Error()}, err
	}
	return addr, nil, nil
}

func parseConnectionAddressSlot(raw string) (connectionAddressSlot, bool) {
	switch connectionAddressSlot(raw) {
	case connectionSlotIPLAN, connectionSlotIPPublic, connectionSlotDNS, connectionSlotIroh:
		return connectionAddressSlot(raw), true
	default:
		return "", false
	}
}

func slotForConnectionAddress(addr remoteaddr.Address) connectionAddressSlot {
	switch addr.Type {
	case remoteaddr.TypeIP:
		if addr.Scope == remoteaddr.ScopeLAN {
			return connectionSlotIPLAN
		}
		return connectionSlotIPPublic
	case remoteaddr.TypeDNS:
		return connectionSlotDNS
	default:
		return connectionSlotIroh
	}
}

func remoteAddrSlotType(slot connectionAddressSlot) remoteaddr.Type {
	switch slot {
	case connectionSlotDNS:
		return remoteaddr.TypeDNS
	case connectionSlotIroh:
		return remoteaddr.TypeIroh
	default:
		return remoteaddr.TypeIP
	}
}

func remoteAddrSlotLabel(slot connectionAddressSlot) string {
	switch slot {
	case connectionSlotIPLAN:
		return "LAN IP address"
	case connectionSlotIPPublic:
		return "public IP address"
	case connectionSlotDNS:
		return "DNS name"
	default:
		return "Iroh endpoint ID"
	}
}

func remoteAddrSlotValue(addrs sqlcgen.GetPlayerAccountRemoteAddrsRow, slot connectionAddressSlot) *string {
	switch slot {
	case connectionSlotIPLAN:
		return addrs.RemoteAddrIpLan
	case connectionSlotIPPublic:
		return addrs.RemoteAddrIpPublic
	case connectionSlotDNS:
		return addrs.RemoteAddrDns
	default:
		return addrs.RemoteAddrIroh
	}
}

func applyRemoteAddrSlot(addrs *sqlcgen.GetPlayerAccountRemoteAddrsRow, slot connectionAddressSlot, value *string) {
	switch slot {
	case connectionSlotIPLAN:
		addrs.RemoteAddrIpLan = value
	case connectionSlotIPPublic:
		addrs.RemoteAddrIpPublic = value
	case connectionSlotDNS:
		addrs.RemoteAddrDns = value
	case connectionSlotIroh:
		addrs.RemoteAddrIroh = value
	}
}

// remoteAddrCount counts configured address slots without materializing the
// display rows (each non-nil column is exactly one connection address).
func remoteAddrCount(row sqlcgen.GetPlayerAccountRemoteAddrsRow) int {
	n := 0
	for _, v := range []*string{row.RemoteAddrIpLan, row.RemoteAddrIpPublic, row.RemoteAddrDns, row.RemoteAddrIroh} {
		if v != nil {
			n++
		}
	}
	return n
}

func connectionAddressRows(row sqlcgen.GetPlayerAccountRemoteAddrsRow) []ConnectionAddressView {
	set := remoteaddr.SetFromValues(row.RemoteAddrIpLan, row.RemoteAddrIpPublic, row.RemoteAddrDns, row.RemoteAddrIroh)
	rows := make([]ConnectionAddressView, 0, remoteAddrFormRows)
	for _, addr := range set.List() {
		slot := slotForConnectionAddress(addr)
		rows = append(rows, ConnectionAddressView{
			Slot:       string(slot),
			TypeLabel:  remoteAddrSlotLabel(slot),
			Value:      addr.Value,
			ScopeLabel: remoteAddrScopeLabel(addr),
		})
	}
	return rows
}

func (h *Handler) accountRemoteAddrListPage(w http.ResponseWriter, r *http.Request) {
	sess, ok := h.requireAccountSession(w, r)
	if !ok {
		return
	}
	addrs, err := h.getAccountRemoteAddrs(r.Context(), sess.AccountID)
	if err != nil {
		webutil.InternalError(w, "account remote-addr list", err)
		return
	}
	rows := connectionAddressRows(addrs)
	flash, flashErr := flashFromRequest(r)
	webutil.Render(r, w, ConnectionAddressesPage(ConnectionAddressesView{
		AccountEmail: sess.Email,
		CSRFToken:    h.csrf(r),
		Flash:        flash,
		FlashError:   flashErr,
		Addresses:    rows,
		CanAdd:       len(rows) < remoteAddrFormRows,
	}))
}

func (h *Handler) accountRemoteAddrNewPage(w http.ResponseWriter, r *http.Request) {
	sess, ok := h.requireAccountSession(w, r)
	if !ok {
		return
	}
	webutil.Render(r, w, ConnectionAddressFormPage(ConnectionAddressFormView{
		AccountEmail: sess.Email,
		CSRFToken:    h.csrf(r),
		TypeValue:    string(remoteaddr.TypeIP),
	}))
}

func (h *Handler) accountRemoteAddrCreate(w http.ResponseWriter, r *http.Request) {
	sess, ok := h.requireAccountSession(w, r)
	if !ok {
		return
	}
	if !webutil.ParseForm(w, r) {
		return
	}
	addr, fieldErrors, err := connectionAddressFromForm(r.Form)
	if err != nil {
		webutil.RenderStatus(r, w, http.StatusUnprocessableEntity, ConnectionAddressFormPage(ConnectionAddressFormView{
			AccountEmail: sess.Email,
			CSRFToken:    h.csrf(r),
			TypeValue:    r.Form.Get("addr_type"),
			Value:        strings.TrimSpace(r.Form.Get("addr_value")),
			Error:        "Fix the address and try again.",
			FieldErrors:  fieldErrors,
		}))
		return
	}
	slot := slotForConnectionAddress(addr)
	err = h.mutateAccountRemoteAddrs(r.Context(), sess.AccountID, func(addrs *sqlcgen.GetPlayerAccountRemoteAddrsRow) error {
		if remoteAddrSlotValue(*addrs, slot) != nil {
			return errRemoteAddrSlotOccupied
		}
		applyRemoteAddrSlot(addrs, slot, &addr.Value)
		return nil
	})
	if errors.Is(err, errRemoteAddrSlotOccupied) {
		webutil.RenderStatus(r, w, http.StatusUnprocessableEntity, ConnectionAddressFormPage(ConnectionAddressFormView{
			AccountEmail: sess.Email,
			CSRFToken:    h.csrf(r),
			TypeValue:    string(addr.Type),
			Value:        addr.Value,
			Error:        "That connection address type is already set.",
			FieldErrors:  map[string]string{"addr_type": remoteAddrSlotLabel(slot) + " is already set"},
		}))
		return
	}
	if err != nil {
		webutil.InternalError(w, "account remote-addr create", err)
		return
	}
	redirectFlash(w, r, accountBasePath+"/remote-addrs", flashAddrAdded)
}

func (h *Handler) accountRemoteAddrEditPage(w http.ResponseWriter, r *http.Request) {
	sess, ok := h.requireAccountSession(w, r)
	if !ok {
		return
	}
	slot, ok := parseConnectionAddressSlot(chi.URLParam(r, "slot"))
	if !ok {
		http.NotFound(w, r)
		return
	}
	addrs, err := h.getAccountRemoteAddrs(r.Context(), sess.AccountID)
	if err != nil {
		webutil.InternalError(w, "account remote-addr edit", err)
		return
	}
	value := remoteAddrSlotValue(addrs, slot)
	if value == nil {
		http.NotFound(w, r)
		return
	}
	webutil.Render(r, w, ConnectionAddressFormPage(ConnectionAddressFormView{
		AccountEmail: sess.Email,
		CSRFToken:    h.csrf(r),
		Slot:         string(slot),
		TypeValue:    string(remoteAddrSlotType(slot)),
		Value:        *value,
		Editing:      true,
	}))
}

func (h *Handler) accountRemoteAddrUpdateSlot(w http.ResponseWriter, r *http.Request) {
	sess, ok := h.requireAccountSession(w, r)
	if !ok {
		return
	}
	slot, ok := parseConnectionAddressSlot(chi.URLParam(r, "slot"))
	if !ok {
		http.NotFound(w, r)
		return
	}
	if !webutil.ParseForm(w, r) {
		return
	}
	addr, fieldErrors, err := connectionAddressFromForm(r.Form)
	if err != nil {
		webutil.RenderStatus(r, w, http.StatusUnprocessableEntity, ConnectionAddressFormPage(ConnectionAddressFormView{
			AccountEmail: sess.Email,
			CSRFToken:    h.csrf(r),
			Slot:         string(slot),
			TypeValue:    r.Form.Get("addr_type"),
			Value:        strings.TrimSpace(r.Form.Get("addr_value")),
			Error:        "Fix the address and try again.",
			FieldErrors:  fieldErrors,
			Editing:      true,
		}))
		return
	}
	// The edited value may resolve to a different slot (e.g. a public IP
	// corrected to a LAN IP): move it there when that slot is free rather than
	// forcing a delete-then-add.
	target := slotForConnectionAddress(addr)
	err = h.mutateAccountRemoteAddrs(r.Context(), sess.AccountID, func(addrs *sqlcgen.GetPlayerAccountRemoteAddrsRow) error {
		if target != slot && remoteAddrSlotValue(*addrs, target) != nil {
			return errRemoteAddrSlotOccupied
		}
		if target != slot {
			applyRemoteAddrSlot(addrs, slot, nil)
		}
		applyRemoteAddrSlot(addrs, target, &addr.Value)
		return nil
	})
	if errors.Is(err, errRemoteAddrSlotOccupied) {
		webutil.RenderStatus(r, w, http.StatusUnprocessableEntity, ConnectionAddressFormPage(ConnectionAddressFormView{
			AccountEmail: sess.Email,
			CSRFToken:    h.csrf(r),
			Slot:         string(slot),
			TypeValue:    r.Form.Get("addr_type"),
			Value:        strings.TrimSpace(r.Form.Get("addr_value")),
			Error:        "You already have a " + remoteAddrSlotLabel(target) + ". Edit or remove it first.",
			FieldErrors:  map[string]string{"addr_value": remoteAddrSlotLabel(target) + " is already set"},
			Editing:      true,
		}))
		return
	}
	if err != nil {
		webutil.InternalError(w, "account remote-addr update", err)
		return
	}
	redirectFlash(w, r, accountBasePath+"/remote-addrs", flashAddrUpdated)
}

// accountRemoteAddrDeletePage renders a confirmation step before deletion. The
// player site ships no JavaScript, so an in-place confirm dialog can't gate the
// POST — a dedicated GET page is the JS-less equivalent.
func (h *Handler) accountRemoteAddrDeletePage(w http.ResponseWriter, r *http.Request) {
	sess, ok := h.requireAccountSession(w, r)
	if !ok {
		return
	}
	slot, ok := parseConnectionAddressSlot(chi.URLParam(r, "slot"))
	if !ok {
		http.NotFound(w, r)
		return
	}
	addrs, err := h.getAccountRemoteAddrs(r.Context(), sess.AccountID)
	if err != nil {
		webutil.InternalError(w, "account remote-addr delete confirm", err)
		return
	}
	value := remoteAddrSlotValue(addrs, slot)
	if value == nil {
		http.NotFound(w, r)
		return
	}
	webutil.Render(r, w, ConnectionAddressDeletePage(ConnectionAddressDeleteView{
		AccountEmail: sess.Email,
		CSRFToken:    h.csrf(r),
		Slot:         string(slot),
		TypeLabel:    remoteAddrSlotLabel(slot),
		Value:        *value,
	}))
}

func (h *Handler) accountRemoteAddrDelete(w http.ResponseWriter, r *http.Request) {
	sess, ok := h.requireAccountSession(w, r)
	if !ok {
		return
	}
	slot, ok := parseConnectionAddressSlot(chi.URLParam(r, "slot"))
	if !ok {
		http.NotFound(w, r)
		return
	}
	if err := h.mutateAccountRemoteAddrs(r.Context(), sess.AccountID, func(addrs *sqlcgen.GetPlayerAccountRemoteAddrsRow) error {
		applyRemoteAddrSlot(addrs, slot, nil)
		return nil
	}); err != nil {
		webutil.InternalError(w, "account remote-addr delete", err)
		return
	}
	redirectFlash(w, r, accountBasePath+"/remote-addrs", flashAddrRemoved)
}

func remoteAddrScopeLabel(a remoteaddr.Address) string {
	switch {
	case a.Type == remoteaddr.TypeIP && a.Scope == remoteaddr.ScopeLAN:
		return "LAN only"
	case a.Type == remoteaddr.TypeIP:
		return "Public"
	case a.Scope == remoteaddr.ScopeLAN:
		return "LAN"
	}
	return ""
}

// --- mutating handlers -----------------------------------------------------

func (h *Handler) accountSignup(w http.ResponseWriter, r *http.Request) {
	if h.refuseSignupWhenDisabled(w, r) {
		return
	}
	if !webutil.ParseForm(w, r) {
		return
	}
	email := strings.ToLower(strings.TrimSpace(r.Form.Get("email")))
	password := r.Form.Get("password")
	displayName := strings.TrimSpace(r.Form.Get("display_name"))
	view := AccountSignupView{Email: email, DisplayName: displayName, CSRFToken: h.csrf(r), Providers: h.ssoButtons(), TurnstileSiteKey: h.turnstile.Key()}
	if status, msg := h.turnstile.Check(r, h.proxyTrust.ClientIP(r), turnstile.ActionPlayerSignup); status != 0 {
		view.Error = msg
		webutil.RenderStatus(r, w, status, AccountSignupPage(view))
		return
	}
	if !validEmail(email) {
		view.FieldErrors = map[string]string{"email": "Enter a valid email."}
		webutil.RenderStatus(r, w, http.StatusUnprocessableEntity, AccountSignupPage(view))
		return
	}
	if !validPlayerPassword(password) {
		view.FieldErrors = map[string]string{"password": "Password must be between 8 and 72 characters. Accented letters and emoji count as more than one."}
		webutil.RenderStatus(r, w, http.StatusUnprocessableEntity, AccountSignupPage(view))
		return
	}
	displayPtr := validDisplayName(displayName)
	if displayName != "" && displayPtr == nil {
		view.FieldErrors = map[string]string{"display_name": "Display name must be 1 to 64 printable characters."}
		webutil.RenderStatus(r, w, http.StatusUnprocessableEntity, AccountSignupPage(view))
		return
	}

	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcryptCost)
	if err != nil {
		webutil.InternalError(w, "account signup: bcrypt", err)
		return
	}
	code, err := verifycode.GenerateCode()
	if err != nil {
		webutil.InternalError(w, "account signup: code", err)
		return
	}
	salt, err := verifycode.NewSalt()
	if err != nil {
		webutil.InternalError(w, "account signup: salt", err)
		return
	}

	codeHash := verifycode.HashCode(h.verifySigningKey, salt, code)
	var accountID pgtype.UUID
	err = h.pool.BootstrapQ(r.Context(), func(tx pgx.Tx) error {
		row, qerr := sqlcgen.New(tx).CreatePlayerAccount(r.Context(), sqlcgen.CreatePlayerAccountParams{
			Email:        email,
			PasswordHash: hash,
			DisplayName:  displayPtr,
			CodeHash:     codeHash,
			CodeSalt:     salt,
			ExpiresAt:    pgtype.Timestamptz{Time: h.now().Add(verifycode.CodeTTL), Valid: true},
		})
		if qerr != nil {
			return qerr
		}
		accountID = row.ID
		return nil
	})
	if err != nil {
		if webutil.IsUniqueViolation(err) {
			// Anti-enumeration: a duplicate email must be indistinguishable from a
			// fresh signup, or the form leaks which emails have an account. Notify
			// the real owner out of band and drop the caller into the same verify
			// flow with a decoy id — every downstream code path (verify, resend)
			// treats the unknown account as a wrong code / silent no-op.
			if sendErr := h.notifyDuplicateAccountSignup(r.Context(), email); sendErr != nil {
				slog.ErrorContext(r.Context(), "player account duplicate signup notification delivery", "err", sendErr)
				accountVerificationUnavailable(w)
				return
			}
			h.setAccountVerifyCookie(w, uuid.New(), email, newAccountEpoch)
			http.Redirect(w, r, accountBasePath+"/verify", http.StatusSeeOther)
			return
		}
		webutil.InternalError(w, "account signup: insert", err)
		return
	}
	h.metrics.Signup(observability.SignupAccount)

	if sendErr := h.sendAccountVerifyEmail(r.Context(), email, verifyBodyTmpl, code); sendErr != nil {
		// No code reached the address. Keeping the row would send a retry down
		// the duplicate path, which mails the same address again.
		ctx := context.WithoutCancel(r.Context())
		if delErr := h.pool.BootstrapQ(ctx, func(tx pgx.Tx) error {
			_, e := sqlcgen.New(tx).DeleteUndeliveredPlayerAccount(ctx, sqlcgen.DeleteUndeliveredPlayerAccountParams{
				ID: accountID, ExpectedCodeHash: codeHash,
			})
			return e
		}); delErr != nil {
			sendErr = errors.Join(sendErr, fmt.Errorf("delete undelivered account: %w", delErr))
		}
		slog.ErrorContext(r.Context(), "player account signup verification delivery", "err", sendErr)
		accountVerificationUnavailable(w)
		return
	}
	h.setAccountVerifyCookie(w, fromPgUUID(accountID), email, newAccountEpoch)
	http.Redirect(w, r, accountBasePath+"/verify", http.StatusSeeOther)
}

func (h *Handler) accountLogin(w http.ResponseWriter, r *http.Request) {
	if !webutil.ParseForm(w, r) {
		return
	}
	email := strings.ToLower(strings.TrimSpace(r.Form.Get("email")))
	if status, msg := h.turnstile.Check(r, h.proxyTrust.ClientIP(r), turnstile.ActionPlayerLogin); status != 0 {
		h.renderAccountLogin(w, r, status, email, msg)
		return
	}
	password := r.Form.Get("password")
	if !validPlayerPassword(password) {
		_ = bcrypt.CompareHashAndPassword(dummyPlayerBcryptHash, []byte(password))
		h.renderAccountLoginError(w, r, email)
		return
	}

	var row sqlcgen.GetPlayerAccountByEmailRow
	err := h.pool.BootstrapQ(r.Context(), func(tx pgx.Tx) error {
		var qerr error
		row, qerr = sqlcgen.New(tx).GetPlayerAccountByEmail(r.Context(), email)
		return qerr
	})
	if errors.Is(err, pgx.ErrNoRows) {
		_ = bcrypt.CompareHashAndPassword(dummyPlayerBcryptHash, []byte(password))
		h.renderAccountLoginError(w, r, email)
		return
	}
	if err != nil {
		webutil.InternalError(w, "account login: lookup", err)
		return
	}
	if !webutil.PasswordMatches(row.PasswordHash, dummyPlayerBcryptHash, password) {
		h.renderAccountLoginError(w, r, email)
		return
	}
	if row.DisabledAt.Valid {
		h.metrics.Login(observability.SurfacePlayer, observability.LoginLocked)
		h.renderAccountLogin(w, r, http.StatusForbidden, email, "This account has been disabled.")
		return
	}
	if !row.EmailVerifiedAt.Valid {
		// Same contract as the control panel / per-project login: forward to the
		// verify screen with a fresh code. Cooldown and lockout are not
		// 500s — the verify screen surfaces the lockout on submit.
		if verr := h.startAccountVerification(r.Context(), row.ID, email, verifyBodyTmpl); verr != nil &&
			!errors.Is(verr, errVerifyAccountLocked) && !errors.Is(verr, errAccountVerifyResendTooSoon) {
			if errors.Is(verr, errAccountVerificationDelivery) {
				slog.ErrorContext(r.Context(), "player account login verification delivery", "err", verr)
				accountVerificationUnavailable(w)
				return
			}
			webutil.InternalError(w, "account login: verification email", verr)
			return
		}
		h.metrics.Login(observability.SurfacePlayer, observability.LoginUnverified)
		h.setAccountVerifyCookie(w, fromPgUUID(row.ID), email, row.SessionEpoch)
		http.Redirect(w, r, accountBasePath+"/verify", http.StatusSeeOther)
		return
	}
	h.finishAccountLogin(w, r, row.ID, email, row.SessionEpoch)
}

// renderAccountLoginError is the answer to each failed sign-in: a wrong
// password, an address with no player account, and an account with no
// password get the same text, so the text tells nothing about the address.
// A player account that a game made has no password, so the text names the
// way to set one.
func (h *Handler) renderAccountLoginError(w http.ResponseWriter, r *http.Request, email string) {
	h.metrics.Login(observability.SurfacePlayer, observability.LoginInvalid)
	h.renderAccountLogin(w, r, http.StatusUnauthorized, email,
		"Invalid email or password. If a game made your account or you have no password yet, use the forgot-password link below to set one.")
}

func (h *Handler) accountVerify(w http.ResponseWriter, r *http.Request) {
	if !webutil.ParseForm(w, r) {
		return
	}
	p, ok := h.accountVerifyCookie(r)
	if !ok {
		http.Redirect(w, r, accountBasePath+"/login", http.StatusSeeOther)
		return
	}
	code := strings.TrimSpace(r.Form.Get("code"))
	view := AccountVerifyView{Email: p.Email, CSRFToken: h.csrf(r)}
	if !verifycode.ValidFormat(code) {
		view.Error = "Enter the 8-digit code from your email."
		webutil.RenderStatus(r, w, http.StatusUnprocessableEntity, AccountVerifyPage(view))
		return
	}
	err := h.confirmAccountCode(r.Context(), toPgUUID(p.AccountID), p.SessionEpoch, code)
	switch {
	case errors.Is(err, errBadVerifyCode), errors.Is(err, errVerifyExpired):
		h.metrics.Verification(observability.VerifyInvalid)
	case errors.Is(err, errVerifyLocked), errors.Is(err, errVerifyAccountLocked):
		h.metrics.Verification(observability.VerifyThrottled)
	case err == nil:
		h.metrics.Verification(observability.VerifyOK)
	}
	switch {
	case errors.Is(err, errAlreadyVerified), errors.Is(err, errNoAccountSession):
		h.clearAccountVerifyCookie(w)
		http.Redirect(w, r, accountBasePath+"/login", http.StatusSeeOther)
		return
	case errors.Is(err, errBadVerifyCode):
		view.Error = "That code is incorrect. Try again."
		webutil.RenderStatus(r, w, http.StatusUnauthorized, AccountVerifyPage(view))
		return
	case errors.Is(err, errVerifyExpired):
		view.Error = "That code has expired. Request a new one."
		webutil.RenderStatus(r, w, http.StatusGone, AccountVerifyPage(view))
		return
	case errors.Is(err, errVerifyLocked), errors.Is(err, errVerifyAccountLocked):
		view.Error = "Too many attempts. Request a new code and try again shortly."
		webutil.RenderStatus(r, w, http.StatusTooManyRequests, AccountVerifyPage(view))
		return
	case err != nil:
		webutil.InternalError(w, "account verify", err)
		return
	}
	h.clearAccountVerifyCookie(w)
	// Finish through the shared gate so a 2FA-enabled account is still
	// challenged after email verification.
	h.finishAccountLogin(w, r, toPgUUID(p.AccountID), p.Email, p.SessionEpoch)
}

func (h *Handler) accountVerifyResend(w http.ResponseWriter, r *http.Request) {
	if !webutil.ParseForm(w, r) {
		return
	}
	p, ok := h.accountVerifyCookie(r)
	if !ok {
		http.Redirect(w, r, accountBasePath+"/login", http.StatusSeeOther)
		return
	}
	err := h.startAccountVerification(r.Context(), toPgUUID(p.AccountID), p.Email, verifyBodyTmpl)
	switch {
	case err == nil,
		errors.Is(err, errVerifyAccountLocked),
		errors.Is(err, errAccountVerifyResendTooSoon):
		http.Redirect(w, r, accountBasePath+"/verify", http.StatusSeeOther)
	case errors.Is(err, errAccountVerificationDelivery):
		slog.ErrorContext(r.Context(), "player account verification resend delivery", "err", err)
		accountVerificationUnavailable(w)
	default:
		webutil.InternalError(w, "account verify resend", err)
	}
}

func (h *Handler) accountLogout(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(accountSessionCookieName); err == nil {
		hash := sha256.Sum256([]byte(c.Value))
		// The session ends also when the browser disconnects.
		ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), webutil.SignOutTimeout)
		defer cancel()
		if err := h.pool.BootstrapQ(ctx, func(tx pgx.Tx) error {
			return sqlcgen.New(tx).RevokePlayerAccountSession(ctx, hash[:])
		}); err != nil {
			webutil.SignOutFailed(w, "account sign-out", err)
			return
		}
		h.metrics.PlayerSessionClosed()
	}
	h.clearAccountSessionCookie(w)
	http.Redirect(w, r, accountBasePath+"/login", http.StatusSeeOther)
}

// --- verification helpers (mirror players/control-panel) -----------------------

func (h *Handler) startAccountVerification(ctx context.Context, accountID pgtype.UUID, email, bodyTmpl string) error {
	code, err := verifycode.GenerateCode()
	if err != nil {
		return err
	}
	salt, err := verifycode.NewSalt()
	if err != nil {
		return err
	}
	codeHash := verifycode.HashCode(h.verifySigningKey, salt, code)
	// One transaction from the locked read to the write, so two requests
	// cannot both pass the cooldown check.
	var state sqlcgen.GetPlayerAccountVerificationStateRow
	err = h.pool.BootstrapQ(ctx, func(tx pgx.Tx) error {
		q := sqlcgen.New(tx)
		var qerr error
		state, qerr = q.GetPlayerAccountVerificationState(ctx, accountID)
		if qerr != nil {
			return qerr
		}
		if state.EmailVerificationLockedUntil.Valid && verifycode.AccountLocked(state.EmailVerificationLockedUntil.Time, h.now()) {
			return errVerifyAccountLocked
		}
		if !verifycode.CanResend(state.EmailVerificationLastSentAt.Time, h.now()) {
			return errAccountVerifyResendTooSoon
		}
		return q.SetPlayerAccountVerificationCode(ctx, sqlcgen.SetPlayerAccountVerificationCodeParams{
			ID:        accountID,
			CodeHash:  codeHash,
			CodeSalt:  salt,
			ExpiresAt: pgtype.Timestamptz{Time: h.now().Add(verifycode.CodeTTL), Valid: true},
		})
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil // decoy / unknown account: silent no-op, send no email
	}
	if err != nil {
		return err
	}
	if sendErr := h.sendAccountVerifyEmail(ctx, email, bodyTmpl, code); sendErr != nil {
		// The mail can fail because the request ended.
		restoreErr := h.restorePlayerAccountVerification(context.WithoutCancel(ctx), state, codeHash)
		if restoreErr != nil {
			return errors.Join(sendErr, fmt.Errorf("restore verification state: %w", restoreErr))
		}
		return sendErr
	}
	return nil
}

func (h *Handler) restorePlayerAccountVerification(ctx context.Context, state sqlcgen.GetPlayerAccountVerificationStateRow, expectedCodeHash []byte) error {
	return h.pool.BootstrapQ(ctx, func(tx pgx.Tx) error {
		return sqlcgen.New(tx).RestorePlayerAccountVerificationCode(ctx, sqlcgen.RestorePlayerAccountVerificationCodeParams{
			PreviousCodeHash:   state.EmailVerificationCodeHash,
			PreviousCodeSalt:   state.EmailVerificationSalt,
			PreviousExpiresAt:  state.EmailVerificationExpiresAt,
			PreviousAttempts:   state.EmailVerificationAttempts,
			PreviousLastSentAt: state.EmailVerificationLastSentAt,
			ID:                 state.ID,
			ExpectedCodeHash:   expectedCodeHash,
		})
	})
}

func (h *Handler) confirmAccountCode(ctx context.Context, accountID pgtype.UUID, epoch int32, code string) error {
	var locked, bad bool
	err := h.pool.BootstrapQ(ctx, func(tx pgx.Tx) error {
		q := sqlcgen.New(tx)
		state, err := q.GetPlayerAccountVerificationState(ctx, accountID)
		if errors.Is(err, pgx.ErrNoRows) {
			// Decoy / unknown account (anti-enumeration signup): behave exactly
			// like a wrong code.
			return errBadVerifyCode
		}
		if err != nil {
			return err
		}
		if state.SessionEpoch != epoch {
			return errNoAccountSession
		}
		if state.EmailVerifiedAt.Valid {
			return errAlreadyVerified
		}
		if state.EmailVerificationLockedUntil.Valid {
			if verifycode.AccountLocked(state.EmailVerificationLockedUntil.Time, h.now()) {
				return errVerifyAccountLocked
			}
			// The lock has ended: restart the lifetime budget, or the
			// reserve below sets the lock again on the old count.
			if cerr := q.ClearPlayerAccountVerificationLock(ctx, accountID); cerr != nil {
				return cerr
			}
		}
		if verifycode.Expired(state.EmailVerificationExpiresAt.Time, h.now()) {
			return errVerifyExpired
		}
		if len(state.EmailVerificationSalt) == 0 || len(state.EmailVerificationCodeHash) == 0 {
			return errVerifyExpired
		}
		reserved, rerr := q.ReservePlayerAccountVerifyAttempt(ctx, sqlcgen.ReservePlayerAccountVerifyAttemptParams{
			ID:          accountID,
			MaxAttempts: int32(verifycode.MaxAttempts),
		})
		if rerr != nil {
			if errors.Is(rerr, pgx.ErrNoRows) {
				return errVerifyLocked
			}
			return rerr
		}
		if verifycode.LifetimeExhausted(int(reserved.EmailVerificationLifetimeAttempts)) {
			if lerr := q.LockPlayerAccountVerification(ctx, sqlcgen.LockPlayerAccountVerificationParams{
				ID:          accountID,
				LockedUntil: pgtype.Timestamptz{Time: h.now().Add(verifycode.LockoutDuration), Valid: true},
			}); lerr != nil {
				return lerr
			}
			locked = true
			return nil
		}
		expected := verifycode.HashCode(h.verifySigningKey, state.EmailVerificationSalt, code)
		if subtle.ConstantTimeCompare(expected, state.EmailVerificationCodeHash) != 1 {
			// Commit so the reserved attempt counts.
			bad = true
			return nil
		}
		rows, merr := q.MarkPlayerAccountVerified(ctx, accountID)
		if merr != nil {
			return merr
		}
		if rows == 0 {
			// A verify in a game claimed the row after the read above.
			return errAlreadyVerified
		}
		return nil
	})
	if err != nil {
		return err
	}
	if locked {
		return errVerifyAccountLocked
	}
	if bad {
		return errBadVerifyCode
	}
	return nil
}

func (h *Handler) sendAccountVerifyEmail(ctx context.Context, email, bodyTmpl, code string) error {
	if h.mailer == nil || h.mailFrom == "" {
		return nil
	}
	if err := h.mailer.Send(ctx, mailer.Message{
		From:    h.mailFrom,
		To:      []string{email},
		Subject: verifySubject,
		Body:    fmt.Sprintf(bodyTmpl, code),
	}); err != nil {
		return fmt.Errorf("%w: %v", errAccountVerificationDelivery, err)
	}
	return nil
}

// sendAccountExistsEmail notifies the owner of an existing account that someone
// tried to sign up with their email. Paired with the decoy verify flow so the
// signup form can't be used to enumerate registered emails.
func (h *Handler) sendAccountExistsEmail(ctx context.Context, email string) error {
	if h.mailer == nil || h.mailFrom == "" {
		return nil
	}
	if err := h.mailer.Send(ctx, mailer.Message{
		From:    h.mailFrom,
		To:      []string{email},
		Subject: "GG Scale account",
		Body:    "Someone tried to sign up with this email, but an account already exists. If this was you, log in or reset your password instead.",
	}); err != nil {
		return fmt.Errorf("%w: %v", errAccountVerificationDelivery, err)
	}
	return nil
}

// notifyDuplicateAccountSignup mails a new code when nobody verified the
// account. The page of this sign-up has a decoy id and refuses each code, so
// the mail tells the owner to log in first.
func (h *Handler) notifyDuplicateAccountSignup(ctx context.Context, email string) error {
	var account sqlcgen.GetPlayerAccountByEmailRow
	if err := h.pool.BootstrapQ(ctx, func(tx pgx.Tx) error {
		var qerr error
		account, qerr = sqlcgen.New(tx).GetPlayerAccountByEmail(ctx, email)
		return qerr
	}); err != nil {
		return fmt.Errorf("lookup duplicate player account: %w", err)
	}
	if account.EmailVerifiedAt.Valid {
		return h.noticeAccountExists(ctx, account.ID, email)
	}
	err := h.startAccountVerification(ctx, account.ID, email, verifyAgainBodyTmpl)
	if errors.Is(err, errVerifyAccountLocked) || errors.Is(err, errAccountVerifyResendTooSoon) {
		return h.noticeAccountExists(ctx, account.ID, email)
	}
	return err
}

// noticeAccountExists mails the owner of an account at most once in
// verifycode.ResendCooldown. One guarded statement takes the slot, so two
// signups at the same time send one notice. A verify code that went out
// less than a cooldown ago holds the slot too. Inside the cooldown it sends
// nothing and returns nil, so the signup gets the answer of a new address.
// When the mail fails, the slot goes back, so the next signup also fails
// with 503, as the signup of a new address does while mail is down.
func (h *Handler) noticeAccountExists(ctx context.Context, accountID pgtype.UUID, email string) error {
	now := pgtype.Timestamptz{Time: h.now(), Valid: true}
	var stamped int64
	if err := h.pool.BootstrapQ(ctx, func(tx pgx.Tx) error {
		var qerr error
		stamped, qerr = sqlcgen.New(tx).StampPlayerAccountExistsNotice(ctx, sqlcgen.StampPlayerAccountExistsNoticeParams{
			ID:         accountID,
			Now:        now,
			SentBefore: pgtype.Timestamptz{Time: now.Time.Add(-verifycode.ResendCooldown), Valid: true},
		})
		return qerr
	}); err != nil {
		return fmt.Errorf("stamp account exists notice: %w", err)
	}
	if stamped == 0 {
		return nil
	}
	sendErr := h.sendAccountExistsEmail(ctx, email)
	if sendErr == nil {
		return nil
	}
	rctx := context.WithoutCancel(ctx)
	if err := h.pool.BootstrapQ(rctx, func(tx pgx.Tx) error {
		return sqlcgen.New(tx).ReleasePlayerAccountExistsNotice(rctx, sqlcgen.ReleasePlayerAccountExistsNoticeParams{
			ID:        accountID,
			StampedAt: now,
		})
	}); err != nil {
		return errors.Join(sendErr, fmt.Errorf("release account exists notice: %w", err))
	}
	return sendErr
}

func accountVerificationUnavailable(w http.ResponseWriter) {
	http.Error(w, "verification email is temporarily unavailable; try again", http.StatusServiceUnavailable)
}

// --- account sessions ------------------------------------------------------

// insertAccountSession makes the session and returns the cookie to send after
// the commit.
func (h *Handler) insertAccountSession(ctx context.Context, tx pgx.Tx, accountID pgtype.UUID, epoch int32) (*http.Cookie, error) {
	refreshToken, err := webutil.RandomHex("", 32)
	if err != nil {
		return nil, err
	}
	hash := sha256.Sum256([]byte(refreshToken))
	expires := h.now().Add(sessionTTL)
	if _, err := sqlcgen.New(tx).CreatePlayerAccountSession(ctx, sqlcgen.CreatePlayerAccountSessionParams{
		PlayerAccountID: accountID,
		RefreshHash:     hash[:],
		SessionEpoch:    epoch,
		ExpiresAt:       pgtype.Timestamptz{Time: expires, Valid: true},
	}); err != nil {
		return nil, err
	}
	return &http.Cookie{ //nolint:gosec // Secure follows the CookieSecure config; HttpOnly and SameSite are set
		Name:     accountSessionCookieName,
		Value:    refreshToken,
		Path:     "/v1/players",
		Expires:  expires,
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   h.cfg.CookieSecure,
	}, nil
}

// requireAccountSession returns false when it has written the response: the
// redirect to the sign-in page, or 500 when the database failed.
func (h *Handler) requireAccountSession(w http.ResponseWriter, r *http.Request) (accountSession, bool) {
	sess, err := h.accountSessionFromRequest(r)
	if errors.Is(err, errNoAccountSession) {
		http.Redirect(w, r, accountBasePath+"/login", http.StatusSeeOther)
		return accountSession{}, false
	}
	if err != nil {
		webutil.InternalError(w, "account session", err)
		return accountSession{}, false
	}
	return sess, true
}

// accountSessionFromRequest returns errNoAccountSession when the request has no
// live session.
func (h *Handler) accountSessionFromRequest(r *http.Request) (accountSession, error) {
	c, err := r.Cookie(accountSessionCookieName)
	if err != nil {
		return accountSession{}, errNoAccountSession
	}
	hash := sha256.Sum256([]byte(c.Value))
	var row sqlcgen.GetPlayerAccountSessionRow
	if err := h.pool.BootstrapQ(r.Context(), func(tx pgx.Tx) error {
		var qerr error
		row, qerr = sqlcgen.New(tx).GetPlayerAccountSession(r.Context(), hash[:])
		return qerr
	}); errors.Is(err, pgx.ErrNoRows) {
		return accountSession{}, errNoAccountSession
	} else if err != nil {
		return accountSession{}, err
	}
	// Reject revoked, expired, disabled, or epoch-stale sessions. The epoch
	// check is the account-level revocation lever: a password change / disable
	// bumps player_accounts.session_epoch past the session's snapshot.
	if row.RevokedAt.Valid || row.ExpiresAt.Time.Before(h.now()) || row.DisabledAt.Valid {
		return accountSession{}, errNoAccountSession
	}
	if row.SnapshotEpoch != row.AccountEpoch {
		return accountSession{}, errNoAccountSession
	}
	out := accountSession{AccountID: fromPgUUID(row.PlayerAccountID), SessionID: row.ID, Email: row.Email, HasPassword: row.HasPassword}
	if row.DisplayName != nil {
		out.DisplayName = *row.DisplayName
	}
	return out, nil
}

func (h *Handler) clearAccountSessionCookie(w http.ResponseWriter) {
	http.SetCookie(w, &http.Cookie{ //nolint:gosec // Secure follows the CookieSecure config; HttpOnly and SameSite are set
		Name:     accountSessionCookieName,
		Value:    "",
		Path:     "/v1/players",
		MaxAge:   -1,
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   h.cfg.CookieSecure,
	})
}

// listAccountLinkedProjects reads the SECURITY DEFINER helper via raw SQL
// (sqlc can't resolve the table-function's columns). Same pattern as
// project_player_tenant in issueSession.
func (h *Handler) listAccountLinkedProjects(ctx context.Context, accountID uuid.UUID) ([]LinkedProject, error) {
	var out []LinkedProject
	err := h.pool.BootstrapQ(ctx, func(tx pgx.Tx) error {
		rows, qerr := tx.Query(ctx,
			`SELECT player_id, tenant_id, project_id, project_name, external_id, delete_requested_at, delete_requested_by_admin
			 FROM player_account_linked_projects($1)`, toPgUUID(accountID))
		if qerr != nil {
			return qerr
		}
		defer rows.Close()
		for rows.Next() {
			var lp LinkedProject
			var requestedAt pgtype.Timestamptz
			if scanErr := rows.Scan(&lp.PlayerID, &lp.TenantID, &lp.ProjectID, &lp.ProjectName, &lp.ExternalID, &requestedAt, &lp.DeleteRequestedByAdmin); scanErr != nil {
				return scanErr
			}
			if requestedAt.Valid {
				lp.DeleteRequestedAt = requestedAt.Time
				lp.ScheduledPurgeAt = requestedAt.Time.Add(h.deleteGrace())
			}
			out = append(out, lp)
		}
		return rows.Err()
	})
	return out, err
}

// defaultDeleteGracePeriod backs Config.DeleteGracePeriod when unset, keeping
// test fixtures and sparse deployments on the documented 30-day window.
const defaultDeleteGracePeriod = 720 * time.Hour

func (h *Handler) deleteGrace() time.Duration {
	if h.cfg.DeleteGracePeriod > 0 {
		return h.cfg.DeleteGracePeriod
	}
	return defaultDeleteGracePeriod
}

// purgeTimeLabel shows when a deletion runs. A date alone misleads when the
// grace period is shorter than a day; UTC keeps the time unambiguous.
func purgeTimeLabel(t time.Time) string {
	return t.UTC().Format("2006-01-02 15:04") + " UTC"
}

// graceLabel renders the grace period on the confirmation page without
// truncation: whole days when even, whole hours otherwise, and the exact
// duration for anything finer — the destructive-action warning must match
// the configured behavior.
func graceLabel(d time.Duration) string {
	const day = 24 * time.Hour
	if d%day == 0 {
		return pluralUnit(int64(d/day), "day")
	}
	if d%time.Hour == 0 {
		return pluralUnit(int64(d/time.Hour), "hour")
	}
	return d.String()
}

func pluralUnit(n int64, unit string) string {
	if n == 1 {
		return "1 " + unit
	}
	return strconv.FormatInt(n, 10) + " " + unit + "s"
}

// --- project unlink ----------------------------------------------------------

// linkedProjectForRequest resolves the {playerID} path param against the
// session account's linked projects. Ownership check and lookup in one step:
// a player id outside the account's links reads as not found. A database
// failure is returned separately so callers answer 500, not 404.
func (h *Handler) linkedProjectForRequest(r *http.Request, accountID uuid.UUID) (LinkedProject, bool, error) {
	playerID, err := strconv.ParseInt(chi.URLParam(r, "playerID"), 10, 64)
	if err != nil || playerID <= 0 {
		return LinkedProject{}, false, nil
	}
	projects, err := h.listAccountLinkedProjects(r.Context(), accountID)
	if err != nil {
		return LinkedProject{}, false, err
	}
	for _, lp := range projects {
		if lp.PlayerID == playerID {
			return lp, true, nil
		}
	}
	return LinkedProject{}, false, nil
}

// accountProjectUnlinkPage renders the confirmation step. The player site
// ships no JavaScript, so the confirm is a dedicated GET page (same pattern
// as the connection-address delete).
func (h *Handler) accountProjectUnlinkPage(w http.ResponseWriter, r *http.Request) {
	sess, ok := h.requireAccountSession(w, r)
	if !ok {
		return
	}
	lp, found, err := h.linkedProjectForRequest(r, sess.AccountID)
	if err != nil {
		webutil.InternalError(w, "account unlink: linked projects", err)
		return
	}
	if !found {
		http.NotFound(w, r)
		return
	}
	if !lp.DeleteRequestedAt.IsZero() {
		h.redirectUnlinkBlockedByDelete(w, r, lp)
		return
	}
	webutil.Render(r, w, UnlinkProjectPage(UnlinkProjectView{
		AccountEmail: sess.Email,
		CSRFToken:    h.csrf(r),
		PlayerID:     lp.PlayerID,
		ProjectName:  lp.ProjectName,
	}))
}

// redirectUnlinkBlockedByDelete refuses an unlink while a deletion is
// pending: severing the account link would remove the portal's only
// cancellation path while the purge stays scheduled. The update query carries
// the same guard, so a stale form races safely too.
func (h *Handler) redirectUnlinkBlockedByDelete(w http.ResponseWriter, r *http.Request, lp LinkedProject) {
	redirectFlash(w, r, accountBasePath+"/", flashUnlinkBlocked)
}

func (h *Handler) accountProjectUnlink(w http.ResponseWriter, r *http.Request) {
	sess, ok := h.requireAccountSession(w, r)
	if !ok {
		return
	}
	lp, found, err := h.linkedProjectForRequest(r, sess.AccountID)
	if err != nil {
		webutil.InternalError(w, "account unlink: linked projects", err)
		return
	}
	if !found {
		http.NotFound(w, r)
		return
	}
	if !lp.DeleteRequestedAt.IsZero() {
		h.redirectUnlinkBlockedByDelete(w, r, lp)
		return
	}
	err = h.unlinkProjectPlayer(r.Context(), sess.AccountID, lp)
	if errors.Is(err, errUnlinkBanned) {
		redirectFlash(w, r, accountBasePath+"/", flashUnlinkBanned)
		return
	}
	if err != nil {
		webutil.InternalError(w, "account unlink", err)
		return
	}
	redirectFlash(w, r, accountBasePath+"/", flashProjectUnlinked)
}

// --- project data deletion ---------------------------------------------------

// accountProjectDeletePage renders the delete confirmation step (no-JS
// pattern, same as the unlink confirm). A pending request renders the same
// page in its "already scheduled" state.
func (h *Handler) accountProjectDeletePage(w http.ResponseWriter, r *http.Request) {
	sess, ok := h.requireAccountSession(w, r)
	if !ok {
		return
	}
	lp, found, err := h.linkedProjectForRequest(r, sess.AccountID)
	if err != nil {
		webutil.InternalError(w, "account delete: linked projects", err)
		return
	}
	if !found {
		http.NotFound(w, r)
		return
	}
	webutil.Render(r, w, DeleteProjectDataPage(DeleteProjectDataView{
		AccountEmail:     sess.Email,
		CSRFToken:        h.csrf(r),
		PlayerID:         lp.PlayerID,
		ProjectName:      lp.ProjectName,
		GraceLabel:       graceLabel(h.deleteGrace()),
		ScheduledPurgeAt: lp.ScheduledPurgeAt,
	}))
}

func (h *Handler) accountProjectDelete(w http.ResponseWriter, r *http.Request) {
	sess, ok := h.requireAccountSession(w, r)
	if !ok {
		return
	}
	lp, found, err := h.linkedProjectForRequest(r, sess.AccountID)
	if err != nil {
		webutil.InternalError(w, "account delete: linked projects", err)
		return
	}
	if !found {
		http.NotFound(w, r)
		return
	}
	if err := h.requestProjectPlayerDelete(r.Context(), sess.AccountID, lp); err != nil {
		webutil.InternalError(w, "account delete", err)
		return
	}
	redirectFlash(w, r, accountBasePath+"/", flashDeleteScheduled)
}

func (h *Handler) accountProjectDeleteCancel(w http.ResponseWriter, r *http.Request) {
	sess, ok := h.requireAccountSession(w, r)
	if !ok {
		return
	}
	lp, found, err := h.linkedProjectForRequest(r, sess.AccountID)
	if err != nil {
		webutil.InternalError(w, "account delete cancel: linked projects", err)
		return
	}
	if !found {
		http.NotFound(w, r)
		return
	}
	cancelled, err := h.cancelProjectPlayerDelete(r.Context(), sess.AccountID, lp)
	if err != nil {
		webutil.InternalError(w, "account delete cancel", err)
		return
	}
	code := flashDeleteCancelled
	switch {
	case lp.DeleteRequestedByAdmin:
		code = flashDeleteByTeam
	case !cancelled:
		// The purge won the race, or the request was already cancelled.
		code = flashDeleteNone
	}
	redirectFlash(w, r, accountBasePath+"/", code)
}

// requestProjectPlayerDelete disables the player, stamps the delete request,
// and revokes live game sessions in one transaction under the project's
// tenant scope. An already-pending request (0 rows) is a benign double
// submit, also when another surface won the race.
func (h *Handler) requestProjectPlayerDelete(ctx context.Context, accountID uuid.UUID, lp LinkedProject) error {
	err := h.pool.BootstrapQ(ctx, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "SELECT set_config('app.tenant_id', $1, true)", strconv.FormatInt(lp.TenantID, 10)); err != nil {
			return err
		}
		q := sqlcgen.New(tx)
		ts, err := q.RequestPlayerDeleteByAccount(ctx, sqlcgen.RequestPlayerDeleteByAccountParams{
			ID:              lp.PlayerID,
			PlayerAccountID: toPgUUID(accountID),
		})
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if err := q.KeepBlockedIdentities(ctx, []int64{lp.PlayerID}); err != nil {
			return err
		}
		if err := cacheinvalidation.NotifySessionEpochs(ctx, tx, lp.PlayerID); err != nil {
			return err
		}
		if _, err = q.RevokeActivePlayerSessions(ctx, sqlcgen.RevokeActivePlayerSessionsParams{
			ProjectID: lp.ProjectID,
			PlayerID:  lp.PlayerID,
		}); err != nil {
			return err
		}
		return auditlog.Write(ctx, tx, lp.PlayerID, "account.player.delete_request", "",
			map[string]any{"scheduled_purge_at": ts.Time.Add(h.deleteGrace())})
	})
	if err != nil {
		return err
	}
	h.epochCache.Invalidate(lp.PlayerID)
	return nil
}

// cancelProjectPlayerDelete clears a pending delete request under the
// project's tenant scope; false means there was nothing to cancel.
func (h *Handler) cancelProjectPlayerDelete(ctx context.Context, accountID uuid.UUID, lp LinkedProject) (bool, error) {
	var cancelled bool
	err := h.pool.BootstrapQ(ctx, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "SELECT set_config('app.tenant_id', $1, true)", strconv.FormatInt(lp.TenantID, 10)); err != nil {
			return err
		}
		q := sqlcgen.New(tx)
		n, err := q.CancelPlayerDeleteByAccount(ctx, sqlcgen.CancelPlayerDeleteByAccountParams{
			ID:              lp.PlayerID,
			PlayerAccountID: toPgUUID(accountID),
		})
		if err != nil || n == 0 {
			return err
		}
		cancelled = true
		return auditlog.Write(ctx, tx, lp.PlayerID, "account.player.delete_cancel", "", nil)
	})
	return cancelled, err
}

var errUnlinkBanned = errors.New("players: the player is banned")

// unlinkProjectPlayer marks the link inactive and revokes the player's live
// game sessions in one transaction under the project's tenant scope. The
// account guard inside UnlinkPlayerFromAccount makes a lost race (admin
// re-linked meanwhile, or a double submit) a no-op rather than an error.
//
// A ban is for the account, and it can find the player only through this
// link. So the link stays while the ban stands.
func (h *Handler) unlinkProjectPlayer(ctx context.Context, accountID uuid.UUID, lp LinkedProject) error {
	err := h.pool.BootstrapQ(ctx, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "SELECT set_config('app.tenant_id', $1, true)", strconv.FormatInt(lp.TenantID, 10)); err != nil {
			return err
		}
		q := sqlcgen.New(tx)
		// A ban takes the same lock, so it is before the check or after the
		// unlink.
		if err := q.LockPlayerAccount(ctx, toPgUUID(accountID)); err != nil {
			return err
		}
		_, err := q.IsPlayerBannedByTenant(ctx, lp.PlayerID)
		if err == nil {
			return errUnlinkBanned
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		n, err := q.UnlinkPlayerFromAccount(ctx, sqlcgen.UnlinkPlayerFromAccountParams{
			ID:              lp.PlayerID,
			PlayerAccountID: toPgUUID(accountID),
		})
		if err != nil || n == 0 {
			return err
		}
		if err := cacheinvalidation.NotifySessionEpochs(ctx, tx, lp.PlayerID); err != nil {
			return err
		}
		_, err = q.RevokeActivePlayerSessions(ctx, sqlcgen.RevokeActivePlayerSessionsParams{
			ProjectID: lp.ProjectID,
			PlayerID:  lp.PlayerID,
		})
		return err
	})
	if err != nil {
		return err
	}
	h.epochCache.Invalidate(lp.PlayerID)
	return nil
}

// --- verify-pending cookie (account variant) -------------------------------

// newAccountEpoch is the session epoch of a new row. The cookie of a sign-up
// for a known address has it too, so the two cookies look the same.
const newAccountEpoch = 0

type accountVerifyPayload struct {
	AccountID uuid.UUID
	Email     string
	ExpiresAt int64
	// SessionEpoch is the epoch that the password step read. After a password
	// reset it is old, and the code gives no session.
	SessionEpoch int32
}

func (h *Handler) setAccountVerifyCookie(w http.ResponseWriter, accountID uuid.UUID, email string, epoch int32) {
	expiresAt := h.now().Add(playerVerifyTTL).Unix()
	val := encodeVerifyCookie(verifyCookiePayload{
		AccountID:    accountID.String(),
		ExpiresAt:    expiresAt,
		Email:        email,
		SessionEpoch: epoch,
	}, h.verifySigningKey)
	http.SetCookie(w, &http.Cookie{ //nolint:gosec // Secure follows the CookieSecure config; HttpOnly and SameSite are set
		Name:     accountVerifyCookieName,
		Value:    val,
		Path:     accountBasePath,
		MaxAge:   int(playerVerifyTTL.Seconds()),
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   h.cfg.CookieSecure,
	})
}

func (h *Handler) clearAccountVerifyCookie(w http.ResponseWriter) {
	http.SetCookie(w, &http.Cookie{ //nolint:gosec // Secure follows the CookieSecure config; HttpOnly and SameSite are set
		Name:     accountVerifyCookieName,
		Value:    "",
		Path:     accountBasePath,
		MaxAge:   -1,
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   h.cfg.CookieSecure,
	})
}

func (h *Handler) accountVerifyCookie(r *http.Request) (accountVerifyPayload, bool) {
	c, err := r.Cookie(accountVerifyCookieName)
	if err != nil {
		return accountVerifyPayload{}, false
	}
	p, ok := decodeVerifyCookie(c.Value, h.verifySigningKey)
	if !ok {
		return accountVerifyPayload{}, false
	}
	if p.ExpiresAt > 0 && h.now().Unix() > p.ExpiresAt {
		return accountVerifyPayload{}, false
	}
	id, err := uuid.Parse(p.AccountID)
	if err != nil {
		return accountVerifyPayload{}, false
	}
	return accountVerifyPayload{AccountID: id, Email: p.Email, ExpiresAt: p.ExpiresAt, SessionEpoch: p.SessionEpoch}, true
}
