package config

import (
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"time"
)

const (
	minKeepaliveInterval = 30 * time.Second
	maxKeepaliveInterval = 24 * time.Hour
	maxKeepaliveRequests = 24
	// maxClaudeKeepaliveInterval leaves time to use a five-minute cache.
	maxClaudeKeepaliveInterval = 285 * time.Second
)

// PromptCacheKeepalive controls the requests that keep a prompt cached while
// the agent waits for its own tools. A zero field is unset: it inherits the
// global setting, then the default of the provider and model.
type PromptCacheKeepalive struct {
	Enabled     *bool         `yaml:"enabled,omitempty"`
	Interval    time.Duration `yaml:"interval,omitempty"`
	MaxRequests int           `yaml:"max_requests,omitempty"`
}

// PromptCacheKeepalivePolicy returns the settings for a provider's config key.
// It copies them, so that running engines don't read a Config that changes.
func (c *Config) PromptCacheKeepalivePolicy() func(provider string) PromptCacheKeepalive {
	var global PromptCacheKeepalive
	providers := make(map[string]PromptCacheKeepalive)
	if c != nil {
		if c.PromptCacheKeepalive != nil {
			global = *c.PromptCacheKeepalive
		}
		for name, provider := range c.Providers {
			if override := provider.PromptCacheKeepalive; override != nil {
				providers[name] = override.over(global)
			}
		}
	}
	return func(provider string) PromptCacheKeepalive {
		if settings, ok := providers[strings.ToLower(strings.TrimSpace(provider))]; ok {
			return settings
		}
		return global
	}
}

// over fills k's unset fields from base.
func (k PromptCacheKeepalive) over(base PromptCacheKeepalive) PromptCacheKeepalive {
	if k.Enabled == nil {
		k.Enabled = base.Enabled
	}
	if k.Interval == 0 {
		k.Interval = base.Interval
	}
	if k.MaxRequests == 0 {
		k.MaxRequests = base.MaxRequests
	}
	return k
}

func promptCacheKeepaliveDecodeHook() func(from, to reflect.Type, data any) (any, error) {
	return func(_, to reflect.Type, data any) (any, error) {
		if to != reflect.TypeFor[PromptCacheKeepalive]() {
			return data, nil
		}
		return parsePromptCacheKeepalive(data)
	}
}

// parsePromptCacheKeepalive is strict, unlike the decoder: a typo or a coerced
// value could cost money on every slow tool.
func parsePromptCacheKeepalive(data any) (PromptCacheKeepalive, error) {
	var k PromptCacheKeepalive
	if enabled, ok := data.(bool); ok {
		k.Enabled = &enabled
		return k, nil
	}
	fields, ok := data.(map[string]any)
	if !ok {
		return k, fmt.Errorf("prompt_cache_keepalive must be true, false, or a mapping of enabled, interval, and max_requests; got %#v", data)
	}
	for _, key := range slices.Sorted(maps.Keys(fields)) {
		value := fields[key]
		switch key {
		case "enabled":
			enabled, ok := value.(bool)
			if !ok {
				return k, fmt.Errorf("prompt_cache_keepalive.enabled must be true or false; got %#v", value)
			}
			k.Enabled = &enabled
		case "interval":
			text, _ := value.(string)
			interval, err := time.ParseDuration(strings.TrimSpace(text))
			if err != nil || interval < minKeepaliveInterval || interval > maxKeepaliveInterval {
				return k, fmt.Errorf("prompt_cache_keepalive.interval must be a duration from 30s to 24h, such as 4m30s; got %#v", value)
			}
			k.Interval = interval
		case "max_requests":
			requests, ok := value.(int)
			if !ok || requests < 1 || requests > maxKeepaliveRequests {
				return k, fmt.Errorf("prompt_cache_keepalive.max_requests must be a whole number from 1 to %d; got %#v", maxKeepaliveRequests, value)
			}
			k.MaxRequests = requests
		default:
			return k, fmt.Errorf("unknown key prompt_cache_keepalive.%s: expected enabled, interval, or max_requests", key)
		}
	}
	return k, nil
}

// validateClaudeKeepalive rejects an interval that could never work. A global
// one may be meant for other providers, so it only leaves Claude out.
func (c *Config) validateClaudeKeepalive() error {
	for _, name := range slices.Sorted(maps.Keys(c.Providers)) {
		provider := c.Providers[name]
		if k := provider.PromptCacheKeepalive; k != nil && k.Interval > maxClaudeKeepaliveInterval && InferProviderType(name, provider.Type) == ProviderTypeAnthropic {
			return fmt.Errorf("providers.%s.prompt_cache_keepalive.interval must be at most 4m45s, because Claude's prompt cache expires after 5 minutes; got %s", name, k.Interval)
		}
	}
	return nil
}
