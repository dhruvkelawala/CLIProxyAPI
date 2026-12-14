package auth

import (
	"context"
	"net/http"
	"testing"
	"time"

	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

// Upstream chooses the Codex token per request: an image request uses the
// outer token even when the nested SIWC token has expired. The profile's final
// guard must judge the same token, not refuse the request on the SIWC token.
func TestClientProfileCodexImageUsesRequestToken(t *testing.T) {
	now := time.Now().UTC()
	executor := &recordingSIWCExecutor{id: "codex"}
	f := newOnlyProfileFixture(t, "codex", "gpt-image-2.6", executor, map[string]any{
		"type":         "codex",
		"access_token": "outer-valid-token",
		"expired":      now.Add(2 * time.Hour).Format(time.RFC3339),
		"use_siwc":     true,
		"siwc":         map[string]any{"access_token": "siwc-expired-token", "expired": now.Add(-2 * time.Hour).Format(time.RFC3339)},
	})
	_, err := f.manager.Execute(f.bound, []string{"codex"}, cliproxyexecutor.Request{
		Model:   "gpt-image-2.6",
		Payload: []byte(`{"model":"gpt-image-2.6","prompt":"a cat"}`),
	}, cliproxyexecutor.Options{
		SourceFormat: sdktranslator.FromString("openai-image"),
		Headers:      http.Header{"User-Agent": []string{"Python-urllib/3.14"}},
		Metadata:     map[string]any{"request_path": "/v1/images/generations"},
	})
	if err != nil {
		t.Fatalf("image request on the Only account with a valid outer token failed: %v", err)
	}
}

// After a model-quota 429, upstream retries the same account with Antigravity
// credits. That retry stays on the profile's account, so the model cooldown that
// triggered it must not make the profile refuse it.
func TestClientProfileAntigravityCreditsRetryDuringModelCooldown(t *testing.T) {
	executor := &creditsProfileExecutor{}
	f := newOnlyProfileFixture(t, "antigravity", creditsProfileModel, executor, map[string]any{"type": "antigravity", "access_token": "synthetic"})
	until := time.Now().Add(30 * time.Minute)
	f.manager.mu.Lock()
	f.manager.auths[f.account.ID].ModelStates = map[string]*ModelState{creditsProfileModel: {
		Unavailable: true, NextRetryAfter: until, Quota: QuotaState{Exceeded: true, NextRecoverAt: until},
	}}
	f.manager.mu.Unlock()
	ctx, opts := f.constrain(t)
	current, _ := f.manager.GetByID(f.account.ID)
	candidates := []creditsCandidateEntry{{auth: current, executor: executor, provider: "antigravity"}}
	req := cliproxyexecutor.Request{Model: creditsProfileModel, Payload: []byte(`{}`)}
	if _, ok, err := f.manager.tryAntigravityCreditsExecuteCandidates(ctx, req, opts, creditsProfileModel, candidates); err != nil || !ok {
		t.Fatalf("credits retry on the Only account = ok %v, err %v; want success", ok, err)
	}
	if executor.executeCalls.Load() != 1 {
		t.Fatalf("execute calls = %d, want 1", executor.executeCalls.Load())
	}
}

// The HTTP handler runs lazy Antigravity catalog discovery before the manager
// applies the profile. Discovery must still be allowed to refresh the profile's
// own account, and must not run at all for a revoked key.
func TestClientProfileLazyCatalogDiscoveryRefreshesTarget(t *testing.T) {
	setup := func(t *testing.T) (onlyProfileFixture, *error, *bool) {
		executor := &creditsProfileExecutor{}
		f := newOnlyProfileFixture(t, "antigravity", creditsProfileModel, executor, map[string]any{
			"type":         "antigravity",
			"access_token": "synthetic-expired",
			"expired":      time.Now().Add(-time.Hour).Format(time.RFC3339),
		})
		lazy := f.cfg.CloneForRuntime()
		lazy.Antigravity.RefreshMode = "lazy"
		f.manager.SetConfig(lazy)
		f.cfg = lazy
		var refreshErr error
		called := false
		f.manager.SetLazyAntigravityCatalogResolver(func(ctx context.Context, _ string) {
			called = true
			current, _ := f.manager.GetByID(f.account.ID)
			_, refreshErr = f.manager.RefreshExpiredAntigravityForDiscovery(ctx, current)
		})
		return f, &refreshErr, &called
	}
	t.Run("bound target refreshes", func(t *testing.T) {
		f, refreshErr, called := setup(t)
		f.manager.EnsureLazyAntigravityCatalog(f.bound, "gemini-not-yet-discovered")
		if !*called {
			t.Fatal("discovery did not run for the bound Only target")
		}
		if isClientProfileDenial(*refreshErr) {
			t.Fatalf("discovery refresh of the profile's own account was refused: %v", *refreshErr)
		}
	})
	t.Run("revoked key does not refresh", func(t *testing.T) {
		f, refreshErr, called := setup(t)
		revoked := f.cfg.CloneForRuntime()
		revoked.ClientProfileKeys = nil
		f.manager.SetConfig(revoked)
		f.manager.EnsureLazyAntigravityCatalog(f.bound, "gemini-not-yet-discovered")
		if *called && !isClientProfileDenial(*refreshErr) {
			t.Fatalf("discovery refreshed a credential for a revoked key: %v", *refreshErr)
		}
	})
}
