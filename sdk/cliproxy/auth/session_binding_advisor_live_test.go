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
// manager while that pick waits. The first call proposes authB and records its
// binding outcome; later calls propose authA. model is protected by
// rebind-on: never.
type advisorLiveTestRig struct {
	manager      *Manager
	provider     string
	model        string
	authA, authB *Auth
	entered      chan struct{}
	release      chan struct{}

	mu         sync.Mutex
	outcome    recordedBindingOutcome
	hasOutcome bool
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
		model:    model,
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

	calls := 0
	advisor := &testOutcomeAdvisorScheduler{testBindingAdvisorScheduler: &testBindingAdvisorScheduler{advisorActive: true}}
	advisor.adviseOutcome = func(_ context.Context, _ pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, bool, func(string, string), error) {
		rig.mu.Lock()
		calls++
		first := calls == 1
		rig.mu.Unlock()
		if !first {
			return pluginapi.SchedulerPickResponse{Handled: true, AuthID: rig.authA.ID}, true, nil, nil
		}
		close(rig.entered)
		<-rig.release
		return pluginapi.SchedulerPickResponse{Handled: true, AuthID: rig.authB.ID}, true, func(result, selectionID string) {
			rig.mu.Lock()
			rig.outcome = recordedBindingOutcome{result: result, selectionID: selectionID}
			rig.hasOutcome = true
			rig.mu.Unlock()
		}, nil
	}
	manager.SetPluginScheduler(advisor)
	return rig
}

// update applies change to authID's live record through Manager.Update.
func (r *advisorLiveTestRig) update(t *testing.T, authID string, change func(*Auth)) {
	t.Helper()
	r.manager.mu.RLock()
	current := r.manager.auths[authID].Clone()
	r.manager.mu.RUnlock()
	change(current)
	if _, errUpdate := r.manager.Update(context.Background(), current); errUpdate != nil {
		t.Fatalf("Update(%s): %v", authID, errUpdate)
	}
}

func (r *advisorLiveTestRig) disable(t *testing.T, authID string) {
	t.Helper()
	r.update(t, authID, func(a *Auth) {
		a.Disabled = true
		a.Status = StatusDisabled
	})
}

// advisorLiveRun is the blocked pick's result, its request metadata and the
// binding outcome its advisor was told.
type advisorLiveRun struct {
	auth       *Auth
	err        error
	opts       cliproxyexecutor.Options
	outcome    recordedBindingOutcome
	hasOutcome bool
}

func (r advisorLiveRun) authID() string {
	if r.auth == nil {
		return "<nil>"
	}
	return r.auth.ID
}

// run starts the pick that waits in the advisor. When concurrentBind is set, a
// second request binds the same session to authA during the wait. during then
// changes the manager before the waiting pick resumes.
func (r *advisorLiveTestRig) run(t *testing.T, newOpts func() cliproxyexecutor.Options, concurrentBind bool, during func()) advisorLiveRun {
	t.Helper()
	opts := newOpts()
	type pickResult struct {
		auth *Auth
		err  error
	}
	done := make(chan pickResult, 1)
	go func() {
		picked, _, errPick := r.manager.pickNext(context.Background(), r.provider, r.model, opts, nil)
		done <- pickResult{auth: picked, err: errPick}
	}()
	<-r.entered

	if concurrentBind {
		pickedB, _, errB := r.manager.pickNext(context.Background(), r.provider, r.model, newOpts(), nil)
		if errB != nil || pickedB == nil || pickedB.ID != r.authA.ID {
			t.Fatalf("concurrent pickNext = (%v, %v), want %s", pickedB, errB, r.authA.ID)
		}
	}
	if during != nil {
		during()
	}
	close(r.release)
	res := <-done
	r.mu.Lock()
	defer r.mu.Unlock()
	return advisorLiveRun{auth: res.auth, err: res.err, opts: opts, outcome: r.outcome, hasOutcome: r.hasOutcome}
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

type advisorLivePath struct {
	name, provider, model string
	opts                  func() cliproxyexecutor.Options
}

// Each scenario runs on the explicit-session (commitAdvisorBinding) and LCP
// (pickLCP) adoption paths.
var advisorLivePaths = []advisorLivePath{
	{name: "explicit", provider: "claude", model: "claude-opus-5-6", opts: explicitSessionOpts("sess-live")},
	{name: "lcp", provider: "openai", model: "gpt-5", opts: lcpOpts("caller-live")},
}

func assertAdvisorOutcome(t *testing.T, res advisorLiveRun, want string, wantSelectionID bool) {
	t.Helper()
	if !res.hasOutcome || res.outcome.result != want {
		t.Fatalf("advisor outcome = (%v, %+v), want %s", res.hasOutcome, res.outcome, want)
	}
	metaID, _ := res.opts.Metadata[cliproxyexecutor.SelectionIDMetadataKey].(string)
	if wantSelectionID && (res.outcome.selectionID == "" || res.outcome.selectionID != metaID) {
		t.Fatalf("selection_id = (%q, meta=%q), want matching non-empty ID", res.outcome.selectionID, metaID)
	}
	if !wantSelectionID && res.outcome.selectionID != "" {
		t.Fatalf("selection_id = %q, want none", res.outcome.selectionID)
	}
}

func assertSessionAuthUnavailable(t *testing.T, res advisorLiveRun) {
	t.Helper()
	var authErr *Error
	if res.auth != nil || !errors.As(res.err, &authErr) || authErr.Code != "session_auth_unavailable" {
		t.Fatalf("pickNext = (%s, %v), want session_auth_unavailable", res.authID(), res.err)
	}
}

// A pick waiting in the advisor judges a concurrent binding by live credential
// state: a protected binding whose credential was disabled during the wait is
// refused with session_auth_unavailable instead of adopted.
func TestSessionBindingAdvisorConcurrentAdoptionUsesLiveAuthState(t *testing.T) {
	for _, path := range advisorLivePaths {
		t.Run(path.name+" disabled during advisor wait is refused", func(t *testing.T) {
			rig := newAdvisorLiveTestRig(t, path.name+"-live-disabled", path.provider, path.model)
			res := rig.run(t, path.opts, true, func() { rig.disable(t, rig.authA.ID) })
			assertSessionAuthUnavailable(t, res)
			assertAdvisorOutcome(t, res, pluginapi.SessionBindingOutcomeSuperseded, false)
		})

		t.Run(path.name+" still enabled is adopted", func(t *testing.T) {
			rig := newAdvisorLiveTestRig(t, path.name+"-live-enabled", path.provider, path.model)
			res := rig.run(t, path.opts, true, nil)
			if res.err != nil || res.auth == nil || res.auth.ID != rig.authA.ID {
				t.Fatalf("pickNext = (%s, %v), want adopted %s", res.authID(), res.err, rig.authA.ID)
			}
			assertAdvisorOutcome(t, res, pluginapi.SessionBindingOutcomeSuperseded, true)
		})

		// With the whole pool disabled, the protected concurrent binding still
		// decides the error, as on a fresh pick, rather than auth_not_found.
		t.Run(path.name+" whole pool disabled with protected binding", func(t *testing.T) {
			rig := newAdvisorLiveTestRig(t, path.name+"-live-pool", path.provider, path.model)
			res := rig.run(t, path.opts, true, func() {
				rig.disable(t, rig.authA.ID)
				rig.disable(t, rig.authB.ID)
			})
			assertSessionAuthUnavailable(t, res)
			assertAdvisorOutcome(t, res, pluginapi.SessionBindingOutcomeSuperseded, false)
		})

		// When the proposal is disabled but a live concurrent binding wins, the
		// pick adopts the refreshed binding and reports superseded, not unbound.
		t.Run(path.name+" disabled proposal loses to live binding", func(t *testing.T) {
			rig := newAdvisorLiveTestRig(t, path.name+"-live-wins", path.provider, path.model)
			const proxy = "http://proxy-a.invalid:8080"
			res := rig.run(t, path.opts, true, func() {
				rig.disable(t, rig.authB.ID)
				rig.update(t, rig.authA.ID, func(a *Auth) { a.ProxyURL = proxy })
			})
			if res.err != nil || res.auth == nil || res.auth.ID != rig.authA.ID || res.auth.ProxyURL != proxy {
				t.Fatalf("pickNext = (%s, %v), want refreshed %s with proxy %s", res.authID(), res.err, rig.authA.ID, proxy)
			}
			assertAdvisorOutcome(t, res, pluginapi.SessionBindingOutcomeSuperseded, true)
		})
	}
}

// The advisor's own proposal is rechecked on live state too.
func TestSessionBindingAdvisorProposalUsesLiveAuthState(t *testing.T) {
	for _, path := range advisorLivePaths {
		// Disabled with no concurrent binding: a fresh fallback pick replaces
		// it, and the advisor learns its choice was not applied.
		t.Run(path.name+" disabled proposal is re-picked", func(t *testing.T) {
			rig := newAdvisorLiveTestRig(t, path.name+"-live-proposal", path.provider, path.model)
			res := rig.run(t, path.opts, false, func() { rig.disable(t, rig.authB.ID) })
			if res.err != nil || res.auth == nil || res.auth.ID != rig.authA.ID {
				t.Fatalf("pickNext after disabling the proposal = (%s, %v), want %s", res.authID(), res.err, rig.authA.ID)
			}
			assertAdvisorOutcome(t, res, pluginapi.SessionBindingOutcomeUnbound, false)
		})

		// Still eligible but changed: the pick returns the credential as it is
		// now, not the object captured before the wait.
		t.Run(path.name+" changed proposal is returned refreshed", func(t *testing.T) {
			rig := newAdvisorLiveTestRig(t, path.name+"-live-changed", path.provider, path.model)
			const proxy = "http://proxy-b.invalid:8080"
			res := rig.run(t, path.opts, false, func() {
				rig.update(t, rig.authB.ID, func(a *Auth) { a.ProxyURL = proxy })
			})
			if res.err != nil || res.auth == nil || res.auth.ID != rig.authB.ID || res.auth.ProxyURL != proxy {
				t.Fatalf("pickNext = (%s, %v), want %s with proxy %s", res.authID(), res.err, rig.authB.ID, proxy)
			}
			assertAdvisorOutcome(t, res, pluginapi.SessionBindingOutcomeApplied, true)
		})
	}
}
