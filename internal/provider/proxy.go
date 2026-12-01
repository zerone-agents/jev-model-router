package provider

import (
	"strings"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/zerone-agents/jev-model-router/internal/routing"
)

func proxyConfig(p routing.Provider) (*schemas.ProxyConfig, error) {
	canonical, err := p.CanonicalProxyURL()
	if err != nil {
		return nil, err
	}
	if canonical == "" {
		return nil, nil
	}
	kind := schemas.Socks5Proxy
	if strings.HasPrefix(canonical, "http://") {
		kind = schemas.HTTPProxy
	}
	return &schemas.ProxyConfig{Type: kind, URL: schemas.NewSecretVar(canonical)}, nil
}
