package app

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"testing"

	"github.com/webtile-oss/search/internal/engine"
	"github.com/webtile-oss/search/internal/serr"
)

type stubService struct{ engine.Service }

func (stubService) Search(_ context.Context, q engine.Query) (engine.SearchResult, error) {
	return engine.SearchResult{Status: engine.VerdictOK, Query: q.Query}, nil
}

func (stubService) Readiness(context.Context) engine.ReadinessInfo {
	return engine.ReadinessInfo{Ready: true}
}

func TestLazyServiceReportsAttachErrorAndRetries(t *testing.T) {
	t.Parallel()
	attempts := 0
	closed := 0
	l := newLazyService(func(context.Context) (engine.Service, func(), error) {
		attempts++
		if attempts == 1 {
			return nil, nil, serr.New(serr.CodeDaemonUnavailable, `daemon version "0c45896" does not match binary version "0.1.0"`)
		}
		return stubService{}, func() { closed++ }, nil
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))

	_, err := l.Search(t.Context(), engine.Query{Query: "q"})
	var se *serr.Error
	if !errors.As(err, &se) || se.Code != serr.CodeDaemonUnavailable {
		t.Fatalf("first call error = %v, want DAEMON_UNAVAILABLE", err)
	}
	// The tool result shows only se.Message, so it must carry the cause and the next step.
	for _, want := range []string{`daemon version "0c45896" does not match binary version "0.1.0"`, "webtile-search doctor", "webtile-search daemon stop"} {
		if !strings.Contains(se.Message, want) {
			t.Fatalf("message %q is missing %q", se.Message, want)
		}
	}

	res, err := l.Search(t.Context(), engine.Query{Query: "q"})
	if err != nil || res.Query != "q" {
		t.Fatalf("second call = %+v, %v; want a retry that attaches", res, err)
	}
	if !l.Readiness(t.Context()).Ready || attempts != 2 {
		t.Fatalf("attached service should be reused (attempts=%d)", attempts)
	}
	l.Close()
	if closed != 1 {
		t.Fatalf("cleanup calls = %d, want 1", closed)
	}
}
