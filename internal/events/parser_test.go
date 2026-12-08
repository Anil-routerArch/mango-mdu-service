package events_test

import (
	"testing"
	"time"

	"github.com/routerarchitects/mango-mdu-service/internal/events"
)

func TestParseConnectionEvent_Connect(t *testing.T) {
	raw := `{
		"system": {"id": 1, "host": "owgw.example.com"},
		"payload": {
			"serialNumber": "24:F5:A2:01:B1:A0",
			"uuid": 1001,
			"firmware": "OpenWrt 21.02-SNAPSHOT",
			"connectionIp": "192.168.1.100",
			"timestamp": 1729850000
		}
	}`

	event, err := events.ParseKafkaMessage("connection", []byte("24f5a201b1a0"), []byte(raw))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if event.Type != "connection" {
		t.Errorf("expected type 'connection', got %q", event.Type)
	}
	if event.SerialNumber != "24f5a201b1a0" {
		t.Errorf("expected normalized serial '24f5a201b1a0', got %q", event.SerialNumber)
	}
	if event.Connected == nil || !*event.Connected {
		t.Errorf("expected connected=true")
	}
	if event.Firmware != "OpenWrt 21.02-SNAPSHOT" {
		t.Errorf("expected firmware 'OpenWrt 21.02-SNAPSHOT', got %q", event.Firmware)
	}
	if event.ConnectionIP != "192.168.1.100" {
		t.Errorf("expected connectionIp '192.168.1.100', got %q", event.ConnectionIP)
	}
	if event.Timestamp != 1729850000 {
		t.Errorf("expected timestamp 1729850000, got %d", event.Timestamp)
	}
	if !event.SourceTimestampValid {
		t.Error("expected source timestamp to be marked valid")
	}
}

func TestParseConnectionEvent_Disconnect(t *testing.T) {
	raw := `{
		"system": {"id": 1, "host": "owgw.example.com"},
		"payload": {
			"disconnection": {
				"serialNumber": "24-F5-A2-01-B1-A0",
				"timestamp": 1729851000,
				"uuid": 1001
			}
		}
	}`

	event, err := events.ParseKafkaMessage("connection", []byte("24f5a201b1a0"), []byte(raw))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if event.Type != "connection" {
		t.Errorf("expected type 'connection', got %q", event.Type)
	}
	if event.SerialNumber != "24f5a201b1a0" {
		t.Errorf("expected normalized serial '24f5a201b1a0', got %q", event.SerialNumber)
	}
	if event.Connected == nil || *event.Connected {
		t.Errorf("expected connected=false")
	}
	if event.Timestamp != 1729851000 {
		t.Errorf("expected timestamp 1729851000, got %d", event.Timestamp)
	}
}

func TestParseConnectionEvent_PingProvidesOrderedConnectivityEvidence(t *testing.T) {
	raw := `{
		"system": {"id": 1, "host": "owgw.example.com"},
		"payload": {
			"ping": {
				"serialNumber": "24:F5:A2:01:B1:A0",
				"firmware": "OpenWrt 21.02-SNAPSHOT",
				"connectionIp": "192.168.1.100",
				"timestamp": 1729852000
			}
		}
	}`

	event, err := events.ParseKafkaMessage("connection", []byte("24f5a201b1a0"), []byte(raw))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if event.Connected == nil || !*event.Connected {
		t.Fatal("expected ping to provide connected=true evidence")
	}
	if event.SerialNumber != "24f5a201b1a0" || event.ConnectionIP != "192.168.1.100" {
		t.Fatalf("unexpected normalized ping event: %+v", event)
	}
	if event.Timestamp != 1729852000 || !event.SourceTimestampValid {
		t.Fatalf("ping timestamp was not preserved as trusted evidence: %+v", event)
	}
}

func TestParseStateEvent_Success(t *testing.T) {
	raw := `{
		"system": {"id": 1, "host": "owgw.example.com"},
		"payload": {
			"serial": "24f5a201b1a0",
			"state": {
				"unit": {
					"memory": {
						"free": 64000000,
						"total": 256000000
					},
					"load": [0.25, 0.15, 0.05]
				},
				"uptime": 86400,
				"timestamp": 1729850500
			}
		}
	}`

	event, err := events.ParseKafkaMessage("state", []byte("24f5a201b1a0"), []byte(raw))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if event.Type != "state" {
		t.Errorf("expected type 'state', got %q", event.Type)
	}
	if event.SerialNumber != "24f5a201b1a0" {
		t.Errorf("expected serial '24f5a201b1a0', got %q", event.SerialNumber)
	}
	if event.MemoryFree != 64000000 || event.MemoryTotal != 256000000 {
		t.Errorf("unexpected memory: free=%d, total=%d", event.MemoryFree, event.MemoryTotal)
	}
	// Used = 192000000 / 256000000 = 75%
	if event.MemoryPct != 75.0 {
		t.Errorf("expected memory pct 75.0, got %f", event.MemoryPct)
	}
	if len(event.Load) != 3 || event.Load[0] != 0.25 {
		t.Errorf("unexpected load: %v", event.Load)
	}
	if event.Load5m == nil || *event.Load5m != 0.15 {
		t.Errorf("expected 5m load 0.15, got %v", event.Load5m)
	}
}

func TestParseStateEvent_ExtractsRadioTemperatureLocalTimeAndBandAssociations(t *testing.T) {
	raw := `{
		"system": {"id": 1, "host": "owgw.example.com"},
		"payload": {
			"serial": "60cf84f22290",
			"state": {
				"interfaces": [{
					"ssids": [
						{"band": "2G", "associations": [{"station": "11:22:33:44:55:66"}]},
						{"radio": {"$ref": "#/radios/1"}, "associations": [{"station": "aa:bb:cc:dd:ee:01"}, {"station": "aa:bb:cc:dd:ee:02"}]}
					]
				}],
				"radios": [
					{"band": ["2G"], "temperature": 61},
					{"band": ["5G"], "temperature": 63}
				],
				"unit": {
					"load": [0.35, 0.34, 0.40],
					"localtime": 1729850900,
					"memory": {"free": 100000, "total": 200000}
				}
			}
		}
	}`

	event, err := events.ParseKafkaMessage("state", []byte("60cf84f22290"), []byte(raw))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !event.SourceTimestampValid || event.Timestamp != 1729850900 {
		t.Fatalf("expected unit.localtime timestamp 1729850900, got %d (valid=%v)", event.Timestamp, event.SourceTimestampValid)
	}
	if event.Temperature == nil || *event.Temperature != 63.0 {
		t.Fatalf("expected max radio fallback temp 63.0, got %v", event.Temperature)
	}
	if event.Load5m == nil || *event.Load5m != 0.34 {
		t.Fatalf("expected 5m load 0.34, got %v", event.Load5m)
	}
	if event.Associations2G == nil || *event.Associations2G != 1 || event.Associations5G == nil || *event.Associations5G != 2 || event.Associations6G == nil || *event.Associations6G != 0 {
		t.Fatalf("unexpected band associations: 2G=%v 5G=%v 6G=%v", event.Associations2G, event.Associations5G, event.Associations6G)
	}
}

func TestParseStateEvent_AssociationMeasurementPresence(t *testing.T) {
	for _, tc := range []struct {
		name  string
		state string
		want  *[3]int
	}{
		{name: "no interfaces", state: `{}`},
		{name: "no SSIDs", state: `{"interfaces":[{"ssids":[]}]}`},
		{name: "missing array", state: `{"interfaces":[{"ssids":[{"band":"5G"}]}]}`},
		{name: "null array", state: `{"interfaces":[{"ssids":[{"band":"5G","associations":null}]}]}`},
		{name: "incomplete report", state: `{"interfaces":[{"ssids":[{"band":"5G","associations":[{}]},{"band":"5G"}]}]}`},
		{name: "explicit zero clients", state: `{"interfaces":[{"ssids":[{"band":"5G","associations":[]}]}]}`, want: &[3]int{0, 0, 0}},
		{name: "legacy radio channel mapping", state: `{"radios":[{"phy":"phy1","channel":[36]}],"interfaces":[{"ssids":[{"phy":"phy1","associations":[{}]}]}]}`, want: &[3]int{0, 1, 0}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := `{"payload":{"serial":"60cf84f22290","state":` + tc.state + `}}`
			event, err := events.ParseKafkaMessage("state", []byte("60cf84f22290"), []byte(raw))
			if err != nil {
				t.Fatal(err)
			}
			counts := [3]*int{event.Associations2G, event.Associations5G, event.Associations6G}
			for i, count := range counts {
				if tc.want == nil {
					if count != nil {
						t.Fatalf("unexpected association measurement for band index %d: %d", i, *count)
					}
				} else if count == nil || *count != tc.want[i] {
					t.Fatalf("expected %d associations for band index %d, got %v", tc.want[i], i, count)
				}
			}
		})
	}
}

func TestParseStateEvent_PrefersUnitTemperatureAndNormalizesMillidegrees(t *testing.T) {
	raw := `{
		"payload": {
			"serial": "60cf84f22290",
			"state": {
				"radios": [{"band": ["2G"], "temperature": 55}],
				"unit": {
					"temperature": [68500, 62000],
					"localtime": 1729850950
				}
			}
		}
	}`

	event, err := events.ParseKafkaMessage("state", []byte("60cf84f22290"), []byte(raw))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if event.Temperature == nil || *event.Temperature != 68.5 {
		t.Fatalf("expected unit temperature 68.5, got %v", event.Temperature)
	}
}

func TestParseHealthcheckEvent_Success(t *testing.T) {
	raw := `{
		"system": {"id": 1, "host": "owgw.example.com"},
		"payload": {
			"serial": "24f5a201b1a0",
			"sanity": 95,
			"recorded": 1729850800
		}
	}`

	event, err := events.ParseKafkaMessage("healthcheck", []byte("24f5a201b1a0"), []byte(raw))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if event.Type != "healthcheck" {
		t.Errorf("expected type 'healthcheck', got %q", event.Type)
	}
	if event.SerialNumber != "24f5a201b1a0" {
		t.Errorf("expected serial '24f5a201b1a0', got %q", event.SerialNumber)
	}
	if event.Sanity == nil || *event.Sanity != 95 {
		t.Errorf("expected sanity 95, got %v", event.Sanity)
	}
	if event.Timestamp != 1729850800 {
		t.Errorf("expected timestamp 1729850800, got %d", event.Timestamp)
	}
}

func TestParseKafkaMessage_SerialFallbackFromKey(t *testing.T) {
	before := time.Now().Unix()
	raw := `{
		"payload": {
			"state": {
				"unit": {
					"memory": {"free": 100, "total": 200}
				}
			}
		}
	}`

	event, err := events.ParseKafkaMessage("state", []byte("aa:bb:cc:dd:ee:ff"), []byte(raw))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if event.SerialNumber != "aabbccddeeff" {
		t.Errorf("expected serial to fallback to key 'aabbccddeeff', got %q", event.SerialNumber)
	}
	if event.SourceTimestampValid {
		t.Error("missing source timestamp must be marked untrusted")
	}
	if event.Timestamp < before || event.Timestamp > time.Now().Unix() {
		t.Fatalf("missing timestamp did not use ingestion time: %d", event.Timestamp)
	}
}

func TestParseKafkaMessage_FutureTimestampFallsBackToIngestionTime(t *testing.T) {
	before := time.Now().Unix()
	raw := `{
		"payload": {
			"serial": "24f5a201b1a0",
			"sanity": 95,
			"recorded": 9999999999
		}
	}`

	event, err := events.ParseKafkaMessage("healthcheck", []byte("24f5a201b1a0"), []byte(raw))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if event.SourceTimestampValid {
		t.Error("unreasonable future timestamp must be marked untrusted")
	}
	if event.Timestamp < before || event.Timestamp > time.Now().Unix() {
		t.Fatalf("invalid future timestamp did not use ingestion time: %d", event.Timestamp)
	}
}

func TestParseKafkaMessage_UsesKafkaProducerTimestampWhenPayloadTimestampMissing(t *testing.T) {
	producedAt := time.Now().Add(-time.Minute).Truncate(time.Second)
	raw := `{
		"payload": {
			"serial": "24f5a201b1a0",
			"sanity": 95
		}
	}`

	event, err := events.ParseKafkaMessageAt("healthcheck", []byte("24f5a201b1a0"), []byte(raw), producedAt)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if event.Timestamp != producedAt.Unix() || !event.SourceTimestampValid {
		t.Fatalf("Kafka producer timestamp was not used as trusted fallback: %+v", event)
	}
}

func TestParseKafkaMessage_InvalidInputs(t *testing.T) {
	// Empty payload
	_, err := events.ParseKafkaMessage("connection", []byte("key"), nil)
	if err == nil {
		t.Errorf("expected error for empty payload")
	}

	// Unsupported topic
	_, err = events.ParseKafkaMessage("unsupported_topic", []byte("key"), []byte(`{"data":1}`))
	if err == nil {
		t.Errorf("expected error for unsupported topic")
	}

	// Malformed JSON
	_, err = events.ParseKafkaMessage("connection", []byte("key"), []byte(`{invalid-json`))
	if err == nil {
		t.Errorf("expected error for malformed json")
	}
}
