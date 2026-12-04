package client

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func testClient(url, token string) *Client {
	c := New(url, token, "test")
	c.RetryWait = time.Millisecond
	return c
}

func TestRetriesOn429(t *testing.T) {
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if atomic.AddInt32(&calls, 1) < 3 {
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		_, _ = w.Write([]byte(`{"balance":"1.50","hourlySpend":"0"}`))
	}))
	defer srv.Close()

	b, err := testClient(srv.URL, "nh_x").GetBilling(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if b.Balance != "1.50" || calls != 3 {
		t.Fatalf("balance=%s calls=%d", b.Balance, calls)
	}
}

func TestCreateRetriedWithSameIdempotencyKey(t *testing.T) {
	var calls int32
	var keys []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		keys = append(keys, r.Header.Get("Idempotency-Key"))
		switch atomic.AddInt32(&calls, 1) {
		case 1:
			w.WriteHeader(http.StatusBadGateway)
		case 2:
			w.WriteHeader(http.StatusConflict)
			_, _ = w.Write([]byte(`{"error":"Request in progress","code":"in_progress"}`))
		default:
			w.WriteHeader(http.StatusAccepted)
			_, _ = w.Write([]byte(`{"server":{"id":"s1","status":"PROVISIONING"}}`))
		}
	}))
	defer srv.Close()

	s, err := testClient(srv.URL, "nh_x").CreateServer(context.Background(), CreateServerRequest{Label: "a", PlanID: "p", RegionID: "r"}, "")
	if err != nil {
		t.Fatal(err)
	}
	if s.ID != "s1" || calls != 3 {
		t.Fatalf("id=%s calls=%d", s.ID, calls)
	}
	if keys[0] == "" || keys[0] != keys[1] || keys[1] != keys[2] {
		t.Fatalf("every retry must reuse one Idempotency-Key, got %q", keys)
	}
	if len(keys[0]) != 36 {
		t.Fatalf("expected a UUID key, got %q", keys[0])
	}
}

func TestCreateUsesGivenKeyAndStopsOnMismatch(t *testing.T) {
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		if r.Header.Get("Idempotency-Key") != "my-key-1" {
			t.Errorf("key = %q", r.Header.Get("Idempotency-Key"))
		}
		w.WriteHeader(http.StatusUnprocessableEntity)
		_, _ = w.Write([]byte(`{"error":"Idempotency-Key reused with a different body","code":"idempotency_mismatch"}`))
	}))
	defer srv.Close()

	_, err := testClient(srv.URL, "nh_x").CreateServer(context.Background(), CreateServerRequest{Label: "a", PlanID: "p", RegionID: "r"}, "my-key-1")
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.Code != CodeIdempotencyMismatch || apiErr.StatusCode != 422 {
		t.Fatalf("got %v", err)
	}
	if calls != 1 {
		t.Fatalf("422 idempotency_mismatch must not be retried, got %d calls", calls)
	}
}

func TestPostWithoutKeyNotRetriedOnGatewayError(t *testing.T) {
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		if r.Header.Get("Idempotency-Key") != "" {
			t.Error("unexpected Idempotency-Key")
		}
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer srv.Close()

	if err := testClient(srv.URL, "nh_x").AttachPublicIPv4(context.Background(), "s1"); err == nil {
		t.Fatal("expected error")
	}
	if calls != 1 {
		t.Fatalf("a POST without Idempotency-Key must not be retried after a 5xx, got %d calls", calls)
	}
}

func TestHeadersAndVersionedPath(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/billing" {
			t.Errorf("path = %s", r.URL.Path)
		}
		if got := r.Header.Get("X-NoctHost-Client"); got != "terraform/0.1.2" {
			t.Errorf("X-NoctHost-Client = %q", got)
		}
		if got := r.Header.Get("User-Agent"); got != "terraform-provider-nocthost/0.1.2" {
			t.Errorf("User-Agent = %q", got)
		}
		_, _ = w.Write([]byte(`{"balance":"1","hourlySpend":"0"}`))
	}))
	defer srv.Close()

	if _, err := New(srv.URL, "nh_x", "0.1.2").GetBilling(context.Background()); err != nil {
		t.Fatal(err)
	}
	if c := New("", "", ""); c.ClientTag != "terraform/dev" || c.Endpoint != DefaultEndpoint {
		t.Fatalf("defaults: %+v", c)
	}
}

func TestNormalizeEndpoint(t *testing.T) {
	cases := map[string]string{
		"":                             "https://api.nocthost.com/v1",
		"https://api.nocthost.com":     "https://api.nocthost.com/v1",
		"https://api.nocthost.com/":    "https://api.nocthost.com/v1",
		"https://api.nocthost.com/v1":  "https://api.nocthost.com/v1",
		"https://api.nocthost.com/v1/": "https://api.nocthost.com/v1",
		"https://proxy.example.com/nh": "https://proxy.example.com/nh",
		"http://127.0.0.1:8080":        "http://127.0.0.1:8080/v1",
	}
	for in, want := range cases {
		if got := NormalizeEndpoint(in); got != want {
			t.Errorf("NormalizeEndpoint(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestErrorShapes(t *testing.T) {
	cases := []struct {
		body, msg, code string
	}{
		{`{"error":"Server not found"}`, "Server not found", ""},
		{`{"error":"Validation failed","details":{"formErrors":[],"fieldErrors":{"label":["Required"]}}}`, "Validation failed", ""},
		{`{"statusCode":400,"error":"Bad Request","message":"body/label must be string"}`, "body/label must be string", ""},
		{`{"error":"Busy, retry","code":"busy"}`, "Busy, retry", "busy"},
	}
	for _, tc := range cases {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("X-Request-Id", "req-1")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(tc.body))
		}))
		_, err := testClient(srv.URL, "nh_x").UpdateServer(context.Background(), "s1", UpdateServerRequest{})
		srv.Close()
		var apiErr *APIError
		if !errors.As(err, &apiErr) {
			t.Fatalf("got %v", err)
		}
		if apiErr.Message != tc.msg || apiErr.Code != tc.code || apiErr.RequestID != "req-1" || len(apiErr.Body) == 0 {
			t.Errorf("body %s: got %+v", tc.body, apiErr)
		}
	}
}

func TestUpdateBody(t *testing.T) {
	gb := int64(100)
	act := "stop"
	tags := []string{}
	b := UpdateServerRequest{Tags: &tags, ClearMetadata: true, TrafficCapGB: &gb, TrafficCapAction: &act}.body()
	if _, ok := b["metadata"]; !ok || b["metadata"] != nil {
		t.Fatalf("metadata should be an explicit null: %v", b)
	}
	if b["trafficCapGb"] != int64(100) || b["trafficCapAction"] != "stop" {
		t.Fatalf("cap: %v", b)
	}
	if v, ok := b["tags"].([]string); !ok || v == nil || len(v) != 0 {
		t.Fatalf("tags should be an empty array: %v", b)
	}
	if _, ok := b["label"]; ok {
		t.Fatalf("label must not be sent: %v", b)
	}
	b = UpdateServerRequest{ClearTrafficCap: true}.body()
	if v, ok := b["trafficCapGb"]; !ok || v != nil {
		t.Fatalf("trafficCapGb should be null: %v", b)
	}
}

func TestGetRetriedOnGatewayError(t *testing.T) {
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if atomic.AddInt32(&calls, 1) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte(`{"servers":[]}`))
	}))
	defer srv.Close()

	if _, err := testClient(srv.URL, "nh_x").ListServers(context.Background()); err != nil {
		t.Fatal(err)
	}
	if calls != 2 {
		t.Fatalf("calls=%d", calls)
	}
}

func TestErrorParsing(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer nh_x" {
			t.Errorf("auth header = %q", r.Header.Get("Authorization"))
		}
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"error":"Server not found"}`))
	}))
	defer srv.Close()

	_, err := testClient(srv.URL, "nh_x").GetServer(context.Background(), "abc")
	if !IsNotFound(err) {
		t.Fatalf("expected not found, got %v", err)
	}
	if !strings.Contains(err.Error(), "Server not found") {
		t.Fatalf("message lost: %v", err)
	}
}

func TestNoTokenNoRequest(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("request sent without a token")
	}))
	defer srv.Close()

	_, err := testClient(srv.URL, "").ListServers(context.Background())
	if !errors.Is(err, ErrNoToken) {
		t.Fatalf("expected ErrNoToken, got %v", err)
	}
}

func TestPublicEndpointsNeedNoToken(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			t.Error("public endpoint got Authorization")
		}
		if r.URL.Path == "/v1/public/v1/gpus" {
			if r.URL.Query().Get("gpu_model") != "L40S" || r.URL.Query().Get("min_vram_gb") != "48" {
				t.Errorf("query = %s", r.URL.RawQuery)
			}
			_, _ = w.Write([]byte(`{"offers":[{"id":"l40s-90","cloud":"OVHcloud","gpu_model":"L40S","gpu_count":1,"vram_gb_total":48,"regions":[]}]}`))
			return
		}
		_, _ = w.Write([]byte(`{"generated_at":"x","locations":[{"region_id":"ams","city":"Amsterdam","continent":"Europe","offers":[]}]}`))
	}))
	defer srv.Close()

	c := testClient(srv.URL, "")
	d, err := c.GetDeployable(context.Background())
	if err != nil || len(d.Locations) != 1 {
		t.Fatalf("deployable: %v %+v", err, d)
	}
	g, err := c.GetGPUs(context.Background(), GPUFilter{GPUModel: "L40S", MinVRAMGB: 48})
	if err != nil || len(g) != 1 || *g[0].GPUCount != 1 {
		t.Fatalf("gpus: %v %+v", err, g)
	}
}

func TestRetryAfterHeader(t *testing.T) {
	if d := retryAfter("3"); d != 3*time.Second {
		t.Fatalf("got %v", d)
	}
	if d := retryAfter(""); d != 0 {
		t.Fatalf("got %v", d)
	}
	if d := retryAfter("3600"); d != maxRetryAfter {
		t.Fatalf("Retry-After must be capped, got %v", d)
	}
}
