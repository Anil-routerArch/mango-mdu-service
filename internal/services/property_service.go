package services

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/routerarchitects/mango-mdu-service/internal/models"
	"golang.org/x/sync/singleflight"
)

const (
	propertyStatusBatchSize       = 100
	propertyOWGWConcurrency       = 6
	propertyCacheTTL              = 60 * time.Second
	propertyNegativeStatusTTL     = 60 * time.Second
	propertyMaxStaleAge           = 120 * time.Second
	propertyMaxPrincipals         = 1_000
	propertyMaxProjectionItems    = 500_000
	propertyMaxInventoryItems     = 100_000
	propertyMaxStatusItems        = 100_000
	propertyCacheIdleAge          = 10 * time.Minute
	propertyStatusCleanupInterval = 60 * time.Second
	propertyAggregationTimeout    = 10 * time.Second
	propertyMaxEventFutureSkew    = 5 * time.Minute
	propertyDefaultStatusShards   = 64
	propertyMaxStatusShards       = 1024
)

// PropertyService provides normalized hierarchy and current-snapshot reads for
// the Property workspace.
type PropertyService interface {
	GetTree(ctx context.Context, token, reqID, corrID string) (*models.PropertyTreeResponse, error)
	GetMap(ctx context.Context, token, reqID, corrID string) (*models.PropertyMapResponse, error)
	GetPortfolio(ctx context.Context, token, reqID, corrID string) (*models.PropertyPortfolioResponse, error)
	GetOverview(ctx context.Context, scopeType, scopeID, token, reqID, corrID string) (*models.ScopeOverviewResponse, error)
	GetDevices(ctx context.Context, scopeType, scopeID, token, reqID, corrID string, query models.ScopedDevicesQuery) (*models.ScopedDevicesResponse, error)
	GetFleetAvailability(ctx context.Context, token, reqID, corrID, availability string, unassignedOnly bool, pageIndex, pageSize int) ([]models.InventoryTag, int, map[string]models.GatewayDeviceStatus, error)
	InvalidateDeletedFleetDevice(serial string)
	UpdateDeviceStatus(update DeviceStatusUpdate)
}

// DeviceStatusUpdate carries one normalized Kafka observation into the shared
// operational cache. ObservedAt is source time when SourceTimestampValid is
// true; cache ingestion and eviction always use the local receipt time.
type DeviceStatusUpdate struct {
	EventType            string
	SerialNumber         string
	Connected            *bool
	Sanity               *float64
	IPAddress            string
	MemoryUsed           *float64
	Load                 *float64
	Temperature          *float64
	Associations2G       *int
	Associations5G       *int
	Associations6G       *int
	ObservedAt           time.Time
	SourceTimestampValid bool
}

func mapAvailability(serial string, statuses map[string]models.GatewayDeviceStatus) string {
	status, exists := statuses[normalizeSerial(serial)]
	if !exists {
		return "unknown"
	}
	if status.Connected {
		return "online"
	}
	return "offline"
}

func buildPropertyMapNode(node models.PropertyTreeNode, statuses map[string]models.GatewayDeviceStatus) models.PropertyMapNode {
	devices := make([]models.PropertyMapDevice, 0, len(node.Devices))
	for _, serial := range node.Devices {
		status, hasStatus := statuses[normalizeSerial(serial)]
		var sanity *float64
		if hasStatus {
			sanity = status.Sanity
		}
		devices = append(devices, models.PropertyMapDevice{
			SerialNumber: serial,
			Name:         node.DeviceNames[normalizeSerial(serial)],
			Availability: mapAvailability(serial, statuses),
			Sanity:       sanity,
		})
	}
	children := make([]models.PropertyMapNode, 0, len(node.Children))
	for _, child := range node.Children {
		children = append(children, buildPropertyMapNode(child, statuses))
	}
	return models.PropertyMapNode{
		ID: node.ID, Type: node.Type, Name: node.Name, Devices: devices, Children: children,
	}
}

// GetMap resolves direct Device assignments only when the hierarchy map is
// opened. The regular tree remains structural and lightweight.
func (s *propertyService) GetMap(ctx context.Context, token, reqID, corrID string) (*models.PropertyMapResponse, error) {
	snapshot, dqState, err := s.getOperationalSnapshot(ctx, token, reqID, corrID)
	if err != nil {
		return nil, err
	}
	allSerials := make(map[string]string)
	for _, node := range snapshot.nodes {
		collectSerials(node, true, allSerials)
	}
	nodes := make([]models.PropertyMapNode, 0, len(snapshot.nodes))
	for _, node := range snapshot.nodes {
		nodes = append(nodes, buildPropertyMapNode(node, snapshot.statuses))
	}
	summary := summarize(allSerials, snapshot.statuses)
	return &models.PropertyMapResponse{Nodes: nodes, DataQuality: makeDataQuality(summary, snapshot.statusErrors, dqState, snapshot.fetchedAt)}, nil
}

func addPortfolioSummaries(nodes []models.PropertyTreeNode, statuses map[string]models.GatewayDeviceStatus) {
	for i := range nodes {
		serials := make(map[string]string)
		collectSerials(nodes[i], true, serials)
		summary := summarize(serials, statuses)
		nodes[i].Summary = &summary
		addPortfolioSummaries(nodes[i].Children, statuses)
	}
}

func countPortfolioScopes(nodes []models.PropertyTreeNode, parentType string) (properties, venues, nestedVenues int) {
	for _, node := range nodes {
		if node.Type == "property" {
			properties++
		} else {
			venues++
			if parentType == "venue" {
				nestedVenues++
			}
		}
		p, v, n := countPortfolioScopes(node.Children, node.Type)
		properties, venues, nestedVenues = properties+p, venues+v, nestedVenues+n
	}
	return
}

func (s *propertyService) GetPortfolio(ctx context.Context, token, reqID, corrID string) (*models.PropertyPortfolioResponse, error) {
	snapshot, dqState, err := s.getOperationalSnapshot(ctx, token, reqID, corrID)
	if err != nil {
		return nil, err
	}
	responseNodes := cloneTreeNodes(snapshot.nodes)
	allSerials := make(map[string]string)
	for _, node := range responseNodes {
		collectSerials(node, true, allSerials)
	}
	addPortfolioSummaries(responseNodes, snapshot.statuses)
	summary := summarize(allSerials, snapshot.statuses)
	properties, venues, nestedVenues := countPortfolioScopes(responseNodes, "")
	return &models.PropertyPortfolioResponse{
		Nodes: responseNodes, Summary: summary, DataQuality: makeDataQuality(summary, snapshot.statusErrors, dqState, snapshot.fetchedAt),
		PropertyCount: properties, VenueCount: venues, NestedVenueCount: nestedVenues,
	}, nil
}

type propertyProvisioningClient interface {
	GetPropertyTree(ctx context.Context, token, reqID, corrID string) (*models.OWProvTreeNode, error)
	GetAuthorizedInventory(ctx context.Context, token, reqID, corrID string) ([]models.InventoryTag, error)
}

type propertyGatewayClient interface {
	GetDevicesStatus(ctx context.Context, serialNumbers []string, token, reqID, corrID string) ([]models.GatewayDeviceStatus, error)
}

type propertyService struct {
	provClient   propertyProvisioningClient
	gwClient     propertyGatewayClient
	logger       *slog.Logger
	projectionSF singleflight.Group
	statusSF     singleflight.Group

	projectionMu sync.RWMutex
	projections  map[string]*authorizationProjection
	// projectionGuards prevent a refresh that began before an explicit denial
	// or invalidation from restoring the removed authorization projection.
	projectionGuards map[string]*projectionGuard

	inventoryMu sync.RWMutex
	inventory   map[string]sharedInventoryEntry
	// Deletion writes hold projectionMu and inventoryMu. Readers hold either lock.
	inventoryDeletedAt time.Time

	statusShards []statusCacheShard
	owgwLimiter  chan struct{}
}

// PropertyServiceConfig controls bounded Property workspace caches.
type PropertyServiceConfig struct {
	StatusCacheShards int
}

func NewPropertyService(provClient propertyProvisioningClient, gwClient propertyGatewayClient, logger ...*slog.Logger) PropertyService {
	// Retained for isolated programmatic callers and tests. Production startup
	// uses NewPropertyServiceWithConfig after validating the required env value.
	return NewPropertyServiceWithConfig(provClient, gwClient, PropertyServiceConfig{StatusCacheShards: propertyDefaultStatusShards}, logger...)
}

func NewPropertyServiceWithConfig(provClient propertyProvisioningClient, gwClient propertyGatewayClient, cfg PropertyServiceConfig, logger ...*slog.Logger) PropertyService {
	l := slog.Default()
	if len(logger) > 0 && logger[0] != nil {
		l = logger[0]
	}
	statusShardCount := cfg.StatusCacheShards
	if statusShardCount <= 0 || statusShardCount > propertyMaxStatusShards {
		panic(fmt.Sprintf("Property status cache shard count must be between 1 and %d, got %d", propertyMaxStatusShards, statusShardCount))
	}
	s := &propertyService{
		provClient:       provClient,
		gwClient:         gwClient,
		logger:           l,
		projections:      make(map[string]*authorizationProjection),
		projectionGuards: make(map[string]*projectionGuard),
		inventory:        make(map[string]sharedInventoryEntry),
		statusShards:     make([]statusCacheShard, statusShardCount),
		owgwLimiter:      make(chan struct{}, propertyOWGWConcurrency),
	}
	for i := range s.statusShards {
		s.statusShards[i].entries = make(map[string]sharedStatusEntry)
	}
	return s
}

func normalizeTreeNode(node models.OWProvTreeNode) models.PropertyTreeNode {
	nodeType := "venue"
	if strings.EqualFold(node.Type, "entity") {
		nodeType = "property"
	}
	children := make([]models.PropertyTreeNode, 0, len(node.Children)+len(node.Venues))
	for _, child := range node.Children {
		children = append(children, normalizeTreeNode(child))
	}
	for _, venue := range node.Venues {
		children = append(children, normalizeTreeNode(venue))
	}
	return models.PropertyTreeNode{
		ID:       node.UUID,
		Type:     nodeType,
		Name:     node.Name,
		Children: children,
	}
}

func (s *propertyService) getTree(ctx context.Context, token, reqID, corrID string) (*models.PropertyTreeResponse, error) {
	root, err := s.provClient.GetPropertyTree(ctx, token, reqID, corrID)
	if err != nil {
		return nil, err
	}
	if root == nil || strings.TrimSpace(root.UUID) == "" {
		return &models.PropertyTreeResponse{Nodes: []models.PropertyTreeNode{}}, nil
	}
	// OWPROV uses this non-resource wrapper when the user has multiple assigned
	// root scopes. It must never become a selectable Property or an inventory
	// query target.
	if root.UUID == "0000-0000-0000" && strings.EqualFold(root.Name, "Assigned Scopes") {
		nodes := make([]models.PropertyTreeNode, 0, len(root.Children)+len(root.Venues))
		for _, child := range root.Children {
			nodes = append(nodes, normalizeTreeNode(child))
		}
		for _, venue := range root.Venues {
			nodes = append(nodes, normalizeTreeNode(venue))
		}
		return &models.PropertyTreeResponse{Nodes: nodes}, nil
	}
	return &models.PropertyTreeResponse{Nodes: []models.PropertyTreeNode{normalizeTreeNode(*root)}}, nil
}

func (s *propertyService) GetTree(ctx context.Context, token, reqID, corrID string) (*models.PropertyTreeResponse, error) {
	tree, err := s.getTree(ctx, token, reqID, corrID)
	if err != nil {
		if isExplicitAuthorizationDenial(err) {
			s.invalidateProjection(token)
		}
		return nil, err
	}
	return tree, nil
}

func findScope(nodes []models.PropertyTreeNode, scopeType, id string) (*models.PropertyTreeNode, bool) {
	for i := range nodes {
		n := &nodes[i]
		if n.ID == id && n.Type == scopeType {
			return n, true
		}
		if found, ok := findScope(n.Children, scopeType, id); ok {
			return found, true
		}
	}
	return nil, false
}

func collectSerials(node models.PropertyTreeNode, recursive bool, out map[string]string) {
	for _, serial := range node.Devices {
		if norm := normalizeSerial(serial); norm != "" {
			out[norm] = serial
		}
	}
	if recursive {
		for _, child := range node.Children {
			collectSerials(child, true, out)
		}
	}
}

func (s *propertyService) getStatuses(ctx context.Context, serials []string, token, reqID, corrID string, strictAuthorization bool) (map[string]models.GatewayDeviceStatus, []models.DataQualityError, error) {
	statuses := make(map[string]models.GatewayDeviceStatus, len(serials))
	if len(serials) == 0 {
		return statuses, nil, nil
	}
	if s.gwClient == nil {
		return statuses, []models.DataQualityError{{Source: "owgw", Code: "STATUS_UNAVAILABLE", Retryable: true}}, nil
	}

	started := time.Now()
	batchCount := (len(serials) + propertyStatusBatchSize - 1) / propertyStatusBatchSize
	workerCount := min(propertyOWGWConcurrency, batchCount)
	jobs := make(chan []string)
	var mu sync.Mutex
	var wg sync.WaitGroup
	errorsOut := make([]models.DataQualityError, 0)
	var authorizationErr error
	for range workerCount {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for batch := range jobs {
				requested := make(map[string]struct{}, len(batch))
				for _, serial := range batch {
					if norm := normalizeSerial(serial); norm != "" {
						requested[norm] = struct{}{}
					}
				}
				select {
				case s.owgwLimiter <- struct{}{}:
				case <-ctx.Done():
					return
				}
				values, err := s.gwClient.GetDevicesStatus(ctx, batch, token, reqID, corrID)
				<-s.owgwLimiter
				mu.Lock()
				if strictAuthorization && isExplicitAuthorizationDenial(err) {
					if authorizationErr == nil {
						authorizationErr = err
					}
				} else if err != nil {
					errorsOut = append(errorsOut, models.DataQualityError{Source: "owgw", Code: "STATUS_BATCH_UNAVAILABLE", Retryable: true})
				} else {
					for _, status := range values {
						norm := normalizeSerial(status.SerialNumber)
						if _, wanted := requested[norm]; wanted {
							statuses[norm] = status
						}
					}
				}
				mu.Unlock()
			}
		}()
	}

enqueueLoop:
	for start := 0; start < len(serials); start += propertyStatusBatchSize {
		end := min(start+propertyStatusBatchSize, len(serials))
		batch := append([]string(nil), serials[start:end]...)
		select {
		case jobs <- batch:
		case <-ctx.Done():
			break enqueueLoop
		}
	}
	close(jobs)
	wg.Wait()
	if authorizationErr != nil {
		s.logger.DebugContext(ctx, "gateway status batches denied",
			"batch_count", batchCount, "requested_count", len(serials),
			"request_id", reqID, "correlation_id", corrID)
		return nil, nil, authorizationErr
	}
	if ctx.Err() != nil {
		errorsOut = append(errorsOut, models.DataQualityError{Source: "owgw", Code: "STATUS_BATCH_CANCELLED", Retryable: true})
	}
	if len(statuses) < len(serials) && len(errorsOut) == 0 {
		errorsOut = append(errorsOut, models.DataQualityError{Source: "owgw", Code: "STATUS_RESPONSE_INCOMPLETE", Retryable: true})
	}
	s.logger.DebugContext(ctx, "gateway status batches completed",
		"batch_count", batchCount, "worker_count", workerCount, "requested_count", len(serials),
		"status_count", len(statuses), "issue_count", len(errorsOut), "latency_ms", time.Since(started).Milliseconds(),
		"request_id", reqID, "correlation_id", corrID)
	return statuses, errorsOut, nil
}

type operationalSnapshot struct {
	nodes        []models.PropertyTreeNode
	inventory    map[string]models.InventoryTag
	statuses     map[string]models.GatewayDeviceStatus
	statusErrors []models.DataQualityError
	fetchedAt    time.Time
}

type scopeAssignment struct {
	entityID   string
	entityName string
	venueID    string
	venueName  string
	scopeKey   string
	recordID   string
}

type fleetInventoryReference struct {
	serial, scopeKey, recordID string
	entity, venue, subscriber  string
}

type authorizationProjection struct {
	refreshStartedAt time.Time
	fleet            []fleetInventoryReference
	nodes            []models.PropertyTreeNode
	assignments      map[string]scopeAssignment
	serials          []string
	fetchedAt        time.Time
	lastUsed         time.Time
}

type projectionGuard struct {
	generation uint64
	lastUsed   time.Time
}

type sharedInventoryEntry struct {
	tag              models.InventoryTag
	scopeKey         string
	recordID         string
	refreshStartedAt time.Time
	fetchedAt        time.Time
	lastUsed         time.Time
}

type telemetryTimestamp struct {
	at        time.Time
	sourceAt  time.Time
	trusted   bool
	fromKafka bool
}

func (timestamp telemetryTimestamp) fresh(now time.Time) bool {
	return !timestamp.at.IsZero() && now.Sub(timestamp.at) < propertyMaxStaleAge
}

type sharedStatusEntry struct {
	status                 models.GatewayDeviceStatus
	known                  bool
	fetchedAt              time.Time
	missingAt              time.Time
	lastUsed               time.Time
	authoritativeStartedAt time.Time
	connectedAt            time.Time
	connectedSourceAt      time.Time
	connectedAtTrusted     bool
	sanityAt               time.Time
	sanitySourceAt         time.Time
	sanityAtTrusted        bool
	ipAddressAt            time.Time
	ipAddressSourceAt      time.Time
	ipAddressAtTrusted     bool
	memoryTelemetry        telemetryTimestamp
	loadTelemetry          telemetryTimestamp
	temperatureTelemetry   telemetryTimestamp
	associationsAt         time.Time
	associationsSourceAt   time.Time
	associationsAtTrusted  bool
}

type statusCacheShard struct {
	mu          sync.RWMutex
	entries     map[string]sharedStatusEntry
	lastCleanup time.Time
}

func cloneTreeNodes(nodes []models.PropertyTreeNode) []models.PropertyTreeNode {
	out := make([]models.PropertyTreeNode, len(nodes))
	for i, node := range nodes {
		out[i] = node
		out[i].Devices = append([]string(nil), node.Devices...)
		out[i].Children = cloneTreeNodes(node.Children)
		if node.Summary != nil {
			summary := *node.Summary
			out[i].Summary = &summary
		}
		if node.DeviceNames != nil {
			out[i].DeviceNames = make(map[string]string, len(node.DeviceNames))
			for key, value := range node.DeviceNames {
				out[i].DeviceNames[key] = value
			}
		}
	}
	return out
}

func principalCacheKey(token string) string {
	if token == "" {
		return ""
	}
	h := sha256.Sum256([]byte(token))
	return hex.EncodeToString(h[:])
}

func statusShardIndex(serial string, shardCount int) int {
	h := uint32(2166136261)
	for i := 0; i < len(serial); i++ {
		h ^= uint32(serial[i])
		h *= 16777619
	}
	return int(h % uint32(shardCount))
}

func (s *propertyService) statusShard(serial string) *statusCacheShard {
	return &s.statusShards[statusShardIndex(serial, len(s.statusShards))]
}

func (s *propertyService) trimStatusShardLocked(shard *statusCacheShard, now time.Time) {
	limit := (propertyMaxStatusItems + len(s.statusShards) - 1) / len(s.statusShards)
	if shard.lastCleanup.IsZero() || now.Sub(shard.lastCleanup) >= propertyStatusCleanupInterval {
		for key, entry := range shard.entries {
			if now.Sub(entry.lastUsed) > propertyCacheIdleAge {
				delete(shard.entries, key)
			}
		}
		shard.lastCleanup = now
	}
	for len(shard.entries) > limit {
		oldestKey := ""
		var oldest time.Time
		for key, entry := range shard.entries {
			if oldestKey == "" || entry.lastUsed.Before(oldest) {
				oldestKey, oldest = key, entry.lastUsed
			}
		}
		if oldestKey == "" {
			break
		}
		delete(shard.entries, oldestKey)
	}
}

// normalizeDeviceEventTime returns (effectiveAt, sourceAt, trusted).
// Minor future clock skew within propertyMaxEventFutureSkew keeps sourceAt for
// Kafka-vs-Kafka ordering, while effectiveAt is clamped to ingestedAt so future
// timestamps cannot extend cache freshness or override later OWGW refreshes.
func normalizeDeviceEventTime(update DeviceStatusUpdate, ingestedAt time.Time) (time.Time, time.Time, bool) {
	if !update.SourceTimestampValid || update.ObservedAt.IsZero() || update.ObservedAt.Unix() <= 0 || update.ObservedAt.After(ingestedAt.Add(propertyMaxEventFutureSkew)) {
		return ingestedAt, ingestedAt, false
	}
	sourceAt := update.ObservedAt.UTC()
	effectiveAt := sourceAt
	if effectiveAt.After(ingestedAt) {
		effectiveAt = ingestedAt.Truncate(time.Second)
	}
	return effectiveAt, sourceAt, true
}

func fieldSourceTime(effectiveAt, sourceAt time.Time) time.Time {
	if !sourceAt.IsZero() {
		return sourceAt
	}
	return effectiveAt
}

func shouldApplyDeviceEvent(currentAt, currentSourceAt time.Time, currentTrusted bool, incomingSourceAt time.Time, incomingTrusted bool) bool {
	current := fieldSourceTime(currentAt, currentSourceAt)
	if current.IsZero() {
		return true
	}
	if currentTrusted != incomingTrusted {
		return incomingTrusted
	}
	// Source timestamps have second-level precision. For equal timestamps the
	// later-ingested event wins, preserving Kafka order for same-second changes.
	return !incomingSourceAt.Before(current)
}

func validTelemetry(value *float64) bool {
	return value != nil && !math.IsNaN(*value) && !math.IsInf(*value, 0)
}

func applyKafkaTelemetry(target **float64, timestamp *telemetryTimestamp, incoming *float64, effectiveAt, sourceAt time.Time, trusted bool) bool {
	if !validTelemetry(incoming) || !shouldApplyDeviceEvent(timestamp.at, timestamp.sourceAt, timestamp.trusted, sourceAt, trusted) {
		return false
	}
	value := *incoming
	*target = &value
	*timestamp = telemetryTimestamp{at: effectiveAt, sourceAt: sourceAt, trusted: trusted, fromKafka: true}
	return true
}

func clearDeviceAssociations(status *models.GatewayDeviceStatus) {
	status.Associations2G = 0
	status.Associations5G = 0
	status.Associations6G = 0
	status.AssociationsMeasured = false
}

// UpdateDeviceStatus updates one shared status entry. Authorization is never
// inferred from this cache; every Property response is intersected with its
// caller-specific OWPROV inventory projection before reading the entry.
func (s *propertyService) UpdateDeviceStatus(update DeviceStatusUpdate) {
	norm := normalizeSerial(update.SerialNumber)
	if norm == "" {
		return
	}
	ingestedAt := time.Now()
	effectiveAt, sourceAt, trusted := normalizeDeviceEventTime(update, ingestedAt)
	shard := s.statusShard(norm)
	shard.mu.Lock()
	entry := shard.entries[norm]
	if entry.status.SerialNumber == "" {
		entry.status.SerialNumber = update.SerialNumber
	}
	changed := false
	if update.Connected != nil && shouldApplyDeviceEvent(entry.connectedAt, entry.connectedSourceAt, entry.connectedAtTrusted, sourceAt, trusted) {
		entry.status.Connected = *update.Connected
		entry.connectedAt = effectiveAt
		entry.connectedSourceAt = sourceAt
		entry.connectedAtTrusted = trusted
		entry.known = true
		entry.missingAt = time.Time{}
		if !*update.Connected && shouldApplyDeviceEvent(entry.associationsAt, entry.associationsSourceAt, entry.associationsAtTrusted, sourceAt, trusted) {
			// Advance the ordering boundary so a delayed pre-disconnect report
			// cannot restore counts after the device reconnects.
			clearDeviceAssociations(&entry.status)
			entry.associationsAt = effectiveAt
			entry.associationsSourceAt = sourceAt
			entry.associationsAtTrusted = trusted
		}
		changed = true
	}
	if update.EventType == "healthcheck" && shouldApplyDeviceEvent(entry.sanityAt, entry.sanitySourceAt, entry.sanityAtTrusted, sourceAt, trusted) {
		entry.status.Sanity = update.Sanity
		entry.sanityAt = effectiveAt
		entry.sanitySourceAt = sourceAt
		entry.sanityAtTrusted = trusted
		changed = true
	}
	if update.IPAddress != "" && shouldApplyDeviceEvent(entry.ipAddressAt, entry.ipAddressSourceAt, entry.ipAddressAtTrusted, sourceAt, trusted) {
		entry.status.IPAddress = update.IPAddress
		entry.ipAddressAt = effectiveAt
		entry.ipAddressSourceAt = sourceAt
		entry.ipAddressAtTrusted = trusted
		changed = true
	}
	if update.EventType == "state" {
		memoryChanged := applyKafkaTelemetry(&entry.status.MemoryUsed, &entry.memoryTelemetry, update.MemoryUsed, effectiveAt, sourceAt, trusted)
		loadChanged := applyKafkaTelemetry(&entry.status.Load, &entry.loadTelemetry, update.Load, effectiveAt, sourceAt, trusted)
		temperatureChanged := applyKafkaTelemetry(&entry.status.Temperature, &entry.temperatureTelemetry, update.Temperature, effectiveAt, sourceAt, trusted)
		changed = changed || memoryChanged || loadChanged || temperatureChanged
	}
	// The three bands form one measurement. A partial update must not refresh
	// the age of counts that the state event did not report.
	if update.EventType == "state" && update.Associations2G != nil && update.Associations5G != nil && update.Associations6G != nil &&
		shouldApplyDeviceEvent(entry.associationsAt, entry.associationsSourceAt, entry.associationsAtTrusted, sourceAt, trusted) {
		entry.status.Associations2G = max(0, *update.Associations2G)
		entry.status.Associations5G = max(0, *update.Associations5G)
		entry.status.Associations6G = max(0, *update.Associations6G)
		entry.status.AssociationsMeasured = true
		entry.associationsAt = effectiveAt
		entry.associationsSourceAt = sourceAt
		entry.associationsAtTrusted = trusted
		changed = true
	}
	if changed {
		entry.lastUsed = ingestedAt
		shard.entries[norm] = entry
		s.trimStatusShardLocked(shard, ingestedAt)
	}
	shard.mu.Unlock()
	s.logger.Debug("device event evaluated for status cache",
		"event_type", update.EventType, "serial", norm, "applied", changed, "trusted_timestamp", trusted)
}

func scopeCacheKey(scopeType, id string) string {
	return scopeType + ":" + id
}

func indexProjectionNodes(nodes []models.PropertyTreeNode, currentEntityID, currentEntityName string, out map[string]*models.PropertyTreeNode, metadata map[string]scopeAssignment) {
	for i := range nodes {
		node := &nodes[i]
		entityID, entityName := currentEntityID, currentEntityName
		assignment := scopeAssignment{}
		if node.Type == "property" {
			entityID, entityName = node.ID, node.Name
			assignment.entityID, assignment.entityName = node.ID, node.Name
		} else {
			assignment.entityID, assignment.entityName = entityID, entityName
			assignment.venueID, assignment.venueName = node.ID, node.Name
		}
		assignment.scopeKey = scopeCacheKey(node.Type, node.ID)
		out[assignment.scopeKey] = node
		metadata[assignment.scopeKey] = assignment
		indexProjectionNodes(node.Children, entityID, entityName, out, metadata)
	}
}

func inventoryScope(tag models.InventoryTag) (scopeType, scopeID string) {
	venueID, entityID := strings.TrimSpace(tag.Venue), strings.TrimSpace(tag.Entity)
	if tag.ExtendedInfo != nil {
		if venueID == "" && tag.ExtendedInfo.Venue != nil {
			venueID = strings.TrimSpace(tag.ExtendedInfo.Venue.ID)
		}
		if entityID == "" && tag.ExtendedInfo.Entity != nil {
			entityID = strings.TrimSpace(tag.ExtendedInfo.Entity.ID)
		}
	}
	if venueID != "" {
		return "venue", venueID
	}
	if entityID != "" {
		return "property", entityID
	}
	return "", ""
}

func inventoryRecordID(tag models.InventoryTag, normalizedSerial string) string {
	if id := strings.TrimSpace(tag.ID); id != "" {
		return id
	}
	// OWPROV normally supplies an inventory UUID. Serial is the only stable
	// fallback available for older records that omit it.
	return "serial:" + normalizedSerial
}

func evictOldestSharedInventory(entries map[string]sharedInventoryEntry, excess int) {
	if excess <= 0 {
		return
	}
	if excess > len(entries) {
		excess = len(entries)
	}

	type evictionCandidate struct {
		key      string
		lastUsed time.Time
	}
	candidates := make([]evictionCandidate, 0, len(entries))
	for key, entry := range entries {
		candidates = append(candidates, evictionCandidate{key: key, lastUsed: entry.lastUsed})
	}
	sort.Slice(candidates, func(i, j int) bool {
		return candidates[i].lastUsed.Before(candidates[j].lastUsed)
	})
	for _, candidate := range candidates[:excess] {
		delete(entries, candidate.key)
	}
}

func (s *propertyService) storeSharedInventory(tags []models.InventoryTag, refreshStarted, now time.Time) bool {
	s.inventoryMu.Lock()
	defer s.inventoryMu.Unlock()
	if refreshStarted.Before(s.inventoryDeletedAt) {
		return false
	}
	for _, tag := range tags {
		norm := normalizeSerial(tag.SerialNumber)
		if norm == "" {
			continue
		}
		// Authorization projections for different principals can refresh the
		// same Device concurrently. Never let an earlier-started OWPROV request
		// replace an assignment observed by a later-started request.
		if current, exists := s.inventory[norm]; exists && current.refreshStartedAt.After(refreshStarted) {
			continue
		}
		scopeType, scopeID := inventoryScope(tag)
		s.inventory[norm] = sharedInventoryEntry{
			tag:              tag,
			scopeKey:         scopeCacheKey(scopeType, scopeID),
			recordID:         inventoryRecordID(tag, norm),
			refreshStartedAt: refreshStarted,
			fetchedAt:        now,
			lastUsed:         now,
		}
	}
	for key, entry := range s.inventory {
		if now.Sub(entry.lastUsed) > propertyCacheIdleAge {
			delete(s.inventory, key)
		}
	}
	evictOldestSharedInventory(s.inventory, len(s.inventory)-propertyMaxInventoryItems)
	return true
}

func (s *propertyService) fetchAuthorizationProjection(ctx context.Context, token, reqID, corrID string) (*authorizationProjection, error) {
	refreshStarted := time.Now()
	ctx, cancel := context.WithTimeout(ctx, propertyAggregationTimeout)
	defer cancel()

	tree, err := s.getTree(ctx, token, reqID, corrID)
	if err != nil {
		s.logger.DebugContext(ctx, "authorization projection could not load the property tree",
			"request_id", reqID, "correlation_id", corrID)
		return nil, err
	}
	tags, err := s.provClient.GetAuthorizedInventory(ctx, token, reqID, corrID)
	if err != nil {
		s.logger.DebugContext(ctx, "authorization projection could not load authorized inventory",
			"request_id", reqID, "correlation_id", corrID)
		return nil, err
	}

	nodes := cloneTreeNodes(tree.Nodes)
	nodeIndex := make(map[string]*models.PropertyTreeNode)
	scopeMetadata := make(map[string]scopeAssignment)
	indexProjectionNodes(nodes, "", "", nodeIndex, scopeMetadata)
	assignments := make(map[string]scopeAssignment, len(tags))
	serials := make([]string, 0, len(tags))
	seenFleet := make(map[string]struct{}, len(tags))
	fleet := make([]fleetInventoryReference, 0, len(tags))
	for _, tag := range tags {
		norm := normalizeSerial(tag.SerialNumber)
		if norm == "" {
			continue
		}
		scopeType, scopeID := inventoryScope(tag)
		if _, duplicate := seenFleet[norm]; duplicate {
			s.logger.DebugContext(ctx, "authorization projection rejected duplicate inventory serials",
				"request_id", reqID, "correlation_id", corrID)
			return nil, models.NewApiError(502, "Bad Gateway", "OWPROV returned duplicate authorized inventory serial numbers")
		}
		seenFleet[norm] = struct{}{}
		fleet = append(fleet, fleetInventoryReference{
			serial: tag.SerialNumber, scopeKey: scopeCacheKey(scopeType, scopeID), recordID: inventoryRecordID(tag, norm),
			entity: tag.Entity, venue: tag.Venue, subscriber: tag.Subscriber,
		})
		node := nodeIndex[scopeCacheKey(scopeType, scopeID)]
		if node == nil {
			// Inventory access alone must never make an otherwise hidden scope
			// visible in the Property workspace.
			continue
		}
		assignment := scopeMetadata[scopeCacheKey(scopeType, scopeID)]
		assignment.recordID = inventoryRecordID(tag, norm)
		assignments[norm] = assignment
		node.Devices = append(node.Devices, tag.SerialNumber)
		if node.DeviceNames == nil {
			node.DeviceNames = make(map[string]string)
		}
		node.DeviceNames[norm] = tag.Name
		serials = append(serials, tag.SerialNumber)
	}
	sort.Slice(serials, func(i, j int) bool { return normalizeSerial(serials[i]) < normalizeSerial(serials[j]) })
	now := time.Now()
	if !s.storeSharedInventory(tags, refreshStarted, now) {
		return nil, models.NewApiError(http.StatusServiceUnavailable, "Service Unavailable", "Inventory changed while refreshing authorization; retry the request")
	}
	sort.Slice(fleet, func(i, j int) bool { return fleet[i].serial < fleet[j].serial })
	s.logger.DebugContext(ctx, "authorization projection fetched",
		"scope_count", len(nodeIndex), "inventory_count", len(tags), "assigned_count", len(assignments),
		"latency_ms", now.Sub(refreshStarted).Milliseconds(), "request_id", reqID, "correlation_id", corrID)
	return &authorizationProjection{refreshStartedAt: refreshStarted, fleet: fleet, nodes: nodes, assignments: assignments, serials: serials, fetchedAt: now, lastUsed: now}, nil
}

func (s *propertyService) beginProjectionRefresh(key string) (*projectionGuard, uint64) {
	now := time.Now()
	s.projectionMu.Lock()
	defer s.projectionMu.Unlock()
	guard := s.projectionGuards[key]
	if guard == nil {
		guard = &projectionGuard{}
		s.projectionGuards[key] = guard
	}
	guard.lastUsed = now
	return guard, guard.generation
}

func (s *propertyService) storeProjection(key string, projection *authorizationProjection, expectedGuard *projectionGuard, expectedGeneration uint64) bool {
	if key == "" || projection == nil || expectedGuard == nil {
		return false
	}
	now := time.Now()
	s.projectionMu.Lock()
	defer s.projectionMu.Unlock()
	guard := s.projectionGuards[key]
	if guard != expectedGuard || guard.generation != expectedGeneration || projection.refreshStartedAt.Before(s.inventoryDeletedAt) {
		return false
	}
	guard.lastUsed = now
	s.projections[key] = projection
	for cacheKey, cached := range s.projections {
		if now.Sub(cached.lastUsed) > propertyCacheIdleAge {
			delete(s.projections, cacheKey)
		}
	}
	projectionItems := 0
	for _, cached := range s.projections {
		projectionItems += max(len(cached.assignments), len(cached.fleet))
	}
	for len(s.projections) > propertyMaxPrincipals || projectionItems > propertyMaxProjectionItems {
		oldestKey := ""
		var oldest time.Time
		for cacheKey, cached := range s.projections {
			if cacheKey == key {
				continue
			}
			if oldestKey == "" || cached.lastUsed.Before(oldest) {
				oldestKey, oldest = cacheKey, cached.lastUsed
			}
		}
		if oldestKey == "" {
			break
		}
		evicted := s.projections[oldestKey]
		projectionItems -= max(len(evicted.assignments), len(evicted.fleet))
		delete(s.projections, oldestKey)
	}
	for guardKey, candidate := range s.projectionGuards {
		if _, cached := s.projections[guardKey]; !cached && now.Sub(candidate.lastUsed) > propertyCacheIdleAge {
			delete(s.projectionGuards, guardKey)
		}
	}
	return true
}

func (s *propertyService) refreshProjection(ctx context.Context, key, token, reqID, corrID string) (*authorizationProjection, error) {
	guard, generation := s.beginProjectionRefresh(key)
	projection, err := s.fetchAuthorizationProjection(ctx, token, reqID, corrID)
	if err != nil {
		if isExplicitAuthorizationDenial(err) {
			s.logger.DebugContext(ctx, "invalidating authorization projection after downstream denial",
				"request_id", reqID, "correlation_id", corrID)
			s.invalidateProjectionKey(key)
		}
		return nil, err
	}
	if !s.storeProjection(key, projection, guard, generation) {
		s.logger.DebugContext(ctx, "discarding refreshed projection after authorization changed",
			"request_id", reqID, "correlation_id", corrID)
		return nil, models.NewApiError(http.StatusServiceUnavailable, "Service Unavailable", "authorization changed while refreshing the Property projection")
	}
	return projection, nil
}

func (s *propertyService) getAuthorizationProjection(ctx context.Context, token, reqID, corrID string) (*authorizationProjection, string, error) {
	key := principalCacheKey(token)
	if key == "" {
		projection, err := s.fetchAuthorizationProjection(ctx, token, reqID, corrID)
		if err != nil {
			return nil, "unavailable", err
		}
		return projection, "complete", nil
	}

	now := time.Now()
	s.projectionMu.Lock()
	cached := s.projections[key]
	if cached != nil {
		cached.lastUsed = now
		age := now.Sub(cached.fetchedAt)
		if age < propertyCacheTTL {
			s.projectionMu.Unlock()
			s.logger.DebugContext(ctx, "authorization projection cache hit",
				"consumer", "property", "age_ms", age.Milliseconds(), "request_id", reqID, "correlation_id", corrID)
			return cached, "complete", nil
		}
		if age < propertyMaxStaleAge {
			s.projectionMu.Unlock()
			s.logger.DebugContext(ctx, "serving cached authorization projection during refresh",
				"age_ms", age.Milliseconds(), "request_id", reqID, "correlation_id", corrID)
			tokenClone, reqClone, corrClone := strings.Clone(token), strings.Clone(reqID), strings.Clone(corrID)
			_ = s.projectionSF.DoChan(key, func() (any, error) {
				return s.refreshProjection(context.Background(), key, tokenClone, reqClone, corrClone)
			})
			return cached, "stale", nil
		}
	}
	s.projectionMu.Unlock()
	s.logger.DebugContext(ctx, "property waiting for an authorization projection",
		"request_id", reqID, "correlation_id", corrID)

	resultCh := s.projectionSF.DoChan(key, func() (any, error) {
		return s.refreshProjection(ctx, key, token, reqID, corrID)
	})
	select {
	case <-ctx.Done():
		return nil, "unavailable", ctx.Err()
	case result := <-resultCh:
		if result.Err != nil {
			return nil, "unavailable", result.Err
		}
		projection, ok := result.Val.(*authorizationProjection)
		if !ok || projection == nil {
			return nil, "unavailable", fmt.Errorf("invalid authorization projection")
		}
		return projection, "complete", nil
	}
}

func (s *propertyService) materializeInventory(projection *authorizationProjection) (map[string]models.InventoryTag, error) {
	return s.materializeInventoryAssignments(projection.assignments)
}

func (s *propertyService) materializeScopedInventory(projection *authorizationProjection, serials map[string]string) (map[string]models.InventoryTag, error) {
	assignments := make(map[string]scopeAssignment, len(serials))
	for norm := range serials {
		assignment, ok := projection.assignments[norm]
		if !ok {
			return nil, fmt.Errorf("authorized scope references missing inventory assignment %q", norm)
		}
		assignments[norm] = assignment
	}
	return s.materializeInventoryAssignments(assignments)
}

func (s *propertyService) materializeInventoryAssignments(assignments map[string]scopeAssignment) (map[string]models.InventoryTag, error) {
	inventory := make(map[string]models.InventoryTag, len(assignments))
	now := time.Now()
	s.inventoryMu.Lock()
	defer s.inventoryMu.Unlock()
	for norm, assignment := range assignments {
		entry, ok := s.inventory[norm]
		if !ok {
			return nil, fmt.Errorf("shared inventory entry %q was evicted", norm)
		}
		if entry.scopeKey != assignment.scopeKey || entry.recordID != assignment.recordID {
			return nil, fmt.Errorf("shared inventory assignment changed for %q", norm)
		}
		entry.lastUsed = now
		s.inventory[norm] = entry
		tag := entry.tag
		tag.Entity, tag.Venue = assignment.entityID, assignment.venueID
		tag.ExtendedInfo = &models.InventoryExtendedInfo{}
		if assignment.entityID != "" {
			tag.ExtendedInfo.Entity = &models.ExtendedEntity{ID: assignment.entityID, Name: assignment.entityName}
		}
		if assignment.venueID != "" {
			tag.ExtendedInfo.Venue = &models.ExtendedVenue{ID: assignment.venueID, Name: assignment.venueName}
		}
		inventory[norm] = tag
	}
	return inventory, nil
}

// latestStatusFieldTimestamp is used only to protect field updates from an
// older overlapping OWGW request. It is not connectivity freshness: sanity
// and IP observations must never extend Online/Offline evidence.
func latestStatusFieldTimestamp(entry sharedStatusEntry) time.Time {
	latest := entry.fetchedAt
	if entry.connectedAt.After(latest) {
		latest = entry.connectedAt
	}
	if entry.sanityAt.After(latest) {
		latest = entry.sanityAt
	}
	if entry.ipAddressAt.After(latest) {
		latest = entry.ipAddressAt
	}
	for _, at := range [...]time.Time{entry.memoryTelemetry.at, entry.loadTelemetry.at, entry.temperatureTelemetry.at} {
		if at.After(latest) {
			latest = at
		}
	}
	if entry.associationsAt.After(latest) {
		latest = entry.associationsAt
	}
	return latest
}

func propertyStatusForRead(entry sharedStatusEntry, now time.Time) models.GatewayDeviceStatus {
	status := entry.status
	if entry.sanityAt.IsZero() || now.Sub(entry.sanityAt) >= propertyMaxStaleAge {
		status.Sanity = nil
	}
	if entry.ipAddressAt.IsZero() || now.Sub(entry.ipAddressAt) >= propertyMaxStaleAge {
		status.IPAddress = ""
	}
	if !entry.memoryTelemetry.fresh(now) {
		status.MemoryUsed = nil
	}
	if !entry.loadTelemetry.fresh(now) {
		status.Load = nil
	}
	if !entry.temperatureTelemetry.fresh(now) {
		status.Temperature = nil
	}
	if entry.associationsAt.IsZero() || now.Sub(entry.associationsAt) >= propertyMaxStaleAge {
		clearDeviceAssociations(&status)
	}
	// Firmware, certificate expiry, and last-contact are not maintained by the current Kafka patch
	// stream. Do not expose them after the complete OWGW record has expired.
	if entry.fetchedAt.IsZero() || now.Sub(entry.fetchedAt) >= propertyMaxStaleAge {
		status.Firmware = ""
		status.CertificateExpiryDate = nil
		status.LastContact = nil
	}
	return status
}

func (s *propertyService) readStatusCache(serials []string, now time.Time) (map[string]models.GatewayDeviceStatus, []string, bool, bool, time.Time) {
	return readStatusCacheValues(s, serials, now, fullCachedStatus)
}

func fullCachedStatus(entry sharedStatusEntry, now time.Time) models.GatewayDeviceStatus {
	return propertyStatusForRead(entry, now)
}

func readStatusCacheValues[T any](s *propertyService, serials []string, now time.Time, value func(sharedStatusEntry, time.Time) T) (map[string]T, []string, bool, bool, time.Time) {
	var statuses map[string]T
	if value != nil {
		statuses = make(map[string]T, len(serials))
	}
	missing := make([]string, 0)
	stale := false
	negativeCached := false
	var asOf time.Time
	grouped := make([][]string, len(s.statusShards))
	for _, serial := range serials {
		norm := normalizeSerial(serial)
		if norm != "" {
			index := statusShardIndex(norm, len(s.statusShards))
			grouped[index] = append(grouped[index], serial)
		}
	}
	for index, group := range grouped {
		if len(group) == 0 {
			continue
		}
		shard := &s.statusShards[index]
		shard.mu.RLock()
		for _, serial := range group {
			norm := normalizeSerial(serial)
			entry, exists := shard.entries[norm]
			negativeFresh := exists && !entry.missingAt.IsZero() && now.Sub(entry.missingAt) < propertyNegativeStatusTTL
			connectivityAt := entry.connectedAt
			if exists && entry.known && !connectivityAt.IsZero() && now.Sub(connectivityAt) < propertyMaxStaleAge {
				if value != nil {
					statuses[norm] = value(entry, now)
				}
				if asOf.IsZero() || connectivityAt.Before(asOf) {
					asOf = connectivityAt
				}
				// Kafka events keep individual fields current, but they do not
				// represent a complete OWGW Device record. Only fetchedAt controls
				// when authoritative reconciliation is required.
				if negativeFresh {
					negativeCached = true
					if asOf.IsZero() || entry.missingAt.Before(asOf) {
						asOf = entry.missingAt
					}
				} else if entry.fetchedAt.IsZero() || now.Sub(entry.fetchedAt) >= propertyCacheTTL {
					missing = append(missing, serial)
					stale = true
				}
			} else if negativeFresh {
				negativeCached = true
				if asOf.IsZero() || entry.missingAt.Before(asOf) {
					asOf = entry.missingAt
				}
			} else {
				missing = append(missing, serial)
			}
		}
		shard.mu.RUnlock()
	}
	return statuses, missing, stale, negativeCached, asOf
}

func mergeOWGWField(currentAt, currentSourceAt *time.Time, currentTrusted *bool, fieldBaseline time.Time) bool {
	if *currentTrusted && currentAt.After(fieldBaseline) {
		return false
	}
	*currentAt = fieldBaseline
	*currentSourceAt = fieldBaseline
	*currentTrusted = true
	return true
}

func mergeOWGWTelemetry(cached, incoming *float64, timestamp *telemetryTimestamp, fieldBaseline time.Time) *float64 {
	if !validTelemetry(incoming) || !mergeOWGWField(&timestamp.at, &timestamp.sourceAt, &timestamp.trusted, fieldBaseline) {
		return cached
	}
	timestamp.fromKafka = false
	return incoming
}

func (s *propertyService) mergeOWGWStatuses(values map[string]models.GatewayDeviceStatus, refreshStarted, now time.Time) {
	// Kafka source timestamps have second-level precision. Use the same precision
	// for the OWGW ordering baseline so events from the same second follow the
	// documented last-ingested tie-breaker.
	fieldBaseline := refreshStarted.Truncate(time.Second)
	for norm, value := range values {
		if norm == "" {
			continue
		}
		shard := s.statusShard(norm)
		shard.mu.Lock()
		entry := shard.entries[norm]
		// Portfolio and scoped requests can refresh the same Device in different
		// singleflight batches. A response from an older attempt must not replace
		// an authoritative refresh that started later and completed first.
		if entry.authoritativeStartedAt.After(refreshStarted) {
			shard.mu.Unlock()
			continue
		}
		owgwConnected := value.Connected
		if !mergeOWGWField(&entry.connectedAt, &entry.connectedSourceAt, &entry.connectedAtTrusted, fieldBaseline) {
			value.Connected = entry.status.Connected
		}
		if !mergeOWGWField(&entry.sanityAt, &entry.sanitySourceAt, &entry.sanityAtTrusted, fieldBaseline) {
			value.Sanity = entry.status.Sanity
		}
		if !mergeOWGWField(&entry.ipAddressAt, &entry.ipAddressSourceAt, &entry.ipAddressAtTrusted, fieldBaseline) {
			value.IPAddress = entry.status.IPAddress
		}
		value.MemoryUsed = mergeOWGWTelemetry(entry.status.MemoryUsed, value.MemoryUsed, &entry.memoryTelemetry, fieldBaseline)
		value.Load = mergeOWGWTelemetry(entry.status.Load, value.Load, &entry.loadTelemetry, fieldBaseline)
		if entry.temperatureTelemetry.fromKafka && entry.temperatureTelemetry.fresh(now) {
			// OWGW only reads unit.temperature[0]. Keep the Kafka observation,
			// which may come from radios[].temperature, without refreshing its age.
			value.Temperature = entry.status.Temperature
		} else {
			value.Temperature = mergeOWGWTelemetry(entry.status.Temperature, value.Temperature, &entry.temperatureTelemetry, fieldBaseline)
		}
		if !mergeOWGWField(&entry.associationsAt, &entry.associationsSourceAt, &entry.associationsAtTrusted, fieldBaseline) {
			value.Associations2G = entry.status.Associations2G
			value.Associations5G = entry.status.Associations5G
			value.Associations6G = entry.status.Associations6G
			value.AssociationsMeasured = entry.status.AssociationsMeasured
		} else if owgwConnected {
			// OWGW reports zero both for no clients and before the first association report.
			value.AssociationsMeasured = true
		} else {
			clearDeviceAssociations(&value)
		}
		entry.status = value
		entry.known = true
		entry.fetchedAt = now
		entry.missingAt = time.Time{}
		entry.lastUsed = now
		entry.authoritativeStartedAt = refreshStarted
		shard.entries[norm] = entry
		s.trimStatusShardLocked(shard, now)
		shard.mu.Unlock()
	}
}

func onlySuccessfulOWGWOmissions(errs []models.DataQualityError) bool {
	for _, item := range errs {
		if item.Code != "STATUS_RESPONSE_INCOMPLETE" {
			return false
		}
	}
	return true
}

func (s *propertyService) markMissingOWGWStatuses(requested []string, values map[string]models.GatewayDeviceStatus, refreshStarted, now time.Time) {
	for _, serial := range requested {
		norm := normalizeSerial(serial)
		if norm == "" {
			continue
		}
		if _, returned := values[norm]; returned {
			continue
		}
		shard := s.statusShard(norm)
		shard.mu.Lock()
		entry := shard.entries[norm]
		// A different OWGW batch or Kafka event may have updated this Device
		// while the omitting request was in flight. Never let an older omission
		// replace a newer factual field or reinstate its negative marker.
		if entry.authoritativeStartedAt.After(refreshStarted) || latestStatusFieldTimestamp(entry).After(refreshStarted) {
			shard.mu.Unlock()
			continue
		}
		// Preserve a recent factual Kafka connection event while OWGW catches
		// up. The negative marker still suppresses repeated reconciliation.
		preserveConnection := entry.known && !entry.connectedAt.IsZero() && now.Sub(entry.connectedAt) < propertyMaxStaleAge
		if !preserveConnection {
			entry = sharedStatusEntry{status: models.GatewayDeviceStatus{SerialNumber: serial}}
		}
		entry.fetchedAt = time.Time{}
		entry.missingAt = now
		entry.lastUsed = now
		entry.authoritativeStartedAt = refreshStarted
		shard.entries[norm] = entry
		s.trimStatusShardLocked(shard, now)
		shard.mu.Unlock()
	}
}

func statusRefreshKey(serials []string) string {
	normalized := make([]string, 0, len(serials))
	for _, serial := range serials {
		if norm := normalizeSerial(serial); norm != "" {
			normalized = append(normalized, norm)
		}
	}
	sort.Strings(normalized)
	hash := sha256.Sum256([]byte(strings.Join(normalized, "\n")))
	return hex.EncodeToString(hash[:])
}

func (s *propertyService) getSharedStatuses(ctx context.Context, serials []string, token, reqID, corrID string) (map[string]models.GatewayDeviceStatus, []models.DataQualityError, bool, time.Time) {
	statuses, statusErrors, stale, asOf, _ := s.getSharedStatusesWithAuthorization(ctx, serials, token, reqID, corrID, false)
	return statuses, statusErrors, stale, asOf
}

func (s *propertyService) getSharedStatusesWithAuthorization(ctx context.Context, serials []string, token, reqID, corrID string, strictAuthorization bool) (map[string]models.GatewayDeviceStatus, []models.DataQualityError, bool, time.Time, error) {
	return getSharedStatusValues(s, ctx, serials, token, reqID, corrID, strictAuthorization, fullCachedStatus)
}

func getSharedStatusValues[T any](s *propertyService, ctx context.Context, serials []string, token, reqID, corrID string, strictAuthorization bool, value func(sharedStatusEntry, time.Time) T) (map[string]T, []models.DataQualityError, bool, time.Time, error) {
	now := time.Now()
	statuses, missing, stale, negativeCached, asOf := readStatusCacheValues(s, serials, now, value)
	s.logger.DebugContext(ctx, "status cache checked",
		"requested_count", len(serials), "cached_count", len(statuses), "missing_count", len(missing),
		"stale", stale, "negative_cache_hit", negativeCached, "strict_authorization", strictAuthorization,
		"request_id", reqID, "correlation_id", corrID)
	if len(missing) == 0 {
		if negativeCached {
			return statuses, []models.DataQualityError{{Source: "owgw", Code: "STATUS_RESPONSE_INCOMPLETE", Retryable: true}}, stale, asOf, nil
		}
		return statuses, nil, stale, asOf, nil
	}

	missingSet := make(map[string]struct{}, len(missing))
	for _, serial := range missing {
		missingSet[normalizeSerial(serial)] = struct{}{}
	}
	ordered := append([]string(nil), serials...)
	sort.Slice(ordered, func(i, j int) bool { return normalizeSerial(ordered[i]) < normalizeSerial(ordered[j]) })
	type refreshJob struct {
		key     string
		missing []string
	}
	jobs := make([]refreshJob, 0, (len(ordered)+propertyStatusBatchSize-1)/propertyStatusBatchSize)
	var refreshPrefix string
	if strictAuthorization {
		// OWGW refreshes use the caller's credential. Keep Dashboard denials
		// separate from other callers and from best-effort Property refreshes.
		refreshPrefix = "dashboard:" + principalCacheKey(token) + ":"
	}
	for start := 0; start < len(ordered); start += propertyStatusBatchSize {
		end := min(start+propertyStatusBatchSize, len(ordered))
		fullBatch := ordered[start:end]
		batchMissing := make([]string, 0, len(fullBatch))
		for _, serial := range fullBatch {
			if _, ok := missingSet[normalizeSerial(serial)]; ok {
				batchMissing = append(batchMissing, serial)
			}
		}
		if len(batchMissing) > 0 {
			// Keep the batch key stable as requests fill the shared cache.
			jobs = append(jobs, refreshJob{key: refreshPrefix + statusRefreshKey(fullBatch), missing: batchMissing})
		}
	}

	var errsMu sync.Mutex
	errs := make([]models.DataQualityError, 0)
	var authorizationErr error
	var cancellationOnce sync.Once
	appendCancellation := func() {
		cancellationOnce.Do(func() {
			errsMu.Lock()
			errs = append(errs, models.DataQualityError{Source: "owgw", Code: "STATUS_BATCH_CANCELLED", Retryable: true})
			errsMu.Unlock()
		})
	}
	jobCh := make(chan refreshJob)
	var wg sync.WaitGroup
	for range min(propertyOWGWConcurrency, len(jobs)) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for job := range jobCh {
				resultCh := s.statusSF.DoChan(job.key, func() (any, error) {
					// A preceding singleflight invocation may have completed between
					// this request's initial cache read and entry into the callback.
					// Recheck so late equivalent callers do not repeat the OWGW batch.
					_, stillMissing, _, _, _ := readStatusCacheValues[T](s, job.missing, time.Now(), nil)
					if len(stillMissing) == 0 {
						return []models.DataQualityError(nil), nil
					}
					started := time.Now()
					values, batchErrs, err := s.getStatuses(ctx, stillMissing, token, reqID, corrID, strictAuthorization)
					if err != nil {
						return nil, err
					}
					completedAt := time.Now()
					s.mergeOWGWStatuses(values, started, completedAt)
					if onlySuccessfulOWGWOmissions(batchErrs) {
						s.markMissingOWGWStatuses(stillMissing, values, started, completedAt)
					}
					return batchErrs, nil
				})
				var batchErrs []models.DataQualityError
				select {
				case <-ctx.Done():
					appendCancellation()
					return
				case result := <-resultCh:
					if strictAuthorization && isExplicitAuthorizationDenial(result.Err) {
						errsMu.Lock()
						if authorizationErr == nil {
							authorizationErr = result.Err
						}
						errsMu.Unlock()
					} else if result.Err != nil {
						batchErrs = []models.DataQualityError{{Source: "owgw", Code: "STATUS_BATCH_UNAVAILABLE", Retryable: true}}
					} else {
						batchErrs, _ = result.Val.([]models.DataQualityError)
					}
				}
				if len(batchErrs) > 0 {
					errsMu.Lock()
					errs = append(errs, batchErrs...)
					errsMu.Unlock()
				}
			}
		}()
	}
enqueueRefreshJobs:
	for _, job := range jobs {
		select {
		case jobCh <- job:
		case <-ctx.Done():
			break enqueueRefreshJobs
		}
	}
	close(jobCh)
	wg.Wait()
	if authorizationErr != nil {
		return nil, nil, false, time.Time{}, authorizationErr
	}
	statuses, stillMissing, staleAfter, negativeAfter, refreshedAt := readStatusCacheValues(s, serials, time.Now(), value)
	if (len(stillMissing) > 0 || negativeAfter) && len(errs) == 0 {
		errs = append(errs, models.DataQualityError{Source: "owgw", Code: "STATUS_RESPONSE_INCOMPLETE", Retryable: true})
	}
	if !refreshedAt.IsZero() {
		asOf = refreshedAt
	}
	s.logger.DebugContext(ctx, "status cache refresh completed",
		"batch_count", len(jobs), "status_count", len(statuses), "missing_count", len(stillMissing),
		"stale", staleAfter, "issue_count", len(errs), "latency_ms", time.Since(now).Milliseconds(),
		"request_id", reqID, "correlation_id", corrID)
	return statuses, errs, staleAfter, asOf, nil
}

func isExplicitAuthorizationDenial(err error) bool {
	var apiErr models.ApiError
	return errors.As(err, &apiErr) && (apiErr.ErrorCode == http.StatusUnauthorized || apiErr.ErrorCode == http.StatusForbidden)
}

func (s *propertyService) invalidateProjectionKey(key string) {
	if key == "" {
		return
	}
	s.projectionMu.Lock()
	defer s.projectionMu.Unlock()
	s.invalidateProjectionLocked(key)
}

func (s *propertyService) invalidateProjectionLocked(key string) {
	delete(s.projections, key)
	guard := s.projectionGuards[key]
	if guard == nil {
		guard = &projectionGuard{}
		s.projectionGuards[key] = guard
	}
	guard.generation++
	guard.lastUsed = time.Now()
}

func (s *propertyService) invalidateProjection(token string) {
	s.invalidateProjectionKey(principalCacheKey(token))
}

func (s *propertyService) getOperationalSnapshot(ctx context.Context, token, reqID, corrID string) (*operationalSnapshot, string, error) {
	ctx, cancel := context.WithTimeout(ctx, propertyAggregationTimeout)
	defer cancel()

	projection, state, err := s.getAuthorizationProjection(ctx, token, reqID, corrID)
	if err != nil {
		return nil, state, err
	}
	inventory, err := s.materializeInventory(projection)
	if err != nil {
		// A bounded shared cache may evict an entry referenced by an otherwise
		// fresh principal projection. Refresh that projection once to repopulate
		// the shared object before failing the request.
		s.invalidateProjection(token)
		projection, state, err = s.getAuthorizationProjection(ctx, token, reqID, corrID)
		if err != nil {
			return nil, state, err
		}
		inventory, err = s.materializeInventory(projection)
		if err != nil {
			return nil, "unavailable", err
		}
	}
	statuses, statusErrors, statusStale, measuredAt := s.getSharedStatuses(ctx, projection.serials, token, reqID, corrID)
	if len(statusErrors) > 0 {
		state = "partial"
	} else if statusStale && state == "complete" {
		state = "stale"
	}
	if measuredAt.IsZero() {
		measuredAt = projection.fetchedAt
	}
	return &operationalSnapshot{
		nodes: cloneTreeNodes(projection.nodes), inventory: inventory, statuses: statuses,
		statusErrors: statusErrors, fetchedAt: measuredAt,
	}, state, nil
}

func (s *propertyService) getScopeOperationalSnapshot(ctx context.Context, scopeType, scopeID, token, reqID, corrID string) (*operationalSnapshot, *models.PropertyTreeNode, string, error) {
	ctx, cancel := context.WithTimeout(ctx, propertyAggregationTimeout)
	defer cancel()

	state := "unavailable"
	for attempt := 0; attempt < 2; attempt++ {
		projection, projectionState, err := s.getAuthorizationProjection(ctx, token, reqID, corrID)
		state = projectionState
		if err != nil {
			return nil, nil, state, err
		}

		cachedNode, ok := findScope(projection.nodes, scopeType, scopeID)
		if !ok {
			if attempt == 0 {
				// Revalidate once so a newly authorized scope is not hidden by a
				// fresh projection, while arbitrary IDs still fail closed.
				s.invalidateProjection(token)
				continue
			}
			return nil, nil, state, models.NewApiError(404, "Not Found", "Property or venue not found in the authorized hierarchy")
		}
		nodes := cloneTreeNodes([]models.PropertyTreeNode{*cachedNode})
		node := &nodes[0]

		serialMap := make(map[string]string)
		collectSerials(*node, true, serialMap)
		inventory, err := s.materializeScopedInventory(projection, serialMap)
		if err != nil {
			if attempt == 0 {
				// A selected shared entry may have been evicted or reassigned since
				// this projection was built. Refresh authorization and resolve the
				// requested scope again before failing closed.
				s.invalidateProjection(token)
				continue
			}
			return nil, nil, "unavailable", err
		}

		serials := make([]string, 0, len(serialMap))
		for _, serial := range serialMap {
			serials = append(serials, serial)
		}
		statuses, statusErrors, statusStale, measuredAt := s.getSharedStatuses(ctx, serials, token, reqID, corrID)
		if len(statusErrors) > 0 {
			state = "partial"
		} else if statusStale && state == "complete" {
			state = "stale"
		}
		if measuredAt.IsZero() {
			measuredAt = projection.fetchedAt
		}
		snapshot := &operationalSnapshot{
			nodes: nodes, inventory: inventory, statuses: statuses,
			statusErrors: statusErrors, fetchedAt: measuredAt,
		}
		return snapshot, node, state, nil
	}

	return nil, nil, state, models.NewApiError(503, "Service Unavailable", "Unable to resolve the authorized Property scope")
}

func summarize(serials map[string]string, statuses map[string]models.GatewayDeviceStatus) models.ScopeSummary {
	summary := models.ScopeSummary{TotalDevices: len(serials)}
	for norm := range serials {
		status, exists := statuses[norm]
		if !exists {
			summary.UnknownDevices++
			continue
		}
		summary.StatusMeasuredFor++
		if status.Connected {
			summary.OnlineDevices++
		} else {
			summary.OfflineDevices++
		}
	}
	return summary
}

func makeDataQuality(summary models.ScopeSummary, errs []models.DataQualityError, state string, asOf time.Time) models.DataQuality {
	if state == "" {
		state = "complete"
	}
	return models.DataQuality{
		State:              state,
		Partial:            len(errs) > 0,
		UnknownDeviceCount: summary.UnknownDevices,
		AsOf:               asOf.UTC().Format(time.RFC3339),
		Errors:             errs,
	}
}

func (s *propertyService) GetOverview(ctx context.Context, scopeType, scopeID, token, reqID, corrID string) (*models.ScopeOverviewResponse, error) {
	snapshot, node, dqState, err := s.getScopeOperationalSnapshot(ctx, scopeType, scopeID, token, reqID, corrID)
	if err != nil {
		return nil, err
	}
	serialMap := make(map[string]string)
	collectSerials(*node, true, serialMap)
	summary := summarize(serialMap, snapshot.statuses)

	children := make([]models.ChildScopeSummary, 0, len(node.Children))
	for _, child := range node.Children {
		childSerials := make(map[string]string)
		collectSerials(child, true, childSerials)
		children = append(children, models.ChildScopeSummary{
			ID: child.ID, Type: child.Type, Name: child.Name, Summary: summarize(childSerials, snapshot.statuses),
		})
	}
	return &models.ScopeOverviewResponse{
		ID: node.ID, Type: node.Type, Name: node.Name, Summary: summary, Children: children,
		DataQuality: makeDataQuality(summary, snapshot.statusErrors, dqState, snapshot.fetchedAt), IncludesDesc: true,
	}, nil
}

func propertyDeviceItem(tag models.InventoryTag, statuses map[string]models.GatewayDeviceStatus) models.PropertyDeviceItem {
	status, known := statuses[normalizeSerial(tag.SerialNumber)]
	availability := "unknown"
	if known && status.Connected {
		availability = "online"
	} else if known {
		availability = "offline"
	}
	item := models.PropertyDeviceItem{
		SerialNumber: tag.SerialNumber, Name: tag.Name, Description: tag.Description,
		DeviceType: tag.DeviceType, DeviceGroup: tag.DevClass, EntityID: tag.Entity,
		VenueID: tag.Venue, Availability: availability,
		Connected: known && status.Connected, StatusKnown: known,
	}
	if item.Name == "" {
		item.Name = tag.SerialNumber
	}
	if tag.ExtendedInfo != nil {
		if tag.ExtendedInfo.Entity != nil {
			item.EntityID, item.EntityName = tag.ExtendedInfo.Entity.ID, tag.ExtendedInfo.Entity.Name
		}
		if tag.ExtendedInfo.Venue != nil {
			item.VenueID, item.VenueName = tag.ExtendedInfo.Venue.ID, tag.ExtendedInfo.Venue.Name
		}
	}
	if known {
		item.IPAddress, item.Firmware, item.LastContact = status.IPAddress, status.Firmware, status.LastContact
		item.Sanity = status.Sanity
		if item.DeviceType == "" {
			item.DeviceType = status.Compatible
		}
		if item.DeviceGroup == "" {
			item.DeviceGroup = strings.ToLower(status.DeviceType)
		}
	}
	return item
}

func matchesDevice(item models.PropertyDeviceItem, q models.ScopedDevicesQuery) bool {
	if q.Search != "" {
		needle := strings.ToLower(strings.TrimSpace(q.Search))
		haystack := strings.ToLower(item.Name + " " + item.SerialNumber + " " + item.Description)
		if !strings.Contains(haystack, needle) && !strings.Contains(normalizeSerial(item.SerialNumber), normalizeSerial(needle)) {
			return false
		}
	}
	if q.VenueID != "" && item.VenueID != q.VenueID {
		return false
	}
	if q.Availability != "" && item.Availability != strings.ToLower(q.Availability) {
		return false
	}
	if q.DeviceType != "" && !strings.EqualFold(item.DeviceType, q.DeviceType) && !strings.EqualFold(item.DeviceGroup, q.DeviceType) {
		return false
	}
	switch strings.ToLower(q.Attention) {
	case "low-sanity":
		if item.Availability == "offline" || item.Sanity == nil || *item.Sanity >= 90 {
			return false
		}
	case "sanity-unavailable":
		if item.Availability == "offline" || item.Sanity != nil {
			return false
		}
	}
	return true
}

func (s *propertyService) GetDevices(ctx context.Context, scopeType, scopeID, token, reqID, corrID string, q models.ScopedDevicesQuery) (*models.ScopedDevicesResponse, error) {
	if q.PageIndex < 0 {
		q.PageIndex = 0
	}
	if q.PageSize <= 0 || q.PageSize > 500 {
		q.PageSize = 25
	}
	snapshot, node, dqState, err := s.getScopeOperationalSnapshot(ctx, scopeType, scopeID, token, reqID, corrID)
	if err != nil {
		return nil, err
	}
	serialMap := make(map[string]string)
	collectSerials(*node, true, serialMap)
	tags := make([]models.InventoryTag, 0, len(serialMap))
	for norm := range serialMap {
		if tag, exists := snapshot.inventory[norm]; exists {
			tags = append(tags, tag)
		}
	}
	summary := summarize(serialMap, snapshot.statuses)
	items := make([]models.PropertyDeviceItem, 0, len(tags))
	for _, tag := range tags {
		item := propertyDeviceItem(tag, snapshot.statuses)
		if matchesDevice(item, q) {
			items = append(items, item)
		}
	}
	sort.Slice(items, func(i, j int) bool {
		if strings.EqualFold(items[i].Name, items[j].Name) {
			return items[i].SerialNumber < items[j].SerialNumber
		}
		return strings.ToLower(items[i].Name) < strings.ToLower(items[j].Name)
	})
	total := len(items)
	totalPages := 1
	if total > 0 {
		totalPages = int(math.Ceil(float64(total) / float64(q.PageSize)))
	}
	var pageDevices []models.PropertyDeviceItem
	if total == 0 || q.PageIndex >= totalPages {
		pageDevices = []models.PropertyDeviceItem{}
	} else {
		start := q.PageIndex * q.PageSize
		if start < 0 || start > total {
			start = total
		}
		end := start + q.PageSize
		if end < start || end > total {
			end = total
		}
		pageDevices = items[start:end]
	}
	return &models.ScopedDevicesResponse{
		Devices: pageDevices, TotalCount: total, PageIndex: q.PageIndex, PageSize: q.PageSize,
		TotalPages: totalPages, Summary: summary, DataQuality: makeDataQuality(summary, snapshot.statusErrors, dqState, snapshot.fetchedAt),
	}, nil
}
