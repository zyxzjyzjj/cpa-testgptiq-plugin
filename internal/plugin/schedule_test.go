package plugin

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func scheduledAuth() credential {
	return credential{ID: "account", Name: "account.json", Provider: "codex", Source: credentialSourceFile, AuthIndex: "idx"}
}

func installScheduleHost(t *testing.T, answers []string) *int {
	t.Helper()
	calls, disabled := 0, false
	hostCall = streamHost(func(method string, payload any) (json.RawMessage, error) {
		switch method {
		case "host.auth.list":
			return json.Marshal(map[string]any{"files": []hostAuthFile{{ID: "account", Name: "account.json", Provider: "codex", AuthIndex: "idx", Disabled: disabled}}})
		case "host.auth.models":
			return json.RawMessage(`{"credentials":[{"id":"account","models":["gpt-6.1-sol"]}]}`), nil
		case "host.auth.get":
			return json.RawMessage(`{"name":"account.json","json":{"type":"codex","access_token":"private-test-token","opaque":9007199254740993,"disabled":false}}`), nil
		case "host.auth.save":
			fields := payload.(map[string]any)["json"].(map[string]json.RawMessage)
			if string(fields["access_token"]) != `"private-test-token"` || string(fields["opaque"]) != "9007199254740993" || string(fields["disabled"]) != "true" {
				t.Error("disable did not preserve the latest physical JSON")
			}
			disabled = true
			return json.RawMessage(`{"name":"account.json"}`), nil
		case "host.model.execute_stream":
			if calls >= len(answers) {
				t.Error("unexpected extra evaluation")
				return nil, fmt.Errorf("no fixture")
			}
			answer := answers[calls]
			calls++
			if answer == "network-error" {
				return nil, &EnvelopeError{Code: "rate_limited", HTTPStatus: 429, Message: "quota exhausted"}
			}
			return mockModelResponse(answer), nil
		default:
			return nil, fmt.Errorf("unexpected callback %s", method)
		}
	})
	return &calls
}

func TestScheduledVerdictsAndDisabling(t *testing.T) {
	for _, tc := range []struct {
		name, want string
		answers    []string
		disable    bool
	}{
		{"passing", "passed", []string{"21"}, true},
		{"confirmed wrong", "disabled", []string{"29", "29"}, true},
		{"inconsistent", "passed", []string{"29", "21"}, true},
		{"network", "failed", []string{"network-error"}, true},
		{"incomplete confirmation", "failed", []string{"29", "network-error"}, true},
		{"report only", "wrong", []string{"29", "29"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setupTest(t)
			calls := installScheduleHost(t, tc.answers)
			config := schedule.Config
			config.DisableOnFailure = tc.disable
			runScheduledCredential(context.Background(), scheduledAuth(), config, scheduleGeneration)
			if *calls != len(tc.answers) || len(records.Candies["account"]) != len(tc.answers) {
				t.Fatal("incorrect number of evaluations or records")
			}
			event := schedule.Events[len(schedule.Events)-1]
			if event.Status != tc.want || len(event.RecordIDs) != len(tc.answers) {
				t.Fatalf("event = %+v", event)
			}
			auths, _ := credentials()
			if auths[0].Disabled != (tc.want == "disabled") {
				t.Fatal("account state disagrees with audit event")
			}
			if len(running) != 0 {
				t.Fatal("credential remained busy")
			}
		})
	}
}

func TestScheduledGuards(t *testing.T) {
	for _, guard := range []string{"cancelled", "settings changed", "storage failure", "identity mismatch", "save failure", "runtime not disabled"} {
		t.Run(guard, func(t *testing.T) {
			setupTest(t)
			installScheduleHost(t, []string{"29"})
			baseHost := hostCall
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			saves := 0
			hostCall = func(method string, payload any) (json.RawMessage, error) {
				if method == "host.model.execute_stream" {
					if guard == "cancelled" {
						cancel()
					}
					if guard == "settings changed" {
						mu.Lock()
						scheduleGeneration++
						mu.Unlock()
					}
				}
				if method == "host.auth.get" && guard == "identity mismatch" {
					return json.RawMessage(`{"name":"another.json","json":{"disabled":false}}`), nil
				}
				if method == "host.auth.save" {
					saves++
					if guard == "save failure" {
						return nil, fmt.Errorf("write failed")
					}
					if guard == "runtime not disabled" {
						return json.RawMessage(`{}`), nil
					}
				}
				return baseHost(method, payload)
			}
			if guard == "storage failure" {
				stateLoadError = fmt.Errorf("unreadable history")
			}
			config := schedule.Config
			config.FailureThreshold = 1
			runScheduledCredential(ctx, scheduledAuth(), config, 0)
			for _, e := range schedule.Events {
				if e.Status == "disabled" {
					t.Fatal("guarded operation reported success")
				}
			}
			if guard != "save failure" && guard != "runtime not disabled" && saves != 0 {
				t.Fatal("unsafe account write")
			}
		})
	}
}

func TestScheduleSettingsPersistIndependentlyOfRecords(t *testing.T) {
	setupTest(t)
	config := schedule.Config
	config.IntervalMinutes, config.FailureThreshold = 15, 3
	config.Include, config.Exclude = []string{"account*"}, []string{"excluded*"}
	body, _ := json.Marshal(config)
	if response := scheduleSettingsResponse(body); response.StatusCode != 200 {
		t.Fatalf("save settings: %s", response.Body)
	}
	addScheduleEvent(scheduledAuth(), "passed", "test", []string{"record"})
	if clearRecordsResponse("all").StatusCode != 200 {
		t.Fatal("could not clear records")
	}
	schedule, scheduleLoaded = defaultSchedule(), false
	response := scheduleResponse()
	if response.StatusCode != 200 || schedule.Config.IntervalMinutes != 15 || schedule.Config.FailureThreshold != 3 || len(schedule.Events) != 1 || len(schedule.Config.Include) != 1 {
		t.Fatalf("settings/history did not survive reload: %s", response.Body)
	}
	config.Include = []string{"[invalid"}
	body, _ = json.Marshal(config)
	if scheduleSettingsResponse(body).StatusCode != 400 || schedule.Config.IntervalMinutes != 15 {
		t.Fatal("invalid config changed settings")
	}
	data := []byte(`broken configuration`)
	if err := os.WriteFile(schedulePath(), data, 0o600); err != nil {
		t.Fatal(err)
	}
	scheduleLoaded = false
	scheduleResponse()
	if scheduleLoadError == nil || scheduleSettingsResponse(body).StatusCode == 200 {
		t.Fatal("corrupt config was not protected")
	}
	if got, _ := os.ReadFile(schedulePath()); string(got) != string(data) {
		t.Fatal("corrupt config was overwritten")
	}
}

func TestScheduleLifecycleAndRoundOverlap(t *testing.T) {
	setupTest(t)
	installScheduleHost(t, []string{"21"})
	baseHost := hostCall
	started, release := make(chan struct{}), make(chan struct{})
	hostCall = func(method string, payload any) (json.RawMessage, error) {
		if method == "host.model.execute_stream" {
			close(started)
			<-release
		}
		return baseHost(method, payload)
	}
	schedule.Config.Enabled = true
	schedule.NextRun = time.Now().Add(-time.Hour)
	scheduleLoaded = true
	HandleMethod("plugin.register", nil)
	HandleMethod("plugin.reconfigure", nil)
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("overdue schedule did not start")
	}
	if scheduleRunResponse().StatusCode != 409 {
		t.Fatal("overlapping round accepted")
	}
	// A settings change cancels the previous round before it can mutate an account.
	config := schedule.Config
	config.Enabled = false
	body, _ := json.Marshal(config)
	if scheduleSettingsResponse(body).StatusCode != 200 {
		t.Fatal("could not stop schedule")
	}
	close(release)
	Quiesce()
	if scheduleActive || scheduleLoopRunning || len(running) != 0 {
		t.Fatal("quiesce did not drain background work")
	}
	for _, event := range schedule.Events {
		if event.Status == "disabled" {
			t.Fatal("cancelled round disabled an account")
		}
	}
}

func TestScheduleScope(t *testing.T) {
	setupTest(t)
	var asked atomic.Int32
	hostCall = streamHost(func(method string, _ any) (json.RawMessage, error) {
		switch method {
		case "host.auth.list":
			return json.RawMessage(`{"files":[{"id":"yes","name":"included.json","provider":"codex","auth_index":"1"},{"id":"excluded","name":"exclude.json","provider":"codex","auth_index":"2"},{"id":"off","name":"off.json","provider":"codex","auth_index":"3","disabled":true},{"id":"cooling","name":"cooling.json","provider":"codex","auth_index":"4","unavailable":true},{"id":"other","provider":"claude","auth_index":"5"},{"id":"config","provider":"codex","runtime_only":true},{"id":"unsupported","name":"unsupported.json","provider":"codex","auth_index":"6"}]}`), nil
		case "host.auth.models":
			return json.RawMessage(`{"credentials":[{"id":"unsupported","models":[]}]}`), nil
		case "host.model.execute_stream":
			asked.Add(1)
			return mockModelResponse("21"), nil
		default:
			return nil, fmt.Errorf("unexpected %s", method)
		}
	})
	config := schedule.Config
	config.Exclude = []string{"exclude*"}
	runScheduledInspection(context.Background(), config, 0)
	if asked.Load() != 1 || len(records.Candies["yes"]) != 1 {
		t.Fatal("scope included disabled, cooling, unrelated, excluded or unsupported accounts")
	}
}

func TestModelStreamConcurrencyAndCancellation(t *testing.T) {
	setupTest(t)
	var active, peak atomic.Int32
	gate := make(chan struct{})
	started := make(chan struct{}, 16)
	hostCall = streamHost(func(string, any) (json.RawMessage, error) {
		current := active.Add(1)
		for old := peak.Load(); current > old && !peak.CompareAndSwap(old, current); old = peak.Load() {
		}
		started <- struct{}{}
		<-gate
		active.Add(-1)
		return mockModelResponse("21"), nil
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var workers sync.WaitGroup
	for range 16 {
		workers.Add(1)
		go func() {
			defer workers.Done()
			_, _ = executeResponse(ctx, scheduledAuth(), "m", map[string]any{}, nil)
		}()
	}
	for range 8 {
		select {
		case <-started:
		case <-time.After(3 * time.Second):
			t.Fatal("requests did not fill concurrency slots")
		}
	}
	cancel()
	close(gate)
	workers.Wait()
	if peak.Load() > 8 || len(modelSlots) != 0 || len(started) != 0 {
		t.Fatal("upstream concurrency exceeded limit or cancelled work was executed")
	}
}

func TestStreamSizeGuard(t *testing.T) {
	setupTest(t)
	hostCall = func(string, any) (json.RawMessage, error) {
		return json.Marshal(map[string]any{"payload": []byte("data: " + strings.Repeat("x", 8<<20)), "done": true})
	}
	if _, err := readResponseStream("oversize"); err == nil || !strings.Contains(err.Error(), "8 MiB") {
		t.Fatal("oversized unfinished event was not rejected")
	}
}
