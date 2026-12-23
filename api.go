package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"
)

var retryBackoff = []time.Duration{2 * time.Second, 8 * time.Second, 18 * time.Second, 32 * time.Second}

var (
	// errAdminAuth: the admin token was rejected; nothing in this run can work.
	errAdminAuth = errors.New("admin token rejected (401): re-mint it with platform=velocityx-launch")
	// errProxyLoginUnavailable: POST /proxy-login answered 404/405, i.e. the route is
	// missing on this backend. No affiliate can be logged in, so the run stops.
	errProxyLoginUnavailable = errors.New("proxy-login route unavailable")
)

// isFatal reports whether err stops the whole run (every affiliate and source).
func isFatal(err error) bool {
	return errors.Is(err, errAdminAuth) || errors.Is(err, errProxyLoginUnavailable)
}

// affiliateError: this affiliate cannot be proxied (disabled, not an affiliate,
// no permission). Its pairs are skipped; other affiliates continue.
type affiliateError struct{ msg string }

func (e *affiliateError) Error() string { return e.msg }

// pairError: the backend refused this (affiliate, asin) for a reason that will
// not change within the run (400/403/404). The pair's remaining names are dropped.
type pairError struct{ msg string }

func (e *pairError) Error() string { return e.msg }

// sourceError: the backend could not authenticate with this source's vendor
// (e.g. Archer's login is rate-limited or locked). Every link of the source would
// fail the same way, and each retry is one more vendor login attempt that can
// extend a lockout, so the source stops at once with no retry. Its links are
// left not_run, so a later run resumes them.
type sourceError struct{ msg string }

func (e *sourceError) Error() string { return e.msg }

// vendorAuthSignatures are the backend's error texts for a failed vendor login.
var vendorAuthSignatures = []string{"authentication failed", "too many authentication attempts"}

// vendorAuthFailed reports whether a 5xx/429 from /generate-link is a vendor-auth
// failure rather than a transient error.
func vendorAuthFailed(status int, msg string) bool {
	if !retryable(status) {
		return false
	}
	m := strings.ToLower(msg)
	for _, sig := range vendorAuthSignatures {
		if strings.Contains(m, sig) {
			return true
		}
	}
	return false
}

type APIClient struct {
	base       string
	adminToken string
	geoID      string
	maxRetries int
	http       *http.Client
}

func newAPIClient(cfg *Config) *APIClient {
	return &APIClient{
		base:       cfg.APIBaseURL,
		adminToken: cfg.AdminAPIToken,
		geoID:      cfg.GeoID,
		maxRetries: cfg.MaxRetries,
		// The backend bounds a link at 90s (vendor call included).
		http: &http.Client{Timeout: 120 * time.Second},
	}
}

func (a *APIClient) post(ctx context.Context, path, token string, query url.Values, body any) (int, []byte, error) {
	status, respBody, _, err := a.postResp(ctx, path, token, query, body)
	return status, respBody, err
}

// postResp is post plus the response headers (proxy-login reads them to explain a
// response that carries no token).
func (a *APIClient) postResp(ctx context.Context, path, token string, query url.Values, body any) (int, []byte, http.Header, error) {
	buf, err := json.Marshal(body)
	if err != nil {
		return 0, nil, nil, err
	}
	u := a.base + path
	if len(query) > 0 {
		u += "?" + query.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, bytes.NewReader(buf))
	if err != nil {
		return 0, nil, nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := a.http.Do(req)
	if err != nil {
		return 0, nil, nil, err
	}
	defer resp.Body.Close()
	respBody, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	return resp.StatusCode, respBody, resp.Header, err
}

// describeNoToken explains a 200 proxy-login response that carried no "token":
// status, Content-Type, the JSON top-level key NAMES and the Set-Cookie cookie
// NAMES. It never includes a value, since either could be the token itself.
func describeNoToken(status int, body []byte, h http.Header) string {
	keys := "not a JSON object"
	var obj map[string]json.RawMessage
	if json.Unmarshal(body, &obj) == nil {
		names := make([]string, 0, len(obj))
		for k := range obj {
			names = append(names, k)
		}
		sort.Strings(names)
		keys = "[" + strings.Join(names, ",") + "]"
	}
	var cookies []string
	for _, c := range (&http.Response{Header: h}).Cookies() {
		cookies = append(cookies, c.Name)
	}
	sort.Strings(cookies)
	return fmt.Sprintf("proxy-login: no token in response (HTTP %d, content_type=%q, json_keys=%s, set_cookie=[%s])",
		status, h.Get("Content-Type"), keys, strings.Join(cookies, ","))
}

func retryable(status int) bool {
	return status == http.StatusTooManyRequests || status >= 500
}

// apiError renders the backend's {"error": "..."} (or a capped body) for a log line.
func apiError(status int, body []byte) string {
	var e struct {
		Error string `json:"error"`
	}
	msg := strings.TrimSpace(string(body))
	if json.Unmarshal(body, &e) == nil && e.Error != "" {
		msg = e.Error
	}
	if len(msg) > 200 {
		msg = msg[:200] + "…"
	}
	return fmt.Sprintf("HTTP %d: %s", status, msg)
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func backoffFor(attempt int) time.Duration {
	if attempt-1 < len(retryBackoff) {
		return retryBackoff[attempt-1]
	}
	return retryBackoff[len(retryBackoff)-1]
}

// proxyLogin mints an 8h token for the target affiliate through the admin's
// "login as affiliate" (POST /proxy-login). It does not touch the affiliate's
// own session.
//
// Errors: errAdminAuth (401) and errProxyLoginUnavailable (404/405) stop the run.
// Every other failure, including a 200 without a token and a give-up after
// retries, is an affiliateError: tokenStore caches it, so the affiliate is tried
// once per run and the other affiliates carry on.
func (a *APIClient) proxyLogin(ctx context.Context, userID string) (string, error) {
	attempts := a.maxRetries + 1
	var lastErr string
	for attempt := 1; attempt <= attempts; attempt++ {
		status, body, hdr, err := a.postResp(ctx, "/proxy-login", a.adminToken, nil, map[string]string{"target_user_id": userID})
		switch {
		case ctx.Err() != nil:
			return "", ctx.Err()
		case err != nil:
			lastErr = "network: " + err.Error()
		case status == http.StatusOK:
			var r struct {
				Token string `json:"token"`
			}
			if err := json.Unmarshal(body, &r); err != nil || r.Token == "" {
				return "", &affiliateError{describeNoToken(status, body, hdr)}
			}
			return r.Token, nil
		case status == http.StatusUnauthorized:
			return "", errAdminAuth
		case status == http.StatusNotFound || status == http.StatusMethodNotAllowed:
			return "", fmt.Errorf("%w: POST /proxy-login %s", errProxyLoginUnavailable, apiError(status, body))
		case !retryable(status):
			return "", &affiliateError{"proxy-login " + apiError(status, body)}
		default:
			lastErr = apiError(status, body)
		}
		if attempt < attempts {
			wait := backoffFor(attempt)
			logf("WARN", "proxy-login user_id=%s attempt=%d/%d %s retry_in=%s", userID, attempt, attempts, lastErr, wait)
			if err := sleepCtx(ctx, wait); err != nil {
				return "", err
			}
		}
	}
	return "", &affiliateError{fmt.Sprintf("proxy-login gave up after %d attempts: %s", attempts, lastErr)}
}

type linkRequest struct {
	VXCampaignID int    `json:"vx_campaign_id"`
	ASIN         string `json:"asin"`
	LinkName     string `json:"link_name"`
	AffiliateID  string `json:"affiliate_id"`
	SubID        string `json:"sub_id,omitempty"`
	Geo          string `json:"geo"`
	LinkType     string `json:"link_type"`
}

type linkOutcome int

const (
	outcomeCreated linkOutcome = iota
	outcomeDuplicate
)

// tokenStore holds one proxy token per affiliate, minted on first use (just
// before the affiliate's first link), re-minted once when the backend answers
// 401 (an expired 8h session), and dropped by forget when the affiliate is done.
type tokenStore struct {
	api     *APIClient
	mu      sync.Mutex
	entries map[string]*tokenEntry
}

type tokenEntry struct {
	mu     sync.Mutex
	userID string
	token  string
	err    error // permanent failure for this affiliate
}

func newTokenStore(api *APIClient, users map[string]userRow) *tokenStore {
	ts := &tokenStore{api: api, entries: map[string]*tokenEntry{}}
	for aff, u := range users {
		ts.entries[aff] = &tokenEntry{userID: u.UserID}
	}
	return ts
}

func (ts *tokenStore) get(ctx context.Context, affiliate string, refresh bool, stale string) (string, error) {
	ts.mu.Lock()
	e := ts.entries[affiliate]
	ts.mu.Unlock()
	if e == nil {
		return "", &affiliateError{"unknown affiliate"}
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.err != nil {
		return "", e.err
	}
	// Another source's goroutine may already have refreshed it.
	if e.token != "" && !(refresh && e.token == stale) {
		return e.token, nil
	}
	tok, err := ts.api.proxyLogin(ctx, e.userID)
	if err != nil {
		var ae *affiliateError
		if errors.As(err, &ae) {
			e.err = err
		}
		return "", err
	}
	logf("INFO", "proxy token minted affiliate=%s", affiliate)
	e.token = tok
	return tok, nil
}

// forget drops the affiliate's token once all its links have run. A cached
// failure is kept, so a refused affiliate is still tried only once per run.
func (ts *tokenStore) forget(affiliate string) {
	ts.mu.Lock()
	e := ts.entries[affiliate]
	ts.mu.Unlock()
	if e == nil {
		return
	}
	e.mu.Lock()
	e.token = ""
	e.mu.Unlock()
}

// createLink calls POST /generate-link as the affiliate. Each attempt first
// waits on the source's pacer, so retries never exceed the configured rate.
func (a *APIClient) createLink(ctx context.Context, ts *tokenStore, p *pacer, req linkRequest) (linkOutcome, error) {
	attempts := a.maxRetries + 1
	reauthed := false
	q := url.Values{"geo_id": {a.geoID}}
	var lastErr string
	for attempt := 1; attempt <= attempts; {
		token, err := ts.get(ctx, req.AffiliateID, false, "")
		if err != nil {
			return 0, err
		}
		if err := p.wait(ctx); err != nil {
			return 0, err
		}
		status, body, err := a.post(ctx, "/generate-link", token, q, req)
		switch {
		case ctx.Err() != nil:
			return 0, ctx.Err()
		case err != nil:
			lastErr = "network: " + err.Error()
		case status == http.StatusOK:
			return outcomeCreated, nil
		case status == http.StatusConflict:
			return outcomeDuplicate, nil
		case status == http.StatusUnauthorized && !reauthed:
			reauthed = true
			if _, err := ts.get(ctx, req.AffiliateID, true, token); err != nil {
				return 0, err
			}
			continue // a re-auth does not use up an attempt
		case status == http.StatusUnauthorized:
			return 0, &affiliateError{"generate-link still 401 after a fresh proxy token"}
		case !retryable(status):
			return 0, &pairError{apiError(status, body)}
		case vendorAuthFailed(status, apiError(status, body)):
			return 0, &sourceError{"vendor auth failed: " + apiError(status, body)}
		default:
			lastErr = apiError(status, body)
		}
		if attempt < attempts {
			wait := backoffFor(attempt)
			logf("WARN", "generate-link affiliate=%s asin=%s name=%s attempt=%d/%d %s retry_in=%s",
				req.AffiliateID, req.ASIN, req.LinkName, attempt, attempts, lastErr, wait)
			if err := sleepCtx(ctx, wait); err != nil {
				return 0, err
			}
		}
		attempt++
	}
	return 0, fmt.Errorf("gave up after %d attempts: %s", attempts, lastErr)
}

// jwtExpiry decodes a JWT's exp claim without verifying the signature (the
// backend verifies; this only warns before the token runs out).
func jwtExpiry(token string) (time.Time, error) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return time.Time{}, errors.New("not a JWT")
	}
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(parts[1], "="))
	if err != nil {
		return time.Time{}, fmt.Errorf("decode payload: %w", err)
	}
	var claims struct {
		Exp int64 `json:"exp"`
	}
	if err := json.Unmarshal(raw, &claims); err != nil {
		return time.Time{}, fmt.Errorf("parse payload: %w", err)
	}
	if claims.Exp == 0 {
		return time.Time{}, nil
	}
	return time.Unix(claims.Exp, 0), nil
}
