"use strict";

const $ = (id) => document.getElementById(id);
const labels = {
  queued: "待分析", analyzing: "分析中", analysis_failed: "分析失败", clean: "无需修改",
  manual_review: "待人工核对", awaiting_approval: "待审批", approved: "已批准",
  publish_queued: "待发布", publishing: "发布中", publish_failed: "发布失败",
  draft_opened: "草稿已创建", stale: "下游已更新", superseded: "快照已过期",
  pending: "待检查", blocked: "存在阻塞", ready: "可退役", unavailable: "证据不可用",
  not_applicable: "无退役项", paused: "已暂停", completed: "已完成",
  queued_check: "排队中", in_progress: "运行中", missing: "缺少检查", success: "通过", failure: "失败",
  cancelled: "已取消", skipped: "已跳过", timed_out: "超时",
};
const tones = {
  clean: "good", approved: "good", draft_opened: "good", ready: "good", success: "good",
  manual_review: "warn", awaiting_approval: "warn", stale: "warn", blocked: "warn",
  analysis_failed: "bad", publish_failed: "bad", unavailable: "bad", failure: "bad",
};
let token = "";
let session = 0;
let listRequest = 0;
let detailRequest = 0;
let selected = "";
let page = { items: [] };
let cursors = [""];
let filters = new URLSearchParams();
const migrationID = /^[a-f0-9]{64}$/;

function element(tag, className, content) {
  const node = document.createElement(tag);
  if (className) node.className = className;
  if (content != null) node.textContent = content;
  return node;
}

function button(label, action, { primary = false, disabled = false } = {}) {
  const node = element("button", primary ? "button primary" : "button", label);
  node.type = "button";
  node.disabled = disabled;
  node.addEventListener("click", () => runAction(node, action));
  return node;
}

function link(label, address) {
  try {
    const url = new URL(address);
    if (url.origin !== "https://github.com" || url.username || url.password) return null;
    const node = element("a", "button", label);
    node.href = url.href;
    node.target = "_blank";
    node.rel = "noopener noreferrer";
    return node;
  } catch {
    return null;
  }
}

function status(value) {
  return element("span", "badge " + (tones[value] || ""), labels[value] || value);
}

function date(value) {
  return value ? new Date(value).toLocaleString("zh-CN", { hour12: false }) : "—";
}

function message(node, text = "", error = false) {
  node.textContent = text;
  node.hidden = !text;
  node.classList.toggle("error", error);
}

async function runAction(node, action) {
  const activeSession = session;
  node.disabled = true;
  try {
    await action();
  } catch (error) {
    if (token && session === activeSession) message($("feedback"), error.message, true);
  } finally {
    node.disabled = false;
  }
}

async function api(path, { method = "GET", body, format = "json" } = {}) {
  const url = new URL(path, location.origin);
  if (url.origin !== location.origin) throw new Error("无法访问其他站点的接口。");
  const activeSession = session;
  const headers = { Authorization: "Bearer " + token };
  if (body !== undefined) headers["Content-Type"] = "application/json";
  const response = await fetch(url, { method, headers, redirect: "error",
    body: body === undefined ? undefined : JSON.stringify(body) });
  if (session !== activeSession) throw new Error("会话已结束。");
  if (response.status === 401) {
    signout("审核令牌无效或已变更。");
    throw new Error("审核令牌无效或已变更。");
  }
  if (!response.ok) {
    const error = new Error((await response.text()).trim() || "请求失败。");
    error.status = response.status;
    throw error;
  }
  if (format !== "none") return response[format]();
}

function signout(reason = "") {
  session++;
  token = "";
  selected = "";
  page = { items: [] };
  cursors = [""];
  filters = new URLSearchParams();
  $("workspace").hidden = $("session").hidden = true;
  $("login").hidden = false;
  $("migrations").replaceChildren();
  $("detail").replaceChildren();
  $("filters").reset();
  $("intake-form").reset();
  if ($("intake").open) $("intake").close();
  message($("feedback"));
  message($("login-error"), reason, true);
  $("review-token").value = "";
  $("review-token").focus();
}

function setOptions(select, values, placeholder) {
  const old = select.value;
  select.replaceChildren();
  if (placeholder) select.add(new Option(placeholder, ""));
  for (const value of values) select.add(new Option(value, value));
  if (values.includes(old)) select.value = old;
}

async function loadPage(stack = cursors, target = selected) {
  const request = ++listRequest;
  const activeSession = session;
  const query = new URLSearchParams(filters);
  const cursor = stack.at(-1);
  if (cursor) query.set("cursor", cursor);
  const result = await api("/workspace/migrations?" + query);
  if (listRequest !== request || session !== activeSession) return;
  page = result;
  cursors = stack;
  setOptions($("provider"), page.providers, "所有上游仓库");
  setOptions($("intake-repo"), page.providers);
  $("identity").textContent = page.identity + (page.can_write ? " · 审核员" : " · 只读");
  $("open-intake").hidden = !page.can_write;
  $("open-intake").disabled = !page.github_ready;
  $("open-intake").title = page.github_ready ? "" : "手动导入需要配置 DOCREVIEW_GITHUB_TOKEN";
  $("previous").disabled = cursors.length <= 1;
  $("next").disabled = !page.next_cursor;
  drawList();
  await loadDetail(target || page.items[0]?.id || "");
}

function drawList() {
  const nodes = page.items.map((item) => {
    const row = element("button", "migration-item");
    row.type = "button";
    row.setAttribute("aria-pressed", String(item.id === selected));
    const identity = item.pull_request;
    row.append(element("strong", "", identity.repository + " #" + identity.number));
    row.append(element("span", "meta", identity.head.slice(0, 8) + " · " + date(item.created_at)));
    const badges = element("div", "actions");
    for (const [state, count] of Object.entries(item.job_counts)) {
      const chip = status(state);
      chip.append(" " + count);
      badges.append(chip);
    }
    row.append(badges);
    row.addEventListener("click", () => loadDetail(item.id));
    return row;
  });
  $("migrations").replaceChildren(...(nodes.length ? nodes : [element("p", "empty", "没有匹配的迁移记录。")]));
}

async function loadDetail(id) {
  const request = ++detailRequest;
  const activeSession = session;
  const box = $("detail");
  selected = id;
  drawList();
  if (!id) {
    box.replaceChildren(element("p", "empty", "收到上游 PR 事件或导入 PR 后，可以在这里审核迁移。"));
    return;
  }
  box.replaceChildren(element("p", "empty", "正在读取迁移详情…"));
  try {
    const migration = await api("/migrations/" + id);
    if (request === detailRequest && session === activeSession) drawDetail(migration);
  } catch (error) {
    if (request === detailRequest && session === activeSession) box.replaceChildren(element("p", "feedback error", error.message));
  }
}

function drawDetail(migration) {
  const { id, pull_request: pr, jobs } = migration;
  const box = $("detail");
  const header = element("header", "detail-header");
  const identity = element("div");
  identity.append(element("h2", "", pr.repository + " #" + pr.number),
    element("p", "meta", date(migration.created_at)));
  const revisions = element("div", "revisions");
  for (const [name, value] of [["基准", pr.base], ["变更", pr.head]]) {
    const revision = element("span", "meta", name + " ");
    const code = element("code", "", value.slice(0, 12));
    code.title = value;
    revision.append(code);
    revisions.append(revision);
  }
  identity.append(revisions);
  const controls = element("div", "actions");
  const upstream = link("查看上游 PR", "https://github.com/" + pr.repository + "/pull/" + pr.number);
  if (upstream) controls.append(upstream);
  controls.append(button("下载证据包", () => download("/migrations/" + id + "/evidence", "docreview-" + id + ".zip")));
  header.append(identity, controls);
  if (migration.evidence_expired_at) {
    identity.append(element("p", "meta", "历史报告与补丁已按保留期清理。提交、校验值和审核记录仍可查看。"));
  }

  const stats = element("div", "stats");
  for (const [name, count] of [
    ["扫描任务", jobs.length],
    ["待审批", jobs.filter((job) => job.status === "awaiting_approval").length],
    ["需人工处理", jobs.filter((job) => ["manual_review", "analysis_failed", "publish_failed", "stale"].includes(job.status)).length],
  ]) {
    const stat = element("div", "stat");
    stat.append(element("span", "meta", name), element("strong", "", count));
    stats.append(stat);
  }

  const retirement = element("section", "retirement");
  const retirementHead = element("div", "section-head");
  retirementHead.append(element("h2", "", "旧字段退役"));
  const retirementActions = element("div", "actions");
  const band = element("div");
  const refreshRetirement = async () => {
    const watch = await api(migration.retirement_url).catch((error) => {
      if (error.status === 404) return null;
      throw error;
    });
    drawRetirement(watch, band, retirementActions, migration.retirement_url, refreshRetirement);
  };
  retirementHead.append(retirementActions);
  retirement.append(retirementHead, band);
  refreshRetirement().catch((error) => message(band, error.message, true));
  const tasks = element("section");
  tasks.append(element("h2", "", "仓库任务"));
  const cards = element("div", "jobs");
  cards.append(...jobs.map((job) => drawJob(id, job)));
  tasks.append(cards);
  box.replaceChildren(header, stats, retirement, tasks);
}

function drawRetirement(watch, band, controls, route, reload) {
  band.replaceChildren();
  controls.replaceChildren();
  if (page.can_write && page.github_ready && watch?.state !== "superseded") {
    const name = !watch ? "开始跟踪" : watch.state === "paused" ? "恢复跟踪" : "立即复查";
    controls.append(button(name, async () => {
      await api(route, { method: "POST" });
      await reload();
      message($("feedback"), "退役复查已入队。");
    }));
    if (watch && watch.state !== "paused") controls.append(button("暂停", async () => {
      await api(route, { method: "DELETE" });
      await reload();
      message($("feedback"), "已暂停退役跟踪。");
    }));
  }
  if (!watch) {
    band.append(element("p", "meta", page.github_ready ? "当前快照尚未跟踪。" : "配置 GitHub 令牌后可跟踪下游分支和 CI。"));
    return;
  }
  band.append(status(watch.state), element("p", "meta", [watch.reason,
    watch.checked_at && "上次检查 " + date(watch.checked_at),
    watch.next_check_at && "下次检查 " + date(watch.next_check_at)].filter(Boolean).join(" · ")));
  if (watch.last_report) {
    for (const operation of watch.last_report.unverified_operations || []) {
      band.append(element("p", "meta", "需人工核验退役范围 · " + operation));
    }
    const details = element("details");
    details.append(element("summary", "", "查看下游退役证据"));
    for (const consumer of watch.last_report.consumers || []) {
      const row = element("div", "evidence-row");
      row.append(element("strong", "", consumer.name + " · " + (consumer.revision?.slice(0, 12) || "未取得提交")));
      for (const blocker of consumer.blockers || []) row.append(element("p", "", blocker));
      for (const build of consumer.builds || []) {
        if (build.blockers?.length) {
          const target = build.target;
          const variant = [target.goos + "/" + target.goarch, ...(target.tags || []), target.cgo && "cgo"].filter(Boolean).join(" · ");
          row.append(element("p", "meta", variant + " · " + build.blockers.join("、")));
          for (const operation of build.missing_operations || []) row.append(element("p", "meta", operation));
        }
      }
      if (consumer.checks?.length) row.append(readChecks(consumer.checks));
      details.append(row);
    }
    band.append(details);
  }
  if (watch.history?.length) {
    const history = element("details");
    history.append(element("summary", "", "退役状态历史"));
    for (const event of [...watch.history].reverse()) {
      const row = element("div", "evidence-row");
      row.append(status(event.state), element("p", "meta", [date(event.at), event.actor, event.reason].filter(Boolean).join(" · ")));
      history.append(row);
    }
    band.append(history);
  }
}

function drawJob(id, job) {
  const card = element("article", "job");
  const heading = element("div", "job-heading");
  const title = element("div", "job-title");
  title.append(element("h3", "", job.name), element("span", "meta",
    (job.revision ? job.revision.slice(0, 12) + " · " : "") + "分析 " + job.analysis_attempts + " 次"));
  heading.append(title, status(job.status));
  card.append(heading);
  if (job.error) card.append(element("p", "", job.error));
  const actions = element("div", "actions");
  const inspector = element("div", "evidence");
  inspector.hidden = true;
  let inspection = 0;
  const inspect = (render) => async () => {
    const request = ++inspection;
    inspector.hidden = false;
    inspector.replaceChildren(element("p", "", "正在读取…"));
    try {
      const content = await render();
      if (inspection === request) inspector.replaceChildren(...content);
    } catch (error) {
      if (inspection === request) inspector.replaceChildren(element("p", "feedback error", error.message));
    }
  };
  if (job.report_url) actions.append(button("影响证据", inspect(async () => readReport(await api(job.report_url)))));
  if (job.patch_url) actions.append(button("查看补丁", inspect(async () => {
    const patch = await api(job.patch_url, { format: "text" });
    const panel = element("div", "actions");
    panel.append(button("下载补丁", () => download(job.patch_url, job.name + ".patch", "text")));
    if (page.can_write && job.status === "awaiting_approval") panel.append(button("批准此补丁", async () => {
      try {
        await api("/migrations/" + id + "/jobs/" + encodeURIComponent(job.name) + "/approve", {
          method: "POST", format: "none", body: { revision: job.revision, patch_sha256: job.patch_sha256 },
        });
      } catch (error) {
        if (error.status === 409 && selected === id) await loadDetail(id);
        throw error;
      }
      message($("feedback"), "审批已提交。");
      if (selected === id) await loadPage();
    }, { primary: true }));
    const diff = element("pre");
    const lines = patch.split("\n", 3001);
    for (const line of lines.slice(0, 3000)) {
      const type = { "+": "diff-add", "-": "diff-remove", "@": "diff-hunk" }[line[0]] || "";
      diff.append(element("span", type, line + "\n"));
    }
    const truncated = lines.length > 3000;
    return [element("p", "meta", "SHA-256 " + job.patch_sha256), diff,
      ...(truncated ? [element("p", "meta", "预览显示前 3000 行。下载补丁可查看全文。")] : []), panel];
  })));
  if (job.checks_url) actions.append(button("下游 CI", inspect(async () => {
    const result = await api(job.checks_url);
    return [element("h3", "", result.merged ? "草稿已合并" : result.passed ? "必需检查通过" : "必需检查未通过"),
      element("p", "meta", "下游提交 " + result.revision), readChecks(result.checks)];
  })));
  if (job.audit?.length) actions.append(button("操作记录", inspect(async () => [...job.audit].reverse().map((audit) => {
    const row = element("div", "evidence-row");
    row.append(status(audit.status), element("p", "meta", [date(audit.at), audit.actor, audit.note].filter(Boolean).join(" · ")));
    return row;
  }))));
  const draft = link("下游草稿 PR", job.draft_url);
  if (draft) actions.append(draft);
  if (page.can_write && ["analysis_failed", "publish_failed", "stale"].includes(job.status)) actions.append(button("重试任务", async () => {
    await api("/migrations/" + id + "/jobs/" + encodeURIComponent(job.name) + "/retry", { method: "POST", format: "none" });
    message($("feedback"), "任务已重新入队。");
    if (selected === id) await loadPage();
  }));
  if (actions.childElementCount) card.append(actions);
  card.append(inspector);
  return card;
}

function readChecks(checks) {
  const list = element("div");
  for (const check of checks || []) {
    const row = element("div", "evidence-row job-heading");
    row.append(element("span", "", check.name + " · " + check.app), status(check.conclusion || check.status));
    const run = link("查看运行", check.url);
    if (run) row.append(run);
    list.append(row);
  }
  return list;
}

function readReport(report) {
  const findings = report.findings ?? report.consumers?.flatMap((consumer) => consumer.findings || []) ?? [];
  const nodes = [element("h3", "", "影响证据 · " + findings.length + " 处")];
  for (const finding of findings) {
    const row = element("div", "evidence-row");
    row.append(element("code", "", [finding.file, finding.line].filter(Boolean).join(":")));
    if (finding.operation) row.append(element("p", "meta", finding.operation));
    if (finding.evidence) row.append(element("p", "", finding.evidence));
    for (const change of finding.changes || []) {
      row.append(element("p", "meta", [change.field, change.replacement && "→ " + change.replacement, change.pointer].filter(Boolean).join(" ")));
    }
    nodes.push(row);
  }
  for (const operation of report.unverified_operations || []) {
    nodes.push(element("p", "meta", "需人工核验退役范围 · " + operation));
  }
  for (const warning of report.warnings || []) {
    nodes.push(element("p", "meta", warning));
  }
  const traces = report.trace ?? report.documentation?.trace ?? [];
  if (traces.length) {
    const trace = element("details");
    const modelRequests = report.model_requests ?? report.documentation?.model_requests ?? 0;
    trace.append(element("summary", "", "分析追踪 · 模型调用 " + modelRequests + " 次"));
    for (const entry of traces) {
      const row = element("div", "evidence-row");
      row.append(element("code", "", entry.file + ":" + entry.line));
      row.append(element("p", "meta", [entry.stage, entry.outcome, entry.operation].filter(Boolean).join(" · ")));
      for (const ref of entry.references || []) {
        row.append(element("p", "", ref.file + ":" + ref.line + " · " + ref.quote));
      }
      if (entry.tools?.length) row.append(element("p", "", "工具调用 " + entry.tools.join("、")));
      trace.append(row);
    }
    nodes.push(trace);
  }
  const raw = element("details");
  raw.append(element("summary", "", "查看原始报告"), element("pre", "", JSON.stringify(report, null, 2)));
  nodes.push(raw);
  return nodes;
}

async function download(path, name, format = "blob") {
  const response = await api(path, { format });
  const file = format === "blob" ? response : new Blob([response], { type: "text/x-diff" });
  const url = URL.createObjectURL(file);
  const anchor = element("a");
  anchor.href = url;
  anchor.download = name;
  document.body.append(anchor);
  anchor.click();
  anchor.remove();
  setTimeout(() => URL.revokeObjectURL(url), 5000);
}

$("login-form").addEventListener("submit", async (event) => {
  event.preventDefault();
  const submit = event.currentTarget.querySelector("button");
  submit.disabled = true;
  message($("login-error"));
  token = $("review-token").value.trim();
  $("review-token").value = "";
  const target = location.hash.slice(1);
  try {
    await loadPage([""], migrationID.test(target) ? target : "");
    if (token) {
      $("login").hidden = true;
      $("workspace").hidden = $("session").hidden = false;
    }
  } catch (error) {
    signout(error.message);
  } finally {
    submit.disabled = false;
  }
});

$("signout").addEventListener("click", () => signout());
$("refresh").addEventListener("click", () => runAction($("refresh"), () => loadPage([""])));
$("filters").addEventListener("submit", async (event) => {
  event.preventDefault();
  filters = new URLSearchParams();
  if ($("provider").value) filters.set("provider", $("provider").value);
  if ($("filter-pr").value) filters.set("pr", $("filter-pr").value);
  try {
    await loadPage([""], "");
  } catch (error) {
    if (token) message($("feedback"), error.message, true);
  }
});

async function turnPage(stack) {
  try {
    await loadPage(stack, "");
  } catch (error) {
    if (token) message($("feedback"), error.message, true);
  }
}
$("previous").addEventListener("click", () => turnPage(cursors.slice(0, -1)));
$("next").addEventListener("click", () => turnPage([...cursors, page.next_cursor]));

$("open-intake").addEventListener("click", () => {
  message($("intake-error"));
  $("intake").showModal();
});
$("close-intake").addEventListener("click", () => $("intake").close());
$("intake-form").addEventListener("submit", async (event) => {
  event.preventDefault();
  const submit = event.currentTarget.querySelector("button[type=submit]");
  submit.disabled = true;
  message($("intake-error"));
  try {
    const result = await api("/migrations", {
      method: "POST", body: { repository: $("intake-repo").value, number: Number($("intake-pr").value) },
    });
    $("intake").close();
    $("filters").reset();
    $("intake-pr").value = "";
    filters = new URLSearchParams();
    message($("feedback"), result.created ? "PR 已加入迁移队列。" : "已打开这个 PR 的现有迁移记录。");
    await loadPage([""], result.id);
  } catch (error) {
    if (token) message($($("intake").open ? "intake-error" : "feedback"), error.message, true);
  } finally {
    submit.disabled = false;
  }
});
