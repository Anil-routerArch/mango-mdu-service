package events

import (
	"encoding/json"
	"fmt"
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

type statePayload struct {
	Serial string `json:"serial"`
	State  struct {
		Unit struct {
			Memory struct {
				Free  uint64 `json:"free"`
				Total uint64 `json:"total"`
			} `json:"memory"`
			Load []float64 `json:"load"`
		} `json:"unit"`
		Uptime    uint64 `json:"uptime"`
		Timestamp int64  `json:"timestamp"`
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

	event := &DeviceEvent{
		Type:         "state",
		SerialNumber: serial,
		MemoryFree:   p.State.Unit.Memory.Free,
		MemoryTotal:  p.State.Unit.Memory.Total,
		Load:         p.State.Unit.Load,
	}
	event.Timestamp, event.SourceTimestampValid = normalizeEventTimestamp(p.State.Timestamp, producedAt, time.Now())

	if event.MemoryTotal > 0 {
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
