package benchkit

// IsServerMeasured reports whether x records one-way latency measured on
// the server.
func (x *RunConfig) IsServerMeasured() bool {
	return x.GetMeasurementMode().IsServerMeasured()
}

// IsClientMeasured reports whether x records latency measured on the client.
// A nil x is client-measured, like the zero value.
func (x *RunConfig) IsClientMeasured() bool {
	return x.GetMeasurementMode().IsClientMeasured()
}

// IsServerMeasured reports whether x is a one-way latency series measured on
// the server.
func (x *Metric) IsServerMeasured() bool {
	return x.GetMeasurementMode().IsServerMeasured()
}

// IsClientMeasured reports whether x is a latency series measured on the
// client. A nil x is client-measured, like the zero value.
func (x *Metric) IsClientMeasured() bool {
	return x.GetMeasurementMode().IsClientMeasured()
}

// IsServerMeasured reports whether x is [MeasurementMode_SERVER_MEASURED].
func (x MeasurementMode) IsServerMeasured() bool {
	return x == MeasurementMode_SERVER_MEASURED
}

// IsClientMeasured reports whether x is [MeasurementMode_CLIENT_MEASURED].
func (x MeasurementMode) IsClientMeasured() bool {
	return x == MeasurementMode_CLIENT_MEASURED
}
