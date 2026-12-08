package services

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/routerarchitects/mango-mdu-service/internal/models"
)

func newDashboardTestServices(t *testing.T, prov *fakePropertyProv, gw propertyGatewayClient) (PropertyService, DashboardService) {
	t.Helper()
	property := NewPropertyService(prov, gw)
	dashboard, err := NewDashboardService(property)
	if err != nil {
		t.Fatalf("NewDashboardService failed: %v", err)
	}
	return property, dashboard
}

type dashboardGatewayFunc func(context.Context, []string, string) ([]models.GatewayDeviceStatus, error)

func (f dashboardGatewayFunc) GetDevicesStatus(ctx context.Context, serials []string, token, _, _ string) ([]models.GatewayDeviceStatus, error) {
	return f(ctx, serials, token)
}

func dashboardGatewayTestInventory() *fakePropertyProv {
	return &fakePropertyProv{
		tree:      &models.OWProvTreeNode{Type: "entity", Name: "Property A", UUID: "property-a"},
		inventory: map[string][]models.InventoryTag{"entity:property-a": {{ID: "inv-a", SerialNumber: "aa"}}},
	}
}

func TestDashboardSerializesEmptyDataQualityErrorsAsAnArray(t *testing.T) {
	_, dashboard := newDashboardTestServices(t, dashboardGatewayTestInventory(), &fakePropertyGW{
		statuses: []models.GatewayDeviceStatus{{SerialNumber: "aa", Connected: true}},
	})
	ctx := context.Background()
	const token = "Bearer caller-a"
	for _, request := range []struct {
		name string
		call func() (any, error)
	}{
		{"summary", func() (any, error) {
			return dashboard.GetSummary(ctx, token, "", "", models.DashboardSummaryQuery{ScopeType: "all", PageSize: 10})
		}},
		{"certificates", func() (any, error) {
			return dashboard.GetCertificates(ctx, token, "", "", models.DashboardCertificateQuery{ScopeType: "all", Status: "expired", Limit: 20})
		}},
		{"busiest-locations", func() (any, error) {
			return dashboard.GetBusiestLocations(ctx, token, "", "", models.DashboardBusiestLocationsQuery{ScopeType: "all", Limit: 20})
		}},
	} {
		t.Run(request.name, func(t *testing.T) {
			response, err := request.call()
			if err != nil {
				t.Fatal(err)
			}
			data, err := json.Marshal(response)
			if err != nil {
				t.Fatal(err)
			}
			var body struct {
				DataQuality struct {
					State  string          `json:"state"`
					Errors json.RawMessage `json:"errors"`
				} `json:"dataQuality"`
			}
			if err := json.Unmarshal(data, &body); err != nil {
				t.Fatal(err)
			}
			if body.DataQuality.State != "complete" || string(body.DataQuality.Errors) != "[]" {
				t.Fatalf("expected complete data with errors: [], got state %q and errors %s", body.DataQuality.State, body.DataQuality.Errors)
			}
		})
	}
}

func TestDashboardOWGWDenialInvalidatesFreshProjection(t *testing.T) {
	requests := []struct {
		name string
		call func(DashboardService, context.Context, string) error
	}{
		{"summary", func(d DashboardService, ctx context.Context, token string) error {
			_, err := d.GetSummary(ctx, token, "", "", models.DashboardSummaryQuery{ScopeType: "all", PageSize: 10})
			return err
		}},
		{"certificates", func(d DashboardService, ctx context.Context, token string) error {
			_, err := d.GetCertificates(ctx, token, "", "", models.DashboardCertificateQuery{ScopeType: "all", Status: "expired", Limit: 20})
			return err
		}},
		{"busiest-locations", func(d DashboardService, ctx context.Context, token string) error {
			_, err := d.GetBusiestLocations(ctx, token, "", "", models.DashboardBusiestLocationsQuery{ScopeType: "all", Limit: 20})
			return err
		}},
	}
	for _, code := range []int{http.StatusUnauthorized, http.StatusForbidden} {
		for _, request := range requests {
			t.Run(request.name+"/"+http.StatusText(code), func(t *testing.T) {
				property, dashboard := newDashboardTestServices(t, dashboardGatewayTestInventory(), &fakePropertyGW{
					err: models.NewApiError(code, http.StatusText(code)),
				})
				impl := property.(*propertyService)
				ctx := context.Background()
				token := "Bearer caller-a"
				if _, err := impl.getFreshAuthorizationProjection(ctx, token, "", ""); err != nil {
					t.Fatalf("prime the fresh projection: %v", err)
				}
				var apiErr models.ApiError
				if err := request.call(dashboard, ctx, token); !errors.As(err, &apiErr) || apiErr.ErrorCode != code {
					t.Fatalf("expected OWGW denial %d, got %v", code, err)
				}
				impl.projectionMu.RLock()
				_, retained := impl.projections[principalCacheKey(token)]
				impl.projectionMu.RUnlock()
				if retained {
					t.Fatal("the denied caller's projection was retained")
				}
			})
		}
	}
}

func TestDashboardOWGWServiceUnavailableKeepsPartialData(t *testing.T) {
	property, dashboard := newDashboardTestServices(t, dashboardGatewayTestInventory(), &fakePropertyGW{
		err: models.NewApiError(http.StatusServiceUnavailable, "Service Unavailable"),
	})
	token := "Bearer caller-a"
	result, err := dashboard.GetSummary(context.Background(), token, "", "", models.DashboardSummaryQuery{ScopeType: "all", PageSize: 10})
	if err != nil || result.DataQuality.State != "partial" || result.Summary.TotalDevices != 1 || result.Summary.UnknownDevices != 1 {
		t.Fatalf("expected partial data with authorized inventory, got %+v and %v", result, err)
	}
	if result.DataQuality.AsOf != "" {
		t.Fatalf("operational asOf must be omitted when status is unavailable, got %q", result.DataQuality.AsOf)
	}
	if result.DataQuality.AuthorizationAsOf == "" {
		t.Fatal("authorization timestamp must remain available")
	}
	impl := property.(*propertyService)
	impl.projectionMu.RLock()
	_, retained := impl.projections[principalCacheKey(token)]
	impl.projectionMu.RUnlock()
	if !retained {
		t.Fatal("an operational outage invalidated the authorization projection")
	}
}

func TestDashboardOWGWDenialIsIsolatedByCaller(t *testing.T) {
	const deniedToken, allowedToken = "Bearer denied", "Bearer allowed"
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	property, dashboard := newDashboardTestServices(t, dashboardGatewayTestInventory(), dashboardGatewayFunc(
		func(ctx context.Context, serials []string, token string) ([]models.GatewayDeviceStatus, error) {
			if token == deniedToken {
				started <- struct{}{}
				select {
				case <-release:
					return nil, models.NewApiError(http.StatusForbidden, "Forbidden")
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			}
			return []models.GatewayDeviceStatus{{SerialNumber: serials[0], Connected: true}}, nil
		},
	))
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	query := models.DashboardSummaryQuery{ScopeType: "all", PageSize: 10}
	denied := make(chan error, 1)
	go func() {
		_, err := dashboard.GetSummary(ctx, deniedToken, "", "", query)
		denied <- err
	}()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("the denied caller did not start an OWGW request")
	}
	result, err := dashboard.GetSummary(ctx, allowedToken, "", "", query)
	close(release)
	if err != nil || result.Summary.OnlineDevices != 1 {
		t.Fatalf("the allowed caller did not get its own OWGW response: %+v, %v", result, err)
	}
	select {
	case err := <-denied:
		var apiErr models.ApiError
		if !errors.As(err, &apiErr) || apiErr.ErrorCode != http.StatusForbidden {
			t.Fatalf("expected the denied caller to receive 403, got %v", err)
		}
	case <-ctx.Done():
		t.Fatal("the denied caller did not receive a response")
	}
	impl := property.(*propertyService)
	impl.projectionMu.RLock()
	defer impl.projectionMu.RUnlock()
	if impl.projections[principalCacheKey(deniedToken)] != nil || impl.projections[principalCacheKey(allowedToken)] == nil {
		t.Fatal("the denial must invalidate only the denied caller's projection")
	}
}

func TestPropertyPortfolioOWGWDenialRemainsPartial(t *testing.T) {
	property := NewPropertyService(dashboardGatewayTestInventory(), &fakePropertyGW{
		err: models.NewApiError(http.StatusForbidden, "Forbidden"),
	})
	result, err := property.GetPortfolio(context.Background(), "Bearer caller-a", "", "")
	if err != nil || result.DataQuality.State != "partial" || len(result.DataQuality.Errors) == 0 ||
		result.DataQuality.Errors[0].Code != "STATUS_BATCH_UNAVAILABLE" {
		t.Fatalf("expected the Property endpoint to preserve partial-data behavior, got %+v and %v", result, err)
	}
}

func TestDashboardSummaryUsesAuthorizedAssignedInventory(t *testing.T) {
	sanityHealthy, sanityLow := 95.0, 62.0
	prov := &fakePropertyProv{
		tree: &models.OWProvTreeNode{
			Type: "entity", Name: "Property A", UUID: "property-a",
			Venues: []models.OWProvTreeNode{{Type: "venue", Name: "Floor 3", UUID: "venue-a"}},
		},
		inventory: map[string][]models.InventoryTag{
			"entity:property-a": {{ID: "inv-a", SerialNumber: "aa", Name: "AP-A"}},
			"venue:venue-a": {
				{ID: "inv-b", SerialNumber: "bb", Name: "AP-B"},
				{ID: "inv-c", SerialNumber: "cc", Name: "AP-C"},
				{ID: "inv-d", SerialNumber: "dd", Name: "AP-D"},
			},
		},
	}
	_, dashboard := newDashboardTestServices(t, prov, &fakePropertyGW{statuses: []models.GatewayDeviceStatus{
		{SerialNumber: "aa", Connected: true, Sanity: &sanityHealthy},
		{SerialNumber: "bb", Connected: false},
		{SerialNumber: "cc", Connected: true, Sanity: &sanityLow},
	}})

	result, err := dashboard.GetSummary(context.Background(), "Bearer caller-a", "req", "corr", models.DashboardSummaryQuery{
		ScopeType: "all", Issue: "all", PageSize: 10,
	})
	if err != nil {
		t.Fatalf("GetSummary failed: %v", err)
	}
	if result.Summary.TotalDevices != 4 || result.Summary.OnlineDevices != 2 || result.Summary.OfflineDevices != 1 || result.Summary.UnknownDevices != 1 {
		t.Fatalf("unexpected connectivity summary: %+v", result.Summary)
	}
	if result.Summary.SanityMeasuredDevices != 2 || result.Summary.SanityUnavailableDevices != 0 {
		t.Fatalf("unexpected sanity summary: %+v", result.Summary)
	}
	if result.Summary.AffectedLocations != 1 || result.Attention.TotalCount != 1 || len(result.Attention.Items) != 1 {
		t.Fatalf("unexpected attention aggregation: summary=%+v attention=%+v", result.Summary, result.Attention)
	}
	item := result.Attention.Items[0]
	if item.ScopeID != "venue-a" || item.AffectedDevices != 2 || item.OfflineDevices != 1 || item.UnknownDevices != 1 {
		t.Fatalf("unexpected direct-location issue row: %+v", item)
	}
	if len(item.VisiblePath) != 2 || item.VisiblePath[0] != "Property A" || item.VisiblePath[1] != "Floor 3" {
		t.Fatalf("unexpected authorized visible path: %#v", item.VisiblePath)
	}
	if result.DataQuality.State != "partial" || !result.DataQuality.InventoryAuthoritative || result.DataQuality.UnknownDeviceCount != 1 {
		t.Fatalf("unexpected dashboard data quality: %+v", result.DataQuality)
	}
	if result.Summary.OnlinePercent == nil || *result.Summary.OnlinePercent != 50.0 {
		t.Fatalf("unexpected online percentage: %v", result.Summary.OnlinePercent)
	}
}

func TestDashboardSummaryFiltersAttentionWithoutChangingKPIs(t *testing.T) {
	sanityLow := 75.0
	prov := &fakePropertyProv{
		tree: &models.OWProvTreeNode{Type: "entity", Name: "Property A", UUID: "property-a", Venues: []models.OWProvTreeNode{
			{Type: "venue", Name: "Offline Venue", UUID: "venue-offline"},
			{Type: "venue", Name: "Unknown Venue", UUID: "venue-unknown"},
		}},
		inventory: map[string][]models.InventoryTag{
			"venue:venue-offline": {{ID: "inv-a", SerialNumber: "aa"}},
			"venue:venue-unknown": {{ID: "inv-b", SerialNumber: "bb"}},
		},
	}
	_, dashboard := newDashboardTestServices(t, prov, &fakePropertyGW{statuses: []models.GatewayDeviceStatus{
		{SerialNumber: "aa", Connected: false},
		{SerialNumber: "bb", Connected: true, Sanity: &sanityLow},
	}})
	// Add a third Device without an OWGW result so the factual unknown filter
	// can be exercised without classifying the valid sanity value.
	prov.inventory["venue:venue-unknown"] = append(prov.inventory["venue:venue-unknown"], models.InventoryTag{ID: "inv-c", SerialNumber: "cc"})

	result, err := dashboard.GetSummary(context.Background(), "Bearer caller-a", "", "", models.DashboardSummaryQuery{
		ScopeType: "all", Issue: "unknown", Search: "unknown", PageSize: 10,
	})
	if err != nil {
		t.Fatalf("GetSummary failed: %v", err)
	}
	if result.Summary.TotalDevices != 3 || result.Summary.AffectedLocations != 2 {
		t.Fatalf("filters must not change global KPIs: %+v", result.Summary)
	}
	if result.Attention.TotalCount != 1 || result.Attention.Items[0].ScopeID != "venue-unknown" {
		t.Fatalf("unexpected filtered attention rows: %+v", result.Attention)
	}
}

func TestDashboardCertificatesAreDeviceWiseBoundedAndAuthorizationScoped(t *testing.T) {
	now := time.Now().UTC()
	expiredAt := now.Add(-24 * time.Hour).Unix()
	upcomingAt := now.Add(72 * time.Hour).Unix()
	foreignAt := now.Add(48 * time.Hour).Unix()
	prov := &fakePropertyProv{
		tree: &models.OWProvTreeNode{Type: "entity", Name: "Property A", UUID: "property-a"},
		inventory: map[string][]models.InventoryTag{"entity:property-a": {
			{ID: "inv-a", SerialNumber: "aa", Name: "Expired AP"},
			{ID: "inv-b", SerialNumber: "bb", Name: "Upcoming AP"},
			{ID: "inv-c", SerialNumber: "cc", Name: "Unknown AP"},
		}},
	}
	_, dashboard := newDashboardTestServices(t, prov, &fakePropertyGW{statuses: []models.GatewayDeviceStatus{
		{SerialNumber: "aa", Connected: true, CertificateExpiryDate: &expiredAt},
		{SerialNumber: "bb", Connected: true, CertificateExpiryDate: &upcomingAt},
		{SerialNumber: "cc", Connected: true},
		// A downstream over-return must never enter the caller's Dashboard.
		{SerialNumber: "foreign", Connected: true, CertificateExpiryDate: &foreignAt},
	}})

	result, err := dashboard.GetSummary(context.Background(), "Bearer restricted", "", "", models.DashboardSummaryQuery{
		ScopeType: "all", Issue: "all", PageSize: 10,
	})
	if err != nil {
		t.Fatalf("GetSummary failed: %v", err)
	}
	certs := result.Certificates
	if certs.KnownExpiryDevices != 2 || certs.UnknownExpiryDevices != 1 || certs.ExpiredDevices != 1 {
		t.Fatalf("unexpected certificate counts: %+v", certs)
	}
	if len(certs.Expired) != 1 || certs.Expired[0].SerialNumber != "aa" {
		t.Fatalf("unexpected expired certificate list: %+v", certs.Expired)
	}
	if len(certs.NextExpirations) != 1 || certs.NextExpirations[0].SerialNumber != "bb" {
		t.Fatalf("unexpected upcoming certificate list: %+v", certs.NextExpirations)
	}
	for _, item := range append(append([]models.DashboardCertificateItem{}, certs.Expired...), certs.NextExpirations...) {
		if item.SerialNumber == "foreign" {
			t.Fatal("unauthorized downstream certificate was exposed")
		}
	}
}

func TestDashboardSummaryRejectsUnauthorizedScopeBeforeStatusLookup(t *testing.T) {
	prov := dashboardGatewayTestInventory()
	gw := &fakePropertyGW{statuses: []models.GatewayDeviceStatus{{SerialNumber: "bb", Connected: true}}}
	property, dashboard := newDashboardTestServices(t, prov, gw)
	ctx := context.Background()
	const token = "Bearer restricted"
	query := models.DashboardSummaryQuery{ScopeType: "venue", ScopeID: "new-venue", Issue: "all", PageSize: 10}

	assertScopeMissing := func() {
		t.Helper()
		_, err := dashboard.GetSummary(ctx, token, "", "", query)
		var apiErr models.ApiError
		if !errors.As(err, &apiErr) || apiErr.ErrorCode != http.StatusNotFound {
			t.Fatalf("expected authorization-safe 404, got %v", err)
		}
	}
	for range 3 {
		assertScopeMissing()
	}

	prov.mu.Lock()
	prov.tree.Venues = []models.OWProvTreeNode{{Type: "venue", Name: "New Venue", UUID: query.ScopeID}}
	prov.inventory["venue:"+query.ScopeID] = []models.InventoryTag{{ID: "inv-b", SerialNumber: "bb"}}
	prov.mu.Unlock()
	assertScopeMissing()

	prov.mu.Lock()
	treeCalls, inventoryCalls := prov.treeCalls, prov.inventoryCalls
	prov.mu.Unlock()
	if treeCalls != 1 || inventoryCalls != 1 {
		t.Fatalf("scope misses should reuse the fresh projection, got %d hierarchy and %d inventory calls", treeCalls, inventoryCalls)
	}
	gw.mu.Lock()
	statusCalls := gw.calls
	gw.mu.Unlock()
	if statusCalls != 0 {
		t.Fatalf("unauthorized scope must not trigger OWGW status retrieval, got %d calls", statusCalls)
	}

	impl := property.(*propertyService)
	impl.projectionMu.Lock()
	impl.projections[principalCacheKey(token)].fetchedAt = time.Now().Add(-propertyCacheTTL)
	impl.projectionMu.Unlock()

	result, err := dashboard.GetSummary(ctx, token, "", "", query)
	if err != nil || result.Scope.ID != query.ScopeID || result.Summary.OnlineDevices != 1 {
		t.Fatalf("expected newly authorized venue after normal projection refresh, got %+v and %v", result, err)
	}
}

func TestDashboardExpiredProjectionFailsClosedOnAuthorizationDenial(t *testing.T) {
	prov := &fakePropertyProv{
		tree:      &models.OWProvTreeNode{Type: "entity", Name: "Property A", UUID: "property-a"},
		inventory: map[string][]models.InventoryTag{"entity:property-a": {{ID: "inv-a", SerialNumber: "aa"}}},
	}
	property, dashboard := newDashboardTestServices(t, prov, &fakePropertyGW{statuses: []models.GatewayDeviceStatus{{SerialNumber: "aa", Connected: true}}})
	query := models.DashboardSummaryQuery{ScopeType: "all", Issue: "all", PageSize: 10}
	if _, err := dashboard.GetSummary(context.Background(), "Bearer revoked", "", "", query); err != nil {
		t.Fatalf("initial GetSummary failed: %v", err)
	}

	impl := property.(*propertyService)
	key := principalCacheKey("Bearer revoked")
	impl.projectionMu.Lock()
	impl.projections[key].fetchedAt = time.Now().Add(-propertyCacheTTL)
	impl.projectionMu.Unlock()
	prov.mu.Lock()
	prov.treeErr = models.NewApiError(http.StatusForbidden, "Forbidden", "Access denied")
	prov.mu.Unlock()

	_, err := dashboard.GetSummary(context.Background(), "Bearer revoked", "", "", query)
	var apiErr models.ApiError
	if !errors.As(err, &apiErr) || apiErr.ErrorCode != http.StatusForbidden {
		t.Fatalf("expected fresh authorization denial, got %v", err)
	}
	impl.projectionMu.RLock()
	_, stillCached := impl.projections[key]
	impl.projectionMu.RUnlock()
	if stillCached {
		t.Fatal("explicit OWPROV denial must invalidate the cached Dashboard projection")
	}
}

func TestDashboardSummaryAggregatesClientsAndUpstreamDistributions(t *testing.T) {
	memHigh, memNormal, memZero := 91.5, 42.0, 0.0
	tempHigh, tempNormal, tempZero := 82.0, 54.0, 0.0
	loadHigh, loadNormal, loadZero := 2.8, 0.45, 0.0

	prov := &fakePropertyProv{
		tree: &models.OWProvTreeNode{
			Type: "entity", Name: "Property A", UUID: "property-a",
			Venues: []models.OWProvTreeNode{{Type: "venue", Name: "Tower 1", UUID: "venue-1"}},
		},
		inventory: map[string][]models.InventoryTag{
			"entity:property-a": {
				{ID: "inv-1", SerialNumber: "ap-1", Name: "Lobby AP", DeviceType: "EA8300"},
				{ID: "inv-2", SerialNumber: "ap-2", Name: "Offline AP", DeviceType: "ECW5211"},
			},
			"venue:venue-1": {
				{ID: "inv-3", SerialNumber: "ap-3", Name: "Roof AP"},
				{ID: "inv-4", SerialNumber: "ap-4", Name: "Hall AP", DeviceType: "UAP6"},
				{ID: "inv-5", SerialNumber: "ap-5", Name: "Pool AP", DeviceType: "UAP6"},
				{ID: "inv-6", SerialNumber: "ap-6", Name: "Gym AP", DeviceType: "UAP6"},
				{ID: "inv-7", SerialNumber: "ap-7", Name: "Spa AP", DeviceType: "UAP6"},
				{ID: "inv-8", SerialNumber: "ap-8", Name: "Deck AP", DeviceType: "UAP6"},
				{ID: "inv-9", SerialNumber: "ap-9", Name: "Unknown AP"},
			},
		},
	}

	_, dashboard := newDashboardTestServices(t, prov, &fakePropertyGW{statuses: []models.GatewayDeviceStatus{
		{
			SerialNumber: "ap-1", Connected: true, Firmware: "v3.0.1",
			Associations2G: 5, Associations5G: 12, Associations6G: 3,
			MemoryUsed: &memHigh, Temperature: &tempHigh, Load: &loadHigh,
		},
		{
			// Offline APs must not contribute clients or resource measurements even if cached counts exist.
			SerialNumber: "ap-2", Connected: false, Firmware: "v2.9.0",
			Associations2G: 99, Associations5G: 88, Associations6G: 77,
			MemoryUsed: &memHigh, Temperature: &tempHigh, Load: &loadHigh,
		},
		{
			// Unmeasured 0.0 OWGW defaults must not count as measured; model falls back to Compatible.
			SerialNumber: "ap-3", Connected: true, Firmware: "v3.0.2", Compatible: "tip-ap3",
			Associations2G: 2, Associations5G: 4, Associations6G: 0,
			MemoryUsed: &memZero, Temperature: &tempZero, Load: &loadZero,
		},
		{SerialNumber: "ap-4", Connected: true, Firmware: "v3.0.3", MemoryUsed: &memHigh, Temperature: &tempNormal, Load: &loadNormal},
		{SerialNumber: "ap-5", Connected: true, Firmware: "v3.0.4", MemoryUsed: &memNormal, Temperature: &tempHigh, Load: &loadNormal},
		{SerialNumber: "ap-6", Connected: true, Firmware: "v3.0.5", MemoryUsed: &memNormal, Temperature: &tempNormal, Load: &loadHigh},
		{SerialNumber: "ap-7", Connected: true, Firmware: "v3.0.6", MemoryUsed: &memHigh, Temperature: &tempNormal, Load: &loadHigh},
		{SerialNumber: "ap-8", Connected: true, Firmware: "v3.0.7", MemoryUsed: &memNormal, Temperature: &tempHigh, Load: &loadHigh},
	}})

	result, err := dashboard.GetSummary(context.Background(), "Bearer caller-a", "", "", models.DashboardSummaryQuery{
		ScopeType: "all", Issue: "all", PageSize: 10,
	})
	if err != nil {
		t.Fatalf("GetSummary failed: %v", err)
	}

	if result.Clients.TotalClients != 26 || result.Clients.Clients2G != 7 || result.Clients.Clients5G != 16 || result.Clients.Clients6G != 3 || result.Clients.DevicesWithData != 7 {
		t.Fatalf("unexpected client band summary: %+v", result.Clients)
	}

	if result.Firmware.DistinctCount != 8 || len(result.Firmware.Items) != 6 || result.Firmware.OtherCount != 2 || result.Firmware.UnknownCount != 1 {
		t.Fatalf("unexpected firmware distribution: %+v", result.Firmware)
	}

	if result.Models.UnknownCount != 1 || result.Models.DistinctCount != 4 || result.Models.Items[0].Name != "UAP6" || result.Models.Items[0].Count != 5 {
		t.Fatalf("unexpected model distribution: %+v", result.Models)
	}

}

func TestDashboardReflectsFreshKafkaClientTelemetry(t *testing.T) {
	staleTemp := 85.0
	staleMem := 56.2
	staleLoad := 0.59
	prov := &fakePropertyProv{
		tree:      &models.OWProvTreeNode{Type: "entity", Name: "Property A", UUID: "property-a"},
		inventory: map[string][]models.InventoryTag{"entity:property-a": {{ID: "inv-1", SerialNumber: "60cf84f22290", Name: "60cf84f22290"}}},
	}
	gw := &fakePropertyGW{statuses: []models.GatewayDeviceStatus{{
		SerialNumber: "60cf84f22290", Connected: true,
		MemoryUsed: &staleMem, Temperature: &staleTemp, Load: &staleLoad,
		Associations2G: 1, Associations5G: 1,
	}}}
	property, dashboard := newDashboardTestServices(t, prov, gw)

	initial, err := dashboard.GetSummary(context.Background(), "Bearer caller-a", "", "", models.DashboardSummaryQuery{
		ScopeType: "all", Issue: "all", PageSize: 10,
	})
	if err != nil {
		t.Fatalf("initial GetSummary failed: %v", err)
	}
	if initial.Clients.TotalClients != 2 {
		t.Fatalf("expected initial client total, got %+v", initial.Clients)
	}

	freshMem := 55.7
	freshLoad := 0.35
	freshTemp := 63.0
	a2, a5, a6 := 1, 2, 0
	property.UpdateDeviceStatus(DeviceStatusUpdate{
		EventType:            "state",
		SerialNumber:         "60cf84f22290",
		MemoryUsed:           &freshMem,
		Load:                 &freshLoad,
		Temperature:          &freshTemp,
		Associations2G:       &a2,
		Associations5G:       &a5,
		Associations6G:       &a6,
		ObservedAt:           time.Now().Truncate(time.Second),
		SourceTimestampValid: true,
	})

	updated, err := dashboard.GetSummary(context.Background(), "Bearer caller-a", "", "", models.DashboardSummaryQuery{
		ScopeType: "all", Issue: "all", PageSize: 10,
	})
	if err != nil {
		t.Fatalf("updated GetSummary failed: %v", err)
	}
	if updated.Clients.TotalClients != 3 || updated.Clients.Clients5G != 2 {
		t.Fatalf("expected updated band counts from Kafka state, got %+v", updated.Clients)
	}

}

func TestDashboardAssociationOrderingAndFreshness(t *testing.T) {
	const serial = "aa"
	base := time.Now().Truncate(time.Second).Add(-40 * time.Second)
	newFixture := func(t *testing.T) (*propertyService, DashboardService) {
		t.Helper()
		property, dashboard := newDashboardTestServices(t, dashboardGatewayTestInventory(), &fakePropertyGW{
			err: models.NewApiError(http.StatusServiceUnavailable, "Service Unavailable"),
		})
		return property.(*propertyService), dashboard
	}
	merge := func(svc *propertyService, count int, online bool, started, at time.Time) {
		svc.mergeOWGWStatuses(map[string]models.GatewayDeviceStatus{
			serial: {SerialNumber: serial, Connected: online, Associations5G: count},
		}, started, at)
	}
	updateAssociations := func(svc *propertyService, count int, at time.Time) {
		zero := 0
		svc.UpdateDeviceStatus(DeviceStatusUpdate{
			EventType: "state", SerialNumber: serial, ObservedAt: at, SourceTimestampValid: true,
			Associations2G: &zero, Associations5G: &count, Associations6G: &zero,
		})
	}
	updateMemory := func(svc *propertyService, at time.Time) {
		memory := 25.0
		svc.UpdateDeviceStatus(DeviceStatusUpdate{
			EventType: "state", SerialNumber: serial, ObservedAt: at, SourceTimestampValid: true, MemoryUsed: &memory,
		})
	}
	getSummary := func(t *testing.T, dashboard DashboardService) *models.DashboardSummaryResponse {
		t.Helper()
		result, err := dashboard.GetSummary(context.Background(), "Bearer caller-a", "", "", models.DashboardSummaryQuery{
			ScopeType: "all", Issue: "all", PageSize: 10,
		})
		if err != nil {
			t.Fatal(err)
		}
		return result
	}

	t.Run("memory update leaves associations independent of an overlapping OWGW refresh", func(t *testing.T) {
		svc, dashboard := newFixture(t)
		merge(svc, 1, true, base, base)
		updateMemory(svc, base.Add(2*time.Second))
		merge(svc, 8, true, base.Add(time.Second), base.Add(3*time.Second))

		result := getSummary(t, dashboard)
		if result.Clients.TotalClients != 8 || result.Clients.DevicesWithData != 1 {
			t.Fatalf("expected newer OWGW client counts, got %+v", result.Clients)
		}
		statuses, _, _, _, _ := svc.readStatusCache([]string{serial}, time.Now())
		if memory := statuses[serial].MemoryUsed; memory == nil || *memory != 25 {
			t.Fatalf("expected the newer Kafka memory measurement, got %v", memory)
		}
	})

	t.Run("newer Kafka associations survive older OWGW results and omissions", func(t *testing.T) {
		svc, dashboard := newFixture(t)
		merge(svc, 1, true, base, base)
		updateAssociations(svc, 8, base.Add(2*time.Second))
		merge(svc, 3, true, base.Add(time.Second), base.Add(3*time.Second))
		svc.markMissingOWGWStatuses([]string{serial}, nil, base.Add(time.Second), base.Add(4*time.Second))

		result := getSummary(t, dashboard)
		if result.Clients.TotalClients != 8 || result.Clients.DevicesWithData != 1 || result.DataQuality.State != "complete" {
			t.Fatalf("expected the newer Kafka counts without a missing marker, got %+v, %+v", result.Clients, result.DataQuality)
		}
	})

	for _, source := range []string{"Kafka disconnect", "OWGW offline status"} {
		t.Run(source+" blocks delayed associations after reconnect", func(t *testing.T) {
			svc, dashboard := newFixture(t)
			merge(svc, 20, true, base, base)
			if source == "Kafka disconnect" {
				offline := false
				svc.UpdateDeviceStatus(DeviceStatusUpdate{
					EventType: "connection", SerialNumber: serial, Connected: &offline,
					ObservedAt: base.Add(20 * time.Second), SourceTimestampValid: true,
				})
			} else {
				merge(svc, 20, false, base.Add(20*time.Second), base.Add(20*time.Second))
			}
			updateAssociations(svc, 20, base.Add(15*time.Second))
			online := true
			svc.UpdateDeviceStatus(DeviceStatusUpdate{
				EventType: "connection", SerialNumber: serial, Connected: &online,
				ObservedAt: base.Add(30 * time.Second), SourceTimestampValid: true,
			})

			result := getSummary(t, dashboard)
			if result.Summary.OnlineDevices != 1 || result.Clients.TotalClients != 0 || result.Clients.DevicesWithData != 0 {
				t.Fatalf("expected online with no current client measurement, got %+v, %+v", result.Summary, result.Clients)
			}
			updateAssociations(svc, 0, base.Add(31*time.Second))
			result = getSummary(t, dashboard)
			if result.Clients.TotalClients != 0 || result.Clients.DevicesWithData != 1 {
				t.Fatalf("expected an explicit zero to count as a measurement, got %+v", result.Clients)
			}
		})
	}

	t.Run("expired associations do not contribute while connectivity stays fresh", func(t *testing.T) {
		svc, dashboard := newFixture(t)
		old := base.Add(-2 * propertyMaxStaleAge)
		merge(svc, 8, true, old, old)
		online := true
		svc.UpdateDeviceStatus(DeviceStatusUpdate{
			EventType: "connection", SerialNumber: serial, Connected: &online, ObservedAt: base, SourceTimestampValid: true,
		})
		updateMemory(svc, base)

		result := getSummary(t, dashboard)
		if result.Summary.OnlineDevices != 1 || result.Clients.TotalClients != 0 || result.Clients.DevicesWithData != 0 || result.BusiestLocations.TotalCount != 0 {
			t.Fatalf("expected expired counts excluded from both Dashboard lists, got %+v, %+v, %+v", result.Summary, result.Clients, result.BusiestLocations)
		}
		page, err := dashboard.GetBusiestLocations(context.Background(), "Bearer caller-a", "", "", models.DashboardBusiestLocationsQuery{ScopeType: "all", Limit: 20})
		if err != nil || page.TotalCount != 0 {
			t.Fatalf("expected expired counts excluded from paginated busiest locations, got %+v and %v", page, err)
		}
	})
}

func TestDashboardGetCertificatesPaginatesAuthorizedResultsDeterministically(t *testing.T) {
	now := time.Now().UTC()
	var inventory []models.InventoryTag
	var statuses []models.GatewayDeviceStatus
	for i := 0; i < 8; i++ {
		serial := "exp-" + string(rune('a'+i))
		exp := now.Add(-time.Duration(i+1) * 24 * time.Hour).Unix()
		inventory = append(inventory, models.InventoryTag{ID: "inv-" + serial, SerialNumber: serial, Name: "Expired " + serial})
		statuses = append(statuses, models.GatewayDeviceStatus{SerialNumber: serial, Connected: true, CertificateExpiryDate: &exp})
	}
	for i := 0; i < 12; i++ {
		serial := "upc-" + string(rune('a'+i))
		exp := now.Add(time.Duration(i+1) * 24 * time.Hour).Unix()
		inventory = append(inventory, models.InventoryTag{ID: "inv-" + serial, SerialNumber: serial, Name: "Upcoming " + serial})
		statuses = append(statuses, models.GatewayDeviceStatus{SerialNumber: serial, Connected: true, CertificateExpiryDate: &exp})
	}
	// Equal expiry timestamps must sort deterministically by serial number across summary and pages.
	sameExp := now.Add(-12 * time.Hour).Unix()
	inventory = append(inventory,
		models.InventoryTag{ID: "inv-tie-b", SerialNumber: "tie-b", Name: "Tie B"},
		models.InventoryTag{ID: "inv-tie-a", SerialNumber: "tie-a", Name: "Tie A"},
	)
	statuses = append(statuses,
		models.GatewayDeviceStatus{SerialNumber: "tie-b", Connected: true, CertificateExpiryDate: &sameExp},
		models.GatewayDeviceStatus{SerialNumber: "tie-a", Connected: true, CertificateExpiryDate: &sameExp},
	)
	// Unauthorized downstream record must never appear in paginated results.
	foreignExp := now.Add(-2 * time.Hour).Unix()
	statuses = append(statuses, models.GatewayDeviceStatus{SerialNumber: "foreign-ap", Connected: true, CertificateExpiryDate: &foreignExp})

	prov := &fakePropertyProv{
		tree: &models.OWProvTreeNode{
			Type: "entity", Name: "Property A", UUID: "property-a",
			Venues: []models.OWProvTreeNode{{Type: "venue", Name: "Venue 1", UUID: "venue-1"}},
		},
		inventory: map[string][]models.InventoryTag{
			"entity:property-a": inventory[:5],
			"venue:venue-1":     inventory[5:],
		},
	}
	_, dashboard := newDashboardTestServices(t, prov, &fakePropertyGW{statuses: statuses})

	summary, err := dashboard.GetSummary(context.Background(), "Bearer caller-a", "", "", models.DashboardSummaryQuery{
		ScopeType: "all", Issue: "all", PageSize: 10,
	})
	if err != nil {
		t.Fatalf("GetSummary failed: %v", err)
	}
	if summary.Certificates.ExpiredDevices != 10 || summary.Certificates.KnownExpiryDevices != 22 {
		t.Fatalf("unexpected summary certificate counts: %+v", summary.Certificates)
	}
	if summary.Certificates.Expired[0].SerialNumber != "tie-a" || summary.Certificates.Expired[1].SerialNumber != "tie-b" {
		t.Fatalf("expected deterministic serial tie-breaker in summary, got %+v", summary.Certificates.Expired[:2])
	}

	page2, err := dashboard.GetCertificates(context.Background(), "Bearer caller-a", "", "", models.DashboardCertificateQuery{
		ScopeType: "all", Status: "expired", Offset: 5, Limit: 3,
	})
	if err != nil {
		t.Fatalf("GetCertificates expired page 2 failed: %v", err)
	}
	if page2.TotalCount != 10 || len(page2.Items) != 3 || page2.NextOffset == nil || *page2.NextOffset != 8 {
		t.Fatalf("unexpected expired page 2 metadata: %+v", page2)
	}
	if page2.Items[0].SerialNumber != "exp-d" || page2.Items[2].SerialNumber != "exp-f" {
		t.Fatalf("unexpected expired page 2 items: %+v", page2.Items)
	}

	page3, err := dashboard.GetCertificates(context.Background(), "Bearer caller-a", "", "", models.DashboardCertificateQuery{
		ScopeType: "all", Status: "expired", Offset: 8, Limit: 5,
	})
	if err != nil {
		t.Fatalf("GetCertificates expired page 3 failed: %v", err)
	}
	if len(page3.Items) != 2 || page3.NextOffset != nil {
		t.Fatalf("expected terminal expired page without nextOffset, got %+v", page3)
	}

	upcomingPage, err := dashboard.GetCertificates(context.Background(), "Bearer caller-a", "", "", models.DashboardCertificateQuery{
		ScopeType: "venue", ScopeID: "venue-1", Status: "upcoming", Offset: 10, Limit: 10,
	})
	if err != nil {
		t.Fatalf("GetCertificates upcoming venue page failed: %v", err)
	}
	if upcomingPage.TotalCount != 12 || len(upcomingPage.Items) != 2 || upcomingPage.NextOffset != nil {
		t.Fatalf("unexpected upcoming venue page: %+v", upcomingPage)
	}
	if upcomingPage.Items[0].SerialNumber != "upc-k" || upcomingPage.Items[1].SerialNumber != "upc-l" {
		t.Fatalf("unexpected upcoming venue page items: %+v", upcomingPage.Items)
	}
}

func TestDashboardGetCertificatesRejectsUnauthorizedScopeBeforeStatusLookup(t *testing.T) {
	prov := &fakePropertyProv{
		tree:      &models.OWProvTreeNode{Type: "entity", Name: "Property A", UUID: "property-a"},
		inventory: map[string][]models.InventoryTag{"entity:property-a": {{ID: "inv-a", SerialNumber: "aa"}}},
	}
	gw := &fakePropertyGW{statuses: []models.GatewayDeviceStatus{{SerialNumber: "aa", Connected: true}}}
	_, dashboard := newDashboardTestServices(t, prov, gw)

	_, err := dashboard.GetCertificates(context.Background(), "Bearer restricted", "", "", models.DashboardCertificateQuery{
		ScopeType: "venue", ScopeID: "foreign-venue", Status: "expired", Offset: 0, Limit: 20,
	})
	var apiErr models.ApiError
	if !errors.As(err, &apiErr) || apiErr.ErrorCode != http.StatusNotFound {
		t.Fatalf("expected authorization-safe 404, got %v", err)
	}
	gw.mu.Lock()
	defer gw.mu.Unlock()
	if gw.calls != 0 {
		t.Fatalf("unauthorized scope must not trigger OWGW status retrieval, got %d calls", gw.calls)
	}
}

func TestDashboardBusiestLocationsGroupsByLocationAndPaginatesAuthorizedResults(t *testing.T) {
	venues := make([]models.OWProvTreeNode, 0, 13)
	inventory := make(map[string][]models.InventoryTag, 14)
	statuses := make([]models.GatewayDeviceStatus, 0, 16)

	// Create 12 venues with positive client counts and 1 venue with only an offline AP carrying stale counts.
	for i := 0; i < 12; i++ {
		venueID := "venue-" + string(rune('a'+i))
		serial := "ap-" + string(rune('a'+i))
		venues = append(venues, models.OWProvTreeNode{Type: "venue", Name: "Venue " + string(rune('A'+i)), UUID: venueID})
		inventory["venue:"+venueID] = []models.InventoryTag{{ID: "inv-" + serial, SerialNumber: serial, Name: serial}}
		statuses = append(statuses, models.GatewayDeviceStatus{
			SerialNumber: serial, Connected: true,
			Associations2G: 1, Associations5G: i + 1, Associations6G: 0,
		})
	}
	// Add a second online AP to venue-a so its total aggregates both APs (1+1 + 3+4+1 = 10 total clients).
	inventory["venue:venue-a"] = append(inventory["venue:venue-a"], models.InventoryTag{ID: "inv-ap-a2", SerialNumber: "ap-a2", Name: "ap-a2"})
	statuses = append(statuses, models.GatewayDeviceStatus{
		SerialNumber: "ap-a2", Connected: true,
		Associations2G: 3, Associations5G: 4, Associations6G: 1,
	})
	// Venue with offline device carrying stale associations must be excluded from busiest locations.
	venues = append(venues, models.OWProvTreeNode{Type: "venue", Name: "Offline Venue", UUID: "venue-offline"})
	inventory["venue:venue-offline"] = []models.InventoryTag{{ID: "inv-off", SerialNumber: "ap-off", Name: "ap-off"}}
	statuses = append(statuses, models.GatewayDeviceStatus{
		SerialNumber: "ap-off", Connected: false,
		Associations2G: 99, Associations5G: 99, Associations6G: 99,
	})
	// Direct Property assignment with 2 clients.
	inventory["entity:property-a"] = []models.InventoryTag{{ID: "inv-prop", SerialNumber: "ap-prop", Name: "ap-prop"}}
	statuses = append(statuses, models.GatewayDeviceStatus{
		SerialNumber: "ap-prop", Connected: true,
		Associations2G: 1, Associations5G: 1, Associations6G: 0,
	})
	// Unauthorized downstream record must never enter busiest locations.
	statuses = append(statuses, models.GatewayDeviceStatus{
		SerialNumber: "foreign-ap", Connected: true,
		Associations2G: 500, Associations5G: 500,
	})

	prov := &fakePropertyProv{
		tree:      &models.OWProvTreeNode{Type: "entity", Name: "Property A", UUID: "property-a", Venues: venues},
		inventory: inventory,
	}
	_, dashboard := newDashboardTestServices(t, prov, &fakePropertyGW{statuses: statuses})

	summary, err := dashboard.GetSummary(context.Background(), "Bearer caller-a", "", "", models.DashboardSummaryQuery{
		ScopeType: "all", Issue: "all", PageSize: 10,
	})
	if err != nil {
		t.Fatalf("GetSummary failed: %v", err)
	}
	if summary.BusiestLocations.TotalCount != 13 || len(summary.BusiestLocations.Items) != 10 {
		t.Fatalf("expected 13 total busiest locations capped to 10 in summary, got total=%d len=%d", summary.BusiestLocations.TotalCount, len(summary.BusiestLocations.Items))
	}
	top := summary.BusiestLocations.Items[0]
	if top.ScopeID != "venue-l" || top.TotalClients != 13 || top.Clients2G != 1 || top.Clients5G != 12 {
		t.Fatalf("unexpected #1 busiest location: %+v", top)
	}
	second := summary.BusiestLocations.Items[1]
	if second.ScopeID != "venue-k" || second.TotalClients != 12 {
		t.Fatalf("unexpected #2 busiest location: %+v", second)
	}
	third := summary.BusiestLocations.Items[2]
	if third.ScopeID != "venue-j" || third.TotalClients != 11 || third.DevicesWithData != 1 {
		t.Fatalf("unexpected #3 busiest location: %+v", third)
	}
	fourth := summary.BusiestLocations.Items[3]
	if fourth.ScopeID != "venue-a" || fourth.TotalClients != 10 || fourth.DevicesWithData != 2 || fourth.Clients6G != 1 {
		t.Fatalf("expected aggregated multi-AP location at #4, got %+v", fourth)
	}

	page1, err := dashboard.GetBusiestLocations(context.Background(), "Bearer caller-a", "", "", models.DashboardBusiestLocationsQuery{
		ScopeType: "all", Offset: 10, Limit: 5,
	})
	if err != nil {
		t.Fatalf("GetBusiestLocations page failed: %v", err)
	}
	if page1.TotalCount != 13 || len(page1.Items) != 3 || page1.NextOffset != nil {
		t.Fatalf("unexpected busiest locations tail page: %+v", page1)
	}
	for _, item := range page1.Items {
		if item.ScopeID == "venue-offline" {
			t.Fatal("offline location with stale cached clients must not appear")
		}
	}

	venueScoped, err := dashboard.GetBusiestLocations(context.Background(), "Bearer caller-a", "", "", models.DashboardBusiestLocationsQuery{
		ScopeType: "venue", ScopeID: "venue-a", Offset: 0, Limit: 20,
	})
	if err != nil {
		t.Fatalf("GetBusiestLocations venue scope failed: %v", err)
	}
	if venueScoped.TotalCount != 1 || len(venueScoped.Items) != 1 || venueScoped.Items[0].TotalClients != 10 {
		t.Fatalf("unexpected venue-scoped busiest locations: %+v", venueScoped)
	}
}

func TestDashboardGetBusiestLocationsRejectsUnauthorizedScopeBeforeStatusLookup(t *testing.T) {
	prov := &fakePropertyProv{
		tree:      &models.OWProvTreeNode{Type: "entity", Name: "Property A", UUID: "property-a"},
		inventory: map[string][]models.InventoryTag{"entity:property-a": {{ID: "inv-a", SerialNumber: "aa"}}},
	}
	gw := &fakePropertyGW{statuses: []models.GatewayDeviceStatus{{SerialNumber: "aa", Connected: true, Associations2G: 3}}}
	_, dashboard := newDashboardTestServices(t, prov, gw)

	_, err := dashboard.GetBusiestLocations(context.Background(), "Bearer restricted", "", "", models.DashboardBusiestLocationsQuery{
		ScopeType: "venue", ScopeID: "foreign-venue", Offset: 0, Limit: 20,
	})
	var apiErr models.ApiError
	if !errors.As(err, &apiErr) || apiErr.ErrorCode != http.StatusNotFound {
		t.Fatalf("expected authorization-safe 404, got %v", err)
	}
	gw.mu.Lock()
	defer gw.mu.Unlock()
	if gw.calls != 0 {
		t.Fatalf("unauthorized scope must not trigger OWGW status retrieval, got %d calls", gw.calls)
	}
}
