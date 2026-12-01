package plugin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// Schedule settings and audit history live separately from clearable test records.
type scheduleConfig struct {
	Enabled               bool     `json:"enabled"`
	IntervalMinutes       int      `json:"interval_minutes"`
	Model                 string   `json:"model"`
	Effort                string   `json:"effort"`
	Include               []string `json:"include"`
	Exclude               []string `json:"exclude"`
	SkipFree              bool     `json:"skip_free"`
	DisableOnFailure      bool     `json:"disable_on_failure"`
	FailureThreshold      int      `json:"failure_threshold"`
	Concurrency           int      `json:"concurrency"`
	RequestTimeoutSeconds int      `json:"request_timeout_seconds"`
}

type scheduleEvent struct {
	Time         time.Time `json:"time"`
	CredentialID string    `json:"credential_id,omitempty"`
	Name         string    `json:"name,omitempty"`
	Status       string    `json:"status"`
	Message      string    `json:"message"`
	RecordIDs    []string  `json:"record_ids,omitempty"`
}

type scheduleState struct {
	Config       scheduleConfig  `json:"config"`
	NextRun      time.Time       `json:"next_run,omitempty"`
	LastStarted  time.Time       `json:"last_started,omitempty"`
	LastFinished time.Time       `json:"last_finished,omitempty"`
	Events       []scheduleEvent `json:"events"`
}

func defaultSchedule() scheduleState {
	return scheduleState{Config: scheduleConfig{
		IntervalMinutes: 360, Model: "gpt-6.1-sol", Effort: "low", Include: []string{}, Exclude: []string{},
		DisableOnFailure: true, FailureThreshold: 2, Concurrency: 2, RequestTimeoutSeconds: 180,
	}, Events: []scheduleEvent{}}
}

var (
	schedule             = defaultSchedule()
	scheduleLoaded       bool
	scheduleLoadError    error
	scheduleStorageError string
	scheduleLoopRunning  bool
	scheduleActive       bool
	scheduleCancel       context.CancelFunc
	scheduleGeneration   uint64
	scheduleWake         = make(chan struct{}, 1)
	// Serialize changes to settings against the final account mutation.
	scheduleActionMu sync.Mutex
)

func validateSchedule(c scheduleConfig) error {
	if c.IntervalMinutes < 5 || c.IntervalMinutes > 10080 {
		return fmt.Errorf("巡检间隔须为 5–10080 分钟")
	}
	if !validModelName(c.Model, true) {
		return fmt.Errorf("请选择有效的测试模型")
	}
	switch c.Effort {
	case "none", "minimal", "low", "medium", "high", "xhigh", "max", "ultra":
	default:
		return fmt.Errorf("无效的推理强度")
	}
	if c.FailureThreshold < 1 || c.FailureThreshold > 5 || c.Concurrency < 1 || c.Concurrency > 8 || c.RequestTimeoutSeconds < 30 || c.RequestTimeoutSeconds > 600 {
		return fmt.Errorf("连续答错次数须为 1–5，并发数须为 1–8，超时须为 30–600 秒")
	}
	if len(c.Include)+len(c.Exclude) > 200 {
		return fmt.Errorf("账号范围规则过多")
	}
	for _, patterns := range [][]string{c.Include, c.Exclude} {
		for _, pattern := range patterns {
			if len(pattern) > 512 || strings.TrimSpace(pattern) == "" {
				return fmt.Errorf("账号范围规则无效")
			}
			if _, err := path.Match(pattern, ""); err != nil {
				return fmt.Errorf("账号范围规则无效：%s", pattern)
			}
		}
	}
	return nil
}

func schedulePath() string { return strings.TrimSuffix(statePath, ".json") + "-schedule.json" }

// Caller holds mu. Invalid files remain untouched and cannot enable the scheduler.
func loadScheduleLocked() {
	if scheduleLoaded {
		return
	}
	scheduleLoaded = true
	data, err := os.ReadFile(schedulePath())
	if errors.Is(err, os.ErrNotExist) {
		return
	}
	next := defaultSchedule()
	if err == nil {
		err = json.Unmarshal(data, &next)
	}
	if err == nil {
		err = validateSchedule(next.Config)
	}
	if err != nil {
		scheduleLoadError = fmt.Errorf("定时巡检配置读取失败，已暂停巡检并保留原文件：%w", err)
		scheduleStorageError = scheduleLoadError.Error()
		return
	}
	next.Events = append([]scheduleEvent{}, next.Events[max(0, len(next.Events)-100):]...)
	schedule = next
}

func saveScheduleLocked() error {
	if scheduleLoadError != nil {
		return scheduleLoadError
	}
	data, err := json.Marshal(schedule)
	if err == nil {
		err = os.MkdirAll(filepath.Dir(schedulePath()), 0o700)
	}
	tmp := schedulePath() + ".tmp"
	defer os.Remove(tmp)
	if err == nil {
		err = os.WriteFile(tmp, data, 0o600)
	}
	if err == nil {
		err = os.Rename(tmp, schedulePath())
	}
	scheduleStorageError = ""
	if err != nil {
		scheduleStorageError = "定时巡检配置保存失败：" + err.Error()
	}
	return err
}

func scheduleResponse() managementResponse {
	mu.Lock()
	defer mu.Unlock()
	loadScheduleLocked()
	return scheduleResponseLocked()
}

func scheduleResponseLocked() managementResponse {
	return jsonResponse(http.StatusOK, map[string]any{
		"config": schedule.Config, "next_run": schedule.NextRun, "last_started": schedule.LastStarted,
		"last_finished": schedule.LastFinished, "running": scheduleActive, "events": schedule.Events,
		"storage_error": scheduleStorageError,
	})
}

func scheduleSettingsResponse(body []byte) managementResponse {
	var config scheduleConfig
	if len(body) > 128*1024 || json.Unmarshal(body, &config) != nil {
		return jsonError(http.StatusBadRequest, "请求格式错误")
	}
	config.Model, config.Effort = strings.TrimSpace(config.Model), strings.TrimSpace(config.Effort)
	if err := validateSchedule(config); err != nil {
		return jsonError(http.StatusBadRequest, err.Error())
	}
	scheduleActionMu.Lock()
	defer scheduleActionMu.Unlock()
	mu.Lock()
	defer mu.Unlock()
	loadScheduleLocked()
	if runCtx.Err() != nil {
		return jsonError(http.StatusServiceUnavailable, "插件正在停止")
	}
	previous := schedule
	schedule.Config = config
	schedule.NextRun = time.Time{}
	if config.Enabled {
		schedule.NextRun = time.Now().Add(time.Duration(config.IntervalMinutes) * time.Minute).UTC()
	}
	if err := saveScheduleLocked(); err != nil {
		schedule = previous
		return jsonError(http.StatusInternalServerError, scheduleStorageError)
	}
	scheduleGeneration++
	if scheduleCancel != nil {
		scheduleCancel()
	}
	ensureScheduleLoopLocked()
	wakeScheduleLocked()
	return scheduleResponseLocked()
}

func wakeScheduleLocked() {
	select {
	case scheduleWake <- struct{}{}:
	default:
	}
}

func ensureScheduleLoopLocked() {
	if scheduleLoopRunning || !schedule.Config.Enabled || scheduleLoadError != nil || runCtx.Err() != nil {
		return
	}
	scheduleLoopRunning = true
	ctx := runCtx
	tasks.Add(1)
	go func() {
		defer tasks.Done()
		defer func() {
			if recover() != nil {
				addScheduleEvent(credential{}, "failed", "后台巡检异常，请检查 CPA 日志", nil)
			}
		}()
		defer func() {
			mu.Lock()
			scheduleLoopRunning = false
			ensureScheduleLoopLocked()
			mu.Unlock()
		}()
		for {
			mu.Lock()
			if !schedule.Config.Enabled || ctx.Err() != nil {
				mu.Unlock()
				return
			}
			delay := time.Until(schedule.NextRun)
			if scheduleActive || delay > time.Minute {
				delay = time.Minute
			}
			if delay <= 0 {
				_ = startScheduleRoundLocked(time.Now())
				delay = time.Minute
			}
			mu.Unlock()
			timer := time.NewTimer(delay)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-scheduleWake:
				timer.Stop()
			case <-timer.C:
			}
		}
	}()
}

// Manual runs use the saved settings even when the timer is off.
func scheduleRunResponse() managementResponse {
	mu.Lock()
	defer mu.Unlock()
	loadScheduleLocked()
	if scheduleActive {
		return jsonError(http.StatusConflict, "已有一轮巡检正在运行")
	}
	if err := startScheduleRoundLocked(time.Now()); err != nil {
		return jsonError(http.StatusServiceUnavailable, err.Error())
	}
	return scheduleResponseLocked()
}

func startScheduleRoundLocked(now time.Time) error {
	if scheduleActive || runCtx.Err() != nil {
		return fmt.Errorf("巡检正在运行或插件正在停止")
	}
	if err := validateSchedule(schedule.Config); err != nil {
		return err
	}
	previous := schedule
	schedule.LastStarted = now.UTC()
	if schedule.Config.Enabled {
		schedule.NextRun = now.Add(time.Duration(schedule.Config.IntervalMinutes) * time.Minute).UTC()
	}
	if err := saveScheduleLocked(); err != nil {
		schedule = previous
		return err
	}
	config, generation := schedule.Config, scheduleGeneration
	ctx, cancel := context.WithCancel(runCtx)
	scheduleActive, scheduleCancel = true, cancel
	tasks.Add(1)
	go func() {
		defer tasks.Done()
		defer func() {
			if recover() != nil {
				addScheduleEvent(credential{}, "failed", "后台巡检异常，请检查 CPA 日志", nil)
			}
		}()
		defer func() {
			cancel()
			mu.Lock()
			defer mu.Unlock()
			scheduleActive, scheduleCancel = false, nil
			schedule.LastFinished = time.Now().UTC()
			if schedule.Config.Enabled && generation == scheduleGeneration {
				schedule.NextRun = time.Now().Add(time.Duration(config.IntervalMinutes) * time.Minute).UTC()
			}
			_ = saveScheduleLocked()
			wakeScheduleLocked()
		}()
		runScheduledInspection(ctx, config, generation)
	}()
	return nil
}

func addScheduleEvent(auth credential, status, message string, recordIDs []string) {
	mu.Lock()
	defer mu.Unlock()
	schedule.Events = append(schedule.Events, scheduleEvent{
		Time: time.Now().UTC(), CredentialID: auth.ID, Name: auth.Name, Status: status, Message: message, RecordIDs: recordIDs,
	})
	schedule.Events = schedule.Events[max(0, len(schedule.Events)-100):]
	_ = saveScheduleLocked()
}

func runScheduledInspection(ctx context.Context, config scheduleConfig, generation uint64) {
	auths, err := credentials()
	if err != nil {
		addScheduleEvent(credential{}, "failed", err.Error(), nil)
		return
	}
	// Fetch model support once per round, rather than once per credential or UI poll.
	catalog := map[string][]string{}
	if raw, err := hostCall("host.auth.models", map[string]any{}); err == nil {
		var list struct {
			Credentials []struct {
				ID     string   `json:"id"`
				Models []string `json:"models"`
			} `json:"credentials"`
		}
		if json.Unmarshal(raw, &list) == nil {
			for _, auth := range list.Credentials {
				catalog[auth.ID] = auth.Models
			}
		}
	}
	queue := make(chan credential)
	var workers sync.WaitGroup
	for range config.Concurrency {
		workers.Add(1)
		go func() {
			defer workers.Done()
			for auth := range queue {
				if ctx.Err() == nil {
					runScheduledCredential(ctx, auth, config, generation)
				}
			}
		}()
	}
	count := 0
	for _, auth := range auths {
		if ctx.Err() != nil {
			break
		}
		if auth.Source != credentialSourceFile || auth.Provider != "codex" || auth.AuthIndex == "" ||
			auth.Disabled || auth.Unavailable || (len(config.Include) > 0 && !matchesAny(auth, config.Include)) || matchesAny(auth, config.Exclude) {
			continue
		}
		if config.SkipFree && strings.EqualFold(enrichCodexCredential(auth).PlanType, "free") {
			continue
		}
		if known, supported := credentialSupportsModel(catalog, auth.ID, config.Model); known && !supported {
			addScheduleEvent(auth, "skipped", "凭证不支持所选模型", nil)
			continue
		}
		select {
		case queue <- auth:
			count++
		case <-ctx.Done():
		}
	}
	close(queue)
	workers.Wait()
	status, message := "completed", fmt.Sprintf("本轮巡检完成，已处理 %d 个候选账号", count)
	if ctx.Err() != nil {
		status, message = "cancelled", "本轮巡检已停止（设置变更或插件停止）"
	}
	addScheduleEvent(credential{}, status, message, nil)
}

func runScheduledCredential(ctx context.Context, auth credential, config scheduleConfig, generation uint64) {
	defer func() {
		if recover() != nil {
			addScheduleEvent(auth, "failed", "后台巡检异常，已停止此账号的巡检，请检查 CPA 日志", nil)
		}
	}()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	mu.Lock()
	if running[auth.ID] != nil || ctx.Err() != nil {
		mu.Unlock()
		addScheduleEvent(auth, "skipped", "账号正在测试，已跳过", nil)
		return
	}
	p := &progress{Test: "candy", Model: config.Model, Total: config.FailureThreshold, Scheduled: true, cancel: cancel}
	running[auth.ID] = p
	mu.Unlock()
	defer func() { mu.Lock(); delete(running, auth.ID); mu.Unlock() }()
	ids := []string{}
	for range config.FailureThreshold {
		if ctx.Err() != nil {
			return
		}
		// Bound the whole evaluation including plugin retries, not each retry separately.
		attemptCtx, stop := context.WithTimeout(ctx, time.Duration(config.RequestTimeoutSeconds)*time.Second)
		r := evaluateCandy(attemptCtx, auth, config.Model, config.Effort)
		stop()
		if ctx.Err() != nil {
			return
		}
		mu.Lock()
		records.Candies.add(auth.ID, r)
		p.Done++
		err := saveStateLocked()
		mu.Unlock()
		ids = append(ids, r.ID)
		if err != nil {
			addScheduleEvent(auth, "failed", "测试记录保存失败，未停用账号", ids)
			return
		}
		if r.Status != "wrong" {
			status, message := "passed", "糖果测试通过"
			if r.Status != "correct" {
				status, message = "failed", "测试请求异常，未停用账号："+r.Error
			}
			addScheduleEvent(auth, status, message, ids)
			return
		}
	}
	if !config.DisableOnFailure {
		addScheduleEvent(auth, "wrong", fmt.Sprintf("连续 %d 次答错，自动停用未开启", config.FailureThreshold), ids)
		return
	}
	scheduleActionMu.Lock()
	defer scheduleActionMu.Unlock()
	mu.Lock()
	valid := generation == scheduleGeneration && ctx.Err() == nil
	mu.Unlock()
	if !valid {
		return
	}
	if err := disableScheduledCredential(auth); err != nil {
		addScheduleEvent(auth, "disable_failed", err.Error(), ids)
		return
	}
	addScheduleEvent(auth, "disabled", fmt.Sprintf("连续 %d 次答错，已停用账号；请人工检查后重新启用", config.FailureThreshold), ids)
}

// Read the latest physical JSON immediately before saving, preserving all unknown fields and tokens.
// Only file-backed Codex credentials are eligible; config-backed providers are never rewritten.
func disableScheduledCredential(auth credential) error {
	if auth.Source != credentialSourceFile || auth.Provider != "codex" || auth.AuthIndex == "" {
		return fmt.Errorf("此账号不支持自动停用")
	}
	raw, err := hostCall("host.auth.get", map[string]string{"auth_index": auth.AuthIndex})
	var file struct {
		Name string                     `json:"name"`
		JSON map[string]json.RawMessage `json:"json"`
	}
	if err != nil || json.Unmarshal(raw, &file) != nil || file.JSON == nil || file.Name != auth.Name ||
		path.Base(file.Name) != file.Name || strings.Contains(file.Name, "\\") || !strings.HasSuffix(file.Name, ".json") {
		return fmt.Errorf("无法确认认证文件身份，未停用账号")
	}
	file.JSON["disabled"] = json.RawMessage(`true`)
	if _, err = hostCall("host.auth.save", map[string]any{"name": file.Name, "json": file.JSON}); err != nil {
		return fmt.Errorf("停用账号保存失败，请在 CPA 检查账号状态")
	}
	auths, err := credentials()
	if err != nil {
		return fmt.Errorf("停用后的账号状态无法确认，请在 CPA 检查")
	}
	for _, current := range auths {
		if current.ID == auth.ID && current.Disabled {
			return nil
		}
	}
	return fmt.Errorf("CPA 未确认账号已停用，请检查认证文件与运行状态")
}
