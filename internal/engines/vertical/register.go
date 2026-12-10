package vertical

import (
	"github.com/webtile-oss/search/internal/config"
	"github.com/webtile-oss/search/internal/engine"
)

// RegisterAll constructs all 13 Tier A vertical engines in deterministic order.
func RegisterAll(doer engine.HTTPDoer, cfg config.Config) []engine.Engine {
	return []engine.Engine{
		NewGitHub(doer, cfg),
		NewNPM(doer, cfg),
		NewPyPI(doer, cfg),
		NewCrates(doer, cfg),
		NewGoPkg(doer, cfg),
		NewOpenAlex(doer, cfg),
		NewArXiv(doer, cfg),
		NewCrossref(doer, cfg),
		NewHN(doer, cfg),
		NewStackExchange(doer, cfg),
		NewWikipedia(doer, cfg),
		NewGDELT(doer, cfg),
		NewLLMsTxt(doer, cfg),
	}
}
