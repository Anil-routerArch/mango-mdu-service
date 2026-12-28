package services

import (
	"context"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/routerarchitects/mango-mdu-service/internal/gateway/owprov"
	"github.com/routerarchitects/mango-mdu-service/internal/models"
	"golang.org/x/sync/singleflight"
)

const (
	fleetSearchTTL          = time.Minute
	fleetSearchMaxSnapshots = 8
)

type fleetSearchSnapshot struct {
	tags    []models.InventoryTag
	expires time.Time
}

type fleetSearchCache struct {
	mu        sync.Mutex
	snapshots map[string]fleetSearchSnapshot
	refresh   singleflight.Group
}

func (c *fleetSearchCache) fresh(key string) (fleetSearchSnapshot, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	snapshot, ok := c.snapshots[key]
	return snapshot, ok && time.Now().Before(snapshot.expires)
}

func (s *deviceService) fleetSearchInventory(ctx context.Context, token, reqID, corrID string) ([]models.InventoryTag, error) {
	if token == "" {
		return nil, models.NewApiError(401, "Unauthorized", "Authorization header is required")
	}
	key := principalCacheKey(token)
	cache := &s.searchInventory
	if snapshot, ok := cache.fresh(key); ok {
		return snapshot.tags, nil
	}
	token, reqID, corrID = strings.Clone(token), strings.Clone(reqID), strings.Clone(corrID)
	result := cache.refresh.DoChan(key, func() (any, error) {
		if snapshot, ok := cache.fresh(key); ok {
			return snapshot.tags, nil
		}
		refreshCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), propertyAggregationTimeout)
		defer cancel()
		tags, err := owprov.LoadAuthorizedInventory(refreshCtx, s.provClient, token, reqID, corrID)
		if err != nil {
			return nil, err
		}
		sort.Slice(tags, func(i, j int) bool { return tags[i].SerialNumber < tags[j].SerialNumber })

		cache.mu.Lock()
		defer cache.mu.Unlock()
		if cache.snapshots == nil {
			cache.snapshots = make(map[string]fleetSearchSnapshot)
		}
		if len(cache.snapshots) >= fleetSearchMaxSnapshots {
			oldestKey := key
			var oldest time.Time
			for candidate, snapshot := range cache.snapshots {
				if oldest.IsZero() || snapshot.expires.Before(oldest) {
					oldestKey, oldest = candidate, snapshot.expires
				}
			}
			delete(cache.snapshots, oldestKey)
		}
		cache.snapshots[key] = fleetSearchSnapshot{tags: tags, expires: time.Now().Add(fleetSearchTTL)}
		return tags, nil
	})

	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case loaded := <-result:
		if loaded.Err != nil {
			return nil, loaded.Err
		}
		return loaded.Val.([]models.InventoryTag), nil
	}
}

func matchesFleetSearch(tag models.InventoryTag, search, serialSearch string) bool {
	if serialSearch != "" && (strings.Contains(normalizeSerial(tag.SerialNumber), serialSearch) ||
		strings.Contains(normalizeSerial(tag.RealMacAddress), serialSearch)) {
		return true
	}
	if strings.Contains(strings.ToLower(tag.Name), search) || strings.Contains(strings.ToLower(tag.DeviceType), search) {
		return true
	}
	info := tag.ExtendedInfo
	return info != nil && ((info.Entity != nil && strings.Contains(strings.ToLower(info.Entity.Name), search)) ||
		(info.Venue != nil && strings.Contains(strings.ToLower(info.Venue.Name), search)) ||
		(info.Subscriber != nil && strings.Contains(strings.ToLower(info.Subscriber.Email), search)))
}

func (s *deviceService) searchInventoryPage(ctx context.Context, token, reqID, corrID, search string, pageIndex, pageSize int, unassignedOnly bool) ([]models.InventoryTag, int, error) {
	tags, err := s.fleetSearchInventory(ctx, token, reqID, corrID)
	if err != nil {
		return nil, 0, err
	}
	search = strings.ToLower(search)
	serialSearch := normalizeSerial(search)
	page := make([]models.InventoryTag, 0, pageSize)
	count := 0
	for _, tag := range tags {
		if unassignedOnly && (tag.Entity != "" || tag.Venue != "") {
			continue
		}
		if !matchesFleetSearch(tag, search, serialSearch) {
			continue
		}
		if count/pageSize == pageIndex {
			page = append(page, tag)
		}
		count++
	}
	return page, count, nil
}
