package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"time"
)

type settingCase struct {
	name     string
	values   []any
	invalid  any
	software bool
}

// Independent bench expectations, not values generated from the server schema.
var benchSettings = []settingCase{
	{"treble", []any{-6, 0, 6}, 7, false}, {"mid", []any{-6, 0, 6}, -7, false},
	{"bass", []any{-6, 0, 6}, 7, false}, {"balance", []any{-6, 0, 6}, -7, false},
	{"preset_index", []any{0, 1, 2, 3, 4}, 5, false}, {"output", []any{0, 1, 2, 3}, 4, false},
	{"loudness", []any{false, true}, nil, false}, {"night_mode", []any{false, true}, nil, false},
	{"bluetooth_available", []any{false, true}, nil, false}, {"aux_available", []any{false, true}, nil, false},
	{"airplay_available", []any{false, true}, 2, true}, {"airplay_auth_enabled", []any{false, true}, 2, true},
	{"bluetooth_pairable", []any{false, true}, 2, true}, {"cast_available", []any{false, true}, 2, true},
	{"spotify_available", []any{false, true}, 2, true}, {"aux_exclusive", []any{false, true}, 2, true},
	{"volume_automation", []any{0, 37, 100}, 101, true}, {"volume_aes67_mic", []any{0, 37, 100}, -1, true},
	{"volume_phone_ptt", []any{0, 37, 100}, 101, true},
}

func assertSimulation(snapshot map[string]any) {
	if snapshot["backend"] != "simulated" || snapshot["hardware_connected"] != false {
		panic("bench refuses a physical or unidentified backend")
	}
	health := snapshot["health"].(map[string]any)
	for _, name := range []string{"hardware_link", "mcu", "receivers", "audio"} {
		if health[name].(map[string]any)["status"] != "unknown" {
			panic("simulation claimed physical health for " + name)
		}
	}
}

func settingsFlow(client *http.Client, token, base, bridgeMode string) map[string]any {
	initial := request(client, token, "GET", base+"/v1/state", "", 200)
	assertSimulation(initial) // Must pass before any POST, even in a bench process.
	settings := initial["settings"].(map[string]any)
	capabilities := request(client, token, "GET", base+"/v1/capabilities", "", 200)
	legacyCaps := capabilities["fields"].(map[string]any)
	softwareCaps := capabilities["software_fields"].(map[string]any)
	schema := request(client, token, "GET", base+"/v1/schema", "", 200)
	defs := schema["$defs"].(map[string]any)
	enumContains := func(definition, field string) bool {
		values := defs[definition].(map[string]any)["properties"].(map[string]any)["field"].(map[string]any)["enum"].([]any)
		for _, v := range values {
			if v == field {
				return true
			}
		}
		return false
	}
	request(client, "", "GET", base+"/v1/state", "", 401)
	request(client, "", "GET", base+"/healthz", "", 200)
	commands := 0
	run := func(id, field string, value any, want string) {
		encoded, err := json.Marshal(map[string]any{"id": id, "field": field, "value": value})
		check(err)
		request(client, token, "POST", base+"/v1/commands", string(encoded), 202)
		deadline := time.Now().Add(3 * time.Second)
		for {
			command := request(client, token, "GET", base+"/v1/commands/"+id, "", 200)
			if command["status"] == want {
				break
			}
			if command["status"] != "accepted" && command["status"] != "running" {
				panic(fmt.Sprintf("%s: unexpected terminal outcome %v wanted %s", field, command["status"], want))
			}
			if time.Now().After(deadline) {
				panic("setting command exceeded bench deadline")
			}
			time.Sleep(time.Millisecond)
		}
		commands++
	}
	for _, tc := range benchSettings {
		original, ok := settings[tc.name].(map[string]any)
		if !ok {
			panic("missing setting " + tc.name)
		}
		if !enumContains("submit", tc.name) || !enumContains("command", tc.name) {
			panic("accepted control omitted by API schema: " + tc.name)
		}
		if tc.software {
			cap, ok := softwareCaps[tc.name].(map[string]any)
			if !ok || cap["scope"] != "daemon_policy" || cap["physical_effect_verified"] != false {
				panic("software policy advertised as physical feature")
			}
		} else if _, ok := legacyCaps[tc.name]; !ok {
			panic("missing legacy capability " + tc.name)
		}
		want := "confirmed"
		fresh := true
		if bridgeMode != "none" && !tc.software {
			want = "outcome_unknown"
			fresh = false
		}
		values := append(append([]any{}, tc.values...), original["reported"])
		for i, v := range values {
			id := fmt.Sprintf("bench_%s_%d", tc.name, i)
			run(id, tc.name, v, want)
			state := request(client, token, "GET", base+"/v1/state", "", 200)
			assertSimulation(state)
			setting := state["settings"].(map[string]any)[tc.name].(map[string]any)
			encoded, _ := json.Marshal(v)
			var normalized any
			check(json.Unmarshal(encoded, &normalized))
			if !reflect.DeepEqual(setting["reported"], normalized) || setting["fresh"] != fresh {
				panic("setting readback/freshness mismatch: " + tc.name)
			}
		}
		bad, _ := json.Marshal(map[string]any{"id": "bad_" + tc.name, "field": tc.name, "value": tc.invalid})
		request(client, token, "POST", base+"/v1/commands", string(bad), 400)
	}
	// Existing endpoint permits password replacement, not clearing. Test an
	// ephemeral secret and confirm it is absent from public state/schema/caps.
	secret := "RamTrialOnlyPasswordFixture"
	request(client, token, "POST", base+"/v1/airplay/password", `{"password":"`+secret+`"}`, 200)
	state := request(client, token, "GET", base+"/v1/state", "", 200)
	assertSimulation(state)
	if state["settings"].(map[string]any)["airplay_password_set"].(map[string]any)["reported"] != true {
		panic("password receipt missing")
	}
	for _, body := range []map[string]any{state, schema, capabilities} {
		raw, _ := json.Marshal(body)
		if strings.Contains(string(raw), secret) {
			panic("password leaked into public API")
		}
	}
	request(client, token, "POST", base+"/v1/airplay/password", `{"password":"x"}`, 400)
	request(client, token, "POST", base+"/v1/commands", `{"id":"unknown","field":"factory_reset","value":true}`, 400)
	request(client, token, "POST", base+"/v1/commands", `{"id":"readonly","field":"airplay_password_set","value":true}`, 400)
	return map[string]any{"writable_fields": len(benchSettings), "completed_setting_commands": commands, "invalid_values_rejected": len(benchSettings), "settings_restored_in_fixture": true, "password_write_only": true, "physical_effects_tested": false}
}
