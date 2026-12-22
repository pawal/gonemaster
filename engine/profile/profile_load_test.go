package profile

import (
	"encoding/json"
	"slices"
	"testing"
)

func TestNewProfileStartsUnset(t *testing.T) {
	p := New()
	if value, err := p.Get("net.ipv4"); err != nil || value != nil {
		t.Fatalf("expected net.ipv4 unset, got %#v (err=%v)", value, err)
	}
	if value, err := p.Get("resolver.defaults.retry"); err != nil || value != nil {
		t.Fatalf("expected resolver.defaults.retry unset, got %#v (err=%v)", value, err)
	}
	if value, err := p.Get("test_levels"); err != nil || value != nil {
		t.Fatalf("expected test_levels unset, got %#v (err=%v)", value, err)
	}
}

func TestFromJSONParsesValues(t *testing.T) {
	const profileJSON = `{
		"resolver": {
			"defaults": {
				"unordered": true,
				"retry": 123,
				"retrans": 234,
				"positive_cache_ttl": 30,
				"negative_cache_ttl": 45
			},
			"source4": "192.0.2.53",
			"source6": "2001:db8::42"
		},
		"net": {
			"ipv4": true,
			"ipv6": false
		},
		"no_network": true,
		"asn_db": {
			"style": "RIPE",
			"sources": {
				"ripe": ["asn1.example.com"]
			}
		},
		"logfilter": {
			"Zone": {
				"TAG": [
					{"when": {"bananas": 0}, "set": "WARNING"}
				]
			}
		},
		"test_levels": {
			"Zone": {"TAG": "INFO"}
		},
		"test_cases": ["Zone01"],
		"cache": {"redis": {"server": "127.0.0.1:6379", "expire": 3600}}
	}`

	p, err := FromJSON(profileJSON)
	if err != nil {
		t.Fatalf("from json: %v", err)
	}

	value, err := p.Get("resolver.defaults.unordered")
	if err != nil || value != true {
		t.Fatalf("expected unordered true, got %#v (err=%v)", value, err)
	}
	value, err = p.Get("resolver.defaults.retry")
	if err != nil || value != 123 {
		t.Fatalf("expected retry 123, got %#v (err=%v)", value, err)
	}
	value, err = p.Get("resolver.source4")
	if err != nil || value != "192.0.2.53" {
		t.Fatalf("expected source4, got %#v (err=%v)", value, err)
	}
	value, err = p.Get("resolver.defaults.positive_cache_ttl")
	if err != nil || value != 30 {
		t.Fatalf("expected positive_cache_ttl 30, got %#v (err=%v)", value, err)
	}
	value, err = p.Get("resolver.defaults.negative_cache_ttl")
	if err != nil || value != 45 {
		t.Fatalf("expected negative_cache_ttl 45, got %#v (err=%v)", value, err)
	}
	value, err = p.Get("asn_db.style")
	if err != nil || value != "ripe" {
		t.Fatalf("expected asn_db.style normalized to ripe, got %#v (err=%v)", value, err)
	}

	if p.LogFilter["Zone"]["TAG"][0].Set != "WARNING" {
		t.Fatalf("expected logfilter rule")
	}
	if p.TestLevels["Zone"]["TAG"] != "INFO" {
		t.Fatalf("expected test_levels rule")
	}
	if len(p.TestCases) != 1 {
		t.Fatalf("expected test_cases entry")
	}

	copyValue, err := p.Get("logfilter")
	if err != nil {
		t.Fatalf("get logfilter: %v", err)
	}
	logFilter := copyValue.(map[string]map[string][]LogFilterRule)
	logFilter["Zone"]["TAG"][0].Set = "ERROR"
	if p.LogFilter["Zone"]["TAG"][0].Set != "WARNING" {
		t.Fatalf("expected logfilter deep copy")
	}
}

func TestFromJSONRejectsUnknown(t *testing.T) {
	if _, err := FromJSON(`{"net":1}`); err == nil {
		t.Fatalf("expected error for unknown property")
	}
}

func TestFromJSONLenientDropsUnknown(t *testing.T) {
	const text = `{"net":{"ipv4":true,"future":1},"later":{"a":true},"resolver":{"defaults":{"debug":true}}}`
	p, dropped, err := FromJSONLenient(text)
	if err != nil {
		t.Fatalf("from json lenient: %v", err)
	}
	if want := []string{"later.a", "net.future"}; !slices.Equal(dropped, want) {
		t.Fatalf("dropped = %v, want %v", dropped, want)
	}
	if !p.Net.IPv4 {
		t.Fatal("net.ipv4 = false, want true")
	}
	if _, err := FromJSON(text); err == nil || err.Error() != `unknown property "later.a"` {
		t.Fatalf("FromJSON error = %v, want unknown property \"later.a\"", err)
	}
}

func TestFromJSONIgnoresRemovedResolverDefaults(t *testing.T) {
	const profileJSON = `{"resolver":{"defaults":{"igntc":true,"recurse":true,"usevc":true,"retry":4}}}`

	p, err := FromJSON(profileJSON)
	if err != nil {
		t.Fatalf("from json: %v", err)
	}
	for _, key := range []string{"resolver.defaults.igntc", "resolver.defaults.recurse", "resolver.defaults.usevc"} {
		if _, err := p.Get(key); err == nil {
			t.Fatalf("expected %q to be unknown after removal", key)
		}
	}
	value, err := p.Get("resolver.defaults.retry")
	if err != nil || value != 4 {
		t.Fatalf("expected retry 4 alongside removed keys, got %#v (err=%v)", value, err)
	}
}

// TestFromJSONIgnoresRemovedDebug checks that a stored profile carrying the removed debug key still loads.
func TestFromJSONIgnoresRemovedDebug(t *testing.T) {
	p, err := FromJSON(`{"resolver":{"defaults":{"debug":true,"retry":4}}}`)
	if err != nil {
		t.Fatalf("from json: %v", err)
	}
	if _, err := p.Get("resolver.defaults.debug"); err == nil {
		t.Fatal("expected resolver.defaults.debug to be unknown after removal")
	}
	value, err := p.Get("resolver.defaults.retry")
	if err != nil || value != 4 {
		t.Fatalf("expected retry 4 alongside the removed key, got %#v (err=%v)", value, err)
	}
	out, err := p.ToJSON()
	if err != nil {
		t.Fatalf("to json: %v", err)
	}
	var data map[string]any
	if err := json.Unmarshal([]byte(out), &data); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	defaults := data["resolver"].(map[string]any)["defaults"].(map[string]any)
	if _, ok := defaults["debug"]; ok {
		t.Fatalf("expected no debug key in serialized defaults, got %v", defaults)
	}
}

func TestFromJSONRejectsInvalidTypes(t *testing.T) {
	if _, err := FromJSON(`{"net":{"ipv4":1}}`); err == nil {
		t.Fatalf("expected error for invalid ipv4 type")
	}
}

func TestSetTruthiness(t *testing.T) {
	p := New()
	if err := p.Set("no_network", "0"); err != nil {
		t.Fatalf("set no_network: %v", err)
	}
	value, err := p.Get("no_network")
	if err != nil || value != false {
		t.Fatalf("expected false for \"0\", got %#v (err=%v)", value, err)
	}

	if err := p.Set("no_network", "0\n"); err != nil {
		t.Fatalf("set no_network: %v", err)
	}
	value, err = p.Get("no_network")
	if err != nil || value != true {
		t.Fatalf("expected true for \"0\\n\", got %#v (err=%v)", value, err)
	}
}

func TestMergeProfile(t *testing.T) {
	p1, err := FromJSON(`{"net":{"ipv4":true},"resolver":{"defaults":{"retry":5}}}`)
	if err != nil {
		t.Fatalf("from json: %v", err)
	}
	p2 := New()
	if err := p2.Set("net.ipv4", false); err != nil {
		t.Fatalf("set net.ipv4: %v", err)
	}
	if err := p1.Merge(p2); err != nil {
		t.Fatalf("merge: %v", err)
	}
	value, err := p1.Get("net.ipv4")
	if err != nil || value != false {
		t.Fatalf("expected net.ipv4 false after merge, got %#v (err=%v)", value, err)
	}
	value, err = p1.Get("resolver.defaults.retry")
	if err != nil || value != 5 {
		t.Fatalf("expected retry to remain 5, got %#v (err=%v)", value, err)
	}
	if value, err := p2.Get("resolver.defaults.retry"); err != nil || value != nil {
		t.Fatalf("expected merge not to alter source profile, got %#v (err=%v)", value, err)
	}
}

func TestToJSONIncludesSetProperties(t *testing.T) {
	p := New()
	if err := p.Set("net.ipv4", true); err != nil {
		t.Fatalf("set net.ipv4: %v", err)
	}
	raw, err := p.ToJSON()
	if err != nil {
		t.Fatalf("to json: %v", err)
	}
	var payload map[string]any
	if err := json.Unmarshal([]byte(raw), &payload); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	netValue, ok := payload["net"].(map[string]any)
	if !ok || netValue["ipv4"] != true {
		t.Fatalf("expected net.ipv4 serialized, got %#v", payload)
	}
	if _, ok := payload["resolver"]; ok {
		t.Fatalf("did not expect unrelated resolver properties")
	}
}

func TestNetAllowNonGlobalTargets(t *testing.T) {
	// The shipped default keeps the guard on: non-global targets are not allowed.
	def, err := Default()
	if err != nil {
		t.Fatalf("default profile: %v", err)
	}
	if def.Net.AllowNonGlobalTargets {
		t.Fatalf("expected net.allow_non_global_targets to default to false")
	}

	// The property loads from JSON and is readable via Get and the struct field.
	p, err := FromJSON(`{"net":{"allow_non_global_targets":true}}`)
	if err != nil {
		t.Fatalf("FromJSON: %v", err)
	}
	value, err := p.Get("net.allow_non_global_targets")
	if err != nil {
		t.Fatalf("get net.allow_non_global_targets: %v", err)
	}
	if value != true {
		t.Fatalf("expected net.allow_non_global_targets true, got %#v", value)
	}
	if !p.Net.AllowNonGlobalTargets {
		t.Fatalf("expected struct field AllowNonGlobalTargets true")
	}

	// It survives a ToJSON round-trip.
	raw, err := p.ToJSON()
	if err != nil {
		t.Fatalf("ToJSON: %v", err)
	}
	rt, err := FromJSON(raw)
	if err != nil {
		t.Fatalf("FromJSON round-trip: %v", err)
	}
	if !rt.Net.AllowNonGlobalTargets {
		t.Fatalf("expected round-tripped net.allow_non_global_targets true")
	}
}
