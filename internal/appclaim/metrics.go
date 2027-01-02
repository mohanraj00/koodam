/*
Copyright 2026 Mohan Raj.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package appclaim

import (
	"net/http"
	"strconv"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

const unknownMetricValue = "unknown"

var statusClasses = []string{"1xx", "2xx", "3xx", "4xx", "5xx", unknownMetricValue}

var claimDecisions = []string{
	outcomeOK, string(RefusedSyntax), string(RefusedAlgorithm), string(RefusedKey),
	string(RefusedSignature), string(RefusedIssuer), string(RefusedAudience), string(RefusedTime),
	string(RefusedCaller), string(RefusedTenant), string(RefusedClaimMissing), string(RefusedClaimValue),
	ReasonZoneMismatch, ReasonUnknownTenant, ReasonReservedTenant, ReasonTenantQuotaExceeded,
	ReasonCallerQuotaExceeded, ReasonCallerRateLimited, ReasonTenantRateLimited, OutcomeAnonymous, ReasonAppRateLimited, ReasonBodyTooLarge, ReasonAppBusy, unknownMetricValue,
}

// Metrics belongs to one check process, and serves all the routes of that process. The names
// come from the operator configuration, never from a request.
type Metrics struct {
	registry  *prometheus.Registry
	requests  *prometheus.CounterVec
	durations *prometheus.HistogramVec
	decisions *prometheus.CounterVec
}

func NewMetrics(namespace, app, version string) *Metrics {
	labels := prometheus.Labels{"namespace": namespace, "app": app, "version": version}
	m := &Metrics{
		registry: prometheus.NewRegistry(),
		requests: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "koodam_app_requests_total", Help: "Requests that ended at the claim check.", ConstLabels: labels,
		}, []string{"status_class"}),
		durations: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name: "koodam_app_request_duration_seconds", Help: "Time at the claim check in seconds.", ConstLabels: labels,
			Buckets: prometheus.DefBuckets,
		}, []string{"status_class"}),
		decisions: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "koodam_app_claim_decisions_total", Help: "Decisions of the claim check.", ConstLabels: labels,
		}, []string{"reason"}),
	}
	for _, class := range statusClasses {
		m.requests.WithLabelValues(class)
		m.durations.WithLabelValues(class)
	}
	for _, reason := range claimDecisions {
		m.decisions.WithLabelValues(reason)
	}
	m.registry.MustRegister(m.requests, m.durations, m.decisions)
	return m
}

// Observe records a request once, even when the proxy aborts its answer. An accepted claim and
// an HTTP answer are different observations. The labels have a fixed set of possible values.
func (m *Metrics) Observe(span Span, completed bool) {
	class := unknownMetricValue
	if completed && span.Status >= 100 && span.Status < 600 {
		class = strconv.Itoa(span.Status/100) + "xx"
	}
	reason := unknownMetricValue
	for _, value := range claimDecisions {
		if span.Outcome == value {
			reason = value
			break
		}
	}
	m.requests.WithLabelValues(class).Inc()
	m.durations.WithLabelValues(class).Observe(span.DurationMs / 1000)
	m.decisions.WithLabelValues(reason).Inc()
}

// Handler gives only the metrics of this check process.
func (m *Metrics) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.Handle("/metrics", promhttp.HandlerFor(m.registry, promhttp.HandlerOpts{}))
	return mux
}
