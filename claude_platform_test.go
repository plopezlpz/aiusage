package main

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestClaudePlatformCacheDoesNotDependOnClaudeCode(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	setTestCacheHome(t, t.TempDir())
	now := time.Now()
	path, _ := providerCachePath("claude-platform.json")
	fixture := map[string]any{"updated": now.Unix() - 50, "attempted": now.Unix(), "failed": true, "group": map[string]any{"kind": "api_promo", "total": 8.75, "grants": []map[string]any{{"id": "promo-0", "label": "API only", "amount": 8.75}}}}
	if err := writeJSONCache(path, fixture); err != nil {
		t.Fatal(err)
	}
	var m model
	m.reloadAt(now)
	snap := newDashboardSnapshot(m, now)
	if len(snap.Benefits) != 1 {
		t.Fatal(snap.Benefits)
	}
	b := snap.Benefits[0]
	if b.Product != "Platform" || b.Group.valueText(now) != "$8.75" || !b.Stale || b.Failure == "" || !b.Group.expandable() || !strings.Contains(strings.Join(benefitGrantLines(b.Group, 100, now), " "), "API only") {
		t.Fatal(b)
	}
	for _, bad := range []any{nil, map[string]any{"kind": "api_promo"}, map[string]any{"kind": "api_promo", "total": -1}, map[string]any{"kind": "credits", "total": 1}} {
		t.Run(fmt.Sprint(bad), func(t *testing.T) {
			fixture["group"] = bad
			if err := writeJSONCache(path, fixture); err != nil {
				t.Fatal(err)
			}
			m.reloadAt(now)
			if len(newDashboardSnapshot(m, now).Benefits) != 0 {
				t.Fatal("bad billing cache shown as a measured balance")
			}
		})
	}
}
