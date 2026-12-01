package api

import (
	"time"

	goconfig "github.com/TheCacophonyProject/go-config"
)

// The trap settings used to be in the comms section, and older versions of Sidekick
// still set and read them there. These map them to and from the trap section. Whether
// the trap is enabled is left to the trap section, as set on the web portal.

// legacyCommsTrapKeys are the trap settings that were in the comms section, with
// their keys in the trap section. trap-enabled-by-default is now the default state.
var legacyCommsTrapKeys = map[string]string{
	"trap-species":     "target-species",
	"protect-species":  "protect-species",
	"trap-duration":    "trap-duration",
	"protect-duration": "protect-duration",
}

// moveLegacyTrapSettings moves trap settings set in the comms section of newConfig,
// keyed by section, to the trap section. Settings also given in the trap section win.
func moveLegacyTrapSettings(newConfig map[string]any) {
	comms, ok := newConfig[goconfig.CommsKey].(map[string]any)
	if !ok {
		return
	}
	commsLen := len(comms)
	trap := map[string]any{}
	for commsKey, trapKey := range legacyCommsTrapKeys {
		value, ok := comms[commsKey]
		if !ok {
			continue
		}
		delete(comms, commsKey)
		if value == nil {
			if trapKey != "target-species" && trapKey != "protect-species" {
				continue
			}
			// Sidekick sends no species as null.
			value = map[string]any{}
		}
		trap[trapKey] = value
	}
	if value, ok := comms["trap-enabled-by-default"]; ok {
		delete(comms, "trap-enabled-by-default")
		if enabled, ok := value.(bool); ok {
			trap["default-state"] = goconfig.TrapSafe
			if enabled {
				trap["default-state"] = goconfig.TrapArmed
			}
		} else {
			log.Errorf("Ignoring comms trap-enabled-by-default, expected a boolean, got %v", value)
		}
	}
	// Don't leave behind a comms section that only had trap settings, even if none of
	// them are moved (e.g. they were all null). One that was sent empty is left alone.
	if len(comms) == 0 && commsLen > 0 {
		delete(newConfig, goconfig.CommsKey)
	}
	if len(trap) == 0 {
		return
	}
	if given, ok := newConfig[goconfig.TrapKey].(map[string]any); ok {
		for key, value := range trap {
			if _, ok := given[key]; !ok {
				given[key] = value
			}
		}
	} else {
		newConfig[goconfig.TrapKey] = trap
	}
}

// legacyComms is the comms section with the trap settings that older versions of
// Sidekick read from it.
type legacyComms struct {
	goconfig.Comms
	TrapEnabledByDefault bool
	TrapSpecies          map[string]int32
	TrapDuration         time.Duration
	ProtectSpecies       map[string]int32
	ProtectDuration      time.Duration
}

func newLegacyComms(comms goconfig.Comms, trap goconfig.Trap) legacyComms {
	return legacyComms{
		Comms:                comms,
		TrapEnabledByDefault: trap.EnabledByDefault(),
		TrapSpecies:          trap.TargetSpecies,
		TrapDuration:         trap.TrapDuration,
		ProtectSpecies:       trap.ProtectSpecies,
		ProtectDuration:      trap.ProtectDuration,
	}
}
