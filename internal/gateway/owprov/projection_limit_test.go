package owprov

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/routerarchitects/mango-mdu-service/internal/models"
)

type projectionTestTransport func(*http.Request) (*http.Response, error)

func (f projectionTestTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestProjectionReadLimitSharedAcrossCallers(t *testing.T) {
	client := NewClient(Config{
		InstanceResolver: func() (string, string, error) { return "http://owprov.test", "test-key", nil },
	})
	if cap(client.projectionReads) != 16 {
		t.Fatalf("expected default limit of 16, got %d", cap(client.projectionReads))
	}

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	started := make(chan string, 17)
	release := make(chan struct{}, 16)
	client.httpClient.Transport = projectionTestTransport(func(req *http.Request) (*http.Response, error) {
		started <- req.URL.Path
		body := "{}"
		if req.URL.Path == "/api/v1/entity" {
			select {
			case <-release:
			case <-req.Context().Done():
				return nil, req.Context().Err()
			}
		} else {
			body = `{"count":0}`
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}, nil
	})

	done := make(chan error, 16)
	for range 16 {
		go func() {
			_, err := client.GetPropertyTree(ctx, "Bearer tree-token", "", "")
			done <- err
		}()
	}
	for range 16 {
		select {
		case path := <-started:
			if path != "/api/v1/entity" {
				t.Fatalf("unexpected request: %s", path)
			}
		case <-ctx.Done():
			t.Fatal("tree requests did not fill the limiter")
		}
	}

	waiting, stopWaiting := context.WithTimeout(ctx, 30*time.Millisecond)
	defer stopWaiting()
	if _, err := client.GetAuthorizedInventory(waiting, "Bearer inventory-token", "", ""); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected cancellation while queued, got %v", err)
	}
	select {
	case path := <-started:
		t.Fatalf("cancelled request reached the transport: %s", path)
	default:
	}

	for range 16 {
		release <- struct{}{}
	}
	for range 16 {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
	if _, err := client.GetAuthorizedInventory(ctx, "Bearer inventory-token", "", ""); err != nil {
		t.Fatalf("expected released capacity to allow inventory counts: %v", err)
	}
	for range 2 {
		if path := <-started; path != "/api/v1/inventory" {
			t.Fatalf("unexpected request: %s", path)
		}
	}
}

func TestProjectionPageFailureStopsRemainingPages(t *testing.T) {
	client := NewClient(Config{
		InstanceResolver: func() (string, string, error) { return "http://owprov.test", "test-key", nil },
	})
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	var pages, counts atomic.Int32
	workersStarted := make(chan struct{})
	client.httpClient.Transport = projectionTestTransport(func(req *http.Request) (*http.Response, error) {
		if req.URL.Query().Get("countOnly") == "true" {
			counts.Add(1)
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"count":5000}`)), Header: make(http.Header)}, nil
		}
		if pages.Add(1) == int32(propertyInventoryPageConcurrency) {
			close(workersStarted)
		}
		if req.URL.Query().Get("offset") == "0" {
			select {
			case <-workersStarted:
			case <-req.Context().Done():
				return nil, req.Context().Err()
			}
			return &http.Response{StatusCode: http.StatusForbidden, Body: io.NopCloser(strings.NewReader("{}")), Header: make(http.Header)}, nil
		}
		<-req.Context().Done()
		return nil, req.Context().Err()
	})

	_, err := client.GetAuthorizedInventory(ctx, "Bearer inventory-token", "", "")
	var apiErr models.ApiError
	if !errors.As(err, &apiErr) || apiErr.ErrorCode != http.StatusForbidden {
		t.Fatalf("expected the original page denial, got %v", err)
	}
	if counts.Load() != 1 || pages.Load() != int32(propertyInventoryPageConcurrency) || len(client.projectionReads) != 0 {
		t.Fatalf("unexpected scheduled requests or leaked slots: counts=%d pages=%d slots=%d", counts.Load(), pages.Load(), len(client.projectionReads))
	}
}
