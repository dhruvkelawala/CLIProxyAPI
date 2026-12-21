package auth

import (
	"testing"
	"time"
)

// newModelReleaseTestSelector builds a selector whose per-model rebind-on: never
// policy protects only claude-opus-5-6, so disabling a credential records a
// model-scoped release for every other model.
func newModelReleaseTestSelector(t *testing.T) *SessionAffinitySelector {
	t.Helper()
	sel := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
		TTL:            time.Hour,
		Fallback:       &FillFirstSelector{},
		RebindOn:       SessionAffinityRebindOnAny,
		RebindOnModels: []string{"claude-opus-5-6"},
	})
	t.Cleanup(sel.Stop)
	return sel
}

// bindForModelReleaseTest binds sessionID for model to authID and returns the
// invalidation epoch observed before any later invalidation, as a delayed
// advisor, restore or pick update would have captured it.
func bindForModelReleaseTest(t *testing.T, sel *SessionAffinitySelector, authID, sessionID, model string) (string, uint64) {
	t.Helper()
	key := sessionAffinityCacheKey("claude", sessionID, model, "")
	sel.cache.setSessionAliasesPreserveForeignOwners(authID, "claude", sessionID, key, false, []string{key}, nil)
	if got, status := sel.LookupAffinity("claude", model, sessionID); got != authID || status != "bound" {
		t.Fatalf("LookupAffinity after bind = (%q, %q), want (%q, bound)", got, status, authID)
	}
	return key, sel.cache.InvalidationEpoch()
}

func assertUnboundAfterModelRelease(t *testing.T, sel *SessionAffinitySelector, model, sessionID string) {
	t.Helper()
	if got, status := sel.LookupAffinity("claude", model, sessionID); got != "" || status != "unbound" {
		t.Fatalf("LookupAffinity = (%q, %q), want (\"\", unbound)", got, status)
	}
}

// A delayed adoption update captured before InvalidateDisabledAuth must not
// recreate a binding that the per-model release cleared.
func TestSessionCacheAdoptedUpdateHonorsPerModelRelease(t *testing.T) {
	sel := newModelReleaseTestSelector(t)
	const sessionID, model = "chat-sonnet", "claude-sonnet-4-5"
	key, epoch := bindForModelReleaseTest(t, sel, "a", sessionID, model)

	sel.InvalidateDisabledAuth("a")
	assertUnboundAfterModelRelease(t, sel, model, sessionID)

	adopted := sel.cache.setSessionAliasesAdoptedPreserveOtherLiveBindings(
		"a", "claude", sessionID, key, false,
		[]string{key}, map[string]string{key: sessionID}, nil,
		epoch, []string{sessionID}, nil, nil, true,
	)
	if adopted {
		t.Fatal("setSessionAliasesAdoptedPreserveOtherLiveBindings = true, want false after the per-model release")
	}
	assertUnboundAfterModelRelease(t, sel, model, sessionID)
}

// The bind-after-pick setters share the same epoch guard and must also honor
// the per-model release.
func TestSessionCacheEpochGuardedBindsHonorPerModelRelease(t *testing.T) {
	for _, tc := range []struct {
		name string
		bind func(c *SessionCache, key, sessionID string, epoch uint64) bool
	}{
		{name: "preserve foreign owners", bind: func(c *SessionCache, key, sessionID string, epoch uint64) bool {
			return c.setSessionAliasesPreserveForeignOwnersIfEpoch("a", "claude", sessionID, key, false, []string{key}, map[string]string{key: sessionID}, nil, epoch, []string{sessionID})
		}},
		{name: "cross-account preserve foreign owners", bind: func(c *SessionCache, key, sessionID string, epoch uint64) bool {
			return c.setAliasesWithCrossAccountPreserveForeignOwnersIfEpoch("a", "claude", sessionID, key, false, []string{key}, map[string]string{key: sessionID}, nil, epoch, []string{sessionID})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sel := newModelReleaseTestSelector(t)
			const sessionID, model = "chat-sonnet", "claude-sonnet-4-5"
			key, epoch := bindForModelReleaseTest(t, sel, "a", sessionID, model)

			sel.InvalidateDisabledAuth("a")
			if tc.bind(sel.cache, key, sessionID, epoch) {
				t.Fatal("epoch-guarded bind = true, want false after the per-model release")
			}
			assertUnboundAfterModelRelease(t, sel, model, sessionID)
		})
	}
}

// Every key an update would bind is checked, not only the canonical key: an
// alias carrying a released model blocks the update even when the canonical
// key's model is protected.
func TestSessionCacheAdoptedUpdateChecksAliasKeyModels(t *testing.T) {
	sel := newModelReleaseTestSelector(t)
	const sessionID, aliasID = "chat-mixed", "chat-mixed-alias"
	canonicalKey, epoch := bindForModelReleaseTest(t, sel, "a", sessionID, "claude-opus-5-6")
	aliasKey := sessionAffinityCacheKey("claude", aliasID, "claude-sonnet-4-5", "")

	sel.InvalidateDisabledAuth("a")

	adopted := sel.cache.setSessionAliasesAdoptedPreserveOtherLiveBindings(
		"a", "claude", sessionID, canonicalKey, false,
		[]string{canonicalKey}, map[string]string{canonicalKey: sessionID},
		[]sessionAliasCandidate{{sessionID: aliasID, cacheKey: aliasKey}},
		epoch, []string{sessionID, aliasID}, nil, nil, true,
	)
	if adopted {
		t.Fatal("adoption with a released alias model = true, want false")
	}
	assertUnboundAfterModelRelease(t, sel, "claude-sonnet-4-5", aliasID)
}

// Protected models keep their binding through the release, so a delayed update
// for them still applies.
func TestSessionCacheAdoptedUpdateKeepsProtectedModel(t *testing.T) {
	sel := newModelReleaseTestSelector(t)
	const sessionID, model = "chat-opus", "claude-opus-5-6"
	key, epoch := bindForModelReleaseTest(t, sel, "a", sessionID, model)

	sel.InvalidateDisabledAuth("a")
	if got, status := sel.LookupAffinity("claude", model, sessionID); got != "a" || status != "bound" {
		t.Fatalf("protected LookupAffinity after release = (%q, %q), want (a, bound)", got, status)
	}

	adopted := sel.cache.setSessionAliasesAdoptedPreserveOtherLiveBindings(
		"a", "claude", sessionID, key, false,
		[]string{key}, map[string]string{key: sessionID}, nil,
		epoch, []string{sessionID}, nil, nil, true,
	)
	if !adopted {
		t.Fatal("adoption for the protected model = false, want true")
	}
	if got, status := sel.LookupAffinity("claude", model, sessionID); got != "a" || status != "bound" {
		t.Fatalf("protected LookupAffinity after adoption = (%q, %q), want (a, bound)", got, status)
	}
}
