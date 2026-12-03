package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	kimiUsageEndpoint      = "https://api.kimi.com/coding/v1/usages"
	maxKimiCredentialsSize = 16 << 10
)

type kimiOAuthCredentials struct {
	AccessToken string `json:"access_token"`
	ExpiresAt   int64  `json:"expires_at"`
}

// Modern Kimi's local server discards usage/limits and exposes only deprecated
// ratios. Those ratios can be zero even while the current counters show usage.
func collectKimiQuotas(ctx context.Context, factory kimiCommandFactory, tokenPath string, now time.Time) ([]kimiCachedQuota, error) {
	home, err := kimiHome()
	if err != nil {
		return nil, err
	}
	path := filepath.Join(home, "credentials", "kimi-code.json")
	credentials, err := loadKimiOAuthCredentials(path)
	if errors.Is(err, os.ErrNotExist) {
		return fetchKimi(ctx, factory, tokenPath, now)
	}
	if err != nil {
		return nil, err
	}
	if !time.Unix(credentials.ExpiresAt, 0).After(time.Now()) {
		// Let Kimi own token refresh and its cross-process credential locks.
		// Never use the potentially incorrect local quotas as a fallback.
		_, _ = fetchKimi(ctx, factory, tokenPath, now)
		credentials, err = loadKimiOAuthCredentials(path)
		if err != nil {
			return nil, err
		}
		if !time.Unix(credentials.ExpiresAt, 0).After(time.Now()) {
			return nil, errors.New("Kimi OAuth access token is expired — run kimi login")
		}
	}
	client := newKimiUsageHTTPClient()
	defer client.Transport.(*http.Transport).CloseIdleConnections()
	return fetchKimiCurrentUsage(ctx, client, credentials.AccessToken, now)
}

func loadKimiOAuthCredentials(path string) (kimiOAuthCredentials, error) {
	// Lstat distinguishes absent modern credentials (legacy install) from unsafe
	// files. Opening below checks ownership, permissions and symlinks on the fd.
	if _, err := os.Lstat(path); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return kimiOAuthCredentials{}, os.ErrNotExist
		}
		return kimiOAuthCredentials{}, errors.New("Kimi OAuth credentials are unavailable")
	}
	file, err := openPrivateKimiFile(path)
	if err != nil {
		return kimiOAuthCredentials{}, errors.New("Kimi OAuth credentials must be a private regular file owned by the current user")
	}
	defer file.Close()
	body, err := io.ReadAll(io.LimitReader(file, maxKimiCredentialsSize+1))
	if err != nil || len(body) > maxKimiCredentialsSize {
		return kimiOAuthCredentials{}, errors.New("Kimi OAuth credentials are unreadable or oversized")
	}
	var credentials kimiOAuthCredentials
	if json.Unmarshal(body, &credentials) != nil {
		return kimiOAuthCredentials{}, errors.New("Kimi OAuth credentials are invalid JSON")
	}
	if _, err := readBoundedKimiToken(strings.NewReader(credentials.AccessToken)); err != nil || strings.ContainsAny(credentials.AccessToken, "\r\n") || credentials.ExpiresAt <= 0 {
		return kimiOAuthCredentials{}, errors.New("Kimi OAuth credentials are invalid — run kimi login")
	}
	return credentials, nil
}

func newKimiUsageHTTPClient() *http.Client {
	return &http.Client{
		Timeout:   kimiRequestTimeout,
		Transport: &http.Transport{Proxy: nil, MaxResponseHeaderBytes: maxKimiResponseHeaderSize},
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return errors.New("redirects are disabled")
		},
	}
}

func fetchKimiCurrentUsage(ctx context.Context, client claudeHTTPDoer, token string, now time.Time) ([]kimiCachedQuota, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, kimiUsageEndpoint, nil)
	if err != nil {
		return nil, errors.New("create Kimi OAuth usage request")
	}
	request.Header.Set("Authorization", "Bearer "+token)
	request.Header.Set("Accept", "application/json")
	response, err := client.Do(request)
	if err != nil {
		return nil, errors.New("request Kimi OAuth usage failed")
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("Kimi OAuth usage endpoint returned HTTP %d", response.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, maxKimiResponseSize+1))
	if err != nil || len(body) > maxKimiResponseSize {
		return nil, errors.New("Kimi OAuth usage response is unreadable or oversized")
	}
	return parseKimiCurrentUsage(body, now)
}

type kimiCurrentCounter struct {
	Limit     json.Number `json:"limit"`
	Used      json.Number `json:"used"`
	Remaining json.Number `json:"remaining"`
	ResetTime *string     `json:"resetTime"`
}

type kimiCurrentUsageResponse struct {
	Usage  *kimiCurrentCounter `json:"usage"`
	Limits []struct {
		Window *struct {
			Duration *int64 `json:"duration"`
			TimeUnit string `json:"timeUnit"`
		} `json:"window"`
		Detail *kimiCurrentCounter `json:"detail"`
	} `json:"limits"`
}

func parseKimiCurrentUsage(body []byte, now time.Time) ([]kimiCachedQuota, error) {
	var response kimiCurrentUsageResponse
	decoder := json.NewDecoder(bytes.NewReader(body))
	if decoder.Decode(&response) != nil {
		return nil, errors.New("Kimi OAuth usage response was invalid JSON")
	}
	var extra any
	if !errors.Is(decoder.Decode(&extra), io.EOF) {
		return nil, errors.New("Kimi OAuth usage response contained multiple values")
	}
	quotas := make([]kimiCachedQuota, 0, 1+len(response.Limits))
	seen := make(map[string]bool)
	appendCounter := func(counter *kimiCurrentCounter, duration int64, unit string) error {
		if counter == nil {
			return errors.New("Kimi quota detail is missing")
		}
		limit, err := counter.Limit.Float64()
		if err != nil {
			return errors.New("Kimi quota limit is invalid")
		}
		var used float64
		if counter.Used != "" {
			used, err = counter.Used.Float64()
			if counter.Remaining != "" {
				remaining, remErr := counter.Remaining.Float64()
				// Allow only floating-point rounding in fractional counters.
				if remErr != nil || remaining < 0 || remaining > limit || math.Abs((limit-used)-remaining) > limit*4e-16 {
					return errors.New("Kimi quota counters disagree")
				}
			}
		} else {
			var remaining float64
			remaining, err = counter.Remaining.Float64()
			if remaining < 0 || remaining > limit {
				return errors.New("Kimi quota remaining value is out of range")
			}
			used = limit - remaining
		}
		if err != nil {
			return errors.New("Kimi quota used/remaining value is invalid")
		}
		quota, err := parseKimiWindow(kimiUsageWindow{
			Window: &struct {
				Duration *int64  `json:"duration"`
				Unit     *string `json:"unit"`
			}{Duration: &duration, Unit: &unit},
			Used: &used, Limit: &limit, ResetAt: counter.ResetTime,
		}, now)
		if err != nil {
			return err
		}
		if seen[quota.Window] {
			return errors.New("Kimi returned duplicate quota windows")
		}
		seen[quota.Window] = true
		quotas = append(quotas, quota)
		return nil
	}
	if response.Usage != nil {
		if err := appendCounter(response.Usage, 7, "day"); err != nil {
			return nil, err
		}
	}
	for _, limit := range response.Limits {
		if limit.Window == nil || limit.Window.Duration == nil || !strings.HasPrefix(limit.Window.TimeUnit, "TIME_UNIT_") {
			return nil, errors.New("Kimi quota window is invalid")
		}
		duration := *limit.Window.Duration
		unit := strings.ToLower(strings.TrimPrefix(limit.Window.TimeUnit, "TIME_UNIT_"))
		if unit == "minute" && duration == 300 {
			duration, unit = 5, "hour"
		}
		if err := appendCounter(limit.Detail, duration, unit); err != nil {
			return nil, err
		}
	}
	if len(quotas) == 0 {
		return nil, errors.New("Kimi returned no current quota counters")
	}
	orderKimiQuotas(quotas)
	return quotas, nil
}
