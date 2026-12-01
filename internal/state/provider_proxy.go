package state

import (
	"encoding/json"

	"github.com/zerone-agents/jev-model-router/internal/management"
	"github.com/zerone-agents/jev-model-router/internal/routing"
)

// Preserve presence before credential preparation serializes the resource.
// The caller has already validated the schema and computed the original digest.
func prepareProviderProxy(c management.Call, current routing.Snapshot) (management.Call, error) {
	if c.CapabilityID != "providers.put" {
		return c, nil
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(c.Input, &fields); err != nil {
		return c, routing.Fail("invalid_request", "invalid provider input")
	}
	var id string
	json.Unmarshal(fields["id"], &id)
	var value *string
	if raw, provided := fields["proxy_url"]; provided {
		if err := json.Unmarshal(raw, &value); err != nil {
			return c, routing.Fail("invalid_request", "invalid provider proxy URL")
		}
	} else {
		for _, old := range current.Providers {
			if old.ID == id && old.ProxyURL != nil {
				copy := *old.ProxyURL
				value = &copy
				break
			}
		}
	}
	if value != nil {
		canonical, err := routing.NormalizeProxyURL(*value)
		if err != nil {
			return c, err
		}
		value = &canonical
	}
	fields["proxy_url"], _ = json.Marshal(value)
	c.Input, _ = json.Marshal(fields)
	return c, nil
}
