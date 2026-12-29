package services

import (
	"context"
	"testing"
	"time"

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
