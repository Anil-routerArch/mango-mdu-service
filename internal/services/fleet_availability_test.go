package services

import (
	"context"
	"slices"
	"sync"
	"testing"

	"github.com/routerarchitects/mango-mdu-service/internal/gateway/owprov"
	"github.com/routerarchitects/mango-mdu-service/internal/models"
)

type fleetInventoryDetails struct {
	owprov.Client
	mu       sync.Mutex
	requests []string
	tags     map[string]models.InventoryTag
}

func (p *fleetInventoryDetails) GetInventoryItem(_ context.Context, serial, _, _, _ string) (*models.InventoryTag, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.requests = append(p.requests, serial)
	tag := p.tags[serial]
	return &tag, nil
}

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
	details := &fleetInventoryDetails{tags: map[string]models.InventoryTag{
		offline.SerialNumber: offline, firstOnline.SerialNumber: firstOnline,
		unassigned.SerialNumber: unassigned, other.SerialNumber: other, unknown.SerialNumber: unknown,
	}}
	property := NewPropertyService(prov, gw)
	fleet := NewDeviceServiceWithAvailability(details, nil, property)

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
	if want := []string{"0020", "0030", "0010", "0030", "0050", "0040"}; !slices.Equal(details.requests, want) {
		t.Fatalf("expected only matching page rows to be hydrated, got %v", details.requests)
	}
	if prov.inventoryCalls != 2 || gw.calls != 2 {
		t.Fatalf("expected cache reuse across pages, got %d inventory and %d status calls", prov.inventoryCalls, gw.calls)
	}
}
