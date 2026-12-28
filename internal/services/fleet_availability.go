package services

import (
	"context"
	"net/http"

	"github.com/routerarchitects/mango-mdu-service/internal/models"
)

// GetFleetAvailability filters the caller's complete inventory using the shared gateway status cache.
func (s *propertyService) GetFleetAvailability(ctx context.Context, token, reqID, corrID, availability string, unassignedOnly bool) ([]string, map[string]models.GatewayDeviceStatus, error) {
	ctx, cancel := context.WithTimeout(ctx, propertyAggregationTimeout)
	defer cancel()
	projection, err := s.getFreshAuthorizationProjection(ctx, token, reqID, corrID)
	if err != nil {
		return nil, nil, err
	}

	serials := make([]string, 0, len(projection.fleet))
	for _, ref := range projection.fleet {
		if !unassignedOnly || ref.unassigned {
			serials = append(serials, ref.serial)
		}
	}

	statuses, statusErrors, _, _, err := s.getSharedStatusesWithAuthorization(ctx, serials, token, reqID, corrID, true)
	if err != nil {
		s.invalidateProjection(token)
		return nil, nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	for _, statusError := range statusErrors {
		if statusError.Code != "STATUS_RESPONSE_INCOMPLETE" {
			return nil, nil, models.NewApiError(http.StatusServiceUnavailable, "Service Unavailable", "Could not load fleet availability from the gateway")
		}
	}

	matches := make([]string, 0, len(serials))
	for _, serial := range serials {
		if mapAvailability(serial, statuses) == availability {
			matches = append(matches, serial)
		}
	}
	return matches, statuses, nil
}
