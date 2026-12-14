package gateway

import (
	"context"
	"fmt"
	"net/http"
	"time"
)

const (
	priceRefreshAfter = 24 * time.Hour
	priceCheckEvery   = time.Hour
)

// refreshPrices fetches the list once. The request carries nothing about the
// owner: no key, no cookie, no identifying header.
func (g *Gateway) refreshPrices(ctx context.Context, url string) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", "agent-net")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("http %d", resp.StatusCode)
	}
	list, err := parseOpenRouterPrices(resp.Body)
	if err != nil {
		return err
	}
	return g.store.ReplacePrices(list)
}

// RunPrices keeps the price list fresh until ctx ends: once at start when the
// copy is more than a day old, and then each day. A failed fetch keeps the old
// prices and logs one line. url is OpenRouterModelsURL outside tests.
func (g *Gateway) RunPrices(ctx context.Context, url string) {
	check := func() {
		_, updated, err := g.store.storedPrices()
		if err == nil && g.store.now().Sub(time.Unix(updated, 0)) < priceRefreshAfter {
			return
		}
		if err := g.refreshPrices(ctx, url); err != nil {
			g.logLine("prices.refresh_failed", "err", err)
			return
		}
		g.logLine("prices.refreshed")
	}
	check()
	t := time.NewTicker(priceCheckEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			check()
		}
	}
}
