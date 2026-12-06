package benchkit

import "testing"

func TestMeasurementModeHelpers(t *testing.T) {
	tests := []struct {
		name       string
		mode       MeasurementMode
		wantServer bool
		wantClient bool
	}{
		{"Server", MeasurementMode_SERVER_MEASURED, true, false},
		{"Client", MeasurementMode_CLIENT_MEASURED, false, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := RunConfig_builder{MeasurementMode: tt.mode}.Build()
			metric := Metric_builder{MeasurementMode: tt.mode}.Build()
			if got := tt.mode.IsServerMeasured(); got != tt.wantServer {
				t.Errorf("%v.IsServerMeasured() = %t, want %t", tt.mode, got, tt.wantServer)
			}
			if got := tt.mode.IsClientMeasured(); got != tt.wantClient {
				t.Errorf("%v.IsClientMeasured() = %t, want %t", tt.mode, got, tt.wantClient)
			}
			if got := cfg.IsServerMeasured(); got != tt.wantServer {
				t.Errorf("RunConfig.IsServerMeasured() = %t, want %t", got, tt.wantServer)
			}
			if got := cfg.IsClientMeasured(); got != tt.wantClient {
				t.Errorf("RunConfig.IsClientMeasured() = %t, want %t", got, tt.wantClient)
			}
			if got := metric.IsServerMeasured(); got != tt.wantServer {
				t.Errorf("Metric.IsServerMeasured() = %t, want %t", got, tt.wantServer)
			}
			if got := metric.IsClientMeasured(); got != tt.wantClient {
				t.Errorf("Metric.IsClientMeasured() = %t, want %t", got, tt.wantClient)
			}
		})
	}
}

func TestMeasurementModeHelpersNil(t *testing.T) {
	var cfg *RunConfig
	var metric *Metric
	if cfg.IsServerMeasured() || metric.IsServerMeasured() {
		t.Error("a nil message must not be server-measured")
	}
	if !cfg.IsClientMeasured() || !metric.IsClientMeasured() {
		t.Error("a nil message must be client-measured, like the zero value")
	}
}
