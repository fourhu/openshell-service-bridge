package main

import (
	"context"
	"fmt"
	"net/http"
	"time"
)

// Run inside Envoy's container from preStop. Never expose the admin API
// through the readiness server or depend on curl in the runtime image.
func drain(ctx context.Context, duration time.Duration) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://127.0.0.1:9901/drain_listeners?graceful", nil)
	if err != nil {
		return err
	}
	client := http.Client{Timeout: 2 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("Envoy drain returned %s", resp.Status)
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(duration):
		return nil
	}
}
