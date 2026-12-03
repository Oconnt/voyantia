package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"
)

type OAuthConfig struct {
	Endpoint, ClientID, ClientSecret, Audience string
}

func (c OAuthConfig) validate() error {
	u, err := url.Parse(c.Endpoint)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.Fragment != "" || c.ClientID == "" || c.ClientSecret == "" || c.Audience == "" {
		return fmt.Errorf("OAuth requires an HTTPS introspection endpoint, client ID, client secret and audience")
	}
	return nil
}

var identityClient = &http.Client{Timeout: 4 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

func (c OAuthConfig) permits(ctx context.Context, token, scope string) (bool, error) {
	if err := c.validate(); err != nil {
		return false, err
	}
	form := url.Values{"token": {token}, "token_type_hint": {"access_token"}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.Endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return false, err
	}
	req.SetBasicAuth(url.QueryEscape(c.ClientID), url.QueryEscape(c.ClientSecret))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := identityClient.Do(req)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return false, fmt.Errorf("introspection HTTP %d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 65537))
	if err != nil || len(data) > 65536 {
		return false, errors.New("invalid introspection response")
	}
	var claims struct {
		Active   bool
		Scope    string
		Aud      json.RawMessage
		Exp, Nbf int64
	}
	if err := json.Unmarshal(data, &claims); err != nil {
		return false, err
	}
	now := time.Now().Unix()
	if !claims.Active || (claims.Exp != 0 && claims.Exp <= now) || claims.Nbf > now || !slices.Contains(strings.Fields(claims.Scope), scope) {
		return false, nil
	}
	var aud []string
	if json.Unmarshal(claims.Aud, &aud) != nil {
		var single string
		if json.Unmarshal(claims.Aud, &single) != nil {
			return false, nil
		}
		aud = []string{single}
	}
	return slices.Contains(aud, c.Audience), nil
}
