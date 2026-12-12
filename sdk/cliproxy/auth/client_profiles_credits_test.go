package auth

import (
	"context"
	"net/http"
	"sync/atomic"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/clientprofiles"
	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

const (
	creditsProfileRef   = "aaaaaaaa-aaaa-4aaa-aaaa-aaaaaaaaaaaa"
	creditsProfileKey   = "synthetic-credits-profile-key"
	creditsProfileModel = "gemini-credits-profile"
)

type creditsProfileExecutor struct {
	duringPrepare func()
	executeCalls  atomic.Int32
	streamCalls   atomic.Int32
}

func (*creditsProfileExecutor) Identifier() string                  { return "antigravity" }
func (*creditsProfileExecutor) ShouldPrepareRequestAuth(*Auth) bool { return true }
func (e *creditsProfileExecutor) PrepareRequestAuth(_ context.Context, a *Auth) (*Auth, error) {
	if e.duringPrepare != nil {
		e.duringPrepare()
	}
	return a, nil
}
func (e *creditsProfileExecutor) Execute(context.Context, *Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	e.executeCalls.Add(1)
	return cliproxyexecutor.Response{Payload: []byte("ok")}, nil
}
func (e *creditsProfileExecutor) ExecuteStream(context.Context, *Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
	e.streamCalls.Add(1)
	chunks := make(chan cliproxyexecutor.StreamChunk)
	close(chunks)
	return &cliproxyexecutor.StreamResult{Chunks: chunks}, nil
}
func (*creditsProfileExecutor) Refresh(_ context.Context, a *Auth) (*Auth, error) { return a, nil }
func (*creditsProfileExecutor) CountTokens(context.Context, *Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	return cliproxyexecutor.Response{}, nil
}
func (*creditsProfileExecutor) HttpRequest(context.Context, *Auth, *http.Request) (*http.Response, error) {
	return nil, nil
}

// The Antigravity credits fallback is reachable for an Antigravity Only client
// profile. A profile refusal there must not be recorded against the account,
// and a profile revoked while the credential is being prepared must not run.
func TestClientProfileAntigravityCreditsFallback(t *testing.T) {
	setup := func(t *testing.T) (*Manager, *captureResultHook, *creditsProfileExecutor, *internalconfig.Config, context.Context, cliproxyexecutor.Options, []creditsCandidateEntry) {
		t.Helper()
		cfg := &internalconfig.Config{}
		cfg.APIKeys = []string{creditsProfileKey}
		cfg.ClientProfiles = []clientprofiles.Profile{{Ref: creditsProfileRef, Label: "synthetic", Revision: 1, Policies: map[string]clientprofiles.Policy{"antigravity": {Mode: "only", AccountRef: creditsProfileRef}, "claude": {Mode: "automatic"}, "codex": {Mode: "automatic"}}}}
		cfg.ClientProfileKeys = []clientprofiles.Key{{Ref: creditsProfileRef, Label: "synthetic", ProfileRef: creditsProfileRef, Revision: 1, Fingerprint: clientprofiles.Fingerprint(creditsProfileKey)}}
		hook := &captureResultHook{}
		// An enrollment-capable store makes the account a supported profile target.
		manager := NewManager(&runtimeOnlyEnrollmentStore{}, nil, hook)
		manager.SetConfig(cfg)
		executor := &creditsProfileExecutor{}
		manager.RegisterExecutor(executor)
		account := &Auth{ID: "credits-profile-a", Provider: "antigravity", Status: StatusActive, Metadata: map[string]any{"type": "antigravity", "access_token": "synthetic", clientprofiles.AccountRefMetadataKey: creditsProfileRef}}
		if _, err := manager.Register(WithSkipPersist(context.Background()), account); err != nil {
			t.Fatal(err)
		}
		registry.GetGlobalRegistry().RegisterClient(account.ID, "antigravity", []*registry.ModelInfo{{ID: creditsProfileModel}})
		t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(account.ID) })
		snapshot, err := clientprofiles.Binding(cfg.ClientProfiles, cfg.ClientProfileKeys, creditsProfileKey)
		if err != nil {
			t.Fatal(err)
		}
		ctx, opts, err := manager.constrainClientProfile(clientprofiles.WithBinding(context.Background(), snapshot), []string{"antigravity"}, creditsProfileModel, cliproxyexecutor.Options{})
		if err != nil {
			t.Fatal(err)
		}
		current, _ := manager.GetByID(account.ID)
		return manager, hook, executor, cfg, ctx, opts, []creditsCandidateEntry{{auth: current, executor: executor, provider: "antigravity"}}
	}
	revoke := func(manager *Manager, cfg *internalconfig.Config) func() {
		return func() {
			revoked := cfg.CloneForRuntime()
			revoked.ClientProfileKeys = nil
			manager.SetConfig(revoked)
		}
	}
	req := cliproxyexecutor.Request{Model: creditsProfileModel, Payload: []byte(`{}`)}
	assertDenied := func(t *testing.T, err error, hook *captureResultHook, executor *creditsProfileExecutor) {
		t.Helper()
		if !isClientProfileDenial(err) {
			t.Fatalf("error = %v, want a client-profile denial", err)
		}
		if calls := executor.executeCalls.Load() + executor.streamCalls.Load(); calls != 0 {
			t.Fatalf("upstream calls = %d, want 0", calls)
		}
		hook.mu.Lock()
		defer hook.mu.Unlock()
		if len(hook.results) != 0 {
			t.Fatalf("profile denial recorded against the account: %+v", hook.results)
		}
	}

	t.Run("execute denied before prepare", func(t *testing.T) {
		manager, hook, executor, cfg, ctx, opts, candidates := setup(t)
		revoke(manager, cfg)()
		_, _, err := manager.tryAntigravityCreditsExecuteCandidates(ctx, req, opts, creditsProfileModel, candidates)
		assertDenied(t, err, hook, executor)
	})
	t.Run("stream denied before prepare", func(t *testing.T) {
		manager, hook, executor, cfg, ctx, opts, candidates := setup(t)
		revoke(manager, cfg)()
		_, _, err := manager.tryAntigravityCreditsExecuteStreamCandidates(ctx, req, opts, creditsProfileModel, candidates)
		assertDenied(t, err, hook, executor)
	})
	t.Run("execute revoked during prepare", func(t *testing.T) {
		manager, hook, executor, cfg, ctx, opts, candidates := setup(t)
		executor.duringPrepare = revoke(manager, cfg)
		_, _, err := manager.tryAntigravityCreditsExecuteCandidates(ctx, req, opts, creditsProfileModel, candidates)
		assertDenied(t, err, hook, executor)
	})
	t.Run("stream revoked during prepare", func(t *testing.T) {
		manager, hook, executor, cfg, ctx, opts, candidates := setup(t)
		executor.duringPrepare = revoke(manager, cfg)
		_, _, err := manager.tryAntigravityCreditsExecuteStreamCandidates(ctx, req, opts, creditsProfileModel, candidates)
		assertDenied(t, err, hook, executor)
	})
}
