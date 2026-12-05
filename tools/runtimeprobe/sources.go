package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"speakerplatform/internal/control"
)

func sourceFlow(client *http.Client, token, base string) []string {
	req, err := http.NewRequest("GET", base+"/v1/events", nil)
	check(err)
	req.Header.Set("Authorization", "Bearer "+token)
	response, err := client.Do(req)
	check(err)
	defer response.Body.Close()
	if response.StatusCode != 200 {
		panic("source client could not subscribe")
	}
	reader := bufio.NewReader(response.Body)
	lastRevision := uint64(0)
	next := func() control.Event {
		for {
			line, err := reader.ReadString('\n')
			check(err)
			if !strings.HasPrefix(line, "data: ") {
				continue
			}
			var event control.Event
			check(json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &event))
			if event.Snapshot.HardwareConnected || event.Snapshot.Health.Receivers.Status != "unknown" || event.Snapshot.Health.Audio.Status != "unknown" {
				panic("source model became physical health")
			}
			if event.Type != "snapshot" && event.Snapshot.Revision <= lastRevision {
				panic("source client event revision regressed")
			}
			lastRevision = event.Snapshot.Revision
			return event
		}
	}
	if next().Type != "snapshot" {
		panic("source stream missing initial state")
	}
	idleBarrier := false
	run := func(id, body, want string) control.Event {
		request(client, token, "POST", base+"/v1/source-commands", body, 202)
		for range 64 {
			event := next()
			if event.Type == "source" && event.Snapshot.Source.Policy.Phase == "starting" && event.Snapshot.Source.Policy.OutputKnown && event.Snapshot.Source.Reported == "none" {
				idleBarrier = true
			}
			if event.SourceCommand != nil && event.SourceCommand.ID == id {
				status := event.SourceCommand.Status
				if status == "accepted" || status == "running" {
					continue
				}
				if status != want {
					panic(fmt.Sprintf("source command %s returned %s wanted %s", id, status, want))
				}
				stored := request(client, token, "GET", base+"/v1/source-commands/"+id, "", 200)
				if stored["status"] != want {
					panic("source status disagrees with event")
				}
				return event
			}
		}
		panic("source command terminal event missing")
	}
	run("not_ready", `{"id":"not_ready","operation":"select","source":"airplay","session_id":"phone"}`, "failed")
	idle := run("source_ready", `{"id":"source_ready","operation":"reconcile"}`, "confirmed")
	if idle.Snapshot.Source.Reported != "none" || !idle.Snapshot.Source.Fresh {
		panic("source probe did not establish modeled idle")
	}
	first := run("phone", `{"id":"phone","operation":"select","source":"airplay","session_id":"phone"}`, "confirmed")
	if first.Snapshot.Source.Reported != "airplay" || !first.Snapshot.Source.Fresh {
		panic("source client missing modeled active source")
	}
	oldLease := first.Snapshot.Source.Policy.Active.Ticket
	busy := run("busy", `{"id":"busy","operation":"select","source":"cast","session_id":"tv"}`, "failed")
	if busy.Snapshot.Source.Policy.Active.Ticket != oldLease {
		panic("implicit takeover changed output")
	}
	castBody := `{"id":"cast","operation":"select","source":"cast","session_id":"tv","takeover":true}`
	cast := run("cast", castBody, "confirmed")
	if cast.Snapshot.Source.Reported != "cast" || !idleBarrier {
		panic("handover skipped verified modeled idle")
	}
	lease := cast.Snapshot.Source.Policy.Active.Ticket
	replay := request(client, token, "POST", base+"/v1/source-commands", castBody, 200)
	if replay["replayed"] != true {
		panic("source request replay dispatched again")
	}
	state := request(client, token, "GET", base+"/v1/state", "", 200)
	var after control.Snapshot
	data, err := json.Marshal(state)
	check(err)
	check(json.Unmarshal(data, &after))
	if after.Source.Policy.Active.Ticket != lease {
		panic("source replay restarted receiver")
	}
	request(client, token, "POST", base+"/v1/source-commands", `{"id":"role","operation":"select","source":"cast","session_id":"tv","priority":3}`, 400)
	body, err := json.Marshal(map[string]any{"id": "release", "operation": "release", "lease": lease})
	check(err)
	released := run("release", string(body), "confirmed")
	if released.Snapshot.Source.Policy.Active != nil || released.Snapshot.Source.Reported != "none" || !released.Snapshot.Source.Fresh {
		panic("source release did not publish modeled idle")
	}
	return []string{"admission_requires_verified_idle", "sse_source_lifecycle", "explicit_takeover_and_idle_barrier", "source_request_replay", "client_priority_escalation_rejected", "release_returns_modeled_idle"}
}
