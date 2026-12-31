package httptrace

import (
	"log/slog"
	"net/http"
	"time"
)

// Do logs the exchange through receipt of response headers. The operation is
// a code-defined label so URLs, credentials, and payloads stay out of the log.
func Do(client *http.Client, logger *slog.Logger, req *http.Request, operation string) (*http.Response, error) {
	ctx := req.Context()
	if !logger.Enabled(ctx, slog.LevelDebug) {
		return client.Do(req)
	}

	started := time.Now()
	resp, err := client.Do(req)
	status := 0
	if resp != nil {
		status = resp.StatusCode
	}
	logger.DebugContext(ctx, "downstream request completed",
		"operation", operation, "method", req.Method, "status", status,
		"latency_ms", time.Since(started).Milliseconds(), "transport_error", err != nil,
		"request_id", req.Header.Get("X-Request-Id"), "correlation_id", req.Header.Get("X-Correlation-Id"))
	return resp, err
}
