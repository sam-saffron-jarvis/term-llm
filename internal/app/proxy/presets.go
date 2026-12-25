package proxy

import (
	"github.com/term-llm/term-llm/internal/app/proxy/providerplan"
	"github.com/term-llm/term-llm/internal/proxyprofile"
)

type routePreset = providerplan.Preset

var routePresets = providerplan.NewPresets(proxyprofile.All(), accountKind, func(kind string) bool { return nativeProviderForKind(kind) != nil })

func routePresetByID(id string) (routePreset, bool) { return routePresets.Find(id) }
