package auth

import (
	"context"
	"net/http"
	"testing"
	"time"

	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

// The fork returns early on a client-profile denial from request preparation so
// the account is not marked as failed. Upstream's own request-stop errors from
// preparation must still be recorded against the credential before stopping.
func TestPrepareRequestStopErrorIsRecordedOnEveryPath(t *testing.T) {
	previous := quotaCooldownDisabled.Load()
	quotaCooldownDisabled.Store(false)
	t.Cleanup(func() { quotaCooldownDisabled.Store(previous) })

	const model = "gemini-3.1-pro"
	retryAfter := 45 * time.Second
	paths := map[string]func(*Manager) error{
		"execute": func(m *Manager) error {
			_, err := m.Execute(context.Background(), []string{"antigravity"}, cliproxyexecutor.Request{Model: model}, cliproxyexecutor.Options{})
			return err
		},
		"count": func(m *Manager) error {
			_, err := m.ExecuteCount(context.Background(), []string{"antigravity"}, cliproxyexecutor.Request{Model: model}, cliproxyexecutor.Options{})
			return err
		},
		"stream": func(m *Manager) error {
			_, err := m.ExecuteStream(context.Background(), []string{"antigravity"}, cliproxyexecutor.Request{Model: model}, cliproxyexecutor.Options{})
			return err
		},
	}
	for name, run := range paths {
		t.Run(name, func(t *testing.T) {
			executor := &countingPrepareExecutor{
				prepareErr: wrapRequestStopError(credentialScopedStatusError{
					code:       http.StatusTooManyRequests,
					msg:        "rate limited",
					retryAfter: &retryAfter,
				}),
			}
			hook := &captureResultHook{done: make(chan Result, 1)}
			manager := NewManager(nil, nil, hook)
			manager.RegisterExecutor(executor)
			registerPrepareAuths(t, manager, model, nil)

			if err := run(manager); err == nil {
				t.Fatal("expected an error from a request-stop prepare failure")
			}
			if got := executor.prepareCalls.Load(); got != 1 {
				t.Fatalf("prepare calls = %d, want 1 (request stop must not rotate)", got)
			}
			select {
			case recorded := <-hook.done:
				if recorded.Success || !recorded.CredentialScope {
					t.Fatalf("recorded result = %+v, want a credential-scoped failure", recorded)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("request-stop prepare failure was not recorded against the credential")
			}
		})
	}
}
