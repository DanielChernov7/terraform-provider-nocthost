// Package client is a small HTTP client for the NoctHost API
// (https://nocthost.com/docs/api).
package client

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// DefaultEndpoint is the production API base URL, pinned to API version 1.
const DefaultEndpoint = "https://api.nocthost.com/v1"

// apiVersionPath is appended to an endpoint given without a path.
const apiVersionPath = "/v1"

// DefaultRetryWait is the base backoff between retries. It doubles per
// attempt up to MaxRetryWait unless the server sends Retry-After. Tests lower it.
var DefaultRetryWait = 500 * time.Millisecond

const (
	// maxRetryWait caps the exponential backoff.
	maxRetryWait = 8 * time.Second
	// maxRetryAfter caps a server-sent Retry-After.
	maxRetryAfter = 60 * time.Second
)

// Client talks to the NoctHost API.
type Client struct {
	Endpoint  string
	Token     string
	UserAgent string
	// ClientTag is sent as X-NoctHost-Client (for example terraform/0.1.2).
	ClientTag string
	HTTP      *http.Client

	// MaxRetries is how many times a retryable response or network error is
	// retried. Which ones are retryable depends on the method, see do.
	MaxRetries int
	// RetryWait is the base backoff between retries.
	RetryWait time.Duration
}

// NormalizeEndpoint turns a user supplied base URL into the one requests are
// built on. Empty means DefaultEndpoint. A URL without a path (for example
// https://api.nocthost.com) gets /v1 appended; a URL that already has a path
// (https://api.nocthost.com/v1, or a proxy such as https://proxy.example/nocthost)
// is used as is, without the trailing slash.
func NormalizeEndpoint(endpoint string) string {
	endpoint = strings.TrimSpace(endpoint)
	if endpoint == "" {
		return DefaultEndpoint
	}
	endpoint = strings.TrimRight(endpoint, "/")
	u, err := url.Parse(endpoint)
	if err != nil || u.Host == "" {
		return endpoint
	}
	if u.Path == "" {
		return endpoint + apiVersionPath
	}
	return endpoint
}

// New returns a client with sensible defaults. version is the provider
// version (set by goreleaser); empty means "dev". It is sent in User-Agent
// and X-NoctHost-Client.
func New(endpoint, token, version string) *Client {
	if version == "" {
		version = "dev"
	}
	return &Client{
		Endpoint:   NormalizeEndpoint(endpoint),
		Token:      token,
		UserAgent:  "terraform-provider-nocthost/" + version,
		ClientTag:  "terraform/" + version,
		HTTP:       &http.Client{Timeout: 60 * time.Second},
		MaxRetries: 5,
		RetryWait:  DefaultRetryWait,
	}
}

// ErrNoToken is returned when an authenticated endpoint is called without a token.
var ErrNoToken = errors.New("no API token configured: set `token` in the provider block or the NOCTHOST_TOKEN environment variable (create a key in the NoctHost dashboard under Profile, API keys)")

// API error codes this client looks at. The full list is in the API docs.
const (
	CodeInProgress          = "in_progress"
	CodeIdempotencyMismatch = "idempotency_mismatch"
)

// APIError is a non-2xx response from the API.
type APIError struct {
	StatusCode int
	// Code is the machine-readable API code (for example in_progress), when the body has one.
	Code    string
	Message string
	Details json.RawMessage
	// RequestID is the x-request-id response header, when present.
	RequestID string
	// RetryAfter is the parsed Retry-After header (0 when absent).
	RetryAfter time.Duration
	// Body is the raw response body (capped).
	Body []byte
}

func (e *APIError) Error() string {
	msg := e.Message
	if msg == "" {
		msg = http.StatusText(e.StatusCode)
	}
	out := fmt.Sprintf("NoctHost API error (HTTP %d): %s", e.StatusCode, msg)
	if len(e.Details) > 0 && string(e.Details) != "null" {
		out += ": " + string(e.Details)
	}
	var extra []string
	if e.Code != "" {
		extra = append(extra, "code "+e.Code)
	}
	if e.RequestID != "" {
		extra = append(extra, "request id "+e.RequestID)
	}
	if len(extra) > 0 {
		out += " (" + strings.Join(extra, ", ") + ")"
	}
	return out
}

// IsNotFound reports whether err is an HTTP 404 from the API.
func IsNotFound(err error) bool {
	return statusOf(err) == http.StatusNotFound
}

// IsConflict reports whether err is an HTTP 409 from the API.
func IsConflict(err error) bool {
	return statusOf(err) == http.StatusConflict
}

// IsTransient reports whether err is worth retrying later: a network error or
// timeout, a 5xx or a 429. 4xx answers (404, 401, 403, 422...) are not.
func IsTransient(err error) bool {
	if err == nil || errors.Is(err, ErrNoToken) {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		return apiErr.StatusCode >= 500 || apiErr.StatusCode == http.StatusTooManyRequests
	}
	// Anything else came from the transport (connection refused, reset, timeout)
	// or from decoding a truncated body.
	return true
}

func statusOf(err error) int {
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		return apiErr.StatusCode
	}
	return 0
}

// NewIdempotencyKey returns a random UUID v4 for the Idempotency-Key header.
func NewIdempotencyKey() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		// crypto/rand does not fail on supported platforms; fall back to time.
		return fmt.Sprintf("tf-%d", time.Now().UnixNano())
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// request is one logical API call.
type request struct {
	method string
	path   string
	auth   bool
	body   any
	out    any
	// idempotencyKey, when set, is sent as Idempotency-Key on every attempt
	// and makes a POST safe to retry.
	idempotencyKey string
}

func (c *Client) do(ctx context.Context, method, path string, auth bool, body, out any) error {
	return c.send(ctx, request{method: method, path: path, auth: auth, body: body, out: out})
}

// retryable decides whether an attempt is retried.
//
//   - GET and DELETE: network errors, 429 and 5xx. A repeated DELETE is safe:
//     the API answers 409 "Already being destroyed", which callers treat as success.
//   - POST with an Idempotency-Key: network errors, 429, 5xx and 409 in_progress.
//     The API replays the first response for the same key, so nothing is bought twice.
//   - Anything else (POST without a key, PATCH): only 429, which the API sends
//     before doing any work.
//
// 422 idempotency_mismatch is never retried.
func retryable(r request, status int, code string, netErr bool) bool {
	safe := r.method == http.MethodGet || r.method == http.MethodHead || r.method == http.MethodDelete
	keyed := r.method == http.MethodPost && r.idempotencyKey != ""
	if code == CodeIdempotencyMismatch {
		return false
	}
	if netErr {
		return safe || keyed
	}
	if status == http.StatusTooManyRequests {
		return true
	}
	if safe || keyed {
		switch status {
		case http.StatusInternalServerError, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
			return true
		}
	}
	if keyed && status == http.StatusConflict && code == CodeInProgress {
		return true
	}
	return false
}

func (c *Client) send(ctx context.Context, r request) error {
	if r.auth && c.Token == "" {
		return ErrNoToken
	}

	var payload []byte
	if r.body != nil {
		var err error
		payload, err = json.Marshal(r.body)
		if err != nil {
			return fmt.Errorf("encoding request: %w", err)
		}
	}

	wait := c.RetryWait
	if wait <= 0 {
		wait = DefaultRetryWait
	}
	backoff := func() time.Duration {
		d := wait
		wait *= 2
		if wait > maxRetryWait {
			wait = maxRetryWait
		}
		return d
	}

	for attempt := 0; ; attempt++ {
		var reader io.Reader
		if payload != nil {
			reader = bytes.NewReader(payload)
		}
		req, err := http.NewRequestWithContext(ctx, r.method, c.Endpoint+r.path, reader)
		if err != nil {
			return err
		}
		req.Header.Set("Accept", "application/json")
		if payload != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		if c.UserAgent != "" {
			req.Header.Set("User-Agent", c.UserAgent)
		}
		if c.ClientTag != "" {
			req.Header.Set("X-NoctHost-Client", c.ClientTag)
		}
		if r.idempotencyKey != "" {
			req.Header.Set("Idempotency-Key", r.idempotencyKey)
		}
		if r.auth {
			req.Header.Set("Authorization", "Bearer "+c.Token)
		}

		resp, err := c.HTTP.Do(req)
		if err != nil {
			if ctx.Err() == nil && attempt < c.MaxRetries && retryable(r, 0, "", true) {
				if sleepErr := sleep(ctx, backoff()); sleepErr != nil {
					return sleepErr
				}
				continue
			}
			return err
		}
		data, readErr := io.ReadAll(io.LimitReader(resp.Body, 10<<20))
		resp.Body.Close()
		if readErr != nil {
			if ctx.Err() == nil && attempt < c.MaxRetries && retryable(r, 0, "", true) {
				if sleepErr := sleep(ctx, backoff()); sleepErr != nil {
					return sleepErr
				}
				continue
			}
			return readErr
		}

		if resp.StatusCode >= 200 && resp.StatusCode <= 299 {
			if r.out != nil && len(data) > 0 {
				if err := json.Unmarshal(data, r.out); err != nil {
					return fmt.Errorf("decoding response from %s %s: %w", r.method, r.path, err)
				}
			}
			return nil
		}

		apiErr := parseAPIError(resp, data)
		if attempt < c.MaxRetries && retryable(r, resp.StatusCode, apiErr.Code, false) {
			d := backoff()
			if apiErr.RetryAfter > 0 {
				d = apiErr.RetryAfter
			}
			if sleepErr := sleep(ctx, d); sleepErr != nil {
				return sleepErr
			}
			continue
		}
		return apiErr
	}
}

// parseAPIError understands every error shape the API sends: {error},
// {error, details}, {error, code, details?} and the Fastify default
// {statusCode, error, message} where message is the human text.
func parseAPIError(resp *http.Response, data []byte) *APIError {
	apiErr := &APIError{
		StatusCode: resp.StatusCode,
		RequestID:  resp.Header.Get("X-Request-Id"),
		RetryAfter: retryAfter(resp.Header.Get("Retry-After")),
	}
	if len(data) > 4096 {
		apiErr.Body = append([]byte(nil), data[:4096]...)
	} else {
		apiErr.Body = append([]byte(nil), data...)
	}
	var e struct {
		Error      json.RawMessage `json:"error"`
		Message    string          `json:"message"`
		Code       string          `json:"code"`
		StatusCode *int            `json:"statusCode"`
		Details    json.RawMessage `json:"details"`
	}
	if json.Unmarshal(data, &e) != nil {
		if len(data) > 0 && len(data) < 500 {
			apiErr.Message = strings.TrimSpace(string(data))
		}
		return apiErr
	}
	var errText string
	if len(e.Error) > 0 {
		if json.Unmarshal(e.Error, &errText) != nil {
			errText = string(e.Error)
		}
	}
	apiErr.Code = e.Code
	apiErr.Details = e.Details
	switch {
	case e.Code != "" && errText != "":
		apiErr.Message = errText
	case e.StatusCode != nil && e.Message != "":
		apiErr.Message = e.Message
	case errText != "":
		apiErr.Message = errText
	default:
		apiErr.Message = e.Message
	}
	return apiErr
}

func retryAfter(v string) time.Duration {
	v = strings.TrimSpace(v)
	if v == "" {
		return 0
	}
	var d time.Duration
	if s, err := strconv.Atoi(v); err == nil && s >= 0 {
		d = time.Duration(s) * time.Second
	} else if t, err := http.ParseTime(v); err == nil {
		d = time.Until(t)
	}
	if d < 0 {
		return 0
	}
	if d > maxRetryAfter {
		return maxRetryAfter
	}
	return d
}

func sleep(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// Server is a server as returned by the API.
type Server struct {
	ID            string            `json:"id"`
	Label         string            `json:"label"`
	Status        string            `json:"status"`
	Provider      string            `json:"provider"`
	Region        string            `json:"region"`
	Plan          string            `json:"plan"`
	Image         string            `json:"image"`
	AppSlug       *string           `json:"appSlug"`
	App           *ServerApp        `json:"app"`
	IPv4          *string           `json:"ipv4"`
	IPv6          *string           `json:"ipv6"`
	NAT           *NAT              `json:"nat"`
	HourlyPrice   string            `json:"hourlyPrice"`
	AccessType    string            `json:"accessType"`
	FailureReason *string           `json:"failureReason"`
	Tags          []string          `json:"tags"`
	Metadata      map[string]string `json:"metadata"`
	TrafficCap    *TrafficCap       `json:"trafficCap"`
	CreatedAt     string            `json:"createdAt"`
}

// ServerApp is the ready-made app installed on a server (the part this client uses).
type ServerApp struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Status string `json:"status"`
}

// NAT is how a NoctHost Cloud server without its own public IPv4 is reached:
// ssh -p <SSHPort> root@<IPv4>, with ports PortStart..PortStart+PortCount-1
// forwarded to it.
type NAT struct {
	IPv4      string `json:"ipv4"`
	Host      string `json:"host"`
	SSHPort   int64  `json:"sshPort"`
	PortStart int64  `json:"portStart"`
	PortCount int64  `json:"portCount"`
}

// Address returns the NAT IPv4 (some API paths call it host).
func (n *NAT) Address() string {
	if n.IPv4 != "" {
		return n.IPv4
	}
	return n.Host
}

// TrafficCap is the monthly outbound traffic limit of a server.
type TrafficCap struct {
	GB      int64  `json:"gb"`
	Action  string `json:"action"`
	Reached bool   `json:"reached"`
}

// Server statuses.
const (
	StatusProvisioning = "PROVISIONING"
	StatusActive       = "ACTIVE"
	StatusStopped      = "STOPPED"
	StatusSuspended    = "SUSPENDED"
	StatusArchived     = "ARCHIVED"
	StatusDestroying   = "DESTROYING"
	StatusDestroyed    = "DESTROYED"
	StatusError        = "ERROR"
)

// ProviderNoctHost is the provider id of NoctHost Cloud, the only backend
// where public IPv4 can be switched on and off.
const ProviderNoctHost = "nocthost"

// CreateServerRequest is the body of POST /servers.
type CreateServerRequest struct {
	Label            string            `json:"label"`
	PlanID           string            `json:"planId"`
	RegionID         string            `json:"regionId"`
	ProviderID       string            `json:"providerId,omitempty"`
	OSID             *int64            `json:"osId,omitempty"`
	AppSlug          string            `json:"appSlug,omitempty"`
	App              string            `json:"app,omitempty"`
	Password         string            `json:"password,omitempty"`
	SSHKey           string            `json:"sshKey,omitempty"`
	SSHPasswordLogin *bool             `json:"sshPasswordLogin,omitempty"`
	PublicIPv4       *bool             `json:"publicIpv4,omitempty"`
	TrafficCapGB     *int64            `json:"trafficCapGb,omitempty"`
	TrafficCapAction string            `json:"trafficCapAction,omitempty"`
	Tags             []string          `json:"tags,omitempty"`
	Metadata         map[string]string `json:"metadata,omitempty"`
}

type serverEnvelope struct {
	Server *Server `json:"server"`
}

// CreateServer deploys one server. The API answers 202 with the server in
// PROVISIONING state; poll GetServer until it is ACTIVE.
//
// idempotencyKey is sent as Idempotency-Key on every attempt; empty generates
// one. With it the request is retried on network errors, 5xx, 429 and 409
// in_progress: the API returns the first server for a repeated key instead of
// deploying a second one.
func (c *Client) CreateServer(ctx context.Context, in CreateServerRequest, idempotencyKey string) (*Server, error) {
	if idempotencyKey == "" {
		idempotencyKey = NewIdempotencyKey()
	}
	var out serverEnvelope
	err := c.send(ctx, request{
		method: http.MethodPost, path: "/servers", auth: true, body: in, out: &out,
		idempotencyKey: idempotencyKey,
	})
	if err != nil {
		return nil, err
	}
	if out.Server == nil || out.Server.ID == "" {
		return nil, errors.New("NoctHost API returned no server in the create response")
	}
	return out.Server, nil
}

// GetServer returns one server.
func (c *Client) GetServer(ctx context.Context, id string) (*Server, error) {
	var out serverEnvelope
	if err := c.do(ctx, http.MethodGet, "/servers/"+url.PathEscape(id), true, nil, &out); err != nil {
		return nil, err
	}
	if out.Server == nil {
		return nil, &APIError{StatusCode: http.StatusNotFound, Message: "Server not found"}
	}
	return out.Server, nil
}

// ListServersFilter narrows GET /servers. Zero values are not sent.
type ListServersFilter struct {
	Tag string
}

// ListServers returns all non-destroyed servers, optionally filtered.
func (c *Client) ListServers(ctx context.Context, f ...ListServersFilter) ([]Server, error) {
	path := "/servers"
	if len(f) > 0 && f[0].Tag != "" {
		path += "?" + url.Values{"tag": {f[0].Tag}}.Encode()
	}
	var out struct {
		Servers []Server `json:"servers"`
	}
	if err := c.do(ctx, http.MethodGet, path, true, nil, &out); err != nil {
		return nil, err
	}
	return out.Servers, nil
}

// UpdateServerRequest is the body of PATCH /servers/:id. Only fields that are
// set are sent. Metadata, TrafficCapGB use Clear* to send an explicit null.
type UpdateServerRequest struct {
	Label            *string
	Tags             *[]string
	Metadata         map[string]string
	ClearMetadata    bool
	TrafficCapGB     *int64
	ClearTrafficCap  bool
	TrafficCapAction *string
}

func (u UpdateServerRequest) body() map[string]any {
	b := map[string]any{}
	if u.Label != nil {
		b["label"] = *u.Label
	}
	if u.Tags != nil {
		tags := *u.Tags
		if tags == nil {
			tags = []string{}
		}
		b["tags"] = tags
	}
	if u.ClearMetadata {
		b["metadata"] = nil
	} else if u.Metadata != nil {
		b["metadata"] = u.Metadata
	}
	if u.ClearTrafficCap {
		b["trafficCapGb"] = nil
	} else if u.TrafficCapGB != nil {
		b["trafficCapGb"] = *u.TrafficCapGB
		if u.TrafficCapAction != nil {
			b["trafficCapAction"] = *u.TrafficCapAction
		}
	}
	return b
}

// Empty reports whether the update would send nothing.
func (u UpdateServerRequest) Empty() bool { return len(u.body()) == 0 }

// UpdateServer changes label, tags, metadata or the traffic limit in place.
func (c *Client) UpdateServer(ctx context.Context, id string, u UpdateServerRequest) (*Server, error) {
	var out serverEnvelope
	if err := c.do(ctx, http.MethodPatch, "/servers/"+url.PathEscape(id), true, u.body(), &out); err != nil {
		return nil, err
	}
	if out.Server == nil {
		return c.GetServer(ctx, id)
	}
	return out.Server, nil
}

// RenameServer changes the server label.
func (c *Client) RenameServer(ctx context.Context, id, label string) (*Server, error) {
	return c.UpdateServer(ctx, id, UpdateServerRequest{Label: &label})
}

// AttachPublicIPv4 gives a NoctHost Cloud server its own public IPv4
// (POST /servers/:id/public-ipv4). The hourly price goes up.
func (c *Client) AttachPublicIPv4(ctx context.Context, id string) error {
	return c.do(ctx, http.MethodPost, "/servers/"+url.PathEscape(id)+"/public-ipv4", true, map[string]bool{"keepPorts": false}, nil)
}

// DetachPublicIPv4 moves a NoctHost Cloud server back to IPv6 plus NAT ports
// (DELETE /servers/:id/public-ipv4).
func (c *Client) DetachPublicIPv4(ctx context.Context, id string) error {
	return c.do(ctx, http.MethodDelete, "/servers/"+url.PathEscape(id)+"/public-ipv4", true, nil, nil)
}

// DeleteServer starts destroying a server. Billing stops the same hour.
func (c *Client) DeleteServer(ctx context.Context, id string) error {
	return c.do(ctx, http.MethodDelete, "/servers/"+url.PathEscape(id), true, nil, nil)
}

// Provider is one cloud backend from GET /servers/providers.
type Provider struct {
	ID        string `json:"id"`
	Label     string `json:"label"`
	Available bool   `json:"available"`
}

// ProvidersResponse is the part of GET /servers/providers this client uses.
type ProvidersResponse struct {
	Providers []Provider                   `json:"providers"`
	Outages   map[string]map[string]string `json:"outages"`
}

// GetProviders returns which backends take deploys now and which regions are
// temporarily out of capacity.
func (c *Client) GetProviders(ctx context.Context) (*ProvidersResponse, error) {
	var out ProvidersResponse
	if err := c.do(ctx, http.MethodGet, "/servers/providers", true, nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// Billing is GET /billing.
type Billing struct {
	Balance     string `json:"balance"`
	HourlySpend string `json:"hourlySpend"`
}

// GetBilling returns the prepaid balance and current hourly spend.
func (c *Client) GetBilling(ctx context.Context) (*Billing, error) {
	var out Billing
	if err := c.do(ctx, http.MethodGet, "/billing", true, nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// DeployableOffer is one cloud and category in a city.
type DeployableOffer struct {
	CloudID        string  `json:"cloud_id"`
	Cloud          string  `json:"cloud"`
	Category       string  `json:"category"`
	CategoryName   string  `json:"category_name"`
	Sizes          int64   `json:"sizes"`
	FromHourlyUSD  float64 `json:"from_hourly_usd"`
	FromMonthlyUSD float64 `json:"from_monthly_usd"`
}

// DeployableLocation is one city with what can be deployed there.
type DeployableLocation struct {
	RegionID  string            `json:"region_id"`
	City      string            `json:"city"`
	Continent string            `json:"continent"`
	Offers    []DeployableOffer `json:"offers"`
}

// DeployableCloud is one cloud backend in the public catalog.
type DeployableCloud struct {
	ID             string   `json:"id"`
	Name           string   `json:"name"`
	Cities         int64    `json:"cities"`
	Sizes          int64    `json:"sizes"`
	Categories     []string `json:"categories"`
	FromHourlyUSD  float64  `json:"from_hourly_usd"`
	FromMonthlyUSD float64  `json:"from_monthly_usd"`
}

// Deployable is the public GET /public/v1/deployable document.
type Deployable struct {
	GeneratedAt string               `json:"generated_at"`
	Clouds      []DeployableCloud    `json:"clouds"`
	Locations   []DeployableLocation `json:"locations"`
}

// GetDeployable returns what can be deployed right now. No token needed.
func (c *Client) GetDeployable(ctx context.Context) (*Deployable, error) {
	var out Deployable
	if err := c.do(ctx, http.MethodGet, "/public/v1/deployable", false, nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// GPURegion is a region where a GPU size is sold, with its price there.
type GPURegion struct {
	ID               string  `json:"id"`
	City             string  `json:"city"`
	Continent        string  `json:"continent"`
	PricePerHourUSD  float64 `json:"price_per_hour_usd"`
	PricePerMonthUSD float64 `json:"price_per_month_usd"`
}

// GPUOffer is one GPU size from GET /public/v1/gpus.
type GPUOffer struct {
	ID               string      `json:"id"`
	Cloud            string      `json:"cloud"`
	GPUModel         string      `json:"gpu_model"`
	GPUCount         *int64      `json:"gpu_count"`
	Fractional       bool        `json:"fractional"`
	VRAMGBPerGPU     *float64    `json:"vram_gb_per_gpu"`
	VRAMGBTotal      float64     `json:"vram_gb_total"`
	VCPU             int64       `json:"vcpu"`
	RAMGB            float64     `json:"ram_gb"`
	DiskGB           float64     `json:"disk_gb"`
	PricePerHourUSD  float64     `json:"price_per_hour_usd"`
	PricePerMonthUSD float64     `json:"price_per_month_usd"`
	Regions          []GPURegion `json:"regions"`
}

// GPUFilter narrows GET /public/v1/gpus. Zero values are not sent.
type GPUFilter struct {
	GPUModel     string
	MinVRAMGB    float64
	Continent    string
	MaxHourlyUSD float64
	Cloud        string
}

// GetGPUs returns GPU sizes and hourly prices. No token needed.
func (c *Client) GetGPUs(ctx context.Context, f GPUFilter) ([]GPUOffer, error) {
	q := url.Values{}
	if f.GPUModel != "" {
		q.Set("gpu_model", f.GPUModel)
	}
	if f.MinVRAMGB > 0 {
		q.Set("min_vram_gb", strconv.FormatFloat(f.MinVRAMGB, 'f', -1, 64))
	}
	if f.Continent != "" {
		q.Set("continent", f.Continent)
	}
	if f.MaxHourlyUSD > 0 {
		q.Set("max_hourly_usd", strconv.FormatFloat(f.MaxHourlyUSD, 'f', -1, 64))
	}
	if f.Cloud != "" {
		q.Set("cloud", f.Cloud)
	}
	path := "/public/v1/gpus"
	if len(q) > 0 {
		path += "?" + q.Encode()
	}
	var out struct {
		Offers []GPUOffer `json:"offers"`
	}
	if err := c.do(ctx, http.MethodGet, path, false, nil, &out); err != nil {
		return nil, err
	}
	return out.Offers, nil
}
