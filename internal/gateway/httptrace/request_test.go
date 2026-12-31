package httptrace_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/routerarchitects/mango-mdu-service/internal/gateway/httptrace"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestDo(t *testing.T) {
	const (
		requestURL   = "https://trace.internal/private-path?key=secret-query"
		requestBody  = "secret-request-body"
		responseBody = "secret-response-body"
		authToken    = "secret-auth-token"
		password     = "secret-password"
		apiKey       = "secret-api-key"
		cookie       = "secret-cookie"
		requestID    = "request-123"
		correlation  = "correlation-456"
	)
	transportErr := errors.New("raw transport error with secret connection details")
	tests := []struct {
		name         string
		level        slog.Level
		status       int
		transportErr error
	}{
		{name: "success", level: slog.LevelDebug, status: http.StatusOK},
		{name: "unauthorized", level: slog.LevelDebug, status: http.StatusUnauthorized},
		{name: "forbidden", level: slog.LevelDebug, status: http.StatusForbidden},
		{name: "server error", level: slog.LevelDebug, status: http.StatusInternalServerError},
		{name: "transport failure", level: slog.LevelDebug, transportErr: transportErr},
		{name: "debug disabled", level: slog.LevelInfo, status: http.StatusOK},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, requestURL, strings.NewReader(requestBody))
			if err != nil {
				t.Fatal(err)
			}
			req.URL.User = url.UserPassword("trace-user", password)
			req.Header.Set("Authorization", "Bearer "+authToken)
			req.Header.Set("X-API-Key", apiKey)
			req.Header.Set("Cookie", "session="+cookie)
			req.Header.Set("X-Request-Id", requestID)
			req.Header.Set("X-Correlation-Id", correlation)

			var wantResp *http.Response
			if tt.transportErr == nil {
				wantResp = &http.Response{
					StatusCode: tt.status,
					Header:     http.Header{"Set-Cookie": {"session=" + cookie}},
					Body:       io.NopCloser(strings.NewReader(responseBody)),
				}
			}

			calls := 0
			client := &http.Client{Transport: roundTripFunc(func(gotReq *http.Request) (*http.Response, error) {
				calls++
				if gotReq != req {
					t.Fatal("transport did not receive the original request")
				}
				body, err := io.ReadAll(gotReq.Body)
				gotReq.Body.Close()
				if err != nil || string(body) != requestBody {
					t.Fatalf("transport received body %q with error %v", body, err)
				}
				return wantResp, tt.transportErr
			})}
			var logs bytes.Buffer
			logger := slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: tt.level}))

			resp, err := httptrace.Do(client, logger, req, "TestOperation")
			if calls != 1 {
				t.Fatalf("transport calls = %d, want 1", calls)
			}
			if resp != wantResp {
				t.Fatalf("response = %p, want original response %p", resp, wantResp)
			}
			if tt.transportErr != nil {
				// http.Client.Do wraps transport failures in *url.Error.
				var urlErr *url.Error
				if !errors.As(err, &urlErr) || urlErr.Err != tt.transportErr {
					t.Fatalf("error = %v, want original transport error wrapped by http.Client", err)
				}
			} else {
				if err != nil {
					t.Fatal(err)
				}
				defer resp.Body.Close()
				body, readErr := io.ReadAll(resp.Body)
				if resp.StatusCode != tt.status || readErr != nil || string(body) != responseBody {
					t.Fatalf("response status = %d, body = %q, read error = %v", resp.StatusCode, body, readErr)
				}
			}

			if tt.level != slog.LevelDebug {
				if logs.Len() != 0 {
					t.Fatalf("trace logged with debug disabled: %s", &logs)
				}
				return
			}

			output := logs.String()
			for _, sensitive := range []string{
				"trace.internal", "/private-path", "secret-query", requestBody, responseBody,
				authToken, password, apiKey, cookie, transportErr.Error(),
			} {
				if strings.Contains(output, sensitive) {
					t.Fatalf("trace contains sensitive value %q", sensitive)
				}
			}
			var fields map[string]any
			if err := json.Unmarshal(logs.Bytes(), &fields); err != nil {
				t.Fatalf("expected one JSON trace record: %v", err)
			}
			wantFields := map[string]any{
				"level":           "DEBUG",
				"msg":             "downstream request completed",
				"operation":       "TestOperation",
				"method":          http.MethodPost,
				"status":          float64(tt.status),
				"transport_error": tt.transportErr != nil,
				"request_id":      requestID,
				"correlation_id":  correlation,
			}
			for key, want := range wantFields {
				if got := fields[key]; got != want {
					t.Errorf("trace field %q = %v, want %v", key, got, want)
				}
			}
			if latency, ok := fields["latency_ms"].(float64); !ok || latency < 0 {
				t.Errorf("invalid trace latency: %v", fields["latency_ms"])
			}
		})
	}
}
