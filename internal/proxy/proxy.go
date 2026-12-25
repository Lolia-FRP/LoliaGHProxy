// Package proxy implements the HTTP gateway and owns all in-flight downloads.
package proxy

import (
	"context"
	"net/http"
	"os"
	"sync"
	"time"

	"loliaghproxy/internal/config"
	"loliaghproxy/internal/disk"
)

type Proxy struct {
	cfg     config.Config
	token   string
	client  *http.Client
	slots   chan struct{}
	metrics metrics
	mem     *memory
	store   *disk.Store

	ctx     context.Context
	cancel  context.CancelFunc
	mu      sync.Mutex
	flights map[string]*flight
	workers sync.WaitGroup
}

func New(cfg config.Config) (*Proxy, error) {
	p := &Proxy{
		cfg: cfg, token: os.Getenv(cfg.GitHub.TokenEnv),
		slots:   make(chan struct{}, cfg.Upstream.MaxConcurrent),
		flights: make(map[string]*flight),
		mem:     newMemory(cfg.Cache.MemorySize, cfg.Cache.StaleIfError),
	}
	client, err := p.githubClient()
	if err != nil {
		return nil, err
	}
	p.client = client
	if cfg.Cache.Enabled {
		store, err := disk.Open(cfg.Cache.Directory, cfg.Cache.MaxSize, cfg.Cache.ReleaseTTL, cfg.Cache.StaleIfError)
		if err != nil {
			return nil, err
		}
		p.store = store
	}
	p.ctx, p.cancel = context.WithCancel(context.Background())
	if p.store != nil {
		p.workers.Add(1)
		go p.cleanup()
	}
	return p, nil
}

func (p *Proxy) cleanup() {
	defer p.workers.Done()
	t := time.NewTicker(p.cfg.Cache.CleanupInterval)
	defer t.Stop()
	for {
		select {
		case <-p.ctx.Done():
			return
		case <-t.C:
			p.store.Cleanup()
			p.mem.cleanup()
		}
	}
}

// Close runs after HTTP shutdown. Cancel any fills whose readers all left.
func (p *Proxy) Close() {
	p.mu.Lock()
	p.cancel()
	p.mu.Unlock()
	p.workers.Wait()
	p.client.CloseIdleConnections()
}
