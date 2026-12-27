package config

// DefaultToolsSpillEnabled controls whether retained local sessions get
// session scratch and automatic overflow spill integration by default.
const DefaultToolsSpillEnabled = true

// SpillConfig configures session scratch and automatic overflow files.
type SpillConfig struct {
	Enabled *bool `mapstructure:"enabled" yaml:"enabled,omitempty"`
}

// IsEnabled reports whether session scratch and automatic spills are enabled.
// A nil value defaults to enabled.
func (c SpillConfig) IsEnabled() bool {
	if c.Enabled == nil {
		return DefaultToolsSpillEnabled
	}
	return *c.Enabled
}

// SpillEnabled reports whether session scratch and automatic overflow files are enabled.
func (c *Config) SpillEnabled() bool {
	if c == nil {
		return DefaultToolsSpillEnabled
	}
	return c.Tools.Spill.IsEnabled()
}
