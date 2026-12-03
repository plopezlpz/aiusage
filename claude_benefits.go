package main

import (
	"context"
	"encoding/json"
	"errors"
	"time"
)

const claudeBenefitsEndpoint = claudeUsageEndpoint + "?cedar_ember=1&skip_spend=1"

type benefitState struct {
	Groups      []benefitGroup `json:"groups"`
	UpdatedAt   time.Time      `json:"updated_at"`
	AttemptedAt time.Time      `json:"attempted_at"`
	Failure     string         `json:"failure,omitempty"`
}

func (s benefitState) validate(now time.Time) error {
	if err := validateBenefits(s.Groups); err != nil {
		return err
	}
	if len(s.Groups) > 0 {
		if err := validatePastTimestamp(s.UpdatedAt, now, "benefits updated_at"); err != nil {
			return err
		}
	}
	if err := validatePastTimestamp(s.AttemptedAt, now, "benefits attempted_at"); err != nil {
		return err
	}
	if s.Failure != safeCollectionError(errors.New(s.Failure)) {
		return errors.New("invalid benefits failure")
	}
	return nil
}

func fetchClaudeBenefits(ctx context.Context, client claudeHTTPDoer, token string, now time.Time) ([]benefitGroup, error) {
	body, err := fetchClaudeJSON(ctx, client, token, claudeBenefitsEndpoint)
	if err != nil {
		return nil, err
	}
	return parseClaudeBenefits(body, now)
}

// The read-only variant and cedar_ember grant fields are consumed by Claude
// Code 2.1.322. They describe limit-reset inventory, NOT Console API credits.
// Grants are split into rows using Claude Code's own reset-kind rules.
func parseClaudeBenefits(body []byte, now time.Time) ([]benefitGroup, error) {
	var response struct {
		Resets *struct {
			Eligible         *bool           `json:"eligible"`
			IneligibleReason string          `json:"ineligible_reason"`
			Grants           json.RawMessage `json:"grants"`
		} `json:"cedar_ember"`
	}
	if json.Unmarshal(body, &response) != nil {
		return nil, errors.New("Claude limit resets response was invalid")
	}
	unknown := []benefitGroup{{Kind: "limit_resets", Note: "Limit-reset inventory was not reported. Check https://claude.ai/settings/usage."}}
	if r := response.Resets; r != nil && r.Eligible != nil && !*r.Eligible && r.IneligibleReason == "surface" {
		unknown[0].Note = "Claude does not report banked reset counts to this client. See Settings → Usage in Claude."
		return unknown, nil
	}
	if response.Resets == nil || response.Resets.Eligible == nil || len(response.Resets.Grants) == 0 || string(response.Resets.Grants) == "null" {
		return unknown, nil
	}
	var grants []struct {
		ID              string   `json:"id"`
		Label           string   `json:"label"`
		Left            *int64   `json:"resets_left"`
		StartsAt        *string  `json:"starts_at"`
		EndsAt          *string  `json:"ends_at"`
		Paused          *bool    `json:"paused"`
		Type            *string  `json:"type"`
		Clears          []string `json:"clears"`
		GivesBackWeekly bool     `json:"gives_back_weekly"`
	}
	if json.Unmarshal(response.Resets.Grants, &grants) != nil || len(grants) > 1000 {
		return nil, errors.New("Claude limit reset grants were invalid")
	}
	// Ineligible is not proof of a zero inventory. Avoid presenting grants as
	// spendable when the program reports the account cannot use them.
	if !*response.Resets.Eligible {
		return unknown, nil
	}
	byKind := map[string]*benefitGroup{}
	for _, raw := range grants {
		if raw.Left == nil || *raw.Left < 0 || *raw.Left > 1000000 {
			return nil, errors.New("Claude limit reset grant was incomplete")
		}
		if *raw.Left == 0 || raw.Paused != nil && *raw.Paused {
			continue
		}
		if raw.StartsAt != nil {
			start, err := time.Parse(time.RFC3339, *raw.StartsAt)
			if err != nil {
				return nil, errors.New("Claude reset start date was invalid")
			}
			if start.After(now) {
				continue
			}
		}
		kind := claudeResetKind(raw.GivesBackWeekly, raw.Type, raw.Clears)
		label := raw.Label
		if label == "" || !validBenefitText(label, 128) {
			label = claudeResetKinds[kind].label
		}
		grant := benefitGrant{ID: raw.ID, Label: label, Amount: float64(*raw.Left)}
		if raw.EndsAt != nil {
			expires, err := time.Parse(time.RFC3339, *raw.EndsAt)
			if err != nil {
				return nil, errors.New("Claude reset expiration was invalid")
			}
			stamp := expires.Unix()
			grant.ExpiresAt = &stamp
		}
		// Missing/null ends_at has no proven non-expiring semantics here.
		group := byKind[kind]
		if group == nil {
			total := 0.0
			group = &benefitGroup{Kind: kind, Total: &total, Note: claudeResetKinds[kind].note + " One-time grants, separate from scheduled quota resets. Redemption remains in Claude; eligibility conditions may apply."}
			byKind[kind] = group
		}
		*group.Total += grant.Amount
		group.Grants = append(group.Grants, grant)
	}
	var groups []benefitGroup
	for _, kind := range claudeResetOrder {
		if group := byKind[kind]; group != nil {
			groups = append(groups, *group)
		}
	}
	if len(groups) == 0 {
		total := 0.0
		groups = []benefitGroup{{Kind: "limit_resets", Total: &total, Note: "No usable one-time limit resets are available."}}
	}
	if validateBenefits(groups) != nil {
		return nil, errors.New("Claude limit reset grants were invalid")
	}
	return groups, nil
}

var claudeResetOrder = []string{"full_resets", "fable_resets", "weekly_resets", "session_resets"}

var claudeResetKinds = map[string]struct{ label, note string }{
	"full_resets":    {"Full reset", "Full resets refill both your 5-hour and weekly limits."},
	"fable_resets":   {"Fable reset", "Fable resets return what Fable used to your weekly limit."},
	"weekly_resets":  {"Weekly reset", "Weekly resets refill your weekly limits."},
	"session_resets": {"5-hour reset", "5-hour resets refill your 5-hour limit."},
}

// Mirrors Claude Code: gives_back_weekly marks a Fable reset, then an explicit
// type wins, then the cleared limits decide.
func claudeResetKind(givesBackWeekly bool, kind *string, clears []string) string {
	if givesBackWeekly {
		return "fable_resets"
	}
	if kind != nil {
		switch *kind {
		case "session":
			return "session_resets"
		case "weekly":
			return "weekly_resets"
		case "full":
			return "full_resets"
		}
	}
	session, other := false, false
	for _, limit := range clears {
		if limit == "five_hour" {
			session = true
		} else {
			other = true
		}
	}
	switch {
	case session && !other:
		return "session_resets"
	case other && !session:
		return "weekly_resets"
	default:
		return "full_resets"
	}
}
