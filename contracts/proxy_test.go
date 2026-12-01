package contracts

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestProviderProxySchema(t *testing.T) {
	for _, tc := range []struct {
		field string
		valid bool
	}{
		{"", true}, {`,"proxy_url":null`, true}, {`,"proxy_url":"HTTP://proxy:80/"`, true},
		{`,"proxy_url":"socks5://[::1]:65535"`, true}, {`,"proxy_url":""`, false},
		{`,"proxy_url":false`, false}, {`,"proxy_url":"https://proxy:80"`, false},
		{`,"proxy_url":"http://p:80?"`, false}, {`,"proxy_url":"http://u:secret@p:80"`, false},
		{`,"proxy_url":"http://` + strings.Repeat("x", 4087) + `:80"`, false},
	} {
		b := json.RawMessage(`{"id":"p","base_url":"https://example.com","secret_ref":"env:KEY"` + tc.field + `}`)
		if err := Validate("providers.put", b); (err == nil) != tc.valid {
			t.Errorf("%s expected valid=%v: %v", tc.field, tc.valid, err)
		}
	}
	for _, c := range Catalog() {
		if c.ID == "providers.put" || c.ID == "providers.get" || c.ID == "providers.list" {
			if !strings.Contains(string(c.OutputSchema), `"proxy_url"`) {
				t.Errorf("%s output omits proxy", c.ID)
			}
		}
		if c.ID == "decision.put" && strings.Contains(string(c.InputSchema), `"proxy_url"`) {
			t.Fatal("decision proxy is outside scope")
		}
	}
}
