package desktop

import (
	"bytes"
	"context"
	"github.com/outof0/anypick/go/internal/bindings"
	"github.com/outof0/anypick/go/internal/client"
	"os"
	"strings"
	"testing"

	"github.com/outof0/anypick/go/internal/accounts"
	"github.com/outof0/anypick/go/internal/pools"
	"github.com/outof0/anypick/go/internal/proxy"
	"github.com/outof0/anypick/go/internal/refs"
)

func TestPoolConfigurationPublishesCompatibleRouteAndPreservesStateOnInvalidMember(t *testing.T) {
	env := newTrayEnv(t)
	wireActivation(t, env)
	ctx := context.Background()
	poolStore := &pools.Store{Root: env.Root, DB: env.Deps.Store.DB.DB}
	env.Deps.Pools = pools.NewService(poolStore)
	env.Deps.Proxy.Pools = poolStore
	t.Cleanup(env.Deps.Proxy.Close)
	for _, name := range []string{"work", "personal"} {
		if _, err := env.Svc.SaveInput(ctx, "deepseek", name, accounts.CredentialInput{
			Kind: "api-key", Secret: "sk-" + name, Profile: "global",
		}, true); err != nil {
			t.Fatal(err)
		}
	}
	var out bytes.Buffer
	srv := New(env.Deps, strings.NewReader(""), &out)
	mutate := func(id string, enabled bool, names []string) Result {
		t.Helper()
		return runCorrectnessMutation(t, srv, &out, map[string]interface{}{
			"version": 1, "requestId": id, "operation": "pool-configure",
			"providerId": "deepseek", "enabled": enabled,
			"strategy": "round-robin", "sourceIds": names,
		})
	}
	if result := mutate("configure", true, []string{"work", "personal"}); result.Status != "success" {
		t.Fatalf("configure: %+v", result)
	}
	snap, err := srv.buildSnapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var actionID string
	for _, action := range snap.Actions {
		if action.SourceID != refs.SerializeRef(refs.AccountPoolRef("deepseek")) {
			continue
		}
		if action.ClientID == "gemini" || action.ClientID == "kiro" {
			t.Fatalf("unsupported pool route published: %+v", action)
		}
		if action.ClientID == "claude" {
			actionID = action.ID
		}
	}
	if actionID == "" {
		t.Fatal("configured pool is missing from Change Connection")
	}
	if result := mutate("invalid", true, []string{"missing"}); result.Status == "success" {
		t.Fatal("missing pool member accepted")
	}
	saved, err := env.Deps.Pools.GetContext(ctx, "deepseek")
	if err != nil || saved == nil || len(saved.Members) != 2 || saved.Strategy != "round-robin" {
		t.Fatalf("invalid update changed pool: %+v, %v", saved, err)
	}
	if result := mutate("disabled", false, []string{"work", "personal"}); result.Status != "success" {
		t.Fatalf("disable: %+v", result)
	}
	disabled, err := env.Deps.Pools.GetContext(ctx, "deepseek")
	if err != nil || disabled == nil || disabled.Mode != "single" || disabled.Enabled {
		t.Fatal("disabled pool can still be automatically activated")
	}
	snap, err = srv.buildSnapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, action := range snap.Actions {
		if action.SourceID == refs.SerializeRef(refs.AccountPoolRef("deepseek")) {
			t.Fatal("disabled pool remains selectable")
		}
	}
}

func TestRunningPoolCanReplaceItsPrimaryMember(t *testing.T) {
	env := newTrayEnv(t)
	wireActivation(t, env)
	ctx := context.Background()
	poolStore := &pools.Store{Root: env.Root, DB: env.Deps.Store.DB.DB}
	env.Deps.Pools = pools.NewService(poolStore)
	env.Deps.Proxy.Pools = poolStore
	t.Cleanup(env.Deps.Proxy.Close)
	for _, name := range []string{"old", "replacement"} {
		if _, err := env.Svc.SaveInput(ctx, "deepseek", name, accounts.CredentialInput{
			Kind: "api-key", Secret: "sk-" + name, Profile: "global",
		}, true); err != nil {
			t.Fatal(err)
		}
	}
	port, err := proxy.PickFreePort()
	if err != nil {
		t.Fatal(err)
	}
	if err := poolStore.Set(ctx, pools.Pool{
		Provider: "deepseek", Mode: "multi", Enabled: true, Strategy: "failover",
		Host: "127.0.0.1", Port: port, Members: []pools.Member{{Account: "old", Enabled: true}},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := env.Deps.Proxy.StartPoolProxy(ctx, "deepseek"); err != nil {
		t.Fatal(err)
	}
	before := requireOnePoolLease(t, env.Deps.Proxy, "deepseek")
	srv := New(env.Deps, nil, nil)
	if _, err := env.Deps.Activation.ClientProfiles.UpsertContext(ctx, "codex", "pooled",
		bindings.Spec{Source: refs.AccountPoolRef("deepseek")}); err != nil {
		t.Fatal(err)
	}
	if err := srv.rehydrateCodexProfiles(ctx); err != nil {
		t.Fatal(err)
	}
	result := srv.mutatePoolConfigure(ctx, Mutate{
		ProviderID: "deepseek", Enabled: true, Strategy: "round-robin", SourceIDs: []string{"replacement"},
	}, Result{})
	if result.Status == "error" {
		t.Fatalf("replace primary failed: %+v", result)
	}
	after := requireOnePoolLease(t, env.Deps.Proxy, "deepseek")
	if before.InstanceID == after.InstanceID {
		t.Fatal("pool listener was not replaced")
	}
	state, err := env.Deps.Proxy.RuntimeState(ctx, "deepseek", "replacement")
	if err != nil || state == nil || state.InstanceID != after.InstanceID {
		t.Fatal("replacement primary does not own the new listener")
	}
	auth, err := os.ReadFile(client.CodexProfileEnvPath(env.Root, "pooled"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(auth, []byte(state.Token)) {
		t.Fatal("named profile retained stale pool credentials")
	}
}

func TestPoolConfigurationRejectsMalformedPayload(t *testing.T) {
	for _, extra := range []string{
		`"sourceIds":["work","work"]`,
		`"sourceIds":"work"`,
		`"sourceIds":["work"],"path":"/tmp/not-used"`,
	} {
		payload := `{"version":1,"requestId":"pool","operation":"pool-configure","providerId":"codex","enabled":true,"strategy":"failover",` + extra + `}`
		if err := validatePayload("mutate", []byte(payload)); err == nil {
			t.Fatalf("accepted malformed pool payload %s", payload)
		}
	}
}
