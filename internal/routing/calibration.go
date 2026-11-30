package routing

import "strings"

const ContextEstimatorVersion = "semantic_bytes_v1"
const NativeContextEstimatorVersion = "native_messages_bytes_v1"

// ContextCalibration contains an operator-validated factor and its evidence scope.
// It never changes exact counts, explicit selection, or the request sent upstream.
type ContextCalibration struct {
	FactorBPS int64              `json:"factor_bps"`
	Binding   CalibrationBinding `json:"binding"`
}
type CalibrationBinding struct {
	ProviderID       string           `json:"provider_id"`
	UpstreamName     string           `json:"upstream_name"`
	Endpoint         string           `json:"endpoint"`
	Protocol         ProviderProtocol `json:"protocol"`
	EstimatorVersion string           `json:"estimator_version"`
	Coverage         string           `json:"coverage"`
}

// Endpoint is the API prefix used by generation, without trailing separators.
func (p Provider) Endpoint() string { return strings.TrimRight(p.BaseURL, "/") }

func (t Target) CalibrationBinding(estimator string) CalibrationBinding {
	return CalibrationBinding{ProviderID: t.Provider.ID, UpstreamName: t.Model.UpstreamName, Endpoint: t.Provider.Endpoint(), Protocol: t.Provider.EffectiveProtocol(), EstimatorVersion: estimator, Coverage: "text_only"}
}
func CurrentContextEstimator(version string) bool {
	return version == ContextEstimatorVersion || version == NativeContextEstimatorVersion
}
func (c ContextCalibration) Matches(t Target) bool {
	return c.Binding == t.CalibrationBinding(c.Binding.EstimatorVersion)
}
