package httpclient

import (
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/webtile-oss/search/internal/serr"
)

const (
	maxOriginClients = 256
	originIdleTTL    = 30 * time.Second
)

type sender interface {
	Do(req *http.Request) (*http.Response, error)
	Close()
}

type originPool struct {
	newSender func() (sender, error)
	now       func() time.Time

	mu      sync.Mutex
	entries map[string]*originEntry
	closed  bool
}

type originEntry struct {
	origin   string
	s        sender
	refs     int
	lastUsed time.Time
	evicted  bool
}

func newOriginPool(newSender func() (sender, error)) *originPool {
	return &originPool{
		newSender: newSender,
		now:       time.Now,
		entries:   make(map[string]*originEntry),
	}
}

func (p *originPool) Do(req *http.Request) (*http.Response, error) {
	origin := strings.ToLower(req.URL.Scheme + "://" + req.URL.Host)
	entry, err := p.acquire(origin)
	if err != nil {
		return nil, err
	}

	type result struct {
		resp *http.Response
		err  error
	}
	done := make(chan result, 1)
	go func() {
		resp, err := entry.s.Do(req) //nolint:bodyclose // Body is returned to caller wrapped in releasingBody.
		done <- result{resp: resp, err: err}
	}()

	select {
	case r := <-done:
		if r.err != nil {
			p.release(entry)
			return nil, r.err
		}
		r.resp.Body = &releasingBody{ReadCloser: r.resp.Body, release: func() { p.release(entry) }}
		return r.resp, nil
	case <-req.Context().Done():
		go func() {
			r := <-done
			if r.resp != nil {
				_ = r.resp.Body.Close()
			}
			p.release(entry)
		}()
		return nil, req.Context().Err()
	}
}

func (p *originPool) Close() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.closed = true
	for _, e := range p.entries {
		p.remove(e)
	}
}

func (p *originPool) acquire(origin string) (*originEntry, error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	now := p.now()
	p.evictIdle(now)
	entry, ok := p.entries[origin]
	if !ok {
		if len(p.entries) >= maxOriginClients {
			p.evictLeastRecentlyUsed()
		}
		s, err := p.newSender()
		if err != nil {
			return nil, serr.Wrap(serr.CodeFetchFailed, "create HTTP client", err)
		}
		entry = &originEntry{origin: origin, s: s, evicted: p.closed}
		if !p.closed {
			p.entries[origin] = entry
		}
	}
	entry.refs++
	entry.lastUsed = now
	return entry, nil
}

func (p *originPool) release(e *originEntry) {
	p.mu.Lock()
	defer p.mu.Unlock()

	e.refs--
	e.lastUsed = p.now()
	if e.refs == 0 && e.evicted {
		e.s.Close()
	}
}

func (p *originPool) evictIdle(now time.Time) {
	for _, e := range p.entries {
		if e.refs == 0 && now.Sub(e.lastUsed) > originIdleTTL {
			p.remove(e)
		}
	}
}

func (p *originPool) evictLeastRecentlyUsed() {
	var victim *originEntry
	for _, e := range p.entries {
		switch {
		case victim == nil:
			victim = e
		case (e.refs == 0) != (victim.refs == 0):
			if e.refs == 0 {
				victim = e
			}
		case e.lastUsed.Before(victim.lastUsed):
			victim = e
		}
	}
	if victim != nil {
		p.remove(victim)
	}
}

func (p *originPool) remove(e *originEntry) {
	delete(p.entries, e.origin)
	e.evicted = true
	if e.refs == 0 {
		e.s.Close()
	}
}

type releasingBody struct {
	io.ReadCloser
	once    sync.Once
	release func()
}

func (b *releasingBody) Close() error {
	err := b.ReadCloser.Close()
	b.once.Do(b.release)
	return err
}
