package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestKimiCurrentUsagePrefersCountersOverZeroLegacyRatios(t *testing.T) {
	now := time.Now()
	reset := now.Add(time.Hour).Format(time.RFC3339)
	body := fmt.Sprintf(`{"usage":{"limit":"100","used":"14","remaining":"86","resetTime":%q},"limits":[{"window":{"duration":300,"timeUnit":"TIME_UNIT_MINUTE"},"detail":{"limit":"100","remaining":"97","resetTime":%q}}],"usages":{"limit_5h":{"used_ratio":0},"limit_7d":{"used_ratio":0}}}`, reset, reset)
	quotas, err := parseKimiCurrentUsage([]byte(body), now)
	if err != nil || len(quotas) != 2 {
		t.Fatalf("quotas = %#v, %v", quotas, err)
	}
	if quotas[0].Window != "5-hour" || quotas[0].RemainingPercentage != 97 || quotas[1].Window != "Weekly" || quotas[1].RemainingPercentage != 86 {
		t.Fatalf("quotas = %#v", quotas)
	}
	if err := validateKimiCache(kimiCacheFile{Version: cacheVersion, Provider: "Kimi Code", UpdatedAt: now, Quotas: quotas}, now); err != nil {
		t.Fatal(err)
	}
}

func TestKimiCurrentUsageRejectsMissingOrInvalidCounters(t *testing.T) {
	now := time.Now()
	reset := now.Add(time.Hour).Format(time.RFC3339)
	for name, body := range map[string]string{
		"tiny negative remaining": fmt.Sprintf(`{"usage":{"limit":100,"remaining":-1e-16,"resetTime":%q}}`, reset),
		"inconsistent counters":   fmt.Sprintf(`{"usage":{"limit":100,"used":0,"remaining":86,"resetTime":%q}}`, reset),
		"legacy only":             `{"usages":{"limit_7d":{"used_ratio":0}}}`,
		"missing used":            fmt.Sprintf(`{"usage":{"limit":100,"resetTime":%q}}`, reset),
		"invalid used":            fmt.Sprintf(`{"usage":{"limit":100,"used":"NaN","resetTime":%q}}`, reset),
		"excess used":             fmt.Sprintf(`{"usage":{"limit":100,"used":101,"resetTime":%q}}`, reset),
		"negative remaining":      fmt.Sprintf(`{"usage":{"limit":100,"remaining":-1,"resetTime":%q}}`, reset),
		"excess remaining":        fmt.Sprintf(`{"usage":{"limit":100,"remaining":101,"resetTime":%q}}`, reset),
		"zero limit":              fmt.Sprintf(`{"usage":{"limit":0,"used":0,"resetTime":%q}}`, reset),
		"missing reset":           `{"usage":{"limit":100,"used":0}}`,
		"missing detail":          `{"limits":[{"window":{"duration":5,"timeUnit":"TIME_UNIT_HOUR"}}]}`,
		"missing window":          `{"limits":[{"detail":{"limit":100,"used":0}}]}`,
		"trailing JSON":           `{} {}`,
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := parseKimiCurrentUsage([]byte(body), now); err == nil {
				t.Fatal("accepted invalid counters")
			}
		})
	}
}

func TestKimiCurrentCredentialsAreBoundedAndPrivate(t *testing.T) {
	if !kimiProcessGroupsSupported() {
		t.Skip("Unix credentials")
	}
	path := filepath.Join(t.TempDir(), "credentials.json")
	good := fmt.Sprintf(`{"access_token":"fake-secret","expires_at":%d}`, time.Now().Add(time.Hour).Unix())
	for name, body := range map[string]string{
		"valid":              good,
		"bad JSON":           `{"access_token":"fake-secret",`,
		"oversized":          strings.Repeat("x", maxKimiCredentialsSize+1),
		"invalid token":      `{"access_token":"fake-secret\n","expires_at":100}`,
		"missing expiration": `{"access_token":"fake-secret"}`,
	} {
		t.Run(name, func(t *testing.T) {
			if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
			got, err := loadKimiOAuthCredentials(path)
			if name == "valid" {
				if err != nil || got.AccessToken != "fake-secret" {
					t.Fatalf("valid credentials: %v", err)
				}
			} else if err == nil || strings.Contains(err.Error(), "fake-secret") {
				t.Fatalf("unsafe error: %v", err)
			}
		})
	}
	if err := os.WriteFile(path, []byte(good), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := loadKimiOAuthCredentials(path); err == nil {
		t.Fatal("accepted public file")
	}
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := loadKimiOAuthCredentials(path); err != nil {
		t.Fatal(err)
	}
	link := path + ".link"
	if err := os.Symlink(path, link); err != nil {
		t.Fatal(err)
	}
	if _, err := loadKimiOAuthCredentials(link); err == nil {
		t.Fatal("accepted symlink")
	}
	if _, err := loadKimiOAuthCredentials(path + ".missing"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing: %v", err)
	}
}

type kimiCurrentDoerFunc func(*http.Request) (*http.Response, error)

func (f kimiCurrentDoerFunc) Do(r *http.Request) (*http.Response, error) { return f(r) }

func TestFetchKimiCurrentUsageRequestAndBounds(t *testing.T) {
	now := time.Now()
	body := fmt.Sprintf(`{"usage":{"limit":100,"used":14,"resetTime":%q}}`, now.Add(time.Hour).Format(time.RFC3339))
	for _, test := range []struct {
		name   string
		status int
		body   string
		err    error
		wantOK bool
	}{
		{"valid", 200, body, nil, true},
		{"status", 401, "fake-secret", nil, false},
		{"oversized", 200, strings.Repeat("x", maxKimiResponseSize+1), nil, false},
		{"transport", 0, "", errors.New("fake-secret"), false},
	} {
		t.Run(test.name, func(t *testing.T) {
			client := kimiCurrentDoerFunc(func(r *http.Request) (*http.Response, error) {
				if r.URL.String() != kimiUsageEndpoint || r.Method != "GET" || r.Header.Get("Authorization") != "Bearer fake-secret" {
					t.Fatal("incorrect request")
				}
				if test.err != nil {
					return nil, test.err
				}
				return &http.Response{StatusCode: test.status, Body: io.NopCloser(strings.NewReader(test.body))}, nil
			})
			quotas, err := fetchKimiCurrentUsage(context.Background(), client, "fake-secret", now)
			if test.wantOK {
				if err != nil || len(quotas) != 1 || quotas[0].RemainingPercentage != 86 {
					t.Fatalf("quotas: %#v, %v", quotas, err)
				}
			} else if err == nil || strings.Contains(err.Error(), "fake-secret") {
				t.Fatalf("unsafe error: %v", err)
			}
		})
	}
}

func TestKimiCurrentHTTPClientDisablesRedirectsAndProxy(t *testing.T) {
	client := newKimiUsageHTTPClient()
	transport := client.Transport.(*http.Transport)
	defer transport.CloseIdleConnections()
	if transport.Proxy != nil || transport.MaxResponseHeaderBytes != maxKimiResponseHeaderSize || client.Timeout != kimiRequestTimeout {
		t.Fatal("unsafe client configuration")
	}
	var received bool
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { received = true }))
	defer target.Close()
	redirect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, target.URL, 302) }))
	defer redirect.Close()
	response, err := client.Get(redirect.URL)
	if response != nil {
		response.Body.Close()
	}
	if err == nil || received {
		t.Fatal("followed redirect")
	}
}

func TestKimiExpiredCredentialsNeverFallBackToFullLocalQuotas(t *testing.T) {
	if !kimiProcessGroupsSupported() {
		t.Skip("Unix collector")
	}
	home := t.TempDir()
	t.Setenv("KIMI_CODE_HOME", home)
	if err := os.Mkdir(filepath.Join(home, "credentials"), 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(home, "credentials", "kimi-code.json")
	writePathToken(t, path, `{"access_token":"fake-secret","expires_at":1}`, 0o600)
	called := false
	factory := func(ctx context.Context) *exec.Cmd {
		called = true
		return exec.CommandContext(ctx, home+"/missing-kimi")
	}
	_, err := collectKimiQuotas(context.Background(), factory, home+"/server.token", time.Now())
	if !called || err == nil || !strings.Contains(err.Error(), "expired") {
		t.Fatalf("expired collection: called=%v, err=%v", called, err)
	}
}
