package events

import (
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
)

// Supported Kafka topic names produced by OWGW.
const (
	TopicConnection    = "connection"
	TopicState         = "state"
	TopicHealthcheck   = "healthcheck"
	maxEventFutureSkew = 5 * time.Minute
)

// SystemHeader represents the system info wrapper produced by OWGW KafkaManager.
type SystemHeader struct {
	ID   int64  `json:"id"`
	Host string `json:"host"`
}

// KafkaEnvelope represents the envelope wrapping OWGW Kafka events.
type KafkaEnvelope struct {
	System  SystemHeader    `json:"system"`
	Payload json.RawMessage `json:"payload"`
}

// DeviceEvent represents a normalized real-time device event pushed to UI clients.
type DeviceEvent struct {
	Type         string `json:"type"` // "connection", "state", "healthcheck"
	SerialNumber string `json:"serialNumber"`
	Timestamp    int64  `json:"timestamp"`
	// SourceTimestampValid is internal provenance metadata. Timestamp remains
	// populated for clients even when the source timestamp was missing or invalid.
	SourceTimestampValid bool      `json:"-"`
	Connected            *bool     `json:"connected,omitempty"`
	ConnectionIP         string    `json:"connectionIp,omitempty"`
	Firmware             string    `json:"firmware,omitempty"`
	MemoryFree           uint64    `json:"memoryFree,omitempty"`
	MemoryTotal          uint64    `json:"memoryTotal,omitempty"`
	MemoryPct            float64   `json:"memoryPct,omitempty"`
	Load                 []float64 `json:"load,omitempty"`
	Load5m               *float64  `json:"load5m,omitempty"`
	Temperature          *float64  `json:"temperature,omitempty"`
	Associations2G       *int      `json:"associations2G,omitempty"`
	Associations5G       *int      `json:"associations5G,omitempty"`
	Associations6G       *int      `json:"associations6G,omitempty"`
	Sanity               *int      `json:"sanity,omitempty"`
}

func normalizeEventTimestamp(source int64, producedAt, ingestedAt time.Time) (int64, bool) {
	if source > 0 {
		observedAt := time.Unix(source, 0)
		if !observedAt.After(ingestedAt.Add(maxEventFutureSkew)) {
			return source, true
		}
	}
	if !producedAt.IsZero() && producedAt.Unix() > 0 && !producedAt.After(ingestedAt.Add(maxEventFutureSkew)) {
		return producedAt.Unix(), true
	}
	return ingestedAt.Unix(), false
}

type connectionPayload struct {
	SerialNumber  string `json:"serialNumber"`
	Firmware      string `json:"firmware"`
	ConnectionIP  string `json:"connectionIp"`
	Timestamp     int64  `json:"timestamp"`
	Disconnection *struct {
		SerialNumber string `json:"serialNumber"`
		Timestamp    int64  `json:"timestamp"`
	} `json:"disconnection"`
	Ping *struct {
		SerialNumber string `json:"serialNumber"`
		Firmware     string `json:"firmware"`
		ConnectionIP string `json:"connectionIp"`
		Timestamp    int64  `json:"timestamp"`
	} `json:"ping"`
}

type stateRadioPayload struct {
	Band        []string        `json:"band"`
	Phy         string          `json:"phy"`
	Channel     json.RawMessage `json:"channel"`
	Temperature *float64        `json:"temperature"`
}

type stateInterfacePayload struct {
	SSIDs []struct {
		Band  string `json:"band"`
		Phy   string `json:"phy"`
		Radio *struct {
			Ref string `json:"$ref"`
		} `json:"radio"`
		Associations []json.RawMessage `json:"associations"`
	} `json:"ssids"`
}

type statePayload struct {
	Serial string `json:"serial"`
	State  struct {
		Unit struct {
			Memory struct {
				Free  uint64 `json:"free"`
				Total uint64 `json:"total"`
			} `json:"memory"`
			Load        []float64       `json:"load"`
			Temperature json.RawMessage `json:"temperature"`
			LocalTime   int64           `json:"localtime"`
			Uptime      uint64          `json:"uptime"`
		} `json:"unit"`
		Radios     []stateRadioPayload     `json:"radios"`
		Interfaces []stateInterfacePayload `json:"interfaces"`
		Uptime     uint64                  `json:"uptime"`
		Timestamp  int64                   `json:"timestamp"`
	} `json:"state"`
}

type healthcheckPayload struct {
	Serial   string `json:"serial"`
	Sanity   *int   `json:"sanity"`
	Recorded int64  `json:"recorded"`
}

// NormalizeSerial trims and lowercases a MAC/serial number.
func NormalizeSerial(s string) string {
	clean := strings.ToLower(strings.TrimSpace(s))
	clean = strings.ReplaceAll(clean, ":", "")
	clean = strings.ReplaceAll(clean, "-", "")
	return clean
}

// ParseKafkaMessage parses a raw Kafka message into a normalized DeviceEvent.
func ParseKafkaMessage(topic string, key, value []byte) (*DeviceEvent, error) {
	return ParseKafkaMessageAt(topic, key, value, time.Time{})
}

// ParseKafkaMessageAt parses a Kafka message and uses producedAt as the
// trustworthy fallback when an OWGW payload does not carry its own timestamp.
func ParseKafkaMessageAt(topic string, key, value []byte, producedAt time.Time) (*DeviceEvent, error) {
	if len(value) == 0 {
		return nil, fmt.Errorf("empty kafka message payload")
	}

	keySerial := NormalizeSerial(string(key))

	// Extract payload from envelope if wrapped
	payloadBytes := value
	var envelope KafkaEnvelope
	if err := json.Unmarshal(value, &envelope); err == nil && len(envelope.Payload) > 0 {
		payloadBytes = envelope.Payload
	}

	topicLower := strings.ToLower(strings.TrimSpace(topic))

	switch {
	case strings.Contains(topicLower, TopicConnection):
		return parseConnectionEvent(keySerial, payloadBytes, producedAt)
	case strings.Contains(topicLower, TopicState):
		return parseStateEvent(keySerial, payloadBytes, producedAt)
	case strings.Contains(topicLower, TopicHealthcheck):
		return parseHealthcheckEvent(keySerial, payloadBytes, producedAt)
	default:
		return nil, fmt.Errorf("unsupported topic: %s", topic)
	}
}

func parseConnectionEvent(keySerial string, data []byte, producedAt time.Time) (*DeviceEvent, error) {
	var p connectionPayload
	if err := json.Unmarshal(data, &p); err != nil {
		return nil, fmt.Errorf("failed to unmarshal connection payload: %w", err)
	}

	event := &DeviceEvent{Type: "connection"}
	sourceTimestamp := p.Timestamp

	if p.Disconnection != nil {
		dis := false
		event.Connected = &dis
		event.SerialNumber = NormalizeSerial(p.Disconnection.SerialNumber)
		sourceTimestamp = p.Disconnection.Timestamp
	} else if p.Ping != nil {
		conn := true
		event.Connected = &conn
		event.SerialNumber = NormalizeSerial(p.Ping.SerialNumber)
		event.ConnectionIP = p.Ping.ConnectionIP
		event.Firmware = p.Ping.Firmware
		sourceTimestamp = p.Ping.Timestamp
	} else {
		conn := true
		event.Connected = &conn
		event.SerialNumber = NormalizeSerial(p.SerialNumber)
		event.ConnectionIP = p.ConnectionIP
		event.Firmware = p.Firmware
	}
	event.Timestamp, event.SourceTimestampValid = normalizeEventTimestamp(sourceTimestamp, producedAt, time.Now())

	if event.SerialNumber == "" {
		event.SerialNumber = keySerial
	}

	if event.SerialNumber == "" {
		return nil, fmt.Errorf("missing serialNumber in connection event")
	}

	return event, nil
}

func normalizeStateTemperature(v float64) (float64, bool) {
	if math.IsNaN(v) || math.IsInf(v, 0) || v <= 0 {
		return 0, false
	}
	if v > 1000 {
		v = v / 1000.0
	}
	return v, true
}

func extractStateTemperature(unitTempRaw json.RawMessage, radios []stateRadioPayload) *float64 {
	trimmed := strings.TrimSpace(string(unitTempRaw))
	if trimmed != "" && trimmed != "null" {
		var temps []float64
		if err := json.Unmarshal(unitTempRaw, &temps); err == nil {
			for _, candidate := range temps {
				if norm, ok := normalizeStateTemperature(candidate); ok {
					return &norm
				}
			}
		} else {
			var single float64
			if err := json.Unmarshal(unitTempRaw, &single); err == nil {
				if norm, ok := normalizeStateTemperature(single); ok {
					return &norm
				}
			}
		}
	}

	var maxRadioTemp float64
	found := false
	for _, radio := range radios {
		if radio.Temperature == nil {
			continue
		}
		if norm, ok := normalizeStateTemperature(*radio.Temperature); ok {
			if !found || norm > maxRadioTemp {
				maxRadioTemp = norm
				found = true
			}
		}
	}
	if found {
		return &maxRadioTemp
	}
	return nil
}

func extractStateLoad5m(load []float64) *float64 {
	var candidate float64
	switch {
	case len(load) > 1:
		candidate = load[1]
	case len(load) == 1:
		candidate = load[0]
	default:
		return nil
	}
	if math.IsNaN(candidate) || math.IsInf(candidate, 0) || candidate < 0 {
		return nil
	}
	return &candidate
}

func normalizeBandLabel(raw string) string {
	switch strings.ToUpper(strings.TrimSpace(raw)) {
	case "2G", "2.4G", "2.4GHZ":
		return "2G"
	case "5G", "5GHZ":
		return "5G"
	case "6G", "6GHZ":
		return "6G"
	default:
		return ""
	}
}

func inferRadioBand(radio stateRadioPayload) string {
	for _, b := range radio.Band {
		if band := normalizeBandLabel(b); band != "" {
			return band
		}
	}
	trimmed := strings.TrimSpace(string(radio.Channel))
	if trimmed == "" || trimmed == "null" {
		return ""
	}
	var ch int
	if err := json.Unmarshal(radio.Channel, &ch); err != nil {
		var chArr []int
		if err := json.Unmarshal(radio.Channel, &chArr); err == nil && len(chArr) > 0 {
			ch = chArr[0]
		}
	}
	if ch > 0 && ch <= 16 {
		return "2G"
	}
	if ch > 16 {
		return "5G"
	}
	return ""
}

func extractStateAssociations(radios []stateRadioPayload, ifaces []stateInterfacePayload) (*int, *int, *int) {
	if len(ifaces) == 0 {
		return nil, nil, nil
	}
	byIndex := make(map[int]string, len(radios))
	byPhy := make(map[string]string, len(radios))
	for idx, radio := range radios {
		band := inferRadioBand(radio)
		if band == "" {
			continue
		}
		byIndex[idx] = band
		if phy := strings.TrimSpace(radio.Phy); phy != "" {
			byPhy[phy] = band
		}
	}

	var c2, c5, c6 int
	hasMeasurements := false
	for _, iface := range ifaces {
		for _, ssid := range iface.SSIDs {
			// A missing or null array makes the snapshot incomplete. Only
			// explicit arrays can replace the cached per-band totals.
			if ssid.Associations == nil {
				return nil, nil, nil
			}
			hasMeasurements = true
			count := len(ssid.Associations)
			if count == 0 {
				continue
			}
			band := normalizeBandLabel(ssid.Band)
			if band == "" && ssid.Radio != nil && strings.HasPrefix(ssid.Radio.Ref, "#/radios/") {
				idxStr := strings.TrimPrefix(ssid.Radio.Ref, "#/radios/")
				if idx, err := strconv.Atoi(idxStr); err == nil {
					band = byIndex[idx]
				}
			}
			if band == "" && ssid.Phy != "" {
				band = byPhy[strings.TrimSpace(ssid.Phy)]
			}
			switch band {
			case "5G":
				c5 += count
			case "6G":
				c6 += count
			default:
				c2 += count
			}
		}
	}
	if !hasMeasurements {
		return nil, nil, nil
	}
	return &c2, &c5, &c6
}

func parseStateEvent(keySerial string, data []byte, producedAt time.Time) (*DeviceEvent, error) {
	var p statePayload
	if err := json.Unmarshal(data, &p); err != nil {
		return nil, fmt.Errorf("failed to unmarshal state payload: %w", err)
	}

	serial := NormalizeSerial(p.Serial)
	if serial == "" {
		serial = keySerial
	}
	if serial == "" {
		return nil, fmt.Errorf("missing serialNumber in state event")
	}

	assoc2, assoc5, assoc6 := extractStateAssociations(p.State.Radios, p.State.Interfaces)
	event := &DeviceEvent{
		Type:           "state",
		SerialNumber:   serial,
		MemoryFree:     p.State.Unit.Memory.Free,
		MemoryTotal:    p.State.Unit.Memory.Total,
		Load:           p.State.Unit.Load,
		Load5m:         extractStateLoad5m(p.State.Unit.Load),
		Temperature:    extractStateTemperature(p.State.Unit.Temperature, p.State.Radios),
		Associations2G: assoc2,
		Associations5G: assoc5,
		Associations6G: assoc6,
	}
	sourceTS := p.State.Timestamp
	if sourceTS <= 0 {
		sourceTS = p.State.Unit.LocalTime
	}
	event.Timestamp, event.SourceTimestampValid = normalizeEventTimestamp(sourceTS, producedAt, time.Now())

	if event.MemoryTotal > 0 && event.MemoryTotal >= event.MemoryFree {
		used := event.MemoryTotal - event.MemoryFree
		event.MemoryPct = (float64(used) / float64(event.MemoryTotal)) * 100.0
	}

	return event, nil
}

func parseHealthcheckEvent(keySerial string, data []byte, producedAt time.Time) (*DeviceEvent, error) {
	var p healthcheckPayload
	if err := json.Unmarshal(data, &p); err != nil {
		return nil, fmt.Errorf("failed to unmarshal healthcheck payload: %w", err)
	}

	serial := NormalizeSerial(p.Serial)
	if serial == "" {
		serial = keySerial
	}
	if serial == "" {
		return nil, fmt.Errorf("missing serialNumber in healthcheck event")
	}

	event := &DeviceEvent{
		Type:         "healthcheck",
		SerialNumber: serial,
		Sanity:       p.Sanity,
	}
	event.Timestamp, event.SourceTimestampValid = normalizeEventTimestamp(p.Recorded, producedAt, time.Now())

	return event, nil
}
