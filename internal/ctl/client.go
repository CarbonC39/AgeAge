package ctl

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"time"
)

type Client struct {
	http *http.Client
}

func NewClient(socketPath string) *Client {
	dialer := &net.Dialer{Timeout: 5 * time.Second}
	transport := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return dialer.DialContext(ctx, "unix", socketPath)
		},
		IdleConnTimeout: 30 * time.Second,
	}
	return &Client{http: &http.Client{
		Transport: transport,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}}
}

func (c *Client) Close() { c.http.CloseIdleConnections() }

func (c *Client) Status(ctx context.Context, response any) error {
	return c.do(ctx, http.MethodGet, "/v1/status", "", nil, response)
}

func (c *Client) Reload(ctx context.Context, req ReloadRequest, response any) error {
	return c.do(ctx, http.MethodPost, "/v1/reload", "", req, response)
}

func (c *Client) GC(ctx context.Context, req GCRequest, response any) error {
	return c.do(ctx, http.MethodPost, "/v1/gc", "", req, response)
}

func (c *Client) Run(ctx context.Context, req RunRequest, idempotencyKey string, response any) error {
	return c.do(ctx, http.MethodPost, "/v1/run", idempotencyKey, req, response)
}

func (c *Client) ListCron(ctx context.Context, opts CronListOptions, response any) error {
	query := url.Values{"include_paused": {strconv.FormatBool(opts.IncludePaused)}, "limit_runs": {strconv.Itoa(opts.LimitRuns)}}
	return c.do(ctx, http.MethodGet, "/v1/cron?"+query.Encode(), "", nil, response)
}

func (c *Client) UpsertCron(ctx context.Context, req CronUpsertRequest, idempotencyKey string, response any) error {
	return c.do(ctx, http.MethodPost, "/v1/cron", idempotencyKey, req, response)
}

func (c *Client) PauseCron(ctx context.Context, id string, response any) error {
	return c.do(ctx, http.MethodPost, cronPath(id)+"/pause", "", nil, response)
}

func (c *Client) ResumeCron(ctx context.Context, id string, response any) error {
	return c.do(ctx, http.MethodPost, cronPath(id)+"/resume", "", nil, response)
}

func (c *Client) DeleteCron(ctx context.Context, id string) error {
	return c.do(ctx, http.MethodDelete, cronPath(id), "", nil, nil)
}

func (c *Client) RunCron(ctx context.Context, id string, req CronRunRequest, idempotencyKey string, response any) error {
	return c.do(ctx, http.MethodPost, cronPath(id)+"/run", idempotencyKey, req, response)
}

func cronPath(id string) string { return "/v1/cron/" + url.PathEscape(id) }

func (c *Client) ListCredentials(ctx context.Context) ([]CredentialMetadata, error) {
	var result struct {
		Credentials []CredentialMetadata `json:"credentials"`
	}
	err := c.do(ctx, http.MethodGet, "/v1/cred", "", nil, &result)
	return result.Credentials, err
}

func (c *Client) SetCredential(ctx context.Context, req CredentialRequest) (CredentialMetadata, error) {
	var meta CredentialMetadata
	err := c.do(ctx, http.MethodPost, "/v1/cred", "", req, &meta)
	return meta, err
}

func (c *Client) DeleteCredential(ctx context.Context, name string) error {
	return c.do(ctx, http.MethodDelete, "/v1/cred/"+url.PathEscape(name), "", nil, nil)
}

func (c *Client) do(ctx context.Context, method, path, key string, request, response any) error {
	var body io.Reader
	if request != nil {
		encoded, err := json.Marshal(request)
		if err != nil {
			return err
		}
		body = bytes.NewReader(encoded)
	}
	req, err := http.NewRequestWithContext(ctx, method, "http://unix"+path, body)
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json; charset=utf-8")
	}
	req.Header.Set("Accept", "application/json")
	if key != "" {
		req.Header.Set("Idempotency-Key", key)
	}
	res, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		var envelope errorEnvelope
		if err := json.NewDecoder(res.Body).Decode(&envelope); err != nil || envelope.Error == nil {
			return fmt.Errorf("control request failed with HTTP %d and an invalid error response", res.StatusCode)
		}
		envelope.Error.Status = res.StatusCode
		return envelope.Error
	}
	if response == nil {
		_, err := io.Copy(io.Discard, res.Body)
		return err
	}
	decoder := json.NewDecoder(res.Body)
	decoder.UseNumber()
	return decoder.Decode(response)
}
