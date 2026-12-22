package config

import (
	"fmt"
	"strings"
)

// Prompt cache lifetimes for Config.PromptCache and the /cache command. Auto
// starts at five minutes and moves to an hour after the first longer pause.
const (
	PromptCacheAuto  = "auto"
	PromptCacheShort = "5m"
	PromptCacheLong  = "1h"
)

// ParsePromptCache normalizes a prompt cache lifetime.
func ParsePromptCache(value string) (string, error) {
	switch mode := strings.ToLower(strings.TrimSpace(value)); mode {
	case PromptCacheAuto, PromptCacheShort, PromptCacheLong:
		return mode, nil
	}
	return "", fmt.Errorf("unknown cache lifetime %q: expected auto, 5m, or 1h", value)
}

// PromptCacheMode returns the default prompt cache lifetime for chats; an unset
// value is auto.
func (c *Config) PromptCacheMode() string {
	if c == nil || strings.TrimSpace(c.PromptCache) == "" {
		return PromptCacheAuto
	}
	return strings.ToLower(strings.TrimSpace(c.PromptCache))
}

// PromptCacheWarmingEnabled reports whether the prompt is kept cached while the
// agent waits for its own tools. Only an explicit false turns it off.
func (c *Config) PromptCacheWarmingEnabled() bool {
	return c == nil || c.PromptCacheWarming == nil || *c.PromptCacheWarming
}

// cacheWarmingForSave returns only an opt-out, since on is the default. It keeps
// an existing one when setup saves a fresh Config.
func cacheWarmingForSave(cfg *Config) (*bool, error) {
	setting := cfg.PromptCacheWarming
	if setting == nil {
		path, err := FindConfigFile()
		if err != nil {
			return nil, err
		}
		file, err := readFileSettings(path)
		if err != nil {
			return nil, err
		}
		var existing Config
		if err := decodeSettings(file.mergedSettings(), &existing, path); err != nil {
			return nil, err
		}
		setting = existing.PromptCacheWarming
	}
	if setting == nil || *setting {
		return nil, nil
	}
	return setting, nil
}
