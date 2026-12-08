package handlers

import (
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/gofiber/fiber/v3"
	"github.com/routerarchitects/mango-mdu-service/internal/models"
	"github.com/routerarchitects/mango-mdu-service/internal/services"
)

type DashboardHandler struct {
	svc    services.DashboardService
	logger *slog.Logger
}

func NewDashboardHandler(svc services.DashboardService, logger ...*slog.Logger) *DashboardHandler {
	l := slog.Default()
	if len(logger) > 0 && logger[0] != nil {
		l = logger[0]
	}
	return &DashboardHandler{svc: svc, logger: l}
}

func dashboardIntQuery(c fiber.Ctx, key string, fallback, minimum, maximum int) (int, error) {
	raw := strings.TrimSpace(c.Query(key))
	if raw == "" {
		return fallback, nil
	}
	value, err := strconv.Atoi(raw)
	if err != nil || value < minimum || value > maximum {
		return 0, models.NewApiError(http.StatusBadRequest, "Bad Request", key+" is outside the supported range")
	}
	return value, nil
}

func parseDashboardScope(c fiber.Ctx) (string, string, error) {
	scopeType := strings.ToLower(strings.TrimSpace(c.Query("scopeType", "all")))
	scopeID := strings.TrimSpace(c.Query("scopeId"))
	switch scopeType {
	case "all":
		if scopeID != "" {
			return "", "", models.NewApiError(http.StatusBadRequest, "Bad Request", "scopeId is not valid when scopeType is all")
		}
	case "property", "venue":
		if scopeID == "" {
			return "", "", models.NewApiError(http.StatusBadRequest, "Bad Request", "scopeId is required for a Property or Venue dashboard")
		}
	default:
		return "", "", models.NewApiError(http.StatusBadRequest, "Bad Request", "scopeType must be all, property, or venue")
	}
	return scopeType, scopeID, nil
}

func parseDashboardSummaryQuery(c fiber.Ctx) (models.DashboardSummaryQuery, error) {
	scopeType, scopeID, err := parseDashboardScope(c)
	if err != nil {
		return models.DashboardSummaryQuery{}, err
	}
	query := models.DashboardSummaryQuery{
		ScopeType: scopeType,
		ScopeID:   scopeID,
		Issue:     strings.ToLower(strings.TrimSpace(c.Query("issue", "all"))),
		Search:    strings.TrimSpace(c.Query("search")),
	}
	switch query.Issue {
	case "all", "offline", "unknown":
	default:
		return query, models.NewApiError(http.StatusBadRequest, "Bad Request", "issue filter is not supported")
	}
	if utf8.RuneCountInString(query.Search) > 128 {
		return query, models.NewApiError(http.StatusBadRequest, "Bad Request", "search must not exceed 128 characters")
	}
	query.PageIndex, err = dashboardIntQuery(c, "pageIndex", 0, 0, 1_000_000)
	if err != nil {
		return query, err
	}
	query.PageSize, err = dashboardIntQuery(c, "pageSize", 10, 1, 50)
	return query, err
}

func (h *DashboardHandler) GetSummary(c fiber.Ctx) error {
	query, err := parseDashboardSummaryQuery(c)
	if err != nil {
		return h.respond(c, nil, err)
	}
	token, reqID, corrID := propertyRequestMetadata(c)
	data, err := h.svc.GetSummary(c.Context(), token, reqID, corrID, query)
	return h.respond(c, data, err)
}

func parseDashboardOffsetLimit(c fiber.Ctx) (int, int, error) {
	offset, err := dashboardIntQuery(c, "offset", 0, 0, 1_000_000)
	if err != nil {
		return 0, 0, err
	}
	limit, err := dashboardIntQuery(c, "limit", 20, 1, 50)
	return offset, limit, err
}

func parseDashboardCertificateQuery(c fiber.Ctx) (models.DashboardCertificateQuery, error) {
	scopeType, scopeID, err := parseDashboardScope(c)
	if err != nil {
		return models.DashboardCertificateQuery{}, err
	}
	query := models.DashboardCertificateQuery{
		ScopeType: scopeType,
		ScopeID:   scopeID,
		Status:    strings.ToLower(strings.TrimSpace(c.Query("status", "expired"))),
	}
	if query.Status != "expired" && query.Status != "upcoming" {
		return query, models.NewApiError(http.StatusBadRequest, "Bad Request", "certificate status must be expired or upcoming")
	}
	query.Offset, query.Limit, err = parseDashboardOffsetLimit(c)
	return query, err
}

func (h *DashboardHandler) GetCertificates(c fiber.Ctx) error {
	query, err := parseDashboardCertificateQuery(c)
	if err != nil {
		return h.respond(c, nil, err)
	}
	token, reqID, corrID := propertyRequestMetadata(c)
	data, err := h.svc.GetCertificates(c.Context(), token, reqID, corrID, query)
	return h.respond(c, data, err)
}

func parseDashboardBusiestLocationsQuery(c fiber.Ctx) (models.DashboardBusiestLocationsQuery, error) {
	scopeType, scopeID, err := parseDashboardScope(c)
	if err != nil {
		return models.DashboardBusiestLocationsQuery{}, err
	}
	offset, limit, err := parseDashboardOffsetLimit(c)
	return models.DashboardBusiestLocationsQuery{
		ScopeType: scopeType,
		ScopeID:   scopeID,
		Offset:    offset,
		Limit:     limit,
	}, err
}

func (h *DashboardHandler) GetBusiestLocations(c fiber.Ctx) error {
	query, err := parseDashboardBusiestLocationsQuery(c)
	if err != nil {
		return h.respond(c, nil, err)
	}
	token, reqID, corrID := propertyRequestMetadata(c)
	data, err := h.svc.GetBusiestLocations(c.Context(), token, reqID, corrID, query)
	return h.respond(c, data, err)
}

func (h *DashboardHandler) respond(c fiber.Ctx, data any, err error) error {
	if err == nil {
		return c.Status(http.StatusOK).JSON(data)
	}
	var apiErr models.ApiError
	if errors.As(err, &apiErr) {
		return c.Status(apiErr.ErrorCode).JSON(apiErr)
	}
	h.logger.Error("dashboard request failed", "error", err, "request_id", c.Get("X-Request-Id"), "correlation_id", c.Get("X-Correlation-Id"))
	return c.Status(http.StatusInternalServerError).JSON(models.NewApiError(http.StatusInternalServerError, "Internal Server Error", "Failed to retrieve Dashboard data"))
}
