package engine

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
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
		tr.Proxy = nil
		tr.TLSClientConfig = &tls.Config{Certificates: []tls.Certificate{cert}, RootCAs: pool, MinVersion: tls.VersionTLS12}
		e.flusher.client = &http.Client{Transport: tr, Timeout: flushTimeout}
	})
	return e.flusher.client, e.flusher.err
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

// flushAll asks puppetserver to drop its cached copy of each env, with at
// most workers requests in flight. It is best effort: puppetserver also
// expires environments on its own, so failures are only logged, and once
// puppetserver proves unreachable the remaining flushes are skipped.
func (e *Engine) flushAll(ctx context.Context, envs []string) {
	if !e.cfg.G10kng.PuppetserverFlush.Enabled || len(envs) == 0 {
		return
	}
	sem := make(chan struct{}, max(e.cfg.G10kng.Workers, 1))
	var (
		wg          sync.WaitGroup
		unreachable atomic.Bool
		skipped     atomic.Int64
	)
	for _, env := range envs {
		sem <- struct{}{}
		wg.Go(func() {
			defer func() { <-sem }()
			if unreachable.Load() {
				skipped.Add(1)
				return
			}
			err := e.doFlush(ctx, env)
			switch {
			case err == nil:
				e.log.Info("flushed puppetserver environment cache", "env", env)
				return
			case isUnreachable(err):
				unreachable.Store(true)
			}
			e.log.Warn("puppetserver environment cache flush failed", "env", env, "err", err)
		})
	}
	wg.Wait()
	if n := skipped.Load(); n > 0 {
		e.log.Warn("puppetserver unreachable, skipped remaining environment cache flushes", "skipped", n)
	}
}

func isUnreachable(err error) bool {
	var op *net.OpError
	return errors.Is(err, context.DeadlineExceeded) || os.IsTimeout(err) || (errors.As(err, &op) && op.Op == "dial")
}
