package engine

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"
)

const flushTimeout = 30 * time.Second

type flusher struct {
	once   sync.Once
	client *http.Client
	err    error
}

func (e *Engine) flushClient() (*http.Client, error) {
	e.flusher.once.Do(func() {
		f := e.cfg.G10kng.PuppetserverFlush
		cert, err := tls.LoadX509KeyPair(f.Cert, f.Key)
		if err != nil {
			e.flusher.err = fmt.Errorf("load client cert: %w", err)
			return
		}
		pem, err := os.ReadFile(f.CA)
		if err != nil {
			e.flusher.err = fmt.Errorf("read ca: %w", err)
			return
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pem) {
			e.flusher.err = fmt.Errorf("%s holds no PEM certificates", f.CA)
			return
		}
		tr := http.DefaultTransport.(*http.Transport).Clone()
		tr.TLSClientConfig = &tls.Config{Certificates: []tls.Certificate{cert}, RootCAs: pool, MinVersion: tls.VersionTLS12}
		e.flusher.client = &http.Client{Transport: tr, Timeout: flushTimeout}
	})
	return e.flusher.client, e.flusher.err
}

// flush asks puppetserver to drop its cached copy of env. It is best effort:
// puppetserver also expires environments on its own, so a failure is only
// logged.
func (e *Engine) flush(ctx context.Context, env string) {
	if !e.cfg.G10kng.PuppetserverFlush.Enabled {
		return
	}
	if err := e.doFlush(ctx, env); err != nil {
		e.log.Warn("puppetserver environment cache flush failed", "env", env, "err", err)
		return
	}
	e.log.Info("flushed puppetserver environment cache", "env", env)
}

func (e *Engine) doFlush(ctx context.Context, env string) error {
	client, err := e.flushClient()
	if err != nil {
		return err
	}
	u := strings.TrimRight(e.cfg.G10kng.PuppetserverFlush.URL, "/") + "/puppet-admin-api/v1/environment-cache?environment=" + url.QueryEscape(env)
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, u, nil)
	if err != nil {
		return err
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode/100 != 2 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("%s: %s", resp.Status, strings.TrimSpace(string(body)))
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))
	return nil
}

// flushAll flushes envs with at most workers requests in flight.
func (e *Engine) flushAll(ctx context.Context, envs []string) {
	if !e.cfg.G10kng.PuppetserverFlush.Enabled || len(envs) == 0 {
		return
	}
	sem := make(chan struct{}, max(e.cfg.G10kng.Workers, 1))
	var wg sync.WaitGroup
	for _, env := range envs {
		sem <- struct{}{}
		wg.Go(func() {
			defer func() { <-sem }()
			e.flush(ctx, env)
		})
	}
	wg.Wait()
}
