'use strict';

(() => {
  const $ = (id) => document.getElementById(id);
  const SESSION_KEY = 'harness03.run';
  const state = {
    token: '', bootstrap: null, plugins: [], run: null,
    projects: [], sessions: [],
    project: 'default', session: '', scopeVersion: 0, savedRequest: 0, saved: [], savedCursor: '',
    starting: false, cancelling: false, timer: null, polling: false,
    pollStopped: false, approvalDecision: null, preview: null,
    uploading: false, installing: false, fieldSequence: 0, pluginRequest: 0, tasks: [], activeID: '', taskRequest: 0
  };

  function element(tag, className, text) {
    const node = document.createElement(tag);
    if (className) node.className = className;
    if (text !== undefined) node.textContent = String(text);
    return node;
  }
  function printable(value) {
    if (typeof value === 'string') return value;
    if (value === undefined) return '（未提供）';
    return JSON.stringify(value, null, 2);
  }
  const fieldNames = {
    root: '资料或保存目录', path: '路径', query: '查找关键词', limit: '最多返回条数',
    kind: '查找类型', filename: '文件名', content: '正文', text: '文本', prefix: '文本前缀',
    config: '执行设置', workspace: '相对路径基准', plugin_id: '插件', version: '版本',
    bytes: '字节数', matches: '匹配结果', entries: '目录内容', name: '名称', type: '类型',
    line: '行号', truncated: '结果已截断', limited: '结果已截断', scanned_files: '已扫描文件数',
    command: '命令', start_line: '起始行', end_line: '结束行', max_lines: '最多行数',
    total_lines: '总行数', next_start_line: '下一页起始行', ignore_case: '忽略大小写',
    glob: '文件过滤', output_mode: '输出模式', context_lines: '上下文行数',
    max_results: '最大条数', old_text: '原文本', new_text: '新文本', exit_code: '退出码',
    output: '输出', reason: '原因', scope: '作用域', ttl_seconds: '有效期（秒）',
    filesystem: '目录权限', network: '网络目标', permission_id: '权限编号',
    externalized: '已外置大结果', object_id: '对象编号', preview: '预览'
  };
  function fieldName(key) { return Object.hasOwn(fieldNames,key) ? fieldNames[key] : key; }
  function readable(value) {
    if (WireJSON.isRaw(value)) return WireJSON.display(value);
    if (Array.isArray(value)) return value.map(readable).join('\n\n');
    if (value && typeof value === 'object') return Object.entries(value).map(([key,item]) => `${fieldName(key)}：${readable(item)}`).join('\n');
    if (typeof value === 'boolean') return value ? '是' : '否';
    return value == null ? '（未提供）' : String(value);
  }
  function actionName(name) {
    const builtinActions = {
      builtin__read_file: '读取文件',
      builtin__write_file: '创建文件',
      builtin__edit_file: '编辑文件',
      builtin__mkdir: '创建目录',
      builtin__list: '列出目录',
      builtin__find: '查找文件',
      builtin__grep: '搜索代码',
      builtin__exec_command: '运行命令',
      builtin__poll_command: '查看命令输出',
      builtin__stop_command: '终止命令',
      builtin__request_permissions: '申请执行权限',
      builtin__current_time: '获取当前时间',
      builtin__task_memory_read: '查阅任务笔记',
      builtin__task_memory_update: '更新任务笔记',
      builtin__task_history_read: '查阅任务原文',
      builtin__history_search: '搜索项目历史',
      builtin__history_read: '读取历史原话',
      builtin__session_files: '查看会话文件'
    };
    if (builtinActions[name]) return builtinActions[name];
    for (const plugin of state.plugins) for (const tool of plugin.manifest.tools || []) {
      if (`${plugin.manifest.id}__${tool.name}` === name) return `${plugin.manifest.name} · ${(tool.description || tool.name).split('。')[0]}`;
    }
    return name || '操作';
  }
  function message(id, text) {
    $(id).textContent = text || '';
    $(id).hidden = !text;
  }
  function errorText(error) {
    if (typeof error === 'string') return error;
    if (error && typeof error === 'object') {
      const labels = {USER_DENIED:'你没有批准此操作',REVIEW_DENIED:'审批未通过',APPROVAL_REQUIRED:'此操作需要人工确认',CANCELLED:'任务已取消',PLUGIN_CHANGED:'插件设置已变化，请重新核对后执行',PLUGIN_DISABLED:'插件已禁用',PATH_NOT_ALLOWED:'不能访问此路径',UNSAFE_PATH:'此路径不符合安全要求',FILE_EXISTS:'文件已存在，不会覆盖',INVALID_ARGUMENTS:'输入有误',RETRY_UNSAFE:'上次结果不确定，已停止再次执行'};
      const text = [labels[error.code],error.message].filter(Boolean).join('：') || '操作没有完成';
      return text + (error.effects_unknown ? ' 此操作可能已产生变更，请先核对结果，不要直接重复执行。' : '');
    }
    return '未知错误';
  }
  async function api(path, options = {}) {
    const headers = new Headers(options.headers || {});
    if (state.token) headers.set('X-Harness-Token', state.token);
    let body = options.body;
    if (body !== undefined && !(body instanceof FormData)) {
      headers.set('Content-Type', 'application/json');
      body = JSON.stringify(body);
    }
    const controller = new AbortController();
    const timeout = setTimeout(() => controller.abort(), 20000);
    let response;
    try {
      response = await fetch(path, {
        method: options.method || 'GET', headers, body,
        credentials: 'same-origin', cache: 'no-store', signal: controller.signal
      });
      const text = await response.text();
      let data;
      try { data = text ? WireJSON.parse(text) : {}; }
      catch (error) { if (!(error instanceof SyntaxError)) throw error; throw new Error(`服务端返回了非 JSON 响应（HTTP ${response.status}）`); }
      // A run's error is a business outcome, not an unsuccessful HTTP request.
      if (!response.ok || (data && data.error && !options.runSnapshot)) {
        const err = new Error(`HTTP ${response.status} · ${errorText(data.error || response.statusText)}`);
        err.status = response.status;
        throw err;
      }
      return options.page ? {rows:data, next:response.headers.get('X-Next-Cursor') || ''} : data;
    } catch (error) {
      if (error.name === 'AbortError') throw new Error('请求超时，执行状态未知。请重新同步，不要重复发起同一操作。');
      if (error instanceof TypeError) throw new Error('无法连接本地服务，请检查服务是否仍在运行。');
      throw error;
    } finally { clearTimeout(timeout); }
  }

  function active() { return Boolean(state.run && !state.run.done); }
  function storageGet(key) {
    try { return sessionStorage.getItem(key) || ''; } catch (_) { return ''; }
  }
  function storageSet(key, value) {
    try { if (value) sessionStorage.setItem(key, value); else sessionStorage.removeItem(key); } catch (_) {}
  }
  function scopeQuery() {
    const params = new URLSearchParams({project_id:state.project});
    if (state.session) params.set('session_id',state.session);
    return params.toString();
  }
  function fillSelect(select, rows, selected, placeholder) {
    const options = rows.map(row => new Option(row.title || row.id, row.id));
    if (placeholder) options.unshift(new Option(placeholder, ''));
    select.replaceChildren(...options);
    select.value = selected;
  }
  function projectLabel(p) {
    if (!p || p.id === 'default') return '无项目';
    return p.title || p.id;
  }
  function currentProjectTitle() {
    const found = state.projects.find(p => p.id === state.project);
    return projectLabel(found);
  }
  function renderProjects() {
    const list = $('project-list');
    if (!list) return;
    list.replaceChildren();
    for (const p of state.projects) {
      const label = projectLabel(p);
      const btn = element('button', `nav-item project-item${p.id === state.project ? ' selected' : ''}`);
      btn.type = 'button';
      btn.dataset.projectId = p.id;
      btn.title = label;
      btn.append(element('span', 'item-icon', p.id === 'default' ? '○' : '◫'), element('span', 'item-title', label));
      btn.addEventListener('click', () => {
        if (busy()) return;
        if (p.id !== state.project || state.session) selectScope(p.id);
        closeSidebar();
      });
      list.append(btn);
    }
  }
  function renderSessions() {
    const list = $('session-list');
    if (!list) return;
    list.replaceChildren();
    if ($('session-count')) $('session-count').textContent = String(state.sessions.length);
    if ($('session-empty')) $('session-empty').hidden = state.sessions.length > 0;
    for (const s of state.sessions) {
      const btn = element('button', `nav-item session-item${s.id === state.session ? ' selected' : ''}`);
      btn.type = 'button';
      btn.dataset.sessionId = s.id;
      btn.title = s.title || s.id;
      const liveTask = state.tasks.find(t => t.session_id === s.id && ['running', 'waiting_approval'].includes(t.status));
      const dot = element('span', liveTask ? `task-state ${liveTask.status}` : 'session-dot');
      btn.append(dot, element('span', 'item-title', s.title || s.id));
      btn.addEventListener('click', () => {
        if (busy()) return;
        if (s.id !== state.session) selectScope(state.project, s.id);
        closeSidebar();
      });
      list.append(btn);
    }
    updateHeaderTitle();
  }
  function updateHeaderTitle() {
    const titleEl = $('header-title');
    if (!titleEl) return;
    const current = state.session && state.sessions.find(s => s.id === state.session);
    if (current && current.title) {
      titleEl.textContent = current.title;
      titleEl.title = current.title;
    } else {
      titleEl.replaceChildren(document.createTextNode('yoris '), element('span', '', 'Agent'));
      titleEl.title = '';
    }
  }
  async function selectScope(project, session = '', rememberedRun = '') {
    const generation = ++state.scopeVersion;
    state.project = project; state.session = session; state.sessions = []; state.tasks = []; state.saved = []; state.savedCursor = ''; state.activeID = '';
    state.taskRequest++; state.savedRequest++;
    clearTask(); renderTranscript(); $('saved-tasks').replaceChildren();
    $('goal').value = '';
    if ($('project-picker')) $('project-picker').value = project;
    renderProjects(); renderSessions(); syncControls();
    storageSet('harness03.project', project); storageSet('harness03.session', session);
    try {
      const list = await api('/api/sessions?project_id='+encodeURIComponent(project));
      if (generation !== state.scopeVersion) return;
      state.sessions = Array.isArray(list) ? list : [];
      if (session && !state.sessions.some(s => s.id === session)) {
        state.session = ''; storageSet('harness03.session','');
      }
      renderSessions(); syncControls();
      await Promise.all([refreshTasks(),refreshSaved()]);
      if (generation !== state.scopeVersion || state.starting || state.run) return;
      const selected = state.tasks.find(t => t.id === rememberedRun && t.session_id === state.session)
        || (state.session && state.tasks.find(t => t.session_id === state.session && t.id === state.activeID));
      if (selected) attachRun(selected.id, true, selected.goal, selected.task_id || selected.id);
    } catch (error) { if (generation === state.scopeVersion) message('history-error',error.message); }
  }
  async function loadProjects(preferred) {
    const projects = await api('/api/projects');
    state.projects = Array.isArray(projects) ? projects : [];
    const project = state.projects.some(p => p.id === preferred) ? preferred : 'default';
    fillSelect($('project-picker'), state.projects.map(p => ({ id: p.id, title: projectLabel(p) })), project);
    renderProjects();
    return project;
  }
  function showSteering(box, taskID, page) {
    const list = element('div');
    box.replaceChildren(list);
    box.hidden = !page?.messages?.length;
    if (box.hidden) return;
    const scope = scopeQuery();
    function prependPage(batch) {
      const rows = (batch.messages || []).map(item => {
        const row = element('p', 'turn-question', item.text);
        row.dataset.steerId = item.id;
        return row;
      });
      list.prepend(...rows);
      if (!batch.before) return;
      const older = element('button','button small-button','查看更早的补充');
      older.type = 'button';
      list.prepend(older);
      older.onclick = async () => {
        older.disabled = true;
        try {
          const previous = await api('/api/runs/'+encodeURIComponent(taskID)+'/steering?'+scope+'&before='+encodeURIComponent(batch.before));
          older.remove();
          prependPage(previous);
        } catch (error) {
          older.disabled = false;
          older.textContent = '重试加载更早的补充';
          older.title = error.message;
        }
      };
    }
    box.prepend(element('small','muted','任务补充'));
    prependPage(page);
  }
  function renderTranscript() {
    const box = $('session-history');
    box.replaceChildren();
    if (state.session && state.savedCursor) box.append(earlierTurnsButton());
    if (state.session) for (const t of state.saved) {
      if (t.session_id !== state.session) continue;
      if (state.run && state.run.taskID === t.id) break;
      const turn = element('article');
      turn.dataset.taskId = t.id;
      turn.append(element('p','turn-question',t.goal));
      if (t.steering?.messages?.length) {
        const box = element('div');
        showSteering(box, t.id, t.steering);
        turn.append(box);
      }
      if (t.final) {
        const answer = element('div','turn-answer');
        HarnessRender.renderMarkdown(answer,t.final); turn.append(answer);
      } else {
        const labels = {failed:'执行失败',paused:'已暂停',cancelled:'已停止',running:'执行中',queued:'等待执行'};
        turn.append(element('small','muted',labels[t.status] || t.status));
      }
      box.append(turn);
    }
    box.hidden = !box.children.length;
    if (!state.run) $('welcome').hidden = !box.hidden;
  }
  function busy() { return state.starting; }
  function syncControls() {
    const ready = Boolean(state.token);
    const occupied = busy();
    $('goal').disabled = !ready || occupied || !(state.bootstrap.model_ready || state.bootstrap.queued_workers);
    $('goal').placeholder = active() ? '任务进行中，输入补充说明或中途引导…' : '描述你的任务…';
    $('ask').disabled = !ready || occupied || !(state.bootstrap.model_ready || state.bootstrap.queued_workers) || !$('goal').value.trim();
    $('ask').hidden = false;
    $('ask').setAttribute('aria-label', state.starting ? '正在提交任务' : '发送任务');
    $('new-task').disabled = !ready || occupied;
    const isNewSession = !state.session;
    if ($('project-picker')) {
      $('project-picker').hidden = !isNewSession;
      $('project-picker').disabled = !ready || occupied || !isNewSession;
      if (state.project) $('project-picker').value = state.project;
    }
    if ($('session-project-label')) {
      $('session-project-label').hidden = isNewSession;
      $('session-project-label').textContent = currentProjectTitle();
    }
    if ($('composer-project-wrap')) {
      $('composer-project-wrap').classList.toggle('locked', !isNewSession);
      $('composer-project-wrap').title = isNewSession ? '选择新会话要绑定的项目' : '当前会话已绑定此项目；点击“新会话”可切换或新建项目';
    }
    if ($('composer-add-project')) {
      $('composer-add-project').hidden = !isNewSession;
      $('composer-add-project').disabled = !ready || occupied || !isNewSession;
    }
    if ($('add-project')) $('add-project').disabled = !ready || occupied;
    $('cancel').hidden = !active();
    $('cancel').disabled = !active() || state.cancelling;
    $('cancel').setAttribute('aria-label', state.cancelling ? '正在停止任务' : '停止任务');
    $('refresh-plugins').disabled = !ready;
    document.querySelectorAll('.tool-submit').forEach(button => { button.disabled = !ready || occupied || button.dataset.enabled !== 'true'; });
    $('plugin-zip').disabled = !ready || state.uploading || state.installing;
    $('preview-button').disabled = !ready || state.uploading || state.installing;
    $('preview-button').textContent = state.uploading ? '上传校验中…' : '上传并预览';
    $('trust').disabled = state.installing || state.uploading;
    $('install').disabled = !ready || !state.preview || !$('trust').checked || state.installing || state.uploading;
    $('install').textContent = state.installing ? '安装中…' : '信任并安装（默认禁用）';
    document.querySelectorAll('.task-link').forEach(button => { button.disabled = state.starting; });
  }
  function showGoal(goal) {
    $('user-text').textContent = goal || '';
    $('user-message').hidden = !goal;
    $('welcome').hidden = true;
    $('conversation').hidden = false;
  }
  function renderTasks() {
    $('task-list').replaceChildren();
    $('history-empty').hidden = state.tasks.length > 0;
    const liveCount = state.tasks.filter(t => ['running', 'waiting_approval'].includes(t.status)).length;
    if ($('active-task-count')) $('active-task-count').textContent = liveCount > 0 ? `${liveCount} 进行中` : (state.tasks.length ? String(state.tasks.length) : '');
    if ($('tasks-drawer') && state.tasks.some(t => t.status === 'waiting_approval' || (!t.session_id && t.status === 'running'))) {
      $('tasks-drawer').open = true;
    }
    for (const task of state.tasks) {
      const button = element('button', `task-link${state.run && state.run.id === task.id ? ' selected' : ''}`);
      button.type = 'button'; button.dataset.id = task.id;
      button.title = task.goal || '工具任务';
      const status = element('span', `task-state ${task.status}`);
      const title = element('span', 'task-title', task.goal || '工具任务');
      button.append(status, title);
      button.addEventListener('click', async () => {
        if (state.starting) return;
        if (task.session_id && task.session_id !== state.session) {
          const project = state.project;
          await selectScope(project, task.session_id);
          if (state.project !== project || state.session !== task.session_id) return;
        }
        if (!state.run || state.run.id !== task.id) attachRun(task.id, true, task.goal,task.task_id || task.id);
        closeSidebar();
      });
      $('task-list').append(button);
    }
    renderSessions();
    syncControls();
  }
  async function refreshTasks() {
    const request = ++state.taskRequest;
    try {
      const result = await api('/api/runs?'+scopeQuery());
      if (request !== state.taskRequest) return;
      if (!Array.isArray(result.tasks)) throw new Error('任务列表读取失败');
      state.tasks = result.tasks; state.activeID = result.active_id || '';
      renderTasks(); message('history-error', '');
    } catch (error) { if (request === state.taskRequest) message('history-error', error.message); }
  }
  function openSettings() { if (!$('settings-dialog').open) $('settings-dialog').showModal(); }
  function closeSidebar() { $('sidebar').classList.remove('open'); $('sidebar-backdrop').hidden = true; }

  function persistRun() {
    try {
      if (state.run) sessionStorage.setItem(SESSION_KEY, state.run.id);
      else sessionStorage.removeItem(SESSION_KEY);
    } catch (_) { /* Storage can be disabled; the current task still works. */ }
  }
  function clearTask() {
    clearTimeout(state.timer);
    state.run = null;
    state.approvalDecision = null;
    state.cancelling = false;
    state.pollStopped = false;
    $('timeline').replaceChildren();
    $('run-steering').replaceChildren(); $('run-steering').hidden = true;
    $('timeline-empty').hidden = false;
    $('welcome').hidden = false; $('conversation').hidden = true; $('activity').hidden = true;
    $('approval').hidden = true;
    $('outcome').hidden = true;
    $('poll-error').hidden = true;
    $('retry-poll').disabled = false;
    $('run-id').textContent = '尚未开始任务';
    $('run-status').textContent = '就绪';
    $('run-status').className = 'badge';
    if ($('header-usage')) { $('header-usage').textContent = ''; $('header-usage').hidden = true; }
    if ($('jump-bottom')) $('jump-bottom').hidden = true;
    message('global-error', '');
    persistRun();
    renderTasks();
  }
  function attachRun(id, recovering = false, goal = '', taskID = id) {
    clearTask();
    // Replaying from cursor 0 restores the entire timeline, not stale local data.
    state.run = { id, taskID, cursor: 0, done: false, pending: null, eventCount: 0, modelRequests: 0, messageNodes: new Map(), toolNodes: new Map(), terminalHandled: false };
    renderTranscript();
    showGoal(goal);
    $('chat-scroll').scrollTop = 0;
    $('run-id').textContent = recovering ? '正在恢复本次任务' : '任务已开始';
    $('run-status').textContent = '同步中';
    $('run-status').className = 'badge active';
    persistRun();
    renderTasks();
    poll();
  }
  async function startRun(payload) {
    if (busy()) return;
    state.starting = true;
    message('global-error', '');
    syncControls();
    try {
      payload.project_id = state.project;
      payload.session_id = payload.session_id || state.session;
      const fresh = payload.mode === 'agent' && !payload.resume_id;
      if (fresh) {
        const identity = JSON.stringify([payload.project_id,payload.session_id,payload.goal]);
        let pending;
        try { pending = JSON.parse(storageGet('harness03.submission')); } catch (_) {}
        if (!pending || pending.identity !== identity) pending = {identity,id:crypto.randomUUID()};
        storageSet('harness03.submission',JSON.stringify(pending));
        payload.client_request_id = pending.id;
      }
      const result = await api('/api/runs', { method: 'POST', body: payload });
      if (!result.id || typeof result.id !== 'string') throw new Error('服务端未返回有效任务 ID；不能确认任务已创建。');
      if (fresh) storageSet('harness03.submission','');
      if (payload.mode === 'agent' && result.session_id && result.session_id !== state.session) {
        await selectScope(state.project, result.session_id);
      }
      state.activeID = result.id;
      if (!active() || state.run.id !== result.id) attachRun(result.id, false, payload.goal || `使用工具：${actionName(payload.plugin_id + '__' + payload.tool)}`,result.task_id || result.id);
      else if (fresh) {
        state.pollStopped = false;
        clearTimeout(state.timer);
        poll();
      }
      $('goal').value = ''; $('goal').rows = 2;
      if ($('settings-dialog').open) $('settings-dialog').close();
      closeSidebar();
      refreshTasks(); refreshSaved();
    } catch (error) {
      message('global-error', `${error.message}${error.status === 409 ? ' 该任务可能已经在运行，请从任务列表查看；本次没有重复启动。' : ''}`);
    } finally {
      state.starting = false;
      syncControls();
    }
  }

  function renderEvent(event, run) {
    function setClass(el, name, on) {
      if (!el || !el.classList) return;
      if (typeof el.classList.toggle === 'function') el.classList.toggle(name, on);
      else if (on && typeof el.classList.add === 'function') el.classList.add(name);
    }
    function toolKind(name) {
      if (!name) return 'mcp';
      if (['builtin__read_file', 'builtin__write_file', 'builtin__edit_file', 'builtin__mkdir', 'builtin__session_files'].includes(name)) return 'file';
      if (['builtin__grep', 'builtin__find', 'builtin__list', 'builtin__history_search', 'builtin__history_read', 'builtin__task_history_read', 'builtin__task_memory_read', 'builtin__task_memory_update'].includes(name)) return 'search';
      if (['builtin__exec_command', 'builtin__poll_command', 'builtin__stop_command'].includes(name)) return 'command';
      if (name === 'builtin__request_permissions') return 'permission';
      return 'mcp';
    }
    function renderEditDiff(box, oldText, newText) {
      box.replaceChildren();
      const maxLines = 36;
      const delLines = String(oldText || '').split('\n');
      const addLines = String(newText || '').split('\n');
      delLines.slice(0, maxLines).forEach(line => box.append(element('span', 'diff-line diff-del', `- ${line}`)));
      if (delLines.length > maxLines) box.append(element('span', 'diff-line diff-del', `… 省略其余 ${delLines.length - maxLines} 行删除`));
      addLines.slice(0, maxLines).forEach(line => box.append(element('span', 'diff-line diff-add', `+ ${line}`)));
      if (addLines.length > maxLines) box.append(element('span', 'diff-line diff-add', `… 省略其余 ${addLines.length - maxLines} 行新增`));
    }
    function formatTokens(n) {
      if (!n || n <= 0) return '';
      return n >= 1000 ? `${(n / 1000).toFixed(1)}K tokens` : `${n} tokens`;
    }
    function updateUsageBadge() {
      const badge = $('header-usage');
      if (!badge) return;
      const parts = [];
      if (run.lastInputTokens > 0) parts.push(formatTokens(run.lastInputTokens));
      if (run.pruneCount > 0) parts.push(`折叠 ${run.pruneCount}`);
      if (run.compactCount > 0) parts.push(`摘要 ${run.compactCount}`);
      badge.textContent = parts.join(' · ');
      badge.hidden = parts.length === 0;
    }
    function toolArgSummary(args) {
      if (!args || typeof args !== 'object') return '';
      const pick = args.command || args.path || args.filename || args.query || args.reason || args.object_id;
      if (pick === undefined || pick === null || pick === '') return '';
      const text = String(pick).replace(/\s+/g, ' ').trim();
      const suffix = args.path && args.query ? ` · ${String(args.query).slice(0, 32)}` : '';
      const full = text + suffix;
      return full.length > 68 ? full.slice(0, 65) + '…' : full;
    }
    if (event.type === 'context_pruned') {
      run.pruneCount = (run.pruneCount || 0) + 1;
      updateUsageBadge();
      const item = element('li', 'event event-system');
      item.append(element('span', 'system-pill', `⚡ ${event.message || '已程序性折叠较早工具输出'}`));
      $('timeline').append(item);
      $('timeline-empty').hidden = true;
      $('activity').hidden = false;
      $('activity-text').textContent = '上下文已折叠，继续执行…';
      return;
    }
    if (event.type === 'context_compacting' || event.type === 'context_compacted') {
      $('activity').hidden = false;
      $('activity-text').textContent = event.type === 'context_compacting' ? '正在整理任务上下文…' : '上下文已整理，继续执行…';
      if (event.type === 'context_compacted') {
        run.compactCount = (run.compactCount || 0) + 1;
        updateUsageBadge();
        const item = element('li', 'event event-system');
        item.append(element('span', 'system-pill', `✦ ${event.message || '会话上下文已摘要压缩'}`));
        $('timeline').append(item);
        $('timeline-empty').hidden = true;
      }
      return;
    }
    if (event.type === 'worker_resumed') {
      for (const node of run.messageNodes.values()) {
        if (!node.complete) {
          node.complete = true;
          node.heading.textContent = '已中断 · 任务已恢复';
          setClass(node.item, 'streaming', false);
          node.item.classList.add('has-error');
        }
      }
      return;
    }
    if (event.type === 'model_usage') {
      const m = /input=(\d+)/.exec(event.message || '');
      if (m) {
        run.lastInputTokens = Number(m[1]);
        updateUsageBadge();
      }
      return;
    }
    if (event.type === 'model_request') {
      run.modelRequests++;
      $('activity').hidden = false; $('activity-text').textContent = '正在思考…';
      return;
    }
    if (['assistant_delta', 'assistant', 'final', 'assistant_incomplete'].includes(event.type)) {
      const id = event.message_id || `legacy-${run.eventCount}`;
      let node = run.messageNodes.get(id);
      if (!node) {
        const item = element('li', 'event event-assistant');
        const title = element('div', 'message-label');
        title.append(element('span', 'mini-mark', 'y'), element('span', '', 'yoris'));
        const heading = element('span', 'message-heading', '生成中');
        const body = element('div', 'event-message');
        title.append(heading); item.append(title, body);
        $('timeline').append(item); $('timeline-empty').hidden = true;
        node = { item, title, heading, body, text: '', complete: false, copyBtn: null };
        run.messageNodes.set(id, node); run.eventCount++;
      }
      if (event.type === 'assistant_delta') {
        node.text += event.message || ''; node.body.textContent = node.text;
        setClass(node.item, 'streaming', true);
        $('activity').hidden = true;
      } else if (event.type === 'assistant_incomplete') {
        node.complete = true; node.heading.textContent = '已中断 · 内容未完成';
        setClass(node.item, 'streaming', false);
        node.item.classList.add('has-error');
      } else {
        node.text = event.message || ''; node.complete = true; node.heading.textContent = '';
        setClass(node.item, 'streaming', false);
        HarnessRender.renderMarkdown(node.body, node.text);
        if (!node.copyBtn && node.text && typeof navigator !== 'undefined' && navigator.clipboard) {
          const btn = element('button', 'msg-copy-btn', '复制');
          if (typeof btn.addEventListener === 'function') {
            btn.type = 'button';
            btn.addEventListener('click', async () => {
              try {
                await navigator.clipboard.writeText(node.text);
                btn.textContent = '已复制';
                btn.classList.add('copied');
                setTimeout(() => { btn.textContent = '复制'; btn.classList.remove('copied'); }, 1500);
              } catch (_) {}
            });
            node.title.append(btn);
            node.copyBtn = btn;
          }
        }
      }
      return;
    }
    if (event.tool) {
      const call = event.call_id || (event.response && event.response.call_id) || event.tool;
      const id = `${event.step_id || 0}:${call}`;
      let node = run.toolNodes.get(id);
      if (!node) {
        const item = element('li', 'event event-tool');
        const card = element('details', 'tool-card');
        card.dataset.kind = toolKind(event.tool);
        setClass(card, 'is-running', true);
        const summary = element('summary');
        const title = element('span', 'tool-name', actionName(event.tool));
        const preview = element('span', 'tool-preview', '');
        const status = element('span', 'tool-state', '执行中'); const body = element('div', 'tool-body');
        summary.append(title, preview, status); card.append(summary, body); item.append(card); $('timeline').append(item);
        node = { card, preview, status, body }; run.toolNodes.set(id, node); run.eventCount++;
      }
      if (event.arguments !== undefined) {
        if (event.tool === 'builtin__edit_file' && event.arguments && typeof event.arguments === 'object'
          && typeof event.arguments.old_text === 'string' && typeof event.arguments.new_text === 'string') {
          if (!node.diff) {
            node.diff = element('div', 'diff-view');
            node.body.append(element('h4', '', '代码变更'), node.diff);
          }
          renderEditDiff(node.diff, event.arguments.old_text, event.arguments.new_text);
        }
        if (!node.arguments) { node.arguments = element('pre'); node.body.append(element('h4', '', '操作内容'), node.arguments); }
        node.arguments.textContent = readable(event.arguments);
        const hint = toolArgSummary(event.arguments);
        if (hint && node.preview) node.preview.textContent = hint;
      }
      if (event.type === 'approval_required') {
        node.status.textContent = '等待确认';
        setClass(node.card, 'is-running', false);
      } else if (event.type === 'approved') {
        node.status.textContent = '已批准 · 执行中';
        setClass(node.card, 'is-running', true);
      }
      if (event.response) {
        const response = event.response;
        setClass(node.card, 'is-running', false);
        node.status.textContent = response.ok ? `已完成${event.milliseconds ? ' · ' + (event.milliseconds / 1000).toFixed(1) + ' 秒' : ''}` : response.error && response.error.code === 'USER_DENIED' ? '已拒绝' : '未完成';
        if (!node.result) { node.result = element('pre'); node.body.append(element('h4', '', '执行结果'), node.result); }
        node.result.textContent = response.ok ? readable(response.result) : errorText(response.error);
        if (!response.ok) node.card.classList.add('has-error');
        if (response.effects_unknown && !node.warning) { node.warning = element('p', 'notice warning-note', '操作可能已产生变更，请先核对实际结果，不要直接重复执行。'); node.body.append(node.warning); }
      }
      $('timeline-empty').hidden = true;
      if (event.type === 'tool_start') { $('activity').hidden = false; $('activity-text').textContent = '正在执行操作…'; }
      return;
    }
    if (event.type === 'aborted') { $('activity').hidden = true; }
  }
  function metaRow(parent, label, value) {
    parent.append(element('dt', '', label), element('dd', '', printable(value)));
  }
  function renderApproval(pending) {
    const previous = state.run.pending;
    state.run.pending = pending || null;
    if (!pending) {
      $('approval').hidden = true;
      state.approvalDecision = null;
      return;
    }
    if (!previous || previous.id !== pending.id) {
      state.approvalDecision = null;
      $('approval-meta').replaceChildren();
      metaRow($('approval-meta'), '操作', actionName(pending.tool));
      metaRow($('approval-meta'), '确认原因', pending.reason || '此操作需要确认');
      const context = pending.context || {};
      metaRow($('approval-meta'), '执行目录', context.workspace || '—');
      $('approval-arguments').textContent = readable(pending.arguments);
      $('approval-context').textContent = readable(context.execution ? {执行环境: context.execution, 工具设置: context.config || {}} : context.config || {});
      $('approval-feedback').textContent = '';
    }
    $('approval').hidden = false;
    $('activity').hidden = true;
    const waiting = state.approvalDecision === pending.id;
    $('approve').disabled = waiting || state.cancelling;
    $('reject').disabled = waiting || state.cancelling;
  }
  function showSnapshot(snapshot, run) {
    if (!Number.isSafeInteger(snapshot.next) || snapshot.next < run.cursor || !Array.isArray(snapshot.events)) {
      throw new Error('任务进展格式异常，已停止同步。');
    }
    const scroll = $('chat-scroll');
    const follow = scroll.scrollHeight - scroll.scrollTop - scroll.clientHeight < 130;
    if (snapshot.goal) showGoal(snapshot.goal);
    if (snapshot.steering) {
      showSteering($('run-steering'),run.taskID,snapshot.steering);
      run.lastSteering = snapshot.steering.messages?.at(-1)?.id || '';
    }
    for (const event of snapshot.events) renderEvent(event, run);
    run.cursor = snapshot.next; run.done = snapshot.done === true;
    const labels = { queued: '等待执行', running: '进行中', waiting_approval: '等待确认', completed: '已完成', failed: '执行失败', cancelled: '已停止', paused: '已暂停' };
    $('run-id').textContent = `本次任务 · ${run.eventCount} 项进展`;
    $('run-status').textContent = labels[snapshot.status] || '同步中';
    $('run-status').className = `badge ${snapshot.status === 'waiting_approval' ? 'warning' : snapshot.status === 'failed' ? 'error' : active() ? 'active' : ''}`;
    renderApproval(run.done ? null : snapshot.pending);
    const summary = state.tasks.find(task => task.id === run.id);
    if (summary) summary.status = snapshot.status;
    if (run.done) {
      if (state.activeID === run.id) state.activeID = '';
      $('activity').hidden = true;
      for (const node of run.messageNodes.values()) {
        if (!node.complete) { node.complete = true; node.heading.textContent = '已中断 · 内容未完成'; node.item.classList.add('has-error'); }
      }
      $('outcome').hidden = snapshot.status === 'completed' && Boolean(snapshot.final);
      $('outcome-heading').textContent = labels[snapshot.status] || '任务结束';
      $('outcome-note').textContent = snapshot.status === 'completed' ? '操作结果见上方。' : '已完成的操作和文件会保留；未完成的内容不代表最终结果。';
      $('final-text').hidden = true;
      $('run-error').textContent = snapshot.error ? errorText(snapshot.error) : '';
      $('error-details').hidden = !snapshot.error;
      state.cancelling = false;
      if (snapshot.final && ![...run.messageNodes.values()].some(node => node.complete && node.text === snapshot.final)) {
        renderEvent({type:'final', message_id:'saved-final', message:snapshot.final}, run);
      }
      if (!run.terminalHandled) { run.terminalHandled = true; refreshPlugins(); refreshTasks(); refreshSaved(); }
    }
    syncControls();
    if (follow) scroll.scrollTop = scroll.scrollHeight;
  }
  function schedulePoll() {
    clearTimeout(state.timer);
    if (active() && !state.pollStopped && !document.hidden) state.timer = setTimeout(poll, 650);
  }
  async function poll() {
    if (!active() || state.polling || state.pollStopped || document.hidden) return;
    const run = state.run;
    state.polling = true;
    try {
      const snapshot = await api(`/api/runs/${encodeURIComponent(run.id)}?after=${run.cursor}&last_steering=${encodeURIComponent(run.lastSteering || '')}&${scopeQuery()}`, { runSnapshot: true });
      if (state.run !== run) return;
      if (snapshot.id !== run.id) throw new Error('任务 ID 不匹配，已停止同步以避免串任务。');
      showSnapshot(snapshot, run);
      $('poll-error').hidden = true;
    } catch (error) {
      if (state.run === run) {
        state.pollStopped = true;
        $('poll-error').hidden = false;
        $('poll-error-text').textContent = `${error.message} 页面无法确认最终状态，请重新同步。审批不会被自动批准。`;
        if (error.status === 404 || error.status === 410) {
          run.done = true;
          if (state.activeID === run.id) state.activeID = '';
          $('activity').hidden = true;
          state.cancelling = false;
          renderApproval(null);
          $('run-status').textContent = '记录不可用';
          $('run-status').className = 'badge warning';
          $('outcome').hidden = false;
          $('outcome-heading').textContent = '无法恢复此任务';
          $('outcome-note').textContent = '服务端确认此任务不存在或记录已过期，不能据此判断以前的业务结果。可点击“新任务”清空本页记录，已产生的文件不会撤销。';
          $('final-text').hidden = true;
          $('run-error').hidden = true;
          $('retry-poll').disabled = true;
          syncControls();
        }
      }
    } finally {
      state.polling = false;
      schedulePoll();
    }
  }
  async function decide(approve) {
    if (!active() || !state.run.pending || state.approvalDecision) return;
    const run = state.run;
    const approvalID = run.pending.id;
    state.approvalDecision = approvalID;
    $('approve').disabled = true;
    $('reject').disabled = true;
    $('approval-feedback').textContent = '提交决定中…';
    try {
      await api(`/api/runs/${encodeURIComponent(run.id)}/approve?${scopeQuery()}`, {
        method: 'POST', body: { approval_id: approvalID, approve }
      });
      if (state.run === run) $('approval-feedback').textContent = `已发送${approve ? '批准' : '拒绝'}，等待服务端结果…`;
    } catch (error) {
      if (state.run === run && run.pending && run.pending.id === approvalID) {
        state.approvalDecision = null;
        $('approval-feedback').textContent = error.message;
        $('approve').disabled = state.cancelling;
        $('reject').disabled = state.cancelling;
      }
    }
    if (state.run === run) {
      state.pollStopped = false;
      clearTimeout(state.timer);
      poll();
    }
  }
  async function cancel() {
    if (!active() || state.cancelling) return;
    const run = state.run;
    state.cancelling = true;
    syncControls();
    if (run.pending) renderApproval(run.pending);
    try {
      await api(`/api/runs/${encodeURIComponent(run.id)}/cancel?${scopeQuery()}`, { method: 'POST', body: {} });
      if (state.run === run) {
        state.pollStopped = false;
        clearTimeout(state.timer);
        poll();
      }
    } catch (error) {
      if (state.run === run) {
        state.cancelling = false;
        message('global-error', `取消请求未确认：${error.message}`);
        syncControls();
        if (run.pending) renderApproval(run.pending);
      }
    }
  }

  // Flat primitive schemas match the host's deliberately small schema dialect.
  function schemaField(key, property, required, current, toolField) {
    const wrapper = element('div', toolField ? 'tool-field' : 'config-field');
    const id = `schema-field-${++state.fieldSequence}`;
    const label = element('label', 'field-label', `${fieldName(key)}${required ? '（必填）' : '（可选）'}`);
    label.htmlFor = id;
    let input;
    const enumValues = Array.isArray(property.enum) ? property.enum : [];
    if (enumValues.length || property.type === 'boolean') {
      input = element('select');
      input.append(new Option('请选择', ''));
      if (enumValues.length) {
        enumValues.forEach((value, index) => input.append(new Option(printable(value), String(index))));
        const selected = enumValues.findIndex((value) => JSON.stringify(value) === JSON.stringify(current));
        if (selected >= 0) input.value = String(selected);
      } else {
        input.append(new Option('是', 'true'), new Option('否', 'false'));
        if (typeof current === 'boolean') input.value = WireJSON.display(current);
      }
    } else if (property.type === 'string') {
      input = element(toolField ? 'textarea' : 'input');
      if (toolField) input.rows = 2;
      else input.type = 'text';
      if (current !== undefined) input.value = WireJSON.display(current);
    } else if (!['number', 'integer'].includes(property.type)) {
      input = element('textarea'); input.rows = 3; input.placeholder = '请输入 JSON';
      if (current !== undefined) input.value = JSON.stringify(current);
    } else {
      input = element('input');
      input.type = 'number';
      input.step = property.type === 'integer' ? '1' : 'any';
      if (current !== undefined) input.value = WireJSON.display(current);
    }
    input.id = id;
    input.name = key;
    input.required = toolField && required;
    wrapper.append(label, input);
    if (property.description) {
      const help = element('p', 'field-help', property.description);
      help.id = `${id}-help`;
      input.setAttribute('aria-describedby', help.id);
      wrapper.append(help);
    }
    function read(omitOptional) {
      const raw = input.value;
      if (raw === '' && omitOptional && !required) return { omitted: true };
      let value;
      if (enumValues.length) {
        if (raw === '') throw new Error(`${key}：请选择枚举值。`);
        value = enumValues[Number(raw)];
      } else if (property.type === 'boolean') {
        if (raw === '') throw new Error(`${key}：请选择 true 或 false。`);
        value = raw === 'true';
      } else if (property.type === 'string') {
        value = raw;
      } else if (property.type === 'number' || property.type === 'integer') {
        if (raw.trim() === '') throw new Error(`${key}：请输入数字。`);
        value = WireJSON.number(raw);
      } else {
        try { value = WireJSON.parse(raw); } catch (error) { throw new Error(`${key}：${error.message}`); }
      }
      return { value };
    }
    return { wrapper, input, label, read };
  }
  function permissionTags(parent, permissions) {
    parent.replaceChildren();
    const values = Array.isArray(permissions) ? permissions : [];
    if (!values.length) parent.append(element('span', 'permission', '无声明权限'));
    const labels = {'filesystem:read':'读取本地资料','filesystem:write':'保存本地文件'};
    for (const value of values) parent.append(element('span', 'permission', Object.hasOwn(labels,value) ? labels[value] : value));
  }
  async function mutatePlugin(path, body, feedback, button) {
    button.disabled = true;
    feedback.className = 'notice plugin-message';
    feedback.hidden = false;
    feedback.textContent = '提交中…';
    try {
      await api(path, { method: 'POST', body });
      feedback.textContent = '服务端已接受变更，正在刷新真实状态…';
      await refreshPlugins();
    } catch (error) {
      feedback.className = 'notice danger plugin-message';
      feedback.textContent = error.message;
      button.disabled = false;
    }
  }
  function pluginCard(plugin) {
    const manifest = plugin.manifest;
    const card = element('article', 'panel plugin-card');
    const top = element('div', 'plugin-card-top');
    const identity = element('div', 'plugin-identity');
    const icon = element('span', 'plugin-icon');
    const image = element('img');
    image.src = '/static/plug.svg'; image.alt = ''; image.width = 17; image.height = 17;
    icon.append(image);
    const names = element('div');
    names.append(element('h3', '', manifest.name), element('p', 'mono', `${manifest.id} · v${manifest.version}`));
    identity.append(icon, names);
    const toggle = element('button', `button small-button ${plugin.enabled ? '' : 'primary'}`, plugin.enabled ? '禁用插件' : '启用插件');
    toggle.type = 'button';
    toggle.setAttribute('aria-label', `${plugin.enabled ? '禁用' : '启用'}插件 ${manifest.id}`);
    const feedback = element('p', 'notice plugin-message');
    feedback.hidden = true;
    toggle.addEventListener('click', () => mutatePlugin('/api/plugins/enable', { plugin_id: manifest.id, enabled: !plugin.enabled }, feedback, toggle));
    top.append(identity, toggle);
    card.append(top);
    const description = element('p', 'plugin-description', manifest.description);
    card.append(description, element('span', `badge ${plugin.enabled ? 'active' : ''}`, plugin.enabled ? '已启用 · Agent 可用' : '已禁用 · 不向 Agent 开放'));
    const permissions = element('div', 'permissions');
    permissionTags(permissions, manifest.permissions);
    card.append(permissions);
    const config = plugin.config || {};
    if (Object.hasOwn(config, 'root')) {
      const root = element('div', 'root-line');
      root.append(element('strong', '', '此插件使用的目录'));
      const path = String(config.root);
      root.append(element('code', '', path.startsWith('/') ? path : `${state.bootstrap.workspace}/${path}`));
      card.append(root);
    }
    const configDetails = element('details', 'plugin-details');
    configDetails.append(element('summary', '', '插件设置'));
    const schema = manifest.config_schema || {};
    const required = new Set(schema.required || []);
    for (const [key, property] of Object.entries(schema.properties || {})) {
      const form = element('form', 'config-form');
      const field = schemaField(key, property, required.has(key), config[key], false);
      const row = element('div', 'config-row');
      const save = element('button', 'button small-button', '保存配置');
      save.type = 'submit';
      save.setAttribute('aria-label', `保存 ${manifest.id} 配置 ${key}`);
      row.append(field.input, save);
      const help = field.wrapper.querySelector('.field-help');
      field.wrapper.replaceChildren(field.label, row);
      if (help) field.wrapper.append(help);
      form.append(field.wrapper);
      form.addEventListener('submit', (event) => {
        event.preventDefault();
        try {
          const parsed = field.read(false);
          mutatePlugin('/api/plugins/config', { plugin_id: manifest.id, key, value: parsed.value }, feedback, save);
        } catch (error) {
          feedback.hidden = false; feedback.className = 'notice danger plugin-message'; feedback.textContent = error.message;
        }
      });
      configDetails.append(form);
    }
    if (!Object.keys(schema.properties || {}).length) configDetails.append(element('p', 'field-help', '此插件没有可配置字段。'));
    if (active()) configDetails.append(element('p', 'field-help', '任务执行期间变更配置 / 启停，可能使待审批调用失效；不会自动套用新配置。'));
    card.append(configDetails);
    const tools = element('details', 'plugin-details');
    tools.append(element('summary', '', `直接调用工具 · ${(manifest.tools || []).length} 项`));
    for (const tool of manifest.tools || []) {
      const box = element('section', 'tool-box');
      const heading = element('div', 'tool-heading');
      heading.append(element('h4', '', (tool.description || tool.name).split('。')[0]));
      heading.append(element('span', 'badge', '执行前由模型审核'));
      box.append(heading, element('p', 'tool-description', tool.description));
      const form = element('form', 'tool-form');
      const fields = [];
      const toolSchema = tool.input_schema || {};
      const rawMode = Object.keys(toolSchema).some((key) => !['type', 'properties', 'required', 'additionalProperties', 'description', '$schema'].includes(key)) || !toolSchema.properties;
      const rawInput = element('textarea'); rawInput.rows = 4; rawInput.value = '{}';
      if (rawMode) { form.append(element('label', 'field-label', '完整工具参数（JSON 对象）'), rawInput); }
      const needed = new Set(toolSchema.required || []);
      for (const [key, property] of Object.entries(rawMode ? {} : (toolSchema.properties || {}))) {
        const field = schemaField(key, property, needed.has(key), undefined, true);
        fields.push([key, field]);
        form.append(field.wrapper);
      }
      const submit = element('button', 'button tool-submit', '直接运行工具');
      submit.type = 'submit';
      submit.dataset.enabled = String(Boolean(plugin.enabled));
      submit.setAttribute('aria-label', `直接运行工具 ${manifest.id} ${tool.name}`);
      const formError = element('p', 'notice danger');
      formError.hidden = true;
      form.append(submit, formError);
      form.append(element('p', 'field-help', plugin.enabled ? '独立执行此工具，结果会显示在对话区。' : '插件已禁用，请先启用再执行。'));
      form.addEventListener('submit', (event) => {
        event.preventDefault();
        if (!plugin.enabled || busy()) return;
        let argumentsObject = Object.create(null);
        try {
          if (rawMode) { argumentsObject = WireJSON.parse(rawInput.value); if (!argumentsObject || WireJSON.isRaw(argumentsObject) || Array.isArray(argumentsObject) || typeof argumentsObject !== 'object') throw new Error('参数必须是 JSON 对象。'); }
          for (const [key, field] of fields) {
            const parsed = field.read(true);
            if (!parsed.omitted) argumentsObject[key] = parsed.value;
          }
          formError.hidden = true;
          startRun({ mode: 'tool', plugin_id: manifest.id, tool: tool.name, arguments: argumentsObject });
        } catch (error) { formError.hidden = false; formError.textContent = error.message; }
      });
      box.append(form);
      tools.append(box);
    }
    card.append(tools, feedback);
    return card;
  }
  async function refreshPlugins() {
    const request = ++state.pluginRequest;
    $('refresh-plugins').disabled = true;
    try {
      const plugins = await api('/api/plugins');
      if (request !== state.pluginRequest) return;
      if (!Array.isArray(plugins)) throw new Error('服务端插件列表格式无效。');
      state.plugins = plugins;
      $('plugins').replaceChildren(...plugins.map(pluginCard));
      if (!plugins.length) $('plugins').append(element('div', 'panel loading-message', '尚无已安装插件。可从下方导入可信 ZIP。'));
      $('plugin-count').textContent = `${plugins.filter((plugin) => plugin.enabled).length}/${plugins.length}`;
      message('plugin-error', '');
    } catch (error) {
      if (request === state.pluginRequest) message('plugin-error', `插件快照读取失败：${error.message} 当前卡片可能不是最新状态，请刷新。`);
    } finally { syncControls(); }
  }

  function clearPreview() {
    state.preview = null;
    $('preview').hidden = true;
    $('trust').checked = false;
    syncControls();
  }
  async function upload(event) {
    event.preventDefault();
    if (state.uploading || state.installing) return;
    const file = $('plugin-zip').files[0];
    if (!file) return;
    clearPreview();
    message('import-error', '');
    message('import-status', '');
    state.uploading = true;
    syncControls();
    try {
      const form = new FormData();
      form.append('file', file);
      const preview = await api('/api/plugins/preview', { method: 'POST', body: form });
      if (!preview.id || !preview.manifest) throw new Error('服务端没有返回有效安装预览。');
      state.preview = preview;
      const manifest = preview.manifest;
      $('preview-meta').replaceChildren();
      metaRow($('preview-meta'), '名称', manifest.name);
      metaRow($('preview-meta'), '版本', manifest.version);
      metaRow($('preview-meta'), '说明', manifest.description);
      permissionTags($('preview-permissions'), manifest.permissions);
      $('preview-manifest').textContent = (manifest.tools || []).map(tool => `${tool.description || tool.name}（执行前由模型审核）`).join('\n\n');
      $('preview').hidden = false;
    } catch (error) { message('import-error', `上传 / 校验失败：${error.message}`); }
    finally { state.uploading = false; syncControls(); }
  }
  async function install() {
    if (!state.preview || !$('trust').checked || state.installing) return;
    const preview = state.preview;
    state.installing = true;
    message('import-error', '');
    message('import-status', '');
    syncControls();
    try {
      const result = await api('/api/plugins/install', {
        method: 'POST', body: { preview_id: preview.id, trust: true }
      });
      if (!result.id) throw new Error('服务端未返回安装 ID；请刷新插件核对状态，勿重复安装。');
      clearPreview();
      $('plugin-zip').value = '';
      message('import-status', `服务端已安装 ${result.id}，安装后默认禁用。请在插件卡片中核对、配置并显式启用。`);
      await refreshPlugins();
    } catch (error) { message('import-error', `安装未确认：${error.message}`); }
    finally { state.installing = false; syncControls(); }
  }

  $('agent-form').addEventListener('submit', (event) => {
    event.preventDefault();
    const goal = $('goal').value.trim();
    if (goal) startRun({ mode: 'agent', goal });
  });
  $('new-task').addEventListener('click', () => {
    if (busy()) return;
    selectScope(state.project); $('goal').rows = 2; $('goal').focus(); closeSidebar();
  });
  $('project-picker').addEventListener('change', event => selectScope(event.target.value));
  function openNewProjectDialog() {
    $('project-title').value = '';
    message('project-error', '');
    $('project-dialog').showModal();
    $('project-title').focus();
  }
  $('add-project').addEventListener('click', openNewProjectDialog);
  if ($('composer-add-project')) $('composer-add-project').addEventListener('click', openNewProjectDialog);
  $('dismiss-project').addEventListener('click',() => $('project-dialog').close());
  $('project-form').addEventListener('submit', async event => {
    event.preventDefault();
    const title = $('project-title').value.trim(); if (!title) return;
    const button = event.currentTarget.querySelector('[type=submit]');
    if (button.disabled) return;
    button.disabled = true;
    try {
      const created = await api('/api/projects',{method:'POST',body:{title}});
      await loadProjects(created.id); await selectScope(created.id);
      $('project-dialog').close(); $('goal').focus();
    } catch (error) { message('project-error',error.message); }
    finally { button.disabled = false; }
  });
  $('goal').addEventListener('input', () => {
    $('goal').rows = Math.min(6, Math.max(2, $('goal').value.split('\n').length)); syncControls();
  });
  $('goal').addEventListener('keydown', event => {
    if (event.key === 'Enter' && !event.shiftKey && !event.isComposing && event.keyCode !== 229) {
      event.preventDefault();
      if (!$('ask').disabled) $('agent-form').requestSubmit();
    }
  });
  for (const id of ['open-settings', 'header-settings', 'composer-settings']) $(id).addEventListener('click', openSettings);
  $('close-settings').addEventListener('click', () => $('settings-dialog').close());
  function applyTheme(theme) {
    if (theme === 'dark') document.documentElement.dataset.theme = 'dark';
    else delete document.documentElement.dataset.theme;
    try { localStorage.setItem('yoris.theme', theme); } catch (_) {}
  }
  try {
    const savedTheme = localStorage.getItem('yoris.theme');
    if (savedTheme === 'dark' || savedTheme === 'light') applyTheme(savedTheme);
  } catch (_) {}
  if ($('theme-toggle')) {
    $('theme-toggle').addEventListener('click', () => {
      applyTheme(document.documentElement.dataset.theme === 'dark' ? 'light' : 'dark');
    });
  }
  if ($('chat-scroll') && $('jump-bottom')) {
    $('chat-scroll').addEventListener('scroll', () => {
      const s = $('chat-scroll');
      const gap = s.scrollHeight - s.scrollTop - s.clientHeight;
      $('jump-bottom').hidden = gap < 180 || $('conversation').hidden;
    });
    $('jump-bottom').addEventListener('click', () => {
      $('chat-scroll').scrollTo({ top: $('chat-scroll').scrollHeight, behavior: 'smooth' });
    });
  }
  function setSidebarCollapsed(collapsed) {
    const shell = $('app-shell');
    if (!shell) return;
    shell.classList.toggle('sidebar-collapsed', collapsed);
    if ($('expand-sidebar')) $('expand-sidebar').hidden = !collapsed;
    try { localStorage.setItem('yoris.sidebar', collapsed ? 'collapsed' : 'open'); } catch (_) {}
  }
  try {
    if (localStorage.getItem('yoris.sidebar') === 'collapsed') setSidebarCollapsed(true);
  } catch (_) {}
  if ($('collapse-sidebar')) $('collapse-sidebar').addEventListener('click', () => setSidebarCollapsed(true));
  if ($('expand-sidebar')) $('expand-sidebar').addEventListener('click', () => setSidebarCollapsed(false));
  $('open-sidebar').addEventListener('click', () => { $('sidebar').classList.add('open'); $('sidebar-backdrop').hidden = false; });
  $('close-sidebar').addEventListener('click', closeSidebar);
  $('sidebar-backdrop').addEventListener('click', closeSidebar);
  document.querySelectorAll('[data-prompt]').forEach(button => button.addEventListener('click', () => {
    if (busy()) return;
    $('goal').value = button.dataset.prompt; $('goal').focus(); syncControls();
  }));
  document.addEventListener('keydown', event => {
    if (event.key === 'Escape') closeSidebar();
    if ((event.metaKey || event.ctrlKey) && event.key.toLowerCase() === 'k') {
      event.preventDefault();
      if (!$('new-task').disabled) $('new-task').click();
    }
    if ((event.metaKey || event.ctrlKey) && event.key === '\\') {
      event.preventDefault();
      const shell = $('app-shell');
      if (shell) setSidebarCollapsed(!shell.classList.contains('sidebar-collapsed'));
    }
  });
  $('cancel').addEventListener('click', cancel);
  $('approve').addEventListener('click', () => decide(true));
  $('reject').addEventListener('click', () => decide(false));
  $('retry-poll').addEventListener('click', () => {
    state.pollStopped = false;
    $('poll-error').hidden = true;
    clearTimeout(state.timer);
    poll();
  });
  $('refresh-plugins').addEventListener('click', refreshPlugins);
  $('upload-form').addEventListener('submit', upload);
  $('trust').addEventListener('change', syncControls);
  $('install').addEventListener('click', install);
  $('plugin-zip').addEventListener('change', () => {
    clearPreview(); message('import-error', ''); message('import-status', '');
  });
  document.addEventListener('visibilitychange', () => {
    clearTimeout(state.timer);
    if (!document.hidden && active() && !state.pollStopped) poll();
  });

  function earlierTurnsButton() {
    const button = element('button','button small-button','查看更早的任务');
    button.type = 'button';
    button.onclick = () => { button.disabled = true; refreshSaved(true); };
    return button;
  }
  async function refreshSaved(older = false) {
    const box = $('saved-tasks');
    if (!box) return;
    const request = ++state.savedRequest;
    try {
      const before = older === true && state.savedCursor;
      const page = await api('/api/tasks?'+scopeQuery()+(before ? '&before='+encodeURIComponent(before) : ''), {page:true});
      if (request !== state.savedRequest) return;
      state.saved = before ? [...page.rows,...state.saved] : page.rows;
      state.savedCursor = page.next;
      const tasks = state.saved;
      renderTranscript();
      box.replaceChildren();
      if (state.savedCursor) box.append(earlierTurnsButton());
      const labels = {running:'未结束', completed:'已完成', paused:'已暂停', cancelled:'已取消', failed:'失败', queued:'等待执行'};
      for (const task of tasks) {
        const card = element('div', 'panel');
        card.dataset.taskId = task.id;
        card.append(element('p', '', task.goal || task.id), element('small', '', labels[task.status] || task.status));
        if (task.final) {
          const details = element('details');
          details.append(element('summary', '', '查看结果'), element('p', '', task.final));
          card.append(details);
        } else if (task.status !== 'cancelled') {
          const button = element('button', 'button small-button primary', '继续任务');
          button.disabled = task.blocked || (task.controls || []).some(c => c.kind === 'approval' && !c.decision) || busy()
            || state.tasks.some(r => r.task_id === task.id && ['running', 'waiting_approval'].includes(r.status));
          button.onclick = () => startRun({mode:'agent', resume_id:task.id, session_id:task.session_id, goal:task.goal});
          card.append(button);
        }
        if (task.status === 'paused' || task.status === 'queued') {
          const stop = element('button', 'button small-button', '停止任务');
          stop.onclick = async () => {
            stop.disabled = true;
            try {
              await api('/api/task-controls',{method:'POST',body:{project_id:state.project,session_id:task.session_id,task_id:task.id,decision:'cancel'}});
              await refreshSaved();
            } catch (error) { stop.disabled = false; message('global-error',error.message); }
          };
          card.append(stop);
        }
        for (const control of task.controls || []) {
          if (task.status === 'cancelled' || control.decision || control.applied || control.kind !== 'approval') continue;
          const panel = element('div', 'panel');
          const payload = control.payload || {};
          panel.append(element('p', '', payload.reason || '需要确认后才能继续'));
          panel.append(element('p', '', actionName(payload.tool)));
          if (payload.arguments) panel.append(element('pre', '', readable(payload.arguments)));
          if (payload.warning) panel.append(element('small', '', payload.warning));
          const choices = [['approve', '批准'], ['reject', '拒绝']];
          for (const [decision, label] of choices) {
            const button = element('button', `button small-button${decision === 'approve' ? ' primary' : ''}`, label);
            button.onclick = async () => {
              button.disabled = true;
              try {
                await api('/api/task-controls', {method:'POST', body:{project_id:state.project,session_id:task.session_id,task_id:task.id, request_id:control.id, decision}});
                await refreshSaved();
              } catch (e) { button.disabled = false; message('global-error', e.message); }
            };
            panel.append(button);
          }
          panel.append(element('small', '', '也可以保持暂停，稍后再处理。'));
          card.append(panel);
        }
        if (task.archive_status === 'uploading') card.append(element('small', '', '归档尚未完成，本地状态仍保留。'));
        box.append(card);
      }
    } catch (e) { if (request === state.savedRequest) { box.textContent = e.message; renderTranscript(); } }
  }
  $('refresh-saved').addEventListener('click',refreshSaved);
  async function initialize() {
    try {
      const bootstrap = await api('/api/bootstrap');
      if (!bootstrap.token) throw new Error('服务端没有返回应用令牌。');
      state.bootstrap = bootstrap;
      state.token = bootstrap.token;
      $('model').textContent = bootstrap.model || '未配置';
      if ($('header-model')) {
        $('header-model').textContent = bootstrap.model || '';
        $('header-model').hidden = !bootstrap.model;
      }
      $('workspace').textContent = bootstrap.workspace || '未提供';
      if ($('workspace-short') && bootstrap.workspace) {
        const base = bootstrap.workspace.replace(/\/+$/, '').split('/').pop() || bootstrap.workspace;
        $('workspace-short').textContent = base;
        $('workspace-short').title = bootstrap.workspace;
        if ($('workspace-avatar')) $('workspace-avatar').textContent = base.slice(0, 1).toUpperCase();
      }
      $('budget').textContent = `最多 ${bootstrap.max_turns} 次分析、${bootstrap.max_calls} 次操作，${bootstrap.timeout}`;
      $('connection').textContent = '已连接本地服务';
      $('connection').className = 'connection active';
      message('model-note', (bootstrap.model_ready || bootstrap.queued_workers) ? '' : '智能分析尚未配置。请按启动说明在本机配置模型服务，勿把密钥填在问题里；现在仍可管理插件和直接使用能力。');
      syncControls();
      const saved = storageGet(SESSION_KEY);
      const project = await loadProjects(storageGet('harness03.project'));
      await Promise.all([refreshPlugins(), selectScope(project,storageGet('harness03.session'),saved)]);
    } catch (error) {
      $('connection').textContent = '连接失败';
      $('connection').className = 'connection error';
      message('global-error', `连接失败：${error.message} 请检查本机服务后刷新页面。`);
    }
  }
  // Keep background tasks and approval badges current while viewing another task.
  setInterval(() => { if (state.token && !document.hidden) refreshTasks(); }, 2500);
  initialize();
})();
