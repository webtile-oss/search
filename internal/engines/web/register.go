package web

import (
	"github.com/webtile-oss/search/internal/config"
	"github.com/webtile-oss/search/internal/engine"
)

// RegisterAll constructs all shipped Tier B web metasearch engines in deterministic order.
// Permanently removed engines (stract, mojeek HTML, startpage, brave_html, bing_html, yahoo_html)
// are intentionally excluded per B1/D3.
func RegisterAll(doer engine.HTTPDoer, cfg config.Config) []engine.Engine {
	return []engine.Engine{
		NewDDG(doer),
		NewMarginalia(doer, cfg),
		NewMwmbl(doer, cfg),
	}
}
