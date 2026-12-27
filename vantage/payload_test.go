package vantage

import (
	"bytes"
	"encoding/json"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"

	"codeberg.org/pawal/gonemaster/engine"
)

const (
	examplePayload     = "../docs/vantage/example-payload.json"
	undelegatedPayload = "testdata/undelegated-payload.json"
	noProfilePayload   = "testdata/no-profile-payload.json"
	threeTestsPayload  = "testdata/three-tests-payload.json"
)

func readFile(t *testing.T, path string) []byte {
	t.Helper()
	text, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return text
}

// parseFile parses the payload in path.
func parseFile(t *testing.T, path string) Payload {
	t.Helper()
	payload, err := ParsePayload(readFile(t, path))
	if err != nil {
		t.Fatal(err)
	}
	return payload
}

// decodeObject decodes text into a generic object.
func decodeObject(t *testing.T, text []byte) map[string]any {
	t.Helper()
	var object map[string]any
	if err := json.Unmarshal(text, &object); err != nil {
		t.Fatal(err)
	}
	return object
}

// requireRoundTrip decodes text into v without unknown fields and requires the same object back.
func requireRoundTrip(t *testing.T, text []byte, v any) {
	t.Helper()
	decoder := json.NewDecoder(bytes.NewReader(text))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(v); err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := decodeObject(t, encoded), decodeObject(t, text); !reflect.DeepEqual(got, want) {
		t.Fatalf("encoded = %v, want %v", got, want)
	}
}

func TestPayloadRoundTrip(t *testing.T) {
	for _, path := range []string{examplePayload, undelegatedPayload, noProfilePayload, threeTestsPayload} {
		t.Run(path, func(t *testing.T) {
			requireRoundTrip(t, readFile(t, path), &Payload{})
		})
	}
}

func TestExamplePayloadProfileIsComplete(t *testing.T) {
	payload := parseFile(t, examplePayload)
	effective, err := engine.EffectiveProfile(engine.RunRequest{
		Domain:         payload.Domain,
		ProfileData:    string(payload.Profile),
		SkipIPv6Detect: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	text, err := effective.ToJSON()
	if err != nil {
		t.Fatal(err)
	}
	if got, want := decodeObject(t, []byte(text)), decodeObject(t, payload.Profile); !reflect.DeepEqual(got, want) {
		t.Fatalf("effective profile = %v, want %v", got, want)
	}
}

func TestParsePayload(t *testing.T) {
	tests := []struct {
		name    string
		field   string
		value   any
		wantErr string
	}{
		{name: "unknown field", field: "future", value: true},
		{name: "unknown want value", field: "want", value: []string{"future"}},
		{name: "stored level below INFO", field: "stored_level", value: "DEBUG"},
		{name: "protocol", field: "protocol", value: 2, wantErr: "payload: protocol 2 is not supported, expected 1"},
		{name: "empty assignment", field: "assignment", value: "", wantErr: "payload: assignment is required"},
		{name: "blank domain", field: "domain", value: " ", wantErr: "payload: domain is required"},
		{name: "unknown stored level", field: "stored_level", value: "LOUD", wantErr: `payload: stored_level "LOUD" is not a level`},
		{name: "stored level above INFO", field: "stored_level", value: "NOTICE", wantErr: "payload: stored_level NOTICE is above INFO"},
		{name: "zero timeout", field: "timeout_seconds", value: 0, wantErr: "payload: timeout_seconds must be above zero"},
		{name: "negative timeout", field: "timeout_seconds", value: -1, wantErr: "payload: timeout_seconds must be above zero"},
		{name: "timeout too long", field: "timeout_seconds", value: int64(9223372037), wantErr: "payload: timeout_seconds 9223372037 is above 9223372036"},
		{
			name:    "nameserver without a name",
			field:   "nameservers",
			value:   []Nameserver{{IP: "192.0.2.53"}},
			wantErr: "payload: undelegated nameserver[0]: name is required",
		},
		{
			name:    "nameserver address",
			field:   "nameservers",
			value:   []Nameserver{{NS: "ns1.example.net"}, {NS: "ns2.example.net", IP: "192.0.2"}},
			wantErr: `payload: undelegated nameserver[1]: invalid IP "192.0.2"`,
		},
		{
			name:    "DS key tag",
			field:   "ds_info",
			value:   []DS{{KeyTag: 65536, Algorithm: 13, DigType: 2, Digest: strings.Repeat("AB", 32)}},
			wantErr: "payload: undelegated DS[0]: keytag must be between 0 and 65535",
		},
		{
			name:    "DS digest",
			field:   "ds_info",
			value:   []DS{{KeyTag: 1, Algorithm: 13, DigType: 2, Digest: "xyz"}},
			wantErr: "payload: undelegated DS[0]: digest must be hexadecimal",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			object := decodeObject(t, readFile(t, undelegatedPayload))
			object[tt.field] = tt.value
			text, err := json.Marshal(object)
			if err != nil {
				t.Fatal(err)
			}
			payload, err := ParsePayload(text)
			if tt.wantErr != "" {
				if err == nil || err.Error() != tt.wantErr {
					t.Fatalf("error = %v, want %s", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if payload.Assignment != "u7Kd2LmQ9sYb" {
				t.Fatalf("assignment = %q, want u7Kd2LmQ9sYb", payload.Assignment)
			}
		})
	}
}

func TestParsePayloadNoProfile(t *testing.T) {
	payload := parseFile(t, noProfilePayload)
	if len(payload.Profile) != 0 {
		t.Fatalf("profile = %s, want none", payload.Profile)
	}
}

func TestParsePayloadNotJSON(t *testing.T) {
	for _, text := range []string{"", "domain: example.com", `{"protocol": 1`, "[]"} {
		t.Run(text, func(t *testing.T) {
			if _, err := ParsePayload([]byte(text)); err == nil {
				t.Fatal("error = nil, want a decoding error")
			}
		})
	}
}

func TestParsePayloadProtocolBeforeFieldTypes(t *testing.T) {
	tests := []struct {
		name    string
		text    string
		wantErr string
	}{
		{name: "protocol first", text: `{"protocol": 2, "tests": "all"}`, wantErr: "payload: protocol 2 is not supported, expected 1"},
		{name: "protocol last", text: `{"tests": "all", "protocol": 2}`, wantErr: "payload: protocol 2 is not supported, expected 1"},
		{name: "supported protocol", text: `{"protocol": 1, "tests": "all"}`, wantErr: "Payload.tests"},
		{name: "no protocol", text: `{"tests": "all"}`, wantErr: "Payload.tests"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := ParsePayload([]byte(tt.text))
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("error = %v, want %s", err, tt.wantErr)
			}
		})
	}
}

func TestPayloadUndelegated(t *testing.T) {
	payload := parseFile(t, undelegatedPayload)
	nameservers, ds, err := payload.undelegated()
	if err != nil {
		t.Fatal(err)
	}
	wantNameservers := []engine.UndelegatedNameserver{{Name: "ns1.example.net", IP: "192.0.2.53"}, {Name: "ns2.example.net"}}
	if !slices.Equal(nameservers, wantNameservers) {
		t.Errorf("nameservers = %v, want %v", nameservers, wantNameservers)
	}
	wantDS := []engine.UndelegatedDSInfo{{KeyTag: 12345, Algorithm: 13, DigestType: 2, Digest: strings.Repeat("0123456789ABCDEF", 4)}}
	if !slices.Equal(ds, wantDS) {
		t.Errorf("ds = %v, want %v", ds, wantDS)
	}
}
