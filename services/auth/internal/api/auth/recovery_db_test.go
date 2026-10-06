package auth

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/JAAAACCCCCCKKKK/nograph-auth/internal/models"
	srvauth "github.com/JAAAACCCCCCKKKK/nograph-auth/internal/srv/auth"
	"gorm.io/gorm"
)

// newAccount runs the creation path and returns the account plus its codes,
// which is the only moment the plaintexts exist.
func newAccount(t *testing.T, s *Handler, providerUserID string) (*models.User, []string) {
	t.Helper()

	resolved, err := s.resolveUser(t.Context(), srvauth.ProviderGitHub, "", &srvauth.Profile{ProviderUserID: providerUserID})
	if err != nil {
		t.Fatalf("creating account: %v", err)
	}
	if len(resolved.RecoveryCodes) == 0 {
		t.Fatal("expected recovery codes when an account is created")
	}
	return resolved.User, resolved.RecoveryCodes
}

func recoveryReq(t *testing.T, path, code string) *http.Request {
	t.Helper()

	req := httptest.NewRequest(http.MethodPost, path,
		strings.NewReader(`{"recovery_code":"`+code+`"}`))
	req.Header.Set("Content-Type", "application/json")
	return req
}

// TestRecoveryCodesAreMintedOnAccountCreation covers the shape of the grant and
// that the database holds hashes rather than the codes themselves.
func TestRecoveryCodesAreMintedOnAccountCreation(t *testing.T) {
	s, db := dbServer(t)
	user, codes := newAccount(t, s, "600001")

	if len(codes) != recoveryCodeCount {
		t.Fatalf("expected %d codes, got %d", recoveryCodeCount, len(codes))
	}

	seen := map[string]bool{}
	for _, code := range codes {
		if !strings.HasPrefix(code, srvauth.RecoveryPrefix) {
			t.Errorf("code %q lacks the %s prefix", code, srvauth.RecoveryPrefix)
		}
		if seen[code] {
			t.Errorf("code %q was issued twice", code)
		}
		seen[code] = true
	}

	var stored models.User
	if err := db.First(&stored, "id = ?", user.ID).Error; err != nil {
		t.Fatalf("loading user: %v", err)
	}

	hashes := splitRecoveryHashes(stored.RecoveryCodes)
	if len(hashes) != recoveryCodeCount {
		t.Fatalf("expected %d stored hashes, got %d", recoveryCodeCount, len(hashes))
	}
	for _, code := range codes {
		if strings.Contains(stored.RecoveryCodes, code) {
			t.Fatal("the column stores a recovery code in the clear")
		}
		if !strings.Contains(stored.RecoveryCodes, srvauth.HashToken(code)) {
			t.Errorf("no hash stored for one of the issued codes")
		}
	}
}

// TestRecoveryUnsticksAFullQuota is the whole point of the feature: the user
// has lost every token they hold and cannot be issued another.
func TestRecoveryUnsticksAFullQuota(t *testing.T) {
	s, db := dbServer(t)
	handler := newRouter(s)
	user, codes := newAccount(t, s, "600002")

	// Fill the quota with tokens whose plaintexts are then "lost".
	if err := db.Model(&models.User{}).Where("id = ?", user.ID).
		UpdateColumn("max_tokens", 2).Error; err != nil {
		t.Fatalf("setting quota: %v", err)
	}
	seedToken(t, s, user)
	seedToken(t, s, user)

	if _, _, err := s.issueToken(t.Context(), user.ID, issueIntent{Name: "blocked"}); err == nil {
		t.Fatal("expected the quota to be exhausted before recovery")
	}

	// Look, without spending a code.
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, recoveryReq(t, "/auth/recovery/tokens", codes[0]))
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 from recovery list, got %d (%s)", rec.Code, rec.Body.String())
	}

	body := decodeJSON(t, rec)
	rows, _ := body["tokens"].([]any)
	if len(rows) != 2 {
		t.Fatalf("expected 2 tokens listed, got %d", len(rows))
	}
	if left, _ := body["recovery_codes_left"].(float64); int(left) != recoveryCodeCount {
		t.Errorf("listing must not spend a code; %v left", body["recovery_codes_left"])
	}

	first, _ := rows[0].(map[string]any)
	victim, _ := first["id"].(string)

	// Delete one, which spends the code.
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, recoveryReq(t, "/auth/recovery/tokens/"+victim+"/delete", codes[0]))
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 from recovery delete, got %d (%s)", rec.Code, rec.Body.String())
	}
	if left, _ := decodeJSON(t, rec)["recovery_codes_left"].(float64); int(left) != recoveryCodeCount-1 {
		t.Errorf("expected one code spent, %v left", left)
	}

	// The slot is free, so issuance works again.
	if _, _, err := s.issueToken(t.Context(), user.ID, issueIntent{Name: "recovered"}); err != nil {
		t.Fatalf("recovery should have freed a quota slot: %v", err)
	}
}

// TestRecoveryCodeIsSingleUse stops a code from becoming a standing backdoor.
func TestRecoveryCodeIsSingleUse(t *testing.T) {
	s, _ := dbServer(t)
	handler := newRouter(s)
	user, codes := newAccount(t, s, "600003")

	seedToken(t, s, user)
	seedToken(t, s, user)

	var tokens []models.APIToken
	if err := s.DB.Where("user_id = ?", user.ID).Find(&tokens).Error; err != nil {
		t.Fatalf("loading tokens: %v", err)
	}

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, recoveryReq(t,
		"/auth/recovery/tokens/"+tokens[0].ID.String()+"/delete", codes[0]))
	if rec.Code != http.StatusOK {
		t.Fatalf("first use should succeed, got %d (%s)", rec.Code, rec.Body.String())
	}

	// The same code again, against the other token.
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, recoveryReq(t,
		"/auth/recovery/tokens/"+tokens[1].ID.String()+"/delete", codes[0]))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("a spent code must be rejected, got %d (%s)", rec.Code, rec.Body.String())
	}

	// And it can no longer even list.
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, recoveryReq(t, "/auth/recovery/tokens", codes[0]))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("a spent code must not list, got %d", rec.Code)
	}

	// A different code still works.
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, recoveryReq(t, "/auth/recovery/tokens", codes[1]))
	if rec.Code != http.StatusOK {
		t.Fatalf("an unused code should still work, got %d", rec.Code)
	}
}

// TestRecoveryCannotDeleteRevokedTokens is the moderation guarantee. Recovery
// codes are held by exactly the people a ban targets, so if a code could clear
// a tombstone it would hand back the quota slot the revocation took.
func TestRecoveryCannotDeleteRevokedTokens(t *testing.T) {
	s, db := dbServer(t)
	handler := newRouter(s)
	user, codes := newAccount(t, s, "600004")

	seedToken(t, s, user)
	var token models.APIToken
	if err := db.Where("user_id = ?", user.ID).First(&token).Error; err != nil {
		t.Fatalf("loading token: %v", err)
	}
	if err := db.Model(&models.APIToken{}).Where("id = ?", token.ID).
		UpdateColumn("revoked_at", gorm.Expr("now()")).Error; err != nil {
		t.Fatalf("revoking: %v", err)
	}

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, recoveryReq(t,
		"/auth/recovery/tokens/"+token.ID.String()+"/delete", codes[0]))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("recovery must not delete a revoked token, got %d (%s)", rec.Code, rec.Body.String())
	}

	var stillThere int64
	if err := db.Model(&models.APIToken{}).Where("id = ?", token.ID).Count(&stillThere).Error; err != nil {
		t.Fatalf("counting: %v", err)
	}
	if stillThere != 1 {
		t.Error("the revoked tombstone was removed by a recovery code")
	}

	// A failed delete must not have cost the user a code.
	var stored models.User
	if err := db.First(&stored, "id = ?", user.ID).Error; err != nil {
		t.Fatalf("loading user: %v", err)
	}
	if left := len(splitRecoveryHashes(stored.RecoveryCodes)); left != recoveryCodeCount {
		t.Errorf("a rejected delete spent a code: %d left", left)
	}
}

// TestRecoveryIsScopedToItsOwnAccount: a code must not reach another user's
// tokens, and must not reveal that theirs exist.
func TestRecoveryIsScopedToItsOwnAccount(t *testing.T) {
	s, db := dbServer(t)
	handler := newRouter(s)

	alice, aliceCodes := newAccount(t, s, "600005")
	bob, _ := newAccount(t, s, "600006")
	seedToken(t, s, alice)
	seedToken(t, s, bob)

	var bobs models.APIToken
	if err := db.Where("user_id = ?", bob.ID).First(&bobs).Error; err != nil {
		t.Fatalf("loading bob's token: %v", err)
	}

	// Alice's list shows only her own.
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, recoveryReq(t, "/auth/recovery/tokens", aliceCodes[0]))
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}
	if rows, _ := decodeJSON(t, rec)["tokens"].([]any); len(rows) != 1 {
		t.Fatalf("expected alice to see exactly 1 token, got %d", len(rows))
	}

	// And her code cannot touch Bob's.
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, recoveryReq(t,
		"/auth/recovery/tokens/"+bobs.ID.String()+"/delete", aliceCodes[0]))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for another account's token, got %d", rec.Code)
	}

	var stillThere int64
	if err := db.Model(&models.APIToken{}).Where("id = ?", bobs.ID).Count(&stillThere).Error; err != nil {
		t.Fatalf("counting: %v", err)
	}
	if stillThere != 1 {
		t.Error("a recovery code deleted another account's token")
	}
}

// TestRecoveryRejectsBadCodes covers the shapes that must fail, and that every
// rejection looks the same.
func TestRecoveryRejectsBadCodes(t *testing.T) {
	s, _ := dbServer(t)
	handler := newRouter(s)
	newAccount(t, s, "600007")

	unknown, err := srvauth.NewRecoveryCode()
	if err != nil {
		t.Fatalf("minting: %v", err)
	}

	cases := map[string]string{
		"empty":            ``,
		"wrong prefix":     `ngp_looks-like-a-token`,
		"handoff prefix":   `ngh_looks-like-a-handoff`,
		"no prefix at all": `abcdef123456`,
		"unknown code":     unknown.Plaintext,
	}

	var bodies []string
	for name, code := range cases {
		t.Run(name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, recoveryReq(t, "/auth/recovery/tokens", code))
			if rec.Code != http.StatusUnauthorized {
				t.Fatalf("expected 401, got %d (%s)", rec.Code, rec.Body.String())
			}
			bodies = append(bodies, rec.Body.String())
		})
	}

	for _, body := range bodies {
		if body != bodies[0] {
			t.Errorf("rejection responses differ, leaking which failure occurred:\n%s\n%s", bodies[0], body)
		}
	}
}

// TestRecoveryNeedsNoToken states the premise: these routes must be reachable
// by a caller holding no credential at all, or they are useless.
func TestRecoveryNeedsNoToken(t *testing.T) {
	s, _ := dbServer(t)
	handler := newRouter(s)
	user, codes := newAccount(t, s, "600008")
	seedToken(t, s, user)

	rec := httptest.NewRecorder()
	req := recoveryReq(t, "/auth/recovery/tokens", codes[0])
	// Deliberately no Authorization header.
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("recovery must work without a token, got %d (%s)", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("WWW-Authenticate") != "" {
		t.Error("recovery must not issue an auth challenge; it is public by design")
	}
}

// TestRecoveryListLeaksNoSecret: the metadata a code buys is the same
// non-secret summary the owner's own listing returns.
func TestRecoveryListLeaksNoSecret(t *testing.T) {
	s, _ := dbServer(t)
	handler := newRouter(s)
	user, codes := newAccount(t, s, "600009")
	token := seedToken(t, s, user)

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, recoveryReq(t, "/auth/recovery/tokens", codes[0]))
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}

	body := rec.Body.String()
	if strings.Contains(body, token) {
		t.Error("recovery listing leaks a token plaintext")
	}
	if strings.Contains(body, srvauth.HashToken(token)) {
		t.Error("recovery listing leaks a token hash")
	}
	for _, code := range codes {
		if strings.Contains(body, code) {
			t.Error("recovery listing echoes a recovery code")
		}
	}
}
