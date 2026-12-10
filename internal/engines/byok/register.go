package byok

import (
	"github.com/webtile-oss/search/internal/config"
	"github.com/webtile-oss/search/internal/engine"
)

// RegisterAll constructs all Tier C self-hosted and BYOK engines in deterministic order.
// Every Tier C engine starts disabled unless its credential or SearXNG URL is configured.
func RegisterAll(doer engine.HTTPDoer, cfg config.Config) []engine.Engine {
	return []engine.Engine{
		NewSearXNG(doer, cfg),
		NewKagi(doer, cfg),
		NewExa(doer, cfg),
		NewTavily(doer, cfg),
		NewBraveAPI(doer, cfg),
		NewSerper(doer, cfg),
		NewParallel(doer, cfg),
		NewMojeekAPI(doer, cfg),
	}
}
