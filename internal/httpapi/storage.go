package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humachi"
	"github.com/jackc/pgx/v5"

	"github.com/automoto/gg-scale/internal/db"
	sqlcgen "github.com/automoto/gg-scale/internal/db/sqlc"
	"github.com/automoto/gg-scale/internal/playerauth"
	"github.com/automoto/gg-scale/internal/quota"
	"github.com/automoto/gg-scale/internal/storagelimit"
)

const storageListMaxLimit = 100

// storageLimit returns the platform default value-size cap from config, or the
// compiled fallback when config is unset. Oversize writes → 413.
func storageLimit(d Deps) int64 {
	if d.StorageMaxValueBytes > 0 {
		return d.StorageMaxValueBytes
	}
	return storagelimit.DefaultMaxValueBytes
}

// storageCeiling is the highest value size that any tenant can have.
func storageCeiling(d Deps) int64 {
	return storagelimit.Ceiling(d.StorageValueCeilingBytes, storageLimit(d))
}

// limitStorageBody is an operation middleware that stops the request body at
// the value-size cap of the tenant and project (413). It runs before the body
// is read, so a tenant with a small cap cannot make the server hold a body of
// the ceiling size. It also refuses an unknown content type (415): the save
// routes skip the body validation that does it for other routes.
func limitStorageBody(api huma.API, d Deps) func(huma.Context, func(huma.Context)) {
	return func(ctx huma.Context, next func(huma.Context)) {
		var probe any
		if err := api.Unmarshal(ctx.Header("Content-Type"), []byte("null"), &probe); err != nil {
			_ = huma.WriteErr(api, ctx, http.StatusUnsupportedMediaType, "content type must be application/json")
			return
		}
		projectID, _ := db.ProjectFromContext(ctx.Context())
		limit, err := resolveStorageLimit(ctx.Context(), d, projectID)
		if err != nil {
			err = serverError(ctx.Context(), "storage put: resolve limit", err)
			_ = huma.WriteErr(api, ctx, http.StatusInternalServerError, err.Error())
			return
		}
		r, w := humachi.Unwrap(ctx)
		r.Body = http.MaxBytesReader(w, r.Body, limit)
		next(ctx)
	}
}

type storageObjectResponse struct {
	Key       string          `json:"key" example:"save-slot-1"`
	Value     json.RawMessage `json:"value" example:"{\"level\":3,\"hp\":100}"`
	Version   int64           `json:"version" example:"7" doc:"Changes on each write. Send it back in If-Match. Do not calculate with it: a new save does not start at 1."`
	UpdatedAt string          `json:"updated_at" example:"2026-01-02T15:04:05Z"`
}

type storageObjectOutput struct {
	Body storageObjectResponse
}

type storageObjectListItemResponse struct {
	Key       string `json:"key" example:"save-slot-1"`
	Version   int64  `json:"version" example:"7" doc:"Changes on each write. Send it back in If-Match. Do not calculate with it: a new save does not start at 1."`
	UpdatedAt string `json:"updated_at" example:"2026-01-02T15:04:05Z"`
	SizeBytes int64  `json:"size_bytes" example:"512"`
}

// storageValue is the raw body of a save. jsonFormat only copies it, because
// decoding can take 40 times the memory of the body.
type storageValue []byte

// Resolve refuses a body that is not valid JSON text. The framework calls it
// before the handler.
func (v *storageValue) Resolve(huma.Context) []error {
	if !validText(*v) {
		return []error{huma.Error400BadRequest(errBodyText.Error())}
	}
	if !json.Valid(*v) {
		return []error{huma.Error400BadRequest(errBodyDecode.Error())}
	}
	return nil
}

// storedSize is the size of the value when each number has all its digits, as
// Postgres stores it: 1e308 takes 309 bytes. Without this check, a small body
// could use a large part of the tenant quota. The value must be valid JSON.
func (v storageValue) storedSize() int64 {
	size := int64(len(v))
	inString := false
	for i := 0; i < len(v); i++ {
		c := v[i]
		if inString && c == '\\' {
			i++
			continue
		}
		if c == '"' {
			inString = !inString
			continue
		}
		if inString || (c != '-' && (c < '0' || c > '9')) {
			continue
		}
		end := i + 1
		for end < len(v) && strings.IndexByte("0123456789+-.eE", v[end]) >= 0 {
			end++
		}
		number := v[i:end]
		i = end - 1
		if !bytes.ContainsAny(number, "eE") {
			continue
		}
		digits, ok := storedNumberSize(string(number))
		if !ok {
			return math.MaxInt64
		}
		size += digits - int64(len(number))
	}
	return size
}

// storedNumberSize is the length of a JSON number that has an exponent, after
// Postgres writes it without one: 1.5e3 is 1500 and 2.50e-3 is 0.00250. ok is
// false for an exponent that is far too large for Postgres.
func storedNumberSize(number string) (size int64, ok bool) {
	unsigned := strings.TrimPrefix(number, "-")
	mantissa, exponentText, _ := strings.Cut(strings.ToLower(unsigned), "e")
	exponent, err := strconv.ParseInt(exponentText, 10, 32)
	if err != nil {
		return 0, false
	}
	whole, fraction, _ := strings.Cut(mantissa, ".")
	digits := whole + fraction
	significant := strings.TrimLeft(digits, "0")
	if significant != "" {
		leadingZeros := len(digits) - len(significant)
		// At least one digit is before the point: 0.5.
		size = max(1, int64(len(whole)-leadingZeros)+exponent)
		size += int64(len(number) - len(unsigned))
	} else {
		// Zero has one digit and no sign.
		size = 1
	}
	if decimals := int64(len(fraction)) - exponent; decimals > 0 {
		size += 1 + decimals
	}
	return size, true
}

type storagePutInput struct {
	Key     string `path:"key" example:"save-slot-1"`
	IfMatch string `header:"If-Match" example:"7"`
	Body    storageValue
}

// storageKeyMaxChars bounds an object key. The column is unbounded text, and
// the key is caller-supplied, so without a limit one object can carry an
// arbitrarily large key through every index that covers it.
const storageKeyMaxChars = 256

// checkStorageKey rejects keys PostgreSQL cannot store or that are unbounded.
// A NUL byte raises SQLSTATE 22021, which has no mapped wire error and would
// surface as a 500, so the key is screened before it reaches a query. Invalid
// UTF-8 is checked separately because validPrintableName ranges over runes and
// would silently see U+FFFD.
func checkStorageKey(key string) error {
	if key == "" {
		return huma.Error400BadRequest("key required")
	}
	if !utf8.ValidString(key) || !validPrintableName(key, storageKeyMaxChars) {
		return huma.Error400BadRequest(fmt.Sprintf("key must be 1-%d printable characters", storageKeyMaxChars))
	}
	return nil
}

type storageKeyInput struct {
	Key string `path:"key" example:"save-slot-1"`
}

type storageListInput struct {
	KeyPrefix string `query:"key_prefix" example:"save-"`
	Limit     string `query:"limit" example:"50"`
	Cursor    string `query:"cursor" example:"104"`
}

type storageListResult struct {
	Items      []storageObjectListItemResponse `json:"items"`
	NextCursor string                          `json:"next_cursor" example:"104"`
}

type storageListOutput struct {
	Body storageListResult
}

func registerStorageRoutes(api huma.API, d Deps) {
	huma.Register(api, huma.Operation{
		OperationID: "listStorageObjects",
		Method:      http.MethodGet,
		Path:        "/v1/storage/objects",
		Summary:     "List the caller's storage objects",
		Tags:        []string{"Cloud Saves"},
		Security:    playerSecurity,
	}, storageList(d))

	huma.Register(api, huma.Operation{
		OperationID:      "putStorageObject",
		Method:           http.MethodPut,
		Path:             "/v1/storage/objects/{key}",
		Summary:          "Create or replace a storage object",
		Tags:             []string{"Cloud Saves"},
		Security:         playerSecurity,
		MaxBodyBytes:     storageCeiling(d),
		Middlewares:      huma.Middlewares{limitStorageBody(api, d)},
		SkipValidateBody: true,
		// The body is an arbitrary JSON value, so huma would emit an empty
		// schema and the docs would render a null request sample. Set the
		// schema by hand; huma keeps a preset request-body schema as is.
		RequestBody: &huma.RequestBody{
			Required: true,
			Content: map[string]*huma.MediaType{"application/json": {Schema: &huma.Schema{
				Description: "Any JSON value to store: object, array, string, number, boolean, or null.",
				Examples:    []any{map[string]any{"level": 3, "hp": 100}},
			}}},
		},
	}, storagePut(d))

	huma.Register(api, huma.Operation{
		OperationID: "getStorageObject",
		Method:      http.MethodGet,
		Path:        "/v1/storage/objects/{key}",
		Summary:     "Get a storage object",
		Tags:        []string{"Cloud Saves"},
		Security:    playerSecurity,
	}, storageGet(d))

	huma.Register(api, huma.Operation{
		OperationID:   "deleteStorageObject",
		Method:        http.MethodDelete,
		Path:          "/v1/storage/objects/{key}",
		Summary:       "Delete a storage object",
		Tags:          []string{"Cloud Saves"},
		Security:      playerSecurity,
		DefaultStatus: http.StatusNoContent,
	}, storageDelete(d))
}

func storagePut(d Deps) func(context.Context, *storagePutInput) (*storageObjectOutput, error) {
	return func(ctx context.Context, in *storagePutInput) (*storageObjectOutput, error) {
		projectID, ok := db.ProjectFromContext(ctx)
		if !ok {
			return nil, huma.Error400BadRequest("no project")
		}
		ownerID, ok := playerauth.IDFromContext(ctx)
		if !ok {
			return nil, huma.Error401Unauthorized("no player")
		}
		return putStorageForOwner(ctx, d, projectID, ownerID, in)
	}
}

// putStorageForOwner validates and writes one storage object for an explicit
// (project, owner) pair, mapping every failure to its wire error. Shared by the
// player-session PUT and the server-tier PUT, which resolve the owner
// differently but must behave identically from here on. The route limits the
// size of the body (limitStorageBody).
func putStorageForOwner(ctx context.Context, d Deps, projectID, ownerID int64, in *storagePutInput) (*storageObjectOutput, error) {
	if err := checkStorageKey(in.Key); err != nil {
		return nil, err
	}

	limit, err := resolveStorageLimit(ctx, d, projectID)
	if err != nil {
		return nil, serverError(ctx, "storage put: resolve limit", err)
	}
	if in.Body.storedSize() > limit {
		return nil, huma.Error413RequestEntityTooLarge(
			fmt.Sprintf("value is too large: limit is %d bytes, and a number counts with all its digits", limit))
	}

	version, updatedAt, err := putStorageObject(ctx, d, projectID, ownerID, in)
	var qe *quota.ErrQuotaExceeded
	switch {
	case errors.Is(err, errIfMatchInvalid):
		return nil, huma.Error400BadRequest("If-Match must be an integer version")
	case errors.Is(err, pgx.ErrNoRows):
		return nil, huma.Error412PreconditionFailed("version mismatch")
	case errors.As(err, &qe):
		d.Metrics.QuotaRejection(qe.Axis)
		return nil, huma.Error403Forbidden(fmt.Sprintf("storage quota exceeded: tenant storage limit is %d bytes, keys included", qe.Limit))
	case err != nil:
		return nil, serverError(ctx, "storage put: tx", err)
	}

	return &storageObjectOutput{Body: storageObjectResponse{
		Key: in.Key, Value: json.RawMessage(in.Body), Version: version,
		UpdatedAt: updatedAt.UTC().Format(time.RFC3339),
	}}, nil
}

// resolveStorageLimit returns the effective value-size cap: the platform
// default, unless a tenant/project override is configured.
func resolveStorageLimit(ctx context.Context, d Deps, projectID int64) (int64, error) {
	limit := storageLimit(d)
	if d.StorageLimits == nil {
		return limit, nil
	}
	tenantID, _ := db.TenantFromContext(ctx)
	return d.StorageLimits.Resolve(ctx, tenantID, projectID, limit)
}

// putStorageObject upserts the object in a transaction, honoring an optional
// If-Match version precondition, and returns the new version and timestamp. It
// enforces the tenant storage quota before writing and adjusts the tenant's
// byte counter in the same tx so the counter cannot drift from the object rows.
func putStorageObject(ctx context.Context, d Deps, projectID, ownerID int64, in *storagePutInput) (int64, time.Time, error) {
	var (
		version   int64
		updatedAt time.Time
	)
	err := d.tenantTx(ctx, func(tx pgx.Tx) error {
		q := sqlcgen.New(tx)
		if lerr := q.LockStorageObjectForWrite(ctx, sqlcgen.LockStorageObjectForWriteParams{
			ProjectID: projectID, OwnerUserID: ownerID, Key: in.Key,
		}); lerr != nil {
			return fmt.Errorf("storage write lock: %w", lerr)
		}
		delta, qerr := storageWriteDelta(ctx, q, projectID, ownerID, in.Key, in.Body)
		if qerr != nil {
			return qerr
		}
		if in.IfMatch == "" {
			row, err := q.PutStorageObject(ctx, sqlcgen.PutStorageObjectParams{
				ProjectID: projectID, OwnerUserID: ownerID, Key: in.Key, Value: in.Body,
			})
			if err != nil {
				return err
			}
			version, updatedAt = row.Version, row.UpdatedAt.Time
		} else {
			expected, perr := strconv.ParseInt(in.IfMatch, 10, 64)
			if perr != nil {
				return errIfMatchInvalid
			}
			row, err := q.PutStorageObjectIfMatch(ctx, sqlcgen.PutStorageObjectIfMatchParams{
				ProjectID: projectID, OwnerUserID: ownerID, Key: in.Key,
				Version: expected, Value: in.Body,
			})
			if err != nil {
				return err
			}
			version, updatedAt = row.Version, row.UpdatedAt.Time
		}
		return q.ApplyTenantStorageDelta(ctx, delta)
	})
	return version, updatedAt, err
}

// storageWriteDelta returns the byte delta a pending write will apply to the
// tenant storage counter (new size − old size, and the key of a new object). When the tenant enforces
// quotas it also rejects a growing write that would exceed the class limit;
// reads, deletes, and shrinking overwrites (delta<=0) always pass. The
// per-value max_value_bytes cap in limitStorageBody is orthogonal (abuse guard).
func storageWriteDelta(ctx context.Context, q *sqlcgen.Queries, projectID, ownerID int64, key string, value []byte) (sqlcgen.ApplyTenantStorageDeltaParams, error) {
	var delta sqlcgen.ApplyTenantStorageDeltaParams
	// Locked: concurrent storage writes must serialize tenant-wide so the
	// usage check and the applied delta stay exact.
	qc, err := q.GetTenantQuotaContextLocked(ctx)
	if err != nil {
		return delta, fmt.Errorf("tenant quota context: %w", err)
	}
	u, err := q.StorageUsageForWrite(ctx, sqlcgen.StorageUsageForWriteParams{
		ProjectID: projectID, OwnerUserID: ownerID, Key: key, NewValue: value,
	})
	if err != nil {
		return delta, fmt.Errorf("storage usage for write: %w", err)
	}
	if !u.KeysCounted {
		if u.TotalBytes, err = q.CountStoredKeys(ctx); err != nil {
			return delta, fmt.Errorf("count stored keys: %w", err)
		}
	}
	delta.ValueDelta = u.NewBytes - u.OldBytes
	// A stored value has at least one byte.
	if u.OldBytes == 0 {
		delta.KeyDelta = int64(len(key))
	}
	if qc.EnforceQuotas {
		limits, err := quota.ResolveSnapshot(int(qc.Tier), qc.Overrides)
		if err != nil {
			return delta, err
		}
		if err := limits.CheckStorage(u.TotalBytes, delta.ValueDelta+delta.KeyDelta); err != nil {
			return delta, err
		}
	}
	return delta, nil
}

func storageGet(d Deps) func(context.Context, *storageKeyInput) (*storageObjectOutput, error) {
	return func(ctx context.Context, in *storageKeyInput) (*storageObjectOutput, error) {
		projectID, projectOK := db.ProjectFromContext(ctx)
		if !projectOK {
			return nil, huma.Error400BadRequest("project pin required")
		}
		ownerID, ok := playerauth.IDFromContext(ctx)
		if !ok {
			return nil, huma.Error401Unauthorized("no player")
		}
		return getStorageForOwner(ctx, d, projectID, ownerID, in.Key)
	}
}

// getStorageForOwner reads one storage object for an explicit (project, owner)
// pair. Shared by the player-session GET and the server-tier GET.
func getStorageForOwner(ctx context.Context, d Deps, projectID, ownerID int64, key string) (*storageObjectOutput, error) {
	if err := checkStorageKey(key); err != nil {
		return nil, err
	}
	var resp storageObjectResponse
	err := d.ReadPool.Q(ctx, func(tx pgx.Tx) error {
		row, qerr := sqlcgen.New(tx).GetStorageObject(ctx, sqlcgen.GetStorageObjectParams{
			ProjectID: projectID, OwnerUserID: ownerID, Key: key,
		})
		if qerr != nil {
			return qerr
		}
		resp = storageObjectResponse{
			Key: key, Value: row.Value, Version: row.Version,
			UpdatedAt: row.UpdatedAt.Time.UTC().Format(time.RFC3339),
		}
		return nil
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, huma.Error404NotFound("not found")
	}
	if err != nil {
		return nil, serverError(ctx, "storage get: tx", err)
	}
	return &storageObjectOutput{Body: resp}, nil
}

func storageDelete(d Deps) func(context.Context, *storageKeyInput) (*struct{}, error) {
	return func(ctx context.Context, in *storageKeyInput) (*struct{}, error) {
		projectID, projectOK := db.ProjectFromContext(ctx)
		if !projectOK {
			return nil, huma.Error400BadRequest("project pin required")
		}
		ownerID, ok := playerauth.IDFromContext(ctx)
		if !ok {
			return nil, huma.Error401Unauthorized("no player")
		}
		if err := checkStorageKey(in.Key); err != nil {
			return nil, err
		}

		err := d.tenantTx(ctx, func(tx pgx.Tx) error {
			q := sqlcgen.New(tx)
			if lerr := q.LockStorageObjectForWrite(ctx, sqlcgen.LockStorageObjectForWriteParams{
				ProjectID: projectID, OwnerUserID: ownerID, Key: in.Key,
			}); lerr != nil {
				return fmt.Errorf("storage write lock: %w", lerr)
			}
			if lerr := q.LockTenantForCounters(ctx); lerr != nil {
				return fmt.Errorf("tenant counter lock: %w", lerr)
			}
			freed, derr := q.DeleteStorageObject(ctx, sqlcgen.DeleteStorageObjectParams{
				ProjectID: projectID, OwnerUserID: ownerID, Key: in.Key,
			})
			if errors.Is(derr, pgx.ErrNoRows) {
				return nil // already absent; delete is idempotent
			}
			if derr != nil {
				return derr
			}
			return q.ApplyTenantStorageDelta(ctx, sqlcgen.ApplyTenantStorageDeltaParams{
				ValueDelta: -freed, KeyDelta: -int64(len(in.Key)),
			})
		})
		if err != nil {
			return nil, serverError(ctx, "storage delete: tx", err)
		}
		return nil, nil
	}
}

func storageList(d Deps) func(context.Context, *storageListInput) (*storageListOutput, error) {
	return func(ctx context.Context, in *storageListInput) (*storageListOutput, error) {
		projectID, projectOK := db.ProjectFromContext(ctx)
		if !projectOK {
			return nil, huma.Error400BadRequest("project pin required")
		}
		ownerID, ok := playerauth.IDFromContext(ctx)
		if !ok {
			return nil, huma.Error401Unauthorized("no player")
		}
		return listStorageForOwner(ctx, d, projectID, ownerID, in)
	}
}

// listStorageForOwner pages one owner's storage objects for an explicit
// (project, owner) pair. Shared by the player-session list and the server-tier
// list.
func listStorageForOwner(ctx context.Context, d Deps, projectID, ownerID int64, in *storageListInput) (*storageListOutput, error) {
	// An empty prefix lists everything; a non-empty one is caller input bound
	// for the same text column as a key, so it gets the same screening.
	if in.KeyPrefix != "" {
		if err := checkStorageKey(in.KeyPrefix); err != nil {
			return nil, err
		}
	}
	limit := parseLimit(in.Limit, 50, storageListMaxLimit)
	cursor := parseCursor(in.Cursor)

	var items []storageObjectListItemResponse
	var lastID int64
	err := d.ReadPool.Q(ctx, func(tx pgx.Tx) error {
		rows, qerr := sqlcgen.New(tx).ListStorageObjects(ctx, sqlcgen.ListStorageObjectsParams{
			ProjectID: projectID, OwnerUserID: ownerID,
			KeyPrefix: escapeStorageKeyPrefix(in.KeyPrefix), CursorID: cursor, RowLimit: limit,
		})
		if qerr != nil {
			return qerr
		}
		for _, row := range rows {
			items = append(items, storageObjectListItemResponse{
				Key: row.Key, Version: row.Version, SizeBytes: row.SizeBytes,
				UpdatedAt: row.UpdatedAt.Time.UTC().Format(time.RFC3339),
			})
			lastID = row.ID
		}
		return nil
	})
	if err != nil {
		return nil, serverError(ctx, "storage list: tx", err)
	}
	var next string
	if len(items) == int(limit) {
		next = strconv.FormatInt(lastID, 10)
	}
	return &storageListOutput{Body: storageListResult{Items: items, NextCursor: next}}, nil
}

var storageKeyPrefixEscaper = strings.NewReplacer(
	`\`, `\\`,
	`%`, `\%`,
	`_`, `\_`,
)

func escapeStorageKeyPrefix(prefix string) string {
	return storageKeyPrefixEscaper.Replace(prefix)
}

func parseLimit(s string, def, max int32) int32 {
	if s == "" {
		return def
	}
	n, err := strconv.ParseInt(s, 10, 32)
	if err != nil || n <= 0 {
		return def
	}
	if int32(n) > max {
		return max
	}
	return int32(n)
}

func parseCursor(s string) int64 {
	if s == "" {
		return 0
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil || n < 0 {
		return 0
	}
	return n
}

var errIfMatchInvalid = errors.New("storage: If-Match invalid")
