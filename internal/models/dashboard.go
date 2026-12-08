package models

// DashboardScope identifies the caller-authorized scope represented by a
// dashboard response. "all" means the complete assigned universe visible to
// the current caller, never a platform-global bypass.
type DashboardScope struct {
	Type string `json:"type"`
	ID   string `json:"id,omitempty"`
	Name string `json:"name"`
}

type DashboardSummary struct {
	TotalDevices             int      `json:"totalDevices"`
	OnlineDevices            int      `json:"onlineDevices"`
	OfflineDevices           int      `json:"offlineDevices"`
	UnknownDevices           int      `json:"unknownDevices"`
	StatusMeasuredFor        int      `json:"statusMeasuredFor"`
	SanityMeasuredDevices    int      `json:"sanityMeasuredDevices"`
	SanityUnavailableDevices int      `json:"sanityUnavailableDevices"`
	AffectedLocations        int      `json:"affectedLocations"`
	OnlinePercent            *float64 `json:"onlinePercent"`
	StatusCoveragePercent    *float64 `json:"statusCoveragePercent"`
}

type DashboardAttentionItem struct {
	ScopeType       string   `json:"scopeType"`
	ScopeID         string   `json:"scopeId"`
	Name            string   `json:"name"`
	VisiblePath     []string `json:"visiblePath"`
	TotalDevices    int      `json:"totalDevices"`
	OnlineDevices   int      `json:"onlineDevices"`
	OfflineDevices  int      `json:"offlineDevices"`
	UnknownDevices  int      `json:"unknownDevices"`
	AffectedDevices int      `json:"affectedDevices"`
	PrimaryReason   string   `json:"primaryReason"`
}

type DashboardAttention struct {
	Items      []DashboardAttentionItem `json:"items"`
	PageIndex  int                      `json:"pageIndex"`
	PageSize   int                      `json:"pageSize"`
	TotalCount int                      `json:"totalCount"`
	TotalPages int                      `json:"totalPages"`
}

type DashboardDataQuality struct {
	State                  string             `json:"state"`
	Partial                bool               `json:"partial"`
	InventoryAuthoritative bool               `json:"inventoryAuthoritative"`
	UnknownDeviceCount     int                `json:"unknownDeviceCount"`
	AsOf                   string             `json:"asOf,omitempty"`
	AuthorizationAsOf      string             `json:"authorizationAsOf"`
	GeneratedAt            string             `json:"generatedAt"`
	Errors                 []DataQualityError `json:"errors"`
}

type DashboardClients struct {
	TotalClients    int `json:"totalClients"`
	Clients2G       int `json:"clients2G"`
	Clients5G       int `json:"clients5G"`
	Clients6G       int `json:"clients6G"`
	DevicesWithData int `json:"devicesWithData"`
}

type DashboardBusiestLocationItem struct {
	ScopeType       string   `json:"scopeType"`
	ScopeID         string   `json:"scopeId"`
	Name            string   `json:"name"`
	VisiblePath     []string `json:"visiblePath"`
	TotalDevices    int      `json:"totalDevices"`
	OnlineDevices   int      `json:"onlineDevices"`
	DevicesWithData int      `json:"devicesWithData"`
	TotalClients    int      `json:"totalClients"`
	Clients2G       int      `json:"clients2G"`
	Clients5G       int      `json:"clients5G"`
	Clients6G       int      `json:"clients6G"`
}

type DashboardBusiestLocations struct {
	TotalCount int                            `json:"totalCount"`
	Items      []DashboardBusiestLocationItem `json:"items"`
}

type DashboardBusiestLocationPage struct {
	Scope       DashboardScope                 `json:"scope"`
	Items       []DashboardBusiestLocationItem `json:"items"`
	Offset      int                            `json:"offset"`
	Limit       int                            `json:"limit"`
	TotalCount  int                            `json:"totalCount"`
	NextOffset  *int                           `json:"nextOffset,omitempty"`
	DataQuality DashboardDataQuality           `json:"dataQuality"`
}

type DashboardBusiestLocationsQuery struct {
	ScopeType string
	ScopeID   string
	Offset    int
	Limit     int
}

type DashboardDistributionItem struct {
	Name  string `json:"name"`
	Count int    `json:"count"`
}

type DashboardDistribution struct {
	Items         []DashboardDistributionItem `json:"items"`
	OtherCount    int                         `json:"otherCount"`
	UnknownCount  int                         `json:"unknownCount"`
	DistinctCount int                         `json:"distinctCount"`
}

type DashboardCertificateItem struct {
	SerialNumber string `json:"serialNumber"`
	Name         string `json:"name"`
	ScopeType    string `json:"scopeType"`
	ScopeID      string `json:"scopeId"`
	LocationName string `json:"locationName"`
	ExpiresAt    string `json:"expiresAt"`
}

// DashboardCertificates reports OWGW certificate expiry observations without
// inventing a certificate-health threshold. Lists are deliberately bounded;
// counts cover the complete caller-authorized Dashboard scope.
type DashboardCertificates struct {
	KnownExpiryDevices   int                        `json:"knownExpiryDevices"`
	UnknownExpiryDevices int                        `json:"unknownExpiryDevices"`
	ExpiredDevices       int                        `json:"expiredDevices"`
	Expired              []DashboardCertificateItem `json:"expired"`
	NextExpirations      []DashboardCertificateItem `json:"nextExpirations"`
}

type DashboardCertificatePage struct {
	Scope       DashboardScope             `json:"scope"`
	Status      string                     `json:"status"`
	Items       []DashboardCertificateItem `json:"items"`
	Offset      int                        `json:"offset"`
	Limit       int                        `json:"limit"`
	TotalCount  int                        `json:"totalCount"`
	NextOffset  *int                       `json:"nextOffset,omitempty"`
	DataQuality DashboardDataQuality       `json:"dataQuality"`
}

type DashboardCertificateQuery struct {
	ScopeType string
	ScopeID   string
	Status    string
	Offset    int
	Limit     int
}

type DashboardSummaryResponse struct {
	Scope            DashboardScope            `json:"scope"`
	Summary          DashboardSummary          `json:"summary"`
	Clients          DashboardClients          `json:"clients"`
	BusiestLocations DashboardBusiestLocations `json:"busiestLocations"`
	Firmware         DashboardDistribution     `json:"firmware"`
	Models           DashboardDistribution     `json:"models"`
	Certificates     DashboardCertificates     `json:"certificates"`
	Attention        DashboardAttention        `json:"attention"`
	DataQuality      DashboardDataQuality      `json:"dataQuality"`
}

type DashboardSummaryQuery struct {
	ScopeType string
	ScopeID   string
	Issue     string
	Search    string
	PageIndex int
	PageSize  int
}
