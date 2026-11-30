package services

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/routerarchitects/mango-mdu-service/internal/models"
)

type fakePropertyProv struct {
	tree           *models.OWProvTreeNode
	inventory      map[string][]models.InventoryTag
	inventoryErr   map[string]error
	mu             sync.Mutex
	treeCalls      int
	inventoryCalls int
	delay          time.Duration
	inventoryDelay time.Duration
}

func (f *fakePropertyProv) GetPropertyTree(ctx context.Context, _ string, _ string, _ string) (*models.OWProvTreeNode, error) {
	f.mu.Lock()
	f.treeCalls++
	f.mu.Unlock()
	if f.delay > 0 {
		select {
		case <-time.After(f.delay):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return f.tree, nil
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

type fakePropertyGW struct {
	statuses    []models.GatewayDeviceStatus
	err         error
	mu          sync.Mutex
	calls       int
	inFlight    int
	maxInFlight int
	delay       time.Duration
}

func (f *fakePropertyGW) GetDevicesStatus(ctx context.Context, _ []string, _ string, _ string, _ string) ([]models.GatewayDeviceStatus, error) {
	f.mu.Lock()
	f.calls++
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
	gw := &fakePropertyGW{statuses: []models.GatewayDeviceStatus{
		{SerialNumber: "aa", Connected: true},
		{SerialNumber: "bb", Connected: false},
	}}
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
	cacheKey := principalCacheKey("deadline-token") + ":portfolio"
	impl.cacheMu.RLock()
	cached := impl.snapshots[cacheKey]
	impl.cacheMu.RUnlock()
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
	if totalTreeCalls != 2 || totalStatusCalls != 2 {
		t.Fatalf("a different principal reused another token's snapshot: tree=%d status=%d", totalTreeCalls, totalStatusCalls)
	}
}

func TestOWGWStatusConcurrencyIsBoundedAcrossPrincipals(t *testing.T) {
	const (
		principalCount = 10
		deviceCount    = 1_000
	)
	inventory := make([]models.InventoryTag, deviceCount)
	for i := range inventory {
		inventory[i] = models.InventoryTag{SerialNumber: fmt.Sprintf("device-%04d", i)}
	}
	prov := &fakePropertyProv{
		tree:      &models.OWProvTreeNode{Type: "entity", Name: "Property A", UUID: "property-a"},
		inventory: map[string][]models.InventoryTag{"entity:property-a": inventory},
	}
	gw := &fakePropertyGW{delay: 5 * time.Millisecond}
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
	expectedCalls := principalCount * (deviceCount / propertyStatusBatchSize)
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

	service.UpdateDeviceStatus("state", "aa", nil, nil, "")
	result, err := service.GetMap(ctx, "token", "req", "corr")
	if err != nil {
		t.Fatal(err)
	}
	device := result.Nodes[0].Devices[0]
	if device.Availability != "online" || device.Sanity == nil || *device.Sanity != sanity {
		t.Fatalf("state event overwrote cached availability or sanity: %+v", device)
	}

	service.UpdateDeviceStatus("healthcheck", "aa", nil, nil, "")
	result, err = service.GetMap(ctx, "token", "req", "corr")
	if err != nil {
		t.Fatal(err)
	}
	if result.Nodes[0].Devices[0].Sanity != nil {
		t.Fatalf("healthcheck without sanity must clear the cached measurement: %+v", result.Nodes[0].Devices[0])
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
	service.UpdateDeviceStatus("connection", "aa", &connected, nil, "192.0.2.10")
	result, err = service.GetMap(ctx, "token", "req", "corr")
	if err != nil {
		t.Fatal(err)
	}
	if got := result.Nodes[0].Devices[0].Availability; got != "online" {
		t.Fatalf("expected connection event to recover Online availability, got %q", got)
	}

	connected = false
	service.UpdateDeviceStatus("connection", "aa", &connected, nil, "")
	result, err = service.GetMap(ctx, "token", "req", "corr")
	if err != nil {
		t.Fatal(err)
	}
	if got := result.Nodes[0].Devices[0].Availability; got != "offline" {
		t.Fatalf("expected disconnection event to recover Offline availability, got %q", got)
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
	service.UpdateDeviceStatus("healthcheck", "aa", nil, &sanity, "")
	service.UpdateDeviceStatus("state", "aa", nil, nil, "192.0.2.10")
	unauthorizedConnected := true
	service.UpdateDeviceStatus("connection", "bb", &unauthorizedConnected, nil, "")

	result, err := service.GetMap(ctx, "token", "req", "corr")
	if err != nil {
		t.Fatal(err)
	}
	if got := result.Nodes[0].Devices[0].Availability; got != "unknown" {
		t.Fatalf("non-connection fields must not initialize availability, got %q", got)
	}
	impl := service.(*propertyService)
	cacheKey := principalCacheKey("token") + ":portfolio"
	impl.cacheMu.RLock()
	_, unauthorizedAdded := impl.snapshots[cacheKey].statuses["bb"]
	impl.cacheMu.RUnlock()
	if unauthorizedAdded {
		t.Fatal("Kafka event added a Device outside the snapshot's authorized inventory")
	}
}

func TestRecentKafkaConnectionRecoversMissingStatusDuringSnapshotRefresh(t *testing.T) {
	prov := &fakePropertyProv{
		tree:      &models.OWProvTreeNode{Type: "entity", Name: "Property A", UUID: "property-a"},
		inventory: map[string][]models.InventoryTag{"entity:property-a": {{SerialNumber: "aa"}}},
	}
	service := NewPropertyService(prov, &fakePropertyGW{})
	connected := true
	service.UpdateDeviceStatus("connection", "aa", &connected, nil, "")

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
	service.UpdateDeviceStatus("connection", "aa", &connected, nil, "")
	impl := service.(*propertyService)
	impl.cacheMu.Lock()
	patch := impl.livePatches["aa"]
	patch.connectedAt = time.Now().Add(-propertyCacheTTL - time.Second)
	impl.livePatches["aa"] = patch
	impl.cacheMu.Unlock()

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
	service.UpdateDeviceStatus("state", "aa", nil, nil, "192.168.1.10")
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
	cacheKey := principalCacheKey("token") + ":portfolio"
	// Invalidate cache to force a fresh fetch from OWGW
	impl.cacheMu.Lock()
	delete(impl.snapshots, cacheKey)
	// Set livePatches timestamp older so it won't override the newer OWGW poll
	patch := impl.livePatches["aa"]
	patch.ipAddressAt = time.Now().Add(-10 * time.Second)
	impl.livePatches["aa"] = patch
	impl.cacheMu.Unlock()

	res, err = service.GetDevices(ctx, "property", "property-a", "token", "req", "corr", models.ScopedDevicesQuery{PageSize: 25})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Devices) == 0 || res.Devices[0].IPAddress != "192.168.1.20" {
		t.Fatalf("expected refreshed OWGW IP 192.168.1.20, got %+v", res.Devices)
	}

	// 3. New Kafka healthcheck event arrives containing ONLY sanity (sanity = 98, NO IP)
	sanityVal := 98.0
	service.UpdateDeviceStatus("healthcheck", "aa", nil, &sanityVal, "")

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

func TestPeriodicKafkaPatchCleanup(t *testing.T) {
	service := NewPropertyService(&fakePropertyProv{}, &fakePropertyGW{})
	impl := service.(*propertyService)

	// Add an old patch
	service.UpdateDeviceStatus("state", "olddevice", nil, nil, "10.0.0.1")

	// Artificially make the patch older than propertyMaxStaleAge
	impl.cacheMu.Lock()
	patch := impl.livePatches["olddevice"]
	patch.ipAddressAt = time.Now().Add(-propertyMaxStaleAge - time.Second)
	impl.livePatches["olddevice"] = patch
	// Set last cleanup older than propertyMaxStaleAge so the next Kafka event triggers cleanup
	impl.lastPatchCleanup = time.Now().Add(-propertyMaxStaleAge - time.Second)
	impl.cacheMu.Unlock()

	// New Kafka event arrives for a different device
	service.UpdateDeviceStatus("state", "newdevice", nil, nil, "10.0.0.2")

	// Verify olddevice was pruned and newdevice was retained
	impl.cacheMu.RLock()
	_, oldExists := impl.livePatches["olddevice"]
	_, newExists := impl.livePatches["newdevice"]
	cleanupTime := impl.lastPatchCleanup
	impl.cacheMu.RUnlock()

	if oldExists {
		t.Fatal("expected expired patch for olddevice to be pruned during periodic cleanup")
	}
	if !newExists {
		t.Fatal("expected newdevice patch to be stored in livePatches")
	}
	if time.Since(cleanupTime) > 5*time.Second {
		t.Fatalf("expected lastPatchCleanup to be updated to recent time, got %v", cleanupTime)
	}
}

func TestStaleSnapshotKeepsMeasurementTimeAndSurvivesFailedRefresh(t *testing.T) {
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
	cacheKey := principalCacheKey("token") + ":portfolio"
	measuredAt := time.Now().Add(-propertyCacheTTL - time.Second).UTC().Truncate(time.Second)
	impl.cacheMu.Lock()
	impl.snapshots[cacheKey].fetchedAt = measuredAt
	impl.cacheMu.Unlock()
	gw.mu.Lock()
	gw.err = errors.New("owgw unavailable")
	beforeCalls := gw.calls
	gw.mu.Unlock()

	result, err := service.GetMap(ctx, "token", "req", "corr")
	if err != nil {
		t.Fatal(err)
	}
	if result.DataQuality.State != "stale" || result.DataQuality.AsOf != measuredAt.Format(time.RFC3339) {
		t.Fatalf("stale response did not preserve snapshot measurement time: %+v", result.DataQuality)
	}

	deadline := time.Now().Add(time.Second)
	for {
		gw.mu.Lock()
		calls := gw.calls
		gw.mu.Unlock()
		if calls > beforeCalls || time.Now().After(deadline) {
			break
		}
		time.Sleep(time.Millisecond)
	}
	impl.cacheMu.RLock()
	cached := impl.snapshots[cacheKey]
	if cached == nil || !cached.fetchedAt.Equal(measuredAt) || len(cached.statusErrors) != 0 {
		impl.cacheMu.RUnlock()
		t.Fatalf("failed refresh replaced the last complete stale snapshot: %+v", cached)
	}
	impl.cacheMu.RUnlock()
}
