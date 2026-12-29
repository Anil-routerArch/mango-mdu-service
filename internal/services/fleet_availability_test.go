package services

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/routerarchitects/mango-mdu-service/internal/gateway/owgw"
	"github.com/routerarchitects/mango-mdu-service/internal/gateway/owprov"
	"github.com/routerarchitects/mango-mdu-service/internal/models"
)

func TestFleetAvailabilityFiltersAuthorizedInventoryBeforePagination(t *testing.T) {
	offline := models.InventoryTag{ID: "first", SerialNumber: "0010", Entity: "site"}
	firstOnline := models.InventoryTag{ID: "second", SerialNumber: "0020", Entity: "site"}
	unassigned := models.InventoryTag{ID: "unassigned", SerialNumber: "0030"}
	unknown := models.InventoryTag{ID: "unknown", SerialNumber: "0040"}
	other := models.InventoryTag{ID: "other", SerialNumber: "0050", Entity: "other-site"}
	prov := &fakePropertyProv{
		tree: &models.OWProvTreeNode{UUID: "site", Type: "entity", Name: "Site"},
		inventoryByToken: map[string]map[string][]models.InventoryTag{
			"operator": {"entity:site": {offline, firstOnline}, "unassigned": {unassigned, unknown}},
			"other":    {"entity:other-site": {other}},
		},
	}
	gw := &fakePropertyGW{statuses: []models.GatewayDeviceStatus{
		{SerialNumber: offline.SerialNumber},
		{SerialNumber: firstOnline.SerialNumber, Connected: true},
		{SerialNumber: unassigned.SerialNumber, Connected: true},
		{SerialNumber: other.SerialNumber, Connected: true},
	}}
	property := NewPropertyService(prov, gw)
	fleet := NewDeviceServiceWithAvailability(nil, nil, property)

	for _, tc := range []struct {
		token, availability, want string
		page, total               int
		unassignedOnly            bool
	}{
		{"operator", "online", "0020", 0, 2, false},
		{"operator", "online", "0030", 1, 2, false},
		{"operator", "offline", "0010", 0, 1, false},
		{"operator", "online", "0030", 0, 1, true},
		{"operator", "offline", "", 0, 0, true},
		{"other", "online", "0050", 0, 1, false},
		{"operator", "unknown", "0040", 0, 1, true},
		{"other", "unknown", "", 0, 0, false},
	} {
		response, err := fleet.GetDevices(context.Background(), tc.token, "", "", tc.page, 1, tc.unassignedOnly, tc.availability)
		if err != nil {
			t.Fatal(err)
		}
		if response.TotalCount != tc.total || response.TotalPages != max(1, tc.total) {
			t.Fatalf("%+v: unexpected counts: %+v", tc, response)
		}
		if tc.want == "" && len(response.Devices) != 0 {
			t.Fatalf("%+v: expected empty page, got %+v", tc, response.Devices)
		}
		if tc.want != "" && (len(response.Devices) != 1 || response.Devices[0].SerialNumber != tc.want ||
			(response.Devices[0].Connected == nil) != (tc.availability == "unknown") ||
			(response.Devices[0].Connected != nil && *response.Devices[0].Connected != (tc.availability == "online"))) {
			t.Fatalf("%+v: unexpected device page: %+v", tc, response.Devices)
		}
	}
	if prov.inventoryCalls != 2 || gw.calls != 2 {
		t.Fatalf("expected cache reuse across pages, got %d inventory and %d status calls", prov.inventoryCalls, gw.calls)
	}
}

func TestFleetAvailabilityRefreshesWhenSelectedInventoryIsMissingOrChanged(t *testing.T) {
	tag := models.InventoryTag{
		ID: "original", SerialNumber: "0010", Entity: "site", Subscriber: "subscriber",
		ExtendedInfo: &models.InventoryExtendedInfo{
			Entity:     &models.ExtendedEntity{ID: "site", Name: "Site"},
			Subscriber: &models.ExtendedSubscriber{ID: "subscriber", Email: "subscriber@example.com"},
		},
	}
	prov := &fakePropertyProv{
		tree:      &models.OWProvTreeNode{UUID: "site", Type: "entity", Name: "Site"},
		inventory: map[string][]models.InventoryTag{"entity:site": {tag}},
	}
	property := NewPropertyService(prov, &fakePropertyGW{statuses: []models.GatewayDeviceStatus{
		{SerialNumber: tag.SerialNumber, Connected: true},
	}}).(*propertyService)
	fleet := NewDeviceServiceWithAvailability(nil, nil, property)
	read := func() *models.PaginatedDevicesResponse {
		t.Helper()
		response, err := fleet.GetDevices(context.Background(), "operator", "", "", 0, 10, false, "online")
		if err != nil {
			t.Fatal(err)
		}
		return response
	}
	response := read()
	if len(response.Devices) != 1 || response.Devices[0].SubscriberEmail != "subscriber@example.com" {
		t.Fatalf("expected authorized cached subscriber details, got %+v", response.Devices)
	}

	property.inventoryMu.Lock()
	delete(property.inventory, tag.SerialNumber)
	property.inventoryMu.Unlock()
	if response := read(); response.TotalCount != 1 || prov.inventoryCalls != 2 {
		t.Fatalf("expected one refresh on eviction, got count=%d refreshes=%d", response.TotalCount, prov.inventoryCalls)
	}

	property.inventoryMu.Lock()
	entry := property.inventory[tag.SerialNumber]
	entry.recordID = "replacement"
	entry.tag.Name = "unrelated device"
	property.inventory[tag.SerialNumber] = entry
	property.inventoryMu.Unlock()
	prov.inventory = nil
	if response := read(); response.TotalCount != 0 || len(response.Devices) != 0 || prov.inventoryCalls != 3 {
		t.Fatalf("expected refreshed authorization to exclude the changed device, got %+v", response)
	}
}

func TestFleetPageTelemetryKeepsFilteredConnectivity(t *testing.T) {
	property := NewPropertyService(&fakePropertyProv{}, &fakePropertyGW{}).(*propertyService)
	now := time.Now()
	property.mergeOWGWStatuses(map[string]models.GatewayDeviceStatus{
		"0010": {SerialNumber: "0010", Connected: false, Firmware: "page-firmware"},
		"0020": {SerialNumber: "0020", Connected: true, Firmware: "other-firmware"},
		"0030": {SerialNumber: "0030", Connected: true},
	}, now, now)

	// The selected device disconnected and the unknown device became online
	// after filtering, but the response must still represent the selected page.
	statuses := property.readFleetPageStatuses(
		[]fleetInventoryReference{{serial: "0010"}, {serial: "0030"}},
		map[string]bool{"0010": true, "0020": true},
	)
	if len(statuses) != 1 || !statuses["0010"].Connected || statuses["0010"].Firmware != "page-firmware" {
		t.Fatalf("expected telemetry for only the known page row with its filtered connectivity, got %+v", statuses)
	}
}

type fleetDeleteInventory struct {
	owprov.Client
	delete func() error
}

func (p fleetDeleteInventory) GetInventoryItem(_ context.Context, serial, _, _, _ string) (*models.InventoryTag, error) {
	return &models.InventoryTag{SerialNumber: serial}, nil
}

func (p fleetDeleteInventory) DeleteInventoryItem(context.Context, string, string, string, string) error {
	return p.delete()
}

type fleetDeleteGateway struct {
	owgw.Client
	delete func() error
}

func (g fleetDeleteGateway) DeleteDevice(context.Context, string, string, string, string) error {
	return g.delete()
}

func TestFleetDeleteInvalidatesAffectedProjectionsBeforeGatewayCleanup(t *testing.T) {
	ctx := context.Background()
	survivor := models.InventoryTag{ID: "survivor", SerialNumber: "0010"}
	deleted := models.InventoryTag{ID: "deleted", SerialNumber: "0020"}
	prov := &fakePropertyProv{
		tree: &models.OWProvTreeNode{UUID: "site", Type: "entity", Name: "Site"},
		inventoryByToken: map[string]map[string][]models.InventoryTag{
			"owner": {"unassigned": {survivor, deleted}},
			"peer":  {"unassigned": {deleted}},
			"other": {"unassigned": {survivor}},
		},
	}
	property := NewPropertyService(prov, &fakePropertyGW{statuses: []models.GatewayDeviceStatus{
		{SerialNumber: survivor.SerialNumber, Connected: true},
		{SerialNumber: deleted.SerialNumber, Connected: true},
	}}).(*propertyService)
	denied := models.NewApiError(403, "Forbidden", "deletion denied")
	var deleteErr error = denied
	gatewayErr := errors.New("gateway cleanup failed")
	gatewayCalls := 0
	var fleet DeviceService
	readCount := func(token string, want int) {
		t.Helper()
		response, err := fleet.GetDevices(ctx, token, "", "", 0, 1, false, "online")
		if err != nil || response.TotalCount != want {
			t.Fatalf("%s: expected count %d, got %+v, error %v", token, want, response, err)
		}
	}
	fleet = NewDeviceServiceWithAvailability(fleetDeleteInventory{delete: func() error {
		if deleteErr == nil {
			prov.inventoryByToken["owner"]["unassigned"] = []models.InventoryTag{survivor}
			prov.inventoryByToken["peer"]["unassigned"] = nil
		}
		return deleteErr
	}}, fleetDeleteGateway{delete: func() error {
		gatewayCalls++
		readCount("owner", 1)
		readCount("peer", 0)
		readCount("other", 1)
		return gatewayErr
	}}, property)

	readCount("owner", 2)
	readCount("peer", 1)
	readCount("other", 1)
	if err := fleet.DeleteDevice(ctx, deleted.SerialNumber, "owner", "", ""); !errors.Is(err, denied) {
		t.Fatalf("expected deletion denial, got %v", err)
	}
	readCount("owner", 2)
	if gatewayCalls != 0 || prov.inventoryCalls != 3 {
		t.Fatal("denied deletion must leave caches and gateway unchanged")
	}

	started := time.Now()
	guard, generation := property.beginProjectionRefresh(principalCacheKey("new-caller"))
	deleteErr = nil
	if err := fleet.DeleteDevice(ctx, deleted.SerialNumber, "owner", "", ""); !errors.Is(err, gatewayErr) {
		t.Fatalf("expected gateway cleanup error, got %v", err)
	}
	if gatewayCalls != 1 || prov.inventoryCalls != 5 {
		t.Fatal("successful inventory deletion should refresh only affected callers")
	}
	if property.storeSharedInventory([]models.InventoryTag{deleted}, started, time.Now()) ||
		property.storeProjection(principalCacheKey("new-caller"), &authorizationProjection{refreshStartedAt: started}, guard, generation) {
		t.Fatal("a refresh started before deletion must not restore deleted inventory or authorization")
	}
}
