//go:build linux

package storageauth

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	internalcustomize "github.com/kombifyio/SpeechKit/app/internal/customize"
	"github.com/kombifyio/SpeechKit/app/internal/server/httpx"
	"github.com/kombifyio/SpeechKit/app/internal/server/middleware"
	"github.com/kombifyio/SpeechKit/app/internal/store"
	speechcustomize "github.com/kombifyio/SpeechKit/pkg/speechkit/customize"
	speechstorage "github.com/kombifyio/SpeechKit/pkg/speechkit/storage"
)

const scopeKindProblem = "scope must be one of builtin, app, install, org, workspace, user, session"

// CustomizationScopeTarget distinguishes private user-dictionary endpoints from
// layered customization endpoints so hosted runtime-role enforcement matches
// each table's row-level security contract.
type CustomizationScopeTarget string

const (
	ScopeTargetCustomization CustomizationScopeTarget = "customization"
	ScopeTargetDictionary    CustomizationScopeTarget = "dictionary"
)

// ScopeError describes a rejected customization or dictionary scope selection.
type ScopeError struct {
	Status  int
	Code    string
	Message string
}

func (e *ScopeError) Error() string {
	if e == nil {
		return ""
	}
	return e.Message
}

// WriteDBContextError writes the canonical HTTP error envelope when err is a
// verified database context error and reports whether it handled err.
func WriteDBContextError(w http.ResponseWriter, err error) bool {
	if !store.IsDBContextError(err) {
		return false
	}
	if errors.Is(err, store.ErrMissingDBContext) {
		httpx.WriteError(w, http.StatusServiceUnavailable, "db_context_required",
			"verified database context token is required for this request")
		return true
	}
	httpx.WriteError(w, http.StatusForbidden, "db_context_rejected",
		"database context token was rejected or does not match the authenticated caller")
	return true
}

// WriteStoreError maps verified database context errors to 503/403 and falls
// back to the provided HTTP status and error code for all other store errors.
func WriteStoreError(w http.ResponseWriter, fallbackStatus int, fallbackCode string, err error) {
	if WriteDBContextError(w, err) {
		return
	}
	httpx.WriteError(w, fallbackStatus, fallbackCode, err.Error())
}

func ContextWithRequestOwner(ctx context.Context, r *http.Request) context.Context {
	id := middleware.IdentityFromContext(r.Context())
	return store.WithRecordOwner(ctx, store.RecordOwner{
		UserID: id.UserID,
		OrgID:  id.OrgID,
		Source: id.Source,
	})
}

// TrustedUserIdentity returns the verified per-user subject and organization
// identifiers when id was established by a trusted per-user identity source
// ("edge_hmac" or "oidc") and represents a human user rather than a service,
// M2M client, or anonymous principal. Service bearer tokens, signed edge or
// OIDC service callers (role "service", "service:*" or "*@clients" subjects),
// anonymous markers, local loopback ("none"), smoke tokens, LAN device tokens,
// local admin logins, and zero identities return ok=false.
func TrustedUserIdentity(id middleware.Identity) (userID, orgID string, ok bool) {
	if id.Source != "edge_hmac" && id.Source != "oidc" {
		return "", "", false
	}
	if middleware.IsAnonymousEdge(id) {
		return "", "", false
	}
	role := strings.ToLower(strings.TrimSpace(id.Role))
	if role == "anonymous" || role == "service" {
		return "", "", false
	}
	if strings.EqualFold(strings.TrimSpace(id.Plan), "anonymous") {
		return "", "", false
	}
	userID = strings.TrimSpace(id.UserID)
	if userID == "" {
		return "", "", false
	}
	lowerUser := strings.ToLower(userID)
	if lowerUser == "anonymous" ||
		lowerUser == "service" ||
		strings.HasPrefix(lowerUser, "anonymous:") ||
		strings.HasPrefix(lowerUser, "service:") ||
		strings.HasSuffix(lowerUser, "@clients") {
		return "", "", false
	}
	return userID, strings.TrimSpace(id.OrgID), true
}

// ContextWithTrustedUserScope attaches the verified caller's record owner and
// user/tenant storage scope to ctx when ctx carries a trusted per-user
// identity. Non-user and local-only identities leave ctx unchanged and return
// ok=false so local/self-hosted installs keep their existing default scope.
func ContextWithTrustedUserScope(ctx context.Context) (context.Context, bool) {
	id := middleware.IdentityFromContext(ctx)
	userID, orgID, ok := TrustedUserIdentity(id)
	if !ok {
		return ctx, false
	}
	ctx = store.WithRecordOwner(ctx, store.RecordOwner{
		UserID: userID,
		OrgID:  orgID,
		Source: id.Source,
	})
	scope := speechstorage.ScopeFromContext(ctx)
	scope.UserID = userID
	scope.TenantID = orgID
	return speechstorage.WithScope(ctx, scope), true
}

// CallerMaySelectCustomizationScope authorizes an explicit scope selection
// (query scope and scope_key, or a write body's scope) against the caller's
// identity on local/self-hosted stores. An admin (operator) and the
// unauthenticated loopback mode (single local operator, Source "none") may
// select any scope. Every other caller may select the shared, unkeyed builtin
// and app catalog, their own verified user scope, and the organization scope
// they act in; never an install, workspace or session scope, another user or
// organization, or placeholder tenants ("default", "public").
func CallerMaySelectCustomizationScope(id middleware.Identity, ref speechcustomize.ScopeRef) bool {
	if id.Role == "admin" || id.Source == "none" {
		return true
	}
	key := strings.TrimSpace(ref.Key)
	switch ref.Kind {
	case speechcustomize.ScopeBuiltin, speechcustomize.ScopeApp:
		// Unkeyed only: a key partitions the shared catalog (customization_key), which only an admin may name.
		return key == ""
	case speechcustomize.ScopeUser:
		userID, _, ok := TrustedUserIdentity(id)
		return ok && key == userID
	case speechcustomize.ScopeOrg:
		_, orgID, ok := TrustedUserIdentity(id)
		return ok && strings.HasPrefix(orgID, "org_") && key == orgID
	default:
		return false
	}
}

// HostedCustomizationReadScopeOrder returns the layered customization scopes a
// verified hosted caller may read under forced row-level security: unkeyed
// builtin/app catalogs, the caller's verified Auth0 org_* scope (when any),
// and the caller's own user scope (with an explicit user key so
// StorageScopeForRef never falls back to install:local). ScopeInstall and
// ScopeSession are excluded. Returns ok=false when ctx carries no trusted user.
func HostedCustomizationReadScopeOrder(ctx context.Context) ([]speechcustomize.ScopeRef, bool) {
	userID, orgID, ok := TrustedUserIdentity(middleware.IdentityFromContext(ctx))
	if !ok {
		return nil, false
	}
	order := []speechcustomize.ScopeRef{
		{Kind: speechcustomize.ScopeBuiltin},
		{Kind: speechcustomize.ScopeApp},
	}
	if strings.HasPrefix(orgID, "org_") {
		order = append(order, speechcustomize.ScopeRef{Kind: speechcustomize.ScopeOrg, Key: orgID})
	}
	order = append(order, speechcustomize.ScopeRef{Kind: speechcustomize.ScopeUser, Key: userID})
	return order, true
}

// callerMaySelectHostedCustomizationScope enforces strict 045 tenant isolation
// on hosted runtime-role Postgres stores:
//   - Dictionary endpoints (user_dictionary_entries) are strictly own-user
//     only for both reads and writes.
//   - Layered customization endpoints allow writes strictly to own-user scope,
//     and reads to own-user scope, own verified Auth0 org_* scope, or unkeyed
//     builtin/app catalogs.
//   - Neither endpoint permits install:local, cross-tenant scopes, keyed
//     catalogs, or non-person callers, even when role=admin.
func callerMaySelectHostedCustomizationScope(id middleware.Identity, ref speechcustomize.ScopeRef, target CustomizationScopeTarget, write bool) bool {
	userID, orgID, hasTrustedUser := TrustedUserIdentity(id)
	if !hasTrustedUser {
		return false
	}
	key := strings.TrimSpace(ref.Key)
	if target == ScopeTargetDictionary || write {
		return ref.Kind == speechcustomize.ScopeUser && key == userID
	}
	switch ref.Kind {
	case speechcustomize.ScopeBuiltin, speechcustomize.ScopeApp:
		return key == ""
	case speechcustomize.ScopeUser:
		return key == userID
	case speechcustomize.ScopeOrg:
		return strings.HasPrefix(orgID, "org_") && key == orgID
	default:
		return false
	}
}

// ResolveCustomizationScopeContext parses, authorizes, and binds the storage
// scope for customization and dictionary endpoints.
//
// Hosted runtime-role Postgres behavior:
//   - Every store-backed read and write requires a trusted human user identity;
//     bearer, service, admin-session, smoke, anonymous, and loopback callers
//     fail closed (403) so legacy install:local rows are never exposed or
//     mutated pre- or post-RLS.
//   - Dictionary endpoints (ScopeTargetDictionary) allow only own-user scope
//     for both reads and writes (rejecting org, app, builtin, install, etc.,
//     even when role=admin).
//   - Customization endpoints (ScopeTargetCustomization) allow writes strictly
//     to own-user scope (never org or shared catalogs), and reads to own-user,
//     own verified org_*, or unkeyed builtin/app catalogs.
//   - Omitted scopes default to the trusted user's personalized user+org scope.
//
// Local / non-hosted behavior:
//   - Preserves existing operator defaults (install:local when no trusted user)
//     and the established admin/loopback explicit scope contract.
//   - Trusted per-user callers still default to their personalized user+org
//     scope and retain their org on explicit own-user selection.
func ResolveCustomizationScopeContext(ctx context.Context, r *http.Request, fallback speechcustomize.ScopeRef, targetStore any, target CustomizationScopeTarget, write bool) (context.Context, *ScopeError) {
	ref, explicit, problem := parseCustomizationScopeRef(r, fallback)
	if problem != "" {
		return nil, &ScopeError{Status: http.StatusBadRequest, Code: "invalid_scope", Message: problem}
	}
	ref = speechcustomize.NormalizeScopeRef(ref)
	if explicit && customizationScopeRequiresKey(ref.Kind) && strings.TrimSpace(ref.Key) == "" {
		return nil, &ScopeError{
			Status:  http.StatusBadRequest,
			Code:    "invalid_scope",
			Message: fmt.Sprintf("scope_key is required for %s scope", ref.Kind),
		}
	}

	id := middleware.IdentityFromContext(ctx)
	userID, orgID, hasTrustedUser := TrustedUserIdentity(id)
	hosted := store.IsPostgresRuntimeStore(targetStore)

	if hosted && !hasTrustedUser {
		return nil, &ScopeError{
			Status:  http.StatusForbidden,
			Code:    "scope_not_permitted",
			Message: "hosted customization access requires a verified user identity",
		}
	}

	if explicit {
		allowed := CallerMaySelectCustomizationScope(id, ref)
		if hosted {
			allowed = callerMaySelectHostedCustomizationScope(id, ref, target, write)
		}
		if !allowed {
			return nil, &ScopeError{
				Status:  http.StatusForbidden,
				Code:    "scope_not_permitted",
				Message: fmt.Sprintf("scope %s is not one the caller may read or change", ref.Kind),
			}
		}
	}

	if !explicit {
		if hasTrustedUser {
			scopedCtx, _ := ContextWithTrustedUserScope(ctx)
			if hosted && target == ScopeTargetDictionary {
				scopedCtx = store.WithUserOnlyDictionaryRead(scopedCtx)
			}
			return scopedCtx, nil
		}
		return ctx, nil
	}

	base := speechstorage.ScopeFromContext(ctx)
	if hasTrustedUser {
		ctx = store.WithRecordOwner(ctx, store.RecordOwner{
			UserID: userID,
			OrgID:  orgID,
			Source: id.Source,
		})
		if ref.Kind == speechcustomize.ScopeUser && ref.Key == userID {
			base.TenantID = orgID
			base.UserID = userID
		}
	}
	scoped, ok := internalcustomize.StorageScopeForRef(base, ref)
	if !ok {
		return nil, &ScopeError{
			Status:  http.StatusBadRequest,
			Code:    "invalid_scope",
			Message: fmt.Sprintf("scope %s is not resolvable", ref.Kind),
		}
	}
	scopedCtx := speechstorage.WithScope(ctx, scoped)
	if hosted && target == ScopeTargetDictionary {
		scopedCtx = store.WithUserOnlyDictionaryRead(scopedCtx)
	}
	return scopedCtx, nil
}

func parseCustomizationScopeRef(r *http.Request, fallback speechcustomize.ScopeRef) (speechcustomize.ScopeRef, bool, string) {
	query := r.URL.Query()
	keyValues, keyPresent := query["scope_key"]
	key := ""
	if keyPresent && len(keyValues) > 0 {
		key = strings.TrimSpace(keyValues[0])
	}
	if keyPresent && key == "" {
		return speechcustomize.ScopeRef{}, true, "scope_key must not be empty; omit it for unkeyed scopes"
	}
	if values, exists := query["scope"]; exists {
		scope := ""
		if len(values) > 0 {
			scope = values[0]
		}
		kind := speechcustomize.ScopeKind(scope)
		if !isPublishedCustomizationScopeKind(kind) {
			return speechcustomize.ScopeRef{}, true, scopeKindProblem
		}
		return speechcustomize.ScopeRef{Kind: kind, Key: key}, true, ""
	}
	if keyPresent {
		return speechcustomize.ScopeRef{}, true, "scope_key requires scope"
	}
	if fallback.Kind != "" && !isPublishedCustomizationScopeKind(fallback.Kind) {
		return speechcustomize.ScopeRef{}, true, scopeKindProblem
	}
	return fallback, strings.TrimSpace(string(fallback.Kind)) != "" || strings.TrimSpace(fallback.Key) != "", ""
}

func isPublishedCustomizationScopeKind(kind speechcustomize.ScopeKind) bool {
	switch kind {
	case speechcustomize.ScopeBuiltin,
		speechcustomize.ScopeApp,
		speechcustomize.ScopeInstall,
		speechcustomize.ScopeOrg,
		speechcustomize.ScopeWorkspace,
		speechcustomize.ScopeUser,
		speechcustomize.ScopeSession:
		return true
	default:
		return false
	}
}

func customizationScopeRequiresKey(kind speechcustomize.ScopeKind) bool {
	switch kind {
	case speechcustomize.ScopeOrg, speechcustomize.ScopeWorkspace, speechcustomize.ScopeUser, speechcustomize.ScopeSession:
		return true
	default:
		return false
	}
}

func ListOptsForIdentity(r *http.Request, limit int) store.ListOpts {
	id := middleware.IdentityFromContext(r.Context())
	opts := store.ListOpts{Limit: limit}
	if id.Role == "admin" {
		opts.IncludeAllOwners = true
		opts.IncludeOwnerless = true
		return opts
	}
	opts.OwnerUserID = strings.TrimSpace(id.UserID)
	opts.OwnerOrgID = strings.TrimSpace(id.OrgID)
	return opts
}

func CanReadOwned(r *http.Request, ownerUserID, ownerOrgID string) bool {
	id := middleware.IdentityFromContext(r.Context())
	if id.Role == "admin" {
		return true
	}
	ownerUserID = strings.TrimSpace(ownerUserID)
	ownerOrgID = strings.TrimSpace(ownerOrgID)
	if ownerUserID == "" && ownerOrgID == "" {
		return false
	}
	return ownerUserID == strings.TrimSpace(id.UserID) && ownerOrgID == strings.TrimSpace(id.OrgID)
}
