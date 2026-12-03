package main

import (
	"encoding/json"
	"time"
)

// The native app owns the Console connection. The terminal and bundled
// helper read only its normalized balance, never its sign-in or org list.
func (m *model) appendClaudePlatform(now time.Time) bool {
	path, err := providerCachePath("claude-platform.json")
	if err != nil {
		return false
	}
	data, err := readBoundedCache(path)
	if err != nil {
		return false
	}
	var cache struct {
		Updated, Attempted int64
		Failed             bool
		Group              benefitGroup
	}
	if json.Unmarshal(data, &cache) != nil || cache.Group.Kind != "api_promo" || cache.Group.Total == nil || cache.Updated < 1577836800 || cache.Attempted < cache.Updated || cache.Attempted > now.Add(5*time.Minute).Unix() || validateBenefits([]benefitGroup{cache.Group}) != nil {
		return false
	}
	failure := ""
	if cache.Failed {
		failure = "Claude Billing refresh failed — open Billing in the macOS app"
	}
	m.appendBenefits("Claude", "Platform", []benefitGroup{cache.Group}, time.Unix(cache.Updated, 0), time.Unix(cache.Attempted, 0), failure, "Claude Platform billing (selected organization)", now)
	return true
}
