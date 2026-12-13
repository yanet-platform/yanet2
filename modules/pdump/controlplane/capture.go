package pdump

// capture is the configuration published under one name, together with the
// ring object it captures into.
type capture struct {
	settings Settings
	module   Module
	// ring identifies the ring object the configuration links, from the
	// ring's create to its delete.
	//
	// An update that keeps the ring but changes a setting replaces this
	// entry with one of the same ring.
	ring RingHandle
}

// newCapture is the entry of a configuration of the settings that captures
// into the ring the handle identifies.
func newCapture(settings Settings, ringHandle RingHandle) *capture {
	return &capture{
		settings: settings,
		ring:     ringHandle,
	}
}

// Settings returns the capture parameters the config was published with.
func (m *capture) Settings() Settings {
	return m.settings
}

// Ring returns the handle of the ring object the config links.
func (m *capture) Ring() RingHandle {
	return m.ring
}

// AdoptModule takes ownership of the published module handle.
func (m *capture) AdoptModule(module Module) {
	m.module = module
}

// Free frees the module.
//
// The module free alone is retryable: the store frees the entry again while
// it is refused.
func (m *capture) Free() error {
	return m.module.Free()
}
