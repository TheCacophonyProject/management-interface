package api

import (
	"encoding/json"
	"reflect"
	"testing"
	"time"

	goconfig "github.com/TheCacophonyProject/go-config"
)

func TestMoveLegacyTrapSettings(t *testing.T) {
	for _, test := range []struct {
		name      string
		newConfig string
		want      string
	}{
		{
			name: "as Sidekick sets them",
			newConfig: `{"comms": {"enable": true, "comms-out": "uart", "trap-enabled-by-default": false,
				"trap-species": {"possum": 80}, "trap-duration": "2m0s",
				"protect-species": null, "protect-duration": "5m0s"}}`,
			want: `{"comms": {"enable": true, "comms-out": "uart"},
				"trap": {"default-state": "safe", "target-species": {"possum": 80}, "trap-duration": "2m0s",
				"protect-species": {}, "protect-duration": "5m0s"}}`,
		},
		{
			name:      "only trap settings",
			newConfig: `{"comms": {"trap-enabled-by-default": true}}`,
			want:      `{"trap": {"default-state": "armed"}}`,
		},
		{
			name:      "the trap section wins",
			newConfig: `{"comms": {"trap-duration": "2m"}, "trap": {"trap-duration": "3m", "enabled": true}}`,
			want:      `{"trap": {"trap-duration": "3m", "enabled": true}}`,
		},
		{
			name:      "only null trap durations",
			newConfig: `{"comms": {"trap-duration": null, "protect-duration": null}}`,
			want:      `{}`,
		},
		{
			name:      "null trap duration with other comms settings",
			newConfig: `{"comms": {"enable": true, "trap-duration": null}}`,
			want:      `{"comms": {"enable": true}}`,
		},
		{
			name:      "empty comms section is left alone",
			newConfig: `{"comms": {}}`,
			want:      `{"comms": {}}`,
		},
		{
			name:      "no trap settings",
			newConfig: `{"comms": {"enable": false}, "windows": {"start-recording": "-30m"}}`,
			want:      `{"comms": {"enable": false}, "windows": {"start-recording": "-30m"}}`,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			var newConfig, want map[string]any
			if err := json.Unmarshal([]byte(test.newConfig), &newConfig); err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal([]byte(test.want), &want); err != nil {
				t.Fatal(err)
			}
			moveLegacyTrapSettings(newConfig)
			if !reflect.DeepEqual(newConfig, want) {
				t.Errorf("got %v, want %v", newConfig, want)
			}
		})
	}
}

func TestLegacyComms(t *testing.T) {
	trap := goconfig.DefaultTrap()
	trap.DefaultState = goconfig.TrapSafe
	trap.TargetSpecies = map[string]int32{"possum": 80}
	trap.TrapDuration = 2 * time.Minute
	b, err := json.Marshal(newLegacyComms(goconfig.Comms{Enable: true, CommsOut: "uart"}, trap))
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatal(err)
	}
	// As Sidekick reads them: durations in nanoseconds, species as maps.
	want := map[string]any{
		"Enable": true, "CommsOut": "uart", "Bluetooth": false, "PowerOutput": "", "PowerUpDuration": float64(0),
		"TrapEnabledByDefault": false,
		"TrapSpecies":          map[string]any{"possum": float64(80)},
		"TrapDuration":         float64(2 * time.Minute),
		"ProtectSpecies":       nil,
		"ProtectDuration":      float64(time.Minute),
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}
