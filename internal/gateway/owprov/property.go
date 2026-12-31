package owprov

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/routerarchitects/mango-mdu-service/internal/gateway/httptrace"
	"github.com/routerarchitects/mango-mdu-service/internal/models"
	"github.com/routerarchitects/ra-common-mods/apperror"
	"golang.org/x/sync/errgroup"
)

const (
	propertyInventorySelectBatchSize = 100
	propertyInventoryPageConcurrency = 4
)

type scopeInventoryReferences struct {
	Devices []string `json:"devices"`
}

// withProjectionRead holds a shared slot until the caller has consumed and
// closed the downstream response. Ordinary inventory reads bypass this limit.
func withProjectionRead[T any](ctx context.Context, c *client, read func() (T, error)) (T, error) {
	var zero T
	select {
	case c.projectionReads <- struct{}{}:
		defer func() { <-c.projectionReads }()
	case <-ctx.Done():
		return zero, ctx.Err()
	}
	if err := ctx.Err(); err != nil {
		return zero, err
	}
	return read()
}

// GetAuthorizedInventory retrieves the caller's complete, RBAC-filtered
// inventory. Counts are reconciled around pagination so MDU never publishes a
// partial authorization projection when an OWPROV page fails or the result is
// observably changing underneath an offset scan.
func (c *client) GetAuthorizedInventory(ctx context.Context, token, reqID, corrID string) ([]models.InventoryTag, error) {
	getCount := func() (int, error) {
		return withProjectionRead(ctx, c, func() (int, error) {
			return c.GetInventoryCount(ctx, token, reqID, corrID, false)
		})
	}
	before, err := getCount()
	if err != nil {
		return nil, err
	}
	if before < 0 || before > pageSize*maxPages {
		return nil, models.NewApiError(http.StatusBadGateway, "Bad Gateway", "authorized OWPROV inventory exceeds the supported 50,000-device limit")
	}

	pageCount := (before + pageSize - 1) / pageSize
	c.logger.DebugContext(ctx, "loading authorized inventory pages",
		"expected_count", before, "page_count", pageCount, "page_size", pageSize,
		"request_id", reqID, "correlation_id", corrID)
	pages := make([][]models.InventoryTag, pageCount)
	group, groupCtx := errgroup.WithContext(ctx)
	workers := min(propertyInventoryPageConcurrency, pageCount)
	for worker := range workers {
		group.Go(func() error {
			for pageIndex := worker; pageIndex < pageCount; pageIndex += workers {
				if err := groupCtx.Err(); err != nil {
					return err
				}
				offset := pageIndex * pageSize
				page, err := withProjectionRead(groupCtx, c, func() ([]models.InventoryTag, error) {
					return c.GetInventory(groupCtx, token, reqID, corrID, pageSize, offset, false)
				})
				if err != nil {
					return err
				}
				if len(page) == 0 {
					return models.NewApiError(http.StatusBadGateway, "Bad Gateway", "OWPROV returned an incomplete authorized inventory page")
				}
				pages[pageIndex] = page
			}
			return nil
		})
	}
	if err := group.Wait(); err != nil {
		return nil, err
	}

	all := make([]models.InventoryTag, 0, before)
	seen := make(map[string]struct{}, before)
	for _, page := range pages {
		for _, tag := range page {
			key := strings.TrimSpace(tag.ID)
			if key == "" {
				key = normalizeSerial(tag.SerialNumber)
			}
			if key == "" {
				return nil, models.NewApiError(http.StatusBadGateway, "Bad Gateway", "OWPROV returned an inventory record without an identity")
			}
			if _, duplicate := seen[key]; duplicate {
				return nil, models.NewApiError(http.StatusBadGateway, "Bad Gateway", "OWPROV returned duplicate inventory records during pagination")
			}
			seen[key] = struct{}{}
			all = append(all, tag)
		}
	}

	after, err := getCount()
	if err != nil {
		return nil, err
	}
	if before != after || len(all) != after {
		c.logger.DebugContext(ctx, "authorized inventory changed during pagination",
			"initial_count", before, "final_count", after, "received_count", len(all),
			"request_id", reqID, "correlation_id", corrID)
		return nil, models.NewApiError(http.StatusConflict, "Conflict", "authorized OWPROV inventory changed during pagination; retry the request")
	}
	c.logger.DebugContext(ctx, "authorized inventory pagination completed",
		"page_count", pageCount, "received_count", len(all), "request_id", reqID, "correlation_id", corrID)
	return all, nil
}

// GetPropertyTree retrieves the caller's authorization-filtered OWPROV tree.
func (c *client) GetPropertyTree(ctx context.Context, token, reqID, corrID string) (*models.OWProvTreeNode, error) {
	return withProjectionRead(ctx, c, func() (*models.OWProvTreeNode, error) {
		return c.getPropertyTree(ctx, token, reqID, corrID)
	})
}

func (c *client) getPropertyTree(ctx context.Context, token, reqID, corrID string) (*models.OWProvTreeNode, error) {
	baseURL, key, err := c.resolveTarget()
	if err != nil {
		return nil, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+"/api/v1/entity?getTree=true", nil)
	if err != nil {
		return nil, apperror.Wrap(apperror.CodeInternal, "failed to create property tree request", err)
	}
	c.setHeaders(req, key, token, reqID, corrID)

	resp, err := httptrace.Do(c.httpClient, c.logger, req, "GetPropertyTree")
	if err != nil {
		return nil, models.NewApiError(http.StatusServiceUnavailable, "Service Unavailable", "downstream OWPROV service unreachable")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, models.ParseResponseError(resp, maxErrorBytes)
	}

	var node models.OWProvTreeNode
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxResponseBytes)).Decode(&node); err != nil {
		return nil, apperror.Wrap(apperror.CodeInternal, "failed to parse property tree response", err)
	}
	return &node, nil
}

// GetInventoryForScope resolves the inventory UUIDs explicitly assigned to one
// Entity or Venue. OWPROV stores those references on the scope record, so MDU
// resolves them through inventory select requests before using device serials.
// Descendant expansion remains orchestrated by MDU.
func (c *client) GetInventoryForScope(ctx context.Context, entityID, venueID, token, reqID, corrID string) ([]models.InventoryTag, error) {
	baseURL, key, err := c.resolveTarget()
	if err != nil {
		return nil, err
	}
	if (entityID == "") == (venueID == "") {
		return nil, models.NewApiError(http.StatusBadRequest, "Bad Request", "exactly one inventory scope is required")
	}

	resource, scopeID := "venue", venueID
	if entityID != "" {
		resource, scopeID = "entity", entityID
	}
	scopeURL := baseURL + "/api/v1/" + resource + "/" + url.PathEscape(scopeID)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, scopeURL, nil)
	if err != nil {
		return nil, apperror.Wrap(apperror.CodeInternal, "failed to create scope inventory reference request", err)
	}
	c.setHeaders(req, key, token, reqID, corrID)
	resp, err := httptrace.Do(c.httpClient, c.logger, req, "GetInventoryForScope")
	if err != nil {
		return nil, models.NewApiError(http.StatusServiceUnavailable, "Service Unavailable", "downstream OWPROV service unreachable")
	}
	if resp.StatusCode != http.StatusOK {
		apiErr := models.ParseResponseError(resp, maxErrorBytes)
		resp.Body.Close()
		return nil, apiErr
	}
	var references scopeInventoryReferences
	err = json.NewDecoder(io.LimitReader(resp.Body, maxResponseBytes)).Decode(&references)
	resp.Body.Close()
	if err != nil {
		return nil, apperror.Wrap(apperror.CodeInternal, "failed to parse scope inventory references", err)
	}

	ids := make([]string, 0, len(references.Devices))
	wanted := make(map[string]struct{}, len(references.Devices))
	for _, rawID := range references.Devices {
		id := strings.TrimSpace(rawID)
		if id == "" {
			continue
		}
		if _, exists := wanted[id]; exists {
			continue
		}
		wanted[id] = struct{}{}
		ids = append(ids, id)
	}
	if len(ids) == 0 {
		return []models.InventoryTag{}, nil
	}

	all := make([]models.InventoryTag, 0, len(ids))
	resolved := make(map[string]struct{}, len(ids))
	for start := 0; start < len(ids); start += propertyInventorySelectBatchSize {
		end := start + propertyInventorySelectBatchSize
		if end > len(ids) {
			end = len(ids)
		}
		params := url.Values{
			"withExtendedInfo": {"true"},
			"select":           {strings.Join(ids[start:end], ",")},
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+"/api/v1/inventory?"+params.Encode(), nil)
		if err != nil {
			return nil, apperror.Wrap(apperror.CodeInternal, "failed to create scoped inventory request", err)
		}
		c.setHeaders(req, key, token, reqID, corrID)
		resp, err := httptrace.Do(c.httpClient, c.logger, req, "GetInventoryForScope")
		if err != nil {
			return nil, models.NewApiError(http.StatusServiceUnavailable, "Service Unavailable", "downstream OWPROV service unreachable")
		}
		if resp.StatusCode != http.StatusOK {
			apiErr := models.ParseResponseError(resp, maxErrorBytes)
			resp.Body.Close()
			return nil, apiErr
		}

		var envelope models.InventoryTagListResponse
		err = json.NewDecoder(io.LimitReader(resp.Body, maxResponseBytes)).Decode(&envelope)
		resp.Body.Close()
		if err != nil {
			return nil, apperror.Wrap(apperror.CodeInternal, "failed to parse scoped inventory response", err)
		}
		batch := envelope.Tags()
		for _, tag := range batch {
			id := strings.TrimSpace(tag.ID)
			if _, expected := wanted[id]; !expected {
				continue
			}
			if _, duplicate := resolved[id]; duplicate {
				continue
			}
			resolved[id] = struct{}{}
			all = append(all, tag)
		}
	}
	if len(resolved) != len(wanted) {
		return nil, models.NewApiError(http.StatusBadGateway, "Bad Gateway", "OWPROV returned incomplete scoped inventory")
	}
	return all, nil
}
