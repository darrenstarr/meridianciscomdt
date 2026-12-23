// Package translate converts gNMI notifications into OTLP metrics.
//
// Every leaf received from the target becomes a data point. Numeric values
// become int/double gauges (or monotonic sums for counter-like paths), booleans
// become 0/1 gauges and string/bytes values become a gauge with value=1 and
// the original string as a "value" attribute, so no MDT data is discarded.
package translate

import (
	"crypto/sha1"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/openconfig/gnmi/proto/gnmi"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	metricspb "go.opentelemetry.io/proto/otlp/metrics/v1"
	resourcepb "go.opentelemetry.io/proto/otlp/resource/v1"
)

// Target carries the identity of the device producing telemetry.
type Target struct {
	Name       string
	Address    string
	Attributes map[string]string // extra resource attributes (site, platform, role...)
}

// Stats summarizes what a notification produced.
type Stats struct {
	Points   int
	Strings  int
	Counters int
	Skipped  int
}

type pathElem struct {
	name string
	keys map[string]string
}

type leaf struct {
	elems []pathElem
	attrs map[string]string
	value any // int64, uint64, float64, bool, string
}

// Notification converts one gNMI notification to an OTLP ResourceMetrics.
// It returns nil when the notification contains no usable data.
func Notification(target Target, n *gnmi.Notification, now time.Time) (*metricspb.ResourceMetrics, Stats) {
	var st Stats
	if n == nil {
		return nil, st
	}
	ts := now
	if n.Timestamp != 0 {
		ts = time.Unix(0, int64(n.Timestamp))
	}
	if ts.IsZero() {
		ts = time.Now()
	}
	tsNano := uint64(ts.UnixNano())

	base := prefixElems(n.Prefix)
	var metrics []*metricspb.Metric
	for _, u := range n.Update {
		if u == nil || u.Val == nil {
			st.Skipped++
			continue
		}
		elems := append(append([]pathElem{}, base...), pathElems(u.Path)...)
		val, ok := decodeTypedValue(u.Val)
		if !ok {
			st.Skipped++
			continue
		}
		var leaves []leaf
		flatten(elems, nil, val, &leaves)
		for _, lf := range leaves {
			m, kind := toMetric(lf, tsNano)
			if m == nil {
				st.Skipped++
				continue
			}
			metrics = append(metrics, m)
			st.Points++
			switch kind {
			case kindString:
				st.Strings++
			case kindCounter:
				st.Counters++
			}
		}
	}
	if len(metrics) == 0 {
		return nil, st
	}
	resource := &resourcepb.Resource{Attributes: resourceAttributes(target)}
	return &metricspb.ResourceMetrics{
		Resource: resource,
		ScopeMetrics: []*metricspb.ScopeMetrics{{
			Scope: &commonpb.InstrumentationScope{
				Name:    "meridianciscomdt",
				Version: "0.1.0",
			},
			Metrics: metrics,
		}},
	}, st
}

func resourceAttributes(target Target) []*commonpb.KeyValue {
	attrs := map[string]string{
		"service.name":    "meridianciscomdt",
		"service.version": "0.1.0",
		"device.name":     target.Name,
		"device.address":  target.Address,
	}
	for k, v := range target.Attributes {
		attrs[k] = v
	}
	out := make([]*commonpb.KeyValue, 0, len(attrs))
	for k, v := range attrs {
		out = append(out, &commonpb.KeyValue{
			Key:   k,
			Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: v}},
		})
	}
	// stable order for repeatable batches
	sortKeyValues(out)
	return out
}

func sortKeyValues(kvs []*commonpb.KeyValue) {
	for i := 1; i < len(kvs); i++ {
		for j := i; j > 0 && kvs[j].Key < kvs[j-1].Key; j-- {
			kvs[j], kvs[j-1] = kvs[j-1], kvs[j]
		}
	}
}

func prefixElems(p *gnmi.Path) []pathElem {
	if p == nil {
		return nil
	}
	return pathElems(p)
}

func pathElems(p *gnmi.Path) []pathElem {
	if p == nil {
		return nil
	}
	if len(p.Elem) > 0 {
		out := make([]pathElem, 0, len(p.Elem))
		for _, e := range p.Elem {
			if e == nil || e.Name == "" {
				continue
			}
			out = append(out, pathElem{name: e.Name, keys: e.Key})
		}
		return out
	}
	// Deprecated string element list.
	out := make([]pathElem, 0, len(p.Element))
	for _, s := range p.Element {
		if s == "" {
			continue
		}
		out = append(out, pathElem{name: s})
	}
	return out
}

// decodeTypedValue converts a gNMI TypedValue into JSON-like Go values:
// map[string]any, []any or scalar (int64, uint64, float64, bool, string).
func decodeTypedValue(tv *gnmi.TypedValue) (any, bool) {
	if tv == nil {
		return nil, false
	}
	switch v := tv.Value.(type) {
	case *gnmi.TypedValue_JsonIetfVal:
		return decodeJSON(v.JsonIetfVal)
	case *gnmi.TypedValue_JsonVal:
		return decodeJSON(v.JsonVal)
	case *gnmi.TypedValue_StringVal:
		return v.StringVal, true
	case *gnmi.TypedValue_IntVal:
		return v.IntVal, true
	case *gnmi.TypedValue_UintVal:
		return v.UintVal, true
	case *gnmi.TypedValue_BoolVal:
		return v.BoolVal, true
	case *gnmi.TypedValue_FloatVal:
		return float64(v.FloatVal), true
	case *gnmi.TypedValue_DecimalVal:
		if v.DecimalVal == nil {
			return nil, false
		}
		return float64(v.DecimalVal.Digits) / math.Pow10(int(v.DecimalVal.Precision)), true
	case *gnmi.TypedValue_LeaflistVal:
		if v.LeaflistVal == nil {
			return nil, false
		}
		items := make([]any, 0, len(v.LeaflistVal.Element))
		for _, e := range v.LeaflistVal.Element {
			if x, ok := decodeTypedValue(e); ok {
				items = append(items, x)
			}
		}
		b, err := json.Marshal(items)
		if err != nil {
			return nil, false
		}
		return string(b), true
	case *gnmi.TypedValue_BytesVal:
		return base64.StdEncoding.EncodeToString(v.BytesVal), true
	case *gnmi.TypedValue_AsciiVal:
		return v.AsciiVal, true
	case *gnmi.TypedValue_ProtoBytes:
		return base64.StdEncoding.EncodeToString(v.ProtoBytes), true
	default:
		return nil, false
	}
}

func decodeJSON(b []byte) (any, bool) {
	dec := json.NewDecoder(strings.NewReader(string(b)))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		// Some targets return bare strings that are not valid JSON.
		if s := strings.TrimSpace(string(b)); s != "" {
			return strings.Trim(s, "\""), true
		}
		return nil, false
	}
	return normalizeNumber(v), true
}

func normalizeNumber(v any) any {
	switch x := v.(type) {
	case json.Number:
		s := x.String()
		if !strings.ContainsAny(s, ".eE") {
			if i, err := strconv.ParseInt(s, 10, 64); err == nil {
				return i
			}
			if u, err := strconv.ParseUint(s, 10, 64); err == nil {
				return u
			}
		}
		if f, err := strconv.ParseFloat(s, 64); err == nil {
			return f
		}
		return s
	case map[string]any:
		for k, vv := range x {
			x[k] = normalizeNumber(vv)
		}
		return x
	case []any:
		for i := range x {
			x[i] = normalizeNumber(x[i])
		}
		return x
	default:
		return v
	}
}

// flatten expands objects and arrays at the path prefix into leaves. Array
// identity is preserved in a per-element attribute so parallel entries do not
// collide.
func flatten(prefix []pathElem, attrs map[string]string, v any, out *[]leaf) {
	switch x := v.(type) {
	case map[string]any:
		for k, vv := range x {
			if strings.HasPrefix(k, "@") {
				// JSON_IETF metadata (e.g. "@name" markers)
				continue
			}
			elems := append(append([]pathElem{}, prefix...), pathElem{name: k})
			flatten(elems, attrs, vv, out)
		}
	case []any:
		orig := attrs
		for i, item := range x {
			next := map[string]string{}
			for k, vv := range orig {
				next[k] = vv
			}
			next["array_index"] = strconv.Itoa(i)
			flatten(prefix, next, item, out)
		}
	default:
		cp := map[string]string{}
		for k, vv := range attrs {
			cp[k] = vv
		}
		*out = append(*out, leaf{elems: append([]pathElem{}, prefix...), attrs: cp, value: x})
	}
}

func sanitize(s string) string {
	var b strings.Builder
	prevUnderscore := false
	for _, r := range s {
		ok := (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9')
		if ok {
			b.WriteRune(r)
			prevUnderscore = false
		} else if !prevUnderscore {
			b.WriteByte('_')
			prevUnderscore = true
		}
	}
	return strings.Trim(b.String(), "_")
}

func metricName(elems []pathElem) string {
	parts := make([]string, 0, len(elems)+1)
	parts = append(parts, "mdt")
	for _, e := range elems {
		if n := sanitize(e.name); n != "" {
			parts = append(parts, n)
		}
	}
	name := strings.Join(parts, "_")
	if len(name) > 240 {
		sum := sha1.Sum([]byte(name))
		name = name[:200] + "_" + hex.EncodeToString(sum[:8])
	}
	return name
}

func attributesOf(elems []pathElem, extra map[string]string) []*commonpb.KeyValue {
	attrs := map[string]string{}
	for _, e := range elems {
		local := e.name
		if i := strings.LastIndex(local, ":"); i >= 0 {
			local = local[i+1:]
		}
		local = sanitize(local)
		for k, v := range e.keys {
			key := local + "." + sanitize(k)
			attrs[key] = v
		}
	}
	for k, v := range extra {
		attrs[k] = v
	}
	out := make([]*commonpb.KeyValue, 0, len(attrs))
	for k, v := range attrs {
		out = append(out, &commonpb.KeyValue{
			Key:   k,
			Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: v}},
		})
	}
	sortKeyValues(out)
	return out
}

type metricKind int

const (
	kindGauge metricKind = iota
	kindCounter
	kindString
)

var counterTokens = []string{
	"octets", "bytes", "pkts", "packets", "frames", "discards", "drops",
	"errors", "crc", "collisions", "broadcasts", "multicasts", "unicasts",
	"runts", "giants", "resets", "uptime",
}

func isCounterPath(elems []pathElem) bool {
	if len(elems) == 0 {
		return false
	}
	// "uptime" is a gauge, not a counter.
	for _, e := range elems {
		local := strings.ToLower(e.name)
		if i := strings.LastIndex(local, ":"); i >= 0 {
			local = local[i+1:]
		}
		switch local {
		case "counters", "counter":
			return true
		}
	}
	last := strings.ToLower(elems[len(elems)-1].name)
	if i := strings.LastIndex(last, ":"); i >= 0 {
		last = last[i+1:]
	}
	if strings.Contains(last, "uptime") || strings.Contains(last, "time") {
		return false
	}
	for _, tok := range counterTokens {
		if strings.Contains(last, tok) {
			return true
		}
	}
	return false
}

func toMetric(lf leaf, tsNano uint64) (*metricspb.Metric, metricKind) {
	if len(lf.elems) == 0 {
		return nil, kindGauge
	}
	name := metricName(lf.elems)
	attrs := attributesOf(lf.elems, lf.attrs)

	switch v := lf.value.(type) {
	case int64:
		dp := &metricspb.NumberDataPoint{
			Attributes:   attrs,
			TimeUnixNano: tsNano,
			Value:        &metricspb.NumberDataPoint_AsInt{AsInt: v},
		}
		return numericMetric(name, dp, lf.elems), numericKind(lf.elems)
	case uint64:
		dp := &metricspb.NumberDataPoint{
			Attributes:   attrs,
			TimeUnixNano: tsNano,
			Value:        &metricspb.NumberDataPoint_AsInt{AsInt: int64(v)},
		}
		return numericMetric(name, dp, lf.elems), numericKind(lf.elems)
	case float64:
		dp := &metricspb.NumberDataPoint{
			Attributes:   attrs,
			TimeUnixNano: tsNano,
			Value:        &metricspb.NumberDataPoint_AsDouble{AsDouble: v},
		}
		return numericMetric(name, dp, lf.elems), numericKind(lf.elems)
	case bool:
		n := int64(0)
		if v {
			n = 1
		}
		dp := &metricspb.NumberDataPoint{
			Attributes:   attrs,
			TimeUnixNano: tsNano,
			Value:        &metricspb.NumberDataPoint_AsInt{AsInt: n},
		}
		return &metricspb.Metric{
			Name:        name,
			Unit:        "1",
			Description: metricDescription(lf.elems),
			Data:        &metricspb.Metric_Gauge{Gauge: &metricspb.Gauge{DataPoints: []*metricspb.NumberDataPoint{dp}}},
		}, kindGauge
	case string:
		dpAttrs := append(append([]*commonpb.KeyValue{}, attrs...), &commonpb.KeyValue{
			Key:   "value",
			Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: v}},
		})
		dp := &metricspb.NumberDataPoint{
			Attributes:   dpAttrs,
			TimeUnixNano: tsNano,
			Value:        &metricspb.NumberDataPoint_AsDouble{AsDouble: 1.0},
		}
		return &metricspb.Metric{
			Name:        name,
			Description: metricDescription(lf.elems),
			Data:        &metricspb.Metric_Gauge{Gauge: &metricspb.Gauge{DataPoints: []*metricspb.NumberDataPoint{dp}}},
		}, kindString
	default:
		s := fmt.Sprintf("%v", v)
		dpAttrs := append(append([]*commonpb.KeyValue{}, attrs...), &commonpb.KeyValue{
			Key:   "value",
			Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: s}},
		})
		dp := &metricspb.NumberDataPoint{
			Attributes:   dpAttrs,
			TimeUnixNano: tsNano,
			Value:        &metricspb.NumberDataPoint_AsDouble{AsDouble: 1.0},
		}
		return &metricspb.Metric{
			Name:        name,
			Description: metricDescription(lf.elems),
			Data:        &metricspb.Metric_Gauge{Gauge: &metricspb.Gauge{DataPoints: []*metricspb.NumberDataPoint{dp}}},
		}, kindString
	}
}

func numericKind(elems []pathElem) metricKind {
	if isCounterPath(elems) {
		return kindCounter
	}
	return kindGauge
}

func numericMetric(name string, dp *metricspb.NumberDataPoint, elems []pathElem) *metricspb.Metric {
	if isCounterPath(elems) {
		return &metricspb.Metric{
			Name:        name,
			Description: metricDescription(elems),
			Data: &metricspb.Metric_Sum{Sum: &metricspb.Sum{
				AggregationTemporality: metricspb.AggregationTemporality_AGGREGATION_TEMPORALITY_CUMULATIVE,
				IsMonotonic:            true,
				DataPoints:             []*metricspb.NumberDataPoint{dp},
			}},
		}
	}
	return &metricspb.Metric{
		Name:        name,
		Description: metricDescription(elems),
		Data:        &metricspb.Metric_Gauge{Gauge: &metricspb.Gauge{DataPoints: []*metricspb.NumberDataPoint{dp}}},
	}
}

func metricDescription(elems []pathElem) string {
	var b strings.Builder
	b.WriteString("gNMI ")
	for i, e := range elems {
		if i > 0 {
			b.WriteByte('/')
		}
		b.WriteString(e.name)
	}
	return b.String()
}
