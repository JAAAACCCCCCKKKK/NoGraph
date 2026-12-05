// Package auth exposes the HTTP surface for logging in and managing API
// tokens. The OAuth mechanics and token primitives it drives live in
// internal/srv/auth, imported here as srvauth; this package owns only routes,
// cookies, and the database work that turns a provider profile into a session.
package auth

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/JAAAACCCCCCKKKK/nograph-auth/internal/api/authcache"
	"github.com/JAAAACCCCCCKKKK/nograph-auth/internal/api/authz"
	"github.com/JAAAACCCCCCKKKK/nograph-auth/internal/api/httpx"
	"github.com/JAAAACCCCCCKKKK/nograph-auth/internal/api/ratelimit"
	"github.com/JAAAACCCCCCKKKK/nograph-auth/internal/config"
	"github.com/JAAAACCCCCCKKKK/nograph-auth/internal/events"
	"github.com/JAAAACCCCCCKKKK/nograph-auth/internal/models"
	srvauth "github.com/JAAAACCCCCCKKKK/nograph-auth/internal/srv/auth"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const (
	// stateCookie carries the CSRF state between /login and /callback. It is
	// short-lived and scoped to /auth so it rides along with nothing else.
	stateCookie = "nograph_auth_oauth_state"
	stateTTL    = 10 * time.Minute
)

// Handler serves the /auth routes.
type Handler struct {
	DB    *gorm.DB
	Cfg   *config.Config
	Redis redis.Cmdable // required: no in-process fallback for rate limiting

	// AuthCache caches RequireAuth's token lookups, built from Redis in New.
	AuthCache *authcache.Cache

	// Misses remembers hashes that name no token, so a flood of unknown ones
	// - the only verify traffic an attacker fully controls - costs one
	// database read each rather than one per request. In process and hard
	// bounded, deliberately; see authcache.MissCache. Nil is valid and simply
	// remembers nothing.
	Misses *authcache.MissCache

	// Toucher buffers the last_used_at writes that authentication and
	// /auth/verify generate, so neither pays for one inline. Nil is valid and
	// simply records no last use.
	Toucher *authz.Toucher

	// Events announces suspensions, revocations and deletions to the rest of
	// the platform, so services holding a token's sockets open can drop them
	// at once. Nil is valid and announces nothing: New leaves it unset, and
	// cmd/server sets it when AMQP_URL is configured.
	Events *events.Outbox
}

// New builds the handler from the dependencies it needs. toucher may be nil,
// in which case no last use is recorded.
func New(db *gorm.DB, cfg *config.Config, redisClient redis.Cmdable, toucher *authz.Toucher) *Handler {
	return &Handler{
		DB:        db,
		Cfg:       cfg,
		Redis:     redisClient,
		AuthCache: authcache.New(redisClient, cfg.AuthCacheTTL),
		Misses:    authcache.NewMissCache(0),
		Toucher:   toucher,
	}
}

// Routes mounts the authentication sub-router - every route in this package
// except POST /auth/verify, which VerifyRoutes mounts separately so it can be
// given a rate-limit budget of its own.
//
// There is no login and no session. A provider is contacted for exactly one
// purpose — issuing a new token — so /{provider}/issue is the only entrance
// and the callback is the only place a token is ever created. There is no
// authenticated "create another token" endpoint either, because holding a
// token is not evidence of anything the provider has not already been asked.
// That makes every credential traceable to one consent screen, and makes the
// quota in issueToken the single choke point on how many can exist.
func (h *Handler) Routes(r chi.Router) {
	r.Route("/auth", func(r chi.Router) {
		// Public: these are how a caller obtains a token in the first place.
		// One provider whose credentials are unset is one provider not
		// mounted - see providers() - so a GitHub-only deployment exposes
		// exactly the two routes it always has, unchanged.
		for _, p := range h.providers() {
			r.Get("/"+p.Name()+"/issue", h.handleIssue(p))
			r.Get("/"+p.Name()+"/callback", h.handleCallback(p))
		}
		r.Post("/exchange", h.handleExchange)

		// Public by necessity: recovery exists for a caller with no usable
		// token, so requiring one would defeat it (see recovery.go).
		h.recoveryRoutes(r)

		// Protected: listing or deleting a token requires holding one.
		r.Group(func(r chi.Router) {
			r.Use(authz.RequireAuth(h.DB, h.AuthCache, h.Toucher))
			// Authenticated callers get their own budget, keyed by user ID
			// rather than IP, so several accounts behind the same NAT/proxy
			// don't compete for one shared bucket. This is on top of the
			// global IP-based limiter in router.go, not instead of it, and
			// the Scope is what keeps the two from being one bucket.
			r.Use(ratelimit.Limit(ratelimit.Config{
				Scope: "authed", RequestsPerSecond: 20, Burst: 50, Redis: h.Redis,
			}))
			r.Get("/me", h.handleMe)
			// Token management sub-router (see tokens.go)
			h.tokenRoutes(r)
		})
	})
}

// VerifyRoutes mounts POST /auth/verify, deliberately apart from Routes so
// router.go can give it a budget of its own. It is the one route in this
// package that serves other services rather than people, and the two want
// very different rate limits; see NewRouter.
//
// POST rather than GET: the hash rides in the body, so it stays out of access
// logs, proxy logs and browser history the way /exchange's handoff code does.
// A GET carrying a JSON body is also the one shape HTTP clients disagree
// about most.
//
// Unauthenticated is a deliberate choice, not an oversight: a caller must
// already hold the hash, which is a SHA-256 digest nobody can reverse or
// enumerate, so requiring a credential to ask about one would buy little and
// would mean every downstream service needed a token of its own before it
// could check anybody else's.
//
// The path is written out in full rather than mounted under a /auth
// sub-router: Routes already mounts one there, and chi allows only one Mount
// per pattern. A static route beside a mount is matched first, being the more
// specific of the two.
func (h *Handler) VerifyRoutes(r chi.Router) {
	r.Post("/auth/verify", h.handleVerify)
}

// registeredProvider pairs a provider driver with the one additional setting
// handleCallback needs beyond what srvauth.Provider exposes: the address, if
// any, that bootstraps this deployment's first superuser through *this*
// provider. Kept alongside the driver rather than looked up again by name so
// a route's callback can never accidentally consult a different provider's
// bootstrap configuration.
type registeredProvider struct {
	srvauth.Provider
	firstSuperuserEmail string
}

// providers returns every identity provider this deployment has credentials
// for, in a fixed order. A provider whose client ID or secret is unset is left
// out entirely — its issue/callback routes are not mounted, exactly as if the
// feature did not exist, rather than being mounted and failing at the
// provider's own consent screen.
func (h *Handler) providers() []registeredProvider {
	var out []registeredProvider

	if h.Cfg.GitHubClientID != "" && h.Cfg.GitHubClientSecret != "" {
		out = append(out, registeredProvider{
			Provider: srvauth.NewGitHub(
				h.Cfg.GitHubClientID,
				h.Cfg.GitHubClientSecret,
				h.Cfg.PublicBaseURL+"/auth/github/callback",
				// Verified addresses are needed only to recognise the
				// bootstrap superuser, so the scope is requested only while
				// that is configured.
				h.Cfg.FirstSuperuserGitHubEmail != "",
			),
			firstSuperuserEmail: h.Cfg.FirstSuperuserGitHubEmail,
		})
	}

	if h.Cfg.GoogleClientID != "" && h.Cfg.GoogleClientSecret != "" {
		out = append(out, registeredProvider{
			Provider: srvauth.NewGoogle(
				h.Cfg.GoogleClientID,
				h.Cfg.GoogleClientSecret,
				h.Cfg.PublicBaseURL+"/auth/google/callback",
				h.Cfg.FirstSuperuserGoogleEmail != "",
			),
			firstSuperuserEmail: h.Cfg.FirstSuperuserGoogleEmail,
		})
	}

	return out
}

// issueIntent is what the caller asked for at /{provider}/issue, carried
// across the provider round trip so the callback can honour it.
type issueIntent struct {
	Name string `json:"n"`

	// Permissions are *requested*, not granted. issueToken intersects them with
	// the account's ceiling, so a cookie a user has tampered with can only ever
	// ask for less than the database already permits.
	Permissions []string `json:"p,omitempty"`
}

// handleIssue starts token issuance for provider p: mint a state token,
// remember the request in a cookie, and bounce the browser to the provider.
//
// This is not a login. Nothing about the provider account is kept beyond the
// identifier, no session begins, and the only outcome is one new token. Every
// provider shares this same handler — none needs behaviour of its own here,
// because everything provider-specific already happened inside p.
//
// An optional ?name= labels the token, and an optional ?permissions= (comma
// separated) asks for powers beyond the general ones. Both ride in the state
// cookie rather than through the provider's own state parameter, so neither
// leaves this origin; base64 keeps arbitrary user text out of a header where a
// ';' would truncate the cookie.
func (h *Handler) handleIssue(p registeredProvider) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !requireBrowserNavigation(w, r) {
			return
		}

		name := strings.TrimSpace(r.URL.Query().Get("name"))
		if name == "" {
			name = defaultTokenName
		}
		if len(name) > maxTokenNameLen {
			httpx.WriteError(w, http.StatusBadRequest, "name is too long")
			return
		}

		intent := issueIntent{Name: name, Permissions: splitPermissions(r.URL.Query().Get("permissions"))}
		encoded, err := json.Marshal(intent)
		if err != nil {
			log.Printf("auth: encoding issue intent: %v", err)
			httpx.WriteError(w, http.StatusInternalServerError, "could not start token issuance")
			return
		}

		state, err := randomToken()
		if err != nil {
			log.Printf("auth: generating state: %v", err)
			httpx.WriteError(w, http.StatusInternalServerError, "could not start token issuance")
			return
		}

		http.SetCookie(w, &http.Cookie{
			Name:     stateCookie,
			Value:    state + "|" + base64.RawURLEncoding.EncodeToString(encoded),
			Path:     "/auth",
			MaxAge:   int(stateTTL.Seconds()),
			HttpOnly: true,
			Secure:   h.secureCookies(),
			SameSite: http.SameSiteLaxMode,
		})

		http.Redirect(w, r, p.AuthCodeURL(state), http.StatusTemporaryRedirect)
	}
}

// requireBrowserNavigation rejects anything that is not a top-level browser
// navigation, reporting whether the caller may proceed. Every provider's issue
// endpoint should call it first.
//
// This is a usability guard, not a security control. The headers are
// unforgeable from page JavaScript but trivially set by any non-browser client,
// so nothing downstream may rely on it: CSRF protection remains the state
// cookie compared in the callback.
func requireBrowserNavigation(w http.ResponseWriter, r *http.Request) bool {
	dest := r.Header.Get("Sec-Fetch-Dest")
	mode := r.Header.Get("Sec-Fetch-Mode")

	if mode == "cors" || dest == "empty" {
		httpx.WriteError(w, http.StatusBadRequest,
			"This endpoint starts an OAuth redirect flow and cannot be called via fetch/XHR.")
		return false
	}
	if dest != "document" || mode != "navigate" {
		httpx.WriteError(w, http.StatusBadRequest,
			"Open this URL in a browser. The flow redirects to the provider's consent page, which an API client cannot render.")
		return false
	}

	return true
}

// splitPermissions parses the comma-separated ?permissions= list. Unknown names
// are not rejected here: issueToken resolves them against the catalog and the
// account's ceiling, which is the only place that decision is safe to make.
func splitPermissions(raw string) []string {
	var out []string
	for _, part := range strings.Split(raw, ",") {
		if trimmed := strings.TrimSpace(part); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

// parseStateCookie splits the value written by handleIssue back into the
// CSRF state and the issuance request.
func parseStateCookie(value string) (state string, intent issueIntent) {
	state, encoded, found := strings.Cut(value, "|")
	if !found {
		return state, issueIntent{Name: defaultTokenName}
	}

	raw, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil {
		// A cookie we cannot read is not worth failing issuance over; the
		// state check below is what actually matters.
		return state, issueIntent{Name: defaultTokenName}
	}
	if err := json.Unmarshal(raw, &intent); err != nil {
		return state, issueIntent{Name: defaultTokenName}
	}
	if intent.Name == "" || len(intent.Name) > maxTokenNameLen {
		intent.Name = defaultTokenName
	}
	return state, intent
}

// tokenResponse is the one and only time a token's plaintext is transmitted.
type tokenResponse struct {
	Token     string `json:"token"`
	TokenType string `json:"token_type"`
	Prefix    string `json:"prefix"`

	// Permissions is what the token actually received, which may be less than
	// was requested: anything above the account's ceiling is dropped rather
	// than refused. Reporting the result is how a caller finds that out.
	Permissions []string `json:"permissions"`

	// RecoveryCodes is present only in the response that creates an account,
	// and only that once. The database keeps hashes, so these cannot be shown
	// again by anything.
	RecoveryCodes []string `json:"recovery_codes,omitempty"`

	Warning string `json:"warning"`
}

// warnNewToken is the standard caveat, extended when recovery codes ride along.
func warnNewToken(recoveryCodes []string) string {
	warning := "Copy this token now. It is stored only as a hash and cannot be shown again."
	if len(recoveryCodes) > 0 {
		warning += " Save the recovery codes somewhere separate: they are the only way back" +
			" into this account if you lose every token, and they are shown exactly once."
	}
	warning += "Do not call /issue again unless you REALLY want a new token"
	return warning
}

// handleCallback verifies state, trades the code for provider p's profile,
// resolves it to a local User, mints one API token, and returns it exactly
// once. Every provider shares this same handler; p is the only thing that
// varies.
//
// This responds with the token rather than redirecting anywhere on purpose: a
// redirect can only carry the secret in a query string or a fragment, and query
// strings are written to access logs, browser history, and Referer headers.
func (h *Handler) handleCallback(p registeredProvider) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()

		// The state cookie is single-use, whatever the outcome below.
		cookie, err := r.Cookie(stateCookie)
		h.clearCookie(w, stateCookie, "/auth")
		if err != nil {
			httpx.WriteError(w, http.StatusBadRequest, "token request expired, please try again")
			return
		}
		state, intent := parseStateCookie(cookie.Value)

		// Constant-time: state is a CSRF defence, so don't leak it through timing.
		if subtle.ConstantTimeCompare([]byte(state), []byte(r.URL.Query().Get("state"))) != 1 {
			httpx.WriteError(w, http.StatusBadRequest, "invalid OAuth state")
			return
		}

		// The provider reports a user declining consent in the query string,
		// not as a transport error.
		if r.URL.Query().Get("error") != "" {
			httpx.WriteError(w, http.StatusBadRequest, p.DisplayName()+" authorization was denied")
			return
		}

		code := r.URL.Query().Get("code")
		if code == "" {
			httpx.WriteError(w, http.StatusBadRequest, "missing authorization code")
			return
		}

		profile, err := p.Authenticate(ctx, code)
		if err != nil {
			log.Printf("auth: authenticating with %s: %v", p.Name(), err)
			httpx.WriteError(w, http.StatusBadGateway, "could not reach "+p.DisplayName()+" to issue a token")
			return
		}

		resolved, err := h.resolveUser(ctx, p.Name(), p.firstSuperuserEmail, profile)
		if err != nil {
			log.Printf("auth: resolving user: %v", err)
			httpx.WriteError(w, http.StatusInternalServerError, "could not issue a token")
			return
		}
		user := resolved.User

		// The bootstrap superuser's very first token carries everything its new
		// ceiling allows, without having to ask: the account was created by this
		// same request, so there was no earlier opportunity to pass ?permissions=.
		// issueToken still caps against the ceiling, so this widens the *request*
		// and never the limit.
		if resolved.Bootstrapped {
			ceiling, err := h.accountPermissions(ctx, user.ID)
			if err != nil {
				log.Printf("auth: loading bootstrap permissions: %v", err)
				httpx.WriteError(w, http.StatusInternalServerError, "could not issue a token")
				return
			}
			intent.Permissions = ceiling
		}

		// SPA flow: hand back a single-use code the app can trade for a token over
		// a fetch it can actually read. No token exists yet, so nothing secret
		// travels in this redirect.
		if h.Cfg.SPARedirectURL != "" {
			// Check the quota before sending the browser away. handleExchange
			// re-checks it authoritatively; this only exists so an exhausted user
			// is told so here, instead of bouncing into the app to fail there.
			if err := h.checkQuota(ctx, user.ID); err != nil {
				h.writeIssueError(w, err, "could not issue a token")
				return
			}

			handoff, err := h.issueHandoff(ctx, user, intent, resolved.RecoveryCodes)
			if err != nil {
				log.Printf("auth: issuing handoff: %v", err)
				httpx.WriteError(w, http.StatusInternalServerError, "could not issue a token")
				return
			}

			target := h.Cfg.SPARedirectURL + "?handoff=" + url.QueryEscape(handoff.Plaintext)
			http.Redirect(w, r, target, http.StatusFound)
			return
		}

		pat, granted, err := h.issueToken(ctx, user.ID, intent)
		if err != nil {
			h.writeIssueError(w, err, "could not issue a token")
			return
		}

		// No session cookie is set. The token travels in this body and nowhere
		// else, so the client decides where it lives and when it stops being sent.
		httpx.WriteJSON(w, http.StatusOK, tokenResponse{
			Token:         pat.Plaintext,
			TokenType:     "Bearer",
			Prefix:        pat.Prefix,
			Permissions:   granted,
			RecoveryCodes: resolved.RecoveryCodes,
			Warning:       warnNewToken(resolved.RecoveryCodes),
		})
	}
}

// writeIssueError maps a minting failure to a response. An exhausted quota is
// the user's own doing and says so plainly; everything else is opaque.
func (h *Handler) writeIssueError(w http.ResponseWriter, err error, generic string) {
	if errors.Is(err, errQuotaExhausted) {
		httpx.WriteError(w, http.StatusForbidden,
			"token quota reached: delete an existing token, or contact an administrator if yours were revoked")
		return
	}
	log.Printf("auth: issuing token: %v", err)
	httpx.WriteError(w, http.StatusInternalServerError, generic)
}

// errQuotaExhausted means the user already owns MaxTokens tokens.
var errQuotaExhausted = errors.New("token quota exhausted")

// countTokens returns how many token rows a user owns.
//
// Revoked rows are counted. That is the entire moderation design: a revoked
// token is a tombstone its owner cannot delete, so revoking someone's tokens
// fills their quota permanently and they can never mint another. Excluding
// revoked rows here would silently turn every ban into a brief inconvenience.
func countTokens(tx *gorm.DB, userID uuid.UUID) (int64, error) {
	var count int64
	err := tx.Model(&models.APIToken{}).Where("user_id = ?", userID).Count(&count).Error
	return count, err
}

// checkQuota reports whether a user could mint a token right now. It is
// advisory only — it takes no lock, so anything that actually mints must rely
// on issueToken's own check rather than this one.
func (h *Handler) checkQuota(ctx context.Context, userID uuid.UUID) error {
	var user models.User
	if err := h.DB.WithContext(ctx).First(&user, "id = ?", userID).Error; err != nil {
		return err
	}
	count, err := countTokens(h.DB.WithContext(ctx), userID)
	if err != nil {
		return err
	}
	if count >= int64(user.MaxTokens) {
		return errQuotaExhausted
	}
	return nil
}

// grantablePermissions resolves the permissions a user actually gets, given
// what they asked for: the intersection of the request, the catalog, and the
// account's ceiling in user_permissions. It returns the rows' IDs and names.
//
// The intersection is done in SQL rather than in Go so the ceiling is applied
// by the same query that resolves the names. A requested permission the account
// does not hold simply does not come back — there is no branch that could be
// made to skip the check.
func grantablePermissions(tx *gorm.DB, userID uuid.UUID, requested []string) ([]models.Permission, error) {
	if len(requested) == 0 {
		return nil, nil
	}

	var rows []models.Permission
	err := tx.Model(&models.Permission{}).
		Joins("JOIN user_permissions ON user_permissions.permission_id = permissions.id").
		Where("user_permissions.user_id = ? AND permissions.name IN ?", userID, requested).
		Order("permissions.name").
		Find(&rows).Error
	return rows, err
}

// issueToken mints a PAT for a user, persists its hash, and grants it the
// permissions it may have. Tokens never expire; revocation is the only thing
// that stops one working.
//
// This is the only place in the service that creates a token, and therefore the
// only place the quota and the permission ceiling have to be enforced. All of
// it shares one transaction that locks the user row first: without the lock,
// two concurrent issuances both read count == MaxTokens-1 and both insert,
// putting the user over quota with nothing left afterwards to notice or repair
// it. The permission rows are written in that same transaction, so a token can
// never briefly exist with the wrong powers.
//
// Requested permissions above the ceiling are dropped, not refused. The granted
// set is returned so the caller can be told what it actually received.
func (h *Handler) issueToken(ctx context.Context, userID uuid.UUID, intent issueIntent) (*srvauth.Secret, []string, error) {
	pat, err := srvauth.NewPAT()
	if err != nil {
		return nil, nil, err
	}

	granted := []string{}
	err = h.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var user models.User
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
			First(&user, "id = ?", userID).Error; err != nil {
			return err
		}

		count, err := countTokens(tx, userID)
		if err != nil {
			return err
		}
		if count >= int64(user.MaxTokens) {
			return errQuotaExhausted
		}

		record := models.APIToken{
			UserID:    userID,
			Name:      intent.Name,
			Prefix:    pat.Prefix,
			TokenHash: pat.Hash,
		}
		if err := tx.Create(&record).Error; err != nil {
			return err
		}

		permissions, err := grantablePermissions(tx, userID, intent.Permissions)
		if err != nil {
			return err
		}

		granted = granted[:0]
		for _, permission := range permissions {
			if err := tx.Create(&models.TokenPermission{
				TokenID:      record.ID,
				PermissionID: permission.ID,
			}).Error; err != nil {
				return err
			}
			granted = append(granted, permission.Name)
		}
		return nil
	})
	if err != nil {
		return nil, nil, err
	}

	// This hash now names a token. It could not have been remembered as naming
	// none - the plaintext was random until a moment ago - so this is belt and
	// braces, and cheap enough to be worth having the invariant enforced here
	// rather than only argued from the size of the random space.
	h.Misses.Forget(pat.Hash)

	return pat, granted, nil
}

// handoffTTL is deliberately short. The code is exchanged by the SPA within a
// page load of being issued, so a minute is generous.
const handoffTTL = time.Minute

// issueHandoff mints a single-use code tied to a user, carrying the issuance
// request through to the exchange that will mint the token.
// recoveryCodes are carried in the clear only when this handoff was created
// alongside a brand new account; see the field comment on models.AuthHandoff.
func (h *Handler) issueHandoff(ctx context.Context, user *models.User, intent issueIntent, recoveryCodes []string) (*srvauth.Secret, error) {
	handoff, err := srvauth.NewHandoff()
	if err != nil {
		return nil, err
	}

	record := models.AuthHandoff{
		UserID:               user.ID,
		CodeHash:             handoff.Hash,
		TokenName:            intent.Name,
		RequestedPermissions: strings.Join(intent.Permissions, ","),
		RecoveryCodes:        strings.Join(recoveryCodes, recoveryCodeSeparator),
		ExpiresAt:            time.Now().UTC().Add(handoffTTL),
	}
	if err := h.DB.WithContext(ctx).Create(&record).Error; err != nil {
		return nil, err
	}
	return handoff, nil
}

// exchangeRequest is the SPA's side of the handoff.
type exchangeRequest struct {
	Handoff string `json:"handoff"`
}

// handleExchange trades a single-use handoff code for a freshly minted token.
//
// Every failure returns the same opaque 401, for the same reason RequireAuth
// does: distinguishing "unknown" from "already used" from "expired" would tell
// an attacker whether a guessed code ever existed.
func (h *Handler) handleExchange(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	var req exchangeRequest
	// Cap the body: this endpoint is unauthenticated, so it must not accept an
	// arbitrarily large payload.
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&req); err != nil {
		httpx.WriteError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	// Reject anything not even shaped like a handoff code before querying.
	if !strings.HasPrefix(req.Handoff, srvauth.HandoffPrefix) {
		writeExchangeRejected(w)
		return
	}

	now := time.Now().UTC()
	codeHash := srvauth.HashToken(req.Handoff)

	// Claim the code with a conditional UPDATE. This is the single-use
	// guarantee: two concurrent exchanges both run this statement, but only one
	// can match consumed_at IS NULL, so exactly one sees RowsAffected == 1.
	res := h.DB.WithContext(ctx).Model(&models.AuthHandoff{}).
		Where("code_hash = ? AND consumed_at IS NULL AND expires_at > ?", codeHash, now).
		UpdateColumn("consumed_at", now)
	if res.Error != nil {
		log.Printf("auth: claiming handoff: %v", res.Error)
		httpx.WriteError(w, http.StatusInternalServerError, "could not issue a token")
		return
	}
	if res.RowsAffected != 1 {
		writeExchangeRejected(w)
		return
	}

	// Safe to read now: the conditional UPDATE above already claimed this row.
	var handoff models.AuthHandoff
	if err := h.DB.WithContext(ctx).Where("code_hash = ?", codeHash).First(&handoff).Error; err != nil {
		log.Printf("auth: loading claimed handoff: %v", err)
		httpx.WriteError(w, http.StatusInternalServerError, "could not issue a token")
		return
	}

	var user models.User
	if err := h.DB.WithContext(ctx).First(&user, "id = ?", handoff.UserID).Error; err != nil {
		writeExchangeRejected(w)
		return
	}

	// The quota and the permission ceiling are enforced here rather than at the
	// callback that issued the handoff: this is where the token actually comes
	// into existence, and the callback's earlier check took no lock.
	pat, granted, err := h.issueToken(ctx, user.ID, issueIntent{
		Name:        handoff.TokenName,
		Permissions: splitPermissions(handoff.RequestedPermissions),
	})
	if err != nil {
		h.writeIssueError(w, err, "could not issue a token")
		return
	}

	// Read once, then blank the column: this is the only place recovery codes
	// exist unhashed at rest, and they have now been delivered.
	recoveryCodes := splitRecoveryHashes(handoff.RecoveryCodes)
	if len(recoveryCodes) > 0 {
		h.clearHandoffRecoveryCodes(ctx, handoff.ID)
	}

	httpx.WriteJSON(w, http.StatusOK, tokenResponse{
		Token:         pat.Plaintext,
		TokenType:     "Bearer",
		Prefix:        pat.Prefix,
		Permissions:   granted,
		RecoveryCodes: recoveryCodes,
		Warning:       warnNewToken(recoveryCodes),
	})
}

func writeExchangeRejected(w http.ResponseWriter) {
	httpx.WriteError(w, http.StatusUnauthorized, "invalid or expired handoff code")
}

// meResponse is what a caller can learn about itself, which is only what it
// needs to manage its own tokens. There is nothing here identifying a person
// because the service does not know anything identifying about a person.
type meResponse struct {
	ID         uuid.UUID `json:"id"`
	CreatedAt  time.Time `json:"created_at"`
	MaxTokens  int       `json:"max_tokens"`
	TokensUsed int64     `json:"tokens_used"`

	// TokenPermissions is what the presenting token may do. Empty is ordinary
	// and not a lesser state: it still carries the general powers every token
	// has, which is reading this response and managing its owner's tokens.
	TokenPermissions []string `json:"token_permissions"`

	// AccountPermissions is the ceiling — what a *future* token could request.
	// A holder needs this to know which ?permissions= values are worth asking
	// for, since anything above it is silently dropped at issuance.
	AccountPermissions []string `json:"account_permissions"`
}

// handleMe returns the authenticated account and what this token may do. It
// exists so a client can confirm a token works, see how much of its quota is
// left — including the revoked tokens still holding quota, which is how a
// moderated user finds out why they cannot get another — and see the gap
// between what this token carries and what the account could request.
//
// There is no logout counterpart, because there is no session. Tokens do not
// expire and no cookie is set, so discarding the token is all a client does;
// ending one server-side is DELETE /auth/tokens/{tokenID}.
func (h *Handler) handleMe(w http.ResponseWriter, r *http.Request) {
	principal, ok := authz.PrincipalFromContext(r.Context())
	if !ok {
		// Unreachable behind RequireAuth; treated as a failure rather than a
		// nil dereference if the middleware is ever detached.
		authz.WriteUnauthorized(w)
		return
	}

	used, err := countTokens(h.DB.WithContext(r.Context()), principal.User.ID)
	if err != nil {
		log.Printf("auth: counting tokens: %v", err)
		httpx.WriteError(w, http.StatusInternalServerError, "could not load account")
		return
	}

	ceiling, err := h.accountPermissions(r.Context(), principal.User.ID)
	if err != nil {
		log.Printf("auth: loading account permissions: %v", err)
		httpx.WriteError(w, http.StatusInternalServerError, "could not load account")
		return
	}

	httpx.WriteJSON(w, http.StatusOK, meResponse{
		ID:                 principal.User.ID,
		CreatedAt:          principal.User.CreatedAt,
		MaxTokens:          principal.User.MaxTokens,
		TokensUsed:         used,
		TokenPermissions:   principal.PermissionNames(),
		AccountPermissions: ceiling,
	})
}

// tokenHashLen is the length of a hex-encoded SHA-256 digest, which is what
// srvauth.HashToken produces and what api_tokens.token_hash is sized for.
const tokenHashLen = 64

// verifyRequest carries the hash of the token a downstream service was
// presented with. The plaintext deliberately never appears here: a service
// hashes what its own caller gave it and asks about the digest, so the secret
// stops at that service's boundary and this one learns nothing it could
// replay.
type verifyRequest struct {
	Hash string `json:"hash"`
}

// VerifyResult is the actor a hash resolves to, and the body POST /auth/verify
// answers with.
//
// ID is the token's row ID, not its owner's. That is the identifier a
// downstream service should key its own records on: authorization in this
// service hangs off the token rather than the account (see authz.Principal),
// so two tokens of the same person are two different actors with different
// powers, and collapsing them to a user ID would silently widen both.
type VerifyResult struct {
	ID          uuid.UUID `json:"id"`
	Usable      bool      `json:"usable"`
	Permissions []string  `json:"permissions"`
}

// handleVerify answers, for another service, whether a token hash names a real
// token and what that token may do.
//
//   - 400 — not a well-formed question. Checked before any query, so a
//     malformed guess never costs a lookup.
//   - 401 — no token has this hash.
//   - 403 — it exists but is suspended or revoked. Carries the full body, with
//     usable false, so a refusing service can still name the actor.
//
// RequireAuth collapses all three into one opaque 401, because a caller
// presenting a credential must not learn why it was refused. Here the caller
// is a service asking about somebody else's, and needs to tell "reject" from
// "tell the user their access is on hold". Nothing leaks: holding the hash is
// already the hard part.
//
// It answers from the auth cache where it can, which for a service calling
// this per request is most of the time. That works because the cache
// distinguishes a revoked token from a deleted one (see authcache.Delete),
// which is exactly the 403-versus-401 line this endpoint draws; a tombstone
// that predates that distinction, or has lost the rest of its entry, falls
// through to the database rather than guessing.
func (h *Handler) handleVerify(w http.ResponseWriter, r *http.Request) {
	var req verifyRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&req); err != nil {
		httpx.WriteError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	body, err := h.VerifyHash(r.Context(), req.Hash)
	switch {
	case errors.Is(err, ErrMalformedHash):
		httpx.WriteError(w, http.StatusBadRequest,
			"hash must be a hex-encoded SHA-256 digest of the token")
		return
	case errors.Is(err, ErrNoSuchToken):
		httpx.WriteError(w, http.StatusUnauthorized, "no token matches this hash")
		return
	case err != nil:
		log.Printf("auth: verifying token: %v", err)
		httpx.WriteError(w, http.StatusInternalServerError, "could not verify token")
		return
	}

	if !body.Usable {
		httpx.WriteJSON(w, http.StatusForbidden, body)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, body)
}

// TokenExists reports whether a token with this ID was issued and has not
// been deleted; a suspended or revoked one still exists. It backs the gRPC
// AuthService.TokenExists, which other services ask before recording an actor
// someone else named. Straight from the database: the caches are keyed on
// hashes, and an ID is never reused, so there is nothing to keep fresh.
func (h *Handler) TokenExists(ctx context.Context, id uuid.UUID) (bool, error) {
	var count int64
	err := h.DB.WithContext(ctx).Model(&models.APIToken{}).Where("id = ?", id).Count(&count).Error
	return count > 0, err
}

// VerifyHash resolves a token hash to the actor it names. It is the whole of
// verification, shared by POST /auth/verify and the gRPC AuthService so the
// two cannot drift: one miss cache, one answer cache, one record of last use.
//
// It returns ErrMalformedHash for anything that is not a hex SHA-256 digest,
// checked before any lookup so a malformed guess never costs one, and
// ErrNoSuchToken when nothing has the hash. A suspended or revoked token is
// not an error: the result names it with Usable false, and the caller decides
// how to say so.
func (h *Handler) VerifyHash(ctx context.Context, raw string) (VerifyResult, error) {
	hash := strings.ToLower(strings.TrimSpace(raw))
	if !validTokenHash(hash) {
		return VerifyResult{}, ErrMalformedHash
	}

	// Asked first because it is the cheapest answer available - no Redis round
	// trip, no query - and because the hashes it holds are exactly the ones an
	// anonymous caller can generate at will. A hash that names nothing can
	// never come to name something, so there is nothing here to go stale; see
	// authcache.MissCache.
	if h.Misses.Has(hash) {
		return VerifyResult{}, ErrNoSuchToken
	}

	body, ok, err := h.verifyFromCache(ctx, hash)
	if !ok {
		body, err = h.verifyFromDatabase(ctx, hash)
	}
	if err != nil {
		// Remembered only when the database is what said so. The same branch
		// is reached from a deletion tombstone in the auth cache (ok true),
		// and caching that would be caching a cache: a permanent in-process
		// fact inferred from a TTL'd Redis one, so any bug in how tombstones
		// are written would outlive the entry that carried it. What goes in
		// here has to come from the source of truth.
		if errors.Is(err, ErrNoSuchToken) && !ok {
			h.Misses.Add(hash)
		}
		return VerifyResult{}, err
	}

	if !body.Usable {
		return body, nil
	}

	// A downstream service resolving a token is that token being used, and
	// without this a credential used only through this endpoint would look
	// untouched forever - which is precisely the signal someone reads before
	// deciding whether a token is worth keeping.
	//
	// Buffered, not written here: this is the per-request call of every
	// service in the platform, so an inline UPDATE would put a database write
	// on the critical path of all of them and spend most of what the answer
	// cache saves. See authz.Toucher.
	//
	// Deliberately only on the success path, matching RequireAuth: a token
	// that is refused was not used. And deliberately only after the lookup
	// succeeded, which is what keeps an unauthenticated endpoint from being a
	// write amplifier - a caller with no valid hash is answered having
	// recorded nothing at all, and a caller who does hold one could already
	// drive the same write against any authenticated route.
	h.Toucher.Touch(hash)

	return body, nil
}

// ErrMalformedHash means the question itself was not well formed: the hash is
// not a hex-encoded SHA-256 digest.
var ErrMalformedHash = errors.New("malformed token hash")

// ErrNoSuchToken is the "nothing has this hash" case, kept distinct from a
// real failure so the caller can tell a 401 from a 500.
var ErrNoSuchToken = errors.New("no such token")

// verifyFromCache answers a verify from a cached entry, reporting ok false
// when the cache cannot settle the question and the database must.
//
// Three things can be true of an entry, and only two of them are answerable:
//
//   - the row was deleted, so there is nothing to report - ErrNoSuchToken,
//     with no database read. This is what makes the cache usable here at all;
//     without authcache.Delete's separate tombstone a dead entry could equally
//     mean revoked, and the two get different status codes.
//   - the entry still carries a token ID, so it carries everything the answer
//     needs, whether the token is live, suspended or revoked.
//   - anything else - a bare tombstone, an entry written before this endpoint
//     existed - is not an answer, and says so rather than guessing.
func (h *Handler) verifyFromCache(ctx context.Context, hash string) (VerifyResult, bool, error) {
	entry, ok := h.AuthCache.Get(ctx, hash)
	if !ok {
		return VerifyResult{}, false, nil
	}
	if entry.Deleted {
		return VerifyResult{}, true, ErrNoSuchToken
	}
	if entry.TokenID == uuid.Nil {
		return VerifyResult{}, false, nil
	}

	names := make([]string, 0, len(entry.Permissions))
	for name := range entry.Permissions {
		names = append(names, name)
	}
	// Sorted to match the database path, which orders by permission name, so
	// a caller sees one stable order however the answer was reached.
	sort.Strings(names)

	return VerifyResult{
		ID: entry.TokenID,
		// Valid is "may authenticate" and Usable is "may exercise its
		// powers"; a token needs both, and revocation clears the first.
		Usable:      entry.Valid && entry.Usable,
		Permissions: names,
	}, true, nil
}

// verifyFromDatabase answers a verify from the row itself, and warms the cache
// with what it learned.
//
// The fill is what makes this endpoint cheap under the load it is built for:
// downstream services calling it per request populate the same entries
// RequireAuth reads, and vice versa, so the two paths warm each other.
//
// A hash with no row is deliberately not cached. Negative-caching it would let
// anyone mint an unbounded number of Redis keys by posting well-formed random
// digests, and there is nothing to protect anyway - a hash that names nothing
// today cannot come to name something tomorrow.
func (h *Handler) verifyFromDatabase(ctx context.Context, hash string) (VerifyResult, error) {
	var record models.APIToken
	err := h.DB.WithContext(ctx).
		// Only the four columns the answer is built from. SELECT * on this
		// path would drag the token hash and the free-text name back over the
		// wire on every downstream request in the platform, and the hash is
		// the one column that must travel as little as possible.
		Select("id", "user_id", "suspended", "revoked_at").
		Where("token_hash = ?", hash).
		First(&record).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return VerifyResult{}, ErrNoSuchToken
	}
	if err != nil {
		return VerifyResult{}, err
	}

	granted, err := permissionsByToken(h.DB.WithContext(ctx), []uuid.UUID{record.ID})
	if err != nil {
		// Failing open would understate the token's powers rather than
		// overstate them, but a downstream service cannot tell the difference
		// between "no permissions" and "we could not look", so this is an
		// error rather than an empty set - the same call authz makes.
		return VerifyResult{}, err
	}

	// Non-nil so an ordinary token serializes as [] rather than null.
	names := granted[record.ID]
	if names == nil {
		names = []string{}
	}

	set := make(map[string]bool, len(names))
	for _, name := range names {
		set[name] = true
	}
	// Valid mirrors what authz caches: whether the token may authenticate,
	// which revocation stops and suspension does not.
	h.AuthCache.Set(ctx, hash, authcache.Entry{
		TokenID:     record.ID,
		UserID:      record.UserID,
		Permissions: set,
		Valid:       record.IsMutable(),
		Usable:      record.IsUsable(),
	})

	return VerifyResult{
		ID:          record.ID,
		Usable:      record.IsUsable(),
		Permissions: names,
	}, nil
}

// validTokenHash reports whether s is shaped like the digest HashToken
// produces: exactly tokenHashLen lowercase hex characters. Callers normalise
// case first.
//
// Checking the shape before querying means a malformed guess is answered
// without touching the database, the same reason readRecoveryCode screens on
// the code's prefix.
func validTokenHash(s string) bool {
	if len(s) != tokenHashLen {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// helpers

// accountPermissions returns the names in a user's ceiling, sorted.
func (h *Handler) accountPermissions(ctx context.Context, userID uuid.UUID) ([]string, error) {
	names := []string{}
	err := h.DB.WithContext(ctx).
		Model(&models.UserPermission{}).
		Joins("JOIN permissions ON permissions.id = user_permissions.permission_id").
		Where("user_permissions.user_id = ?", userID).
		Order("permissions.name").
		Pluck("permissions.name", &names).Error
	if err != nil {
		return nil, err
	}
	if names == nil {
		names = []string{}
	}
	return names, nil
}

// resolveUser maps an external identifier from provider providerName to a
// local User, creating one the first time that provider account asks for a
// token. The (provider, provider_user_id) unique index is the authority on
// identity, so a later request always finds the existing row — which is what
// makes a quota, and therefore a ban, stick to a person rather than to a
// credential. Two different providers never collide on the same User unless a
// caller happens to authenticate through both — each is its own account.
//
// The one exception to "permissions are granted only in the database" lives
// here: firstSuperuserEmail, which the caller resolves from whichever of
// FIRST_SUPERUSER_GITHUB_EMAIL / FIRST_SUPERUSER_GOOGLE_EMAIL matches
// providerName (see registeredProvider). It fires only in the branch that
// *creates* an account, so it cannot re-privilege an existing one, and it
// matches only a verified address.
//
// Account creation also mints recovery codes. Both live in the creation branch
// and in the account's own transaction, so an account is never half-made: it
// comes into existence with its codes, its privileges, and its identity row, or
// not at all.
type resolvedUser struct {
	User         *models.User
	Bootstrapped bool

	// RecoveryCodes is non-empty only when this call created the account. The
	// plaintexts exist here and in the response that returns them, nowhere
	// else — the database holds only their hashes.
	RecoveryCodes []string
}

func (h *Handler) resolveUser(ctx context.Context, providerName, firstSuperuserEmail string, profile *srvauth.Profile) (*resolvedUser, error) {
	// Two concurrent first-time requests for the same account can race between
	// the lookup and the insert. The loser hits the unique index, and the retry
	// falls into the lookup path.
	for attempt := 0; attempt < 2; attempt++ {
		var resolved models.User
		out := &resolvedUser{}

		err := h.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			// Reset per attempt: a retry after a unique violation must not
			// report codes from the attempt that lost the race.
			out.Bootstrapped = false
			out.RecoveryCodes = nil

			var identity models.OAuthIdentity
			err := tx.Where("provider = ? AND provider_user_id = ?",
				providerName, profile.ProviderUserID).First(&identity).Error

			switch {
			case err == nil:
				return tx.First(&resolved, "id = ?", identity.UserID).Error
			case !errors.Is(err, gorm.ErrRecordNotFound):
				return err
			}

			// A new account holds no attributes at all: the row exists to own
			// tokens and carry a quota. MaxTokens comes from the column default,
			// and the permission ceiling starts empty.
			plaintexts, stored, err := newRecoveryCodes()
			if err != nil {
				return err
			}

			resolved = models.User{RecoveryCodes: stored}
			if err := tx.Create(&resolved).Error; err != nil {
				return err
			}
			if err := tx.Create(&models.OAuthIdentity{
				UserID:         resolved.ID,
				Provider:       providerName,
				ProviderUserID: profile.ProviderUserID,
			}).Error; err != nil {
				return err
			}
			out.RecoveryCodes = plaintexts

			// Bootstrap. Deliberately inside the creation branch and inside this
			// transaction: the account either comes into existence already
			// privileged or not at all.
			if firstSuperuserEmail == "" ||
				!profile.HasVerifiedEmail(firstSuperuserEmail) {
				return nil
			}
			granted, err := grantWholeCatalog(tx, resolved.ID)
			if err != nil {
				return err
			}
			out.Bootstrapped = true
			log.Printf("auth: bootstrapped first superuser %s via %s with %v "+
				"(a first-superuser email matched a verified address)", resolved.ID, providerName, granted)
			return nil
		})

		if err == nil {
			out.User = &resolved
			return out, nil
		}
		if !isUniqueViolation(err) {
			return nil, err
		}
	}

	return nil, errors.New("could not resolve user after unique-violation retry")
}

// grantWholeCatalog raises a user's ceiling to every permission that exists,
// returning the names granted. Used only by the bootstrap: the first superuser
// has to be able to hand out powers it holds, so a partial grant would leave
// the service with permissions nobody could ever exercise.
func grantWholeCatalog(tx *gorm.DB, userID uuid.UUID) ([]string, error) {
	var catalog []models.Permission
	if err := tx.Order("name").Find(&catalog).Error; err != nil {
		return nil, err
	}

	names := make([]string, 0, len(catalog))
	for _, permission := range catalog {
		if err := tx.Create(&models.UserPermission{
			UserID:       userID,
			PermissionID: permission.ID,
		}).Error; err != nil {
			return nil, err
		}
		names = append(names, permission.Name)
	}
	return names, nil
}

// isUniqueViolation reports whether err is a Postgres unique-constraint
// violation (SQLSTATE 23505). The interface assertion avoids importing pgx
// directly, which is only an indirect dependency here.
func isUniqueViolation(err error) bool {
	var pgErr interface{ SQLState() string }
	if errors.As(err, &pgErr) {
		return pgErr.SQLState() == "23505"
	}
	return false
}

// secureCookies marks cookies Secure whenever the service is served over TLS.
func (h *Handler) secureCookies() bool {
	return strings.HasPrefix(h.Cfg.PublicBaseURL, "https://")
}

func (h *Handler) clearCookie(w http.ResponseWriter, name, path string) {
	http.SetCookie(w, &http.Cookie{
		Name:     name,
		Value:    "",
		Path:     path,
		MaxAge:   -1,
		HttpOnly: true,
		Secure:   h.secureCookies(),
		SameSite: http.SameSiteLaxMode,
	})
}

// randomToken returns 32 bytes of URL-safe randomness.
func randomToken() (string, error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}
