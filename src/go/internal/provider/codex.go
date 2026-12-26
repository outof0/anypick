package provider

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/outof0/anypick/go/internal/anyerr"
	"github.com/outof0/anypick/go/internal/atomicfile"
	"github.com/outof0/anypick/go/internal/browserlogin"
	"github.com/outof0/anypick/go/internal/transport"
)

// codex manages Codex credentials. Live auth is ~/.codex/auth.json;
// detection, backup, restore, and snapshot matching all use that one authority.
type codex struct{ home string }

const codexLoginMethodID = "chatgpt-subscription"

func newCodex(home string) *codex { return &codex{home: home} }

func (p *codex) ID() string          { return "codex" }
func (p *codex) Name() string        { return "OpenAI Codex" }
func (p *codex) Description() string { return "Manages ~/.codex/auth.json" }
func (p *codex) CanProxy() bool      { return true }

func (p *codex) AccountAdapter(accountName string, proxyEnabled bool) transport.Adapter {
	return transport.CodexAccountAdapter(p.ID(), accountName, proxyEnabled)
}

func (p *codex) loginCommand() browserlogin.Command {
	names := []string{"codex"}
	extraPaths := []string{
		filepath.Join(expandHome(p.home), ".local", "bin", "codex"),
		"/opt/homebrew/bin/codex",
		"/usr/local/bin/codex",
	}
	if env := os.Getenv("CODEX_BINARY"); env != "" {
		// An explicit test/user override must win over a host-installed Codex
		// found in ExtraPaths; otherwise a profile login can silently launch a
		// different binary than the caller selected.
		extraPaths = append([]string{env}, extraPaths...)
	}
	return browserlogin.Command{
		Names:      names,
		ExtraPaths: extraPaths,
		Args:       []string{"login"},
	}
}

func (p *codex) LoginMethods() []LoginMethod {
	return []LoginMethod{
		browserlogin.Availability(LoginMethod{
			ID:          codexLoginMethodID,
			Label:       "ChatGPT subscription",
			Description: "OpenAI Codex browser sign-in",
			Provenance:  "official",
			Preferred:   true,
			Source:      "codex",
		}, p.loginCommand()),
	}
}

// Login asserts the file credential store first so the OAuth flow lands in
// auth.json where snapshots can see it.
func (p *codex) Login(ctx context.Context, methodID, source string) error {
	if methodID != codexLoginMethodID || (source != "" && source != "codex") {
		return anyerr.Newf("Unknown Codex sign-in method.", "PROVIDER_LOGIN_METHOD_UNKNOWN")
	}
	if err := AssertFileCredentialStore(p.codexHome()); err != nil {
		return err
	}
	return browserlogin.Run(ctx, p.loginCommand(), expandHome(p.home))
}

func (p *codex) codexHome() string {
	if env := os.Getenv("CODEX_HOME"); env != "" {
		return expandHome(env)
	}
	return filepath.Join(expandHome(p.home), ".codex")
}

func (p *codex) authPath() string {
	if env := os.Getenv("CODEX_AUTH_PATH"); env != "" {
		return expandHome(env)
	}
	return filepath.Join(p.codexHome(), "auth.json")
}

// codexAuthJSON reports whether the parsed auth.json holds API key or OAuth
// token material.
func codexAuthJSON(data map[string]json.RawMessage) bool {
	if raw, ok := data["OPENAI_API_KEY"]; ok {
		var s string
		if json.Unmarshal(raw, &s) == nil && strings.TrimSpace(s) != "" {
			return true
		}
	}
	raw, ok := data["tokens"]
	if !ok {
		return false
	}
	var tokens map[string]json.RawMessage
	if json.Unmarshal(raw, &tokens) != nil {
		return false
	}
	for _, key := range []string{"access_token", "refresh_token", "id_token"} {
		if _, ok := tokens[key]; ok {
			return true
		}
	}
	return false
}

func (p *codex) DetectLive() (LiveAuthStatus, error) {
	// A non-file credential store means auth.json is not the authoritative
	// login; report absence with remediation instead of a false positive.
	store := InspectCodexCredentialStore(p.codexHome())
	if !store.SupportsSnapshotSwitch {
		return LiveAuthStatus{
			Details: "Credential store: " + string(store.Mode) + ". " + CodexCredentialStoreGuidance(store),
		}, nil
	}
	path := p.authPath()
	raw, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return LiveAuthStatus{}, nil
		}
		return LiveAuthStatus{}, err
	}
	var data map[string]json.RawMessage
	if err := json.Unmarshal(raw, &data); err != nil {
		return LiveAuthStatus{Present: true, Details: "auth.json present (unreadable)"}, nil
	}
	if !codexAuthJSON(data) {
		return LiveAuthStatus{}, nil
	}
	info := codexSnapshotInfo(data)
	status := LiveAuthStatus{Present: true, Identity: info.Identity}
	if v, ok := data["auth_mode"]; ok {
		var mode string
		if json.Unmarshal(v, &mode) == nil && mode != "" {
			status.Details = mode
		}
	}
	if tokensRaw, ok := data["tokens"]; ok {
		var tokens map[string]json.RawMessage
		if json.Unmarshal(tokensRaw, &tokens) == nil {
			if idRaw, ok := tokens["account_id"]; ok {
				var id string
				if json.Unmarshal(idRaw, &id) == nil && id != "" {
					status.AccountID = id
					suffix := id
					if len(suffix) > 8 {
						suffix = suffix[:8]
					}
					if status.Details != "" {
						status.Details += " "
					}
					status.Details += "acct:" + suffix
				}
			}
		}
	}
	return status, nil
}

func (p *codex) Backup(destDir string) (SnapshotInfo, error) {
	// auth.json is only the authoritative login when the credential store is
	// file-backed; snapshotting under keyring/auto would capture a stale file.
	if err := AssertFileCredentialStore(p.codexHome()); err != nil {
		return SnapshotInfo{}, err
	}
	src := p.authPath()
	if _, err := os.Stat(src); err != nil {
		if os.IsNotExist(err) {
			return SnapshotInfo{}, anyerr.Newf(
				"No live Codex auth.json found at "+src+". Log in first, then save.",
				"NO_LIVE_AUTH",
				anyerr.WithSuggestions("Sign in with the official tool, then try again."),
			)
		}
		return SnapshotInfo{}, err
	}
	data, err := os.ReadFile(src)
	if err != nil {
		return SnapshotInfo{}, err
	}
	dest := filepath.Join(destDir, "auth.json")
	if err := os.WriteFile(dest, data, 0o600); err != nil {
		return SnapshotInfo{}, err
	}
	info := SnapshotInfo{}
	var parsed map[string]json.RawMessage
	if json.Unmarshal(data, &parsed) == nil {
		info = codexSnapshotInfo(parsed)
	}
	return info, nil
}

// Restore refuses to write auth.json unless it is the authoritative Codex
// credential store: with keyring/auto storage a successful-looking write would
// leave the real CLI login untouched while AnyPick reports success.
func (p *codex) Restore(srcDir string) error {
	if err := AssertFileCredentialStore(p.codexHome()); err != nil {
		return err
	}
	src := filepath.Join(srcDir, "auth.json")
	data, err := os.ReadFile(src)
	if err != nil {
		if os.IsNotExist(err) {
			return fmt.Errorf("snapshot is missing auth.json: %s", src)
		}
		return err
	}
	dest := p.authPath()
	// dest is the user's live ~/.codex/auth.json (ADR 0004): replace by
	// rename, never truncate in place.
	return atomicfile.Write(dest, data, 0o600)
}

// PreflightRestore refuses before any checkpoint is taken so an unsafe
// owner/store fails without rollback work.
func (p *codex) PreflightRestore(_ string) error {
	return AssertFileCredentialStore(p.codexHome())
}

func (p *codex) DescribeSnapshot(srcDir string) (SnapshotInfo, error) {
	data, err := os.ReadFile(filepath.Join(srcDir, "auth.json"))
	if err != nil {
		if os.IsNotExist(err) {
			return SnapshotInfo{}, nil
		}
		return SnapshotInfo{}, err
	}
	var parsed map[string]json.RawMessage
	if json.Unmarshal(data, &parsed) != nil {
		return SnapshotInfo{}, nil
	}
	return codexSnapshotInfo(parsed), nil
}

// SnapshotMatchesLive compares the stable login (account id + id-token
// identity), ignoring rotated access/refresh material. The Codex desktop app
// keeps its own signed-in account, so a mismatch here is how callers know
// the quota read from auth.json belongs to a different login than the
// active one — and must be suppressed rather than displayed on it.
func (p *codex) SnapshotMatchesLive(srcDir string) (bool, bool, error) {
	return p.SnapshotFilesMatchLive(snapshotFilesAt(srcDir))
}

func (p *codex) SnapshotFilesMatchLive(file SnapshotFileReader) (bool, bool, error) {
	liveRaw, err := os.ReadFile(p.authPath())
	if err != nil {
		if os.IsNotExist(err) {
			return false, true, nil
		}
		return false, false, err
	}
	return codexSnapshotMatchesAuth(file, liveRaw)
}

func codexSnapshotMatchesAuth(file SnapshotFileReader, liveRaw []byte) (bool, bool, error) {
	snapRaw, err := file("auth.json")
	if err != nil {
		if os.IsNotExist(err) {
			return false, true, nil
		}
		return false, false, err
	}
	var live, snap map[string]json.RawMessage
	if json.Unmarshal(liveRaw, &live) != nil || json.Unmarshal(snapRaw, &snap) != nil {
		return false, true, nil
	}
	return codexSameLogin(live, snap), true, nil
}

func (p *codex) SameSavedLogin(savedDir, stagedDir string) (bool, error) {
	return sameSnapshotAuth(savedDir, stagedDir, "auth.json", codexSameLogin)
}

func codexSameLogin(live, snap map[string]json.RawMessage) bool {
	liveKey := strings.TrimSpace(stringField(live, "OPENAI_API_KEY"))
	snapKey := strings.TrimSpace(stringField(snap, "OPENAI_API_KEY"))
	if liveKey != snapKey {
		return false
	}
	var liveTokens, snapTokens map[string]json.RawMessage
	_ = json.Unmarshal(live["tokens"], &liveTokens)
	_ = json.Unmarshal(snap["tokens"], &snapTokens)
	if len(liveTokens) == 0 && len(snapTokens) == 0 {
		return liveKey != ""
	}
	liveAccess, liveRefresh := stringField(liveTokens, "access_token"), stringField(liveTokens, "refresh_token")
	snapAccess, snapRefresh := stringField(snapTokens, "access_token"), stringField(snapTokens, "refresh_token")
	if firstNonEmpty(liveAccess, liveRefresh) == "" || firstNonEmpty(snapAccess, snapRefresh) == "" ||
		codexOAuthFingerprint(liveTokens) != codexOAuthFingerprint(snapTokens) {
		return false
	}
	email, subject := codexTokenOwner(liveTokens)
	return email != "" || subject != "" || sameNonempty(liveAccess, snapAccess) || sameNonempty(liveRefresh, snapRefresh)
}

func sameSnapshotAuth(savedDir, stagedDir, filename string, match func(map[string]json.RawMessage, map[string]json.RawMessage) bool) (bool, error) {
	var saved, staged map[string]json.RawMessage
	for _, item := range []struct {
		dir string
		out *map[string]json.RawMessage
	}{{savedDir, &saved}, {stagedDir, &staged}} {
		raw, err := os.ReadFile(filepath.Join(item.dir, filename))
		if err != nil {
			return false, err
		}
		if err := json.Unmarshal(raw, item.out); err != nil {
			return false, err
		}
	}
	return match(staged, saved), nil
}

func codexOAuthLoginFingerprint(data map[string]json.RawMessage) string {
	var tokens map[string]json.RawMessage
	if json.Unmarshal(data["tokens"], &tokens) != nil {
		return ""
	}
	return codexOAuthFingerprint(tokens)
}

func codexOAuthFingerprint(tokens map[string]json.RawMessage) string {
	var parts []string
	if acct := stringField(tokens, "account_id"); acct != "" {
		parts = append(parts, "acct:"+acct)
	}
	email, sub := codexTokenOwner(tokens)
	if email != "" {
		parts = append(parts, "email:"+strings.ToLower(strings.TrimSpace(email)))
	}
	if sub != "" {
		parts = append(parts, "sub:"+sub)
	}
	if len(parts) == 0 {
		return ""
	}
	return strings.Join(parts, "|")
}

func codexTokenOwner(tokens map[string]json.RawMessage) (email, subject string) {
	id, access := jwtClaims(stringField(tokens, "id_token")), jwtClaims(stringField(tokens, "access_token"))
	return firstNonEmpty(
		stringClaim(id, "email"), stringClaim(access, "email"),
		nestedEmail(access, "https://api.openai.com/profile"), nestedEmail(id, "https://api.openai.com/profile"),
	), firstNonEmpty(stringClaim(id, "sub"), stringClaim(access, "sub"))
}

// codexSnapshotInfo extracts a best-effort display identity the same way
// extractCodexIdentity does: email/name from JWT claims, then chatgpt:<id>,
// then "API key".
func codexSnapshotInfo(data map[string]json.RawMessage) SnapshotInfo {
	tokensRaw, ok := data["tokens"]
	if !ok {
		if keyRaw, ok := data["OPENAI_API_KEY"]; ok {
			var key string
			if json.Unmarshal(keyRaw, &key) == nil && strings.TrimSpace(key) != "" {
				return SnapshotInfo{Identity: "API key"}
			}
		}
		return SnapshotInfo{}
	}
	var tokens map[string]json.RawMessage
	if json.Unmarshal(tokensRaw, &tokens) != nil {
		return SnapshotInfo{}
	}
	fromID := jwtClaims(stringField(tokens, "id_token"))
	fromAccess := jwtClaims(stringField(tokens, "access_token"))

	email := firstNonEmpty(
		stringClaim(fromID, "email"),
		stringClaim(fromAccess, "email"),
		nestedEmail(fromAccess, "https://api.openai.com/profile"),
		nestedEmail(fromID, "https://api.openai.com/profile"),
	)
	if email != "" {
		return SnapshotInfo{Identity: email}
	}
	if name := firstNonEmpty(stringClaim(fromID, "name"), stringClaim(fromAccess, "name")); name != "" {
		return SnapshotInfo{Identity: name}
	}
	if acct := stringField(tokens, "account_id"); acct != "" {
		suffix := acct
		if len(suffix) > 8 {
			suffix = suffix[:8]
		}
		return SnapshotInfo{Identity: "chatgpt:" + suffix}
	}
	return SnapshotInfo{}
}

func stringField(m map[string]json.RawMessage, key string) string {
	raw, ok := m[key]
	if !ok {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) != nil {
		return ""
	}
	return s
}

func stringClaim(claims map[string]interface{}, key string) string {
	if claims == nil {
		return ""
	}
	if v, ok := claims[key].(string); ok && strings.TrimSpace(v) != "" {
		return strings.TrimSpace(v)
	}
	return ""
}

func nestedEmail(claims map[string]interface{}, profileKey string) string {
	if claims == nil {
		return ""
	}
	profile, ok := claims[profileKey].(map[string]interface{})
	if !ok {
		return ""
	}
	return stringClaim(profile, "email")
}

func jwtClaims(token string) map[string]interface{} {
	if token == "" {
		return nil
	}
	parts := strings.Split(token, ".")
	if len(parts) < 2 || parts[1] == "" {
		return nil
	}
	b64 := strings.NewReplacer("-", "+", "_", "/").Replace(parts[1])
	if pad := len(b64) % 4; pad != 0 {
		b64 += strings.Repeat("=", 4-pad)
	}
	payload, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		return nil
	}
	var claims map[string]interface{}
	if json.Unmarshal(payload, &claims) != nil {
		return nil
	}
	return claims
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

func expandHome(p string) string {
	if p == "~" || strings.HasPrefix(p, "~/") {
		home, err := os.UserHomeDir()
		if err == nil {
			return filepath.Join(home, strings.TrimPrefix(strings.TrimPrefix(p, "~"), "/"))
		}
	}
	return p
}

func (codex *codex) ShortName() string { return "Codex" }
