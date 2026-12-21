package auth

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"testing"
	"time"

	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

// advisorLiveTestRig blocks the first advisor call so a test can change the
// manager while that pick waits. The first call proposes authB; later calls
// propose authA. model is protected by rebind-on: never.
type advisorLiveTestRig struct {
	manager      *Manager
	provider     string
	authA, authB *Auth
	entered      chan struct{}
	release      chan struct{}
}

func newAdvisorLiveTestRig(t *testing.T, prefix, provider, model string) *advisorLiveTestRig {
	t.Helper()
	manager := NewManager(nil, nil, nil)
	selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
		TTL:            time.Hour,
		Fallback:       &FillFirstSelector{},
		RebindOn:       SessionAffinityRebindOnAny,
		RebindOnModels: []string{model},
	})
	t.Cleanup(selector.Stop)
	manager.SetSelector(selector)
	manager.RegisterExecutor(&schedulerTestExecutor{provider: provider})

	rig := &advisorLiveTestRig{
		manager:  manager,
		provider: provider,
		authA:    &Auth{ID: prefix + "-a", Provider: provider, Attributes: map[string]string{"priority": "10"}},
		authB:    &Auth{ID: prefix + "-b", Provider: provider, Attributes: map[string]string{"priority": "5"}},
		entered:  make(chan struct{}),
		release:  make(chan struct{}),
	}
	for _, a := range []*Auth{rig.authA, rig.authB} {
		if _, errReg := manager.Register(context.Background(), a); errReg != nil {
			t.Fatalf("register %s: %v", a.ID, errReg)
		}
		registerTestAdvisorModel(t, a.ID, provider, model)
	}

	var mu sync.Mutex
	calls := 0
	manager.SetPluginScheduler(&testBindingAdvisorScheduler{
		advisorActive: true,
		advise: func(_ context.Context, _ pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, bool, error) {
			mu.Lock()
			calls++
			first := calls == 1
			mu.Unlock()
			if first {
				close(rig.entered)
				<-rig.release
				return pluginapi.SchedulerPickResponse{Handled: true, AuthID: rig.authB.ID}, true, nil
			}
			return pluginapi.SchedulerPickResponse{Handled: true, AuthID: rig.authA.ID}, true, nil
		},
	})
	return rig
}

func (r *advisorLiveTestRig) disable(t *testing.T, authID string) {
	t.Helper()
	r.manager.mu.RLock()
	current := r.manager.auths[authID].Clone()
	r.manager.mu.RUnlock()
	current.Disabled = true
	current.Status = StatusDisabled
	if _, errUpdate := r.manager.Update(context.Background(), current); errUpdate != nil {
		t.Fatalf("Update(%s disabled): %v", authID, errUpdate)
	}
}

type advisorLivePickResult struct {
	auth *Auth
	err  error
}

func (r advisorLivePickResult) authID() string {
	if r.auth == nil {
		return "<nil>"
	}
	return r.auth.ID
}

// runAdvisorRace starts a pick that waits in the advisor, binds the same
// session to authA from a second request, runs during, then lets the waiting
// pick finish.
func (r *advisorLiveTestRig) runAdvisorRace(t *testing.T, model string, newOpts func() cliproxyexecutor.Options, during func()) advisorLivePickResult {
	t.Helper()
	done := make(chan advisorLivePickResult, 1)
	go func() {
		picked, _, errPick := r.manager.pickNext(context.Background(), r.provider, model, newOpts(), nil)
		done <- advisorLivePickResult{auth: picked, err: errPick}
	}()
	<-r.entered

	pickedB, _, errB := r.manager.pickNext(context.Background(), r.provider, model, newOpts(), nil)
	if errB != nil || pickedB == nil || pickedB.ID != r.authA.ID {
		t.Fatalf("concurrent pickNext = (%v, %v), want %s", pickedB, errB, r.authA.ID)
	}
	if during != nil {
		during()
	}
	close(r.release)
	return <-done
}

func explicitSessionOpts(sessionID string) func() cliproxyexecutor.Options {
	return func() cliproxyexecutor.Options {
		return cliproxyexecutor.Options{
			Headers:  http.Header{"X-Claude-Code-Session-Id": {sessionID}},
			Metadata: map[string]any{},
		}
	}
}

func lcpOpts(callerScope string) func() cliproxyexecutor.Options {
	return func() cliproxyexecutor.Options {
		return cliproxyexecutor.Options{
			SourceFormat:    translator.FormatOpenAI,
			OriginalRequest: []byte(`{"model":"gpt-5","messages":[{"role":"system","content":"You are helpful."},{"role":"user","content":"Live state after the advisor."}]}`),
			Metadata:        map[string]any{cliproxyexecutor.CallerScopeMetadataKey: callerScope},
		}
	}
}

// A pick waiting in the advisor must judge a concurrent binding by live
// credential state: if the protected binding's credential was disabled during
// the wait, it refuses with session_auth_unavailable instead of adopting it.
// Both the explicit-session and the LCP adoption paths are covered.
func TestSessionBindingAdvisorConcurrentAdoptionUsesLiveAuthState(t *testing.T) {
	for _, tc := range []struct {
		name, provider, model string
		opts                  func() cliproxyexecutor.Options
	}{
		{name: "explicit", provider: "claude", model: "claude-opus-5-6", opts: explicitSessionOpts("sess-live")},
		{name: "lcp", provider: "openai", model: "gpt-5", opts: lcpOpts("caller-live")},
	} {
		t.Run(tc.name+" disabled during advisor wait is refused", func(t *testing.T) {
			rig := newAdvisorLiveTestRig(t, tc.name+"-live-disabled", tc.provider, tc.model)
			res := rig.runAdvisorRace(t, tc.model, tc.opts, func() { rig.disable(t, rig.authA.ID) })
			var authErr *Error
			if res.auth != nil || !errors.As(res.err, &authErr) || authErr.Code != "session_auth_unavailable" {
				t.Fatalf("pickNext after disable = (%s, %v), want session_auth_unavailable", res.authID(), res.err)
			}
		})

		t.Run(tc.name+" still enabled is adopted", func(t *testing.T) {
			rig := newAdvisorLiveTestRig(t, tc.name+"-live-enabled", tc.provider, tc.model)
			res := rig.runAdvisorRace(t, tc.model, tc.opts, nil)
			if res.err != nil || res.auth == nil || res.auth.ID != rig.authA.ID {
				t.Fatalf("pickNext = (%s, %v), want adopted %s", res.authID(), res.err, rig.authA.ID)
			}
		})
	}
}

// The advisor's own proposal is also rechecked: a credential disabled while
// the advisor waited is not returned.
func TestSessionBindingAdvisorProposalUsesLiveAuthState(t *testing.T) {
	for _, tc := range []struct {
		name, provider, model string
		opts                  func() cliproxyexecutor.Options
	}{
		{name: "explicit", provider: "claude", model: "claude-opus-5-6", opts: explicitSessionOpts("sess-live-proposal")},
		{name: "lcp", provider: "openai", model: "gpt-5", opts: lcpOpts("caller-live-proposal")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rig := newAdvisorLiveTestRig(t, tc.name+"-live-proposal", tc.provider, tc.model)
			done := make(chan advisorLivePickResult, 1)
			go func() {
				picked, _, errPick := rig.manager.pickNext(context.Background(), tc.provider, tc.model, tc.opts(), nil)
				done <- advisorLivePickResult{auth: picked, err: errPick}
			}()
			<-rig.entered
			rig.disable(t, rig.authB.ID)
			close(rig.release)
			res := <-done
			if res.err != nil || res.auth == nil || res.auth.ID != rig.authA.ID {
				t.Fatalf("pickNext after disabling the proposal = (%s, %v), want %s", res.authID(), res.err, rig.authA.ID)
			}
		})
	}
}
