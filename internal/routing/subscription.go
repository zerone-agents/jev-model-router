package routing

import "strings"

// upstreamSubscriptionInactive recognizes only an explicit upstream statement
// that the subscription is inactive. Status codes, request error types and
// generic request/parameter wording never qualify.
func upstreamSubscriptionInactive(u *UpstreamError) bool {
	if u == nil {
		return false
	}
	if u.Details != nil && explicitSubscriptionInactiveMessage(u.Details.Body) {
		return true
	}
	return explicitSubscriptionInactiveMessage(u.Body)
}

func explicitSubscriptionInactiveMessage(payload any) bool {
	body, ok := payload.(map[string]any)
	if !ok {
		return false
	}
	if nested, ok := body["error"].(map[string]any); ok {
		if message, ok := nested["message"].(string); ok && explicitSubscriptionInactive(message) {
			return true
		}
	}
	if message, ok := body["message"].(string); ok && explicitSubscriptionInactive(message) {
		return true
	}
	return false
}

func explicitSubscriptionInactive(message string) bool {
	normalized := strings.TrimRight(strings.ToLower(strings.Join(strings.Fields(message), " ")), " .!;:,")
	switch normalized {
	case "you have no active step plan subscription",
		"you do not have an active step plan subscription",
		"you don't have an active step plan subscription",
		"you have no active stepfun subscription",
		"you do not have an active stepfun subscription",
		"you have no active subscription",
		"you do not have an active subscription",
		"you don't have an active subscription",
		"your step plan subscription is not active",
		"your step plan subscription is inactive",
		"your step plan subscription has expired",
		"step plan subscription is not active",
		"step plan subscription is inactive",
		"step plan subscription has expired",
		"your stepfun subscription is not active",
		"your stepfun subscription is inactive",
		"your stepfun subscription has expired",
		"your subscription is not active",
		"your subscription is inactive",
		"your subscription has expired",
		"subscription is not active",
		"subscription is inactive",
		"subscription has expired":
		return true
	}
	return false
}
