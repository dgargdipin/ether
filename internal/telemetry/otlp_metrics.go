package telemetry

import (
	"context"
	"fmt"
	"time"

	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	metricspb "go.opentelemetry.io/proto/otlp/metrics/v1"
	resourcepb "go.opentelemetry.io/proto/otlp/resource/v1"
	"google.golang.org/protobuf/encoding/protowire"
)

const (
	metricsPath = "/v1/metrics"
	// Field 1 of ExportMetricsServiceRequest is `repeated ResourceMetrics resource_metrics`.
	exportRequestResourceMetricsField = protowire.Number(1)
	defaultMetricInterval             = 30 * time.Second
	envMetricInterval                 = "OTEL_METRIC_EXPORT_INTERVAL"
)

// metricExporter implements sdkmetric.Exporter over OTLP/HTTP protobuf. It
// shares the POST, headers and timeout code with the span exporter in otlp.go.
// Temporality and aggregation are the SDK defaults (cumulative, with the
// default histogram buckets unless an instrument sets its own).
type metricExporter struct {
	*otlpClient
}

// newMetricExporter reads OTEL_EXPORTER_OTLP_METRICS_ENDPOINT (plus /v1/metrics
// when derived from the shared endpoint) and OTEL_EXPORTER_OTLP_METRICS_HEADERS.
func newMetricExporter(base string) *metricExporter {
	return &metricExporter{otlpClient: newOTLPClient("metrics", base,
		"OTEL_EXPORTER_OTLP_METRICS_ENDPOINT", "OTEL_EXPORTER_OTLP_METRICS_HEADERS", metricsPath)}
}

// Temporality returns the SDK default, cumulative for every instrument kind.
func (e *metricExporter) Temporality(k sdkmetric.InstrumentKind) metricdata.Temporality {
	return sdkmetric.DefaultTemporalitySelector(k)
}

// Aggregation returns the SDK default for the instrument kind.
func (e *metricExporter) Aggregation(k sdkmetric.InstrumentKind) sdkmetric.Aggregation {
	return sdkmetric.DefaultAggregationSelector(k)
}

// Export converts one collection and POSTs it. A collection with no metrics
// sends nothing.
func (e *metricExporter) Export(ctx context.Context, rm *metricdata.ResourceMetrics) error {
	if e.closed.Load() {
		return sdkmetric.ErrExporterShutdown
	}
	if rm == nil {
		return nil
	}
	out := buildResourceMetrics(rm)
	if out == nil {
		return nil
	}
	body, err := encodeRepeated(exportRequestResourceMetricsField, []*metricspb.ResourceMetrics{out})
	if err != nil {
		return fmt.Errorf("otlp metrics request could not be encoded: %w", err)
	}
	return e.post(ctx, body)
}

// ForceFlush has nothing buffered: Export POSTs synchronously.
func (e *metricExporter) ForceFlush(ctx context.Context) error {
	return ctx.Err()
}

// metricInterval reads OTEL_METRIC_EXPORT_INTERVAL in milliseconds. Unset,
// zero or invalid values mean the 30 second default.
func metricInterval() time.Duration {
	return envMilliseconds(envMetricInterval, defaultMetricInterval)
}

// buildResourceMetrics converts one collection to a single ResourceMetrics.
// It returns nil when the collection holds no metrics.
func buildResourceMetrics(rm *metricdata.ResourceMetrics) *metricspb.ResourceMetrics {
	out := &metricspb.ResourceMetrics{}
	if rm.Resource != nil {
		out.Resource = &resourcepb.Resource{Attributes: toKeyValues(rm.Resource.Attributes())}
		out.SchemaUrl = otlpString(rm.Resource.SchemaURL())
	}
	for _, sm := range rm.ScopeMetrics {
		var ms []*metricspb.Metric
		for _, m := range sm.Metrics {
			if pm := toMetric(m); pm != nil {
				ms = append(ms, pm)
			}
		}
		if len(ms) == 0 {
			continue
		}
		scope, schema := toScope(sm.Scope)
		out.ScopeMetrics = append(out.ScopeMetrics, &metricspb.ScopeMetrics{
			Scope:     scope,
			SchemaUrl: schema,
			Metrics:   ms,
		})
	}
	if len(out.ScopeMetrics) == 0 {
		return nil
	}
	return out
}

// toMetric converts one metric. It returns nil for aggregations OTLP export
// does not handle here (exponential histograms, which the default selector
// never produces).
func toMetric(m metricdata.Metrics) *metricspb.Metric {
	pm := &metricspb.Metric{Name: otlpString(m.Name), Description: otlpString(m.Description), Unit: otlpString(m.Unit)}
	switch d := m.Data.(type) {
	case metricdata.Gauge[int64]:
		pm.Data = &metricspb.Metric_Gauge{Gauge: &metricspb.Gauge{DataPoints: numberPoints(d.DataPoints)}}
	case metricdata.Gauge[float64]:
		pm.Data = &metricspb.Metric_Gauge{Gauge: &metricspb.Gauge{DataPoints: numberPoints(d.DataPoints)}}
	case metricdata.Sum[int64]:
		pm.Data = &metricspb.Metric_Sum{Sum: &metricspb.Sum{
			DataPoints:             numberPoints(d.DataPoints),
			AggregationTemporality: toTemporality(d.Temporality),
			IsMonotonic:            d.IsMonotonic,
		}}
	case metricdata.Sum[float64]:
		pm.Data = &metricspb.Metric_Sum{Sum: &metricspb.Sum{
			DataPoints:             numberPoints(d.DataPoints),
			AggregationTemporality: toTemporality(d.Temporality),
			IsMonotonic:            d.IsMonotonic,
		}}
	case metricdata.Histogram[int64]:
		pm.Data = &metricspb.Metric_Histogram{Histogram: &metricspb.Histogram{
			DataPoints:             histogramPoints(d.DataPoints),
			AggregationTemporality: toTemporality(d.Temporality),
		}}
	case metricdata.Histogram[float64]:
		pm.Data = &metricspb.Metric_Histogram{Histogram: &metricspb.Histogram{
			DataPoints:             histogramPoints(d.DataPoints),
			AggregationTemporality: toTemporality(d.Temporality),
		}}
	default:
		return nil
	}
	return pm
}

func toTemporality(t metricdata.Temporality) metricspb.AggregationTemporality {
	switch t {
	case metricdata.CumulativeTemporality:
		return metricspb.AggregationTemporality_AGGREGATION_TEMPORALITY_CUMULATIVE
	case metricdata.DeltaTemporality:
		return metricspb.AggregationTemporality_AGGREGATION_TEMPORALITY_DELTA
	}
	return metricspb.AggregationTemporality_AGGREGATION_TEMPORALITY_UNSPECIFIED
}

// numberPoints converts gauge and sum points. An int64 value goes out as
// as_int and a float64 as as_double.
func numberPoints[N int64 | float64](dps []metricdata.DataPoint[N]) []*metricspb.NumberDataPoint {
	out := make([]*metricspb.NumberDataPoint, 0, len(dps))
	for _, dp := range dps {
		np := &metricspb.NumberDataPoint{
			Attributes:        toKeyValues(dp.Attributes.ToSlice()),
			StartTimeUnixNano: unixNano(dp.StartTime),
			TimeUnixNano:      unixNano(dp.Time),
			Exemplars:         toExemplars(dp.Exemplars),
		}
		switch v := any(dp.Value).(type) {
		case int64:
			np.Value = &metricspb.NumberDataPoint_AsInt{AsInt: v}
		case float64:
			np.Value = &metricspb.NumberDataPoint_AsDouble{AsDouble: v}
		}
		out = append(out, np)
	}
	return out
}

// histogramPoints converts explicit-bucket histogram points. Bounds and
// bucket counts are passed through as the SDK recorded them; min and max are
// set only when the SDK has them.
func histogramPoints[N int64 | float64](dps []metricdata.HistogramDataPoint[N]) []*metricspb.HistogramDataPoint {
	out := make([]*metricspb.HistogramDataPoint, 0, len(dps))
	for _, dp := range dps {
		sum := float64(dp.Sum)
		hp := &metricspb.HistogramDataPoint{
			Attributes:        toKeyValues(dp.Attributes.ToSlice()),
			StartTimeUnixNano: unixNano(dp.StartTime),
			TimeUnixNano:      unixNano(dp.Time),
			Exemplars:         toExemplars(dp.Exemplars),
			Count:             dp.Count,
			Sum:               &sum,
			BucketCounts:      dp.BucketCounts,
			ExplicitBounds:    dp.Bounds,
		}
		if v, ok := dp.Min.Value(); ok {
			f := float64(v)
			hp.Min = &f
		}
		if v, ok := dp.Max.Value(); ok {
			f := float64(v)
			hp.Max = &f
		}
		out = append(out, hp)
	}
	return out
}

func toExemplars[N int64 | float64](samples []metricdata.Exemplar[N]) []*metricspb.Exemplar {
	if len(samples) == 0 {
		return nil
	}
	out := make([]*metricspb.Exemplar, 0, len(samples))
	for _, sample := range samples {
		ex := &metricspb.Exemplar{
			FilteredAttributes: toKeyValues(sample.FilteredAttributes),
			TimeUnixNano:       unixNano(sample.Time),
			SpanId:             sample.SpanID,
			TraceId:            sample.TraceID,
		}
		switch v := any(sample.Value).(type) {
		case int64:
			ex.Value = &metricspb.Exemplar_AsInt{AsInt: v}
		case float64:
			ex.Value = &metricspb.Exemplar_AsDouble{AsDouble: v}
		}
		out = append(out, ex)
	}
	return out
}

func unixNano(t time.Time) uint64 {
	if t.IsZero() {
		return 0
	}
	return uint64(t.UnixNano())
}
