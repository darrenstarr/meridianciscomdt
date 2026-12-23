package translate

import (
	"testing"
	"time"

	"github.com/openconfig/gnmi/proto/gnmi"
	metricspb "go.opentelemetry.io/proto/otlp/metrics/v1"
)

func notification(prefix *gnmi.Path, ts int64, updates ...*gnmi.Update) *gnmi.Notification {
	return &gnmi.Notification{Prefix: prefix, Timestamp: ts, Update: updates}
}

func update(path *gnmi.Path, val *gnmi.TypedValue) *gnmi.Update {
	return &gnmi.Update{Path: path, Val: val}
}

func elem(name string, keys map[string]string) *gnmi.PathElem {
	return &gnmi.PathElem{Name: name, Key: keys}
}

func jsonIetf(s string) *gnmi.TypedValue {
	return &gnmi.TypedValue{Value: &gnmi.TypedValue_JsonIetfVal{JsonIetfVal: []byte(s)}}
}

func TestStringAndNumeric(t *testing.T) {
	n := notification(nil, time.Unix(1700000000, 0).UnixNano(),
		update(&gnmi.Path{Elem: []*gnmi.PathElem{
			elem("openconfig-interfaces:interfaces", nil),
			elem("interface", map[string]string{"name": "GigabitEthernet1"}),
			elem("state", nil),
			elem("oper-status", nil),
		}}, jsonIetf(`"UP"`)),
		update(&gnmi.Path{Elem: []*gnmi.PathElem{
			elem("openconfig-interfaces:interfaces", nil),
			elem("interface", map[string]string{"name": "GigabitEthernet1"}),
			elem("state", nil),
			elem("counters", nil),
			elem("in-octets", nil),
		}}, jsonIetf(`12345`)),
	)
	rm, st := Notification(Target{Name: "XE1", Address: "172.20.32.60:57400"}, n, time.Now())
	if rm == nil {
		t.Fatal("expected metrics")
	}
	if st.Points != 2 || st.Strings != 1 || st.Counters != 1 {
		t.Fatalf("unexpected stats: %+v", st)
	}
	metrics := rm.ScopeMetrics[0].Metrics
	if len(metrics) != 2 {
		t.Fatalf("expected 2 metrics, got %d", len(metrics))
	}
	byName := map[string]*metricspb.Metric{}
	for _, m := range metrics {
		byName[m.Name] = m
	}
	strName := "mdt_openconfig_interfaces_interfaces_interface_state_oper_status"
	if _, ok := byName[strName]; !ok {
		t.Fatalf("missing metric %s in %v", strName, byName)
	}
	counterName := "mdt_openconfig_interfaces_interfaces_interface_state_counters_in_octets"
	m, ok := byName[counterName]
	if !ok {
		t.Fatalf("missing metric %s", counterName)
	}
	if _, ok := m.Data.(*metricspb.Metric_Sum); !ok {
		t.Fatalf("expected Sum for counter, got %T", m.Data)
	}
}

func TestFlattenJSONArrayAndAttrs(t *testing.T) {
	notif := notification(
		&gnmi.Path{Elem: []*gnmi.PathElem{elem("openconfig-interfaces:interfaces", nil)}},
		time.Unix(1700000001, 0).UnixNano(),
		update(&gnmi.Path{Elem: []*gnmi.PathElem{
			elem("interface", map[string]string{"name": "GigabitEthernet2"}),
		}}, jsonIetf(`{"state":{"oper-status":"DOWN","counters":{"in-octets":42}},"subinterfaces":{"subinterface":[{"index":0,"state":{"ifindex":7}},{"index":1,"state":{"ifindex":8}}]}}`)),
	)
	rm, st := Notification(Target{Name: "XE1", Address: "1.2.3.4:57400"}, notif, time.Now())
	if rm == nil {
		t.Fatal("expected metrics")
	}
	if st.Points != 6 {
		t.Fatalf("expected 6 leaves, got %d (%+v)", st.Points, st)
	}
	seen := map[string]bool{}
	for _, m := range rm.ScopeMetrics[0].Metrics {
		seen[m.Name] = true
	}
	for _, want := range []string{
		"mdt_openconfig_interfaces_interfaces_interface_state_oper_status",
		"mdt_openconfig_interfaces_interfaces_interface_state_counters_in_octets",
		"mdt_openconfig_interfaces_interfaces_interface_subinterfaces_subinterface_state_ifindex",
	} {
		if !seen[want] {
			t.Fatalf("missing metric %q; got %v", want, seen)
		}
	}
	idxCount := 0
	for _, m := range rm.ScopeMetrics[0].Metrics {
		dps := m.GetGauge().GetDataPoints()
		if len(dps) == 0 {
			dps = m.GetSum().GetDataPoints()
		}
		for _, dp := range dps {
			hasName := false
			hasIdx := false
			for _, a := range dp.Attributes {
				if a.Key == "interface.name" && a.Value.GetStringValue() == "GigabitEthernet2" {
					hasName = true
				}
				if a.Key == "array_index" && a.Value.GetStringValue() == "1" {
					hasIdx = true
				}
			}
			if hasName && hasIdx {
				idxCount++
			}
		}
	}
	if idxCount == 0 {
		t.Fatal("expected an array_index=1 data point with interface.name attribute")
	}
}

func TestBareStringFallback(t *testing.T) {
	n := notification(nil, time.Unix(1700000002, 0).UnixNano(),
		update(&gnmi.Path{Elem: []*gnmi.PathElem{elem("system", nil), elem("name", nil)}},
			&gnmi.TypedValue{Value: &gnmi.TypedValue_StringVal{StringVal: "OSL-CORE1-XE1"}}),
	)
	rm, st := Notification(Target{Name: "XE1"}, n, time.Now())
	if rm == nil || st.Points != 1 {
		t.Fatalf("unexpected result %v %+v", rm, st)
	}
	dp := rm.ScopeMetrics[0].Metrics[0].GetGauge().GetDataPoints()[0]
	found := false
	for _, a := range dp.Attributes {
		if a.Key == "value" && a.Value.GetStringValue() == "OSL-CORE1-XE1" {
			found = true
		}
	}
	if !found {
		t.Fatal("string value attribute missing")
	}
}
