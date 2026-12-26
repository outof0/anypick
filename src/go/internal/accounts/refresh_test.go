package accounts

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/outof0/anypick/go/internal/anyerr"
)

func TestSaveLiveIntoExistingAccount(t *testing.T) {
	svc, st := testService(t)
	ctx := context.Background()

	seedGrokRenewal(t, "orig@grok.xai")
	if _, err := svc.Save(ctx, "grok", "acc-a", false); err != nil {
		t.Fatal(err)
	}
	seedGrokRenewal(t, "refreshed@grok.xai")
	pv, err := svc.Providers.Get("grok")
	if err != nil {
		t.Fatal(err)
	}
	name, err := svc.saveLiveIntoExistingAccount(ctx, pv, "acc-a")
	if err != nil {
		t.Fatalf("saveLiveIntoExistingAccount: %v", err)
	}
	if name != "acc-a" {
		t.Fatalf("name=%q want acc-a", name)
	}
	got, _ := st.Get(context.Background(), "grok", "acc-a")
	if got.Meta.Identity != "refreshed@grok.xai" {
		t.Fatalf("Identity=%q want refreshed@grok.xai", got.Meta.Identity)
	}
}

func TestSaveLiveIntoExistingAccountMissing(t *testing.T) {
	svc, _ := testService(t)
	ctx := context.Background()
	pv, err := svc.Providers.Get("grok")
	if err != nil {
		t.Fatal(err)
	}
	_, err = svc.saveLiveIntoExistingAccount(ctx, pv, "nope")
	if err == nil {
		t.Fatal("want error for missing account")
	}
	var ae *anyerr.Error
	if !errors.As(err, &ae) || ae.Code != "ACCOUNT_NOT_FOUND" {
		t.Fatalf("want ACCOUNT_NOT_FOUND, got %v", err)
	}
}

func TestRestoreCheckpointQuiet(t *testing.T) {
	svc, _ := testService(t)
	ctx := context.Background()
	seedGrokLive(t, "cp@grok.xai")
	cp, err := svc.CheckpointLiveAuth(ctx, "grok", false)
	if err != nil {
		t.Fatal(err)
	}
	seedGrokLive(t, "mutated@grok.xai")
	if err := svc.restoreCheckpointQuiet(ctx, cp); err != nil {
		t.Fatalf("restoreCheckpointQuiet: %v", err)
	}
	if _, err := os.Stat(cp.Directory); !os.IsNotExist(err) {
		t.Fatalf("checkpoint dir should be removed after restoreCheckpointQuiet")
	}
	raw, _ := os.ReadFile(os.Getenv("GROK_AUTH_PATH"))
	if !contains(string(raw), "cp@grok.xai") {
		t.Fatalf("live not restored: %s", raw)
	}
}

func TestUseRefreshesPreviousWhenLivePresent(t *testing.T) {
	svc, st := testService(t)
	ctx := context.Background()

	seedGrokRenewal(t, "a@grok.xai")
	if _, err := svc.Save(ctx, "grok", "acc-a", false); err != nil {
		t.Fatal(err)
	}
	seedGrokLive(t, "b@grok.xai")
	if _, err := svc.Save(ctx, "grok", "acc-b", false); err != nil {
		t.Fatal(err)
	}
	if err := st.SetActiveContext(context.Background(), "grok", "acc-a"); err != nil {
		t.Fatal(err)
	}
	seedGrokRenewal(t, "a-refreshed@grok.xai")
	res, err := svc.Use(ctx, "grok", "acc-b", UseOptions{})
	if err != nil {
		t.Fatalf("Use with refresh: %v", err)
	}
	if !res.RefreshedPrevious || res.RefreshedAccount != "acc-a" {
		t.Fatalf("want RefreshedPrevious=true acc-a, got %#v", res)
	}
	got, _ := st.Get(context.Background(), "grok", "acc-a")
	if got.Meta.Identity != "a-refreshed@grok.xai" {
		t.Fatalf("acc-a not refreshed: %q", got.Meta.Identity)
	}
}

func seedGrokRenewal(t *testing.T, email string) {
	t.Helper()
	path := os.Getenv("GROK_AUTH_PATH")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	body := fmt.Sprintf(`{"sess":{"email":%q,"access_token":%q,"refresh_token":"same-grant"}}`, email, "at-"+email)
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestUsePreservesNativeSnapshotAfterAnExternalLogin(t *testing.T) {
	for _, id := range []string{"codex", "opencode", "kiro", "grok"} {
		t.Run(id, func(t *testing.T) {
			svc, st, _ := fullService(t)
			ctx := context.Background()
			dir := t.TempDir()
			path := filepath.Join(dir, "auth.json")
			var credential func(string) string
			switch id {
			case "codex":
				t.Setenv("CODEX_HOME", dir)
				t.Setenv("CODEX_AUTH_PATH", path)
				credential = func(workspace string) string {
					// One email can have credentials for multiple workspaces.
					jwt := "header." + base64.RawURLEncoding.EncodeToString([]byte(`{"email":"same@example.test","sub":"same-user"}`)) + ".signature"
					return fmt.Sprintf(`{"OPENAI_API_KEY":"shared-key","tokens":{"account_id":%q,"id_token":%q,"access_token":%q}}`, workspace, jwt, "at-"+workspace)
				}
			case "opencode":
				t.Setenv("OPENCODE_AUTH_PATH", path)
				credential = func(id string) string {
					return fmt.Sprintf(`{"openai":{"type":"oauth","accountId":%q,"access":%q}}`, id, "at-"+id)
				}
			case "kiro":
				t.Setenv("ANYPICK_KIRO_NO_KEYCHAIN", "1")
				t.Setenv("ANYPICK_KIRO_SECRET_DB", filepath.Join(t.TempDir(), "secrets.db"))
				t.Setenv("KIRO_SSO_CACHE_DIR", dir)
				credential = func(id string) string {
					return fmt.Sprintf(`{"profileArn":%q,"accessToken":%q}`, "arn:example/profile/"+id, "at-"+id)
				}
			case "grok":
				t.Setenv("GROK_AUTH_PATH", path)
				credential = func(id string) string {
					return fmt.Sprintf(`{"session":{"access_token":%q,"email":%q}}`, "at-"+id, id+"@example.test")
				}
			}
			write := func(name string) {
				t.Helper()
				if err := os.WriteFile(path, []byte(credential(name)), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			for _, name := range []string{"previous", "target"} {
				write(name)
				if _, err := svc.Save(ctx, id, name, false); err != nil {
					t.Fatal(err)
				}
			}
			if err := st.SetActiveContext(ctx, id, "previous"); err != nil {
				t.Fatal(err)
			}
			write("external")
			result, err := svc.Use(ctx, id, "target", UseOptions{NoProxy: true})
			if err != nil || result.RefreshedPrevious {
				t.Fatalf("switch refreshed a different native login: %v", err)
			}
			previous, err := st.Require(ctx, id, "previous")
			if err != nil {
				t.Fatal(err)
			}
			raw, err := os.ReadFile(filepath.Join(previous.SnapshotDir, "auth.json"))
			if err != nil || string(raw) != credential("previous") {
				t.Fatal("the previous account's snapshot was replaced")
			}
		})
	}
}

func TestUseRejectsExpiredWorkBuddyBeforeRestoringNativeAuth(t *testing.T) {
	svc, st, _ := fullService(t)
	ctx := context.Background()
	root := t.TempDir()
	path := filepath.Join(root, "auth.json")
	t.Setenv("WORKBUDDY_AUTH_PATH", path)
	t.Setenv("WORKBUDDY_NATIVE_AUTH_PATH", filepath.Join(root, "native.info"))
	credential := func(id string, expires time.Time) string {
		claims := fmt.Sprintf(`{"sub":%q,"exp":%d}`, id, expires.Unix())
		token := "header." + base64.RawURLEncoding.EncodeToString([]byte(claims)) + ".signature"
		return fmt.Sprintf(`{"version":1,"kind":"subscription","userId":%q,"accessToken":%q}`, id, token)
	}
	dead := credential("expired", time.Now().Add(-time.Hour))
	live := credential("working", time.Now().Add(time.Hour))
	for _, item := range []struct{ name, body string }{{"expired", dead}, {"working", live}} {
		if err := os.WriteFile(path, []byte(item.body), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := svc.Save(ctx, "workbuddy", item.name, false); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.SetActiveContext(ctx, "workbuddy", "working"); err != nil {
		t.Fatal(err)
	}
	_, err := svc.Use(ctx, "workbuddy", "expired", UseOptions{NoProxy: true})
	var ae *anyerr.Error
	if !errors.As(err, &ae) || ae.Code != "AUTH_REQUIRED" {
		t.Fatalf("expected AUTH_REQUIRED, got %v", err)
	}
	got, err := os.ReadFile(path)
	if err != nil || string(got) != live {
		t.Fatal("switch replaced the working login")
	}
	if active, err := st.GetActive(ctx, "workbuddy"); err != nil || active != "working" {
		t.Fatalf("active = %q, err = %v", active, err)
	}
}

func TestUseKeepsNewerGrokGrantSavedByProxy(t *testing.T) {
	svc, st, _ := fullService(t)
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "auth.json")
	t.Setenv("GROK_AUTH_PATH", path)
	credential := func(access, grant, sub string, expiry time.Time) string {
		claims := fmt.Sprintf(`{"sub":%q,"iss":"https://auth.x.ai"}`, sub)
		jwt := access + "." + base64.RawURLEncoding.EncodeToString([]byte(claims)) + ".signature"
		return fmt.Sprintf(`{"session":{"key":%q,"refresh_token":%q,"expires_at":%q}}`, jwt, grant, expiry.UTC().Format(time.RFC3339))
	}
	now := time.Now()
	newer := credential("new", "new-refresh", "previous", now.Add(time.Hour))
	old := credential("old", "spent-refresh", "previous", now.Add(-time.Hour))
	for _, item := range []struct{ name, body string }{
		{"previous", newer}, {"target", credential("target", "target-refresh", "target", now.Add(time.Hour))},
	} {
		if err := os.WriteFile(path, []byte(item.body), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := svc.Save(ctx, "grok", item.name, false); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.SetActiveContext(ctx, "grok", "previous"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	result, err := svc.Use(ctx, "grok", "target", UseOptions{NoProxy: true})
	if err != nil || result.RefreshedPrevious {
		t.Fatalf("switch accepted the older grant: %v", err)
	}
	a, err := st.Require(ctx, "grok", "previous")
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(a.SnapshotDir, "auth.json"))
	if err != nil || string(raw) != newer {
		t.Fatal("the rotated grant was replaced")
	}
}

func TestUseDoesNotOverwritePreviousWithADifferentLogin(t *testing.T) {
	svc, st := testService(t)
	ctx := context.Background()
	credPath := filepath.Join(t.TempDir(), "claude-creds.json")
	t.Setenv("ANYPICK_CLAUDE_CREDENTIALS_PATH", credPath)

	seedClaudeLive(t, "a@x.dev", "at-a", "rt-a")
	if _, err := svc.Save(ctx, "claude", "acc-a", false); err != nil {
		t.Fatal(err)
	}
	seedClaudeLive(t, "b@x.dev", "at-b", "rt-b")
	if _, err := svc.Save(ctx, "claude", "acc-b", false); err != nil {
		t.Fatal(err)
	}
	if err := st.SetActiveContext(context.Background(), "claude", "acc-a"); err != nil {
		t.Fatal(err)
	}
	seedClaudeLive(t, "stranger@x.dev", "at-s", "rt-s")

	res, err := svc.Use(ctx, "claude", "acc-b", UseOptions{})
	if err != nil {
		t.Fatalf("Use: %v", err)
	}
	if res.RefreshedPrevious {
		t.Fatalf("different live login was written onto the account being left: %#v", res)
	}
	got, _ := st.Get(context.Background(), "claude", "acc-a")
	if got == nil || got.Meta.Identity != "a@x.dev" {
		t.Fatalf("acc-a identity = %+v, want a@x.dev", got)
	}
}

func TestUseClaudeRefreshesOnlyThePreviousLogin(t *testing.T) {
	credential := func(account, org, email, access, refresh string, expiry int64) string {
		return fmt.Sprintf(`{"claudeAiOauth":{"accountUuid":%q,"organizationUuid":%q,"email":%q,"accessToken":%q,"refreshToken":%q,"subscriptionType":"team","expiresAt":%d}}`,
			account, org, email, access, refresh, expiry)
	}
	savedExpiry := time.Now().Add(2 * time.Hour).UnixMilli()
	for _, tc := range []struct {
		name        string
		email       string
		live        string
		wantMatch   bool
		wantRefresh bool
	}{
		{
			name:        "both tokens rotated without email",
			live:        credential("personal", "org-a", "", "new-access", "new-refresh", savedExpiry+1),
			wantMatch:   true,
			wantRefresh: true,
		},
		{
			name:      "same login with an older live grant",
			live:      credential("personal", "org-a", "", "stale-access", "stale-refresh", savedExpiry-1),
			wantMatch: true,
		},
		{
			name:  "different account with the same email",
			email: "shared@example.com",
			live:  credential("unrelated", "org-a", "shared@example.com", "new-access", "new-refresh", savedExpiry+1),
		},
		{
			name:  "same account in a different organization",
			email: "shared@example.com",
			live:  credential("personal", "org-b", "shared@example.com", "new-access", "new-refresh", savedExpiry+1),
		},
		{
			name:  "tokens cleared with the same account metadata",
			email: "shared@example.com",
			live:  credential("personal", "org-a", "shared@example.com", "", "", 0),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, st, _ := fullService(t)
			ctx := context.Background()
			path := filepath.Join(t.TempDir(), "creds.json")
			t.Setenv("ANYPICK_CLAUDE_NO_KEYCHAIN", "1")
			t.Setenv("ANYPICK_CLAUDE_CREDENTIALS_PATH", path)
			writeLive := func(body string) {
				t.Helper()
				if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			original := credential("personal", "org-a", tc.email, "old-access", "old-refresh", savedExpiry)
			writeLive(original)
			if _, err := svc.Save(ctx, "claude", "personal", false); err != nil {
				t.Fatal(err)
			}
			writeLive(credential("work", "org-b", "", "work-access", "work-refresh", 0))
			if _, err := svc.Save(ctx, "claude", "work", false); err != nil {
				t.Fatal(err)
			}
			if err := st.SetActiveContext(ctx, "claude", "personal"); err != nil {
				t.Fatal(err)
			}
			writeLive(tc.live)
			current, err := svc.Current(ctx, "claude")
			if err != nil {
				t.Fatal(err)
			}
			if current.IsLiveMatch != tc.wantMatch || !current.LiveMatchKnown {
				t.Errorf("live match = %v, known = %v, want %v and known", current.IsLiveMatch, current.LiveMatchKnown, tc.wantMatch)
			}
			switchResult, err := svc.Use(ctx, "claude", "work", UseOptions{})
			if err != nil {
				t.Fatal(err)
			}
			if switchResult.RefreshedPrevious != tc.wantRefresh {
				t.Errorf("refreshed previous = %v, want %v", switchResult.RefreshedPrevious, tc.wantRefresh)
			}
			if _, err := svc.Use(ctx, "claude", "personal", UseOptions{}); err != nil {
				t.Fatal(err)
			}
			want := original
			if tc.wantRefresh {
				want = tc.live
			}
			restored, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if strings.TrimSpace(string(restored)) != want {
				t.Fatal("switching back restored the wrong credential snapshot")
			}
		})
	}
}

func TestUseClaudeChecksSavedLoginBeforeReplacingLiveAuth(t *testing.T) {
	now := time.Now()
	expired := now.Add(-time.Hour).UnixMilli()
	future := now.Add(time.Hour).UnixMilli()
	for _, tc := range []struct {
		name       string
		oauth      string
		wantUsable bool
	}{
		{"cleared tokens", `"accessToken":"","refreshToken":""`, false},
		{"expired access without refresh", fmt.Sprintf(`"accessToken":"target","expiresAt":%d`, expired), false},
		{"both expired", fmt.Sprintf(`"accessToken":"target","expiresAt":%d,"refreshToken":"refresh","refreshTokenExpiresAt":%d`, expired, expired), false},
		{"refresh may renew access", fmt.Sprintf(`"accessToken":"target","expiresAt":%d,"refreshToken":"refresh","refreshTokenExpiresAt":%d`, expired, future), true},
		{"legacy refresh without deadline", fmt.Sprintf(`"accessToken":"target","expiresAt":%d,"refresh_token":"legacy"`, expired), true},
		{"access valid despite expired refresh", fmt.Sprintf(`"accessToken":"target","expiresAt":%d,"refreshToken":"refresh","refreshTokenExpiresAt":%d`, future, expired), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, st, _ := fullService(t)
			ctx := context.Background()
			path := filepath.Join(t.TempDir(), "creds.json")
			t.Setenv("ANYPICK_CLAUDE_NO_KEYCHAIN", "1")
			t.Setenv("ANYPICK_CLAUDE_CREDENTIALS_PATH", path)

			target := `{"claudeAiOauth":{"accountUuid":"target",` + tc.oauth + `}}`
			live := `{"claudeAiOauth":{"accountUuid":"live","accessToken":"fixture-live"}}`
			for _, item := range []struct{ name, body string }{{"target", target}, {"live", live}} {
				if err := os.WriteFile(path, []byte(item.body), 0o600); err != nil {
					t.Fatal(err)
				}
				if _, err := svc.Save(ctx, "claude", item.name, false); err != nil {
					t.Fatal(err)
				}
			}
			if err := st.SetActiveContext(ctx, "claude", "live"); err != nil {
				t.Fatal(err)
			}

			_, err := svc.Use(ctx, "claude", "target", UseOptions{})
			wantAccount, wantBody := "live", live
			if tc.wantUsable {
				if err != nil {
					t.Fatal(err)
				}
				wantAccount, wantBody = "target", target
			} else {
				var authErr *anyerr.Error
				if !errors.As(err, &authErr) || authErr.Code != "AUTH_REQUIRED" || len(authErr.Suggestions) == 0 {
					t.Fatalf("expected actionable AUTH_REQUIRED, got %v", err)
				}
			}
			active, err := st.GetActive(ctx, "claude")
			if err != nil || active != wantAccount {
				t.Fatalf("active account = %q (%v), want %q", active, err, wantAccount)
			}
			got, err := os.ReadFile(path)
			if err != nil || strings.TrimSpace(string(got)) != wantBody {
				t.Fatal("switch left the wrong live credential")
			}
		})
	}
}
