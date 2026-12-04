package closedloop

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"
)

// The target owns a single release resource and commits its image and action ID
// atomically under a strong If-Match precondition.
type httpReleaseTarget struct{}

var releaseClient = &http.Client{Timeout: 12 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

func releaseRequest(ctx context.Context, r Rule, method string, body []byte) (*http.Request, error) {
	if !safeEndpoint(r.TargetURL) {
		return nil, errors.New("invalid release endpoint")
	}
	token := os.Getenv(r.TargetTokenEnv)
	if token == "" {
		return nil, errors.New("release credential unavailable")
	}
	req, err := http.NewRequestWithContext(ctx, method, r.TargetURL, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")
	return req, nil
}
func (httpReleaseTarget) Observe(ctx context.Context, r Rule) (Deployment, error) {
	req, err := releaseRequest(ctx, r, "GET", nil)
	if err != nil {
		return Deployment{}, err
	}
	resp, err := releaseClient.Do(req)
	if err != nil {
		return Deployment{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return Deployment{}, fmt.Errorf("release read HTTP %d", resp.StatusCode)
	}
	tag := resp.Header.Get("ETag")
	if len(tag) < 3 || len(tag) > 256 || tag[0] != '"' || tag[len(tag)-1] != '"' || strings.ContainsAny(tag[1:len(tag)-1], "\x22\r\n") {
		return Deployment{}, errors.New("release target requires a strong ETag")
	}
	var d Deployment
	if err = json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&d); err != nil {
		return Deployment{}, err
	}
	if d.UID == "" || d.Image == "" {
		return Deployment{}, errors.New("invalid release resource")
	}
	d.Version = tag
	return d, nil
}
func (httpReleaseTarget) Restore(ctx context.Context, r Rule, expected Deployment, action string) error {
	body, err := json.Marshal(object{"uid": expected.UID, "expected_image": expected.Image, "image": r.RestoreImage, "action_id": action})
	if err != nil {
		return err
	}
	req, err := releaseRequest(ctx, r, "PUT", body)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("If-Match", expected.Version)
	req.Header.Set("Idempotency-Key", action)
	// The action ledger owns recovery; the transport must not replay the body.
	req.GetBody = nil
	resp, err := releaseClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("release restore HTTP %d", resp.StatusCode)
	}
	return nil
}
