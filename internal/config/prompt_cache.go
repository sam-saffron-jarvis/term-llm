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
