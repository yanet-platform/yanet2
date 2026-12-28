package commonfb

import "time"

// NewTimestamp records Unix seconds and the remaining nanoseconds.
func NewTimestamp(instant time.Time) *TimestampT {
	return &TimestampT{Seconds: instant.Unix(), Nanos: int32(instant.Nanosecond())}
}

// AsTime returns the instant in UTC.
func (m *TimestampT) AsTime() time.Time {
	return time.Unix(m.Seconds, int64(m.Nanos)).UTC()
}
