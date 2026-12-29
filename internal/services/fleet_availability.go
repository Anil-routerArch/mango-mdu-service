package services

import (
	"context"
	"net/http"
	"time"

	"github.com/routerarchitects/mango-mdu-service/internal/models"
)

// GetFleetAvailability filters and paginates a fresh caller-specific projection.
func (s *propertyService) GetFleetAvailability(ctx context.Context, token, reqID, corrID, availability string, unassignedOnly bool, pageIndex, pageSize int) ([]models.InventoryTag, int, map[string]models.GatewayDeviceStatus, error) {
	ctx, cancel := context.WithTimeout(ctx, propertyAggregationTimeout)
	defer cancel()
	key := principalCacheKey(token)
	if key == "" {
		return nil, 0, nil, models.NewApiError(http.StatusUnauthorized, "Unauthorized", "Authorization header is required")
	}
	for range 2 {
		projection, err := s.getFreshAuthorizationProjection(ctx, token, reqID, corrID)
		if err != nil {
			return nil, 0, nil, err
		}
		serials := make([]string, 0, len(projection.fleet))
		for _, ref := range projection.fleet {
			if !unassignedOnly || (ref.entity == "" && ref.venue == "") {
				serials = append(serials, ref.serial)
			}
		}

		connectivity, statusErrors, _, _, err := getSharedStatusValues(s, ctx, serials, token, reqID, corrID, true,
			func(entry sharedStatusEntry, _ time.Time) bool { return entry.status.Connected })
		if err != nil {
			s.invalidateProjection(token)
			return nil, 0, nil, err
		}
		if err := ctx.Err(); err != nil {
			return nil, 0, nil, err
		}
		for _, statusError := range statusErrors {
			if statusError.Code != "STATUS_RESPONSE_INCOMPLETE" {
				return nil, 0, nil, models.NewApiError(http.StatusServiceUnavailable, "Service Unavailable", "Could not load fleet availability from the gateway")
			}
		}

		page := make([]fleetInventoryReference, 0, pageSize)
		total := 0
		for _, ref := range projection.fleet {
			if unassignedOnly && (ref.entity != "" || ref.venue != "") {
				continue
			}
			connected, known := connectivity[normalizeSerial(ref.serial)]
			matches := !known && availability == "unknown" ||
				known && ((connected && availability == "online") || (!connected && availability == "offline"))
			if matches {
				if total/pageSize == pageIndex {
					page = append(page, ref)
				}
				total++
			}
		}

		tags, ok := s.materializeFleetPage(page)
		s.projectionMu.Lock()
		current := s.projections[key] == projection && time.Since(projection.fetchedAt) < propertyCacheTTL
		// Recompute membership, count and page without invalidating a newer projection.
		if !ok && current {
			s.invalidateProjectionLocked(key)
		}
		s.projectionMu.Unlock()
		if ok && current {
			return tags, total, s.readFleetPageStatuses(page, connectivity), nil
		}
	}
	return nil, 0, nil, models.NewApiError(http.StatusServiceUnavailable, "Service Unavailable", "Authorized fleet inventory changed; retry the request")
}

func (s *propertyService) materializeFleetPage(page []fleetInventoryReference) ([]models.InventoryTag, bool) {
	tags := make([]models.InventoryTag, 0, len(page))
	now := time.Now()
	s.inventoryMu.Lock()
	defer s.inventoryMu.Unlock()
	for _, ref := range page {
		key := normalizeSerial(ref.serial)
		entry, ok := s.inventory[key]
		if !ok || entry.scopeKey != ref.scopeKey || entry.recordID != ref.recordID ||
			entry.tag.Entity != ref.entity || entry.tag.Venue != ref.venue || entry.tag.Subscriber != ref.subscriber {
			return nil, false
		}
		entry.lastUsed = now
		s.inventory[key] = entry
		tags = append(tags, entry.tag)
	}
	return tags, true
}

// Use the connectivity snapshot that determined page membership, even when
// the cache receives a connection event between filtering and reading metrics.
func (s *propertyService) readFleetPageStatuses(page []fleetInventoryReference, connectivity map[string]bool) map[string]models.GatewayDeviceStatus {
	serials := make([]string, 0, len(page))
	for _, ref := range page {
		if _, known := connectivity[normalizeSerial(ref.serial)]; known {
			serials = append(serials, ref.serial)
		}
	}
	statuses, _, _, _, _ := s.readStatusCache(serials, time.Now())
	for _, serial := range serials {
		norm := normalizeSerial(serial)
		status := statuses[norm]
		status.Connected = connectivity[norm]
		statuses[norm] = status
	}
	return statuses
}

// InvalidateDeletedFleetDevice discards cached membership after OWPROV
// confirms deletion. The timestamp also fences refreshes for new callers.
func (s *propertyService) InvalidateDeletedFleetDevice(serial string) {
	norm := normalizeSerial(serial)
	s.projectionMu.Lock()
	defer s.projectionMu.Unlock()

	s.inventoryMu.Lock()
	s.inventoryDeletedAt = time.Now()
	delete(s.inventory, norm)
	s.inventoryMu.Unlock()

	for key, projection := range s.projections {
		for _, ref := range projection.fleet {
			if normalizeSerial(ref.serial) == norm {
				s.invalidateProjectionLocked(key)
				break
			}
		}
	}
}
