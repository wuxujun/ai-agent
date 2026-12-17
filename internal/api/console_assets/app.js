(() => {
  "use strict";

  const view = document.getElementById("view");
  const nav = document.getElementById("nav");
  const account = document.getElementById("account");
  const notice = document.getElementById("notice");
  const state = {
    session: null, timer: null, stream: null, liveRefreshTimer: null, liveVisibility: null, renderID: 0, refreshPending: false,
    taskStatus: "", taskSession: "", taskCursor: "", taskHistory: [], taskPage: 1,
    traceCursor: "", traceHistory: [], tracePage: 1,
    traceSearch: "", traceErrors: false, traceRole: "", currentTaskID: "",
    traceExpanded: new Set(), traceInnerScroll: new Map(), taskDetailRequest: 0, taskDetailLoading: false,
    approvalStatus: "pending", approvalCursor: "", approvalHistory: [],
    promptInitPending: false, promptInitMessage: "", promptStatus: null, promptStatusRequest: 0,
  };

  function el(tag, className = "", value = "") {
    const node = document.createElement(tag);
    if (className) node.className = className;
    if (value !== "") node.textContent = String(value);
    return node;
  }

  function button(label, className, action) {
    const node = el("button", `button ${className}`, label);
    node.type = "button";
    node.addEventListener("click", action);
    return node;
  }

  function link(label, href, className = "") {
    const node = el("a", className, label);
    node.href = href;
    return node;
  }

  function append(parent, ...children) {
    parent.append(...children.filter(Boolean));
    return parent;
  }

  function flash(message, isError = false) {
    notice.textContent = message;
    notice.className = `notice${isError ? " error" : ""}`;
    notice.hidden = false;
    clearTimeout(flash.timeout);
    flash.timeout = setTimeout(() => { notice.hidden = true; }, 6000);
  }

  async function api(path, options = {}) {
    const session = state.session;
    const method = options.method || "GET";
    const headers = { ...(options.headers || {}) };
    if (options.body !== undefined) headers["Content-Type"] = "application/json";
    if (![/^GET$/, /^HEAD$/, /^OPTIONS$/].some(pattern => pattern.test(method)) && state.session?.csrf_token) {
      headers["X-Console-CSRF"] = state.session.csrf_token;
    }
    let response;
    try {
      response = await fetch(path, {
        method, credentials: "same-origin", headers,
        body: options.body === undefined ? undefined : JSON.stringify(options.body),
        cache: "no-store",
      });
    } catch (error) {
      throw new Error("网络连接失败，请稍后重试。");
    }
    const raw = await response.text();
    let data = null;
    try { data = raw ? JSON.parse(raw) : null; } catch { /* Keep status when a proxy returns non-JSON. */ }
    if (!response.ok) {
      if (response.status === 401 && path !== "/console/session" && state.session === session) showLogin();
      const error = new Error(data?.error || `请求失败（HTTP ${response.status}）`);
      error.status = response.status;
      error.code = data?.code;
      error.state = data?.state;
      error.processed = data?.processed;
      throw error;
    }
    return data;
  }

  function stopLive() {
    if (state.timer) clearInterval(state.timer);
    if (state.stream) state.stream.close();
    if (state.liveRefreshTimer) clearTimeout(state.liveRefreshTimer);
    if (state.liveVisibility) document.removeEventListener("visibilitychange", state.liveVisibility);
    state.liveRefreshTimer = null; state.liveVisibility = null;
    state.timer = null;
    state.stream = null;
    state.refreshPending = false;
  }

  function setAccount() {
    account.replaceChildren();
    nav.hidden = !state.session;
    if (!state.session) {
      updatePromptControls();
      return;
    }
    const navigation = el("div", "account-menu");
    const panel = el("div", "account-menu-panel");
    panel.id = "account-navigation";
    panel.hidden = true;
    const toggle = button("导航", "quiet", () => {
      panel.hidden = !panel.hidden;
      toggle.setAttribute("aria-expanded", String(!panel.hidden));
    });
    toggle.setAttribute("aria-expanded", "false");
    toggle.setAttribute("aria-controls", panel.id);
    const promptLink = link("Prompt 管理", "#/prompts");
    promptLink.id = "account-prompt-link";
    append(panel, link("会话模式", "/web/"), link("任务管理", "#/tasks"), link("审批待办", "#/approvals"), promptLink, link("新建任务", "#/tasks/new"));
    panel.addEventListener("click", event => {
      if (event.target.closest("a")) closeAccountNavigation();
    });
    append(navigation, toggle, panel);
    append(account, el("span", "mono account-tenant", state.session.tenant_id), link("设置", "#/settings", "button quiet"), navigation, button("退出", "quiet", async () => {
      try { await api("/console/session", { method: "DELETE" }); } catch (error) { flash(error.message, true); }
      state.session = null;
      showLogin();
    }));
    updatePromptControls();
  }

  function updatePromptControls() {
    const enabled = Boolean(state.session && state.promptStatus?.enabled);
    nav.querySelector('[data-nav="prompts"]').hidden = !enabled;
    for (const id of ["account-prompt-link", "settings-prompt-link"]) {
      const promptLink = document.getElementById(id);
      if (promptLink) promptLink.hidden = !enabled;
    }
    const statusNode = document.getElementById("tenant-prompt-status");
    if (!statusNode) return;
    const status = state.promptStatus;
    const messages = {
      not_initialized: "当前租户尚未初始化。",
      no_team_prompts: "当前租户可用的 Team 中没有已命名的 Prompt。",
      langfuse_unavailable: "Langfuse 尚未启用或配置不可用。",
      team_configuration_unavailable: "当前 Team 配置不可用。",
      state_unavailable: "暂时无法读取初始化状态。",
    };
    statusNode.textContent = enabled
      ? `已开通 · 上次完成于 ${formatTime(status.initialized_at)} · 已处理 ${status.processed} 个 Prompt`
      : messages[status?.state] || "正在检查初始化状态…";
  }

  async function refreshPromptStatus() {
    const session = state.session;
    if (!session) return;
    const request = ++state.promptStatusRequest;
    let status;
    try {
      status = await api("/api/tenant/prompt/status");
    } catch (error) {
      status = { enabled: false, state: error.state || "state_unavailable" };
    }
    if (state.session !== session || request !== state.promptStatusRequest) return;
    state.promptStatus = status;
    updatePromptControls();
  }

  function closeAccountNavigation({ restoreFocus = false } = {}) {
    const panel = document.getElementById("account-navigation");
    if (!panel || panel.hidden) return;
    panel.hidden = true;
    const toggle = account.querySelector('[aria-controls="account-navigation"]');
    toggle.setAttribute("aria-expanded", "false");
    if (restoreFocus) toggle.focus();
  }

  function defaultRoute() {
    try {
      return localStorage.getItem("console.defaultRoute") === "/approvals" ? "/approvals" : "/tasks";
    } catch { return "/tasks"; }
  }

  function renderSettings() {
    view.replaceChildren(pageHead("Settings", "设置"));
    const session = section("当前会话");
    addKV(session, [["租户", state.session.tenant_id], ["会话到期时间", formatTime(state.session.expires_at)]]);
    const preferences = section("浏览偏好");
    const form = el("form");
    const wrap = el("div", "field");
    const label = el("label", "", "默认首页");
    label.htmlFor = "default-route";
    const select = el("select");
    select.id = "default-route";
    for (const [value, title] of [["/tasks", "任务管理"], ["/approvals", "审批待办"]]) {
      const option = el("option", "", title);
      option.value = value;
      select.append(option);
    }
    select.value = defaultRoute();
    const help = el("span", "help", "仅保存在当前浏览器，下次从 Console 入口登录时生效。");
    help.id = "default-route-help";
    select.setAttribute("aria-describedby", help.id);
    append(wrap, label, select, help);
    const save = el("button", "button primary", "保存设置");
    save.type = "submit";
    append(form, wrap, save);
    form.addEventListener("submit", event => {
      event.preventDefault();
      try {
        localStorage.setItem("console.defaultRoute", select.value);
        flash("设置已保存。");
      } catch { flash("当前浏览器无法保存设置，请检查存储权限。", true); }
    });
    preferences.append(form);
    const prompts = section("租户 Prompt Team 初始化");
    prompts.append(el("p", "subtle", "为当前租户获准使用的 Team 创建独立 Prompt 副本，后续任务优先使用租户副本。仅创建缺失内容，保留已有租户 Prompt。需要启用 Langfuse Prompt 管理。"));
    const statusNode = el("p", "subtle");
    statusNode.id = "tenant-prompt-status";
    const result = el("p", "subtle");
    result.id = "tenant-prompt-init-result";
    result.setAttribute("role", "status");
    result.textContent = state.promptInitMessage;
    result.hidden = !state.promptInitMessage;
    const open = link("打开 Prompt 管理", "#/prompts", "button");
    open.id = "settings-prompt-link";
    const initialize = button(state.promptInitPending ? "初始化中…" : "初始化 Prompt Team", "primary", async () => {
      if (state.promptInitPending) return;
      const session = state.session;
      state.promptInitPending = true;
      initialize.disabled = true;
      initialize.textContent = "初始化中…";
      result.hidden = false;
      state.promptInitMessage = result.textContent = "正在初始化，请稍候…";
      try {
        const summary = await api("/api/tenant/prompt/init", { method: "POST", body: {} });
        if (state.session !== session) return;
        state.promptInitMessage = `初始化完成：已处理 ${summary.processed} 个 Prompt，已有 ${summary.existing} 个，新建 ${summary.created} 个。`;
      } catch (error) {
        if (state.session !== session) return;
        const counts = Number.isInteger(error.processed) ? `（已处理 ${error.processed} 个 Prompt）` : "";
        state.promptInitMessage = `初始化失败：${error.message}${counts}`;
      } finally {
        if (state.session === session) {
          state.promptInitPending = false;
          const current = document.getElementById("initialize-team-prompts");
          const currentResult = document.getElementById("tenant-prompt-init-result");
          if (current) { current.disabled = false; current.textContent = "初始化 Prompt Team"; }
          if (currentResult) { currentResult.hidden = false; currentResult.textContent = state.promptInitMessage; }
          void refreshPromptStatus();
        }
      }
    });
    initialize.id = "initialize-team-prompts";
    initialize.disabled = state.promptInitPending;
    append(prompts, statusNode, append(el("div", "actions"), initialize, open), result);
    view.append(session, preferences, prompts);
    updatePromptControls();
    void refreshPromptStatus();
  }

  function showLogin() {
    state.renderID++;
    stopLive();
    state.session = null;
    state.promptStatus = null;
    state.promptInitPending = false;
    state.promptInitMessage = "";
    setAccount();
    const card = el("section", "card login");
    append(card, el("p", "eyebrow", "Secure access"), el("h1", "", "登录工作台"),
      el("p", "subtle", "输入组织身份系统签发的 Bearer Token。验证后凭证只保存在服务端加密的 HttpOnly 会话 Cookie 中。"));
    const form = el("form");
    const field = el("div", "field");
    const label = el("label", "", "Bearer Token");
    label.htmlFor = "login-token";
    const input = el("input");
    input.id = "login-token"; input.name = "token"; input.type = "password"; input.required = true;
    input.autocomplete = "off"; input.spellcheck = false;
    append(field, label, input);
    const submit = el("button", "button primary", "登录");
    submit.type = "submit";
    append(form, field, submit);
    form.addEventListener("submit", async event => {
      event.preventDefault();
      submit.disabled = true;
      try {
        const session = await api("/console/session", { method: "POST", body: { token: input.value.trim().replace(/^Bearer\s+/i, "") } });
        input.value = "";
        state.session = session;
        setAccount();
        void refreshPromptStatus();
        if (!location.hash) location.hash = `#${defaultRoute()}`;
        await renderRoute({ focusContent: true });
      } catch (error) {
        input.value = "";
        flash(error.message, true);
      } finally { submit.disabled = false; }
    });
    append(card, form);
    view.replaceChildren(card);
    input.focus();
  }

  function routeParts() {
    const hash = location.hash.replace(/^#/, "") || "/tasks";
    try { return hash.split("?")[0].split("/").filter(Boolean).map(decodeURIComponent); }
    catch { return ["tasks"]; }
  }

  function updateNav(parts) {
    for (const anchor of nav.querySelectorAll("a")) {
      const active = anchor.dataset.nav === parts[0];
      anchor.classList.toggle("active", active);
      if (active) anchor.setAttribute("aria-current", "page");
      else anchor.removeAttribute("aria-current");
    }
  }

  function pageHead(kicker, title, actions = []) {
    const head = el("div", "page-head");
    const titleWrap = el("div");
    append(titleWrap, kicker && el("p", "eyebrow", kicker), el("h1", "", title));
    append(head, titleWrap, append(el("div", "actions"), ...actions));
    return head;
  }

  function empty(title, description) {
    return append(el("div", "empty"), el("h3", "", title), el("p", "", description));
  }

  function statusBadge(status) {
    return el("span", `badge ${status || ""}`, status || "未知");
  }

  function formatTime(value) {
    if (!value) return "—";
    const date = new Date(value);
    return Number.isNaN(date.getTime()) ? "—" : date.toLocaleString("zh-CN");
  }

  function section(title) {
    return append(el("section", "card"), el("h2", "", title));
  }

  function field(label, name, type = "text", value = "") {
    const wrap = el("div", "field");
    const labelNode = el("label", "", label);
    labelNode.htmlFor = name;
    const input = el(type === "textarea" ? "textarea" : "input");
    input.name = name; input.id = name;
    if (type !== "textarea") input.type = type;
    input.value = value;
    append(wrap, labelNode, input);
    return wrap;
  }

  function addKV(parent, entries) {
    const list = el("dl", "kv");
    for (const [key, value] of entries) {
      append(list, el("dt", "", key), el("dd", "", value === null || value === undefined || value === "" ? "—" : value));
    }
    parent.append(list);
  }

  async function renderTasksList(id) {
    view.replaceChildren(pageHead("Tasks", "任务管理", [link("新建任务", "#/tasks/new", "button primary")]));
    const controls = el("div", "toolbar");
    const status = el("select");
    for (const [value, label] of [["", "全部状态"], ["created", "已创建"], ["running", "运行中"], ["awaiting_approval", "待审批"], ["paused", "已暂停"], ["completed", "已完成"], ["partial", "部分完成"], ["failed", "失败"]]) {
      const option = el("option", "", label); option.value = value; status.append(option);
    }
    status.value = state.taskStatus;
    status.setAttribute("aria-label", "状态筛选");
    status.addEventListener("change", () => { state.taskStatus = status.value; state.taskCursor = ""; state.taskHistory = []; state.taskPage = 1; renderRoute(); });
    const session = el("input");
    session.placeholder = "按 Session ID 筛选"; session.value = state.taskSession; session.setAttribute("aria-label", "Session ID");
    session.addEventListener("keydown", event => { if (event.key === "Enter") { state.taskSession = session.value.trim(); state.taskCursor = ""; state.taskHistory = []; state.taskPage = 1; renderRoute(); } });
    append(controls, status, session, button("查询", "", () => { state.taskSession = session.value.trim(); state.taskCursor = ""; state.taskHistory = []; state.taskPage = 1; renderRoute(); }), button("刷新", "", () => renderRoute()));
    view.append(controls);
    const params = new URLSearchParams({ view: "summary", limit: "20" });
    if (state.taskCursor) params.set("cursor", state.taskCursor);
    if (state.taskStatus) params.set("status", state.taskStatus);
    if (state.taskSession) params.set("session_id", state.taskSession);
    try {
      const result = await api(`/api/tasks?${params}`);
      if (id !== state.renderID) return;
      const tasks = result.tasks || [];
      const card = el("section", "card");
      if (!tasks.length) card.append(empty("没有匹配任务", "更改筛选条件，或创建一个新任务。"));
      else {
        const wrap = el("div", "table-wrap");
        const table = el("table");
        const thead = el("thead");
        const labels = ["任务", "状态", "模式 / Team", "步骤", "LLM 调用 / 预估成本", "更新时间"];
        append(thead, append(el("tr"), ...labels.map(label => el("th", "", label))));
        const tbody = el("tbody");
        for (const task of tasks) {
          const title = el("td", "goal-cell");
          const taskLink = link(task.goal || "（无目标）", `#/tasks/${encodeURIComponent(task.id)}`);
          taskLink.className = "goal-link";
          append(title, append(el("strong"), taskLink), el("span", "mono", task.id));
          const statusCell = append(el("td"), statusBadge(task.status));
          append(tbody, append(el("tr"), title, statusCell,
            el("td", "", [task.mode, task.team].filter(Boolean).join(" / ") || "—"),
            el("td", "", `${task.step_count || 0} / ${task.max_steps || 0}`),
            el("td", "", `${task.llm_calls || 0} / $${Number(task.llm_estimated_cost_usd || 0).toFixed(3)}`),
            el("td", "small", formatTime(task.updated_at || task.created_at))));
        }
        append(table, thead, tbody); wrap.append(table); card.append(wrap);
      }
      view.append(card);
      const pager = el("div", "pagination");
      const previous = button("上一页", "", () => { state.taskCursor = state.taskHistory.pop() || ""; state.taskPage--; renderRoute(); });
      previous.disabled = state.taskHistory.length === 0;
      const next = button("下一页", "", () => { state.taskHistory.push(state.taskCursor); state.taskCursor = result.next_cursor; state.taskPage++; renderRoute(); });
      next.disabled = !result.has_more;
      append(pager, previous, el("span", "subtle small", `第 ${state.taskPage} 页 · 本页 ${tasks.length} 项`), next);
      view.append(pager);
      state.timer = setInterval(() => { if (!document.hidden) renderRoute(); }, 15000);
    } catch (error) { if (id === state.renderID) view.append(empty("任务加载失败", error.message)); }
  }

  async function renderNewTask(id) {
    view.replaceChildren(link("← 返回任务列表", "#/tasks", "crumb"), pageHead("New task", "创建任务"));
    const card = section("任务配置");
    const form = el("form");
    const grid = el("div", "form-grid");
    const goal = field("任务目标", "goal", "textarea"); goal.classList.add("wide"); goal.querySelector("textarea").required = true;
    const workspace = field("工作区", "workspace", "text", "./workspace"); workspace.querySelector("input").required = true;
    const modeWrap = el("div", "field");
    const modeLabel = el("label", "", "执行模式"); modeLabel.htmlFor = "mode";
    const mode = el("select"); mode.id = "mode"; mode.name = "mode";
    for (const value of ["", "eino", "legacy", "adk", "step", "multiagent"]) {
      const option = el("option", "", value || "服务端默认"); option.value = value; mode.append(option);
    }
    append(modeWrap, modeLabel, mode);
    const teamWrap = el("div", "field");
    const teamLabel = el("label", "", "Team（仅 multiagent）"); teamLabel.htmlFor = "team";
    const team = el("select"); team.id = "team"; team.name = "team";
    const defaultTeam = el("option", "", "服务端默认"); defaultTeam.value = ""; team.append(defaultTeam);
    append(teamWrap, teamLabel, team);
    mode.addEventListener("change", () => { team.disabled = mode.value !== "multiagent"; });
    team.disabled = true;
    append(grid, goal, workspace, modeWrap, teamWrap,
      field("最大执行步数", "max_steps", "number", "5"),
      field("工具调用预算", "tool_budget", "number", "5"),
      field("Token 预算（0 表示不设置）", "token_budget", "number", "0"));
    const submit = el("button", "button primary", "创建任务"); submit.type = "submit";
    const run = el("button", "button", "创建并运行"); run.type = "submit"; run.name = "run"; run.value = "yes";
    append(form, grid, append(el("div", "actions"), submit, run));
    form.addEventListener("submit", async event => {
      event.preventDefault(); submit.disabled = true; run.disabled = true;
      const data = new FormData(form);
      const payload = { goal: String(data.get("goal") || "").trim(), workspace: String(data.get("workspace") || "").trim() };
      for (const key of ["mode", "team"]) if (data.get(key)) payload[key] = data.get(key);
      for (const key of ["max_steps", "tool_budget", "token_budget"]) payload[key] = Number(data.get(key) || 0);
      try {
        const created = await api("/api/tasks", { method: "POST", body: payload });
        if (event.submitter === run) {
          try { await api(`/api/tasks/${encodeURIComponent(created.id)}/run-all`, { method: "POST" }); }
          catch (error) { flash(`任务已创建，启动失败：${error.message}`, true); }
        }
        location.hash = `#/tasks/${encodeURIComponent(created.id)}`;
      } catch (error) { flash(error.message, true); }
      finally { submit.disabled = false; run.disabled = false; }
    });
    card.append(form); view.append(card);
    try {
      const teams = await api("/api/teams");
      if (id !== state.renderID) return;
      for (const item of teams.teams || []) {
        const option = el("option", "", item.name); option.value = item.name; team.append(option);
      }
    } catch { /* The server still validates a submitted team. */ }
  }

  function traceSection(page, taskID) {
    const collapsedHeight = 180;
    const expandedHeight = 520;
    const card = section(`执行 Trace · 第 ${state.tracePage} 页`);
    const events = page.events || [];
    const filter = el("div", "toolbar");
    const search = el("input"); search.placeholder = "筛选动作或角色"; search.setAttribute("aria-label", "筛选 Trace");
    search.dataset.traceControl = "search";
    search.value = state.traceSearch;
    const role = el("select"); role.setAttribute("aria-label", "按角色筛选当前页");
    role.dataset.traceControl = "role";
    for (const [value, label] of [["", "全部角色"], ["single", "单 Agent"], ["planner", "Planner"], ["critic", "Critic"], ["executor", "Executor"], ["verifier", "Verifier"], ["researcher", "Researcher"], ["writer", "Writer"]]) {
      const option = el("option", "", label); option.value = value; role.append(option);
    }
    role.value = state.traceRole;
    const errors = el("input"); errors.type = "checkbox"; errors.id = "trace-errors";
    errors.dataset.traceControl = "errors";
    errors.checked = state.traceErrors;
    const errorLabel = el("label", "small", "仅错误"); errorLabel.htmlFor = "trace-errors";
    append(filter, search, role, errors, errorLabel); card.append(filter);
    const latency = el("div", "trace-latency");
    card.append(latency);
    const viewport = el("div", "trace-viewport");
    viewport.tabIndex = 0;
    viewport.setAttribute("role", "region");
    viewport.setAttribute("aria-label", "当前页 Trace 记录，滚动查看更多");
    viewport.dataset.taskId = taskID;
    viewport.dataset.cursor = state.traceCursor;
    const list = el("ol", "trace-list");
    viewport.append(list);
    const noMatches = empty("没有匹配记录", "调整筛选条件后重试。");
    noMatches.hidden = true;
    card.append(viewport, noMatches);
    const count = el("p", "small subtle");
    count.setAttribute("aria-live", "polite");
    card.append(count);
    let matches = [];
    let shownStart = -1;
    let shownEnd = -1;
    let scheduled = false;
    const expanded = state.traceExpanded;
    const innerScroll = state.traceInnerScroll;
    const keyOf = event => String(event.event_id || event.sequence);
    const heightOf = index => expanded.has(keyOf(matches[index])) ? expandedHeight : collapsedHeight;

    function paintLatency() {
      const groups = new Map();
      let measured = 0;
      for (const { trace } of matches) {
        const duration = trace.duration_ms;
        if (!Number.isFinite(duration) || duration < 0) continue;
        measured++;
        const action = trace.action || "未知动作";
        const group = groups.get(action) || { action, count: 0, max: 0 };
        group.count++;
        group.max = Math.max(group.max, duration);
        groups.set(action, group);
      }
      latency.replaceChildren();
      if (!measured) {
        latency.append(el("p", "small subtle", "当前页筛选结果暂无动作耗时数据。"));
        return;
      }
      const slowest = [...groups.values()].sort((a, b) => b.max - a.max || a.action.localeCompare(b.action));
      const label = ms => ms >= 1000 ? `${(ms / 1000).toFixed(2)} s` : `${ms} ms`;
      latency.append(el("p", "small subtle", `当前页筛选结果：${measured} / ${matches.length} 条有耗时；最长 ${label(slowest[0].max)}。并行动作的耗时可能重叠。`));
      const bars = el("ol", "trace-latency-list");
      for (const group of slowest.slice(0, 5)) {
        const row = el("li", "trace-latency-row");
        const heading = el("div", "trace-latency-heading");
        append(heading, el("span", "mono", group.action), el("span", "small subtle", `${group.count} 次 · 最长 ${label(group.max)}`));
        const track = el("div", "trace-latency-track");
        track.setAttribute("aria-hidden", "true");
        const fill = el("div", "trace-latency-fill");
        fill.style.width = `${slowest[0].max === 0 ? 0 : Math.max(2, group.max / slowest[0].max * 100)}%`;
        track.append(fill); row.append(heading, track); bars.append(row);
      }
      latency.append(bars);
    }

    function traceItem(event, index) {
      const { trace: entry, sequence, event_id: eventID, recorded_at: recordedAt } = event;
      const key = keyOf(event);
      const isExpanded = expanded.has(key);
      const item = el("li", `trace-item${entry.error ? " error" : ""}${isExpanded ? " expanded" : ""}`);
      item.dataset.traceKey = key;
      item.style.height = `${isExpanded ? expandedHeight : collapsedHeight}px`;
      item.setAttribute("aria-posinset", String(index + 1));
      item.setAttribute("aria-setsize", String(matches.length));
      const content = el("div", "trace-content");
      const head = el("div", "trace-head");
      append(head, el("span", "mono small subtle", `#${sequence} · Step ${entry.step ?? "—"}`),
        el("strong", "", entry.action || "事件"));
      if (entry.occurred_at) head.append(el("span", "small subtle", `执行开始 ${formatTime(entry.occurred_at)}`));
      if (Number.isFinite(entry.duration_ms) && entry.duration_ms >= 0) head.append(el("span", "small subtle", `耗时 ${entry.duration_ms} ms`));
      if (recordedAt) head.append(el("span", "small subtle", `首次记录 ${formatTime(recordedAt)}`));
      if (entry.agent_role) head.append(el("span", "badge", entry.agent_role));
      if (entry.error) head.append(el("span", "badge failed", "错误"));
      content.append(head);
      const overview = entry.error || entry.observation || entry.goal || entry.query || "无文本记录";
      content.append(el("p", "text-block", overview.length > 300 ? `${overview.slice(0, 300)}…` : overview));
      const details = el("details");
      details.open = isExpanded;
      details.append(el("summary", "", "事件元数据与完整记录"));
      content.addEventListener("scroll", () => {
        if (details.open) innerScroll.set(key, content.scrollTop);
      });
      function fillDetails() {
        if (details.dataset.loaded) return;
        details.dataset.loaded = "true";
        if (eventID) details.append(el("p", "mono small subtle", `事件 ID：${eventID}`));
        if (entry.occurred_at) details.append(el("p", "small subtle", `执行开始：${formatTime(entry.occurred_at)}`));
        if (Number.isFinite(entry.duration_ms) && entry.duration_ms >= 0) details.append(el("p", "small subtle", `执行耗时：${entry.duration_ms} ms`));
        if (recordedAt) details.append(el("p", "small subtle", `首次持久化：${formatTime(recordedAt)}`));
        if (entry.action) details.append(el("pre", "", `Action: ${entry.action}`));
        if (overview.length > 300) details.append(el("pre", "", overview));
        if (entry.query) details.append(el("pre", "", `Query: ${entry.query}`));
        for (const evidence of entry.evidence || []) {
          details.append(el("pre", "", `${evidence.path || ""}\n${evidence.query || ""}\n${(evidence.lines || []).join("\n")}`));
        }
        if (entry.token_usage?.total_tokens) details.append(el("p", "small subtle", `Token: ${entry.token_usage.total_tokens}`));
      }
      if (isExpanded) fillDetails();
      details.addEventListener("toggle", () => {
        if (!item.isConnected || expanded.has(key) === details.open) return;
        if (details.open) { fillDetails(); expanded.add(key); }
        else { expanded.delete(key); innerScroll.delete(key); }
        item.classList.toggle("expanded", details.open);
        item.style.height = `${details.open ? expandedHeight : collapsedHeight}px`;
        renderWindow();
      });
      content.append(details);
      item.append(content);
      return item;
    }

    function renderWindow(force = false) {
      if (!matches.length) return;
      const scrollTop = viewport.scrollTop;
      const viewportHeight = viewport.clientHeight || Math.min(window.innerHeight * 0.68, 680);
      const before = Math.max(0, scrollTop - collapsedHeight * 2);
      const after = scrollTop + viewportHeight + collapsedHeight * 2;
      let start = 0;
      let top = 0;
      while (start < matches.length && top + heightOf(start) <= before) {
        top += heightOf(start);
        start++;
      }
      let end = start;
      let bottom = top;
      while (end < matches.length && bottom < after) {
        bottom += heightOf(end);
        end++;
      }
      let total = bottom;
      for (let index = end; index < matches.length; index++) total += heightOf(index);
      list.style.paddingTop = `${top}px`;
      list.style.paddingBottom = `${total - bottom}px`;
      if (!force && shownStart === start && shownEnd === end) return;
      const focused = document.activeElement;
      const oldRow = focused?.closest?.(".trace-item");
      const focusedKey = oldRow && list.contains(oldRow) ? oldRow.dataset.traceKey : null;
      const rows = [];
      for (let index = start; index < end; index++) rows.push(traceItem(matches[index], index));
      list.replaceChildren(...rows);
      for (const row of rows) {
        if (row.classList.contains("expanded")) {
          row.querySelector(".trace-content").scrollTop = innerScroll.get(row.dataset.traceKey) || 0;
        }
      }
      shownStart = start;
      shownEnd = end;
      if (focusedKey) {
        const replacement = rows.find(row => row.dataset.traceKey === focusedKey);
        (replacement?.querySelector("summary") || viewport).focus({ preventScroll: true });
      }
    }

    viewport.addEventListener("scroll", () => {
      if (scheduled) return;
      scheduled = true;
      requestAnimationFrame(() => { scheduled = false; renderWindow(); });
    });
    viewport.addEventListener("keydown", event => {
      if (event.target !== viewport || event.altKey || event.ctrlKey || event.metaKey || event.shiftKey) return;
      if (event.key !== "Home" && event.key !== "End") return;
      event.preventDefault();
      viewport.scrollTop = event.key === "Home" ? 0 : viewport.scrollHeight;
      renderWindow();
    });
    function paint(resetScroll = true) {
      const term = search.value.trim().toLowerCase();
      matches = events.filter(({ trace: entry }) =>
        (!errors.checked || entry.error) && (!role.value || (entry.agent_role || "single") === role.value) &&
        (!term || `${entry.action || ""} ${entry.agent_role || ""} ${entry.step ?? ""}`.toLowerCase().includes(term)));
      if (resetScroll) viewport.scrollTop = 0;
      shownStart = -1; shownEnd = -1;
      viewport.hidden = matches.length === 0;
      noMatches.hidden = matches.length !== 0;
      noMatches.querySelector("h3").textContent = events.length ? "没有匹配记录" : "暂无执行记录";
      noMatches.querySelector("p").textContent = events.length ? "调整筛选条件后重试。" : "任务运行后，持久化的步骤将显示在这里。";
      count.textContent = `筛选范围：当前页。显示 ${matches.length} / ${events.length} 条；滚动列表仅渲染可见记录。`;
      paintLatency();
      if (matches.length) renderWindow(true);
      else list.replaceChildren();
    }
    search.addEventListener("input", () => { state.traceSearch = search.value; paint(); });
    role.addEventListener("change", () => { state.traceRole = role.value; paint(); });
    errors.addEventListener("change", () => { state.traceErrors = errors.checked; paint(); });
    paint();
    const pager = el("div", "pagination");
    const previous = button("上一页", "", () => { state.traceCursor = state.traceHistory.pop() || ""; state.tracePage--; state.traceExpanded = new Set(); state.traceInnerScroll = new Map(); renderTaskDetail(state.renderID, taskID, true); });
    previous.disabled = state.traceHistory.length === 0;
    const next = button("下一页", "", () => { state.traceHistory.push(state.traceCursor); state.traceCursor = page.next_cursor; state.tracePage++; state.traceExpanded = new Set(); state.traceInnerScroll = new Map(); renderTaskDetail(state.renderID, taskID, true); });
    next.disabled = !page.has_more;
    append(pager, previous, el("span", "small subtle", `本页 ${events.length} 条`), next); card.append(pager);
    return {
      card,
      restoreScroll(scrollTop, focus) {
        viewport.scrollTop = scrollTop;
        renderWindow(true);
        let target = null;
        if (focus?.key) {
          const row = [...list.children].find(item => item.dataset.traceKey === focus.key);
          target = row?.querySelector("summary");
        } else if (focus?.control) {
          target = card.querySelector(`[data-trace-control="${focus.control}"]`);
        } else if (focus?.viewport) target = viewport;
        if (target) {
          target.focus({ preventScroll: true });
          if (focus.control === "search" && focus.selectionStart !== null) {
            target.setSelectionRange(focus.selectionStart, focus.selectionEnd);
          }
        }
      },
    };
  }

  function workflowSection(response) {
    if (!response?.available || !response.graph?.levels?.length) return null;
    const graph = response.graph;
    const card = section("DAG 工作流");
    const workflowNames = {
      planner_researcher_writer: "研究与写作",
      planner_critic_executor_verifier: "审阅与执行",
    };
    card.append(el("p", "small subtle", `${workflowNames[graph.workflow] || graph.workflow} · 节点状态来自持久化检查点。箭头表示工作流依赖。`));
    const levels = el("ol", "workflow-levels");
    for (const [index, nodes] of graph.levels.entries()) {
      const level = el("li", "workflow-level");
      level.append(el("span", "small subtle", `阶段 ${index + 1}`));
      const nodeList = el("ul", "workflow-nodes");
      for (const node of nodes) {
        const item = el("li", `workflow-node ${node.state || "pending"}`);
        append(item, el("strong", "mono", node.id),
          append(el("div", "workflow-node-meta"), el("span", "badge", node.role), statusBadge(node.state || "pending")));
        if (node.depends_on?.length) item.append(el("p", "workflow-deps mono", `← ${node.depends_on.join(" + ")}`));
        if (node.condition && node.condition !== "always") {
          const condition = node.condition === "approved" ? "上游节点批准后执行" : node.condition;
          item.append(el("p", "small subtle", condition));
        }
        nodeList.append(item);
      }
      append(level, nodeList); levels.append(level);
    }
    card.append(levels, el("p", "small subtle", `图摘要：${graph.graph_digest}。Trace 事件仍按下方持久化顺序阅读。`));
    return card;
  }

  async function renderTaskDetail(id, taskID, keepStream = false) {
    const requestID = ++state.taskDetailRequest;
    state.taskDetailLoading = true;
    if (state.currentTaskID !== taskID) {
      state.currentTaskID = taskID;
      state.traceCursor = ""; state.traceHistory = []; state.tracePage = 1;
      state.traceSearch = ""; state.traceErrors = false; state.traceRole = "";
      state.traceExpanded = new Set(); state.traceInnerScroll = new Map();
    }
    try {
      const traceParams = new URLSearchParams({ limit: "100" });
      if (state.traceCursor) traceParams.set("cursor", state.traceCursor);
      const requestedTraceCursor = state.traceCursor;
      const [task, approvalsResponse, tracePage] = await Promise.all([
        api(`/api/tasks/${encodeURIComponent(taskID)}?view=summary`),
        api(`/api/tasks/${encodeURIComponent(taskID)}/approvals`).catch(() => ({ approvals: [] })),
        api(`/api/tasks/${encodeURIComponent(taskID)}/trace?${traceParams}`),
      ]);
      if (id !== state.renderID || requestID !== state.taskDetailRequest || requestedTraceCursor !== state.traceCursor) return;
      const workflow = task.mode === "multiagent"
        ? await api(`/api/tasks/${encodeURIComponent(taskID)}/workflow`).catch(() => null)
        : null;
      if (id !== state.renderID || requestID !== state.taskDetailRequest || requestedTraceCursor !== state.traceCursor) return;
      const active = ["created", "running", "awaiting_approval", "paused"].includes(task.status);
      const actions = [];
      const doAction = async (method, path, confirmation) => {
        if (confirmation && !confirm(confirmation)) return;
        try { await api(path, { method }); await renderTaskDetail(id, taskID, true); }
        catch (error) { flash(error.message, true); await renderTaskDetail(id, taskID, true); }
      };
      if (task.allowed_actions?.includes("run_all")) actions.push(button("运行任务", "primary", () => doAction("POST", `/api/tasks/${encodeURIComponent(taskID)}/run-all`)));
      if (task.allowed_actions?.includes("cancel")) actions.push(button("取消任务", "danger", () => doAction("DELETE", `/api/tasks/${encodeURIComponent(taskID)}/cancel`, "确定取消此任务？")));
      if (task.allowed_actions?.includes("re_audit")) actions.push(button("重新审计", "", () => doAction("POST", `/api/tasks/${encodeURIComponent(taskID)}/re-audit`)));
      if (task.allowed_actions?.includes("delete")) actions.push(button("删除任务", "danger", async () => {
        if (!confirm("永久删除此任务及其记录？")) return;
        try { await api(`/api/tasks/${encodeURIComponent(taskID)}`, { method: "DELETE" }); location.hash = "#/tasks"; }
        catch (error) { flash(error.message, true); }
      }));
      const crumb = link("← 返回任务列表", "#/tasks", "crumb");
      const head = pageHead("Task detail", task.goal || task.id, actions);
      const statusLine = append(el("div", "toolbar"), statusBadge(task.status), el("span", "mono small subtle", task.id));
      const usage = (tracePage.events || []).reduce((sum, event) => sum + Number(event.trace.token_usage?.total_tokens || 0), 0);
      const stats = el("div", "stats");
      for (const [label, value] of [["执行步数", `${task.step_count || 0} / ${task.max_steps || 0}`], ["本页 Token", `${usage} · 预算 ${task.token_budget || "不限"}`], ["LLM 调用", String(task.llm_calls || 0)], ["预估成本", `$${Number(task.llm_estimated_cost_usd || 0).toFixed(3)}`]]) {
        append(stats, append(el("div", "stat"), el("span", "label", label), el("strong", "", value)));
      }
      const details = section("任务概览");
      addKV(details, [["模式", task.mode], ["Team", task.team], ["工作区", task.workspace], ["Session", task.session_id], ["OTel Trace ID", task.execution_trace_id], ["创建时间", formatTime(task.created_at)], ["更新时间", formatTime(task.updated_at)]]);
      if (task.otel_trace_url) {
        const outbound = link("在追踪系统中打开", task.otel_trace_url);
        outbound.target = "_blank"; outbound.rel = "noopener noreferrer";
        details.append(append(el("p", "small"), outbound));
      }
      const approvalCard = section("审批记录");
      const approvals = approvalsResponse.approvals || [];
      if (!approvals.length) approvalCard.append(el("p", "subtle", "此任务暂无审批记录。"));
      for (const approval of approvals) {
        const row = el("div", "toolbar");
        append(row, link(`${approval.action} · ${approval.id}`, `#/approvals/${encodeURIComponent(approval.id)}`, "mono small"), statusBadge(approval.status));
        approvalCard.append(row);
      }
      const right = el("div"); append(right, details, approvalCard);
      if (task.final_answer) append(right, append(section("最终答案"), el("p", "text-block", task.final_answer)));
      if (task.answer_audit) {
        const audit = section("答案质量审计");
        audit.append(el("pre", "preview", JSON.stringify(task.answer_audit, null, 2)));
        right.append(audit);
      }
      const left = el("div");
      if (task.error_code || task.error_message) left.append(el("div", "error-banner", `${task.error_code || "执行错误"}: ${task.error_message || ""}`));
      const graph = workflowSection(workflow);
      if (graph) left.append(graph);
      const previousViewport = view.querySelector(".trace-viewport");
      const previousScroll = previousViewport?.dataset.taskId === taskID && previousViewport?.dataset.cursor === state.traceCursor
        ? previousViewport.scrollTop : 0;
      const focused = document.activeElement;
      const previousFocus = previousViewport?.dataset.taskId === taskID && previousViewport?.dataset.cursor === state.traceCursor
        ? { key: focused?.closest?.(".trace-item")?.dataset.traceKey,
          control: focused?.dataset?.traceControl,
          viewport: focused === previousViewport,
          selectionStart: focused?.dataset?.traceControl === "search" ? focused.selectionStart : null,
          selectionEnd: focused?.dataset?.traceControl === "search" ? focused.selectionEnd : null }
        : null;
      const trace = traceSection(tracePage, taskID);
      left.append(trace.card);
      view.replaceChildren(crumb, head, statusLine, stats, append(el("div", "grid"), left, right));
      trace.restoreScroll(previousScroll, previousFocus);
      if (active && !state.stream) startTaskLive(id, taskID);
      if (!active) stopLive();
    } catch (error) {
      if (id === state.renderID && requestID === state.taskDetailRequest) view.replaceChildren(empty("任务加载失败", error.message));
    } finally {
      if (requestID === state.taskDetailRequest) state.taskDetailLoading = false;
    }
  }

  function startTaskLive(id, taskID) {
    if (state.stream) return;
    const stream = new EventSource(`/api/tasks/${encodeURIComponent(taskID)}/stream`);
    state.stream = stream;
    const reconcile = () => {
      if (id !== state.renderID || state.stream !== stream || state.refreshPending) return;
      state.refreshPending = true;
      const refresh = async () => {
        if (id !== state.renderID || state.stream !== stream) return;
        if (state.taskDetailLoading) {
          state.liveRefreshTimer = setTimeout(refresh, 300);
          return;
        }
        state.liveRefreshTimer = null;
        state.refreshPending = false;
        await renderTaskDetail(id, taskID, true);
      };
      state.liveRefreshTimer = setTimeout(refresh, 300);
    };
    stream.addEventListener("message", reconcile);
    stream.addEventListener("open", reconcile);
    stream.addEventListener("error", () => {
      if (id !== state.renderID) return;
      flash("实时连接中断，正在从持久化任务恢复状态。", true);
      reconcile();
    });
    state.liveVisibility = () => { if (!document.hidden) reconcile(); };
    document.addEventListener("visibilitychange", state.liveVisibility);
    state.timer = setInterval(() => { if (id === state.renderID && !document.hidden && !state.taskDetailLoading) renderTaskDetail(id, taskID, true); }, 8000);
  }

  async function renderApprovalsList(id) {
    view.replaceChildren(pageHead("Approvals", "审批待办", [button("刷新", "", () => renderRoute())]));
    const toolbar = el("div", "toolbar");
    const status = el("select"); status.setAttribute("aria-label", "审批状态");
    for (const value of ["pending", "approved", "rejected", "expired", "consumed"]) {
      const option = el("option", "", value); option.value = value; status.append(option);
    }
    status.value = state.approvalStatus;
    status.addEventListener("change", () => { state.approvalStatus = status.value; state.approvalCursor = ""; state.approvalHistory = []; renderRoute(); });
    toolbar.append(status); view.append(toolbar);
    const params = new URLSearchParams({ status: state.approvalStatus, limit: "20" });
    if (state.approvalCursor) params.set("cursor", state.approvalCursor);
    try {
      const [page, stats] = await Promise.all([
        api(`/api/approvals?${params}`),
        api("/api/approvals/stats").catch(() => null),
      ]);
      if (id !== state.renderID) return;
      if (stats) {
        const summary = el("div", "stats approval-stats");
        for (const [label, value] of [["待处理", stats.pending], ["已批准", stats.approved],
          ["已拒绝", stats.rejected], ["已过期", stats.expired], ["已消费", stats.consumed]]) {
          append(summary, append(el("div", "stat"), el("span", "label", label), el("strong", "", value ?? 0)));
        }
        view.insertBefore(summary, toolbar);
        if (stats.oldest_pending_at) {
          const oldest = el("p", "small subtle", `最早待办创建于 ${formatTime(stats.oldest_pending_at)}`);
          view.insertBefore(oldest, toolbar);
        }
      } else {
        view.insertBefore(el("p", "small subtle", "审批统计暂不可用。"), toolbar);
      }
      const card = el("section", "card");
      if (!(page.approvals || []).length) card.append(empty("暂无审批记录", "当前筛选状态没有可展示的审批。"));
      else {
        const wrap = el("div", "table-wrap"); const table = el("table");
        append(table, append(el("thead"), append(el("tr"), ...["审批", "状态", "任务", "风险", "创建时间"].map(text => el("th", "", text)))));
        const body = el("tbody");
        for (const approval of page.approvals) {
          append(body, append(el("tr"),
            append(el("td", "goal-cell"), append(el("strong"), link(approval.action, `#/approvals/${encodeURIComponent(approval.id)}`)), el("span", "mono", approval.id)),
            append(el("td"), statusBadge(approval.status)),
            append(el("td"), link(approval.task_id, `#/tasks/${encodeURIComponent(approval.task_id)}`, "mono small")),
            el("td", "", approval.risk_level), el("td", "small", formatTime(approval.created_at))));
        }
        append(table, body); wrap.append(table); card.append(wrap);
      }
      view.append(card);
      const pager = el("div", "pagination");
      const previous = button("上一页", "", () => { state.approvalCursor = state.approvalHistory.pop() || ""; renderRoute(); });
      previous.disabled = state.approvalHistory.length === 0;
      const next = button("下一页", "", () => { state.approvalHistory.push(state.approvalCursor); state.approvalCursor = page.next_cursor; renderRoute(); });
      next.disabled = !page.has_more;
      append(pager, previous, el("span", "small subtle", `本页 ${page.count || 0} 项`), next); view.append(pager);
      if (state.approvalStatus === "pending") state.timer = setInterval(() => { if (!document.hidden) renderRoute(); }, 15000);
    } catch (error) { if (id === state.renderID) view.append(empty("审批加载失败", error.message)); }
  }

  async function renderApprovalDetail(id, approvalID) {
    try {
      const approval = await api(`/api/approvals/${encodeURIComponent(approvalID)}`);
      if (id !== state.renderID) return;
      const crumb = link("← 返回审批待办", "#/approvals", "crumb");
      const head = pageHead("Approval detail", approval.action || approval.id);
      const card = section("待审批操作");
      addKV(card, [["审批 ID", approval.id], ["状态", approval.status], ["风险", approval.risk_level],
        ["工作区", approval.workspace], ["决策主体", approval.actor_id],
        ["创建时间", formatTime(approval.created_at)], ["更新时间", formatTime(approval.updated_at)]]);
      const taskLine = el("p", "small"); append(taskLine, el("span", "subtle", "关联任务："), link(approval.task_id, `#/tasks/${encodeURIComponent(approval.task_id)}`, "mono"));
      card.append(taskLine);
      if (approval.parameter_summary?.length) {
        card.append(el("h3", "", "参数摘要"));
        card.append(el("pre", "preview", approval.parameter_summary.join("\n")));
      }
      const preview = section("操作预览");
      preview.append(approval.preview ? el("pre", "preview", approval.preview) : empty("没有可用预览", "为避免误批，当前操作不能在控制台批准。"));
      view.replaceChildren(crumb, head, append(el("div", "toolbar"), statusBadge(approval.status), el("span", "mono small subtle", approval.id)), card, preview);
      if (approval.status === "pending") {
        const decision = section("处理审批");
        const message = field("说明 / 拒绝原因", "approval-message", "textarea");
        decision.append(message);
        const approve = button("批准", "primary", () => submitDecision(true));
        const reject = button("拒绝", "danger", () => submitDecision(false));
        approve.disabled = !approval.preview;
        append(decision, append(el("div", "decision"), approve, reject));
        view.append(decision);
        async function submitDecision(accepted) {
          const note = message.querySelector("textarea").value.trim();
          if (!accepted && !note) { flash("请填写拒绝原因。", true); return; }
          if (!confirm(`确定${accepted ? "批准" : "拒绝"}该操作？`)) return;
          approve.disabled = true; reject.disabled = true;
          try {
            const path = `/api/tasks/${encodeURIComponent(approval.task_id)}/${accepted ? "approve" : "reject"}`;
            await api(path, { method: "POST", body: { approval_id: approval.id, message: note } });
            flash("决策已提交，正在确认持久化状态。");
          } catch (error) {
            flash(error.status === 409 || error.status === 410 ? "审批状态已变化，正在刷新。" : error.message, true);
          }
          await renderApprovalDetail(id, approvalID);
        }
        if (!state.timer) state.timer = setInterval(() => { if (id === state.renderID && !document.hidden) renderApprovalDetail(id, approvalID); }, 10000);
      } else if (state.timer) {
        clearInterval(state.timer);
        state.timer = null;
      }
    } catch (error) { if (id === state.renderID) view.replaceChildren(empty("审批加载失败", error.message)); }
  }

  function promptRoute(params = new URLSearchParams()) {
    const query = params.toString();
    return query ? `#/prompts?${query}` : "#/prompts";
  }

  function promptLabels(labels) {
    const badges = el("div", "actions");
    if (!labels?.length) badges.append(el("span", "subtle", "—"));
    for (const label of labels || []) badges.append(el("span", "badge", label));
    return badges;
  }

  function promptBindings(bindings, selectors = false) {
    const list = el("ul", "prompt-bindings");
    for (const binding of bindings) {
      const selector = binding.selector.version
        ? `版本 ${binding.selector.version}` : `标签 ${binding.selector.label}`;
      list.append(el("li", "", `${binding.team} / ${binding.role}${selectors ? ` · ${selector}` : ""}`));
    }
    return list;
  }

  function showPromptError(error) {
    if (error.status === 403 || error.status === 503) {
      void refreshPromptStatus();
      const message = error.code === "prompt_management_not_initialized"
        ? "请在设置中完成当前租户的 Prompt Team 初始化。"
        : "请在设置中查看当前租户的 Prompt 管理状态。";
      view.append(append(empty("Prompt 管理当前不可用", message), link("前往设置", "#/settings", "button")));
      return;
    }
    const message = error.status === 404 ? "Prompt 或所选版本已不可用。" : error.message;
    view.append(append(empty("Prompt 加载失败", message), button("重试", "", () => renderRoute())));
  }

  async function renderPromptList(id, params) {
    view.replaceChildren(pageHead("", "Prompt 管理", [button("刷新", "", () => renderRoute())]));
    try {
      const query = new URLSearchParams();
      for (const key of ["team", "q", "page"]) {
        if (params.get(key)) query.set(key, params.get(key));
      }
      const data = await api(`/api/tenant/prompts?${query}`);
      if (id !== state.renderID) return;
      const filters = el("form", "toolbar");
      const team = el("select");
      team.setAttribute("aria-label", "筛选 Team");
      const all = el("option", "", "全部 Team");
      all.value = "";
      team.append(all);
      for (const name of data.teams) team.append(el("option", "", name));
      team.value = query.get("team") || "";
      if (team.selectedIndex < 0) team.value = "";
      const search = el("input");
      search.type = "search";
      search.placeholder = "搜索 Prompt 名称";
      search.setAttribute("aria-label", "搜索 Prompt 名称");
      search.value = query.get("q") || "";
      const submit = el("button", "button", "筛选");
      submit.type = "submit";
      filters.addEventListener("submit", event => {
        event.preventDefault();
        const next = new URLSearchParams();
        if (team.value) next.set("team", team.value);
        if (search.value.trim()) next.set("q", search.value.trim());
        if (location.hash !== promptRoute(next)) location.hash = promptRoute(next);
      });
      append(filters, team, search, submit);
      view.append(filters);
      if (!data.items.length) {
        view.append(empty("没有匹配的 Prompt", "可调整名称或 Team 筛选条件。"));
        return;
      }
      const table = el("table");
      const heading = el("tr");
      for (const name of ["名称", "Team / 角色", "最新版本", "标签"]) heading.append(el("th", "", name));
      table.append(append(el("thead"), heading));
      const rows = el("tbody");
      for (const item of data.items) {
        const name = item.missing ? el("span", "mono", item.name)
          : link(item.name, promptRoute(new URLSearchParams({ name: item.name })), "mono");
        const version = item.missing ? "Prompt 缺失" : `v${item.latest_version}`;
        rows.append(append(el("tr"), append(el("td"), name), append(el("td"), promptBindings(item.bindings)),
          el("td", "", version), append(el("td"), promptLabels(item.labels))));
      }
      table.append(rows);
      view.append(append(el("section", "card table-wrap"), table));
      const pagination = el("div", "pagination");
      const pageLink = (title, page, unavailable) => {
        if (unavailable) {
          const control = button(title, "", () => {});
          control.disabled = true;
          return control;
        }
        const target = new URLSearchParams(query);
        target.set("page", page);
        return link(title, promptRoute(target), "button");
      };
      append(pagination, pageLink("上一页", data.page - 1, data.page <= 1),
        el("span", "subtle", `第 ${data.page} / ${data.pages} 页 · 共 ${data.total} 个 Prompt`),
        pageLink("下一页", data.page + 1, data.page >= data.pages));
      view.append(pagination);
    } catch (error) {
      if (id === state.renderID) showPromptError(error);
    }
  }

  function renderPromptBody(container, prompt, editing = false) {
    const fields = [];
    const renderText = (label, value) => {
      if (!editing) {
        container.append(el("pre", "preview", value));
        return;
      }
      const input = el("textarea", "mono");
      input.rows = prompt.type === "text" ? 12 : 5;
      input.value = value;
      input.spellcheck = false;
      fields.push({ input, original: value, initial: input.value });
      container.append(append(el("label", "field"), el("span", "", label), input));
    };
    if (prompt.type === "text") {
      renderText("Prompt 正文", prompt.prompt);
    } else {
      prompt.prompt.forEach((message, index) => {
        if (message.type === "placeholder") {
          append(container, el("h3", "", "占位符"), el("pre", "preview", message.name));
        } else if (typeof message.content === "string") {
          const role = message.role || "消息";
          if (!editing) container.append(el("h3", "", role));
          renderText(`消息 ${index + 1} · ${role}`, message.content);
        }
      });
    }
    return fields;
  }

  function editPromptBody(content, { prompt, bindings, endpoint, latestRoute, isCurrent, cancel, saved }) {
    const form = el("form");
    const notice = el("p", "subtle", `正在编辑 v${prompt.version}。保存后生成一个新版本，现有发布标签继续指向原版本。`);
    form.append(notice);
    if (bindings.some(binding => binding.selector.label === "latest")) {
      form.append(el("p", "subtle", "有 Team 使用 latest 标签，后续任务可读取新版本。"));
    }
    const fields = renderPromptBody(form, prompt, true);
    const status = el("p", "error-banner");
    status.hidden = true;
    status.setAttribute("role", "alert");
    const latestLink = link("在新标签页查看最新版本", latestRoute, "button");
    latestLink.target = "_blank";
    latestLink.rel = "noopener";
    latestLink.hidden = true;
    const save = el("button", "button primary", "保存新版本");
    save.type = "submit";
    const cancelEdit = button("取消", "", cancel);
    let saving = false;
    let versionConflict = false;
    const updateSave = () => {
      save.disabled = saving || versionConflict || !fields.some(({ input, initial }) => input.value !== initial);
    };
    form.addEventListener("input", updateSave);
    updateSave();
    form.addEventListener("submit", async event => {
      event.preventDefault();
      if (save.disabled) return;
      const values = fields.map(({ input, original, initial }) => input.value === initial ? original : input.value);
      for (const { input } of fields) input.readOnly = true;
      saving = true;
      updateSave();
      cancelEdit.disabled = true;
      save.textContent = "保存中…";
      status.hidden = true;
      latestLink.hidden = true;
      try {
        const result = await api(endpoint, {
          method: "PATCH", body: { base_version: prompt.version, prompt: prompt.type === "text" ? values[0] : values },
        });
        if (isCurrent()) saved(result);
      } catch (error) {
        if (!isCurrent()) return;
        versionConflict = error.code === "prompt_version_conflict";
        const editErrors = {
          prompt_version_conflict: "已有更新的版本，草稿已保留。请查看最新版本并核对差异。",
          prompt_reference_edit: "请保留或移除已有的 Langfuse Prompt 引用。新增或更改引用需在 Langfuse 中操作。",
          prompt_empty_body: "请至少填写一处 Prompt 正文。",
        };
        status.textContent = editErrors[error.code] || `保存失败：${error.message}。草稿已保留。`;
        status.hidden = false;
        latestLink.hidden = !(versionConflict || !error.status || error.status >= 500);
      } finally {
        for (const { input } of fields) input.readOnly = false;
        saving = false;
        updateSave();
        cancelEdit.disabled = false;
        save.textContent = "保存新版本";
      }
    });
    append(form, status, append(el("div", "actions"), save, cancelEdit, latestLink));
    content.replaceChildren(el("h2", "", "编辑 Prompt 正文"), form);
    fields[0]?.input.focus();
  }

  async function renderPromptDetail(id, params) {
    const back = link("← 返回 Prompt 管理", "#/prompts", "crumb");
    const name = params.get("name");
    const refresh = button("刷新", "", () => renderRoute());
    view.replaceChildren(back, pageHead("", name || "Prompt 详情", [refresh]));
    try {
      const query = new URLSearchParams({ name });
      if (params.has("version")) query.set("version", params.get("version"));
      const endpoint = `/api/tenant/prompts/detail?${query}`;
      const detail = await api(endpoint);
      if (id !== state.renderID) return;
      let { prompt, versions } = detail;
      const { bindings } = detail;
      const metadata = section("版本");
      const select = el("select", "prompt-version");
      select.setAttribute("aria-label", "Prompt 版本");
      const labels = el("div");
      function renderVersions() {
        const latest = el("option", "", `最新版本（v${versions[0]}）`);
        latest.value = "";
        select.replaceChildren(latest);
        for (const version of versions) {
          const option = el("option", "", `v${version}`);
          option.value = String(version);
          select.append(option);
        }
        select.value = params.has("version") ? String(prompt.version) : "";
        labels.replaceChildren(promptLabels(prompt.labels));
      }
      renderVersions();
      select.addEventListener("change", () => {
        const target = new URLSearchParams({ name });
        if (select.value) target.set("version", select.value);
        location.hash = promptRoute(target);
      });
      append(metadata, append(el("div", "toolbar"), select, labels),
        el("h3", "", "Team 配置"), promptBindings(bindings, true));
      const content = section("Prompt 正文");
      function preview(focusEdit = false) {
        refresh.disabled = select.disabled = false;
        content.replaceChildren(el("h2", "", "Prompt 正文"));
        const editable = prompt.type === "text" || prompt.prompt.some(message =>
          message.type !== "placeholder" && typeof message.content === "string");
        if (!params.has("version") && editable) {
          const edit = button("编辑正文", "", () => {
            refresh.disabled = select.disabled = true;
            editPromptBody(content, {
              prompt, bindings, endpoint, latestRoute: promptRoute(new URLSearchParams({ name })),
              isCurrent: () => id === state.renderID,
              cancel: () => preview(true),
              saved: result => {
                prompt = result.prompt;
                if (!versions.includes(prompt.version)) versions = [prompt.version, ...versions];
                renderVersions();
                preview(true);
                flash(result.created ? `已保存为 v${prompt.version}。` : "正文没有变更。");
              },
            });
          });
          content.append(append(el("div", "toolbar"), edit));
          if (focusEdit) edit.focus();
        }
        renderPromptBody(content, prompt);
      }
      preview();
      view.append(metadata, content);
    } catch (error) {
      if (id === state.renderID) showPromptError(error);
    }
  }

  async function renderRoute({ focusContent = false } = {}) {
    closeAccountNavigation();
    if (!state.session) { showLogin(); return; }
    stopLive();
    const id = ++state.renderID;
    const parts = routeParts();
    updateNav(parts);
    view.replaceChildren(el("p", "subtle", "加载中…"));
    if (parts[0] === "tasks" && parts.length === 1) await renderTasksList(id);
    else if (parts[0] === "tasks" && parts[1] === "new") await renderNewTask(id);
    else if (parts[0] === "tasks" && parts[1]) {
      await renderTaskDetail(id, parts[1]);
    }
    else if (parts[0] === "approvals" && parts.length === 1) await renderApprovalsList(id);
    else if (parts[0] === "approvals" && parts[1]) await renderApprovalDetail(id, parts[1]);
    else if (parts[0] === "settings" && parts.length === 1) renderSettings();
    else if (parts[0] === "prompts" && parts.length === 1) {
      const queryStart = location.hash.indexOf("?");
      const params = new URLSearchParams(queryStart === -1 ? "" : location.hash.slice(queryStart + 1));
      if (params.has("name")) await renderPromptDetail(id, params);
      else await renderPromptList(id, params);
    }
    else location.hash = "#/tasks";
    // Async data may finish after the user has already started editing.
    // Only establish initial route focus when it is still outside the content.
    if (focusContent && id === state.renderID && state.session && !view.contains(document.activeElement)) {
      view.focus({ preventScroll: true });
    }
  }

  document.querySelector(".skip-link").addEventListener("click", event => {
    event.preventDefault();
    view.focus();
  });
  document.addEventListener("click", event => {
    if (!event.target.closest(".account-menu")) closeAccountNavigation();
  });
  document.addEventListener("keydown", event => {
    if (event.key === "Escape") closeAccountNavigation({ restoreFocus: true });
  });
  window.addEventListener("hashchange", () => renderRoute({ focusContent: true }));
  (async () => {
    try {
      try {
        state.session = await api("/console/session");
      } catch (error) {
        if (error.status !== 401) throw error;
        // Read UA_TOKEN on the server so HttpOnly identity cookies work too.
        state.session = await api("/console/session", { method: "POST", body: {} });
        console.log("UA_TOKEN Cookie 验证通过，已自动登录。");
      }
      setAccount();
      void refreshPromptStatus();
      if (!location.hash) location.hash = `#${defaultRoute()}`;
      await renderRoute();
    } catch { showLogin(); }
  })();
})();
