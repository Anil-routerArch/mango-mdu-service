package handlers_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gofiber/fiber/v3"
	"github.com/routerarchitects/mango-mdu-service/internal/http/handlers"
	"github.com/routerarchitects/mango-mdu-service/internal/models"
)

type mockDashboardService struct {
	query                 models.DashboardSummaryQuery
	certificateQuery      models.DashboardCertificateQuery
	busiestLocationsQuery models.DashboardBusiestLocationsQuery
	token                 string
}

func (m *mockDashboardService) GetBusiestLocations(_ context.Context, token, _, _ string, query models.DashboardBusiestLocationsQuery) (*models.DashboardBusiestLocationPage, error) {
	m.token, m.busiestLocationsQuery = token, query
	return &models.DashboardBusiestLocationPage{Offset: query.Offset, Limit: query.Limit}, nil
}

func (m *mockDashboardService) GetCertificates(_ context.Context, token, _, _ string, query models.DashboardCertificateQuery) (*models.DashboardCertificatePage, error) {
	m.token, m.certificateQuery = token, query
	return &models.DashboardCertificatePage{Status: query.Status, Offset: query.Offset, Limit: query.Limit}, nil
}

func (m *mockDashboardService) GetSummary(_ context.Context, token, _, _ string, query models.DashboardSummaryQuery) (*models.DashboardSummaryResponse, error) {
	m.token, m.query = token, query
	return &models.DashboardSummaryResponse{Scope: models.DashboardScope{Type: query.ScopeType}}, nil
}

func TestDashboardHandlerValidatesAndForwardsSummaryQuery(t *testing.T) {
	svc := &mockDashboardService{}
	app := fiber.New()
	app.Get("/api/v1/dashboard/summary", handlers.NewDashboardHandler(svc).GetSummary)
	req := httptest.NewRequest(http.MethodGet, "/api/v1/dashboard/summary?scopeType=venue&scopeId=venue-a&issue=offline&search=floor&pageIndex=2&pageSize=20", nil)
	req.Header.Set("Authorization", "Bearer restricted")
	resp, err := app.Test(req)
	if err != nil {
		t.Fatalf("app.Test failed: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d", resp.StatusCode)
	}
	if svc.token != "Bearer restricted" || svc.query.ScopeType != "venue" || svc.query.ScopeID != "venue-a" || svc.query.Issue != "offline" || svc.query.PageIndex != 2 || svc.query.PageSize != 20 {
		t.Fatalf("unexpected forwarded request: token=%q query=%+v", svc.token, svc.query)
	}
}

func TestDashboardHandlerRejectsMalformedScopeAndPagination(t *testing.T) {
	for _, path := range []string{
		"/api/v1/dashboard/summary?scopeType=venue",
		"/api/v1/dashboard/summary?scopeType=all&scopeId=foreign",
		"/api/v1/dashboard/summary?scopeType=global",
		"/api/v1/dashboard/summary?issue=critical",
		"/api/v1/dashboard/summary?pageIndex=-1",
		"/api/v1/dashboard/summary?pageSize=51",
	} {
		t.Run(path, func(t *testing.T) {
			app := fiber.New()
			app.Get("/api/v1/dashboard/summary", handlers.NewDashboardHandler(&mockDashboardService{}).GetSummary)
			resp, err := app.Test(httptest.NewRequest(http.MethodGet, path, nil))
			if err != nil {
				t.Fatalf("app.Test failed: %v", err)
			}
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusBadRequest {
				t.Fatalf("expected 400, got %d", resp.StatusCode)
			}
		})
	}
}

func TestDashboardHandlerValidatesAndForwardsCertificatePagination(t *testing.T) {
	svc := &mockDashboardService{}
	app := fiber.New()
	app.Get("/api/v1/dashboard/certificates", handlers.NewDashboardHandler(svc).GetCertificates)
	req := httptest.NewRequest(http.MethodGet, "/api/v1/dashboard/certificates?scopeType=property&scopeId=property-a&status=expired&offset=5&limit=20", nil)
	req.Header.Set("Authorization", "Bearer restricted")
	resp, err := app.Test(req)
	if err != nil {
		t.Fatalf("app.Test failed: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d", resp.StatusCode)
	}
	query := svc.certificateQuery
	if svc.token != "Bearer restricted" || query.ScopeType != "property" || query.ScopeID != "property-a" || query.Status != "expired" || query.Offset != 5 || query.Limit != 20 {
		t.Fatalf("unexpected certificate request: token=%q query=%+v", svc.token, query)
	}
}

func TestDashboardHandlerRejectsMalformedCertificatePagination(t *testing.T) {
	for _, path := range []string{
		"/api/v1/dashboard/certificates?scopeType=venue",
		"/api/v1/dashboard/certificates?status=all",
		"/api/v1/dashboard/certificates?offset=-1",
		"/api/v1/dashboard/certificates?limit=51",
	} {
		t.Run(path, func(t *testing.T) {
			app := fiber.New()
			app.Get("/api/v1/dashboard/certificates", handlers.NewDashboardHandler(&mockDashboardService{}).GetCertificates)
			resp, err := app.Test(httptest.NewRequest(http.MethodGet, path, nil))
			if err != nil {
				t.Fatalf("app.Test failed: %v", err)
			}
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusBadRequest {
				t.Fatalf("expected 400, got %d", resp.StatusCode)
			}
		})
	}
}

func TestDashboardHandlerValidatesAndForwardsBusiestLocationsPagination(t *testing.T) {
	svc := &mockDashboardService{}
	app := fiber.New()
	app.Get("/api/v1/dashboard/busiest-locations", handlers.NewDashboardHandler(svc).GetBusiestLocations)
	req := httptest.NewRequest(http.MethodGet, "/api/v1/dashboard/busiest-locations?scopeType=property&scopeId=property-a&offset=10&limit=25", nil)
	req.Header.Set("Authorization", "Bearer restricted")
	resp, err := app.Test(req)
	if err != nil {
		t.Fatalf("app.Test failed: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d", resp.StatusCode)
	}
	query := svc.busiestLocationsQuery
	if svc.token != "Bearer restricted" || query.ScopeType != "property" || query.ScopeID != "property-a" || query.Offset != 10 || query.Limit != 25 {
		t.Fatalf("unexpected busiest locations request: token=%q query=%+v", svc.token, query)
	}
}

func TestDashboardHandlerRejectsMalformedBusiestLocationsPagination(t *testing.T) {
	for _, path := range []string{
		"/api/v1/dashboard/busiest-locations?scopeType=venue",
		"/api/v1/dashboard/busiest-locations?scopeType=all&scopeId=foreign",
		"/api/v1/dashboard/busiest-locations?offset=-1",
		"/api/v1/dashboard/busiest-locations?limit=51",
	} {
		t.Run(path, func(t *testing.T) {
			app := fiber.New()
			app.Get("/api/v1/dashboard/busiest-locations", handlers.NewDashboardHandler(&mockDashboardService{}).GetBusiestLocations)
			resp, err := app.Test(httptest.NewRequest(http.MethodGet, path, nil))
			if err != nil {
				t.Fatalf("app.Test failed: %v", err)
			}
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusBadRequest {
				t.Fatalf("expected 400, got %d", resp.StatusCode)
			}
		})
	}
}
