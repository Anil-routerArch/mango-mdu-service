package routes_test

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gofiber/fiber/v3"
	"github.com/routerarchitects/mango-mdu-service/internal/http/middleware"
	"github.com/routerarchitects/mango-mdu-service/internal/http/routes"
	"github.com/routerarchitects/ow-common-mods/fiber/middleware/auth"
	"github.com/routerarchitects/ra-common-mods/logger"
)

func TestSystemLogLevelsUpdateExistingSubsystemLoggers(t *testing.T) {
	previousDefault := slog.Default()
	t.Cleanup(func() { slog.SetDefault(previousDefault) })
	_, shutdown, err := logger.Init(logger.Config{
		Levels: logger.LevelsConfig{DefaultLevel: "info", SubsystemLevelsRaw: "owgw=debug"},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(shutdown)

	dashboardLog := logger.Subsystem("dashboard")
	gatewayLog := logger.Subsystem("owgw")
	mainLog := logger.Subsystem("main")
	ctx := context.Background()
	if dashboardLog.Enabled(ctx, slog.LevelDebug) || !gatewayLog.Enabled(ctx, slog.LevelDebug) {
		t.Fatal("startup default and subsystem override were not applied")
	}

	authHandler, err := auth.RequireInternalAPIKey(auth.InternalAPIKeyConfig{ExpectedAPIKey: "test-instance-key"})
	if err != nil {
		t.Fatal(err)
	}
	app := fiber.New()
	routes.RegisterPrivate(app, routes.PrivateDeps{AuthHandler: authHandler})
	post := func(body string, authorized bool, wantStatus int) string {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/api/v1/system", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		if authorized {
			req.Header.Set("X-INTERNAL-NAME", "test-caller")
			req.Header.Set("X-API-KEY", "test-instance-key")
		}
		resp, err := app.Test(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		data, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		if resp.StatusCode != wantStatus {
			t.Fatalf("system status = %d, want %d, response %s", resp.StatusCode, wantStatus, data)
		}
		return string(data)
	}

	setDashboard := `{"command":"setloglevel","subsystems":[{"tag":"dashboard","value":"debug"}]}`
	post(setDashboard, false, http.StatusUnauthorized)
	if dashboardLog.Enabled(ctx, slog.LevelDebug) {
		t.Fatal("unauthorized request changed dashboard level")
	}
	post(setDashboard, true, http.StatusOK)
	if !dashboardLog.Enabled(ctx, slog.LevelDebug) || mainLog.Enabled(ctx, slog.LevelDebug) {
		t.Fatal("dashboard update did not stay isolated")
	}
	levels := post(`{"command":"getloglevels"}`, true, http.StatusOK)
	var reported struct {
		TagList []struct {
			Tag   string `json:"tag"`
			Value string `json:"value"`
		} `json:"tagList"`
	}
	if err := json.Unmarshal([]byte(levels), &reported); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, entry := range reported.TagList {
		if entry.Tag == "dashboard" && strings.EqualFold(entry.Value, "debug") {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("getloglevels did not report the update: %s", levels)
	}

	post(`{"command":"setloglevel","subsystems":[{"tag":"all","value":"warn"}]}`, true, http.StatusOK)
	if dashboardLog.Enabled(ctx, slog.LevelInfo) || gatewayLog.Enabled(ctx, slog.LevelInfo) || mainLog.Enabled(ctx, slog.LevelInfo) {
		t.Fatal("all did not update every registered subsystem")
	}
}

func TestRequestLoggerPropagatesResolvedRequestID(t *testing.T) {
	app := fiber.New()
	middleware.RegisterRequestLog(app, slog.Default())
	app.Get("/request-id", func(c fiber.Ctx) error {
		return c.SendString(c.Get("X-Request-Id"))
	})

	for _, supplied := range []string{"", "caller-request-id"} {
		req := httptest.NewRequest(http.MethodGet, "/request-id", nil)
		if supplied != "" {
			req.Header.Set("X-Request-Id", supplied)
		}
		resp, err := app.Test(req)
		if err != nil {
			t.Fatal(err)
		}
		id := resp.Header.Get("X-Request-Id")
		body, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil {
			t.Fatal(err)
		}
		if id == "" || id != string(body) || (supplied != "" && id != supplied) {
			t.Fatalf("supplied ID %q, response ID %q, handler ID %q", supplied, id, body)
		}
	}
}
