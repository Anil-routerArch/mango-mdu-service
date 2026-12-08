package services

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/routerarchitects/mango-mdu-service/internal/models"
)

type fakePropertyProv struct {
	tree             *models.OWProvTreeNode
	treesByToken     map[string]*models.OWProvTreeNode
	treeErr          error
	treeErrByToken   map[string]error
	inventory        map[string][]models.InventoryTag
	inventoryByToken map[string]map[string][]models.InventoryTag
	inventoryErr     map[string]error
	mu               sync.Mutex
	treeCalls        int
	inventoryCalls   int
	delay            time.Duration
	inventoryDelay   time.Duration
}

func (f *fakePropertyProv) GetPropertyTree(ctx context.Context, token string, _ string, _ string) (*models.OWProvTreeNode, error) {
	f.mu.Lock()
	f.treeCalls++
	delay := f.delay
	treeErr := f.treeErr
	if tokErr, ok := f.treeErrByToken[token]; ok {
		treeErr = tokErr
	}
	tree := f.tree
	if scopedTree := f.treesByToken[token]; scopedTree != nil {
		tree = scopedTree
	}
	f.mu.Unlock()
	if delay > 0 {
		select {
		case <-time.After(delay):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if treeErr != nil {
		return nil, treeErr
	}
	return tree, nil
}

func (f *fakePropertyProv) GetInventoryForScope(ctx context.Context, entityID, venueID, _, _, _ string) ([]models.InventoryTag, error) {
	f.mu.Lock()
	f.inventoryCalls++
	f.mu.Unlock()
	if f.inventoryDelay > 0 {
		select {
		case <-time.After(f.inventoryDelay):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	key := "entity:" + entityID
	if venueID != "" {
		key = "venue:" + venueID
	}
	if err := f.inventoryErr[key]; err != nil {
		return nil, err
	}
	return append([]models.InventoryTag(nil), f.inventory[key]...), nil
}

func (f *fakePropertyProv) GetAuthorizedInventory(ctx context.Context, token, _, _ string) ([]models.InventoryTag, error) {
	f.mu.Lock()
	f.inventoryCalls++
	f.mu.Unlock()
	if f.inventoryDelay > 0 {
		select {
		case <-time.After(f.inventoryDelay):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}

	inventory := f.inventory
	if scoped, ok := f.inventoryByToken[token]; ok {
		inventory = scoped
	}
	keys := make([]string, 0, len(inventory))
	for _, err := range f.inventoryErr {
		if err != nil {
			return nil, err
		}
	}
	for key := range inventory {
		keys = append(keys, key)
	}
	sort.Strings(keys)

	all := make([]models.InventoryTag, 0)
	for _, key := range keys {
		if err := f.inventoryErr[key]; err != nil {
			return nil, err
		}
		for _, original := range inventory[key] {
			tag := original
			// Older fixtures grouped inventory by scope instead of populating the
			// OWPROV placement fields. Preserve their intent while exercising the
			// new complete-authorized-inventory contract.
			if strings.HasPrefix(key, "entity:") && tag.Entity == "" && tag.Venue == "" {
				tag.Entity = strings.TrimPrefix(key, "entity:")
			}
			if strings.HasPrefix(key, "venue:") && tag.Venue == "" {
				tag.Venue = strings.TrimPrefix(key, "venue:")
			}
			all = append(all, tag)
		}
	}
	return all, nil
}

type fakePropertyGW struct {
	statuses    []models.GatewayDeviceStatus
	err         error
	errorsBySN  map[string]error
	mu          sync.Mutex
	calls       int
	requests    [][]string
	inFlight    int
	maxInFlight int
	delay       time.Duration
}

func testDeviceStatusUpdate(eventType, serial string, connected *bool, sanity *float64, ipAddress string) DeviceStatusUpdate {
	return DeviceStatusUpdate{
		EventType: eventType, SerialNumber: serial, Connected: connected,
		Sanity: sanity, IPAddress: ipAddress, ObservedAt: time.Now().Truncate(time.Second), SourceTimestampValid: true,
	}
}

func (f *fakePropertyGW) GetDevicesStatus(ctx context.Context, serials []string, _ string, _ string, _ string) ([]models.GatewayDeviceStatus, error) {
	f.mu.Lock()
	f.calls++
	f.requests = append(f.requests, append([]string(nil), serials...))
	f.inFlight++
	if f.inFlight > f.maxInFlight {
		f.maxInFlight = f.inFlight
	}
	f.mu.Unlock()
	defer func() {
		f.mu.Lock()
		f.inFlight--
		f.mu.Unlock()
	}()
	if f.delay > 0 {
		select {
		case <-time.After(f.delay):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	for _, serial := range serials {
		if err := f.errorsBySN[normalizeSerial(serial)]; err != nil {
			return nil, err
		}
	}
	return append([]models.GatewayDeviceStatus(nil), f.statuses...), f.err
}

func TestPropertyTreeFlattensAssignedScopesWrapper(t *testing.T) {
	service := NewPropertyService(&fakePropertyProv{tree: &models.OWProvTreeNode{
		Type: "entity", Name: "Assigned Scopes", UUID: "0000-0000-0000",
		Children: []models.OWProvTreeNode{{Type: "entity", Name: "Property A", UUID: "property-a"}},
		Venues:   []models.OWProvTreeNode{{Type: "venue", Name: "Venue B", UUID: "venue-b"}},
	}}, &fakePropertyGW{})

	tree, err := service.GetTree(context.Background(), "token", "req", "corr")
	if err != nil {
		t.Fatalf("GetTree returned error: %v", err)
	}
	if len(tree.Nodes) != 2 {
		t.Fatalf("expected 2 real roots, got %d", len(tree.Nodes))
	}
	if tree.Nodes[0].Type != "property" || tree.Nodes[1].Type != "venue" {
		t.Fatalf("unexpected normalized types: %+v", tree.Nodes)
	}
	for _, node := range tree.Nodes {
		if node.ID == "0000-0000-0000" {
			t.Fatal("synthetic Assigned Scopes wrapper must not be selectable")
		}
	}
}

func TestPropertyServiceStatusShardConfiguration(t *testing.T) {
	configured := NewPropertyServiceWithConfig(
		&fakePropertyProv{},
		&fakePropertyGW{},
		PropertyServiceConfig{StatusCacheShards: 128},
	).(*propertyService)
	if len(configured.statusShards) != 128 {
		t.Fatalf("expected 128 configured status shards, got %d", len(configured.statusShards))
	}

}

func TestPropertyTreeResponseOmitsDeviceSerials(t *testing.T) {
	service := NewPropertyService(&fakePropertyProv{tree: &models.OWProvTreeNode{
		Type: "entity", Name: "Property A", UUID: "property-a", Devices: []string{"sensitive-serial"},
		Venues: []models.OWProvTreeNode{{
			Type: "venue", Name: "Venue A", UUID: "venue-a", Devices: []string{"nested-sensitive-serial"},
		}},
	}}, &fakePropertyGW{})

	tree, err := service.GetTree(context.Background(), "token", "req", "corr")
	if err != nil {
		t.Fatalf("GetTree returned error: %v", err)
	}
	payload, err := json.Marshal(tree)
	if err != nil {
		t.Fatalf("marshal tree response: %v", err)
	}
	serialized := string(payload)
	if strings.Contains(serialized, "devices") || strings.Contains(serialized, "sensitive-serial") {
		t.Fatalf("structural tree exposed Device inventory: %s", serialized)
	}
	if len(tree.Nodes) != 1 || len(tree.Nodes[0].Devices) != 0 || len(tree.Nodes[0].Children[0].Devices) != 0 {
		t.Fatalf("structural tree must discard embedded Device serials: %+v", tree.Nodes)
	}
}

func TestPropertyPortfolioSummarizesEveryHierarchyRowInOneSnapshot(t *testing.T) {
	service := NewPropertyService(&fakePropertyProv{
		tree: &models.OWProvTreeNode{
			Type: "entity", Name: "Property A", UUID: "property-a",
			Venues: []models.OWProvTreeNode{{
				Type: "venue", Name: "Lobby", UUID: "venue-a",
				Children: []models.OWProvTreeNode{{Type: "venue", Name: "Reception", UUID: "venue-b"}},
			}},
		},
		inventory: map[string][]models.InventoryTag{
			"entity:property-a": {{SerialNumber: "aa"}},
			"venue:venue-a":     {{SerialNumber: "bb"}},
			"venue:venue-b":     {{SerialNumber: "cc"}},
		},
	}, &fakePropertyGW{statuses: []models.GatewayDeviceStatus{
		{SerialNumber: "aa", Connected: true},
		{SerialNumber: "bb", Connected: true},
		{SerialNumber: "cc", Connected: false},
	}})

	portfolio, err := service.GetPortfolio(context.Background(), "token", "req", "corr")
	if err != nil {
		t.Fatalf("GetPortfolio returned error: %v", err)
	}
	if portfolio.PropertyCount != 1 || portfolio.VenueCount != 2 || portfolio.NestedVenueCount != 1 {
		t.Fatalf("unexpected scope counts: %+v", portfolio)
	}
	if portfolio.Summary.TotalDevices != 3 || portfolio.Summary.OnlineDevices != 2 || portfolio.Summary.OfflineDevices != 1 {
		t.Fatalf("unexpected portfolio summary: %+v", portfolio.Summary)
	}
	root := portfolio.Nodes[0]
	if root.Summary == nil || root.Summary.TotalDevices != 3 || root.Children[0].Summary == nil || root.Children[0].Summary.TotalDevices != 2 {
		t.Fatalf("expected recursive row summaries, got %+v", root)
	}
}

func TestPropertyMapReturnsDirectDevicesWithFactualAvailability(t *testing.T) {
	healthySanity := 97.0
	lowSanity := 65.0
	service := NewPropertyService(&fakePropertyProv{
		tree: &models.OWProvTreeNode{
			Type: "entity", Name: "Property A", UUID: "property-a",
			Venues: []models.OWProvTreeNode{{Type: "venue", Name: "Lobby", UUID: "venue-a"}},
		},
		inventory: map[string][]models.InventoryTag{
			"entity:property-a": {{SerialNumber: "property-device", Name: "Property AP"}},
			"venue:venue-a":     {{SerialNumber: "venue-device", Name: "Venue AP"}},
		},
	}, &fakePropertyGW{statuses: []models.GatewayDeviceStatus{
		{SerialNumber: "property-device", Connected: true, Sanity: &healthySanity},
		{SerialNumber: "venue-device", Connected: false, Sanity: &lowSanity},
	}})

	result, err := service.GetMap(context.Background(), "token", "req", "corr")
	if err != nil {
		t.Fatalf("GetMap returned error: %v", err)
	}
	if len(result.Nodes) != 1 || len(result.Nodes[0].Devices) != 1 || len(result.Nodes[0].Children) != 1 {
		t.Fatalf("unexpected map hierarchy: %+v", result)
	}
	if got := result.Nodes[0].Devices[0]; got.SerialNumber != "property-device" || got.Name != "Property AP" || got.Availability != "online" || got.Sanity == nil || *got.Sanity != healthySanity {
		t.Fatalf("unexpected Property Device projection: %+v", got)
	}
	if got := result.Nodes[0].Children[0].Devices[0]; got.SerialNumber != "venue-device" || got.Name != "Venue AP" || got.Availability != "offline" || got.Sanity == nil || *got.Sanity != lowSanity {
		t.Fatalf("unexpected Venue Device projection: %+v", got)
	}
}

func TestScopedDevicesFiltersAttentionReasonsBeforePagination(t *testing.T) {
	lowSanity := 45.0
	healthySanity := 96.0
	service := NewPropertyService(&fakePropertyProv{
		tree: &models.OWProvTreeNode{Type: "entity", Name: "Property A", UUID: "property-a"},
		inventory: map[string][]models.InventoryTag{
			"entity:property-a": {
				{SerialNumber: "low", Name: "Low Sanity AP"},
				{SerialNumber: "missing", Name: "Missing Sanity AP"},
				{SerialNumber: "offline", Name: "Offline AP"},
				{SerialNumber: "healthy", Name: "Healthy AP"},
			},
		},
	}, &fakePropertyGW{statuses: []models.GatewayDeviceStatus{
		{SerialNumber: "low", Connected: true, Sanity: &lowSanity},
		{SerialNumber: "missing", Connected: true},
		{SerialNumber: "offline", Connected: false},
		{SerialNumber: "healthy", Connected: true, Sanity: &healthySanity},
	}})

	low, err := service.GetDevices(context.Background(), "property", "property-a", "token", "req", "corr", models.ScopedDevicesQuery{PageSize: 25, Attention: "low-sanity"})
	if err != nil || low.TotalCount != 1 || low.Devices[0].SerialNumber != "low" {
		t.Fatalf("expected only the online low-sanity Device, result=%+v err=%v", low, err)
	}
	missing, err := service.GetDevices(context.Background(), "property", "property-a", "token", "req", "corr", models.ScopedDevicesQuery{PageSize: 25, Attention: "sanity-unavailable"})
	if err != nil || missing.TotalCount != 1 || missing.Devices[0].SerialNumber != "missing" {
		t.Fatalf("expected only the online Device with unavailable sanity, result=%+v err=%v", missing, err)
	}
}

func TestPropertyOverviewReportsFailedStatusAsUnknown(t *testing.T) {
	service := NewPropertyService(&fakePropertyProv{
		tree: &models.OWProvTreeNode{Type: "entity", Name: "Property A", UUID: "property-a"},
		inventory: map[string][]models.InventoryTag{
			"entity:property-a": {{SerialNumber: "aa"}, {SerialNumber: "bb"}},
		},
	}, &fakePropertyGW{err: errors.New("owgw unavailable")})

	overview, err := service.GetOverview(context.Background(), "property", "property-a", "token", "req", "corr")
	if err != nil {
		t.Fatalf("GetOverview returned error: %v", err)
	}
	if overview.Summary.OfflineDevices != 0 || overview.Summary.UnknownDevices != 2 {
		t.Fatalf("failed status fetch must be unknown, not offline: %+v", overview.Summary)
	}
	if !overview.DataQuality.Partial || overview.DataQuality.State != "partial" {
		t.Fatalf("expected partial data quality, got %+v", overview.DataQuality)
	}
}

func TestScopedDevicesIncludesDescendantsAndFiltersBeforePagination(t *testing.T) {
	prov := &fakePropertyProv{
		tree: &models.OWProvTreeNode{
			Type: "entity", Name: "Property A", UUID: "property-a",
			Venues: []models.OWProvTreeNode{{Type: "venue", Name: "Venue A", UUID: "venue-a"}},
		},
		inventory: map[string][]models.InventoryTag{
			"entity:property-a": {{SerialNumber: "aa", Name: "Lobby AP", Entity: "property-a"}},
			"venue:venue-a":     {{SerialNumber: "bb", Name: "Suite AP", Venue: "venue-a"}},
		},
	}
	gw := &fakePropertyGW{
		statuses: []models.GatewayDeviceStatus{
			{SerialNumber: "aa", Connected: true},
			{SerialNumber: "bb", Connected: false},
		},
	}
	service := NewPropertyService(prov, gw)

	result, err := service.GetDevices(context.Background(), "property", "property-a", "token", "req", "corr", models.ScopedDevicesQuery{
		PageIndex: 0, PageSize: 1, Availability: "online",
	})
	if err != nil {
		t.Fatalf("GetDevices returned error: %v", err)
	}
	if result.TotalCount != 1 || len(result.Devices) != 1 || result.Devices[0].SerialNumber != "aa" {
		t.Fatalf("expected filtered online result before pagination, got %+v", result)
	}
	if result.Summary.TotalDevices != 2 {
		t.Fatalf("summary must represent complete unfiltered scope, got %+v", result.Summary)
	}
	if result.Summary.OnlineDevices != 1 || result.Summary.OfflineDevices != 1 || result.Summary.UnknownDevices != 0 {
		t.Fatalf("summary must contain factual availability counts: %+v", result.Summary)
	}
}

func TestPropertyDeviceItemReportsOfflineAvailability(t *testing.T) {
	item := propertyDeviceItem(models.InventoryTag{SerialNumber: "aa"}, map[string]models.GatewayDeviceStatus{
		"aa": {SerialNumber: "aa", Connected: false},
	})
	if item.Availability != "offline" || item.Connected || !item.StatusKnown {
		t.Fatalf("offline Device must expose only its factual availability, got %+v", item)
	}

	summary := summarize(map[string]string{"aa": "aa"}, map[string]models.GatewayDeviceStatus{
		"aa": {SerialNumber: "aa", Connected: false},
	})
	if summary.TotalDevices != 1 || summary.OfflineDevices != 1 || summary.OnlineDevices != 0 {
		t.Fatalf("scope must aggregate availability without inventing health, got %+v", summary)
	}
}

func TestScopedDevicesFiltersUnknownBeforePagination(t *testing.T) {
	service := NewPropertyService(&fakePropertyProv{
		tree: &models.OWProvTreeNode{
			Type: "entity", Name: "Property A", UUID: "property-a",
			Venues: []models.OWProvTreeNode{{Type: "venue", Name: "Venue A", UUID: "venue-a"}},
		},
		inventory: map[string][]models.InventoryTag{
			"entity:property-a": {
				{SerialNumber: "aa", Name: "Alpha", Entity: "property-a"},
				{SerialNumber: "cc", Name: "Charlie", Entity: "property-a"},
			},
			"venue:venue-a": {{SerialNumber: "bb", Name: "Bravo", Venue: "venue-a"}},
		},
	}, &fakePropertyGW{statuses: []models.GatewayDeviceStatus{
		{SerialNumber: "aa", Connected: true},
		{SerialNumber: "bb", Connected: false},
	}})

	result, err := service.GetDevices(context.Background(), "property", "property-a", "token", "req", "corr", models.ScopedDevicesQuery{
		PageIndex: 0, PageSize: 1, Availability: "unknown",
	})
	if err != nil {
		t.Fatalf("GetDevices returned error: %v", err)
	}
	if result.TotalCount != 1 || result.TotalPages != 1 || len(result.Devices) != 1 {
		t.Fatalf("expected one Unknown Device after complete-scope filtering, got %+v", result)
	}
	if result.Devices[0].SerialNumber != "cc" || result.Devices[0].Availability != "unknown" || result.Devices[0].StatusKnown {
		t.Fatalf("missing OWGW status must remain Unknown: %+v", result.Devices[0])
	}
}

func TestScopedDevicesRejectsIncompleteInventory(t *testing.T) {
	service := NewPropertyService(&fakePropertyProv{
		tree: &models.OWProvTreeNode{
			Type: "entity", Name: "Property A", UUID: "property-a",
			Venues: []models.OWProvTreeNode{{Type: "venue", Name: "Venue A", UUID: "venue-a"}},
		},
		inventory: map[string][]models.InventoryTag{
			"entity:property-a": {{SerialNumber: "aa", Name: "Alpha", Entity: "property-a"}},
		},
		inventoryErr: map[string]error{"venue:venue-a": errors.New("inventory page unavailable")},
	}, &fakePropertyGW{})

	result, err := service.GetDevices(context.Background(), "property", "property-a", "token", "req", "corr", models.ScopedDevicesQuery{
		PageIndex: 0, PageSize: 25,
	})
	if err == nil || result != nil {
		t.Fatalf("incomplete inventory must fail closed, result=%+v err=%v", result, err)
	}
}

func TestOperationalSnapshotInventoryDeadlineFailsClosedAndIsNotCached(t *testing.T) {
	if propertyAggregationTimeout != 10*time.Second {
		t.Fatalf("expected a 10-second aggregation timeout, got %s", propertyAggregationTimeout)
	}

	prov := &fakePropertyProv{
		tree:           &models.OWProvTreeNode{Type: "entity", Name: "Property A", UUID: "property-a"},
		inventory:      map[string][]models.InventoryTag{"entity:property-a": {{SerialNumber: "aa"}}},
		inventoryDelay: time.Second,
	}
	service := NewPropertyService(prov, &fakePropertyGW{})
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Millisecond)
	defer cancel()

	started := time.Now()
	result, err := service.GetPortfolio(ctx, "deadline-token", "req", "corr")
	if err == nil || result != nil {
		t.Fatalf("incomplete inventory must fail closed, result=%+v err=%v", result, err)
	}
	if time.Since(started) > 500*time.Millisecond {
		t.Fatalf("aggregation did not honor the caller deadline")
	}

	impl := service.(*propertyService)
	cacheKey := principalCacheKey("deadline-token")
	impl.projectionMu.RLock()
	cached := impl.projections[cacheKey]
	impl.projectionMu.RUnlock()
	if cached != nil {
		t.Fatal("incomplete inventory snapshot must not be cached")
	}
}

func TestOperationalSnapshotStatusDeadlineReturnsPartialUnknownData(t *testing.T) {
	prov := &fakePropertyProv{
		tree:      &models.OWProvTreeNode{Type: "entity", Name: "Property A", UUID: "property-a"},
		inventory: map[string][]models.InventoryTag{"entity:property-a": {{SerialNumber: "aa"}}},
	}
	service := NewPropertyService(prov, &fakePropertyGW{delay: time.Second})
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Millisecond)
	defer cancel()

	result, err := service.GetPortfolio(ctx, "status-deadline-token", "req", "corr")
	if err != nil {
		t.Fatalf("status timeout should return a partial snapshot: %v", err)
	}
	if result.DataQuality.State != "partial" || !result.DataQuality.Partial {
		t.Fatalf("expected partial data quality, got %+v", result.DataQuality)
	}
	if result.Summary.TotalDevices != 1 || result.Summary.UnknownDevices != 1 {
		t.Fatalf("missing timed-out status must remain Unknown: %+v", result.Summary)
	}
}

func TestOperationalSnapshotIsReusedAcrossPropertyEndpoints(t *testing.T) {
	prov := &fakePropertyProv{
		tree: &models.OWProvTreeNode{Type: "entity", Name: "Property A", UUID: "property-a"},
		inventory: map[string][]models.InventoryTag{
			"entity:property-a": {{SerialNumber: "aa", Name: "Lobby AP"}},
		},
	}
	gw := &fakePropertyGW{statuses: []models.GatewayDeviceStatus{{SerialNumber: "aa", Connected: true}}}
	service := NewPropertyService(prov, gw)
	ctx := context.Background()

	if _, err := service.GetPortfolio(ctx, "token-a", "req", "corr"); err != nil {
		t.Fatal(err)
	}
	if _, err := service.GetMap(ctx, "token-a", "req", "corr"); err != nil {
		t.Fatal(err)
	}
	if _, err := service.GetOverview(ctx, "property", "property-a", "token-a", "req", "corr"); err != nil {
		t.Fatal(err)
	}
	if _, err := service.GetDevices(ctx, "property", "property-a", "token-a", "req", "corr", models.ScopedDevicesQuery{PageSize: 25}); err != nil {
		t.Fatal(err)
	}

	prov.mu.Lock()
	treeCalls, inventoryCalls := prov.treeCalls, prov.inventoryCalls
	prov.mu.Unlock()
	gw.mu.Lock()
	statusCalls := gw.calls
	gw.mu.Unlock()
	if treeCalls != 1 || inventoryCalls != 1 || statusCalls != 1 {
		t.Fatalf("expected one shared snapshot load, tree=%d inventory=%d status=%d", treeCalls, inventoryCalls, statusCalls)
	}
}

func TestScopedSnapshotRequestsOnlySelectedScopeStatuses(t *testing.T) {
	prov := &fakePropertyProv{
		tree: &models.OWProvTreeNode{
			Type: "entity", Name: "Property A", UUID: "property-a",
			Venues: []models.OWProvTreeNode{
				{Type: "venue", Name: "Venue A", UUID: "venue-a"},
				{Type: "venue", Name: "Venue B", UUID: "venue-b"},
			},
		},
		inventory: map[string][]models.InventoryTag{
			"venue:venue-a": {{SerialNumber: "aa", Name: "Venue A AP"}},
			"venue:venue-b": {{SerialNumber: "bb", Name: "Venue B AP"}},
		},
	}
	gw := &fakePropertyGW{
		statuses: []models.GatewayDeviceStatus{
			{SerialNumber: "aa", Connected: true},
			{SerialNumber: "bb", Connected: false},
		},
		errorsBySN: map[string]error{"bb": errors.New("unrelated Venue B unavailable")},
	}
	service := NewPropertyService(prov, gw)

	result, err := service.GetDevices(context.Background(), "venue", "venue-a", "token", "req", "corr", models.ScopedDevicesQuery{PageSize: 25})
	if err != nil {
		t.Fatal(err)
	}
	if result.TotalCount != 1 || len(result.Devices) != 1 || result.Devices[0].SerialNumber != "aa" {
		t.Fatalf("unexpected scoped Devices response: %+v", result)
	}
	if result.DataQuality.State != "complete" || result.DataQuality.Partial {
		t.Fatalf("unrelated scope failure contaminated selected scope quality: %+v", result.DataQuality)
	}

	gw.mu.Lock()
	requests := append([][]string(nil), gw.requests...)
	gw.mu.Unlock()
	if len(requests) != 1 || len(requests[0]) != 1 || requests[0][0] != "aa" {
		t.Fatalf("scoped request fetched unrelated Device statuses: %+v", requests)
	}
}

func TestScopedSnapshotRejectsUnauthorizedScopeBeforeOWGW(t *testing.T) {
	prov := &fakePropertyProv{
		tree: &models.OWProvTreeNode{Type: "entity", Name: "Property A", UUID: "property-a"},
		inventory: map[string][]models.InventoryTag{
			"entity:property-a": {{SerialNumber: "aa", Name: "Property A AP"}},
		},
	}
	gw := &fakePropertyGW{statuses: []models.GatewayDeviceStatus{{SerialNumber: "aa", Connected: true}}}
	service := NewPropertyService(prov, gw)

	result, err := service.GetDevices(context.Background(), "venue", "unauthorized-venue", "token", "req", "corr", models.ScopedDevicesQuery{PageSize: 25})
	if result != nil || err == nil {
		t.Fatalf("unauthorized scope must fail: result=%+v err=%v", result, err)
	}
	var apiErr models.ApiError
	if !errors.As(err, &apiErr) || apiErr.ErrorCode != 404 {
		t.Fatalf("unauthorized scope returned unexpected error: %v", err)
	}

	gw.mu.Lock()
	statusCalls := gw.calls
	gw.mu.Unlock()
	if statusCalls != 0 {
		t.Fatalf("unauthorized scope reached OWGW %d times", statusCalls)
	}
}

func TestOperationalSnapshotSingleflightAndPrincipalIsolation(t *testing.T) {
	prov := &fakePropertyProv{
		tree:      &models.OWProvTreeNode{Type: "entity", Name: "Property A", UUID: "property-a"},
		inventory: map[string][]models.InventoryTag{"entity:property-a": {{SerialNumber: "aa"}}},
		delay:     15 * time.Millisecond,
	}
	gw := &fakePropertyGW{
		statuses: []models.GatewayDeviceStatus{{SerialNumber: "aa", Connected: true}},
		delay:    15 * time.Millisecond,
	}
	service := NewPropertyService(prov, gw)
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := service.GetPortfolio(context.Background(), "token-a", "req", "corr"); err != nil {
				t.Errorf("GetPortfolio: %v", err)
			}
		}()
	}
	wg.Wait()
	prov.mu.Lock()
	firstPrincipalTreeCalls := prov.treeCalls
	prov.mu.Unlock()
	gw.mu.Lock()
	firstPrincipalStatusCalls := gw.calls
	gw.mu.Unlock()
	if firstPrincipalTreeCalls != 1 || firstPrincipalStatusCalls != 1 {
		t.Fatalf("singleflight did not coalesce requests: tree=%d status=%d", firstPrincipalTreeCalls, firstPrincipalStatusCalls)
	}

	if _, err := service.GetPortfolio(context.Background(), "token-b", "req", "corr"); err != nil {
		t.Fatal(err)
	}
	prov.mu.Lock()
	totalTreeCalls := prov.treeCalls
	prov.mu.Unlock()
	gw.mu.Lock()
	totalStatusCalls := gw.calls
	gw.mu.Unlock()
	if totalTreeCalls != 2 || totalStatusCalls != 1 {
		t.Fatalf("expected isolated authorization projections and shared status data: tree=%d status=%d", totalTreeCalls, totalStatusCalls)
	}
}

func TestProjectionSingleflightWaitRespectsCallerCancellation(t *testing.T) {
	prov := &fakePropertyProv{
		tree:      &models.OWProvTreeNode{Type: "entity", Name: "Property A", UUID: "property-a"},
		inventory: map[string][]models.InventoryTag{"entity:property-a": {{SerialNumber: "aa"}}},
		delay:     150 * time.Millisecond,
	}
	service := NewPropertyService(prov, &fakePropertyGW{statuses: []models.GatewayDeviceStatus{{SerialNumber: "aa", Connected: true}}})
	ownerDone := make(chan error, 1)
	go func() {
		_, err := service.GetPortfolio(context.Background(), "shared-token", "owner", "owner-corr")
		ownerDone <- err
	}()

	deadline := time.Now().Add(time.Second)
	for {
		prov.mu.Lock()
		started := prov.treeCalls > 0
		prov.mu.Unlock()
		if started {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("projection owner did not start")
		}
		time.Sleep(time.Millisecond)
	}

	waiterCtx, cancel := context.WithTimeout(context.Background(), 15*time.Millisecond)
	defer cancel()
	started := time.Now()
	result, err := service.GetPortfolio(waiterCtx, "shared-token", "waiter", "waiter-corr")
	if err == nil || result != nil {
		t.Fatalf("cancelled projection waiter must fail, result=%+v err=%v", result, err)
	}
	if elapsed := time.Since(started); elapsed > 100*time.Millisecond {
		t.Fatalf("projection waiter ignored its deadline: %s", elapsed)
	}
	if err := <-ownerDone; err != nil {
		t.Fatalf("projection owner failed: %v", err)
	}
}

func TestStatusSingleflightWaitRespectsCallerCancellation(t *testing.T) {
	prov := &fakePropertyProv{
		tree:      &models.OWProvTreeNode{Type: "entity", Name: "Property A", UUID: "property-a"},
		inventory: map[string][]models.InventoryTag{"entity:property-a": {{SerialNumber: "aa"}}},
	}
	gw := &fakePropertyGW{
		statuses: []models.GatewayDeviceStatus{{SerialNumber: "aa", Connected: true}},
		delay:    150 * time.Millisecond,
	}
	service := NewPropertyService(prov, gw)
	ownerDone := make(chan error, 1)
	go func() {
		_, err := service.GetPortfolio(context.Background(), "token-a", "owner", "owner-corr")
		ownerDone <- err
	}()

	deadline := time.Now().Add(time.Second)
	for {
		gw.mu.Lock()
		started := gw.calls > 0
		gw.mu.Unlock()
		if started {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("status owner did not start")
		}
		time.Sleep(time.Millisecond)
	}

	waiterCtx, cancel := context.WithTimeout(context.Background(), 15*time.Millisecond)
	defer cancel()
	started := time.Now()
	result, err := service.GetPortfolio(waiterCtx, "token-b", "waiter", "waiter-corr")
	if err != nil {
		t.Fatalf("status cancellation should return partial inventory data: %v", err)
	}
	if elapsed := time.Since(started); elapsed > 100*time.Millisecond {
		t.Fatalf("status waiter ignored its deadline: %s", elapsed)
	}
	if result.DataQuality.State != "partial" || !result.DataQuality.Partial {
		t.Fatalf("expected cancelled status wait to be partial: %+v", result.DataQuality)
	}
	if err := <-ownerDone; err != nil {
		t.Fatalf("status owner failed: %v", err)
	}
}

func TestSharedCachesNeverExpandAnotherPrincipalsAuthorizationProjection(t *testing.T) {
	prov := &fakePropertyProv{
		treesByToken: map[string]*models.OWProvTreeNode{
			"token-a": {Type: "entity", Name: "Property A", UUID: "property-a"},
			"token-b": {Type: "entity", Name: "Property B", UUID: "property-b"},
		},
		inventoryByToken: map[string]map[string][]models.InventoryTag{
			"token-a": {"entity:property-a": {{SerialNumber: "aa", Name: "AP A", Entity: "property-a"}}},
			"token-b": {"entity:property-b": {{SerialNumber: "bb", Name: "AP B", Entity: "property-b"}}},
		},
	}
	gw := &fakePropertyGW{statuses: []models.GatewayDeviceStatus{
		{SerialNumber: "aa", Connected: true},
		{SerialNumber: "bb", Connected: false},
	}}
	service := NewPropertyService(prov, gw)

	portfolioA, err := service.GetPortfolio(context.Background(), "token-a", "req-a", "corr-a")
	if err != nil {
		t.Fatal(err)
	}
	portfolioB, err := service.GetPortfolio(context.Background(), "token-b", "req-b", "corr-b")
	if err != nil {
		t.Fatal(err)
	}
	if len(portfolioA.Nodes) != 1 || portfolioA.Nodes[0].ID != "property-a" || portfolioA.Summary.TotalDevices != 1 || portfolioA.Summary.OnlineDevices != 1 {
		t.Fatalf("token A received an incorrect projection: %+v", portfolioA)
	}
	if len(portfolioB.Nodes) != 1 || portfolioB.Nodes[0].ID != "property-b" || portfolioB.Summary.TotalDevices != 1 || portfolioB.Summary.OfflineDevices != 1 {
		t.Fatalf("token B received an incorrect projection: %+v", portfolioB)
	}

	impl := service.(*propertyService)
	impl.projectionMu.RLock()
	projectionA := impl.projections[principalCacheKey("token-a")]
	projectionB := impl.projections[principalCacheKey("token-b")]
	_, aCanSeeB := projectionA.assignments["bb"]
	_, bCanSeeA := projectionB.assignments["aa"]
	impl.projectionMu.RUnlock()
	if aCanSeeB || bCanSeeA {
		t.Fatalf("shared data expanded a caller authorization projection: aCanSeeB=%t bCanSeeA=%t", aCanSeeB, bCanSeeA)
	}
}

func TestSharedInventoryTransferRefreshesStalePrincipalProjection(t *testing.T) {
	prov := &fakePropertyProv{
		treesByToken: map[string]*models.OWProvTreeNode{
			"token-a": {Type: "entity", Name: "Property A", UUID: "property-a"},
			"token-b": {Type: "entity", Name: "Property B", UUID: "property-b"},
		},
		inventoryByToken: map[string]map[string][]models.InventoryTag{
			"token-a": {"entity:property-a": {{ID: "inventory-1", SerialNumber: "aa", Name: "Old AP", Entity: "property-a"}}},
			"token-b": {"entity:property-b": {{ID: "inventory-1", SerialNumber: "aa", Name: "Transferred AP", Entity: "property-b"}}},
		},
	}
	service := NewPropertyService(prov, &fakePropertyGW{statuses: []models.GatewayDeviceStatus{{SerialNumber: "aa", Connected: true}}})
	ctx := context.Background()

	before, err := service.GetDevices(ctx, "property", "property-a", "token-a", "req-a", "corr-a", models.ScopedDevicesQuery{PageSize: 25})
	if err != nil || len(before.Devices) != 1 {
		t.Fatalf("warm old projection: result=%+v err=%v", before, err)
	}
	// OWPROV no longer authorizes token A for the transferred Device.
	prov.inventoryByToken["token-a"] = map[string][]models.InventoryTag{}
	if _, err := service.GetDevices(ctx, "property", "property-b", "token-b", "req-b", "corr-b", models.ScopedDevicesQuery{PageSize: 25}); err != nil {
		t.Fatalf("observe transferred inventory through token B: %v", err)
	}

	after, err := service.GetDevices(ctx, "property", "property-a", "token-a", "req-a2", "corr-a2", models.ScopedDevicesQuery{PageSize: 25})
	if err != nil {
		t.Fatalf("refresh stale token A projection: %v", err)
	}
	if after.TotalCount != 0 || len(after.Devices) != 0 {
		t.Fatalf("stale principal consumed transferred Device metadata: %+v", after)
	}
}

func TestSharedInventoryRejectsOlderStartedTransferRefreshCompletingLast(t *testing.T) {
	service := NewPropertyService(&fakePropertyProv{}, &fakePropertyGW{})
	impl := service.(*propertyService)
	base := time.Now().Add(-time.Second)
	newerStored := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(2)

	// Refresh B starts after A and observes the authoritative transfer to P2.
	go func() {
		defer wg.Done()
		impl.storeSharedInventory([]models.InventoryTag{{
			ID: "inventory-1", SerialNumber: "aa", Name: "Transferred AP", Entity: "property-p2",
		}}, base.Add(100*time.Millisecond), base.Add(200*time.Millisecond))
		close(newerStored)
	}()

	// Refresh A started first with P1, but its response completes after B.
	go func() {
		defer wg.Done()
		<-newerStored
		impl.storeSharedInventory([]models.InventoryTag{{
			ID: "inventory-1", SerialNumber: "aa", Name: "Stale AP", Entity: "property-p1",
		}}, base, base.Add(300*time.Millisecond))
	}()
	wg.Wait()

	impl.inventoryMu.Lock()
	entry := impl.inventory["aa"]
	impl.inventoryMu.Unlock()
	if entry.scopeKey != "property:property-p2" || entry.tag.Name != "Transferred AP" {
		t.Fatalf("older refresh overwrote transferred inventory assignment: %+v", entry)
	}
	if !entry.refreshStartedAt.Equal(base.Add(100 * time.Millisecond)) {
		t.Fatalf("newer refresh ordering marker was not retained: %+v", entry)
	}

	staleProjection := &authorizationProjection{assignments: map[string]scopeAssignment{
		"aa": {scopeKey: "property:property-p1", recordID: "inventory-1"},
	}}
	if inventory, err := impl.materializeInventory(staleProjection); err == nil || inventory != nil {
		t.Fatalf("stale P1 projection must fail closed against authoritative P2 cache: inventory=%+v err=%v", inventory, err)
	}

	currentProjection := &authorizationProjection{assignments: map[string]scopeAssignment{
		"aa": {entityID: "property-p2", scopeKey: "property:property-p2", recordID: "inventory-1"},
	}}
	inventory, err := impl.materializeInventory(currentProjection)
	if err != nil || inventory["aa"].Entity != "property-p2" {
		t.Fatalf("current P2 projection did not materialize: inventory=%+v err=%v", inventory, err)
	}
}

func TestEvictOldestSharedInventoryRemovesOverflowInOnePass(t *testing.T) {
	base := time.Date(2026, time.December, 1, 12, 0, 0, 0, time.UTC)
	entries := map[string]sharedInventoryEntry{
		"oldest": {lastUsed: base},
		"older":  {lastUsed: base.Add(time.Minute)},
		"recent": {lastUsed: base.Add(2 * time.Minute)},
		"newest": {lastUsed: base.Add(3 * time.Minute)},
	}

	evictOldestSharedInventory(entries, 2)

	if len(entries) != 2 {
		t.Fatalf("unexpected inventory size after eviction: got %d want 2", len(entries))
	}
	if _, ok := entries["oldest"]; ok {
		t.Fatal("oldest inventory entry was not evicted")
	}
	if _, ok := entries["older"]; ok {
		t.Fatal("second-oldest inventory entry was not evicted")
	}
	if _, ok := entries["recent"]; !ok {
		t.Fatal("recent inventory entry was incorrectly evicted")
	}
	if _, ok := entries["newest"]; !ok {
		t.Fatal("newest inventory entry was incorrectly evicted")
	}
}

func TestSharedInventorySameScopeMetadataUpdateRemainsReusable(t *testing.T) {
	tree := &models.OWProvTreeNode{Type: "entity", Name: "Property A", UUID: "property-a"}
	prov := &fakePropertyProv{
		treesByToken: map[string]*models.OWProvTreeNode{"token-a": tree, "token-b": tree},
		inventoryByToken: map[string]map[string][]models.InventoryTag{
			"token-a": {"entity:property-a": {{ID: "inventory-1", SerialNumber: "aa", Name: "Old name", Entity: "property-a"}}},
			"token-b": {"entity:property-a": {{ID: "inventory-1", SerialNumber: "aa", Name: "New name", Entity: "property-a"}}},
		},
	}
	service := NewPropertyService(prov, &fakePropertyGW{statuses: []models.GatewayDeviceStatus{{SerialNumber: "aa", Connected: true}}})
	ctx := context.Background()
	query := models.ScopedDevicesQuery{PageSize: 25}

	if _, err := service.GetDevices(ctx, "property", "property-a", "token-a", "req-a", "corr-a", query); err != nil {
		t.Fatal(err)
	}
	if _, err := service.GetDevices(ctx, "property", "property-a", "token-b", "req-b", "corr-b", query); err != nil {
		t.Fatal(err)
	}
	result, err := service.GetDevices(ctx, "property", "property-a", "token-a", "req-a2", "corr-a2", query)
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Devices) != 1 || result.Devices[0].Name != "New name" {
		t.Fatalf("same-scope metadata update was not reused: %+v", result.Devices)
	}
	prov.mu.Lock()
	inventoryCalls := prov.inventoryCalls
	prov.mu.Unlock()
	if inventoryCalls != 2 {
		t.Fatalf("same-scope metadata update unnecessarily refreshed token A: calls=%d", inventoryCalls)
	}
}

func TestSharedInventoryRecordRecreationRefreshesProjection(t *testing.T) {
	tree := &models.OWProvTreeNode{Type: "entity", Name: "Property A", UUID: "property-a"}
	prov := &fakePropertyProv{
		treesByToken: map[string]*models.OWProvTreeNode{"token-a": tree, "token-b": tree},
		inventoryByToken: map[string]map[string][]models.InventoryTag{
			"token-a": {"entity:property-a": {{ID: "inventory-old", SerialNumber: "aa", Name: "Old record", Entity: "property-a"}}},
			"token-b": {"entity:property-a": {{ID: "inventory-new", SerialNumber: "aa", Name: "New record", Entity: "property-a"}}},
		},
	}
	service := NewPropertyService(prov, &fakePropertyGW{statuses: []models.GatewayDeviceStatus{{SerialNumber: "aa", Connected: true}}})
	ctx := context.Background()
	query := models.ScopedDevicesQuery{PageSize: 25}

	if _, err := service.GetDevices(ctx, "property", "property-a", "token-a", "req-a", "corr-a", query); err != nil {
		t.Fatal(err)
	}
	prov.inventoryByToken["token-a"] = prov.inventoryByToken["token-b"]
	if _, err := service.GetDevices(ctx, "property", "property-a", "token-b", "req-b", "corr-b", query); err != nil {
		t.Fatal(err)
	}
	result, err := service.GetDevices(ctx, "property", "property-a", "token-a", "req-a2", "corr-a2", query)
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Devices) != 1 || result.Devices[0].Name != "New record" {
		t.Fatalf("recreated inventory record did not refresh the stale projection: %+v", result.Devices)
	}
}

func TestSharedInventoryAssignmentMismatchFailsClosedWhenRefreshFails(t *testing.T) {
	prov := &fakePropertyProv{
		treesByToken: map[string]*models.OWProvTreeNode{
			"token-a": {Type: "entity", Name: "Property A", UUID: "property-a"},
			"token-b": {Type: "entity", Name: "Property B", UUID: "property-b"},
		},
		inventoryByToken: map[string]map[string][]models.InventoryTag{
			"token-a": {"entity:property-a": {{ID: "inventory-1", SerialNumber: "aa", Name: "Old AP", Entity: "property-a"}}},
			"token-b": {"entity:property-b": {{ID: "inventory-1", SerialNumber: "aa", Name: "Transferred AP", Entity: "property-b"}}},
		},
	}
	service := NewPropertyService(prov, &fakePropertyGW{statuses: []models.GatewayDeviceStatus{{SerialNumber: "aa", Connected: true}}})
	ctx := context.Background()
	query := models.ScopedDevicesQuery{PageSize: 25}
	if _, err := service.GetDevices(ctx, "property", "property-a", "token-a", "req-a", "corr-a", query); err != nil {
		t.Fatal(err)
	}
	if _, err := service.GetDevices(ctx, "property", "property-b", "token-b", "req-b", "corr-b", query); err != nil {
		t.Fatal(err)
	}
	prov.inventoryErr = map[string]error{"refresh": errors.New("OWPROV unavailable")}

	result, err := service.GetDevices(ctx, "property", "property-a", "token-a", "req-a2", "corr-a2", query)
	if err == nil || result != nil {
		t.Fatalf("assignment mismatch must fail closed when refresh fails: result=%+v err=%v", result, err)
	}
}

func TestOWGWStatusConcurrencyIsBoundedAcrossPrincipals(t *testing.T) {
	const (
		principalCount = 10
		deviceCount    = 1_000
	)
	inventory := make([]models.InventoryTag, deviceCount)
	statuses := make([]models.GatewayDeviceStatus, deviceCount)
	for i := range inventory {
		inventory[i] = models.InventoryTag{SerialNumber: fmt.Sprintf("device-%04d", i)}
		statuses[i] = models.GatewayDeviceStatus{SerialNumber: inventory[i].SerialNumber, Connected: true}
	}
	prov := &fakePropertyProv{
		tree:      &models.OWProvTreeNode{Type: "entity", Name: "Property A", UUID: "property-a"},
		inventory: map[string][]models.InventoryTag{"entity:property-a": inventory},
	}
	gw := &fakePropertyGW{statuses: statuses, delay: 5 * time.Millisecond}
	service := NewPropertyService(prov, gw)

	var wg sync.WaitGroup
	for i := 0; i < principalCount; i++ {
		wg.Add(1)
		go func(index int) {
			defer wg.Done()
			token := fmt.Sprintf("token-%d", index)
			if _, err := service.GetPortfolio(context.Background(), token, "req", "corr"); err != nil {
				t.Errorf("GetPortfolio(%s): %v", token, err)
			}
		}(i)
	}
	wg.Wait()

	gw.mu.Lock()
	calls, maxInFlight := gw.calls, gw.maxInFlight
	gw.mu.Unlock()
	expectedCalls := deviceCount / propertyStatusBatchSize
	if calls != expectedCalls {
		t.Fatalf("expected %d OWGW batches, got %d", expectedCalls, calls)
	}
	if maxInFlight > propertyOWGWConcurrency {
		t.Fatalf("global OWGW concurrency exceeded %d: observed %d", propertyOWGWConcurrency, maxInFlight)
	}
	if maxInFlight < 2 {
		t.Fatalf("test did not exercise concurrent OWGW calls: observed %d", maxInFlight)
	}
}

func TestKafkaStatusPatchesDoNotOverwriteAbsentFields(t *testing.T) {
	sanity := 95.0
	prov := &fakePropertyProv{
		tree:      &models.OWProvTreeNode{Type: "entity", Name: "Property A", UUID: "property-a"},
		inventory: map[string][]models.InventoryTag{"entity:property-a": {{SerialNumber: "aa"}}},
	}
	service := NewPropertyService(prov, &fakePropertyGW{statuses: []models.GatewayDeviceStatus{{SerialNumber: "aa", Connected: true, Sanity: &sanity}}})
	ctx := context.Background()
	if _, err := service.GetMap(ctx, "token", "req", "corr"); err != nil {
		t.Fatal(err)
	}

	service.UpdateDeviceStatus(testDeviceStatusUpdate("state", "aa", nil, nil, ""))
	result, err := service.GetMap(ctx, "token", "req", "corr")
	if err != nil {
		t.Fatal(err)
	}
	device := result.Nodes[0].Devices[0]
	if device.Availability != "online" || device.Sanity == nil || *device.Sanity != sanity {
		t.Fatalf("state event overwrote cached availability or sanity: %+v", device)
	}

	service.UpdateDeviceStatus(testDeviceStatusUpdate("healthcheck", "aa", nil, nil, ""))
	result, err = service.GetMap(ctx, "token", "req", "corr")
	if err != nil {
		t.Fatal(err)
	}
	if result.Nodes[0].Devices[0].Sanity != nil {
		t.Fatalf("healthcheck without sanity must clear the cached measurement: %+v", result.Nodes[0].Devices[0])
	}
}

func TestKafkaSourceTimestampsOrderFieldsAndKeepIngestionTimeSeparate(t *testing.T) {
	service := NewPropertyService(&fakePropertyProv{}, &fakePropertyGW{})
	impl := service.(*propertyService)
	base := time.Now().Add(-time.Hour).Truncate(time.Second)
	older := base
	newer := base.Add(time.Minute)
	ingestionStarted := time.Now()

	disconnected := false
	service.UpdateDeviceStatus(DeviceStatusUpdate{
		EventType: "connection", SerialNumber: "aa", Connected: &disconnected,
		IPAddress: "192.0.2.20", ObservedAt: newer, SourceTimestampValid: true,
	})
	newSanity := 95.0
	service.UpdateDeviceStatus(DeviceStatusUpdate{
		EventType: "healthcheck", SerialNumber: "aa", Sanity: &newSanity,
		ObservedAt: newer, SourceTimestampValid: true,
	})

	connected := true
	service.UpdateDeviceStatus(DeviceStatusUpdate{
		EventType: "connection", SerialNumber: "aa", Connected: &connected,
		IPAddress: "192.0.2.10", ObservedAt: older, SourceTimestampValid: true,
	})
	oldSanity := 20.0
	service.UpdateDeviceStatus(DeviceStatusUpdate{
		EventType: "healthcheck", SerialNumber: "aa", Sanity: &oldSanity,
		ObservedAt: older, SourceTimestampValid: true,
	})

	shard := impl.statusShard("aa")
	shard.mu.RLock()
	entry := shard.entries["aa"]
	shard.mu.RUnlock()
	if entry.status.Connected || entry.status.IPAddress != "192.0.2.20" || entry.status.Sanity == nil || *entry.status.Sanity != newSanity {
		t.Fatalf("older Kafka events overwrote newer fields: %+v", entry)
	}
	if !entry.connectedAt.Equal(newer) || !entry.sanityAt.Equal(newer) || !entry.ipAddressAt.Equal(newer) {
		t.Fatalf("field source timestamps were not retained: %+v", entry)
	}
	if entry.lastUsed.Before(ingestionStarted) {
		t.Fatalf("cache eviction timestamp used source time instead of ingestion time: %+v", entry)
	}

	// Equal source timestamps use deterministic last-ingested behavior so two
	// legitimate changes within the source's one-second precision are not lost.
	service.UpdateDeviceStatus(DeviceStatusUpdate{
		EventType: "connection", SerialNumber: "aa", Connected: &connected,
		ObservedAt: newer, SourceTimestampValid: true,
	})
	shard.mu.RLock()
	entry = shard.entries["aa"]
	shard.mu.RUnlock()
	if !entry.status.Connected {
		t.Fatalf("equal-timestamp later event did not win: %+v", entry)
	}
}

func TestUntrustedKafkaTimestampCannotOverwriteTrustedField(t *testing.T) {
	service := NewPropertyService(&fakePropertyProv{}, &fakePropertyGW{})
	impl := service.(*propertyService)
	observedAt := time.Now().Add(-time.Minute).Truncate(time.Second)
	disconnected := false
	service.UpdateDeviceStatus(DeviceStatusUpdate{
		EventType: "connection", SerialNumber: "aa", Connected: &disconnected,
		ObservedAt: observedAt, SourceTimestampValid: true,
	})

	connected := true
	service.UpdateDeviceStatus(DeviceStatusUpdate{
		EventType: "connection", SerialNumber: "aa", Connected: &connected,
		ObservedAt: time.Now(), SourceTimestampValid: false,
	})
	shard := impl.statusShard("aa")
	shard.mu.RLock()
	trustedEntry := shard.entries["aa"]
	shard.mu.RUnlock()
	if trustedEntry.status.Connected || !trustedEntry.connectedAtTrusted {
		t.Fatalf("untrusted event overwrote trusted connection state: %+v", trustedEntry)
	}

	// An untrusted timestamp may initialize an otherwise unknown field; further
	// untrusted events are ordered by their local ingestion timestamps.
	service.UpdateDeviceStatus(DeviceStatusUpdate{
		EventType: "connection", SerialNumber: "bb", Connected: &connected,
		SourceTimestampValid: false,
	})
	shard = impl.statusShard("bb")
	shard.mu.RLock()
	untrustedEntry := shard.entries["bb"]
	shard.mu.RUnlock()
	if !untrustedEntry.known || !untrustedEntry.status.Connected || untrustedEntry.connectedAtTrusted {
		t.Fatalf("untrusted event did not deterministically initialize unknown state: %+v", untrustedEntry)
	}
}

func TestResourceTelemetryOrdersEachMeasurementIndependently(t *testing.T) {
	service := NewPropertyService(&fakePropertyProv{}, &fakePropertyGW{})
	impl := service.(*propertyService)
	base := time.Now().Add(-time.Minute).UTC().Truncate(time.Second)
	memory, load, temperature := 25.0, 0.2, 45.0
	service.UpdateDeviceStatus(DeviceStatusUpdate{
		EventType: "state", SerialNumber: "aa", ObservedAt: base, SourceTimestampValid: true,
		MemoryUsed: &memory, Load: &load, Temperature: &temperature,
	})

	newMemory, invalidLoad := 60.0, math.NaN()
	memoryAt := base.Add(20 * time.Second)
	service.UpdateDeviceStatus(DeviceStatusUpdate{
		EventType: "state", SerialNumber: "aa", ObservedAt: memoryAt, SourceTimestampValid: true,
		MemoryUsed: &newMemory, Load: &invalidLoad,
	})
	entry := impl.statusShard("aa").entries["aa"]
	if !entry.memoryTelemetry.at.Equal(memoryAt) || !entry.loadTelemetry.at.Equal(base) || !entry.temperatureTelemetry.at.Equal(base) {
		t.Fatalf("partial state advanced the wrong timestamps: memory=%+v load=%+v temperature=%+v", entry.memoryTelemetry, entry.loadTelemetry, entry.temperatureTelemetry)
	}

	refreshStarted := base.Add(10 * time.Second)
	gatewayLoad := 0.0
	impl.mergeOWGWStatuses(map[string]models.GatewayDeviceStatus{
		"aa": {SerialNumber: "aa", Connected: true, MemoryUsed: &memory, Load: &gatewayLoad},
	}, refreshStarted, base.Add(25*time.Second))
	service.UpdateDeviceStatus(DeviceStatusUpdate{
		EventType: "state", SerialNumber: "aa", ObservedAt: base.Add(5 * time.Second), SourceTimestampValid: true,
		Load: &load,
	})
	entry = impl.statusShard("aa").entries["aa"]
	if entry.status.MemoryUsed == nil || *entry.status.MemoryUsed != newMemory || !entry.memoryTelemetry.at.Equal(memoryAt) {
		t.Fatalf("overlapping OWGW refresh overwrote newer Kafka memory: %+v", entry)
	}
	if entry.status.Load == nil || *entry.status.Load != gatewayLoad || !entry.loadTelemetry.at.Equal(refreshStarted) {
		t.Fatalf("OWGW load was blocked by newer memory or overwritten by older Kafka load: %+v", entry)
	}

	invalidMemory := math.Inf(1)
	impl.mergeOWGWStatuses(map[string]models.GatewayDeviceStatus{
		"aa": {SerialNumber: "aa", Connected: true, MemoryUsed: &invalidMemory},
	}, base.Add(30*time.Second), base.Add(31*time.Second))
	entry = impl.statusShard("aa").entries["aa"]
	if entry.status.MemoryUsed == nil || *entry.status.MemoryUsed != newMemory || !entry.memoryTelemetry.at.Equal(memoryAt) ||
		entry.status.Load == nil || *entry.status.Load != gatewayLoad || !entry.loadTelemetry.at.Equal(refreshStarted) {
		t.Fatalf("invalid or missing OWGW data replaced a cached measurement: %+v", entry)
	}
}

func TestKafkaTemperatureFallbackKeepsOriginalExpiry(t *testing.T) {
	service := NewPropertyService(&fakePropertyProv{}, &fakePropertyGW{})
	impl := service.(*propertyService)
	base := time.Now().Add(-2 * propertyMaxStaleAge).UTC().Truncate(time.Second)
	temperature, memory, load, gatewayTemperature := 45.0, 60.0, 0.2, 35.0
	service.UpdateDeviceStatus(DeviceStatusUpdate{
		EventType: "state", SerialNumber: "aa", ObservedAt: base, SourceTimestampValid: true,
		Temperature: &temperature,
	})
	expiredAt := base.Add(propertyMaxStaleAge)
	for _, pollTime := range []time.Time{base.Add(time.Second), expiredAt.Add(-time.Second)} {
		impl.mergeOWGWStatuses(map[string]models.GatewayDeviceStatus{
			"aa": {SerialNumber: "aa", Connected: true, MemoryUsed: &memory, Load: &load, Temperature: &gatewayTemperature},
		}, pollTime, pollTime)
		entry := impl.statusShard("aa").entries["aa"]
		if entry.status.Temperature == nil || *entry.status.Temperature != temperature || !entry.temperatureTelemetry.at.Equal(base) {
			t.Fatalf("OWGW poll changed the Kafka temperature or its timestamp: %+v", entry)
		}
	}

	impl.mergeOWGWStatuses(map[string]models.GatewayDeviceStatus{
		"aa": {SerialNumber: "aa", Connected: true},
	}, expiredAt, expiredAt)
	statuses, _, _, _, _ := impl.readStatusCache([]string{"aa"}, expiredAt)
	status := statuses["aa"]
	if status.Temperature != nil || status.MemoryUsed == nil || *status.MemoryUsed != memory || status.Load == nil || *status.Load != load {
		t.Fatalf("only the Kafka temperature should expire: %+v", status)
	}

	nextPoll := expiredAt.Add(time.Second)
	impl.mergeOWGWStatuses(map[string]models.GatewayDeviceStatus{
		"aa": {SerialNumber: "aa", Connected: true, Temperature: &gatewayTemperature},
	}, nextPoll, nextPoll)
	statuses, _, _, _, _ = impl.readStatusCache([]string{"aa"}, nextPoll)
	if got := statuses["aa"].Temperature; got == nil || *got != gatewayTemperature {
		t.Fatalf("expected OWGW temperature to replace the expired Kafka value, got %v", got)
	}
}

func TestKafkaAndOWGWFieldOrderingUsesObservationProvenance(t *testing.T) {
	service := NewPropertyService(&fakePropertyProv{}, &fakePropertyGW{})
	impl := service.(*propertyService)
	base := time.Now().Add(-time.Hour).Truncate(time.Second)
	refreshStarted := base.Add(2 * time.Minute)
	refreshCompleted := refreshStarted.Add(time.Second)

	impl.mergeOWGWStatuses(map[string]models.GatewayDeviceStatus{
		"aa": {SerialNumber: "aa", Connected: false},
	}, refreshStarted, refreshCompleted)
	olderConnected := true
	service.UpdateDeviceStatus(DeviceStatusUpdate{
		EventType: "connection", SerialNumber: "aa", Connected: &olderConnected,
		ObservedAt: base.Add(time.Minute), SourceTimestampValid: true,
	})
	shard := impl.statusShard("aa")
	shard.mu.RLock()
	entry := shard.entries["aa"]
	shard.mu.RUnlock()
	if entry.status.Connected {
		t.Fatalf("Kafka event older than OWGW refresh overwrote authoritative state: %+v", entry)
	}

	newerObservedAt := base.Add(3 * time.Minute)
	service.UpdateDeviceStatus(DeviceStatusUpdate{
		EventType: "connection", SerialNumber: "aa", Connected: &olderConnected,
		ObservedAt: newerObservedAt, SourceTimestampValid: true,
	})
	shard.mu.RLock()
	entry = shard.entries["aa"]
	shard.mu.RUnlock()
	if !entry.status.Connected || !entry.connectedAt.Equal(newerObservedAt) {
		t.Fatalf("Kafka event newer than OWGW refresh was not applied: %+v", entry)
	}

	service.UpdateDeviceStatus(DeviceStatusUpdate{
		EventType: "connection", SerialNumber: "bb", Connected: &olderConnected,
		ObservedAt: newerObservedAt, SourceTimestampValid: true,
	})
	impl.mergeOWGWStatuses(map[string]models.GatewayDeviceStatus{
		"bb": {SerialNumber: "bb", Connected: false},
	}, refreshStarted, refreshCompleted)
	shard = impl.statusShard("bb")
	shard.mu.RLock()
	entry = shard.entries["bb"]
	shard.mu.RUnlock()
	if !entry.status.Connected || !entry.connectedAt.Equal(newerObservedAt) {
		t.Fatalf("OWGW refresh overwrote a newer Kafka observation: %+v", entry)
	}
}

func TestHealthcheckUpdatesSanityWithoutChangingOfflineAvailability(t *testing.T) {
	service := NewPropertyService(&fakePropertyProv{}, &fakePropertyGW{})
	impl := service.(*propertyService)
	base := time.Now().Add(-time.Minute).Truncate(time.Second)
	disconnected := false
	service.UpdateDeviceStatus(DeviceStatusUpdate{
		EventType: "connection", SerialNumber: "aa", Connected: &disconnected,
		ObservedAt: base, SourceTimestampValid: true,
	})
	sanity := 97.0
	service.UpdateDeviceStatus(DeviceStatusUpdate{
		EventType: "healthcheck", SerialNumber: "aa", Sanity: &sanity,
		ObservedAt: base.Add(30 * time.Second), SourceTimestampValid: true,
	})

	statuses, missing, _, _, _ := impl.readStatusCache([]string{"aa"}, time.Now())
	status, ok := statuses["aa"]
	if !ok || status.Connected {
		t.Fatalf("healthcheck changed explicit Offline availability: %+v", statuses)
	}
	if status.Sanity == nil || *status.Sanity != sanity {
		t.Fatalf("healthcheck sanity was not retained while Offline: %+v", status)
	}
	if len(missing) != 1 {
		t.Fatalf("status without authoritative fetchedAt should still reconcile with OWGW: %v", missing)
	}
}

func TestSanityAndIPDoNotExtendConnectivityFreshness(t *testing.T) {
	service := NewPropertyService(&fakePropertyProv{}, &fakePropertyGW{})
	impl := service.(*propertyService)
	staleConnectionAt := time.Now().Add(-propertyMaxStaleAge - time.Second).Truncate(time.Second)
	connected := true
	service.UpdateDeviceStatus(DeviceStatusUpdate{
		EventType: "connection", SerialNumber: "aa", Connected: &connected,
		ObservedAt: staleConnectionAt, SourceTimestampValid: true,
	})
	sanity := 88.0
	service.UpdateDeviceStatus(testDeviceStatusUpdate("healthcheck", "aa", nil, &sanity, ""))
	service.UpdateDeviceStatus(testDeviceStatusUpdate("state", "aa", nil, nil, "192.0.2.10"))

	statuses, missing, _, _, _ := impl.readStatusCache([]string{"aa"}, time.Now())
	if _, exists := statuses["aa"]; exists {
		t.Fatalf("recent sanity/IP incorrectly extended stale connectivity: %+v", statuses["aa"])
	}
	if len(missing) != 1 || normalizeSerial(missing[0]) != "aa" {
		t.Fatalf("stale connectivity was not scheduled for OWGW reconciliation: %v", missing)
	}
}

func TestReadStatusCacheExpiresOperationalFieldsIndependently(t *testing.T) {
	service := NewPropertyService(&fakePropertyProv{}, &fakePropertyGW{})
	impl := service.(*propertyService)
	now := time.Now()
	sanity := 72.0
	certificateExpiry := now.Add(30 * 24 * time.Hour).Unix()
	shard := impl.statusShard("aa")
	shard.mu.Lock()
	shard.entries["aa"] = sharedStatusEntry{
		status: models.GatewayDeviceStatus{
			SerialNumber: "aa", Connected: true, Sanity: &sanity,
			IPAddress: "192.0.2.10", Firmware: "old-firmware", LastContact: "old-contact",
			CertificateExpiryDate: &certificateExpiry,
		},
		known:       true,
		connectedAt: now.Add(-time.Second),
		sanityAt:    now.Add(-propertyMaxStaleAge - time.Second),
		ipAddressAt: now.Add(-propertyMaxStaleAge - time.Second),
		fetchedAt:   now.Add(-propertyMaxStaleAge - time.Second),
		lastUsed:    now,
	}
	shard.mu.Unlock()

	statuses, missing, stale, _, _ := impl.readStatusCache([]string{"aa"}, now)
	status := statuses["aa"]
	if !status.Connected {
		t.Fatalf("fresh connectivity evidence was discarded: %+v", status)
	}
	if status.Sanity != nil || status.IPAddress != "" || status.Firmware != "" || status.CertificateExpiryDate != nil || status.LastContact != nil {
		t.Fatalf("expired operational fields remained visible: %+v", status)
	}
	if len(missing) != 1 || !stale {
		t.Fatalf("expired authoritative status was not scheduled for reconciliation: missing=%v stale=%t", missing, stale)
	}

	// Sanitization is response-only: the shared cache retains its values so a
	// concurrent newer field update can still be merged without destructive reads.
	shard.mu.RLock()
	cached := shard.entries["aa"]
	shard.mu.RUnlock()
	if cached.status.Sanity == nil || cached.status.IPAddress == "" || cached.status.Firmware == "" || cached.status.CertificateExpiryDate == nil || cached.status.LastContact == nil {
		t.Fatalf("read-time sanitization mutated the shared cache: %+v", cached.status)
	}

	// Kafka-maintained sanity and IP remain visible when independently fresh,
	// while OWGW-only firmware and last-contact stay expired.
	shard.mu.Lock()
	cached = shard.entries["aa"]
	cached.sanityAt = now.Add(-time.Second)
	cached.ipAddressAt = now.Add(-time.Second)
	shard.entries["aa"] = cached
	shard.mu.Unlock()
	statuses, _, _, _, _ = impl.readStatusCache([]string{"aa"}, now)
	status = statuses["aa"]
	if status.Sanity == nil || *status.Sanity != sanity || status.IPAddress != "192.0.2.10" {
		t.Fatalf("fresh independently maintained fields were removed: %+v", status)
	}
	if status.Firmware != "" || status.CertificateExpiryDate != nil || status.LastContact != nil {
		t.Fatalf("expired OWGW-only fields remained visible: %+v", status)
	}
}

func TestKafkaConnectionRecoversAuthorizedUnknownDevice(t *testing.T) {
	prov := &fakePropertyProv{
		tree:      &models.OWProvTreeNode{Type: "entity", Name: "Property A", UUID: "property-a"},
		inventory: map[string][]models.InventoryTag{"entity:property-a": {{SerialNumber: "aa"}}},
	}
	service := NewPropertyService(prov, &fakePropertyGW{})
	ctx := context.Background()

	result, err := service.GetMap(ctx, "token", "req", "corr")
	if err != nil {
		t.Fatal(err)
	}
	if got := result.Nodes[0].Devices[0].Availability; got != "unknown" {
		t.Fatalf("expected missing OWGW status to be Unknown, got %q", got)
	}

	connected := true
	service.UpdateDeviceStatus(testDeviceStatusUpdate("connection", "aa", &connected, nil, "192.0.2.10"))
	result, err = service.GetMap(ctx, "token", "req", "corr")
	if err != nil {
		t.Fatal(err)
	}
	if got := result.Nodes[0].Devices[0].Availability; got != "online" {
		t.Fatalf("expected connection event to recover Online availability, got %q", got)
	}

	connected = false
	service.UpdateDeviceStatus(testDeviceStatusUpdate("connection", "aa", &connected, nil, ""))
	result, err = service.GetMap(ctx, "token", "req", "corr")
	if err != nil {
		t.Fatal(err)
	}
	if got := result.Nodes[0].Devices[0].Availability; got != "offline" {
		t.Fatalf("expected disconnection event to recover Offline availability, got %q", got)
	}
}

func TestMissingOWGWStatusIsNegativeCachedForSixtySeconds(t *testing.T) {
	prov := &fakePropertyProv{
		tree:      &models.OWProvTreeNode{Type: "entity", Name: "Property A", UUID: "property-a"},
		inventory: map[string][]models.InventoryTag{"entity:property-a": {{SerialNumber: "aa"}}},
	}
	gw := &fakePropertyGW{}
	service := NewPropertyService(prov, gw)
	ctx := context.Background()

	first, err := service.GetMap(ctx, "token", "req-1", "corr-1")
	if err != nil {
		t.Fatal(err)
	}
	second, err := service.GetMap(ctx, "token", "req-2", "corr-2")
	if err != nil {
		t.Fatal(err)
	}
	gw.mu.Lock()
	callsWithinTTL := gw.calls
	gw.mu.Unlock()
	if callsWithinTTL != 1 {
		t.Fatalf("expected one OWGW request within negative-cache TTL, got %d", callsWithinTTL)
	}
	for _, result := range []*models.PropertyMapResponse{first, second} {
		if got := result.Nodes[0].Devices[0].Availability; got != "unknown" {
			t.Fatalf("negative-cached Device must remain Unknown, got %q", got)
		}
		if result.DataQuality.State != "partial" || !result.DataQuality.Partial {
			t.Fatalf("negative-cached omission must remain partial: %+v", result.DataQuality)
		}
	}

	impl := service.(*propertyService)
	shard := impl.statusShard("aa")
	shard.mu.Lock()
	entry := shard.entries["aa"]
	entry.missingAt = time.Now().Add(-propertyNegativeStatusTTL - time.Second)
	shard.entries["aa"] = entry
	shard.mu.Unlock()
	if _, err := service.GetMap(ctx, "token", "req-3", "corr-3"); err != nil {
		t.Fatal(err)
	}
	gw.mu.Lock()
	callsAfterTTL := gw.calls
	gw.mu.Unlock()
	if callsAfterTTL != 2 {
		t.Fatalf("expected OWGW reconciliation after negative-cache TTL, got %d calls", callsAfterTTL)
	}
}

func TestOWGWFailureIsNotNegativeCached(t *testing.T) {
	prov := &fakePropertyProv{
		tree:      &models.OWProvTreeNode{Type: "entity", Name: "Property A", UUID: "property-a"},
		inventory: map[string][]models.InventoryTag{"entity:property-a": {{SerialNumber: "aa"}}},
	}
	gw := &fakePropertyGW{err: errors.New("OWGW unavailable")}
	service := NewPropertyService(prov, gw)
	ctx := context.Background()
	if _, err := service.GetMap(ctx, "token", "req-1", "corr-1"); err != nil {
		t.Fatal(err)
	}
	if _, err := service.GetMap(ctx, "token", "req-2", "corr-2"); err != nil {
		t.Fatal(err)
	}
	gw.mu.Lock()
	calls := gw.calls
	gw.mu.Unlock()
	if calls != 2 {
		t.Fatalf("failed OWGW requests must not be negative-cached, got %d calls", calls)
	}
}

func TestKafkaConnectionClearsNegativeStatusAndRemainsVisibleDuringReconciliation(t *testing.T) {
	prov := &fakePropertyProv{
		tree:      &models.OWProvTreeNode{Type: "entity", Name: "Property A", UUID: "property-a"},
		inventory: map[string][]models.InventoryTag{"entity:property-a": {{SerialNumber: "aa"}}},
	}
	gw := &fakePropertyGW{}
	service := NewPropertyService(prov, gw)
	ctx := context.Background()
	if _, err := service.GetMap(ctx, "token", "req-1", "corr-1"); err != nil {
		t.Fatal(err)
	}

	connected := true
	service.UpdateDeviceStatus(testDeviceStatusUpdate("connection", "aa", &connected, nil, "192.0.2.10"))
	result, err := service.GetMap(ctx, "token", "req-2", "corr-2")
	if err != nil {
		t.Fatal(err)
	}
	if got := result.Nodes[0].Devices[0].Availability; got != "online" {
		t.Fatalf("Kafka connection must recover negative-cached Device as Online, got %q", got)
	}
	gw.mu.Lock()
	callsAfterConnection := gw.calls
	gw.mu.Unlock()
	if callsAfterConnection != 2 {
		t.Fatalf("Kafka connection should allow immediate OWGW reconciliation, got %d calls", callsAfterConnection)
	}

	if _, err := service.GetMap(ctx, "token", "req-3", "corr-3"); err != nil {
		t.Fatal(err)
	}
	gw.mu.Lock()
	callsWithinTTL := gw.calls
	gw.mu.Unlock()
	if callsWithinTTL != 2 {
		t.Fatalf("post-connection OWGW omission was not negative-cached, got %d calls", callsWithinTTL)
	}
}

func TestOWGWOmissionCannotOverwriteConcurrentStatusUpdates(t *testing.T) {
	tests := []struct {
		name   string
		update func(*sharedStatusEntry, time.Time)
	}{
		{
			name: "newer OWGW status",
			update: func(entry *sharedStatusEntry, at time.Time) {
				entry.fetchedAt = at
			},
		},
		{
			name: "Kafka connection",
			update: func(entry *sharedStatusEntry, at time.Time) {
				entry.connectedAt = at
			},
		},
		{
			name: "Kafka healthcheck",
			update: func(entry *sharedStatusEntry, at time.Time) {
				entry.sanityAt = at
			},
		},
		{
			name: "Kafka state IP",
			update: func(entry *sharedStatusEntry, at time.Time) {
				entry.ipAddressAt = at
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			service := NewPropertyService(&fakePropertyProv{}, &fakePropertyGW{})
			impl := service.(*propertyService)
			refreshStarted := time.Now()
			newerUpdate := refreshStarted.Add(time.Second)
			shard := impl.statusShard("aa")
			shard.mu.Lock()
			entry := sharedStatusEntry{
				status:   models.GatewayDeviceStatus{SerialNumber: "aa", Connected: true, IPAddress: "192.0.2.10"},
				known:    true,
				lastUsed: newerUpdate,
			}
			test.update(&entry, newerUpdate)
			shard.entries["aa"] = entry
			shard.mu.Unlock()

			impl.markMissingOWGWStatuses(
				[]string{"aa"},
				map[string]models.GatewayDeviceStatus{},
				refreshStarted,
				newerUpdate.Add(time.Second),
			)

			shard.mu.RLock()
			result := shard.entries["aa"]
			shard.mu.RUnlock()
			if !result.missingAt.IsZero() {
				t.Fatalf("older OWGW omission reinstated negative cache after %s", test.name)
			}
			if !result.known || !result.status.Connected || result.status.IPAddress != "192.0.2.10" {
				t.Fatalf("older OWGW omission overwrote %s: %+v", test.name, result)
			}
		})
	}
}

func TestOlderOWGWSuccessCannotOverwriteNewerAuthoritativeRefresh(t *testing.T) {
	service := NewPropertyService(&fakePropertyProv{}, &fakePropertyGW{})
	impl := service.(*propertyService)
	base := time.Date(2026, time.December, 1, 12, 0, 0, 0, time.UTC)
	olderStarted := base
	newerStarted := base.Add(time.Second)
	newerCompleted := base.Add(2 * time.Second)

	impl.mergeOWGWStatuses(map[string]models.GatewayDeviceStatus{
		"aa": {SerialNumber: "aa", Connected: false},
	}, newerStarted, newerCompleted)
	impl.mergeOWGWStatuses(map[string]models.GatewayDeviceStatus{
		"aa": {SerialNumber: "aa", Connected: true},
	}, olderStarted, base.Add(3*time.Second))

	shard := impl.statusShard("aa")
	shard.mu.RLock()
	entry := shard.entries["aa"]
	shard.mu.RUnlock()
	if !entry.known || entry.status.Connected {
		t.Fatalf("older OWGW success overwrote newer authoritative status: %+v", entry)
	}
	if !entry.authoritativeStartedAt.Equal(newerStarted) || !entry.fetchedAt.Equal(newerCompleted) {
		t.Fatalf("older OWGW success changed authoritative timestamps: %+v", entry)
	}

	latestStarted := base.Add(4 * time.Second)
	latestCompleted := base.Add(5 * time.Second)
	impl.mergeOWGWStatuses(map[string]models.GatewayDeviceStatus{
		"aa": {SerialNumber: "aa", Connected: true},
	}, latestStarted, latestCompleted)
	shard.mu.RLock()
	entry = shard.entries["aa"]
	shard.mu.RUnlock()
	if !entry.status.Connected || !entry.authoritativeStartedAt.Equal(latestStarted) {
		t.Fatalf("newer OWGW success did not replace older status: %+v", entry)
	}
}

func TestOlderOWGWSuccessCannotOverwriteNewerOmission(t *testing.T) {
	service := NewPropertyService(&fakePropertyProv{}, &fakePropertyGW{})
	impl := service.(*propertyService)
	base := time.Date(2026, time.December, 1, 12, 0, 0, 0, time.UTC)
	olderStarted := base
	newerStarted := base.Add(time.Second)
	newerCompleted := base.Add(2 * time.Second)

	impl.markMissingOWGWStatuses(
		[]string{"aa"},
		map[string]models.GatewayDeviceStatus{},
		newerStarted,
		newerCompleted,
	)
	impl.mergeOWGWStatuses(map[string]models.GatewayDeviceStatus{
		"aa": {SerialNumber: "aa", Connected: true},
	}, olderStarted, base.Add(3*time.Second))

	shard := impl.statusShard("aa")
	shard.mu.RLock()
	entry := shard.entries["aa"]
	shard.mu.RUnlock()
	if entry.known || entry.missingAt.IsZero() {
		t.Fatalf("older OWGW success overwrote newer omission: %+v", entry)
	}
	if !entry.authoritativeStartedAt.Equal(newerStarted) {
		t.Fatalf("newer omission ordering timestamp was not retained: %+v", entry)
	}
}

func TestKafkaNonConnectionEventCannotInitializeAvailabilityOrUnauthorizedDevice(t *testing.T) {
	prov := &fakePropertyProv{
		tree:      &models.OWProvTreeNode{Type: "entity", Name: "Property A", UUID: "property-a"},
		inventory: map[string][]models.InventoryTag{"entity:property-a": {{SerialNumber: "aa"}}},
	}
	service := NewPropertyService(prov, &fakePropertyGW{})
	ctx := context.Background()
	if _, err := service.GetMap(ctx, "token", "req", "corr"); err != nil {
		t.Fatal(err)
	}

	sanity := 42.0
	service.UpdateDeviceStatus(testDeviceStatusUpdate("healthcheck", "aa", nil, &sanity, ""))
	service.UpdateDeviceStatus(testDeviceStatusUpdate("state", "aa", nil, nil, "192.0.2.10"))
	unauthorizedConnected := true
	service.UpdateDeviceStatus(testDeviceStatusUpdate("connection", "bb", &unauthorizedConnected, nil, ""))

	result, err := service.GetMap(ctx, "token", "req", "corr")
	if err != nil {
		t.Fatal(err)
	}
	if got := result.Nodes[0].Devices[0].Availability; got != "unknown" {
		t.Fatalf("non-connection fields must not initialize availability, got %q", got)
	}
	impl := service.(*propertyService)
	cacheKey := principalCacheKey("token")
	impl.projectionMu.RLock()
	_, unauthorizedAdded := impl.projections[cacheKey].assignments["bb"]
	impl.projectionMu.RUnlock()
	if unauthorizedAdded {
		t.Fatal("Kafka event changed the caller's authorized inventory projection")
	}
}

func TestRecentKafkaConnectionRecoversMissingStatusDuringSnapshotRefresh(t *testing.T) {
	prov := &fakePropertyProv{
		tree:      &models.OWProvTreeNode{Type: "entity", Name: "Property A", UUID: "property-a"},
		inventory: map[string][]models.InventoryTag{"entity:property-a": {{SerialNumber: "aa"}}},
	}
	service := NewPropertyService(prov, &fakePropertyGW{})
	connected := true
	service.UpdateDeviceStatus(testDeviceStatusUpdate("connection", "aa", &connected, nil, ""))

	result, err := service.GetMap(context.Background(), "token", "req", "corr")
	if err != nil {
		t.Fatal(err)
	}
	if got := result.Nodes[0].Devices[0].Availability; got != "online" {
		t.Fatalf("recent connection patch did not recover missing refreshed status: %q", got)
	}
}

func TestExpiredKafkaConnectionDoesNotRecoverMissingStatus(t *testing.T) {
	prov := &fakePropertyProv{
		tree:      &models.OWProvTreeNode{Type: "entity", Name: "Property A", UUID: "property-a"},
		inventory: map[string][]models.InventoryTag{"entity:property-a": {{SerialNumber: "aa"}}},
	}
	service := NewPropertyService(prov, &fakePropertyGW{})
	connected := true
	service.UpdateDeviceStatus(testDeviceStatusUpdate("connection", "aa", &connected, nil, ""))
	impl := service.(*propertyService)
	shard := impl.statusShard("aa")
	shard.mu.Lock()
	entry := shard.entries["aa"]
	entry.connectedAt = time.Now().Add(-propertyMaxStaleAge - time.Second)
	entry.lastUsed = entry.connectedAt
	shard.entries["aa"] = entry
	shard.mu.Unlock()

	result, err := service.GetMap(context.Background(), "token", "req", "corr")
	if err != nil {
		t.Fatal(err)
	}
	if got := result.Nodes[0].Devices[0].Availability; got != "unknown" {
		t.Fatalf("expired connection patch must leave missing status Unknown, got %q", got)
	}
}

func TestKafkaPatchDoesNotOverwriteNewerOWGWStatus(t *testing.T) {
	prov := &fakePropertyProv{
		tree:      &models.OWProvTreeNode{Type: "entity", Name: "Property A", UUID: "property-a"},
		inventory: map[string][]models.InventoryTag{"entity:property-a": {{SerialNumber: "aa"}}},
	}
	gw := &fakePropertyGW{
		statuses: []models.GatewayDeviceStatus{
			{SerialNumber: "aa", Connected: true, IPAddress: "192.168.1.1"},
		},
	}
	service := NewPropertyService(prov, gw)
	ctx := context.Background()

	// Initial fetch warms the cache with IP 192.168.1.1
	if _, err := service.GetDevices(ctx, "property", "property-a", "token", "req", "corr", models.ScopedDevicesQuery{PageSize: 25}); err != nil {
		t.Fatal(err)
	}

	// 1. Kafka event sets IP to 192.168.1.10
	service.UpdateDeviceStatus(testDeviceStatusUpdate("state", "aa", nil, nil, "192.168.1.10"))
	res, err := service.GetDevices(ctx, "property", "property-a", "token", "req", "corr", models.ScopedDevicesQuery{PageSize: 25})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Devices) == 0 || res.Devices[0].IPAddress != "192.168.1.10" {
		t.Fatalf("expected Kafka IP 192.168.1.10, got %+v", res.Devices)
	}

	// 2. OWGW updates device IP to 192.168.1.20 and snapshot refreshes
	gw.mu.Lock()
	gw.statuses = []models.GatewayDeviceStatus{
		{SerialNumber: "aa", Connected: true, IPAddress: "192.168.1.20"},
	}
	gw.mu.Unlock()

	impl := service.(*propertyService)
	// Expire the shared status and make the Kafka IP older than the next OWGW
	// refresh so the authoritative poll may replace it.
	shard := impl.statusShard("aa")
	shard.mu.Lock()
	entry := shard.entries["aa"]
	entry.fetchedAt = time.Now().Add(-propertyMaxStaleAge - time.Second)
	entry.ipAddressAt = entry.fetchedAt
	entry.lastUsed = entry.fetchedAt
	shard.entries["aa"] = entry
	shard.mu.Unlock()

	res, err = service.GetDevices(ctx, "property", "property-a", "token", "req", "corr", models.ScopedDevicesQuery{PageSize: 25})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Devices) == 0 || res.Devices[0].IPAddress != "192.168.1.20" {
		t.Fatalf("expected refreshed OWGW IP 192.168.1.20, got %+v", res.Devices)
	}

	// 3. New Kafka healthcheck event arrives containing ONLY sanity (sanity = 98, NO IP)
	sanityVal := 98.0
	service.UpdateDeviceStatus(testDeviceStatusUpdate("healthcheck", "aa", nil, &sanityVal, ""))

	// 4. Verify that sanity was updated, and the newer OWGW IP (192.168.1.20) was NOT overwritten by the old Kafka patch (192.168.1.10)
	res, err = service.GetDevices(ctx, "property", "property-a", "token", "req", "corr", models.ScopedDevicesQuery{PageSize: 25})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Devices) == 0 {
		t.Fatal("expected at least 1 device in response")
	}
	device := res.Devices[0]
	if device.Sanity == nil || *device.Sanity != 98.0 {
		t.Fatalf("expected sanity 98.0, got %v", device.Sanity)
	}
	if device.IPAddress != "192.168.1.20" {
		t.Fatalf("CRITICAL: old Kafka patch overwrote newer OWGW IP! Expected 192.168.1.20, got %s", device.IPAddress)
	}
}

func TestKafkaHealthchecksDoNotSuppressAuthoritativeOWGWRefresh(t *testing.T) {
	sanity := 90.0
	prov := &fakePropertyProv{
		tree:      &models.OWProvTreeNode{Type: "entity", Name: "Property A", UUID: "property-a"},
		inventory: map[string][]models.InventoryTag{"entity:property-a": {{SerialNumber: "aa"}}},
	}
	gw := &fakePropertyGW{statuses: []models.GatewayDeviceStatus{{SerialNumber: "aa", Connected: true, Sanity: &sanity}}}
	service := NewPropertyService(prov, gw)
	ctx := context.Background()

	if _, err := service.GetMap(ctx, "token", "req", "corr"); err != nil {
		t.Fatal(err)
	}
	gw.mu.Lock()
	if gw.calls != 1 {
		gw.mu.Unlock()
		t.Fatalf("expected one initial OWGW fetch, got %d", gw.calls)
	}
	gw.statuses = []models.GatewayDeviceStatus{{SerialNumber: "aa", Connected: false, Sanity: &sanity}}
	gw.mu.Unlock()

	impl := service.(*propertyService)
	shard := impl.statusShard("aa")
	shard.mu.Lock()
	entry := shard.entries["aa"]
	entry.fetchedAt = time.Now().Add(-propertyCacheTTL - time.Second)
	shard.entries["aa"] = entry
	shard.mu.Unlock()

	// A recent healthcheck must update its field without making the complete
	// OWGW record appear freshly reconciled.
	latestSanity := 95.0
	service.UpdateDeviceStatus(testDeviceStatusUpdate("healthcheck", "aa", nil, &latestSanity, ""))

	result, err := service.GetMap(ctx, "token", "req", "corr")
	if err != nil {
		t.Fatal(err)
	}
	gw.mu.Lock()
	statusCalls := gw.calls
	gw.mu.Unlock()
	if statusCalls != 2 {
		t.Fatalf("recent healthcheck suppressed authoritative OWGW refresh: calls=%d", statusCalls)
	}
	if got := result.Nodes[0].Devices[0].Availability; got != "offline" {
		t.Fatalf("expected refreshed OWGW connection state to be Offline, got %q", got)
	}
}

func TestSharedStatusCachePrunesIdleEntries(t *testing.T) {
	service := NewPropertyService(&fakePropertyProv{}, &fakePropertyGW{})
	impl := service.(*propertyService)
	service.UpdateDeviceStatus(testDeviceStatusUpdate("state", "olddevice", nil, nil, "10.0.0.1"))
	shard := impl.statusShard("olddevice")
	shard.mu.Lock()
	entry := shard.entries["olddevice"]
	entry.lastUsed = time.Now().Add(-propertyCacheIdleAge - time.Second)
	shard.entries["olddevice"] = entry
	shard.lastCleanup = time.Now().Add(-propertyStatusCleanupInterval - time.Second)
	impl.trimStatusShardLocked(shard, time.Now())
	_, oldExists := shard.entries["olddevice"]
	shard.mu.Unlock()
	if oldExists {
		t.Fatal("expected idle shared status entry to be pruned")
	}
}

func TestSharedStatusCacheSkipsIdleScanUntilCleanupInterval(t *testing.T) {
	service := NewPropertyService(&fakePropertyProv{}, &fakePropertyGW{})
	impl := service.(*propertyService)
	service.UpdateDeviceStatus(testDeviceStatusUpdate("state", "olddevice", nil, nil, "10.0.0.1"))
	shard := impl.statusShard("olddevice")

	shard.mu.Lock()
	entry := shard.entries["olddevice"]
	entry.lastUsed = time.Now().Add(-propertyCacheIdleAge - time.Second)
	shard.entries["olddevice"] = entry
	shard.lastCleanup = time.Now()
	impl.trimStatusShardLocked(shard, time.Now())
	_, stillExists := shard.entries["olddevice"]
	shard.mu.Unlock()
	if !stillExists {
		t.Fatal("idle entry was scanned before the cleanup interval elapsed")
	}
}

func TestSharedStatusCacheEnforcesCapacityWhenCleanupIsNotDue(t *testing.T) {
	service := NewPropertyServiceWithConfig(
		&fakePropertyProv{},
		&fakePropertyGW{},
		PropertyServiceConfig{StatusCacheShards: propertyMaxStatusShards},
	)
	impl := service.(*propertyService)
	shard := &impl.statusShards[0]
	limit := (propertyMaxStatusItems + len(impl.statusShards) - 1) / len(impl.statusShards)
	now := time.Now()

	shard.mu.Lock()
	shard.lastCleanup = now
	for i := 0; i <= limit; i++ {
		key := fmt.Sprintf("device-%03d", i)
		shard.entries[key] = sharedStatusEntry{lastUsed: now.Add(time.Duration(i) * time.Millisecond)}
	}
	impl.trimStatusShardLocked(shard, now)
	entryCount := len(shard.entries)
	_, oldestStillExists := shard.entries["device-000"]
	shard.mu.Unlock()

	if entryCount != limit {
		t.Fatalf("expected capacity limit %d, got %d entries", limit, entryCount)
	}
	if oldestStillExists {
		t.Fatal("capacity enforcement did not evict the least recently used entry")
	}
}

func TestStaleAuthorizationProjectionIsServedWhileRefreshRuns(t *testing.T) {
	prov := &fakePropertyProv{
		tree:      &models.OWProvTreeNode{Type: "entity", Name: "Property A", UUID: "property-a"},
		inventory: map[string][]models.InventoryTag{"entity:property-a": {{SerialNumber: "aa"}}},
	}
	gw := &fakePropertyGW{statuses: []models.GatewayDeviceStatus{{SerialNumber: "aa", Connected: true}}}
	service := NewPropertyService(prov, gw)
	ctx := context.Background()
	if _, err := service.GetMap(ctx, "token", "req", "corr"); err != nil {
		t.Fatal(err)
	}
	impl := service.(*propertyService)
	cacheKey := principalCacheKey("token")
	impl.projectionMu.Lock()
	impl.projections[cacheKey].fetchedAt = time.Now().Add(-propertyCacheTTL - time.Second)
	impl.projectionMu.Unlock()
	prov.inventoryDelay = 100 * time.Millisecond

	result, err := service.GetMap(ctx, "token", "req", "corr")
	if err != nil {
		t.Fatal(err)
	}
	if result.DataQuality.State != "stale" {
		t.Fatalf("expected stale authorization projection while refresh runs: %+v", result.DataQuality)
	}
}

func TestExplicitOWPROVDenialInvalidatesStaleAuthorizationProjection(t *testing.T) {
	prov := &fakePropertyProv{
		tree:      &models.OWProvTreeNode{Type: "entity", Name: "Property A", UUID: "property-a"},
		inventory: map[string][]models.InventoryTag{"entity:property-a": {{SerialNumber: "aa"}}},
	}
	service := NewPropertyService(prov, &fakePropertyGW{statuses: []models.GatewayDeviceStatus{{SerialNumber: "aa", Connected: true}}})
	ctx := context.Background()
	if _, err := service.GetMap(ctx, "token", "req-1", "corr-1"); err != nil {
		t.Fatal(err)
	}

	impl := service.(*propertyService)
	cacheKey := principalCacheKey("token")
	impl.projectionMu.Lock()
	impl.projections[cacheKey].fetchedAt = time.Now().Add(-propertyCacheTTL - time.Second)
	impl.projectionMu.Unlock()
	prov.inventoryErr = map[string]error{"denied": models.NewApiError(http.StatusForbidden, "Forbidden", "inventory access revoked")}

	// The request that triggers background revalidation may use the projection
	// that was stale before OWPROV's denial became known.
	result, err := service.GetMap(ctx, "token", "req-2", "corr-2")
	if err != nil || result.DataQuality.State != "stale" {
		t.Fatalf("expected one stale response while denial is discovered: result=%+v err=%v", result, err)
	}
	// Join the background singleflight refresh when it is still running.
	_, _, _ = impl.projectionSF.Do(cacheKey, func() (any, error) { return nil, nil })
	impl.projectionMu.RLock()
	_, cached := impl.projections[cacheKey]
	impl.projectionMu.RUnlock()
	if cached {
		t.Fatal("explicit OWPROV denial did not invalidate cached authorization")
	}

	result, err = service.GetMap(ctx, "token", "req-3", "corr-3")
	var apiErr models.ApiError
	if result != nil || !errors.As(err, &apiErr) || apiErr.ErrorCode != http.StatusForbidden {
		t.Fatalf("request after explicit denial did not fail closed: result=%+v err=%v", result, err)
	}
}

func TestOperationalFailureDoesNotInvalidateStaleAuthorizationProjection(t *testing.T) {
	prov := &fakePropertyProv{
		tree:      &models.OWProvTreeNode{Type: "entity", Name: "Property A", UUID: "property-a"},
		inventory: map[string][]models.InventoryTag{"entity:property-a": {{SerialNumber: "aa"}}},
	}
	service := NewPropertyService(prov, &fakePropertyGW{statuses: []models.GatewayDeviceStatus{{SerialNumber: "aa", Connected: true}}})
	ctx := context.Background()
	if _, err := service.GetMap(ctx, "token", "req-1", "corr-1"); err != nil {
		t.Fatal(err)
	}

	impl := service.(*propertyService)
	cacheKey := principalCacheKey("token")
	impl.projectionMu.Lock()
	impl.projections[cacheKey].fetchedAt = time.Now().Add(-propertyCacheTTL - time.Second)
	impl.projectionMu.Unlock()
	prov.inventoryErr = map[string]error{"unavailable": models.NewApiError(http.StatusServiceUnavailable, "Service Unavailable", "OWPROV unavailable")}

	result, err := service.GetMap(ctx, "token", "req-2", "corr-2")
	if err != nil || result.DataQuality.State != "stale" {
		t.Fatalf("operational failure should preserve usable stale projection: result=%+v err=%v", result, err)
	}
	_, _, _ = impl.projectionSF.Do(cacheKey, func() (any, error) { return nil, nil })
	prov.mu.Lock()
	calls := prov.inventoryCalls
	prov.mu.Unlock()
	if calls < 2 {
		t.Fatal("background refresh did not run")
	}
	impl.projectionMu.RLock()
	_, cached := impl.projections[cacheKey]
	impl.projectionMu.RUnlock()
	if !cached {
		t.Fatal("non-authorization OWPROV failure invalidated stale projection")
	}
}

func TestExplicitAuthorizationDenialClassification(t *testing.T) {
	for _, tc := range []struct {
		code int
		want bool
	}{
		{code: http.StatusUnauthorized, want: true},
		{code: http.StatusForbidden, want: true},
		{code: http.StatusInternalServerError, want: false},
		{code: http.StatusServiceUnavailable, want: false},
	} {
		if got := isExplicitAuthorizationDenial(models.NewApiError(tc.code, http.StatusText(tc.code))); got != tc.want {
			t.Fatalf("classification for status %d: got %t want %t", tc.code, got, tc.want)
		}
	}
}

func TestProjectionGenerationPreventsPreDenialRefreshFromRestoringAccess(t *testing.T) {
	service := NewPropertyService(&fakePropertyProv{}, &fakePropertyGW{})
	impl := service.(*propertyService)
	key := principalCacheKey("token")
	guard, generation := impl.beginProjectionRefresh(key)
	projection := &authorizationProjection{fetchedAt: time.Now(), lastUsed: time.Now()}

	impl.invalidateProjectionKey(key)
	stored := make(chan bool, 1)
	go func() {
		stored <- impl.storeProjection(key, projection, guard, generation)
	}()
	if <-stored {
		t.Fatal("refresh started before denial restored invalidated authorization")
	}
	impl.projectionMu.RLock()
	_, cached := impl.projections[key]
	impl.projectionMu.RUnlock()
	if cached {
		t.Fatal("invalidated authorization projection was restored")
	}
}

func TestExplicitTreeDenialInvalidatesCachedAuthorizationProjection(t *testing.T) {
	for _, code := range []int{http.StatusForbidden, http.StatusUnauthorized} {
		t.Run(http.StatusText(code), func(t *testing.T) {
			prov := &fakePropertyProv{
				tree: &models.OWProvTreeNode{Type: "entity", Name: "Property A", UUID: "property-a"},
				inventory: map[string][]models.InventoryTag{
					"entity:property-a": {{SerialNumber: "aa", Name: "AP-A"}},
				},
			}
			service := NewPropertyService(prov, &fakePropertyGW{statuses: []models.GatewayDeviceStatus{{SerialNumber: "aa", Connected: true}}})
			ctx := context.Background()

			if _, err := service.GetMap(ctx, "operator-token", "req-1", "corr-1"); err != nil {
				t.Fatal(err)
			}
			if _, err := service.GetMap(ctx, "other-token", "req-2", "corr-2"); err != nil {
				t.Fatal(err)
			}

			prov.mu.Lock()
			prov.treeErrByToken = map[string]error{
				"operator-token": models.NewApiError(code, http.StatusText(code), "access revoked"),
			}
			prov.mu.Unlock()

			tree, err := service.GetTree(ctx, "operator-token", "req-3", "corr-3")
			var apiErr models.ApiError
			if tree != nil || !errors.As(err, &apiErr) || apiErr.ErrorCode != code {
				t.Fatalf("expected %d from GetTree, got tree=%+v err=%v", code, tree, err)
			}

			impl := service.(*propertyService)
			operatorKey := principalCacheKey("operator-token")
			otherKey := principalCacheKey("other-token")
			impl.projectionMu.RLock()
			_, operatorCached := impl.projections[operatorKey]
			_, otherCached := impl.projections[otherKey]
			guard := impl.projectionGuards[operatorKey]
			var gen uint64
			if guard != nil {
				gen = guard.generation
			}
			impl.projectionMu.RUnlock()

			if operatorCached {
				t.Fatal("explicit GetTree denial did not invalidate operator cached projection")
			}
			if !otherCached {
				t.Fatal("explicit GetTree denial invalidated another principal's cached projection")
			}
			if gen != 1 {
				t.Fatalf("expected projection guard generation 1 after single GetTree denial, got %d", gen)
			}

			devices, err := service.GetDevices(ctx, "property", "property-a", "operator-token", "req-4", "corr-4", models.ScopedDevicesQuery{PageSize: 25})
			if devices != nil || !errors.As(err, &apiErr) || apiErr.ErrorCode != code {
				t.Fatalf("expected subsequent GetDevices to fail closed with %d, got devices=%+v err=%v", code, devices, err)
			}
		})
	}
}

func TestTreeTransientFailureDoesNotInvalidateCachedAuthorizationProjection(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{
		{name: "500", err: models.NewApiError(http.StatusInternalServerError, "Internal Server Error", "owprov error")},
		{name: "503", err: models.NewApiError(http.StatusServiceUnavailable, "Service Unavailable", "owprov unavailable")},
		{name: "timeout", err: context.DeadlineExceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prov := &fakePropertyProv{
				tree: &models.OWProvTreeNode{Type: "entity", Name: "Property A", UUID: "property-a"},
				inventory: map[string][]models.InventoryTag{
					"entity:property-a": {{SerialNumber: "aa", Name: "AP-A"}},
				},
			}
			service := NewPropertyService(prov, &fakePropertyGW{statuses: []models.GatewayDeviceStatus{{SerialNumber: "aa", Connected: true}}})
			ctx := context.Background()

			if _, err := service.GetMap(ctx, "operator-token", "req-1", "corr-1"); err != nil {
				t.Fatal(err)
			}

			prov.mu.Lock()
			prov.treeErr = tc.err
			prov.mu.Unlock()

			if _, err := service.GetTree(ctx, "operator-token", "req-2", "corr-2"); err == nil {
				t.Fatal("expected GetTree error for transient failure")
			}

			impl := service.(*propertyService)
			operatorKey := principalCacheKey("operator-token")
			impl.projectionMu.RLock()
			_, operatorCached := impl.projections[operatorKey]
			guard := impl.projectionGuards[operatorKey]
			var gen uint64
			if guard != nil {
				gen = guard.generation
			}
			impl.projectionMu.RUnlock()

			if !operatorCached {
				t.Fatalf("transient GetTree failure (%s) invalidated cached authorization projection", tc.name)
			}
			if gen != 0 {
				t.Fatalf("transient GetTree failure (%s) incremented guard generation to %d", tc.name, gen)
			}

			devices, err := service.GetDevices(ctx, "property", "property-a", "operator-token", "req-3", "corr-3", models.ScopedDevicesQuery{PageSize: 25})
			if err != nil || len(devices.Devices) != 1 {
				t.Fatalf("expected cached authorization projection to remain usable after transient error, got devices=%+v err=%v", devices, err)
			}
		})
	}
}

func TestProjectionRefreshTreeDenialInvalidatesGenerationOnce(t *testing.T) {
	prov := &fakePropertyProv{
		treeErr: models.NewApiError(http.StatusForbidden, "Forbidden", "tree access revoked"),
	}
	service := NewPropertyService(prov, &fakePropertyGW{})
	impl := service.(*propertyService)
	key := principalCacheKey("operator-token")

	_, err := impl.refreshProjection(context.Background(), key, "operator-token", "req-1", "corr-1")
	var apiErr models.ApiError
	if !errors.As(err, &apiErr) || apiErr.ErrorCode != http.StatusForbidden {
		t.Fatalf("expected 403 from refreshProjection, got %v", err)
	}

	impl.projectionMu.RLock()
	guard := impl.projectionGuards[key]
	var gen uint64
	if guard != nil {
		gen = guard.generation
	}
	impl.projectionMu.RUnlock()

	if gen != 1 {
		t.Fatalf("expected guard generation 1 for single refresh denial, got %d", gen)
	}
}

func TestFutureSkewedKafkaEventDoesNotOverrideLaterOWGWRefresh(t *testing.T) {
	service := NewPropertyService(&fakePropertyProv{}, &fakePropertyGW{})
	impl := service.(*propertyService)

	before := time.Now()
	futureAt := before.Add(4 * time.Minute).Truncate(time.Second)
	connected := true
	sanity := 99.0
	service.UpdateDeviceStatus(DeviceStatusUpdate{
		EventType: "connection", SerialNumber: "aa", Connected: &connected, IPAddress: "10.0.0.1",
		ObservedAt: futureAt, SourceTimestampValid: true,
	})
	service.UpdateDeviceStatus(DeviceStatusUpdate{
		EventType: "healthcheck", SerialNumber: "aa", Sanity: &sanity,
		ObservedAt: futureAt, SourceTimestampValid: true,
	})
	after := time.Now()

	shard := impl.statusShard("aa")
	shard.mu.RLock()
	entry := shard.entries["aa"]
	shard.mu.RUnlock()
	if entry.connectedAt.After(after) || entry.sanityAt.After(after) || entry.ipAddressAt.After(after) {
		t.Fatalf("effective field timestamp exceeded local receipt time: %+v", entry)
	}
	if !entry.connectedAtTrusted || !entry.sanityAtTrusted || !entry.ipAddressAtTrusted {
		t.Fatalf("minor clock skew event should retain trusted Kafka provenance: %+v", entry)
	}

	refreshStarted := after.Add(time.Second)
	refreshCompleted := refreshStarted.Add(time.Millisecond)
	owgwSanity := 55.0
	impl.mergeOWGWStatuses(map[string]models.GatewayDeviceStatus{
		"aa": {SerialNumber: "aa", Connected: false, Sanity: &owgwSanity, IPAddress: "10.0.0.2"},
	}, refreshStarted, refreshCompleted)

	shard.mu.RLock()
	updated := shard.entries["aa"]
	shard.mu.RUnlock()
	if updated.status.Connected {
		t.Fatalf("future-skewed Kafka event prevented later OWGW refresh from correcting connectivity: %+v", updated)
	}
	if updated.status.Sanity == nil || *updated.status.Sanity != owgwSanity || updated.status.IPAddress != "10.0.0.2" {
		t.Fatalf("future-skewed Kafka event prevented later OWGW refresh from updating fields: %+v", updated)
	}

	// Because OWGW reset source ordering to fieldBaseline, a normal-clock Kafka
	// event observed after refreshStarted must still be accepted.
	postRefreshAt := refreshStarted.Add(2 * time.Second).Truncate(time.Second)
	reconnected := true
	service.UpdateDeviceStatus(DeviceStatusUpdate{
		EventType: "connection", SerialNumber: "aa", Connected: &reconnected,
		ObservedAt: postRefreshAt, SourceTimestampValid: true,
	})
	shard.mu.RLock()
	afterNormalEvent := shard.entries["aa"]
	shard.mu.RUnlock()
	if !afterNormalEvent.status.Connected {
		t.Fatalf("post-refresh normal-clock Kafka event was blocked by prior skewed event: %+v", afterNormalEvent)
	}
}

func TestFutureSkewedKafkaEventDoesNotExtendFreshnessWindowOrAsOf(t *testing.T) {
	service := NewPropertyService(&fakePropertyProv{}, &fakePropertyGW{})
	impl := service.(*propertyService)

	futureAt := time.Now().Add(4 * time.Minute).Truncate(time.Second)
	connected := true
	sanity := 91.0
	service.UpdateDeviceStatus(DeviceStatusUpdate{
		EventType: "connection", SerialNumber: "aa", Connected: &connected, IPAddress: "10.0.0.1",
		ObservedAt: futureAt, SourceTimestampValid: true,
	})
	service.UpdateDeviceStatus(DeviceStatusUpdate{
		EventType: "healthcheck", SerialNumber: "aa", Sanity: &sanity,
		ObservedAt: futureAt, SourceTimestampValid: true,
	})

	now := time.Now()
	statuses, _, _, _, asOf := impl.readStatusCache([]string{"aa"}, now)
	if _, ok := statuses["aa"]; !ok {
		t.Fatal("expected freshly ingested status to be readable")
	}
	if asOf.After(now) {
		t.Fatalf("DataQuality asOf leaked future event timestamp: asOf=%v now=%v", asOf, now)
	}

	expiredReadAt := now.Add(propertyMaxStaleAge + time.Second)
	statuses, missing, _, _, _ := impl.readStatusCache([]string{"aa"}, expiredReadAt)
	if _, ok := statuses["aa"]; ok || len(missing) != 1 || missing[0] != "aa" {
		t.Fatalf("future-skewed event extended freshness past propertyMaxStaleAge: statuses=%+v missing=%v", statuses, missing)
	}

	// Later OWGW omission must not be suppressed by the future-skewed event.
	refreshStarted := now.Add(time.Second)
	impl.markMissingOWGWStatuses([]string{"aa"}, map[string]models.GatewayDeviceStatus{}, refreshStarted, refreshStarted.Add(time.Millisecond))
	shard := impl.statusShard("aa")
	shard.mu.RLock()
	entry := shard.entries["aa"]
	shard.mu.RUnlock()
	if entry.missingAt.IsZero() {
		t.Fatalf("future-skewed Kafka event suppressed markMissingOWGWStatuses: %+v", entry)
	}
}

func TestFutureSkewedKafkaEventsPreserveSourceOrdering(t *testing.T) {
	service := NewPropertyService(&fakePropertyProv{}, &fakePropertyGW{})
	impl := service.(*propertyService)

	baseFuture := time.Now().Add(4 * time.Minute).Truncate(time.Second)
	disconnected := false
	service.UpdateDeviceStatus(DeviceStatusUpdate{
		EventType: "connection", SerialNumber: "aa", Connected: &disconnected,
		ObservedAt: baseFuture.Add(10 * time.Second), SourceTimestampValid: true,
	})
	delayedConnected := true
	service.UpdateDeviceStatus(DeviceStatusUpdate{
		EventType: "connection", SerialNumber: "aa", Connected: &delayedConnected,
		ObservedAt: baseFuture, SourceTimestampValid: true,
	})

	shard := impl.statusShard("aa")
	shard.mu.RLock()
	entry := shard.entries["aa"]
	shard.mu.RUnlock()
	if entry.status.Connected {
		t.Fatalf("older skewed event overwrote newer skewed event: %+v", entry)
	}
}
