"use strict";
let scheduleView = null;
let scheduleDirty = false;

function scheduleTime(value) {
  return !value || value.startsWith("0001-") ? "未安排" : new Date(value).toLocaleString();
}

function applySchedule(data, force = false) {
  if (!data?.config || !Array.isArray(data.events)) return;
  scheduleView = data;
  if (!scheduleDirty || force) {
    const c = data.config;
    for (const field of ["enabled", "skip_free", "disable_on_failure"]) $("schedule-" + field).checked = !!c[field];
    for (const field of ["interval_minutes", "model", "effort", "failure_threshold", "concurrency", "request_timeout_seconds"]) $("schedule-" + field).value = c[field];
    for (const field of ["include", "exclude"]) $("schedule-" + field).value = (c[field] || []).join("\n");
    scheduleDirty = false;
  }
  renderSchedule();
}

function renderSchedule() {
  if (!scheduleView) return;
  const s = scheduleView;
  $("schedule-status").textContent = s.running ? "巡检进行中" : s.config.enabled ? "已启用" : "已关闭";
  $("schedule-next").textContent = `下次巡检：${scheduleTime(s.next_run)}；最近完成：${scheduleTime(s.last_finished)}${scheduleDirty ? "；设置尚未保存" : ""}`;
  $("schedule-error").textContent = s.storage_error || "";
  $("schedule-error").hidden = !s.storage_error;
  $("schedule-save").disabled = pending || !!s.storage_error;
  $("schedule-run").disabled = pending || s.running || scheduleDirty || !!s.storage_error;
  const labels = { passed: "通过", wrong: "答错", disabled: "已停用", disable_failed: "停用失败", failed: "异常", skipped: "已跳过", completed: "完成", cancelled: "已停止" };
  const events = s.events.slice(-20).reverse();
  $("schedule-history").innerHTML = events.length ? `<table class="schedule-history"><thead><tr><th>时间</th><th>账号</th><th>结果</th><th>说明</th></tr></thead><tbody>${events.map((e) => `<tr><td>${esc(scheduleTime(e.time))}</td><td class="private">${esc(e.name || "本轮巡检")}</td><td>${esc(labels[e.status] || e.status)}</td><td>${esc(e.message)}</td></tr>`).join("")}</tbody></table>` : '<p class="muted">尚无巡检记录。保存设置后可立即巡检，验证当前配置。</p>';
}

function readScheduleForm() {
  const c = {};
  for (const field of ["enabled", "skip_free", "disable_on_failure"]) c[field] = $("schedule-" + field).checked;
  for (const field of ["interval_minutes", "failure_threshold", "concurrency", "request_timeout_seconds"]) c[field] = Number($("schedule-" + field).value);
  for (const field of ["model", "effort"]) c[field] = $("schedule-" + field).value.trim();
  for (const field of ["include", "exclude"]) c[field] = $("schedule-" + field).value.split(/\r?\n/).map((v) => v.trim()).filter(Boolean);
  return c;
}

function initializeSchedule() {
  $("schedule-effort").innerHTML = ["none", "minimal", "low", "medium", "high", "xhigh", "max", "ultra"].map((v) => `<option value="${v}">${v}</option>`).join("");
  $("schedule-form").addEventListener("input", () => { scheduleDirty = true; renderSchedule(); });
  $("schedule-form").addEventListener("change", () => { scheduleDirty = true; renderSchedule(); });
  $("schedule-form").addEventListener("submit", (e) => {
    e.preventDefault();
    update("保存巡检设置失败", async () => {
      const data = await api(BASE + "/schedule", { method: "PUT", body: readScheduleForm() });
      applySchedule(data, true);
      setNotice("flash", "巡检设置已保存。正在运行的旧巡检会停止，后续使用新设置。", "info");
    });
  });
  $("schedule-run").addEventListener("click", () => update("开始巡检失败", async () => {
    const data = await api(BASE + "/schedule/run", { method: "POST" });
    applySchedule(data);
    setNotice("flash", "已按保存的设置开始巡检，关闭页面后仍会继续。", "info");
  }));
}
