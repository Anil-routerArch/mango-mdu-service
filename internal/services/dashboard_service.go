package services

import (
	"context"
	"fmt"
	"log/slog"
	"math"
	"sort"
	"strings"
	"time"

	"github.com/routerarchitects/mango-mdu-service/internal/models"
)

const (
	dashboardDistributionLimit     = 6
	dashboardExpiredCertLimit      = 5
	dashboardUpcomingCertLimit     = 10
	dashboardBusiestLocationsLimit = 10
)

// DashboardService exposes compact current-state operational aggregates. It
// deliberately has no history methods until durable, ownership-safe event
// history is available.
type DashboardService interface {
	GetSummary(ctx context.Context, token, reqID, corrID string, query models.DashboardSummaryQuery) (*models.DashboardSummaryResponse, error)
	GetCertificates(ctx context.Context, token, reqID, corrID string, query models.DashboardCertificateQuery) (*models.DashboardCertificatePage, error)
	GetBusiestLocations(ctx context.Context, token, reqID, corrID string, query models.DashboardBusiestLocationsQuery) (*models.DashboardBusiestLocationPage, error)
}

type dashboardOperationalSnapshot struct {
	nodes           []models.PropertyTreeNode
	assignments     map[string]scopeAssignment
	inventory       map[string]models.InventoryTag
	statuses        map[string]models.GatewayDeviceStatus
	statusErrors    []models.DataQualityError
	state           string
	asOf            time.Time
	authorizationAt time.Time
}

type dashboardOperationalProvider interface {
	getDashboardOperationalSnapshot(ctx context.Context, scopeType, scopeID, token, reqID, corrID string) (*dashboardOperationalSnapshot, error)
}

type dashboardService struct {
	provider dashboardOperationalProvider
	logger   *slog.Logger
}

func NewDashboardService(property PropertyService, loggers ...*slog.Logger) (DashboardService, error) {
	provider, ok := property.(dashboardOperationalProvider)
	if !ok {
		return nil, fmt.Errorf("property service does not provide dashboard operational snapshots")
	}
	logger := slog.Default()
	if len(loggers) > 0 && loggers[0] != nil {
		logger = loggers[0]
	}
	return &dashboardService{provider: provider, logger: logger}, nil
}

func (s *dashboardService) loadSnapshot(ctx context.Context, operation, scopeType, scopeID, token, reqID, corrID string) (*dashboardOperationalSnapshot, error) {
	started := time.Now()
	snapshot, err := s.provider.getDashboardOperationalSnapshot(ctx, scopeType, scopeID, token, reqID, corrID)
	if err != nil {
		s.logger.DebugContext(ctx, "dashboard snapshot unavailable",
			"operation", operation, "scope_type", scopeType, "latency_ms", time.Since(started).Milliseconds(),
			"request_id", reqID, "correlation_id", corrID)
		return nil, err
	}
	s.logger.DebugContext(ctx, "dashboard snapshot loaded",
		"operation", operation, "scope_type", scopeType, "data_state", snapshot.state,
		"inventory_count", len(snapshot.inventory), "status_count", len(snapshot.statuses),
		"status_issue_count", len(snapshot.statusErrors), "latency_ms", time.Since(started).Milliseconds(),
		"request_id", reqID, "correlation_id", corrID)
	return snapshot, nil
}

// getFreshAuthorizationProjection is intentionally stricter than the Property
// workspace path. An expired projection blocks on an authoritative OWPROV
// refresh and is never served through the stale-while-revalidate window.
func (s *propertyService) getFreshAuthorizationProjection(ctx context.Context, token, reqID, corrID string) (*authorizationProjection, error) {
	key := principalCacheKey(token)
	if key == "" {
		return s.fetchAuthorizationProjection(ctx, token, reqID, corrID)
	}

	now := time.Now()
	s.projectionMu.Lock()
	cached := s.projections[key]
	if cached != nil {
		cached.lastUsed = now
		if now.Sub(cached.fetchedAt) < propertyCacheTTL {
			s.projectionMu.Unlock()
			s.logger.DebugContext(ctx, "authorization projection cache hit",
				"consumer", "dashboard", "request_id", reqID, "correlation_id", corrID)
			return cached, nil
		}
	}
	s.projectionMu.Unlock()
	s.logger.DebugContext(ctx, "dashboard waiting for a fresh authorization projection",
		"request_id", reqID, "correlation_id", corrID)

	resultCh := s.projectionSF.DoChan(key, func() (any, error) {
		return s.refreshProjection(ctx, key, token, reqID, corrID)
	})
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case result := <-resultCh:
		if result.Err != nil {
			return nil, result.Err
		}
		projection, ok := result.Val.(*authorizationProjection)
		if !ok || projection == nil {
			return nil, fmt.Errorf("invalid authorization projection")
		}
		return projection, nil
	}
}

func dashboardProjectionScope(projection *authorizationProjection, scopeType, scopeID string) (*models.PropertyTreeNode, map[string]string, error) {
	serials := make(map[string]string)
	if scopeType == "all" {
		for _, serial := range projection.serials {
			if norm := normalizeSerial(serial); norm != "" {
				serials[norm] = serial
			}
		}
		return nil, serials, nil
	}
	node, ok := findScope(projection.nodes, scopeType, scopeID)
	if !ok {
		return nil, nil, models.NewApiError(404, "Not Found", "Dashboard scope was not found in the authorized hierarchy")
	}
	collectSerials(*node, true, serials)
	return node, serials, nil
}

func (s *propertyService) getDashboardOperationalSnapshot(ctx context.Context, scopeType, scopeID, token, reqID, corrID string) (*dashboardOperationalSnapshot, error) {
	ctx, cancel := context.WithTimeout(ctx, propertyAggregationTimeout)
	defer cancel()

	for attempt := 0; attempt < 2; attempt++ {
		projection, err := s.getFreshAuthorizationProjection(ctx, token, reqID, corrID)
		if err != nil {
			return nil, err
		}
		_, serialMap, err := dashboardProjectionScope(projection, scopeType, scopeID)
		if err != nil {
			s.logger.DebugContext(ctx, "dashboard scope absent from authorization projection",
				"scope_type", scopeType, "request_id", reqID, "correlation_id", corrID)
			return nil, err
		}

		var inventory map[string]models.InventoryTag
		if scopeType == "all" {
			inventory, err = s.materializeInventory(projection)
		} else {
			inventory, err = s.materializeScopedInventory(projection, serialMap)
		}
		if err != nil {
			if attempt == 0 {
				s.logger.DebugContext(ctx, "dashboard retrying after inventory cache miss",
					"scope_type", scopeType, "request_id", reqID, "correlation_id", corrID)
				s.invalidateProjection(token)
				continue
			}
			return nil, fmt.Errorf("materialize authorized dashboard inventory: %w", err)
		}

		serials := make([]string, 0, len(serialMap))
		for _, serial := range serialMap {
			serials = append(serials, serial)
		}
		statuses, statusErrors, statusStale, asOf, err := s.getSharedStatusesWithAuthorization(ctx, serials, token, reqID, corrID, true)
		if err != nil {
			s.invalidateProjection(token)
			return nil, err
		}
		state := "complete"
		if len(statusErrors) > 0 {
			state = "partial"
		} else if statusStale {
			state = "stale"
		}
		assignments := make(map[string]scopeAssignment, len(serialMap))
		for norm := range serialMap {
			assignment, ok := projection.assignments[norm]
			if !ok {
				return nil, fmt.Errorf("dashboard scope references missing authorized assignment %q", norm)
			}
			assignments[norm] = assignment
		}
		return &dashboardOperationalSnapshot{
			// Authorization projections are immutable after publication. Reuse the
			// hierarchy for read-only indexing instead of cloning the full tree on
			// every compact Dashboard request.
			nodes: projection.nodes, assignments: assignments,
			inventory: inventory, statuses: statuses, statusErrors: statusErrors,
			state: state, asOf: asOf, authorizationAt: projection.fetchedAt,
		}, nil
	}
	return nil, models.NewApiError(503, "Service Unavailable", "Unable to establish the authorized Dashboard inventory")
}

type dashboardScopeInfo struct {
	typeName string
	id       string
	name     string
	path     []string
}

func indexDashboardScopes(nodes []models.PropertyTreeNode, parentPath []string, out map[string]dashboardScopeInfo) {
	for _, node := range nodes {
		path := append(append([]string(nil), parentPath...), node.Name)
		out[scopeCacheKey(node.Type, node.ID)] = dashboardScopeInfo{
			typeName: node.Type, id: node.ID, name: node.Name, path: path,
		}
		indexDashboardScopes(node.Children, path, out)
	}
}

type dashboardLocationAccumulator struct {
	info              dashboardScopeInfo
	total             int
	online            int
	offline           int
	unknown           int
	sanityMeasured    int
	sanityUnavailable int
	clients           models.DashboardClients
}

func roundedPercent(numerator, denominator int) *float64 {
	if denominator == 0 {
		return nil
	}
	value := math.Round((1000*float64(numerator))/float64(denominator)) / 10
	return &value
}

func classifyDashboardStatus(status models.GatewayDeviceStatus, known bool) (availability string, sanityMeasured bool) {
	if !known {
		return "unknown", false
	}
	if !status.Connected {
		return "offline", false
	}
	if status.Sanity == nil || math.IsNaN(*status.Sanity) || math.IsInf(*status.Sanity, 0) || *status.Sanity < 0 || *status.Sanity > 100 {
		return "online", false
	}
	return "online", true
}

func addDashboardObservation(acc *dashboardLocationAccumulator, availability string, sanityMeasured bool) {
	acc.total++
	switch availability {
	case "online":
		acc.online++
	case "offline":
		acc.offline++
	default:
		acc.unknown++
	}
	if availability == "online" && sanityMeasured {
		acc.sanityMeasured++
	} else if availability == "online" {
		acc.sanityUnavailable++
	}
}

func dashboardAttentionItem(acc dashboardLocationAccumulator) (models.DashboardAttentionItem, int) {
	item := models.DashboardAttentionItem{
		ScopeType: acc.info.typeName, ScopeID: acc.info.id, Name: acc.info.name,
		VisiblePath: append([]string(nil), acc.info.path...), TotalDevices: acc.total,
		OnlineDevices: acc.online, OfflineDevices: acc.offline, UnknownDevices: acc.unknown,
	}
	item.AffectedDevices = item.OfflineDevices + item.UnknownDevices
	switch {
	case item.OfflineDevices > 0:
		item.PrimaryReason = "offline"
		return item, 0
	case item.UnknownDevices > 0:
		item.PrimaryReason = "unknown"
		return item, 1
	default:
		return item, 2
	}
}

func dashboardIssueMatches(item models.DashboardAttentionItem, issue string) bool {
	switch issue {
	case "offline":
		return item.OfflineDevices > 0
	case "unknown":
		return item.UnknownDevices > 0
	default:
		return true
	}
}

func dashboardSearchMatches(item models.DashboardAttentionItem, search string) bool {
	needle := strings.ToLower(strings.TrimSpace(search))
	if needle == "" {
		return true
	}
	return strings.Contains(strings.ToLower(item.Name+" "+strings.Join(item.VisiblePath, " ")), needle)
}

func addDashboardClientObservation(clients *models.DashboardClients, status models.GatewayDeviceStatus, known bool) {
	if !known || !status.Connected || !status.AssociationsMeasured {
		return
	}
	c2 := max(0, status.Associations2G)
	c5 := max(0, status.Associations5G)
	c6 := max(0, status.Associations6G)
	clients.Clients2G += c2
	clients.Clients5G += c5
	clients.Clients6G += c6
	clients.TotalClients += c2 + c5 + c6
	clients.DevicesWithData++
}

func resolveDashboardModel(tag models.InventoryTag, status models.GatewayDeviceStatus, known bool) string {
	if model := strings.TrimSpace(tag.DeviceType); model != "" {
		return model
	}
	if known {
		if model := strings.TrimSpace(status.DeviceType); model != "" {
			return model
		}
		if model := strings.TrimSpace(status.Compatible); model != "" {
			return model
		}
	}
	return ""
}

func addDashboardDistributionSample(counts map[string]int, unknown *int, label string) {
	if label == "" {
		*unknown++
		return
	}
	counts[label]++
}

func buildDashboardDistribution(counts map[string]int, unknownCount, limit int) models.DashboardDistribution {
	all := make([]models.DashboardDistributionItem, 0, len(counts))
	for name, count := range counts {
		all = append(all, models.DashboardDistributionItem{Name: name, Count: count})
	}
	sort.Slice(all, func(i, j int) bool {
		if all[i].Count != all[j].Count {
			return all[i].Count > all[j].Count
		}
		return all[i].Name < all[j].Name
	})

	items := all
	otherCount := 0
	if len(all) > limit {
		items = all[:limit]
		for _, extra := range all[limit:] {
			otherCount += extra.Count
		}
	}
	return models.DashboardDistribution{
		Items:         items,
		OtherCount:    otherCount,
		UnknownCount:  unknownCount,
		DistinctCount: len(all),
	}
}

func dashboardCertificateItem(tag models.InventoryTag, info dashboardScopeInfo, expiry time.Time) models.DashboardCertificateItem {
	name := strings.TrimSpace(tag.Name)
	if name == "" {
		name = tag.SerialNumber
	}
	return models.DashboardCertificateItem{
		SerialNumber: tag.SerialNumber,
		Name:         name,
		ScopeType:    info.typeName,
		ScopeID:      info.id,
		LocationName: info.name,
		ExpiresAt:    expiry.UTC().Format(time.RFC3339),
	}
}

func classifyDashboardCertificate(tag models.InventoryTag, info dashboardScopeInfo, status models.GatewayDeviceStatus, known bool, now time.Time) (item models.DashboardCertificateItem, hasExpiry, isUpcoming bool) {
	if !known || status.CertificateExpiryDate == nil || *status.CertificateExpiryDate <= 0 {
		return item, false, false
	}
	expiry := time.Unix(*status.CertificateExpiryDate, 0).UTC()
	if expiry.Year() < 1 || expiry.Year() > 9999 {
		return item, false, false
	}
	return dashboardCertificateItem(tag, info, expiry), true, expiry.After(now)
}

func sortDashboardCertificateLists(expired, upcoming []models.DashboardCertificateItem) {
	sort.Slice(expired, func(i, j int) bool {
		if expired[i].ExpiresAt != expired[j].ExpiresAt {
			// Show the most recently expired certificates first.
			return expired[i].ExpiresAt > expired[j].ExpiresAt
		}
		return normalizeSerial(expired[i].SerialNumber) < normalizeSerial(expired[j].SerialNumber)
	})
	sort.Slice(upcoming, func(i, j int) bool {
		if upcoming[i].ExpiresAt != upcoming[j].ExpiresAt {
			return upcoming[i].ExpiresAt < upcoming[j].ExpiresAt
		}
		return normalizeSerial(upcoming[i].SerialNumber) < normalizeSerial(upcoming[j].SerialNumber)
	})
}

func buildDashboardCertificates(expired, upcoming []models.DashboardCertificateItem, known, unknown int) models.DashboardCertificates {
	expiredCount := len(expired)
	sortDashboardCertificateLists(expired, upcoming)
	if len(expired) > dashboardExpiredCertLimit {
		expired = expired[:dashboardExpiredCertLimit]
	}
	if len(upcoming) > dashboardUpcomingCertLimit {
		upcoming = upcoming[:dashboardUpcomingCertLimit]
	}
	return models.DashboardCertificates{
		KnownExpiryDevices:   known,
		UnknownExpiryDevices: unknown,
		ExpiredDevices:       expiredCount,
		Expired:              expired,
		NextExpirations:      upcoming,
	}
}

func dashboardCertificateItems(snapshot *dashboardOperationalSnapshot) (expired, upcoming []models.DashboardCertificateItem, known, unknown int, err error) {
	scopeIndex := make(map[string]dashboardScopeInfo)
	indexDashboardScopes(snapshot.nodes, nil, scopeIndex)
	now := time.Now()
	for norm, assignment := range snapshot.assignments {
		tag, info, status, statusKnown, err := resolveAuthorizedDashboardDevice(snapshot, scopeIndex, norm, assignment)
		if err != nil {
			return nil, nil, 0, 0, err
		}
		item, hasExpiry, isUpcoming := classifyDashboardCertificate(tag, info, status, statusKnown, now)
		if !hasExpiry {
			unknown++
			continue
		}
		known++
		if isUpcoming {
			upcoming = append(upcoming, item)
		} else {
			expired = append(expired, item)
		}
	}
	sortDashboardCertificateLists(expired, upcoming)
	return expired, upcoming, known, unknown, nil
}

func dashboardScopeFromSnapshot(snapshot *dashboardOperationalSnapshot, scopeType, scopeID string) models.DashboardScope {
	if scopeType == "all" {
		return models.DashboardScope{Type: "all", Name: "All authorized locations"}
	}
	index := make(map[string]dashboardScopeInfo)
	indexDashboardScopes(snapshot.nodes, nil, index)
	info := index[scopeCacheKey(scopeType, scopeID)]
	return models.DashboardScope{Type: scopeType, ID: scopeID, Name: info.name}
}

func dashboardQuality(snapshot *dashboardOperationalSnapshot, unknownDevices int) models.DashboardDataQuality {
	quality := models.DashboardDataQuality{
		State: snapshot.state, Partial: len(snapshot.statusErrors) > 0,
		InventoryAuthoritative: true, UnknownDeviceCount: unknownDevices,
		AuthorizationAsOf: snapshot.authorizationAt.UTC().Format(time.RFC3339),
		GeneratedAt:       time.Now().UTC().Format(time.RFC3339), Errors: append([]models.DataQualityError{}, snapshot.statusErrors...),
	}
	if !snapshot.asOf.IsZero() {
		quality.AsOf = snapshot.asOf.UTC().Format(time.RFC3339)
	}
	return quality
}

func resolveAuthorizedDashboardDevice(
	snapshot *dashboardOperationalSnapshot,
	scopeIndex map[string]dashboardScopeInfo,
	norm string,
	assignment scopeAssignment,
) (models.InventoryTag, dashboardScopeInfo, models.GatewayDeviceStatus, bool, error) {
	tag, ok := snapshot.inventory[norm]
	if !ok {
		return models.InventoryTag{}, dashboardScopeInfo{}, models.GatewayDeviceStatus{}, false, fmt.Errorf("authorized dashboard inventory is incomplete for %q", norm)
	}
	info, ok := scopeIndex[assignment.scopeKey]
	if !ok {
		return models.InventoryTag{}, dashboardScopeInfo{}, models.GatewayDeviceStatus{}, false, fmt.Errorf("authorized dashboard scope metadata is missing for %q", tag.SerialNumber)
	}
	status, known := snapshot.statuses[norm]
	return tag, info, status, known, nil
}

func countUnknownStatuses(snapshot *dashboardOperationalSnapshot) int {
	unknown := 0
	for norm := range snapshot.assignments {
		if _, ok := snapshot.statuses[norm]; !ok {
			unknown++
		}
	}
	return unknown
}

func buildDashboardBusiestLocationItems(locations map[string]*dashboardLocationAccumulator) []models.DashboardBusiestLocationItem {
	items := make([]models.DashboardBusiestLocationItem, 0, len(locations))
	for _, acc := range locations {
		if acc.clients.TotalClients <= 0 {
			continue
		}
		items = append(items, models.DashboardBusiestLocationItem{
			ScopeType:       acc.info.typeName,
			ScopeID:         acc.info.id,
			Name:            acc.info.name,
			VisiblePath:     append([]string(nil), acc.info.path...),
			TotalDevices:    acc.total,
			OnlineDevices:   acc.online,
			DevicesWithData: acc.clients.DevicesWithData,
			TotalClients:    acc.clients.TotalClients,
			Clients2G:       acc.clients.Clients2G,
			Clients5G:       acc.clients.Clients5G,
			Clients6G:       acc.clients.Clients6G,
		})
	}
	sort.Slice(items, func(i, j int) bool {
		left, right := items[i], items[j]
		if left.TotalClients != right.TotalClients {
			return left.TotalClients > right.TotalClients
		}
		if left.DevicesWithData != right.DevicesWithData {
			return left.DevicesWithData > right.DevicesWithData
		}
		if left.TotalDevices != right.TotalDevices {
			return left.TotalDevices > right.TotalDevices
		}
		return scopeCacheKey(left.ScopeType, left.ScopeID) < scopeCacheKey(right.ScopeType, right.ScopeID)
	})
	return items
}

func buildDashboardBusiestLocations(locations map[string]*dashboardLocationAccumulator) models.DashboardBusiestLocations {
	all := buildDashboardBusiestLocationItems(locations)
	preview := all
	if len(preview) > dashboardBusiestLocationsLimit {
		preview = preview[:dashboardBusiestLocationsLimit]
	}
	return models.DashboardBusiestLocations{
		TotalCount: len(all),
		Items:      preview,
	}
}

func paginateDashboardSlice[T any](items []T, offset, limit int) ([]T, int, *int) {
	total := len(items)
	page := []T{}
	if offset < total {
		page = items[offset:min(offset+limit, total)]
	}
	var nextOffset *int
	if next := offset + len(page); next < total {
		nextOffset = &next
	}
	return page, total, nextOffset
}

func (s *dashboardService) GetBusiestLocations(ctx context.Context, token, reqID, corrID string, query models.DashboardBusiestLocationsQuery) (*models.DashboardBusiestLocationPage, error) {
	snapshot, err := s.loadSnapshot(ctx, "busiest_locations", query.ScopeType, query.ScopeID, token, reqID, corrID)
	if err != nil {
		return nil, err
	}
	scopeIndex := make(map[string]dashboardScopeInfo)
	indexDashboardScopes(snapshot.nodes, nil, scopeIndex)
	locations := make(map[string]*dashboardLocationAccumulator)
	for norm, assignment := range snapshot.assignments {
		_, info, status, known, err := resolveAuthorizedDashboardDevice(snapshot, scopeIndex, norm, assignment)
		if err != nil {
			return nil, err
		}
		acc := locations[assignment.scopeKey]
		if acc == nil {
			acc = &dashboardLocationAccumulator{info: info}
			locations[assignment.scopeKey] = acc
		}
		availability, sanityMeasured := classifyDashboardStatus(status, known)
		addDashboardObservation(acc, availability, sanityMeasured)
		addDashboardClientObservation(&acc.clients, status, known)
	}
	page, total, nextOffset := paginateDashboardSlice(buildDashboardBusiestLocationItems(locations), query.Offset, query.Limit)
	return &models.DashboardBusiestLocationPage{
		Scope:       dashboardScopeFromSnapshot(snapshot, query.ScopeType, query.ScopeID),
		Items:       page,
		Offset:      query.Offset,
		Limit:       query.Limit,
		TotalCount:  total,
		NextOffset:  nextOffset,
		DataQuality: dashboardQuality(snapshot, countUnknownStatuses(snapshot)),
	}, nil
}

func (s *dashboardService) GetCertificates(ctx context.Context, token, reqID, corrID string, query models.DashboardCertificateQuery) (*models.DashboardCertificatePage, error) {
	snapshot, err := s.loadSnapshot(ctx, "certificates", query.ScopeType, query.ScopeID, token, reqID, corrID)
	if err != nil {
		return nil, err
	}
	expired, upcoming, _, _, err := dashboardCertificateItems(snapshot)
	if err != nil {
		return nil, err
	}
	items := expired
	if query.Status == "upcoming" {
		items = upcoming
	}
	page, total, nextOffset := paginateDashboardSlice(items, query.Offset, query.Limit)
	return &models.DashboardCertificatePage{
		Scope:  dashboardScopeFromSnapshot(snapshot, query.ScopeType, query.ScopeID),
		Status: query.Status, Items: page, Offset: query.Offset, Limit: query.Limit,
		TotalCount: total, NextOffset: nextOffset, DataQuality: dashboardQuality(snapshot, countUnknownStatuses(snapshot)),
	}, nil
}

func (s *dashboardService) GetSummary(ctx context.Context, token, reqID, corrID string, query models.DashboardSummaryQuery) (*models.DashboardSummaryResponse, error) {
	snapshot, err := s.loadSnapshot(ctx, "summary", query.ScopeType, query.ScopeID, token, reqID, corrID)
	if err != nil {
		return nil, err
	}

	scopeIndex := make(map[string]dashboardScopeInfo)
	indexDashboardScopes(snapshot.nodes, nil, scopeIndex)
	locations := make(map[string]*dashboardLocationAccumulator)
	total := dashboardLocationAccumulator{}
	clients := models.DashboardClients{}
	firmwareCounts := make(map[string]int)
	firmwareUnknown := 0
	modelCounts := make(map[string]int)
	modelUnknown := 0
	certificateKnown := 0
	certificateUnknown := 0
	expiredCertificates := make([]models.DashboardCertificateItem, 0)
	upcomingCertificates := make([]models.DashboardCertificateItem, 0)
	now := time.Now()
	for norm, assignment := range snapshot.assignments {
		tag, info, status, known, err := resolveAuthorizedDashboardDevice(snapshot, scopeIndex, norm, assignment)
		if err != nil {
			return nil, err
		}
		availability, sanityMeasured := classifyDashboardStatus(status, known)
		addDashboardObservation(&total, availability, sanityMeasured)

		acc := locations[assignment.scopeKey]
		if acc == nil {
			acc = &dashboardLocationAccumulator{info: info}
			locations[assignment.scopeKey] = acc
		}
		addDashboardObservation(acc, availability, sanityMeasured)

		addDashboardClientObservation(&clients, status, known)
		addDashboardClientObservation(&acc.clients, status, known)
		if known {
			addDashboardDistributionSample(firmwareCounts, &firmwareUnknown, strings.TrimSpace(status.Firmware))
		} else {
			firmwareUnknown++
		}
		addDashboardDistributionSample(modelCounts, &modelUnknown, resolveDashboardModel(tag, status, known))

		certItem, hasExpiry, isUpcoming := classifyDashboardCertificate(tag, info, status, known, now)
		if !hasExpiry {
			certificateUnknown++
		} else {
			certificateKnown++
			if isUpcoming {
				upcomingCertificates = append(upcomingCertificates, certItem)
			} else {
				expiredCertificates = append(expiredCertificates, certItem)
			}
		}
	}

	attentionItems := make([]models.DashboardAttentionItem, 0, len(locations))
	rank := make(map[string]int, len(locations))
	affectedLocations := 0
	for _, acc := range locations {
		item, class := dashboardAttentionItem(*acc)
		if item.AffectedDevices == 0 {
			continue
		}
		affectedLocations++
		if dashboardIssueMatches(item, query.Issue) && dashboardSearchMatches(item, query.Search) {
			attentionItems = append(attentionItems, item)
			rank[scopeCacheKey(item.ScopeType, item.ScopeID)] = class
		}
	}
	sort.Slice(attentionItems, func(i, j int) bool {
		left, right := attentionItems[i], attentionItems[j]
		li, ri := rank[scopeCacheKey(left.ScopeType, left.ScopeID)], rank[scopeCacheKey(right.ScopeType, right.ScopeID)]
		if li != ri {
			return li < ri
		}
		if left.AffectedDevices != right.AffectedDevices {
			return left.AffectedDevices > right.AffectedDevices
		}
		leftRatio, rightRatio := float64(left.AffectedDevices)/float64(left.TotalDevices), float64(right.AffectedDevices)/float64(right.TotalDevices)
		if leftRatio != rightRatio {
			return leftRatio > rightRatio
		}
		return scopeCacheKey(left.ScopeType, left.ScopeID) < scopeCacheKey(right.ScopeType, right.ScopeID)
	})

	totalAttention := len(attentionItems)
	totalPages := 1
	if totalAttention > 0 {
		totalPages = int(math.Ceil(float64(totalAttention) / float64(query.PageSize)))
	}
	page := []models.DashboardAttentionItem{}
	start := query.PageIndex * query.PageSize
	if start >= 0 && start < totalAttention {
		end := min(start+query.PageSize, totalAttention)
		page = attentionItems[start:end]
	}

	scope := models.DashboardScope{Type: "all", Name: "All authorized locations"}
	if query.ScopeType != "all" {
		info := scopeIndex[scopeCacheKey(query.ScopeType, query.ScopeID)]
		scope = models.DashboardScope{Type: query.ScopeType, ID: query.ScopeID, Name: info.name}
	}
	generatedAt := time.Now().UTC()
	quality := models.DashboardDataQuality{
		State: snapshot.state, Partial: len(snapshot.statusErrors) > 0,
		InventoryAuthoritative: true, UnknownDeviceCount: total.unknown,
		AuthorizationAsOf: snapshot.authorizationAt.UTC().Format(time.RFC3339),
		GeneratedAt:       generatedAt.Format(time.RFC3339), Errors: append([]models.DataQualityError{}, snapshot.statusErrors...),
	}
	if !snapshot.asOf.IsZero() {
		quality.AsOf = snapshot.asOf.UTC().Format(time.RFC3339)
	}
	return &models.DashboardSummaryResponse{
		Scope: scope,
		Summary: models.DashboardSummary{
			TotalDevices: total.total, OnlineDevices: total.online, OfflineDevices: total.offline,
			UnknownDevices: total.unknown, StatusMeasuredFor: total.online + total.offline,
			SanityMeasuredDevices:    total.sanityMeasured,
			SanityUnavailableDevices: total.sanityUnavailable, AffectedLocations: affectedLocations,
			OnlinePercent:         roundedPercent(total.online, total.total),
			StatusCoveragePercent: roundedPercent(total.online+total.offline, total.total),
		},
		Clients:          clients,
		BusiestLocations: buildDashboardBusiestLocations(locations),
		Firmware:         buildDashboardDistribution(firmwareCounts, firmwareUnknown, dashboardDistributionLimit),
		Models:           buildDashboardDistribution(modelCounts, modelUnknown, dashboardDistributionLimit),
		Certificates: buildDashboardCertificates(
			expiredCertificates, upcomingCertificates, certificateKnown, certificateUnknown,
		),
		Attention: models.DashboardAttention{
			Items: page, PageIndex: query.PageIndex, PageSize: query.PageSize,
			TotalCount: totalAttention, TotalPages: totalPages,
		},
		DataQuality: quality,
	}, nil
}
