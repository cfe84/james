(function() {
  'use strict';

  // Temporary push cutover gate. Keep the legacy timers available until all
  // supported clients advertise watch/reconcile behavior.
  const PUSH_FIRST = true;
  const POLL_INTERVAL = 5000;
  const RECOVERY_POLL_INTERVAL = 60000;
  let ws = null;
  let currentSession = null;
  let pollTimer = null;
  let chatPollTimer = null;
  let dashboardRefresh = null;
  let chatRefresh = null;
  let chatGeneration = 0;
  let requestQueue = [];
  let requestId = 0;
  let lastChatHTML = '';
  let currentSessionStatus = '';
  let currentSessionMP = '';
  let currentSessionAgent = '';
  let sessionDefaultModel = '';
  let sessionDefaultEffort = '';
  let sessionDefaultContext = '';
  let overrideModel = '';   // temporary per-conversation model override ('' = default)
  let overrideEffort = '';  // temporary per-conversation effort override ('' = default)
  let overrideContext = ''; // temporary per-conversation context-tier override ('' = default)
  let queuedMessages = { items: [] };
  // Chat history pagination state (mirrors hem/pkg/ui/chat.go). chatConversation
  // holds ONLY server turns (queued messages are tracked separately above).
  let chatConversation = [];   // merged server turns: older (scroll-loaded) + recent (latest poll)
  let chatRecentCount = 0;     // number of turns in the latest poll window
  let chatTotal = 0;           // total server turn count
  let chatLoadingMore = false; // an older-history fetch is in flight
  let chatHistoryCursor = '';   // opaque server cursor for the next older page
  let chatForceScrollBottom = false; // one-shot: force scroll to bottom on next render
  let lastSchedules = [];      // cached so an older-history re-render needn't refetch
  let lastSubagents = [];     // non-completed subagents shown in the live chat
  let allSubagents = [];      // complete list, retained for the all-subagents view
  let allSubagentsCursor = 0;
  let allSubagentsRefresh = null;
  let lastActivity = [];
  let lastTodos = null;
  let nextTodoRead = 0;
  let todoRefreshTimer = null;
  const CHAT_PAGE_SIZE = 50;
  let parentSessionStack = []; // stack for subagent navigation
  let soundEnabled = true;
  let userLabel = localStorage.getItem('qewUserLabel') || 'you';
  let userPhoto = localStorage.getItem('qewUserPhoto') || '';
  let avatarVersions;
  let avatarRequest = 0;
  // Show persisted train-of-thought (thinking/agent_text) turns. When off, those
  // turns are hidden; live activity for the in-progress turn is still shown while
  // the agent is working. Persisted across reloads.
  const thoughtModes = ['Hidden', 'Compact', 'Full', 'Historic'];
  let thoughtMode = localStorage.getItem('qewThoughtMode');
  if (!thoughtModes.includes(thoughtMode)) {
    thoughtMode = localStorage.getItem('qewShowThoughts') !== '1' ? 'Hidden' :
      localStorage.getItem('qewExpandedActivity') === '1' ? 'Historic' : 'Compact';
  }
  let expandedTodos = (localStorage.getItem('qewExpandedTodos') === '1');
  const excludedProjects = new Set();
  let projectFilterCursor = 0;
  let projectFilterOptions = [];
  let projectsCache = []; // cached project list
  let categoryDefaults = {};
  let categoryFilterOverrides = {};
  let dashEntries = [];   // dashboard rows in display order (for keyboard nav)
  let dashSelectedId = ''; // session id of keyboard-selected dashboard row
  let lastDashboardData = null; // most recent dashboard payload (for local re-filter)
  let lastDashRenderSig = null; // structural signature of the last full dashboard render (skip rebuilds when unchanged)
  let dashRowSigs = {};    // sessionId -> mutable-content signature of the currently rendered row (for in-place patching)
  let dashExpanded = new Set((localStorage.getItem('qewExpandedWorkstreams') || '').split(',').filter(Boolean));
  let dashAllSessions = false;
  let dashShowCompleted = false;
  let dashGroupByProject = false;
  let dashboardLegacy = false;
  let mgmtCursor = 0;      // selected row index in the active mgmt list (moneypennies/traits)
  let cmdPaletteOpen = false; // the in-conversation command palette modal is open
  let chatNavMode = false; // in-conversation keyboard nav mode (input blurred, j/k scroll)
  let overridePicker = null; // when set, the model/effort override picker is open: {kind, options, cursor}
  let omnibar = null; // when set, the session quick-switcher is open: {items, filtered, cursor}
  let traitsCache = []; // cached trait list [{id,name,preview}]
  let chatInputCache = {}; // sessionId → draft text
  let pendingAttachments = []; // files staged for the next send: [{name,size,type,b64,url}]
  const ATTACH_MAX_BYTES = 10 * 1024 * 1024; // 10MB per-file cap (mirrors moneypenny)
  const compactionThreshold = window.jamesCompactionThreshold;
  const COMPACTION_THRESHOLD_DEFAULT = compactionThreshold.toDisplay(compactionThreshold.DEFAULT);
  const COMPACTION_THRESHOLD_LONG_CONTEXT = compactionThreshold.toDisplay(compactionThreshold.LONG_CONTEXT);
  const COMPACTION_THRESHOLD_MIN = compactionThreshold.toDisplay(compactionThreshold.MIN);
  const COMPACTION_THRESHOLD_MAX = compactionThreshold.toDisplay(compactionThreshold.MAX);
  let multilineCompose = false; // per-session preference; true means Enter inserts a newline
  let qewConnected = false;
  let pushReconnectTimer = null;
  let pushHeartbeatTimer = null;
  let backendRecoveryTimer = null;
  let pushGeneration = 0;
  let sendInFlight = false;
  let activeWatchID = null;
  let activeWatchRequestID = null;
  const sessionWatermarks = {};
  let currentAttention = null;
  const attentionSeen = {};

  function releaseActiveWatch() {
    if (activeWatchID && ws && ws.readyState === WebSocket.OPEN) {
      try { ws.send(JSON.stringify({verb: 'unwatch', noun: 'watch', args: [activeWatchID]})); } catch (_) {}
    }
    activeWatchID = null;
    activeWatchRequestID = null;
  }

  function requestActiveWatch() {
    if (!currentSession || !ws || ws.readyState !== WebSocket.OPEN) return;
    const id = `watch-${++requestId}`;
    activeWatchRequestID = id;
    try { ws.send(JSON.stringify({verb: 'watch', noun: 'session', args: [currentSession], request_id: id})); } catch (_) {}
  }

  function defaultCompactionThreshold(contextTier) {
    return compactionThreshold.defaultDisplayForContext(contextTier);
  }

  function effectiveCompactionThreshold(value, contextTier) {
    return compactionThreshold.effectiveDisplay(value, contextTier);
  }

  function validateCompactionThreshold(value) {
    return compactionThreshold.validateDisplay(value);
  }

  function syncCompactionThreshold(modeId, inputId, labelId) {
    const mode = document.getElementById(modeId);
    const input = document.getElementById(inputId);
    const label = document.getElementById(labelId);
    const control = document.getElementById(`${inputId}-control`);
    if (!mode || !input) return;
    const custom = mode.value === 'custom';
    input.disabled = !custom;
    if (control) control.style.display = custom ? 'flex' : 'none';
    else input.style.display = custom ? '' : 'none';
    if (label) label.style.display = custom ? '' : 'none';
  }

  function syncWizardThresholdDefault() {
    const input = document.getElementById('wiz-compaction-threshold');
    const context = document.getElementById('wiz-context');
    if (input && wizardState.thresholdDefaultDerived) {
      input.value = defaultCompactionThreshold(context ? context.value : '');
    }
  }

  function setConnectionState(connected) {
    qewConnected = connected;
    const status = document.getElementById('conn-status');
    if (status) {
      status.innerHTML = connected
        ? '<span class="status-dot connected"></span>Connected'
        : '<span class="status-dot disconnected"></span>Disconnected — retrying';
    }
    const send = document.getElementById('chat-send');
    if (send) send.disabled = !connected || sendInFlight;
  }

  // --- API ---

  async function apiCall(verb, noun, args, signal) {
    const resp = await fetch('/api', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json', 'X-Requested-With': 'QewClient' },
      body: JSON.stringify({ verb, noun, args: args || [] }),
      signal,
    });
    if (resp.status === 401 || resp.status === 302) {
      window.location.href = '/login';
      throw new Error('Session expired');
    }

    if (!resp.ok) throw new Error(`HTTP ${resp.status}`);
    return resp.json();
  }

  function newOperationID() {
    if (window.crypto && typeof window.crypto.randomUUID === 'function') return window.crypto.randomUUID();
    return `qew-${Date.now().toString(36)}-${Math.random().toString(36).slice(2)}`;
  }

  function acknowledgeRenderedSnapshot(sessionID, data) {
    if (!sessionID || !data || typeof data.revision !== 'number' || typeof data.generation !== 'number') return;
    const ackGeneration = chatGeneration;
    Promise.resolve().then(() => {
      if (currentSession !== sessionID || chatGeneration !== ackGeneration) return;
      return apiCall('ack', 'session', [sessionID, '--revision', String(data.revision), '--generation', String(data.generation)]);
    }).catch(() => {});
  }

  // Optional panels must not hold the transcript hostage when a daemon or
  // provider is slow. The next push/poll can retry them without replacing the
  // last good panel data.
  function optionalCall(verb, noun, args, timeoutMs = 750) {
    const controller = new AbortController();
    const timer = setTimeout(() => controller.abort(), timeoutMs);
    return Promise.race([
      apiCall(verb, noun, args, controller.signal),
      new Promise(resolve => setTimeout(() => resolve(null), timeoutMs)),
    ]).catch(() => null).finally(() => clearTimeout(timer));
  }

  // --- Projects ---

  async function loadProjects() {
    try {
      const resp = await apiCall('list', 'project', []);
      if (resp.status === 'ok' && resp.data && resp.data.rows) {
        cacheProjects(resp.data.rows, resp.data.category_defaults, resp.data.category_filter_overrides);
      } else if (resp.status === 'error') {
        console.warn('Unable to load projects:', resp.message);
      }
    } catch (e) { console.warn('Unable to load projects:', e); }
    applyProjectFilter();
  }

  function cacheProjects(rows, defaults = {}, overrides = {}) {
    const previous = new Map(projectsCache.map(p => [p.name, p]));
    const previousDefaults = categoryDefaults;
    categoryDefaults = defaults;
    categoryFilterOverrides = overrides;
    projectsCache = rows.map(r => ({
      id: r[0], name: r[1], status: r[2], moneypenny: r[3], agent: r[4], paths: r[5], category: r[6] || '',
    }));
    projectsCache.forEach(p => {
      const old = previous.get(p.name);
      const display = categoryDefaults[p.category] !== false;
      const oldDisplay = previousDefaults[old?.category || ''] !== false;
      const categoryChanged = old && old.category !== p.category;
      const newlyCompleted = p.status === 'done' && old?.status !== 'done';
      const newlyHidden = !display && (!old || oldDisplay || categoryChanged);
      if (newlyCompleted || newlyHidden) {
        excludedProjects.add(p.name);
      } else if (old && (!oldDisplay || categoryChanged) && display && p.status !== 'done') {
        excludedProjects.delete(p.name);
      }
    });
    if (categoryDefaults[''] === false && previousDefaults[''] !== false) excludedProjects.add('');
    else if (categoryDefaults[''] !== false && previousDefaults[''] === false) excludedProjects.delete('');
  }

  function updateProjectFilter() {
    document.getElementById('project-filter').textContent = excludedProjects.size
      ? `Projects (${excludedProjects.size} excluded)` : 'All projects';
  }

  // --- Traits ---

  async function loadTraitsCache() {
    try {
      const resp = await apiCall('list', 'trait', []);
      if (resp.status === 'ok' && resp.data && resp.data.rows) {
        traitsCache = resp.data.rows.map(r => ({ id: r[0], name: r[1], preview: r[2], def: r[3] === 'yes' }));
      }
    } catch (e) { /* ignore */ }
  }

  // effortOptions mirrors hem's effortOptions(): the valid --effort values for
  // an agent, with a leading "" entry meaning "no override / default".
  function effortOptions(agent) {
    if (!agent) return [''];
    if (agent === 'copilot') return ['', 'none', 'low', 'medium', 'high', 'xhigh', 'max'];
    if (agent === 'opencode') return ['', 'minimal', 'low', 'medium', 'high', 'max'];
    return ['', 'low', 'medium', 'high'];
  }

  // effortOptionsHtml builds <option> markup for an effort dropdown.
  function effortOptionsHtml(agent, selected) {
    return effortOptions(agent).map(o => {
      const label = o === '' ? '(default)' : o;
      return `<option value="${escapeAttr(o)}"${o === (selected || '') ? ' selected' : ''}>${escapeHtml(label)}</option>`;
    }).join('');
  }

  // contextTierOptions mirrors hem's contextTierOptions(): copilot-only context
  // window tiers. Leading "" means "default / no long context".
  function contextTierOptions(agent) {
    if (agent === 'copilot') return ['', 'long_context'];
    return [''];
  }

  // contextTierLabel maps an internal tier value to a friendly label.
  function contextTierLabel(v) {
    switch (v) {
      case '':
      case 'default': return 'default';
      case 'long_context': return '1M (long context)';
      default: return v;
    }
  }

  // contextTierOptionsHtml builds <option> markup for a context-tier dropdown.
  function contextTierOptionsHtml(agent, selected) {
    return contextTierOptions(agent).map(o => {
      const label = o === '' ? '(default)' : contextTierLabel(o);
      return `<option value="${escapeAttr(o)}"${o === (selected || '') ? ' selected' : ''}>${escapeHtml(label)}</option>`;
    }).join('');
  }

  // modelOptionsHtml builds <option> markup for a model dropdown. A previously
  // selected model that's no longer in the fetched list is preserved so editing
  // an existing session never silently drops its model.
  function modelOptionsHtml(models, selected, placeholder = '(default)') {
    let opts = `<option value="">${escapeHtml(placeholder)}</option>`;
    let found = false;
    for (const m of models) {
      if (m === selected) found = true;
      opts += `<option value="${escapeAttr(m)}"${m === (selected || '') ? ' selected' : ''}>${escapeHtml(m)}</option>`;
    }
    if (selected && !found) {
      opts += `<option value="${escapeAttr(selected)}" selected>${escapeHtml(selected)} (current)</option>`;
    }
    return opts;
  }

  // Hem returns an empty list immediately on a cold cache miss while warming
  // it in the background. Fetch synchronously on that first miss so the
  // picker is populated without requiring the user to reopen it.
  async function loadModels(moneypenny, agent) {
    const args = [];
    if (moneypenny) args.push('-m', moneypenny);
    if (agent) args.push('--agent', agent);
    let resp = await apiCall('list-models', '', args);
    if (resp.status === 'ok' && Array.isArray(resp.data?.models) && !resp.data.models.length) {
      resp = await apiCall('list-models', '', [...args, '--refresh']);
    }
    if (resp.status !== 'ok' || !Array.isArray(resp.data?.models)) {
      throw new Error(resp.message || 'Model discovery returned an invalid response');
    }
    if (!resp.data.models.length) {
      throw new Error('Model discovery returned no models');
    }
    return resp.data.models.map(m => m.value || m.name).filter(Boolean);
  }

  function modelLoadErrorOption(error) {
    return `<option disabled>${escapeHtml(`Could not load models: ${error.message}`)}</option>`;
  }

  // populateOverrideSelects fills the chat header model/effort dropdowns based on
  // the current session's agent and stored defaults. The first model option is a
  // "Default (...)" entry whose value is '' (meaning no override).
  async function populateOverrideSelects() {
    const modelSel = document.getElementById('chat-model-override');
    const effortSel = document.getElementById('chat-effort-override');
    if (!modelSel || !effortSel) return;
    const agent = currentSessionAgent;
    // Effort options.
    const efOpts = effortOptions(agent);
    effortSel.innerHTML = efOpts.map(o => {
      const label = o === ''
        ? `Default (${sessionDefaultEffort || 'agent default'})`
        : o;
      return `<option value="${escapeAttr(o)}"${o === overrideEffort ? ' selected' : ''}>${escapeHtml(label)}</option>`;
    }).join('');
    // Context-tier options (copilot-only). Hidden for other agents.
    const ctxSel = document.getElementById('chat-context-override');
    if (ctxSel) {
      if (agent === 'copilot') {
        ctxSel.style.display = '';
        ctxSel.innerHTML = contextTierOptions(agent).map(o => {
          const label = o === ''
            ? `Default (${contextTierLabel(sessionDefaultContext) || 'default'})`
            : contextTierLabel(o);
          return `<option value="${escapeAttr(o)}"${o === overrideContext ? ' selected' : ''}>${escapeHtml(label)}</option>`;
        }).join('');
      } else {
        ctxSel.style.display = 'none';
        ctxSel.innerHTML = '';
      }
    }
    // Model options (default entry first).
    const sessAtStart = currentSession;
    const hostAtStart = currentSessionMP;
    let models = [];
    let modelError = '';
    try {
      models = await loadModels(hostAtStart, agent);
    } catch (error) {
      modelError = modelLoadErrorOption(error);
    }
    if (currentSession !== sessAtStart || currentSessionMP !== hostAtStart) return;
    let opts = `<option value="">Default (${escapeHtml(sessionDefaultModel || 'agent default')})</option>`;
    let found = !overrideModel;
    for (const m of models) {
      if (m === overrideModel) found = true;
      opts += `<option value="${escapeAttr(m)}"${m === overrideModel ? ' selected' : ''}>${escapeHtml(m)}</option>`;
    }
    if (overrideModel && !found) {
      opts += `<option value="${escapeAttr(overrideModel)}" selected>${escapeHtml(overrideModel)}</option>`;
    }
    modelSel.innerHTML = opts + modelError;
  }

  // --- Dashboard ---

  function loadDashboard() {
    if (!dashboardRefresh) {
      const showCompleted = dashShowCompleted;
      dashboardRefresh = refreshDashboard(showCompleted).finally(() => {
        dashboardRefresh = null;
        if (showCompleted !== dashShowCompleted) return loadDashboard();
      });
    }
    return dashboardRefresh;
  }

  async function refreshDashboard(showCompleted) {
    try {
      let resp = await apiCall('dashboard', '', dashboardLegacy ? ['--all'] :
        (showCompleted ? ['--view=workstreams', '--all'] : ['--view=workstreams']));
      if (resp.status === 'error' && resp.message === 'flag provided but not defined: -view') {
        dashboardLegacy = true;
        resp = await apiCall('dashboard', '', ['--all']);
      }
      if (showCompleted !== dashShowCompleted) return;
      if (resp.status === 'error') {
        showDashboardError(resp.message);
        setConnectionState(false);
        scheduleBackendRecovery();
        return;
      }
      setConnectionState(true);
      clearBackendRecovery();
      if (!resp.data || (!Array.isArray(resp.data.rows) && !Array.isArray(resp.data.workstreams))) {
        throw new Error('Invalid dashboard response');
      }
      if (Array.isArray(resp.data.workstreams)) resp.data.rows = dashboardRows(resp.data);
      for (const id of ['dash-all-sessions-btn', 'dash-completed-btn', 'dash-group-project-btn']) {
        document.getElementById(id).hidden = dashboardLegacy;
      }
      if (Array.isArray(resp.data.workstreams)) {
        for (const w of resp.data.workstreams) {
          for (const session of w.sessions) {
            deliverAttention(session.session_id, session.name, session.attention);
          }
        }
      }
      renderDashboard(resp.data);
    } catch (e) {
      showDashboardError(`Connection error: ${e.message}`);
      setConnectionState(false);
      scheduleBackendRecovery();
    } finally {
      document.getElementById('dash-loading').style.display = 'none';
    }
  }

  function showDashboardError(message) {
    // Keep the last authoritative list visible while the header reports the
    // disconnected state. Show an error only before the first successful load.
    if (lastDashboardData) return;
    document.getElementById('dash-content').innerHTML =
      `<div class="empty-state">${escapeHtml(message)}</div>`;
  }

  function renderDashboard(data) {
    lastDashboardData = data;
    data = filterDashboardProjects(data);
    const grouped = data && Array.isArray(data.workstreams);
    if (grouped && dashGroupByProject) {
      const project = w => w.sessions[0]?.project || '';
      const quiet = data.workstreams.filter(w => w.section === 'quiet').sort((a, b) => {
        const left = project(a), right = project(b);
        return left && right ? left.localeCompare(right) : left ? -1 : right ? 1 : 0;
      });
      let index = 0;
      data = { ...data, workstreams: data.workstreams.map(w => w.section === 'quiet' ? quiet[index++] : w) };
    }
    if (grouped) data.rows = dashboardRows(data);
    const container = document.getElementById('dash-content');
    if (!data || !data.rows || data.rows.length === 0) {
      container.innerHTML = '<div class="empty-state">No sessions</div>';
      dashEntries = [];
      dashSelectedId = '';
      lastDashRenderSig = null;
      dashRowSigs = {};
      return;
    }

    // Parse entries and categorize.
    const entries = grouped ? data.workstreams.flatMap(w => w.sessions.map(s => ({
      sessionId: s.session_id, name: s.name, nick: s.nick || '', project: s.project || '',
      moneypenny: s.moneypenny, agent: s.agent || '', model: s.model || '',
      mpStatus: s.execution, hemStatus: s.completed ? 'completed' : 'active',
      projectContext: s.projectContext || false,
      projectGroup: dashGroupByProject && w.section === 'quiet' ? (w.sessions[0]?.project || '') : null,
      unread: s.unread && !s.completed,
      summary: s.summary || '', attention: s.attention,
      lastActive: (s.depth === 0 && w.last_activity) || s.last_activity || s.created_at || '',
      parentSessionId: s.depth > 0 ? s.parent_session_id : '',
      rootId: w.root_session_id, depth: s.depth, hierarchyIssue: s.hierarchy_issue || '',
      workstream: w, category: ({ needs_you: 0, in_progress: 1, quiet: 2, completed: 3 })[w.section],
    }))) : data.rows.map(row => {
      const e = {
        sessionId: row[0] || '',
        name: row[1] || '',
        project: row[2] || '',
        statusRaw: row[3] || '',
        moneypenny: row[4] || '',
        // Dashboard rows are [id, name, project, status, moneypenny, created,
        // last activity, parent, agent, nick, model]. Recency must follow the latest
        // conversation turn, not session creation.
        lastActive: row[6] || '',
        parentSessionId: row[7] || '',
        agent: row[8] || '',
        nick: row[9] || '',
        model: row[10] || '',
      };
      e.mpStatus = e.statusRaw;
      e.hemStatus = 'active';
      e.subInfo = '';
      if (e.statusRaw.includes('(completed)')) e.hemStatus = 'completed';
      const bracketIdx = e.statusRaw.indexOf(' [');
      if (bracketIdx >= 0) e.subInfo = e.statusRaw.substring(bracketIdx + 1);
      const idx = e.statusRaw.indexOf(' (');
      if (idx >= 0) e.mpStatus = e.statusRaw.substring(0, idx);

      if (e.hemStatus === 'completed') e.category = 3;
      else if (e.mpStatus === 'ready') e.category = 0;
      else if (e.mpStatus === 'idle' || e.mpStatus === 'offline' || e.mpStatus === 'unknown') e.category = 2;
      else e.category = 1;

      return e;
    });

    // Server sends entries pre-sorted with subagents after their parents.

    const activeContext = new Set();
    const contextPath = [];
    if (grouped && !dashShowCompleted) {
      for (const e of entries) {
        contextPath.length = e.depth;
        contextPath[e.depth] = e.sessionId;
        if (e.hemStatus !== 'completed' || (e.attention && e.attention.kind)) contextPath.forEach(id => activeContext.add(id));
      }
    }
    const eligible = grouped && !dashShowCompleted ? entries.filter(e => activeContext.has(e.sessionId)) : entries;
    const filtered = eligible.filter(e =>
      !grouped || dashAllSessions || e.depth === 0 || dashExpanded.has(e.rootId));

    if (filtered.length === 0) {
      container.innerHTML = '<div class="empty-state">No active workstreams</div>';
      dashEntries = [];
      lastDashRenderSig = null;
      applyDashSelection();
      return;
    }

    // Structural signature: category grouping + row identity/order only. When this
    // is unchanged we keep every existing row element (and its click handler) and
    // patch only the rows whose mutable content actually changed — so a single
    // status transition touches one row instead of rebuilding the whole list.
    const structSig = JSON.stringify(filtered.map(e => [e.category, e.sessionId, e.depth, grouped && dashAllSessions, e.projectGroup]));

    // Per-row content signature: everything the row's inner HTML depends on.
    const rowSig = e => e.name + '\x1f' + e.nick + '\x1f' + e.project + '\x1f' +
      e.mpStatus + '\x1f' + e.subInfo + '\x1f' + e.agent + '\x1f' + e.model + '\x1f' +
      e.moneypenny + '\x1f' + relativeTime(e.lastActive || '') + '\x1f' + (e.lastActive ? '1' : '0') +
      '\x1f' + (e.workstream ? JSON.stringify([e.unread, e.hemStatus, e.hierarchyIssue,
        e.workstream.active, e.workstream.running, e.workstream.unread, e.workstream.unavailable,
        e.workstream.sessions.length, dashExpanded.has(e.rootId), dashAllSessions, dashShowCompleted,
        e.summary, e.attention, e.workstream.requests, e.projectContext,
        e.depth === 0 && e.workstream.sessions.map(s => [s.name, s.nick, s.attention, s.completed])]) : '');

    // Update the shared navigation state (cheap; order matches the DOM either path).
    dashEntries = filtered.map(e => ({
      sessionId: e.sessionId,
      name: e.name || e.sessionId.substring(0, 12),
      mp: e.moneypenny,
      parent: e.parentSessionId,
      agent: e.agent,
      rootId: e.rootId,
    }));

    if (structSig === lastDashRenderSig && container.querySelector('.session-row')) {
      const rowById = {};
      container.querySelectorAll('.session-row').forEach(r => { rowById[r.dataset.sessionId] = r; });
      const newSigs = {};
      for (const e of filtered) {
        const s = rowSig(e);
        newSigs[e.sessionId] = s;
        if (dashRowSigs[e.sessionId] === s) continue; // unchanged: leave the DOM alone
        const row = rowById[e.sessionId];
        if (!row) continue;
        row.setAttribute('data-session-name', e.name || e.sessionId.substring(0, 12));
        row.setAttribute('data-mp', e.moneypenny);
        row.innerHTML = dashRowInner(e);
      }
      dashRowSigs = newSigs;
      applyDashSelection();
      return;
    }
    lastDashRenderSig = structSig;

    const catLabels = [
      { cls: 'cat-ready', label: grouped ? 'Needs you' : 'Ready' },
      { cls: 'cat-working', label: grouped ? 'In progress' : 'Working' },
      { cls: 'cat-idle', label: grouped ? 'Quiet' : 'Idle' },
      { cls: 'cat-completed', label: 'Completed' },
    ];

    const newSigs = {};
    let html = '';
    let lastCat = -1;
    let lastProject = null;
    for (const e of filtered) {
      if (e.category !== lastCat) {
        if (lastCat !== -1) html += '</div>';
        const cat = catLabels[e.category];
        html += `<div class="category"><span class="category-label ${cat.cls}">${cat.label}</span>`;
        lastCat = e.category;
        lastProject = null;
      }
      if (e.projectGroup !== null && e.projectGroup !== undefined && e.projectGroup !== lastProject) {
        html += `<h3 class="session-project-heading">${escapeHtml(e.projectGroup || 'No project')}</h3>`;
        lastProject = e.projectGroup;
      }
      newSigs[e.sessionId] = rowSig(e);
      html += `
        <div class="session-row" data-session-id="${escapeAttr(e.sessionId)}" data-session-name="${escapeAttr(e.name || e.sessionId.substring(0, 12))}" data-mp="${escapeAttr(e.moneypenny)}" data-parent="${escapeAttr(e.parentSessionId)}">${dashRowInner(e)}</div>`;
    }
    if (lastCat !== -1) html += '</div>';

    const scrollTop = container.scrollTop;
    container.innerHTML = html;
    container.scrollTop = scrollTop;
    dashRowSigs = newSigs;

    // Click handlers.
    container.querySelectorAll('.session-row').forEach(row => {
      row.addEventListener('click', event => {
        const toggle = event.target.closest('[data-expand]');
        if (toggle) {
          toggleWorkstream(toggle.dataset.expand);
          return;
        }
        if (event.target.closest('details')) return;
        openDashEntry(dashEntries.find(e => e.sessionId === row.dataset.sessionId));
      });
    });

    applyDashSelection();
  }

  // Inner HTML of a single dashboard session row (everything inside .session-row).
  function dashRowInner(e) {
    const displayName = e.name || e.sessionId.substring(0, 12);
    const nickPrefix = window.jamesAgentFace.render(e.sessionId) +
      (e.nick ? `<span class="session-nick">${escapeHtml(e.nick)}</span> ` : '');
    if (e.workstream) {
      const w = e.workstream;
      const root = e.depth === 0;
      const expandable = root && !dashAllSessions && w.sessions.some(s =>
        s.depth > 0 && (dashShowCompleted || !s.completed || s.attention?.kind));
      const summary = root
        ? `${w.active} active · ${w.running} running · ${w.unread} unread${w.requests ? ` · ${w.requests} need attention` : ''}${w.unavailable ? ` · ${w.unavailable} unavailable` : ''}`
        : '';
      return `
        ${expandable ? `<button class="workstream-expand" data-expand="${escapeAttr(e.rootId)}" aria-expanded="${dashExpanded.has(e.rootId)}" aria-label="Toggle agents in ${escapeAttr(e.name)}">${dashExpanded.has(e.rootId) ? '▾' : '▸'}</button>` : '<span class="workstream-expand-spacer" aria-hidden="true"></span>'}
        <span class="workstream-main" style="padding-left:${Math.min(e.depth, 6) * 16}px">
          <span class="session-name">${nickPrefix}${escapeHtml(displayName)}</span>
          ${e.projectContext ? `<span class="workstream-summary">Parent context · ${escapeHtml(e.project || 'No project')} (excluded)</span>`
            : e.project ? `<span class="session-project">${escapeHtml(e.project)}</span>` : ''}
          ${summary ? `<span class="workstream-summary">${escapeHtml(summary)}</span>` : ''}
          ${e.summary ? `<span class="workstream-summary">${escapeHtml(e.summary)}</span>` : ''}
          ${e.attention && e.attention.kind ? `<span class="workstream-attention">${escapeHtml(attentionLabel(e.attention.kind))}: ${escapeHtml(e.attention.reason)}</span>` : ''}
          ${root && !dashExpanded.has(e.rootId) ? w.sessions.filter(s => s.depth > 0 && s.attention && s.attention.kind).map(s =>
            `<span class="workstream-attention">${escapeHtml(s.nick || s.name)} · ${escapeHtml(attentionLabel(s.attention.kind))}: ${escapeHtml(s.attention.reason)}</span>`).join('') : ''}
          ${e.hierarchyIssue ? `<span class="workstream-summary">Hierarchy: ${escapeHtml(e.hierarchyIssue.replaceAll('_', ' '))}</span>` : ''}
        </span>
        ${e.projectContext ? '<span class="session-status idle">context</span>'
          : `<span class="session-status ${e.mpStatus === 'working' ? 'working' : 'idle'}">${escapeHtml(e.mpStatus)}${e.hemStatus === 'completed' ? ' · completed' : ''}</span>`}
        ${e.unread ? '<span class="session-status ready">unread</span>' : ''}
        <details class="session-details"><summary aria-label="Session details">Details</summary>
          <span>${escapeHtml([e.agent, e.model, e.moneypenny, e.sessionId].filter(Boolean).join(' · '))}</span>
        </details>
        ${e.lastActive ? `<span class="session-time">${escapeHtml(relativeTime(e.lastActive))}</span>` : ''}`;
    }
    const statusCls = e.mpStatus === 'working' ? 'working' : (e.mpStatus === 'ready' ? 'ready' : 'idle');
    return `
          <span class="session-name">${nickPrefix}${escapeHtml(displayName)}</span>
          ${e.project ? `<span class="session-project">${escapeHtml(e.project)}</span>` : ''}
          <span class="session-status ${statusCls}">${escapeHtml(e.mpStatus)}${e.subInfo ? ' <span style="opacity:0.7">' + escapeHtml(e.subInfo) + '</span>' : ''}</span>
          ${e.agent ? `<span class="session-agent agent-${escapeAttr(e.agent)}">${escapeHtml(e.agent)}${e.model ? ` · ${escapeHtml(e.model)}` : ''}</span>` : ''}
          <span class="session-mp">${escapeHtml(e.moneypenny)}</span>
          ${e.lastActive ? `<span class="session-time">${escapeHtml(relativeTime(e.lastActive))}</span>` : ''}`;
  }

  // Keep the existing session cache, quick switcher and completion alerts usable
  // without parsing display strings for the workstream presentation.
  function dashboardRows(data) {
    if (!Array.isArray(data.workstreams)) return data.rows;
    return data.workstreams.flatMap(w => w.sessions.map(s => [
      s.session_id, s.name, s.project || '',
      `${s.execution === 'idle' && s.unread ? 'ready' : s.execution} (${s.completed ? 'completed' : 'active'})`,
      s.moneypenny, s.created_at || '', s.last_activity || '', s.depth > 0 ? s.parent_session_id : '',
      s.agent || '', s.nick || '', s.model || '',
    ]));
  }

  function attentionLabel(kind) {
    return ({ needs_answer: 'Needs answer', needs_action: 'Needs action', failed: 'Failed' })[kind] || 'Attention';
  }

  function deliverAttention(sessionId, name, attention) {
    if (!attention || !Number.isSafeInteger(attention.revision)) return;
    const key = `qewAttentionSeen:${sessionId}`;
    let seen = attentionSeen[sessionId] || 0;
    try {
      seen = Math.max(seen, Number(localStorage.getItem(key) || 0) || 0);
    } catch (error) {
      console.warn('Unable to read attention delivery state', error);
    }
    if (attention.revision <= seen) return;
    attentionSeen[sessionId] = attention.revision;
    try {
      localStorage.setItem(key, String(attention.revision));
    } catch (error) {
      console.warn('Unable to persist attention delivery state; deduplicating for this tab only', error);
    }
    if (attention.kind) showNotification(name || sessionId, sessionId, attentionLabel(attention.kind), attention.reason);
  }

  function toggleWorkstream(rootId, expand) {
    if (!rootId || !lastDashboardData || !lastDashboardData.workstreams) return;
    const focused = document.activeElement;
    const focusToggle = focused && focused.dataset.expand === rootId;
    if (expand === undefined) expand = !dashExpanded.has(rootId);
    if (expand) dashExpanded.add(rootId);
    else {
      dashExpanded.delete(rootId);
      if (dashEntries.some(e => e.sessionId === dashSelectedId && e.rootId === rootId)) dashSelectedId = rootId;
    }
    localStorage.setItem('qewExpandedWorkstreams', [...dashExpanded].join(','));
    renderDashboard(lastDashboardData);
    if (focusToggle) {
      document.querySelectorAll('[data-expand]').forEach(button => {
        if (button.dataset.expand === rootId) button.focus();
      });
    }
  }

  // Open a dashboard entry without inventing a parent conversation visit.
  function openDashEntry(e) {
    if (!e) return;
    parentSessionStack = [];
    openChat(e.sessionId, e.name, e.mp);
  }

  // Re-apply the keyboard selection highlight after a dashboard re-render.
  function applyDashSelection() {
    if (!dashSelectedId) return;
    const idx = dashEntries.findIndex(e => e.sessionId === dashSelectedId);
    if (idx < 0) { dashSelectedId = ''; return; }
    const rows = document.querySelectorAll('#dash-content .session-row');
    rows.forEach((r, i) => r.classList.toggle('selected', i === idx));
  }

  // Move the dashboard selection by delta (keyboard nav).
  function dashMove(delta) {
    if (!dashEntries.length) return;
    let idx = dashEntries.findIndex(e => e.sessionId === dashSelectedId);
    if (idx < 0) idx = 0;
    else idx = Math.min(dashEntries.length - 1, Math.max(0, idx + delta));
    dashSelectedId = dashEntries[idx].sessionId;
    const rows = document.querySelectorAll('#dash-content .session-row');
    rows.forEach((r, i) => r.classList.toggle('selected', i === idx));
    if (rows[idx]) rows[idx].scrollIntoView({ block: 'nearest' });
  }

  function dashScrollLine(dir) {
    const container = document.getElementById('dash-content');
    if (container) container.scrollBy({ top: dir * 80, behavior: 'auto' });
  }

  function dashOpenSelected() {
    const e = dashEntries.find(x => x.sessionId === dashSelectedId);
    if (e) openDashEntry(e);
  }

  // Run a complete/delete/edit action on the keyboard-selected dashboard row.
  // Resolves the entry at call time and no-ops if nothing is selected.
  function dashAction(cmd) {
    const e = dashEntries.find(x => x.sessionId === dashSelectedId);
    if (!e) return;
    if (cmd === 'complete') {
      const idx = dashEntries.findIndex(x => x.sessionId === e.sessionId);
      const next = dashEntries[idx + 1] || dashEntries[idx - 1];
      dashSelectedId = next ? next.sessionId : '';
      applyDashSelection();
      completeSession(e.sessionId);
    }
    else if (cmd === 'markready') markReady(e.sessionId);
    else if (cmd === 'delete') deleteSession(e.sessionId, e.name);
    else if (cmd === 'edit') showEditSessionModal(e.sessionId);
    else if (cmd === 'duplicate') openDuplicateWizard(e.sessionId);
  }

  // --- Project filter ---

  function dashboardProjectOptions() {
    const names = new Set(['', ...projectsCache.map(p => p.name), ...excludedProjects]);
    if (lastDashboardData) {
      const sessions = lastDashboardData.workstreams
        ? lastDashboardData.workstreams.flatMap(w => w.sessions)
        : (lastDashboardData.rows || []).map(row => ({ project: row[2] }));
      sessions.forEach(s => names.add(s.project || ''));
    }
    return [...names].sort((a, b) => a.localeCompare(b));
  }

  function filterDashboardProjects(data) {
    if (!data || !excludedProjects.size) return data;
    if (!Array.isArray(data.workstreams)) {
      return { ...data, rows: (data.rows || []).filter(row => !excludedProjects.has(row[2] || '')) };
    }
    const categories = new Map(projectsCache.map(p => [p.name, p.category]));
    const included = s => !excludedProjects.has(s.project || '') ||
      (s.attention?.kind && categoryFilterOverrides[categories.get(s.project || '') || ''] === true);
    const workstreams = data.workstreams.flatMap(w => {
      const keep = new Set(), path = [];
      for (const s of w.sessions) {
        path.length = s.depth;
        path[s.depth] = s.session_id;
        if (included(s) &&
            (dashShowCompleted || !s.completed || (s.attention && s.attention.kind))) {
          path.forEach(id => keep.add(id));
        }
      }
      const sessions = w.sessions.filter(s => keep.has(s.session_id));
      if (!sessions.length) return [];
      const matching = sessions.filter(included);
      const active = matching.filter(s => !s.completed);
      const requests = matching.filter(s => s.attention && s.attention.kind).length;
      const unread = active.filter(s => s.unread).length;
      const running = active.filter(s => s.execution === 'working').length;
      return [{ ...w, sessions: sessions.map(s => !included(s)
        ? { ...s, projectContext: true, summary: '', attention: null, unread: false } : s),
      active: active.length, requests, unread, running,
      unavailable: active.filter(s => s.execution === 'offline' || s.execution === 'unknown').length,
      section: requests || unread ? 'needs_you' : !active.length ? 'completed' : running ? 'in_progress' : 'quiet' }];
    });
    const rank = { needs_you: 0, in_progress: 1, quiet: 2, completed: 3 };
    workstreams.sort((a, b) => rank[a.section] - rank[b.section]);
    return { ...data, workstreams };
  }

  function applyProjectFilter() {
    updateProjectFilter();
    if (lastDashboardData) renderDashboard(lastDashboardData);
  }

  function clearProjectFilter() {
    excludedProjects.clear();
    applyProjectFilter();
  }

  function defaultProjectFilter() {
    const metadata = new Map(projectsCache.map(p => [p.name, p]));
    excludedProjects.clear();
    dashboardProjectOptions().forEach(name => {
      const project = metadata.get(name);
      if (project?.status === 'done' || categoryDefaults[project?.category || ''] === false) excludedProjects.add(name);
    });
    applyProjectFilter();
  }

  function selectOnlyProject(name) {
    excludedProjects.clear();
    dashboardProjectOptions().forEach(project => {
      if (project !== name) excludedProjects.add(project);
    });
    applyProjectFilter();
  }

  function openProjectFilter() {
    projectFilterOptions = dashboardProjectOptions();
    const metadata = new Map(projectsCache.map(p => [p.name, p]));
    const groups = [];
    const renderGroups = completed => {
      const categories = new Map();
      projectFilterOptions.forEach((name, i) => {
        const project = metadata.get(name);
        if ((project?.status === 'done') !== completed) return;
        const category = project?.category || '';
        if (!categories.has(category)) categories.set(category, []);
        categories.get(category).push(i);
      });
      return [...categories].sort(([a], [b]) => a.localeCompare(b)).map(([category, indices]) => {
        const groupIndex = groups.push(indices) - 1;
        return `<section class="project-filter-group">
          <label class="mgmt-row project-filter-category">
            <input type="checkbox" data-project-group="${groupIndex}">
            <span class="mgmt-name">${escapeHtml(category || 'Uncategorized')}</span>
            <span class="project-filter-count">${indices.length}</span>
          </label>
          ${indices.map(i => `<label class="mgmt-row project-filter-project">
            <input type="checkbox" data-project-index="${i}" ${excludedProjects.has(projectFilterOptions[i]) ? '' : 'checked'}>
            <span class="mgmt-name">${escapeHtml(projectFilterOptions[i] || 'No project')}</span></label>`).join('')}
        </section>`;
      }).join('');
    };
    const active = renderGroups(false), completed = renderGroups(true);
    projectFilterCursor = 0;
    renderWizardModal(`<div class="project-filter-header">
      <h3 id="project-filter-title">Projects</h3>
      <p>Choose which projects appear.</p></div>
      <div id="project-filter-list" role="group" aria-labelledby="project-filter-title">
        ${active}
        ${completed ? `<details id="project-filter-completed"><summary class="mgmt-row">Completed projects
          <span class="project-filter-count">${projectsCache.filter(p => p.status === 'done').length}</span></summary>${completed}</details>` : ''}
      </div>
      <div class="modal-actions"><button class="btn-muted" id="project-filter-clear">Show all</button>
      <button class="btn-muted" id="project-filter-none">None</button>
      <button class="btn-muted" id="project-filter-default">Default</button>
      <button class="btn" id="project-filter-close">Done</button></div>
      <div class="project-filter-shortcuts">j/k move · Space toggle · q all · n none · d default · Esc done</div>`, 'modal-project-filter');
    const list = document.getElementById('project-filter-list');
    const modal = list.closest('.modal');
    modal.setAttribute('role', 'dialog');
    modal.setAttribute('aria-modal', 'true');
    modal.setAttribute('aria-labelledby', 'project-filter-title');
    const syncChecks = () => {
      list.querySelectorAll('[data-project-index]').forEach(input => {
        input.checked = !excludedProjects.has(projectFilterOptions[Number(input.dataset.projectIndex)]);
      });
      list.querySelectorAll('[data-project-group]').forEach(input => {
        const indices = groups[Number(input.dataset.projectGroup)];
        const selected = indices.filter(i => !excludedProjects.has(projectFilterOptions[i])).length;
        input.checked = selected === indices.length;
        input.indeterminate = selected > 0 && selected < indices.length;
      });
    };
    list.querySelectorAll('input, summary').forEach(input => {
      input.addEventListener('focus', () => {
        projectFilterCursor = projectFilterControls().indexOf(input);
        list.querySelectorAll('.mgmt-row').forEach(row => row.classList.toggle('selected', row === input.closest('.mgmt-row')));
      });
    });
    list.querySelectorAll('input').forEach(input => {
      input.addEventListener('change', () => {
        projectFilterCursor = projectFilterControls().indexOf(input);
        const indices = input.dataset.projectGroup !== undefined
          ? groups[Number(input.dataset.projectGroup)] : [Number(input.dataset.projectIndex)];
        indices.forEach(i => {
          const name = projectFilterOptions[i];
          if (input.checked) excludedProjects.delete(name); else excludedProjects.add(name);
        });
        syncChecks();
        applyProjectFilter();
        focusProjectFilter();
      });
    });
    document.getElementById('project-filter-clear').addEventListener('click', () => {
      clearProjectFilter();
      syncChecks();
      focusProjectFilter();
    });
    document.getElementById('project-filter-none').addEventListener('click', () => {
      dashboardProjectOptions().forEach(name => excludedProjects.add(name));
      applyProjectFilter();
      syncChecks();
      focusProjectFilter();
    });
    document.getElementById('project-filter-default').addEventListener('click', () => {
      defaultProjectFilter();
      syncChecks();
      focusProjectFilter();
    });
    document.getElementById('project-filter-close').addEventListener('click', () => {
      closeWizard();
      focusDashboard();
    });
    syncChecks();
    focusProjectFilter();
  }

  function projectFilterControls() {
    return [...document.getElementById('project-filter-list').querySelectorAll('input, summary')]
      .filter(input => input.tagName === 'SUMMARY' || !input.closest('details') || input.closest('details').open);
  }

  function focusProjectFilter() {
    const inputs = projectFilterControls();
    projectFilterCursor = Math.max(0, Math.min(inputs.length - 1, projectFilterCursor));
    document.getElementById('project-filter-list').querySelectorAll('.mgmt-row').forEach(row => row.classList.remove('selected'));
    const input = inputs[projectFilterCursor];
    if (input) {
      input.closest('.mgmt-row').classList.add('selected');
      input.focus();
      input.closest('.mgmt-row').scrollIntoView({ block: 'nearest' });
    }
  }

  function handleProjectFilterKey(e) {
    if (!document.getElementById('project-filter-list')) return false;
    if (e.ctrlKey || e.metaKey || e.altKey || e.isComposing) return false;
    if (e.key === ' ' && e.target?.tagName === 'BUTTON') return true;
    const delta = ({ j: 1, ArrowDown: 1, k: -1, ArrowUp: -1 })[e.key];
    if (delta) {
      e.preventDefault();
      projectFilterCursor += delta;
      focusProjectFilter();
    } else if ([' ', 'q', 'n', 'd', 'Escape'].includes(e.key)) {
      e.preventDefault();
      if (!e.repeat) {
        if (e.key === ' ') projectFilterControls()[projectFilterCursor]?.click();
        else document.getElementById(({ q: 'project-filter-clear', n: 'project-filter-none', d: 'project-filter-default', Escape: 'project-filter-close' })[e.key]).click();
      }
    }
    return true;
  }

  // fuzzyMatch returns true when every character of query appears in target in
  // order (case-insensitive subsequence match), the usual lightweight fuzzy
  // filter. An empty query always matches.
  function fuzzyMatch(query, target) {
    const q = query.toLowerCase().replace(/\s+/g, '');
    if (!q) return true;
    const t = target.toLowerCase();
    let qi = 0;
    for (let ti = 0; ti < t.length && qi < q.length; ti++) {
      if (t[ti] === q[qi]) qi++;
    }
    return qi === q.length;
  }

  // --- Management list keyboard navigation (moneypennies / traits views) ---

  // activeMgmtList returns the visible management list ({kind, container}) or
  // null. Moneypennies and traits both render `.mgmt-row` rows; only one of the
  // two views is ever visible at a time.
  function activeMgmtList() {
    const mp = document.getElementById('moneypennies-view');
    if (mp && mp.style.display !== 'none') return { kind: 'mp', container: document.getElementById('mp-content') };
    const pn = document.getElementById('ponsonbies-view');
    if (pn && pn.style.display !== 'none') return { kind: 'ponsonby', container: document.getElementById('ponsonby-content') };
    const tr = document.getElementById('traits-view');
    if (tr && tr.style.display !== 'none') return { kind: 'trait', container: document.getElementById('trait-content') };
    const pr = document.getElementById('projects-view');
    if (pr && pr.style.display !== 'none') return { kind: 'project', container: document.getElementById('proj-content') };
    return null;
  }

  function mgmtRows(container) {
    return container ? Array.from(container.querySelectorAll('.mgmt-row')) : [];
  }

  // applyMgmtCursor highlights the row at mgmtCursor (clamped) in the given
  // container; called after each (re)render so the selection survives reloads.
  function applyMgmtCursor(container, scroll) {
    const rows = mgmtRows(container);
    if (!rows.length) { mgmtCursor = 0; return; }
    mgmtCursor = Math.min(rows.length - 1, Math.max(0, mgmtCursor));
    rows.forEach((r, i) => r.classList.toggle('selected', i === mgmtCursor));
    if (scroll && rows[mgmtCursor]) rows[mgmtCursor].scrollIntoView({ block: 'nearest' });
  }

  function mgmtMove(delta) {
    const a = activeMgmtList();
    if (!a) return;
    const rows = mgmtRows(a.container);
    if (!rows.length) return;
    mgmtCursor = Math.min(rows.length - 1, Math.max(0, mgmtCursor + delta));
    applyMgmtCursor(a.container, true);
  }

  // mgmtAction runs the per-view keyboard shortcut for the selected row,
  // mirroring the hem TUI: moneypennies — enter=ping, e=toggle enabled,
  // s=set default, d=delete, n=new; traits — enter/e=edit, d=delete, n=new;
  // projects — enter=open (filter dashboard), e=edit, d=delete, n=new.
  // Returns true if the key was handled.
  function mgmtAction(key) {
    const a = activeMgmtList();
    if (!a) return false;
    const row = mgmtRows(a.container)[mgmtCursor];
    if (a.kind === 'mp') {
      const btn = row && row.querySelector('button[data-mp]');
      const name = btn ? btn.dataset.mp : null;
      switch (key) {
        case 'Enter': if (name) pingMoneypenny(name); return true;
        case 'e': if (name) toggleMoneypennyEnabled(name); return true;
        case 's': if (name) setDefaultMoneypenny(name); return true;
        case 'd': if (name) deleteMoneypenny(name); return true;
        case 'n': showAddMoneypennyModal(); return true;
      }
    } else if (a.kind === 'ponsonby') {
      const id = row ? row.dataset.ponsonbyId : null;
      switch (key) {
        case 'Enter': if (id) showPonsonbyDetail(id); return true;
        case 'e': if (id) showPonsonbyForm(id); return true;
        case 's': if (id) togglePonsonbyDefault(id); return true;
        case 'd': if (id) deletePonsonby(id); return true;
        case 'n': showPonsonbyForm(); return true;
        case 'r': loadPonsonbies(); return true;
      }
    } else if (a.kind === 'project') {
      const name = row ? row.dataset.projectName : null;
      switch (key) {
        case 'Enter':
          if (name) {
            selectOnlyProject(name);
            hideProjectsView();
          }
          return true;
        case 'e': if (name) showEditProjectModal(name); return true;
        case 'd': if (name) deleteProject(name); return true;
        case 'n': showCreateProjectModal(); return true;
      }
    } else {
      const btn = row && row.querySelector('button[data-trait-id]');
      const id = btn ? btn.dataset.traitId : null;
      // The trait name lives on the delete button (the edit button omits it).
      const delBtn = row && row.querySelector('button[data-action="delete"][data-trait-name]');
      const tname = delBtn ? delBtn.dataset.traitName : null;
      switch (key) {
        case 'Enter': case 'e': if (id) showEditTraitModal(id); return true;
        case 'd': if (id) deleteTrait(id, tname); return true;
        case 'n': showCreateTraitModal(); return true;
      }
    }
    return false;
  }

  // handleWizardListKey gives keyboard navigation to the create/duplicate
  // wizard's list steps: the moneypenny picker (`.dir-entry[data-mp]`, j/k move
  // the selection, Enter advances) and the path browser (`.dir-entry[data-path]`,
  // j/k move, Enter opens the directory). Returns true if it handled the key.
  function handleWizardListKey(e) {
    const overlay = document.querySelector('.modal-overlay');
    if (!overlay) return false;
    if (e.metaKey || e.altKey) return false;
    // Allow auto-repeat for navigation (holding j/k to scroll a long listing),
    // but never for Enter — a held Enter must not rapidly descend directories.
    if (e.repeat && e.key === 'Enter') return false;
    const tag = (e.target.tagName || '').toLowerCase();
    if (tag === 'input' || tag === 'textarea' || tag === 'select' || e.target.isContentEditable) return false;
    const onButton = tag === 'button' || tag === 'a';
    const nav = (entries, onEnter) => {
      let idx = entries.findIndex(el => el.classList.contains('selected'));
      if (e.key === 'ArrowDown' || e.key === 'j' ||
          (e.ctrlKey && e.key.toLowerCase() === 'j')) {
        idx = Math.min(entries.length - 1, (idx < 0 ? -1 : idx) + 1);
      } else if (e.key === 'ArrowUp' || e.key === 'k' ||
                 (e.ctrlKey && e.key.toLowerCase() === 'k')) {
        idx = Math.max(0, (idx < 0 ? 0 : idx) - 1);
      }
      else if (e.key === 'Enter') {
        // Let a focused button (Cancel/Back/Next/…) activate natively.
        if (onButton) return false;
        e.preventDefault(); onEnter(idx); return true;
      }
      else return false;
      e.preventDefault();
      entries.forEach((el, i) => el.classList.toggle('selected', i === idx));
      entries[idx].scrollIntoView({ block: 'nearest' });
      return true;
    };
    const mpEntries = Array.from(overlay.querySelectorAll('.dir-entry[data-mp]'));
    if (mpEntries.length) {
      return nav(mpEntries, (idx) => {
        if (idx >= 0) wizardState.selectedMP = mpEntries[idx].dataset.mp;
        showWizardStep2();
      });
    }
    const pathEntries = Array.from(overlay.querySelectorAll('.dir-entry[data-path]'));
    if (pathEntries.length) {
      return nav(pathEntries, (idx) => { if (idx >= 0) pathEntries[idx].click(); });
    }
    return false;
  }

  // Scroll the chat message pane by a half page (dir: -1 up, 1 down).
  function chatScroll(dir) {
    const c = document.getElementById('chat-messages');
    if (c) c.scrollBy({ top: dir * c.clientHeight * 0.5, behavior: 'auto' });
  }

  // Scroll the chat message pane by roughly a few lines (dir: -1 up, 1 down).
  // Used by the in-conversation keyboard nav mode (j/k).
  function chatScrollLine(dir) {
    const c = document.getElementById('chat-messages');
    if (c) c.scrollBy({ top: dir * 80, behavior: 'auto' });
  }

  // enterChatNavMode leaves the command palette (if open) and switches to a
  // lightweight keyboard navigation mode: the message input is blurred and j/k
  // (or arrows) scroll the transcript. Escape returns to the input.
  function enterChatNavMode() {
    cmdPaletteOpen = false;
    closeWizard();
    chatNavMode = true;
    const inp = document.getElementById('chat-input');
    if (inp) inp.blur();
  }

  function exitChatNavMode(focusInput) {
    chatNavMode = false;
    if (focusInput) {
      const inp = document.getElementById('chat-input');
      if (inp) inp.focus();
    }
  }

  // --- Chat ---

  let currentSessionName = '';
  let currentSessionNick = '';

  // sessionNameFromCache returns the known display name for a session id from the
  // most recent dashboard payload, or '' if not found. Used so deep-link/hash and
  // parent-stack opens show the real name immediately instead of the GUID.
  function sessionNameFromCache(sessionId) {
    if (lastDashboardData && Array.isArray(lastDashboardData.rows)) {
      for (const row of lastDashboardData.rows) {
        if (row[0] === sessionId && row[1]) return row[1];
      }
    }
    return '';
  }

  // sessionNickFromCache returns the known nickname for a session id from the most
  // recent dashboard payload, or '' if not found.
  function sessionNickFromCache(sessionId) {
    if (lastDashboardData && Array.isArray(lastDashboardData.rows)) {
      for (const row of lastDashboardData.rows) {
        if (row[0] === sessionId) return row[9] || '';
      }
    }
    return '';
  }

  // setChatTitle renders the chat header title, prefixing the (styled) nickname
  // and a Subagent marker when applicable.
  function setChatTitle() {
    document.getElementById('chat-avatar').innerHTML = window.jamesAgentFace.render(currentSession);
    const prefix = parentSessionStack.length > 0 ? 'Subagent: ' : '';
    const nickHtml = currentSessionNick
      ? `<span class="session-nick">${escapeHtml(currentSessionNick)}</span> · `
      : '';
    document.getElementById('chat-title').innerHTML =
      escapeHtml(prefix) + nickHtml + escapeHtml(currentSessionName);
  }

  async function openChat(sessionId, name, mp) {
    dismissSkillSuggestions();
    document.getElementById('chat-questionnaires')?.replaceChildren();
    cacheChatDraft();
    releaseActiveWatch();
    chatGeneration++;
    stopDashboardPoll();
    stopChatPoll();
    currentSession = sessionId;
    currentAttention = null;
    const attentionBanner = document.getElementById('chat-attention');
    if (attentionBanner) attentionBanner.hidden = true;
    currentSessionStatus = '';
    multilineCompose = localStorage.getItem(`qewMultilineCompose:${sessionId}`) === '1';
    syncComposeModeToggle();
    currentSessionName = name || sessionNameFromCache(sessionId) || sessionId.substring(0, 12);
    currentSessionNick = sessionNickFromCache(sessionId);
    currentSessionMP = mp || '';
    currentSessionAgent = '';
    sessionDefaultModel = '';
    sessionDefaultEffort = '';
    sessionDefaultContext = '';
    overrideModel = '';
    overrideEffort = '';
    overrideContext = '';
    syncSchedulesToggle([]);
    document.getElementById('dashboard-view').style.display = 'none';
    document.getElementById('moneypennies-view').style.display = 'none';
    document.getElementById('ponsonbies-view').style.display = 'none';
    document.getElementById('projects-view').style.display = 'none';
    document.getElementById('traits-view').style.display = 'none';
    document.getElementById('chat-view').style.display = 'flex';
    setChatTitle();
    document.getElementById('chat-mp').textContent = currentSessionMP ? '@ ' + currentSessionMP : '';
    document.getElementById('chat-context').textContent = '';
    document.getElementById('chat-messages').innerHTML = '<div class="loading">Loading...</div>';
    const chatInput = document.getElementById('chat-input');
    chatInput.value = chatInputCache[sessionId] || '';
    clearPendingAttachments();
    autoResize(chatInput);
    // Focus the message input by default when opening a session.
    chatInput.focus();
    chatNavMode = false;
    lastChatHTML = '';
    queuedMessages = { items: [] };
    chatConversation = [];
    chatRecentCount = 0;
    chatTotal = 0;
    chatLoadingMore = false;
    chatHistoryCursor = '';
    chatForceScrollBottom = false;
    lastSchedules = [];
    lastSubagents = [];
    allSubagents = [];
    lastActivity = [];
    lastTodos = null;
    nextTodoRead = 0;
    syncTodosToggle();
    // Keep an in-app entry behind the session for browser/mobile Back.
    const newHash = '#/session/' + sessionId;
    if (window.location.hash !== newHash) {
      history.pushState({ qewSession: true, parents: parentSessionStack.slice() }, '', newHash);
    }
    await loadChat();
    requestActiveWatch();
    if (currentSession) startChatPoll();
  }

  window._openSubagent = function(sessionId, name, mp) {
    // Push current session onto parent stack.
    parentSessionStack.push({ id: currentSession, name: currentSessionName, mp: currentSessionMP });
    openChat(sessionId, name, mp);
  };

  function cacheChatDraft() {
    if (currentSession) {
      const draft = document.getElementById('chat-input').value;
      if (draft) chatInputCache[currentSession] = draft;
      else delete chatInputCache[currentSession];
    }
  }

  function closeChat(navigate = true) {
    dismissSkillSuggestions();
    cacheChatDraft();
    if (navigate && history.state && history.state.qewSession) {
      history.back();
      return;
    }
    // Legacy/unmanaged hash navigation can still return to a subagent's parent.
    if (navigate && parentSessionStack.length > 0) {
      const parent = parentSessionStack.pop();
      openChat(parent.id, parent.name, parent.mp);
      return;
    }
    releaseActiveWatch();
    parentSessionStack = [];
    chatGeneration++;
    currentSession = null;
    currentSessionName = '';
    currentSessionMP = '';
    currentSessionAgent = '';
    sessionDefaultModel = '';
    sessionDefaultEffort = '';
    sessionDefaultContext = '';
    overrideModel = '';
    overrideEffort = '';
    overrideContext = '';
    document.getElementById('chat-view').style.display = 'none';
    document.getElementById('dashboard-view').style.display = 'flex';
    if (window.location.hash) history.replaceState(null, '', window.location.pathname + window.location.search);
    stopChatPoll();
    loadDashboard();
    startDashboardPoll();
  }

  function renderAttentionBanner(report) {
    if (!report || !Object.prototype.hasOwnProperty.call(report, 'attention')) return;
    if (currentAttention && report.attention && report.attention.revision <= currentAttention.revision) return;
    currentAttention = report.attention || null;
    const banner = document.getElementById('chat-attention');
    if (!banner) return;
    banner.hidden = !currentAttention || !currentAttention.kind;
    deliverAttention(currentSession, currentSessionName, currentAttention);
    if (banner.hidden) return;
    const label = attentionLabel(currentAttention.kind);
    banner.innerHTML = `<strong>${escapeHtml(label)}</strong> ${escapeHtml(currentAttention.reason)}
      <button class="btn-muted" id="resolve-attention-btn">Resolve</button>`;
    document.getElementById('resolve-attention-btn').addEventListener('click', resolveAttention);
  }

  async function loadAttention(sessionId) {
    try {
      const resp = await apiCall('show', 'session', [sessionId]);
      if (resp.status === 'error') throw new Error(resp.message);
      if (resp.data) deliverAttention(sessionId, resp.data.name, resp.data.attention);
    } catch (error) {
      console.warn('Unable to refresh attention; the request remains available on the dashboard', error);
    }
  }

  async function resolveAttention() {
    if (!currentSession || !currentAttention || !currentAttention.kind) return;
    const sessionId = currentSession;
    const generation = chatGeneration;
    const revision = currentAttention.revision;
    try {
      const resp = await apiCall('resolve', 'attention', [sessionId, '--revision', String(revision)]);
      if (resp.status === 'error') throw new Error(resp.message);
      if (currentSession !== sessionId || chatGeneration !== generation) return;
      renderAttentionBanner(resp.data);
      loadChat();
    } catch (error) {
      if (currentSession !== sessionId || chatGeneration !== generation) return;
      alert(`Unable to resolve attention: ${error.message}`);
      loadChat();
    }
  }

  function loadChat() {
    if (!currentSession) return Promise.resolve();
    if (!chatRefresh) {
      const generation = chatGeneration;
      chatRefresh = refreshChat().finally(() => {
        chatRefresh = null;
        // Navigation during an in-flight read must not starve the newly opened chat.
        if (currentSession && generation !== chatGeneration) return loadChat();
      });
    }
    return chatRefresh;
  }

  async function refreshChat() {
    if (!currentSession) return;
    const sessAtStart = currentSession;
    const generation = chatGeneration;
    try {
      const watermark = sessionWatermarks[currentSession] || { revision: 0, generation: 0 };
      const historyArgs = [currentSession, '--count', String(CHAT_PAGE_SIZE), '--from', '0'];
      const historyCall = watermark.revision > 0
        ? apiCall('reconcile', 'session', [currentSession, '--revision', String(watermark.revision), '--generation', String(watermark.generation)])
        : apiCall('history', 'session', historyArgs);
      const calls = [
        historyCall,
        optionalCall('show', 'session', [currentSession, '--questionnaires']),
        optionalCall('list', 'schedule', ['--session-id', currentSession, '--status', 'pending', '--limit', '50']),
        optionalCall('list', 'subsession', [currentSession]),
      ];
      // Always fetch activity — avoids race where status isn't yet "working" on current poll.
      const readTodos = (!currentSessionAgent || supportsTodos(currentSessionAgent)) &&
        Date.now() >= nextTodoRead;
      if (readTodos) nextTodoRead = Date.now() + 2000;
      else if (supportsTodos(currentSessionAgent) && currentSessionStatus === 'working' && todoRefreshTimer === null) {
        todoRefreshTimer = setTimeout(async () => {
          todoRefreshTimer = null;
          await chatRefresh;
          if (currentSession === sessAtStart && generation === chatGeneration &&
              currentSessionStatus === 'working' && Date.now() >= nextTodoRead) loadChat();
        }, Math.max(0, nextTodoRead - Date.now()));
      }
      calls.push(optionalCall('activity', 'session', readTodos ? [currentSession, '--todos', '--queue'] : [currentSession, '--queue'],
        readTodos ? 2500 : undefined));
      let [histResp, showResp, schedResp, subsResp, actResp] = await Promise.all(calls);
      // Bail out if the user navigated to a different session while we awaited;
      // otherwise we'd overwrite the new session's state with stale data.
      if (currentSession !== sessAtStart || generation !== chatGeneration) return;
      // Reconcile is bounded and authoritative. An unchanged reconcile is
      // metadata-only by design; preserve the existing transcript in that
      // case. Older Hems and malformed/legacy responses still fall back to
      // the normal history read without disabling polling.
      const reconcileMetadataOnly = watermark.revision > 0 &&
        histResp.status === 'ok' && histResp.data &&
        typeof histResp.data.revision === 'number' &&
        typeof histResp.data.generation === 'number' &&
        typeof histResp.data.total === 'number' &&
        !Array.isArray(histResp.data.conversation) &&
        histResp.data.revision === watermark.revision &&
        histResp.data.generation === watermark.generation;
      if (histResp.status === 'error' || !histResp.data ||
          (!Array.isArray(histResp.data.conversation) && !reconcileMetadataOnly)) {
        if (watermark.revision > 0) {
          const fallback = await apiCall('history', 'session', historyArgs);
          if (currentSession !== sessAtStart || generation !== chatGeneration) return;
          histResp = fallback;
        }
      }
      if (histResp.status === 'error') {
        throw new Error(histResp.message || 'Unable to load conversation');
      }
      renderAttentionBanner(histResp.data);
      if (histResp.data && typeof histResp.data.revision === 'number') {
        const next = { revision: histResp.data.revision, generation: histResp.data.generation || 0 };
        const changedGeneration = watermark.generation !== 0 && next.generation !== watermark.generation;
        if (histResp.data.reset_required || changedGeneration) chatConversation = [];
        sessionWatermarks[currentSession] = next;
        if (!Array.isArray(histResp.data.conversation) && !histResp.data.reset_required) {
          histResp = null;
        }
      }
      // Extract session status and moneypenny.
      if (showResp && showResp.status === 'ok' && showResp.data) {
        if (Array.isArray(showResp.data.questionnaires)) renderQuestionnaires(showResp.data.questionnaires);
        currentSessionStatus = showResp.data.status || '';
        // Backfill the session name/nick when we opened without one (e.g. via a
        // deep-link/hash route or the parent-stack), so the title shows the
        // real name instead of the truncated session GUID fallback.
        let titleDirty = false;
        if (showResp.data.name && currentSessionName === currentSession.substring(0, 12)) {
          currentSessionName = showResp.data.name;
          titleDirty = true;
        }
        if (typeof showResp.data.nick === 'string' && showResp.data.nick !== currentSessionNick) {
          currentSessionNick = showResp.data.nick;
          titleDirty = true;
        }
        if (titleDirty) {
          setChatTitle();
        }
        const hostChanged = showResp.data.moneypenny && showResp.data.moneypenny !== currentSessionMP;
        if (hostChanged) {
          currentSessionMP = showResp.data.moneypenny;
          document.getElementById('chat-mp').textContent = '@ ' + currentSessionMP;
        }
        // Context usage indicator (custom-compaction sessions track this).
        const ctxEl = document.getElementById('chat-context');
        if (ctxEl) {
          const win = showResp.data.context_window || 0;
          const tok = showResp.data.context_tokens || 0;
          const cost = showResp.data.opencode_cost || 0;
          const hasOpenCodeCost = showResp.data.agent === 'opencode';
          const costLabel = hasOpenCodeCost ? ` · $${cost.toFixed(4)}` : '';
          if (win > 0) {
            const pct = Math.round(tok / win * 100);
            ctxEl.textContent = `🗃️ ${pct}% (${Math.round(tok/1000)}k/${Math.round(win/1000)}k)${costLabel}`;
            ctxEl.style.color = pct >= 75 ? 'var(--warning, #e0a030)' : 'var(--muted)';
            ctxEl.title = `Context usage: ${tok} / ${win} tokens (${showResp.data.compaction_mode || 'agent'} compaction)${hasOpenCodeCost ? `; OpenCode cost: $${cost.toFixed(4)}` : ''}`;
          } else if (hasOpenCodeCost) {
            ctxEl.textContent = `💲 $${cost.toFixed(4)}`;
            ctxEl.style.color = 'var(--muted)';
            ctxEl.title = `OpenCode provider-reported session cost: $${cost.toFixed(4)}`;
          } else {
            ctxEl.textContent = '';
          }
        }
        // Capture agent + default model/effort for the override dropdowns (once).
        if (!currentSessionAgent) {
          currentSessionAgent = showResp.data.agent || '';
          refreshSkillSuggestions();
          syncTodosToggle();
          sessionDefaultModel = showResp.data.model || '';
          sessionDefaultEffort = showResp.data.effort || '';
          sessionDefaultContext = showResp.data.context_tier || '';
          populateOverrideSelects();
        } else if (hostChanged) {
          populateOverrideSelects();
        }
      }
      // Extract schedules. The `list schedule` table is
      // [ID, Status, Scheduled At, Prompt, Cron].
      let schedules = lastSchedules;
      if (schedResp && schedResp.status === 'ok' && schedResp.data && schedResp.data.rows) {
        schedules = schedResp.data.rows.map(r => ({
          id: r[0], status: r[1], scheduledAt: r[2], prompt: r[3], cron: r[4] || '',
        })).filter(s => s.status === 'pending');
      }
      // Extract subagents.
      let subagents = allSubagents;
      if (subsResp && subsResp.status === 'ok' && subsResp.data && subsResp.data.rows) {
        subagents = subsResp.data.rows.map(r => ({
          sessionId: r[0], name: r[1], status: r[2], yolo: r[3] === 'true',
        }));
      }
      // Extract activity.
      let activity = lastActivity;
      if (actResp && actResp.status === 'ok' && actResp.data && actResp.data.activity) {
        activity = actResp.data.activity;
      }
      if (Array.isArray(actResp?.data?.queue?.items)) queuedMessages = actResp.data.queue;
      if (currentSessionStatus !== 'working') {
        lastTodos = null;
        nextTodoRead = 0;
      } else if (readTodos && supportsTodos(currentSessionAgent)) {
        lastTodos = actResp?.data?.todos || { unavailable: true };
      }
      lastSchedules = schedules;
      syncSchedulesToggle(schedules);
      allSubagents = subagents;
      lastSubagents = subagents.filter(sub => !String(sub.status || '').toLowerCase().includes('completed'));
      lastActivity = activity;
      if (histResp) mergeRecentHistory(histResp.data);
      setConnectionState(true);
      clearBackendRecovery();
      renderChat(false);
      if (histResp && histResp.data && Array.isArray(histResp.data.conversation)) {
        acknowledgeRenderedSnapshot(sessAtStart, histResp.data);
      }
    } catch (e) {
      if (currentSession !== sessAtStart || generation !== chatGeneration) return;
      setConnectionState(false);
      scheduleBackendRecovery();
    }
  }

  // mergeRecentHistory folds the latest poll window (from=0) into chatConversation
  // while preserving any older turns the user scroll-loaded. Mirrors the merge in
  // hem/pkg/ui/chat.go historyLoadedMsg. The "from" offset is end-relative, so as
  // new turns arrive the older/recent boundary shifts by the total delta.
  function mergeRecentHistory(data) {
    const recent = (data && Array.isArray(data.conversation)) ? data.conversation : [];
    const total = (data && typeof data.total === 'number') ? data.total : recent.length;
    const truncated = data && data.truncated === true;
    if (data && typeof data.next_cursor === 'string') chatHistoryCursor = data.next_cursor;

    // Don't let an empty poll (a transient race during working state) wipe out a
    // conversation we already have — just refresh the known total.
    if (recent.length === 0 && chatConversation.length > 0) {
      if (total < chatTotal) chatConversation = [];
      chatTotal = total;
      return;
    }

    // While an older-history fetch is in flight, leave chatConversation untouched
    // so the two mutators never interleave on the same array (the older fetch's
    // end-relative offset would otherwise become stale). The next poll reconciles.
    if (chatLoadingMore) {
      chatTotal = total;
      return;
    }

    const previousTotal = chatTotal;
    chatTotal = total;

    // A truncated reconcile is a tail, not a complete transcript. Replace the
    // overlapping tail when possible; if there is no overlap, retain older
    // loaded turns rather than fabricating a contiguous transcript or dropping
    // them because the cursor gap exceeded the bounded snapshot.
    if (truncated) {
      if (total < previousTotal) {
        chatConversation = recent.slice();
        chatRecentCount = recent.length;
        return;
      }
      let overlap = -1;
      for (let i = 0; i < recent.length && overlap < 0; i++) {
        if (recent[i] && recent[i].id != null) {
          overlap = chatConversation.findIndex(turn => turn && turn.id === recent[i].id);
        }
      }
      if (overlap >= 0) {
        chatConversation = chatConversation.slice(0, overlap).concat(recent);
        chatRecentCount = recent.length;
      } else if (chatConversation.length === 0) {
        chatConversation = recent.slice();
        chatRecentCount = recent.length;
      }
      return;
    }

    // A shrinking total shouldn't happen, but if it does the incremental merge
    // could fabricate/duplicate turns — reset to the recent window instead.
    if (total < previousTotal) {
      chatConversation = recent.slice();
      chatRecentCount = recent.length;
      return;
    }

    const prevServerKnown = chatConversation.length;
    let delta = total - previousTotal;
    if (delta < 0) delta = 0;
    // If more than one page of new turns arrived since the last poll, the recent
    // window (last CHAT_PAGE_SIZE turns) doesn't reach back to the turns we
    // already have — there's an unrecoverable gap between them. Concatenating
    // would create a non-contiguous array and corrupt the end-relative paging
    // offset, so reset to the recent window (the user can scroll-load the rest).
    if (delta > recent.length) {
      chatConversation = recent.slice();
      chatRecentCount = recent.length;
      return;
    }
    let olderCount = prevServerKnown - recent.length + delta;
    if (olderCount < 0) olderCount = 0;
    if (olderCount > prevServerKnown) olderCount = prevServerKnown;
    chatConversation = chatConversation.slice(0, olderCount).concat(recent);
    chatRecentCount = recent.length;
  }

  // loadOlderHistory fetches the next older page and prepends it. Triggered when
  // the user scrolls to the top of the chat. Mirrors loadOlderHistory in the TUI.
  async function loadOlderHistory() {
    if (chatLoadingMore || !currentSession) return;
    const from = chatConversation.length;
    const remaining = chatTotal - from;
    if (remaining <= 0) return;
    const count = Math.min(CHAT_PAGE_SIZE, remaining);
    chatLoadingMore = true;
    const sessAtStart = currentSession;
    const knownTotal = chatTotal;
    try {
      const args = [currentSession, '--count', String(count), '--from', chatHistoryCursor ? '0' : String(from)];
      if (chatHistoryCursor) args.push('--cursor', chatHistoryCursor);
      const resp = await apiCall('history', 'session', args);
      // Discard if the session changed, or if a concurrent poll moved the total
      // (which would make this end-relative page overlap/misalign). The user can
      // scroll again to retry against the new state.
      if (currentSession !== sessAtStart || chatTotal !== knownTotal) return;
      if (resp.status === 'ok' && resp.data && Array.isArray(resp.data.conversation) && resp.data.conversation.length) {
        chatConversation = resp.data.conversation.concat(chatConversation);
        chatHistoryCursor = typeof resp.data.next_cursor === 'string' ? resp.data.next_cursor : '';
        renderChat(true);
      }
    } catch (e) { /* leave state intact; next scroll retries */ }
    finally {
      chatLoadingMore = false;
    }
  }

  // ensureChatScrollable eagerly loads older pages while the visible content is
  // too short to produce a scrollbar but older turns still exist. Without this,
  // hiding the train of thought can leave only the final answer on screen — with
  // nothing to scroll, the user can never scroll up to lazy-load older turns and
  // reach their own prompt. Guarded against no-progress so it can't spin forever.
  async function ensureChatScrollable() {
    const container = document.getElementById('chat-messages');
    if (!container) return;
    let guard = 0;
    while (
      !chatLoadingMore &&
      chatConversation.length < chatTotal &&
      container.scrollHeight <= container.clientHeight + 4 &&
      guard++ < 50
    ) {
      const before = chatConversation.length;
      await loadOlderHistory();
      if (chatConversation.length <= before) break;
    }
  }

  function truncateActivityContent(content) {
    const limit = 180;
    return content.length > limit ? content.slice(0, limit - 3) + '...' : content;
  }

  // Progressive updates often repeat the preceding status verbatim with more
  // detail. Only remove an immediately preceding update of the same category.
  function collapseSupersededActivity(entries, typeOf, contentOf) {
    return entries.filter((entry, index) => {
      const next = entries[index + 1];
      const type = typeOf(entry);
      if (!type || !next || type !== typeOf(next)) return true;
      const current = String(contentOf(entry) || '').trim();
      const successor = String(contentOf(next) || '').trim();
      return !current || !successor || !successor.includes(current);
    });
  }

  function collapseSupersededActivityTurns(turns) {
    return collapseSupersededActivity(
      turns,
      turn => isThoughtTurn(turn.role) ? turn.role : '',
      turn => turn.content,
    );
  }

  function isThoughtTurn(role) {
    return role === 'thinking' || role === 'agent_text' || role === 'scheduled';
  }

  function collapseSupersededActivityEvents(events) {
    return collapseSupersededActivity(events, event => event.type, event => event.summary);
  }

  function renderTodos(snapshot, full) {
    if (!snapshot) return '';
    if (snapshot.unavailable) return '<div class="msg todo-indicator">Todo list unavailable</div>';
    const items = snapshot.items || [];
    if (!items.length) return '';
    const firstOpen = items.findIndex(item => item.status !== 'done' && item.status !== 'cancelled');
    if (firstOpen < 0 && !snapshot.truncated) return '';
    const total = `${items.length}${snapshot.truncated ? '+' : ''}`;
    if (!full) {
      let index = items.findIndex(item => item.status === 'in_progress');
      if (index < 0) index = firstOpen;
      const item = items[index];
      if (!item) {
        const done = items.filter(todo => todo.status === 'done').length;
        return `<div class="msg todo-indicator">☑️ ${done}/${total} done</div>`;
      }
      const icon = item.status === 'in_progress' ? '▶️' : item.status === 'blocked' ? '⚠️' : '□';
      return `<div class="msg todo-indicator">${icon} ${index + 1}/${total}: ${escapeHtml(item.content)}</div>`;
    }
    const rows = items.map((item, index) => {
      const text = escapeHtml(item.content);
      const [icon, label] = item.status === 'done' ? ['✓', 'Done'] :
        item.status === 'in_progress' ? ['▶', 'In progress'] :
        item.status === 'blocked' ? ['⚠', 'Blocked'] :
        item.status === 'cancelled' ? ['–', 'Cancelled'] : ['□', 'Pending'];
      return `<li><span title="${label}">${icon}</span> ${index + 1}. ${item.status === 'done' ? `<s>${text}</s>` : text}</li>`;
    }).join('');
    return `<div class="msg todo-indicator"><ul aria-label="Todos">${rows}</ul>${snapshot.truncated ? 'More todos not shown' : ''}</div>`;
  }

  function renderChat(prepend) {
    const container = document.getElementById('chat-messages');
    const serverTurns = chatConversation;
    const subagents = lastSubagents;
    const activity = lastActivity;

    const hasIndicators = (currentSessionStatus === 'working') || (subagents && subagents.length > 0);
    if (serverTurns.length === 0 && queuedMessages.items.length === 0 && !hasIndicators) {
      if (lastChatHTML === '__empty__') return;
      lastChatHTML = '__empty__';
      container.innerHTML = '<div class="empty-state">No messages yet</div>';
      return;
    }

    const activityTurns = collapseSupersededActivityTurns(serverTurns);
    const working = currentSessionStatus === 'working';
    const showThoughts = thoughtMode !== 'Hidden';
    const expandedActivity = thoughtMode !== 'Compact';
    const activeBoundary = working
      ? activityTurns.findLastIndex(turn => ['user', 'callback', 'scheduled', 'assistant', 'compaction'].includes(turn.role))
      : activityTurns.length;
    const activeStart = activityTurns[activeBoundary]?.role === 'scheduled' ? activeBoundary : activeBoundary + 1;
    const todoIndex = Math.min(activeStart, activityTurns.length);
    const todosHTML = working ? renderTodos(lastTodos, expandedTodos) : '';
    const faces = window.jamesAgentFace;
    const assistantFace = faces.render(currentSession);
    const humanFace = faces.renderUserPhoto(userPhoto);
    const withFace = (face, message) => face ? `<div class="msg-with-face">${face}${message}</div>` : message;
    let html = '';
    let skippedThoughts = false;
    for (const [index, turn] of activityTurns.entries()) {
      if (index === todoIndex) html += todosHTML;
      const agentName = currentSessionNick || currentSessionName || 'agent';
      const content = turn.content || '(empty)';

      if (turn.role === 'artifact') {
        html += renderArtifactCard(content, currentSession, turn.created_at);
        continue;
      }
      if (['questionnaire', 'questionnaire_submitted', 'questionnaire_discarded'].includes(turn.role)) {
        html += renderQuestionnaireHistory(content, turn.role);
        continue;
      }
      if (turn.role === 'callback' || (turn.role === 'user' && turn.source_session_id)) {
        const callback = turn.role === 'callback';
        const sender = escapeHtml(turn.source_name || (callback ? 'subagent' : 'agent'));
        const body = callback ? content.replace(/^↩️ Callback from [^\r\n]*:\r?\n\r?\n/, '') : content;
        const preview = escapeHtml(body.trimStart().split(/\r?\n/, 1)[0] || '(empty)');
        const timestamp = turn.created_at ? ` <span class="agent-message-time">${escapeHtml(formatTurnTime(turn.created_at))}</span>` : '';
        const face = faces.render(turn.source_session_id);
        const icon = callback ? '↩️ ' : face ? '' : '🕴️ ';
        html += withFace(face, `<details class="msg agent-message${callback ? ' callback' : ''}" data-agent-turn="${Number(turn.id)}">
          <summary class="msg-role${callback ? '' : ' agent-user'}">${icon}${sender}${timestamp}<span class="agent-message-preview">: ${preview}</span></summary>
          <div class="msg-content">${formatContent(content)}</div>
        </details>`);
        continue;
      }
      if (turn.role === 'notification') {
        html += `<div class="msg notification">🔔 <strong>Action needed:</strong> ${formatContent(content)}</div>`;
        continue;
      }
      // Train-of-thought turns get a compact, indented, gray rendering with
      // the emoji inline — no role-name header. Hidden unless the toggle is on.
      // Scheduled-invocation prompts render the same way (⏰) so they read as
      // background activity rather than a user message.
      if (turn.role === 'thinking' || turn.role === 'agent_text' || turn.role === 'scheduled') {
        if (!showThoughts || (thoughtMode !== 'Historic' && index < activeStart)) {
          skippedThoughts = true;
          continue;
        }
        const icon = turn.role === 'thinking' ? '💭' : turn.role === 'scheduled' ? '⏰' : '📝';
        const thoughtContent = expandedActivity ? content : truncateActivityContent(content);
        const timestamp = turn.created_at ? `${escapeHtml(formatTurnTime(turn.created_at))} ` : '';
        html += `<div class="msg thought">${timestamp}${icon} ${formatContent(thoughtContent)}</div>`;
        continue;
      }

      // Compaction marker: collapsed single line. The distillation's
      // thinking/agent_text turns (shown when train-of-thought is on) carry the
      // detail.
      if (turn.role === 'compaction') {
        html += `<div class="msg system-note">🗃️ Session compacted</div>`;
        continue;
      }

      // System turns (e.g. agent process errors) are de-emphasized so they don't
      // read like the agent's final answer.
      if (turn.role === 'system') {
        html += `<div class="msg system-note">⚙ ${formatContent(content)}</div>`;
        continue;
      }

      let roleLabel;
      switch (turn.role) {
        case 'user':       roleLabel = (humanFace ? '' : '🧑‍💻 ') + escapeHtml(turn.source_name || userLabel); break;
        case 'assistant':  roleLabel = (assistantFace ? '' : '🕴️ ') + escapeHtml(agentName); break;
        default:           roleLabel = turn.role;
      }
      const face = turn.role === 'user' ? humanFace : turn.role === 'assistant' ? assistantFace : '';
      html += withFace(face, `
        <div class="msg">
          <div class="msg-role ${turn.role}">${roleLabel}${turn.created_at ? ` <span style="color:var(--muted);font-weight:normal">${escapeHtml(formatTurnTime(turn.created_at))}</span>` : ''}</div>
          <div class="msg-content">${formatContent(content)}</div>
        </div>`);
    }
    if (todoIndex === activityTurns.length) html += todosHTML;
    // Working indicator with activity events.
    if (working) {
      if (showThoughts && activity && activity.length > 0) {
        const collapsedActivity = collapseSupersededActivityEvents(activity);
        const recentAct = expandedActivity ? collapsedActivity : collapsedActivity.slice(-5);
        for (const ev of recentAct) {
          const icon = ev.type === 'tool_use' ? '🔧' : ev.type === 'text' ? '📝' : '💭';
          const timestamp = ev.timestamp ? `${escapeHtml(formatTurnTime(ev.timestamp))} ` : '';
          const summary = expandedActivity ? ev.summary : truncateActivityContent(ev.summary);
          html += `<div class="msg activity-indicator">${timestamp}${icon} ${escapeHtml(summary)}</div>`;
        }

      } else {
        const spyVerbs = ['Infiltrating...', 'Surveilling...', 'Decrypting...', 'On a mission...', 'Going undercover...', 'Acquiring intel...', 'Intercepting...', 'Extracting...'];
        const spyVerb = showThoughts ? spyVerbs[Math.floor(Math.random() * spyVerbs.length)] : 'Working…';
        html += `<div class="msg working-indicator">🕴️ ${spyVerb}</div>`;
      }
    }
    // Show pending messages after the current run's activity.
    for (const qm of queuedMessages.items) {
      html += withFace(humanFace, `
        <div class="msg">
          <div class="msg-role user">⏳ ${escapeHtml(userLabel)} <span style="color:var(--muted);font-weight:normal">[Queued]</span></div>
          <div class="msg-content">${formatContent(qm.prompt)}${qm.truncated ? '<p>Preview only: message too large to edit.</p>' : ''}</div>
          <div class="queued-message-actions">
            ${qm.truncated ? '' : `<button type="button" class="btn-muted" data-edit-queued="${escapeAttr(qm.id)}">Edit</button>`}
            <button type="button" class="btn-muted" data-cancel-queued="${escapeAttr(qm.id)}">Cancel</button>
          </div>
        </div>`);
    }
    if (queuedMessages.more) html += '<div class="msg system-note">More messages are queued.</div>';
    // Subagents.
    if (subagents && subagents.length > 0) {
      for (let si = 0; si < subagents.length; si++) {
        const sub = subagents[si];
        const name = sub.name || (sub.sessionId ? sub.sessionId.substring(0, 12) + '...' : '?');
        const num = sub.yolo ? '00' + (si + 1) : String(si + 1);
        html += `<div class="msg subagent-indicator" style="cursor:pointer" onclick="window._openSubagent('${sub.sessionId}','${escapeHtml(name)}')">🕴️ ${num} ${escapeHtml(name)} [${escapeHtml(sub.status)}]</div>`;
      }
    }
    // If every server turn was a hidden train-of-thought turn (and there are no
    // indicators/queued messages), show a hint instead of leaving the pane on
    // its stale/loading content — `html===''` would otherwise match an empty
    // `lastChatHTML` and skip the DOM update below.
    if (html === '') {
      html = skippedThoughts
        ? '<div class="empty-state">Train of thought hidden in this mode — press t to change modes</div>'
        : '<div class="empty-state">No messages yet</div>';
    }
    // Skip re-render if content hasn't changed (preserves selection and scroll).
    // A forced bottom-scroll (after sending) must still run, so don't skip then.
    if (html === lastChatHTML && !chatForceScrollBottom) return;
    lastChatHTML = html;

    const prevHeight = container.scrollHeight;
    const prevTop = container.scrollTop;
    const atBottom = prevHeight - prevTop - container.clientHeight < 80;
    const openAgentTurns = new Set(Array.from(container.querySelectorAll('details.agent-message[open]'),
      details => details.dataset.agentTurn));
    container.innerHTML = html;
    if (openAgentTurns.size) {
      for (const details of container.querySelectorAll('details.agent-message')) {
        details.open = openAgentTurns.has(details.dataset.agentTurn);
      }
    }

    if (chatForceScrollBottom) {
      // After sending a message, always reveal it at the bottom.
      container.scrollTop = container.scrollHeight;
      chatForceScrollBottom = false;
    } else if (prepend) {
      // Older turns were prepended — keep the viewport on the same content by
      // offsetting the scroll by the height that was added above.
      container.scrollTop = prevTop + (container.scrollHeight - prevHeight);
    } else if (atBottom) {
      container.scrollTop = container.scrollHeight;
    } else {
      // Preserve the user's reading position across polls (setting innerHTML
      // resets scrollTop to 0 otherwise).
      container.scrollTop = prevTop;
    }

    // On a full (non-prepend) render, make sure enough history is loaded to be
    // scrollable — otherwise a conversation whose recent window is mostly hidden
    // train-of-thought turns would show only the final answer with no way to
    // scroll up and lazy-load the rest.
    if (!prepend) ensureChatScrollable();
  }

  // --- Attachments ---

  function formatBytes(n) {
    if (n < 1024) return n + ' B';
    if (n < 1024 * 1024) return Math.round(n / 1024) + ' KB';
    return (n / (1024 * 1024)).toFixed(1) + ' MB';
  }

  // readFileAsBase64 resolves to the raw base64 (no data: prefix) of a File.
  function readFileAsBase64(file) {
    return new Promise((resolve, reject) => {
      const reader = new FileReader();
      reader.onload = () => {
        const res = reader.result || '';
        const comma = res.indexOf(',');
        resolve(comma >= 0 ? res.substring(comma + 1) : res);
      };
      reader.onerror = () => reject(reader.error || new Error('read failed'));
      reader.readAsDataURL(file);
    });
  }

  // addPendingFiles validates and stages a FileList/array of File objects for the
  // next send. Files over the size cap are rejected with an alert.
  async function addPendingFiles(files) {
    const list = Array.from(files || []);
    if (list.length === 0) return;
    const rejected = [];
    for (const f of list) {
      if (f.size > ATTACH_MAX_BYTES) {
        rejected.push(`${f.name} (${formatBytes(f.size)})`);
        continue;
      }
      try {
        const b64 = await readFileAsBase64(f);
        const isImg = (f.type || '').startsWith('image/');
        pendingAttachments.push({
          name: f.name || 'attachment',
          size: f.size,
          type: f.type || '',
          b64,
          url: isImg ? URL.createObjectURL(f) : '',
        });
      } catch (e) {
        rejected.push(`${f.name} (read error)`);
      }
    }

    renderAttachmentChips();
    if (rejected.length > 0) {
      alert('Some files were not attached (max 10MB each):\n' + rejected.join('\n'));
    }
  }

  function renderArtifactCard(content, sessionID, sentAt) {
    try {
      return `<div class="msg"><div class="msg-role">Artifact</div>${renderArtifactDetails(JSON.parse(content), sessionID, sentAt)}</div>`;
    } catch (error) {
      return '<div class="msg system-note">Artifact metadata could not be read.</div>';
    }
  }

  function renderArtifactDetails(artifact, sessionID, sentAt = artifact?.sent_at) {
    if (!artifact || typeof artifact.id !== 'string' || !/^[a-f0-9-]{36}$/.test(artifact.id) ||
        typeof artifact.name !== 'string' || typeof artifact.title !== 'string' ||
        !Number.isSafeInteger(artifact.size) || artifact.size < 0) {
      throw new Error('Artifact metadata could not be read.');
    }
    const base = artifactURL(artifact, sessionID);
    const view = canViewArtifact(artifact) ?
      `<a class="btn" href="${base}/view" target="_blank" rel="noopener noreferrer">View</a> ` : '';
    const date = sentAt ? `<br><span class="agent-message-time">Sent ${escapeHtml(new Date(sentAt).toLocaleString())}</span>` : '';
    return `<div class="msg-content"><strong>${escapeHtml(artifact.title)}</strong><br>${escapeHtml(artifact.name)}${date}<br>${view}<a class="btn" href="${base}/download" download>Download</a> <button class="btn-muted" data-delete-artifact="${artifact.id}"${artifact.project_id ? ` data-artifact-project="${escapeAttr(artifact.project_id)}"` : ''} type="button">Delete</button></div>`;
  }

  function artifactURL(artifact, sessionID) {
    const scope = artifact.project_id ? `project:${artifact.project_id}` : sessionID;
    return `/artifacts/${encodeURIComponent(scope)}/${encodeURIComponent(artifact.id)}`;
  }

  function canViewArtifact(artifact) {
    // Older transcript cards lack a view type for these extensions; Qew rechecks on open.
    return ['html', 'pdf', 'zip', 'markdown', 'text'].includes(artifact.view) ||
      (!artifact.view && /\.(md|markdown|txt|text|log)$/i.test(artifact.name));
  }

  async function listArtifacts(scope) {
    const resp = await apiCall('list', 'artifact', [scope]);
    if (resp.status !== 'ok' || !Array.isArray(resp.data)) throw new Error(resp.message || 'Invalid response');
    return resp.data;
  }

  async function viewLatestArtifact() {
    const sessionID = currentSession;
    if (!sessionID) return;
    // Reserve the tab during the key gesture, before the artifact lookup.
    const preview = window.open('about:blank', '_blank');
    if (!preview) {
      alert('Could not open artifact preview: allow pop-ups for Qew.');
      return;
    }
    preview.opener = null;
    try {
      const items = await listArtifacts(sessionID);
      if (currentSession !== sessionID || preview.closed) {
        preview.close();
        return;
      }
      let latest = null;
      let latestTime = '';
      for (const item of items) {
        if (item.project_id) continue;
        // UTC timestamps sort chronologically once the optional fraction can
        // compare against an empty suffix instead of the trailing Z.
        const time = (item.sent_at || '').replace(/Z$/, '');
        if (!latest || time > latestTime) {
          latest = item;
          latestTime = time;
        }
      }
      if (!latest) throw new Error('No artifacts published in this conversation.');
      if (!canViewArtifact(latest)) throw new Error('The latest artifact has no preview. Use Artifacts to download it.');
      preview.location.replace(`${window.location.origin}${artifactURL(latest, sessionID)}/view`);
    } catch (error) {
      preview.close();
      if (currentSession === sessionID) alert(`Could not view latest artifact: ${error.message}`);
    }
  }

  async function deleteArtifact(event, sessionID, projectID) {
    const button = event.target.closest('[data-delete-artifact]');
    if (!button || button.disabled || (!projectID && (!sessionID || currentSession !== sessionID))) return false;
    if (!confirm('Delete this published artifact? This cannot be undone.')) return false;
    button.disabled = true;
    try {
      const id = button.dataset.deleteArtifact;
      const project = projectID || button.dataset.artifactProject;
      const resp = await apiCall('delete', 'artifact', [project ? `project:${project}` : sessionID, id]);
      if (resp.status !== 'ok') throw new Error(resp.message || 'Delete failed');
      if (project) return true;
      if (currentSession === sessionID) {
        if (chatRefresh) await chatRefresh;
        if (currentSession !== sessionID) return false;
        await loadChat();
        return true;
      }
    } catch (error) {
      alert(`Could not delete artifact: ${error.message}`);
    } finally {
      button.disabled = false;
    }
    return false;
  }

  async function openArtifactsModal(projectID, projectName) {
    const sessionID = projectID ? null : currentSession;
    if (!sessionID && !projectID) return;
    const scope = projectID ? `project:${projectID}` : sessionID;
    renderWizardModal(`
      <div class="cmd-palette" tabindex="-1" role="dialog" aria-modal="true" aria-labelledby="chat-artifact-title">
        <h3 id="chat-artifact-title">${projectID ? `Artifacts · ${escapeHtml(projectName)}` : 'Artifacts'}</h3>
        <div id="chat-artifact-list" aria-live="polite"><div class="loading">Loading…</div></div>
        <div class="modal-actions"><button class="btn-muted" onclick="window._qewCloseWizard()">Close</button></div>
      </div>
    `);
    const list = document.getElementById('chat-artifact-list');
    list.parentElement.focus();
    const stillOpen = () => list.isConnected && (projectID || currentSession === sessionID);
    list.addEventListener('click', async event => {
      if (await deleteArtifact(event, sessionID, projectID) && stillOpen()) openArtifactsModal(projectID, projectName);
    });
    try {
      const items = await listArtifacts(scope);
      if (!stillOpen()) return;
      const render = items => items.map(item => `<div class="msg">${renderArtifactDetails(item, sessionID)}</div>`).join('');
      const shared = items.filter(item => item.project_id);
      const personal = items.filter(item => !item.project_id);
      list.innerHTML = render(personal) + (shared.length ?
        (projectID ? '' : '<h4>Project artifacts</h4>') + render(shared) : '') ||
        `<div class="empty-state">No artifacts published in this ${projectID ? 'project' : 'conversation'}.</div>`;
    } catch (error) {
      if (stillOpen()) {
        list.textContent = `Could not load artifacts: ${error.message}`;
      }
    }
  }

  function renderQuestionnaireHistory(content, role) {
    let card;
    try { card = JSON.parse(content); } catch { /* Show the unavailable card below. */ }
    const state = role === 'questionnaire_submitted' ? ' · Submitted'
      : role === 'questionnaire_discarded' ? ' · Discarded' : '';
    const questions = Array.isArray(card?.questions)
      ? card.questions.filter(q => typeof q?.prompt === 'string').map(q => `<li>${escapeHtml(q.prompt)}</li>`).join('')
      : '';
    return `<div class="msg"><div class="msg-role">Questionnaire${state}</div><details class="msg-content">
      <summary>${escapeHtml(card?.title || 'Unavailable')}</summary><ol>${questions}</ol>
    </details></div>`;
  }

  function questionnaireAnswers(form) {
    return Array.from(form.querySelectorAll('fieldset'), field => {
      const text = field.querySelector('textarea');
      const selection = field.querySelector('input:checked');
      text.hidden = !field.hasAttribute('data-text') && selection?.value !== 'other';
      if (text.hidden) return selection ? { choice: Number(selection.value) } : null;
      const value = text.value.trim();
      return value && new TextEncoder().encode(value).length <= 2000 ? { text: value } : null;
    });
  }

  function renderQuestionnaires(cards) {
    const panel = document.getElementById('chat-questionnaires');
    const pending = new Set(cards.map(card => String(card.id)));
    for (const element of Array.from(panel.children)) {
      if (!pending.has(element.dataset.questionnaireId)) element.remove();
    }
    const existing = new Set(Array.from(panel.children, element => element.dataset.questionnaireId));
    for (const card of cards) {
      if (!Number.isSafeInteger(card.id) || existing.has(String(card.id))) continue;
      const details = document.createElement('details');
      details.className = 'msg';
      details.dataset.questionnaireId = String(card.id);
      details.innerHTML = `<summary>Questionnaire: ${escapeHtml(card.title)}</summary>
        <form class="questionnaire-form">
          ${card.questions.map((q, index) => {
            const choices = q.type === 'yes_no' ? ['Yes', 'No'] : q.options || [];
            const isText = q.type === 'text';
            return `<fieldset${isText ? ' data-text' : ''}><legend>${escapeHtml(q.prompt)}</legend>
              ${isText ? '' : choices.map((choice, i) =>
                `<label><input type="radio" name="q${index}" value="${i}"> ${escapeHtml(choice)}</label>`).join('') +
                `<label><input type="radio" name="q${index}" value="other"> Other…</label>`}
              <textarea aria-label="${isText ? 'Answer' : 'Other answer'} for question ${index + 1}" rows="2" maxlength="2000"${isText ? '' : ' hidden'}></textarea>
            </fieldset>`;
          }).join('')}
          <div class="questionnaire-error" role="status"></div>
          <div><button type="submit" class="btn" disabled>Submit</button>
          <button type="button" class="btn-muted">Discard</button></div>
        </form>`;
      const form = details.querySelector('form');
      const submit = form.querySelector('button[type="submit"]');
      const discard = form.querySelector('button[type="button"]');
      const error = form.querySelector('.questionnaire-error');
      const session = currentSession;
      const generation = chatGeneration;
      let sending = false;
      form.addEventListener('keydown', event => event.stopPropagation());
      form.addEventListener('input', () => {
        submit.disabled = sending || questionnaireAnswers(form).some(answer => !answer);
      });
      async function resolve(action) {
        if (sending || session !== currentSession || generation !== chatGeneration) return;
        const answers = action === 'submit' ? questionnaireAnswers(form) : [];
        if (answers.some(answer => !answer)) return;
        sending = submit.disabled = discard.disabled = true;
        error.textContent = '';
        try {
          const response = await apiCall('resolve', 'questionnaire', [JSON.stringify({
            session_id: session, id: card.id, action, answers,
          })]);
          if (response.status !== 'ok') throw new Error(response.message || 'Could not resolve questionnaire');
          if (session === currentSession && generation === chatGeneration) {
            const restoreFocus = details.contains(document.activeElement);
            details.hidden = true;
            if (restoreFocus) document.getElementById('chat-input')?.focus();
          }
        } catch (e) {
          error.textContent = e.message;
          sending = discard.disabled = false;
          submit.disabled = questionnaireAnswers(form).some(answer => !answer);
        } finally {
          if (session === currentSession && generation === chatGeneration) loadChat();
        }
      }
      form.addEventListener('submit', event => { event.preventDefault(); resolve('submit'); });
      discard.addEventListener('click', () => resolve('discard'));
      panel.append(details);
    }
  }

  function removePendingAttachment(idx) {
    const a = pendingAttachments[idx];
    if (a && a.url) URL.revokeObjectURL(a.url);
    pendingAttachments.splice(idx, 1);
    renderAttachmentChips();
  }
  window._removeAttachment = removePendingAttachment;

  function clearPendingAttachments() {
    for (const a of pendingAttachments) {
      if (a.url) URL.revokeObjectURL(a.url);
    }
    pendingAttachments = [];
    renderAttachmentChips();
  }

  function renderAttachmentChips() {
    const el = document.getElementById('chat-attachments');
    if (!el) return;
    el.innerHTML = pendingAttachments.map((a, i) => {
      const thumb = a.url
        ? `<img src="${a.url}" alt="">`
        : `<span class="attach-icon">📄</span>`;
      return `<div class="attach-chip">${thumb}` +
        `<span class="attach-name" title="${escapeHtml(a.name)}">${escapeHtml(a.name)}</span>` +
        `<span class="attach-size">${formatBytes(a.size)}</span>` +
        `<button class="attach-remove" title="Remove" onclick="window._removeAttachment(${i})">✕</button></div>`;
    }).join('');
  }

  // uploadPendingAttachments saves each staged file to the session's moneypenny
  // and returns the list of resolved absolute paths. Throws on failure.
  async function uploadPendingAttachments(sessionId) {
    const paths = [];
    for (const a of pendingAttachments) {
      const resp = await apiCall('upload', 'attachment',
        ['--session-id', sessionId, '--name', a.name, '--content', a.b64]);
      if (resp.status !== 'ok' || !resp.data || !resp.data.path) {
        throw new Error(resp.message || ('failed to upload ' + a.name));
      }
      paths.push(resp.data.path);
    }
    return paths;
  }

  async function sendSessionPrompt(args) {
    const response = await apiCall('continue', 'session', args);
    if (response.status !== 'ok') throw new Error(response.message || 'Message was not accepted');
    return response;
  }

  async function sendMessage() {
    const input = document.getElementById('chat-input');
    const draft = input.value;
    let text = input.value.trim();
    const hasAttachments = pendingAttachments.length > 0;
    if ((!text && !hasAttachments) || !currentSession || !qewConnected) return;
    if (sendInFlight) return;
    const sessionID = currentSession;
    const generation = chatGeneration;

    // Idle-only gating for attachments (v1): the agent must not be busy.
    if (hasAttachments && currentSessionStatus === 'working') {
      alert('Cannot send attachments while the agent is working. Wait for it to finish.');
      return;
    }

    // Image/file-only sends still need a prompt for the agent.
    const promptText = text || 'Please review the attached file(s).';

    sendInFlight = true;
    setConnectionState(qewConnected);

    try {
      let attachmentPaths = [];
      if (hasAttachments) {
        attachmentPaths = await uploadPendingAttachments(sessionID);
      }
      const args = [sessionID, '--async', '--operation-id', newOperationID()];
      if (overrideModel) args.push('--model', overrideModel);
      if (overrideEffort) args.push('--effort', overrideEffort);
      if (overrideContext) args.push('--context', overrideContext);
      for (const p of attachmentPaths) args.push('--attachment', p);
      args.push(promptText);
      await sendSessionPrompt(args);
      if (currentSession !== sessionID || chatGeneration !== generation) return;
      if (input.value === draft) {
        input.value = '';
        input.style.height = 'auto';
        delete chatInputCache[sessionID];
      }
      clearPendingAttachments();
      chatForceScrollBottom = true; // reveal the new message even if scrolled up
      lastChatHTML = ''; // force re-render
      await refreshQueuedChat(sessionID, generation);
    } catch (e) {
      alert('Send error: ' + e.message);
    } finally {
      sendInFlight = false;
      setConnectionState(qewConnected);
    }
  }

  async function refreshQueuedChat(sessionID, generation) {
    // An in-flight snapshot may predate the change.
    if (chatRefresh) await chatRefresh;
    if (currentSession === sessionID && chatGeneration === generation) await loadChat();
  }

  function manageQueuedMessage(button) {
    const editing = button.dataset.editQueued !== undefined;
    const item = queuedMessages.items.find(qm => qm.id === (editing ? button.dataset.editQueued : button.dataset.cancelQueued));
    if (!item || (editing && item.truncated) || !qewConnected) return;
    const sessionID = currentSession;
    const generation = chatGeneration;
    const current = () => currentSession === sessionID && chatGeneration === generation;
    const closeEditor = () => {
      closeWizard();
      if (current()) document.getElementById('chat-input').focus();
    };
    const change = async (control, prompt) => {
      if (!current() || !qewConnected || control.disabled) return;
      control.disabled = true;
      try {
        const args = [sessionID, item.id];
        if (editing) args.push(prompt);
        const resp = await apiCall(editing ? 'edit' : 'cancel', 'queued-message', args);
        if (resp.status !== 'ok') throw new Error(resp.message || 'Request rejected');
        if (editing && control.isConnected && current()) {
          closeEditor();
        }
      } catch (error) {
        if (current()) alert(`Could not ${editing ? 'edit' : 'cancel'} queued message: ${error.message}`);
      } finally {
        control.disabled = false;
        await refreshQueuedChat(sessionID, generation);
      }
    };
    if (!editing) {
      if (confirm('Cancel this queued message?')) return change(button);
      return;
    }
    renderWizardModal(`
      <h3>Edit queued message</h3>
      <label for="queued-message-text">Message</label>
      <textarea id="queued-message-text" rows="6"></textarea>
      <div class="modal-actions">
        <button type="button" class="btn-muted" id="queued-message-close">Close</button>
        <button type="button" class="btn" id="queued-message-save">Save</button>
      </div>`);
    const input = document.getElementById('queued-message-text');
    input.value = item.prompt;
    document.getElementById('queued-message-close').addEventListener('click', closeEditor);
    const save = document.getElementById('queued-message-save');
    save.addEventListener('click', () => {
      if (!input.value.trim()) {
        alert('A message is required.');
        return;
      }
      return change(save, input.value);
    });
  }

  // --- Deploy Agent Wizard ---

  let wizardState = { step: 1, moneypennies: [], selectedMP: '', currentPath: '', projects: [], copy: false, source: null, sourceId: '', thresholdDefaultDerived: true };

  function wizardTitle() { return wizardState.copy ? 'Duplicate Agent' : wizardState.parentId ? 'New Subagent' : 'New Agent'; }

  function sharedMemorySpec(stores) {
    return (Array.isArray(stores) ? stores : []).map(s => s.id + (s.publish ? '' : ':read')).join(',');
  }

  async function populatePonsonbySelector(prefix, selected, useDefaults) {
    const container = document.getElementById(prefix + '-ponsonbies');
    delete container.dataset.ready;
    try {
      const resp = await apiCall('list', 'ponsonby', []);
      if (resp.status !== 'ok' || !Array.isArray(resp.data?.rows)) throw new Error(resp.message || 'Invalid Ponsonby list');
      if (document.getElementById(prefix + '-ponsonbies') !== container) return;
      const stores = resp.data.rows.map(r => ({ id: r[0], name: r[1], purpose: r[2], default: r[4] === 'yes' }));
      const assigned = new Map((selected || []).map(p => [p.id, p.publish ? 'publish' : 'read']));
      for (const p of selected || []) {
        if (!stores.some(s => s.id === p.id)) stores.push({ id: p.id, name: p.name || p.id, purpose: 'Currently assigned; unavailable in registry' });
      }
      container.innerHTML = stores.length ? stores.map(p => {
        const mode = useDefaults ? (p.default ? 'publish' : 'off') : (assigned.get(p.id) || 'off');
        return `<label for="${prefix}-ponsonby-${escapeAttr(p.id)}">${escapeHtml(p.name)}</label>
          <select id="${prefix}-ponsonby-${escapeAttr(p.id)}" data-ponsonby="${escapeAttr(p.id)}" title="${escapeAttr(p.purpose)}">
            <option value="off"${mode === 'off' ? ' selected' : ''}>Not attached</option>
            <option value="read"${mode === 'read' ? ' selected' : ''}>Read only</option>
            <option value="publish"${mode === 'publish' ? ' selected' : ''}>Read and publish conversation</option>
          </select>`;
      }).join('') : '<p>No Ponsonbies available. Create one from the Ponsonbies screen.</p>';
      container.dataset.ready = 'true';
    } catch (e) {
      if (document.getElementById(prefix + '-ponsonbies') !== container) return;
      container.innerHTML = `<p role="alert">Could not load Ponsonbies: ${escapeHtml(e.message)}</p><button type="button" class="btn-muted">Retry</button>`;
      container.querySelector('button').addEventListener('click', () => populatePonsonbySelector(prefix, selected, useDefaults));
    }
  }

  function selectedPonsonbies(prefix) {
    const container = document.getElementById(prefix + '-ponsonbies');
    if (container.dataset.ready !== 'true') throw new Error('Wait for available Ponsonbies to load, or retry discovery.');
    return Array.from(container.querySelectorAll('select[data-ponsonby]'))
      .filter(s => s.value !== 'off')
      .map(s => s.dataset.ponsonby + (s.value === 'read' ? ':read' : '')).join(',');
  }

  async function openCreateWizard() {
    wizardState = { step: 1, moneypennies: [], selectedMP: '', currentPath: '', projects: projectsCache, copy: false, source: null, sourceId: '', thresholdDefaultDerived: true };
    if (traitsCache.length === 0) await loadTraitsCache();
    showWizardStep1();
  }

  // openDuplicateWizard reuses the 3-step create wizard in "copy" mode. It loads
  // the source session's details (via `show session`) to prefill the form and
  // pre-select the source's moneypenny/path, then submits via `copy session`
  // (which inherits any field the user leaves untouched).
  async function openDuplicateWizard(sessionId) {
    const srcId = sessionId || currentSession;
    if (!srcId) return;
    if (traitsCache.length === 0) await loadTraitsCache();
    renderWizardModal(`<h3>Duplicate Agent</h3><div class="loading">Loading...</div>`);
    let s;
    try {
      const resp = await apiCall('show', 'session', [srcId]);
      if (resp.status === 'error') {
        renderWizardModal(`<h3>Duplicate Agent</h3><div class="empty-state">Error: ${escapeHtml(resp.message)}</div>
          <div class="modal-actions"><button class="btn-muted" onclick="window._qewCloseWizard()">Close</button></div>`);
        return;
      }
      s = resp.data || {};
    } catch (e) {
      renderWizardModal(`<h3>Duplicate Agent</h3><div class="empty-state">Error: ${escapeHtml(e.message)}</div>
        <div class="modal-actions"><button class="btn-muted" onclick="window._qewCloseWizard()">Close</button></div>`);
      return;
    }
    wizardState = {
      step: 1, moneypennies: [], selectedMP: s.moneypenny || '',
      currentPath: s.path || '~', projects: projectsCache,
      copy: true, source: s, sourceId: srcId,
      thresholdDefaultDerived: !s.compaction_threshold_tokens ||
        s.compaction_threshold_tokens === defaultCompactionThreshold(s.context_tier || ''),
    };
    showWizardStep1();
  }

  function closeWizard() {
    cmdPaletteOpen = false;
    const overlay = document.querySelector('.modal-overlay');
    if (overlay) overlay.remove();
  }

  // --- In-conversation command palette ---

  // openCmdPalette shows a small keyboard-driven action menu for the open chat
  // session. Keys (handled by the global keydown listener) run the actions;
  // Escape closes it and returns focus to the chat input.
  function openCmdPalette() {
    if (!currentSession) return;
    chatNavMode = false;
    // Close the Actions dropdown if it happens to be open.
    const menu = document.getElementById('chat-menu');
    if (menu) menu.classList.remove('open');
    // Numbered subagent shortcuts (1-9), mirroring the hem TUI command mode.
    let subSection = '';
    if (lastSubagents && lastSubagents.length > 0) {
      let subItems = '';
      for (let i = 0; i < lastSubagents.length && i < 9; i++) {
        const sub = lastSubagents[i];
        const name = sub.name || (sub.sessionId ? sub.sessionId.substring(0, 12) + '...' : '?');
        subItems += `<button class="cmd-item" data-sub-idx="${i}"><kbd>${i + 1}</kbd> 🕴️ ${escapeHtml(name)} [${escapeHtml(sub.status || '')}]</button>`;
      }
      subSection = `<div class="cmd-subhead" style="color:var(--muted);font-size:0.8em;margin:4px 2px 2px">Subagents</div><div class="cmd-list">${subItems}</div>`;
    }
    renderWizardModal(`
      <div class="cmd-palette" tabindex="-1" role="dialog" aria-modal="true" aria-label="Session commands">
        <h3>Session Commands</h3>
        <div class="cmd-list">
          <button class="cmd-item" data-cmd="complete"><kbd>c</kbd> Complete session</button>
          <button class="cmd-item" data-cmd="markready"><kbd>u</kbd> Mark as ready</button>
          <button class="cmd-item" data-cmd="resolveattention"><kbd>r</kbd> Resolve attention</button>
          <button class="cmd-item" data-cmd="edit"><kbd>e</kbd> Edit session</button>
          <button class="cmd-item" data-cmd="duplicate"><kbd>y</kbd> Duplicate session</button>
          <button class="cmd-item" data-cmd="artifacts"><kbd>a</kbd> Artifacts</button>
          <button class="cmd-item" data-cmd="latestartifact"><kbd>A</kbd> View latest artifact</button>
          <button class="cmd-item" data-cmd="allsubagents"><kbd>l</kbd> All subagents</button>
          <button class="cmd-item" data-cmd="project"><kbd>p</kbd> Move to project</button>
          <button class="cmd-item" data-cmd="diff"><kbd>g</kbd> Git diff</button>
          <button class="cmd-item" data-cmd="model"><kbd>o</kbd> Model override</button>
          <button class="cmd-item" data-cmd="effort"><kbd>f</kbd> Effort override</button>
          <button class="cmd-item" data-cmd="context"><kbd>w</kbd> Context override</button>
          <button class="cmd-item" data-cmd="memory"><kbd>m</kbd> Memory</button>
          <button class="cmd-item" data-cmd="channels"><kbd>n</kbd> Channels</button>
          <button class="cmd-item" data-cmd="schedules"><kbd>h</kbd> Scheduled tasks</button>
          <button class="cmd-item" data-cmd="compact"><kbd>K</kbd> Compact session</button>
          <button class="cmd-item" data-cmd="distill"><kbd>D</kbd> Distill to memory</button>
          <button class="cmd-item" data-cmd="thoughts"><kbd>t</kbd> Toggle train of thought</button>
          <button class="cmd-item" data-cmd="stop"><kbd>s</kbd> Stop session</button>
          <button class="cmd-item" data-cmd="delete" style="color:var(--danger)"><kbd>d</kbd> Delete session</button>
          <button class="cmd-item" data-cmd="back"><kbd>q</kbd> Back to session list</button>
        </div>
        ${subSection}
        <div class="modal-actions"><span style="color:var(--muted);font-size:0.85em;margin-right:auto"><kbd>j</kbd>/<kbd>k</kbd> scroll transcript</span><button class="btn-muted" onclick="window._qewCloseCmdPalette()">Close (Esc)</button></div>
      </div>
    `);
    cmdPaletteOpen = true;
    const pal = document.querySelector('.cmd-palette');
    if (pal) {
      pal.addEventListener('click', (e) => {
        const subBtn = e.target.closest('[data-sub-idx]');
        if (subBtn) {
          const idx = parseInt(subBtn.dataset.subIdx, 10);
          const sub = lastSubagents[idx];
          if (sub) {
            const name = sub.name || (sub.sessionId ? sub.sessionId.substring(0, 12) : sub.sessionId);
            cmdPaletteOpen = false;
            closeWizard();
            window._openSubagent(sub.sessionId, name);
          }
          return;
        }
        const btn = e.target.closest('.cmd-item');
        if (btn && btn.dataset.cmd) runCmd(btn.dataset.cmd);
      });
      pal.focus();
    }
  }

  function closeCmdPalette(focusInput) {
    cmdPaletteOpen = false;
    closeWizard();
    if (focusInput) {
      const inp = document.getElementById('chat-input');
      if (inp) inp.focus();
    }
  }
  window._qewCloseCmdPalette = function() { closeCmdPalette(true); };

  // runCmd executes a command-palette action. It always tears down the palette
  // first (resetting cmdPaletteOpen) so the keydown handler won't keep routing
  // single keys to the palette while the follow-up modal/flow is showing.
  function runCmd(cmd) {
    cmdPaletteOpen = false;
    closeWizard();
    switch (cmd) {
      case 'complete': completeSession(); break;
      case 'markready': markReady(); break;
      case 'resolveattention': resolveAttention(); break;
      case 'edit':     showEditSessionModal(); break;
      case 'duplicate': openDuplicateWizard(); break;
      case 'artifacts': openArtifactsModal(); break;
      case 'latestartifact': viewLatestArtifact(); break;
      case 'allsubagents': showAllSubagents(); break;
      case 'project':  showMoveToProjectModal(); break;
      case 'diff':     showDiff(); break;
      case 'thoughts': toggleThoughts(); break;
      case 'model':    showOverridePicker('model'); break;
      case 'effort':   showOverridePicker('effort'); break;
      case 'context':  showOverridePicker('context'); break;
      case 'memory':   openMemoryModal(); break;
      case 'channels': openChannelsModal(); break;
      case 'schedules': openSchedulesModal(); break;
      case 'compact':  compactSession(); break;
      case 'distill':  distillSession(); break;
      case 'stop':     stopSession(); break;
      case 'delete':   deleteSession(); break;
      case 'back':     closeChat(); break;
    }
  }

  function subagentsFromResponse(response) {
    if (!response || response.status !== 'ok' || !response.data || !Array.isArray(response.data.rows)) {
      throw new Error((response && response.message) || 'Unable to load subagents');
    }
    return response.data.rows.map(row => ({
      sessionId: row[0], name: row[1], status: row[2], yolo: row[3] === 'true',
    }));
  }

  function refreshAllSubagents() {
    if (!currentSession) return Promise.resolve();
    if (!allSubagentsRefresh) {
      const sessionID = currentSession;
      const generation = chatGeneration;
      allSubagentsRefresh = apiCall('list', 'subsession', [sessionID])
        .then(response => {
          const subagents = subagentsFromResponse(response);
          if (currentSession !== sessionID || chatGeneration !== generation) return;
          allSubagents = subagents;
          lastSubagents = subagents.filter(sub => !String(sub.status || '').toLowerCase().includes('completed'));
          renderAllSubagents(false, false);
        })
        .catch(error => {
          if (currentSession !== sessionID || chatGeneration !== generation) return;
          renderAllSubagents(error.message || 'Unable to load subagents', false);
        })
        .finally(() => {
          allSubagentsRefresh = null;
        });
    }
    return allSubagentsRefresh;
  }

  function renderAllSubagents(error, open) {
    if (!open && !document.querySelector('.cmd-palette[aria-label="All subagents"]')) return;
    allSubagentsCursor = 0;
    const items = error
      ? `<div class="empty-state">Unable to load subagents: ${escapeHtml(error)}</div>`
      : allSubagents.length
      ? allSubagents.map((sub, i) => {
          const name = sub.name || (sub.sessionId ? sub.sessionId.substring(0, 12) + '...' : '?');
          return `<button class="cmd-item all-subagent-item${i === allSubagentsCursor ? ' selected' : ''}" data-all-sub-idx="${i}">🕴️ ${escapeHtml(name)} <span style="color:var(--muted)">[${escapeHtml(sub.status || 'unknown')}]</span></button>`;
        }).join('')
      : '<div class="empty-state">Loading subagents...</div>';
    const actions = error
      ? '<button class="btn-muted" onclick="window._qewRefreshAllSubagents()">Retry</button>'
      : '';
    renderWizardModal(`
      <div class="cmd-palette" tabindex="-1" role="dialog" aria-modal="true" aria-label="All subagents">
        <h3>All subagents</h3>
        <div class="cmd-list">${items}</div>
        <div class="modal-actions">${actions}<button class="btn" data-new-subagent>New subagent (A)</button><button class="btn-muted" onclick="window._qewCloseAllSubagents()">Close (Esc)</button></div>
      </div>
    `);
    const palette = document.querySelector('.cmd-palette');
    if (palette) {
      palette.addEventListener('click', (e) => {
        if (e.target.closest('[data-new-subagent]')) {
          createNewSubagent();
          return;
        }
        const button = e.target.closest('[data-all-sub-idx]');
        if (!button) return;
        openAllSubagent(parseInt(button.dataset.allSubIdx, 10));
      });
      palette.focus();
    }
  }
  function showAllSubagents() {
    renderAllSubagents(false, true);
    refreshAllSubagents();
  }
  window._qewCloseAllSubagents = function() { closeWizard(); };
  window._qewRefreshAllSubagents = function() {
    allSubagentsRefresh = null;
    renderAllSubagents(false, false);
    refreshAllSubagents();
  };

  function showDashboardShortcuts() {
    renderWizardModal(`
      <div class="cmd-palette" tabindex="-1" role="dialog" aria-modal="true" aria-label="Session list shortcuts">
        <h3>Session list shortcuts</h3>
        <div class="cmd-list">
          <div class="cmd-item"><kbd>j</kbd>/<kbd>k</kbd> or <kbd>↓</kbd>/<kbd>↑</kbd> Select session</div>
          <div class="cmd-item"><kbd>Enter</kbd> Open selected session</div>
          <div class="cmd-item"><kbd>h</kbd>/<kbd>l</kbd> or <kbd>←</kbd>/<kbd>→</kbd> Collapse/expand workstream</div>
          <div class="cmd-item"><kbd>/</kbd> Filter projects (j/k, Space)</div>
          <div class="cmd-item"><kbd>q</kbd> Clear project filters</div>
          <div class="cmd-item"><kbd>o</kbd> Quick switcher</div>
          <div class="cmd-item"><kbd>n</kbd> New agent</div>
          <div class="cmd-item"><kbd>m</kbd> Moneypennies</div>
          <div class="cmd-item"><kbd>P</kbd> Ponsonbies</div>
          <div class="cmd-item"><kbd>p</kbd> Projects</div>
          <div class="cmd-item"><kbd>t</kbd> Traits</div>
          <div class="cmd-item"><kbd>b</kbd> Toggle completion sound</div>
          <div class="cmd-item"><kbd>c</kbd> Complete selected session</div>
          <div class="cmd-item"><kbd>u</kbd> Mark selected session ready</div>
          <div class="cmd-item"><kbd>e</kbd> Edit selected session</div>
          <div class="cmd-item"><kbd>y</kbd> Duplicate selected session</div>
          <div class="cmd-item"><kbd>d</kbd> Delete selected session</div>
        </div>
        <div class="modal-actions"><button class="btn-muted" onclick="window._qewCloseDashboardShortcuts()">Close (Esc)</button></div>
      </div>
    `);
    const palette = document.querySelector('.cmd-palette');
    if (palette) palette.focus();
  }
  function focusDashboard() {
    const list = document.getElementById('dash-content');
    list.tabIndex = -1;
    list.focus({ preventScroll: true });
  }
  window._qewCloseDashboardShortcuts = function() {
    closeWizard();
    focusDashboard();
  };

  function openAllSubagent(index) {
    const sub = allSubagents[index];
    if (!sub) return;
    const name = sub.name || (sub.sessionId ? sub.sessionId.substring(0, 12) : sub.sessionId);
    closeWizard();
    window._openSubagent(sub.sessionId, name);
  }

  function handleAllSubagentsKey(e) {
    const palette = document.querySelector('.cmd-palette[aria-label="All subagents"]');
    if (!palette || e.ctrlKey || e.metaKey || e.altKey) return false;
    if (e.key === 'a' && !e.repeat) {
      e.preventDefault();
      createNewSubagent();
      return true;
    }
    if (!allSubagents.length || (e.key === 'Enter' && e.target.closest('[data-new-subagent]'))) return false;
    if (e.key === 'ArrowDown' || e.key === 'j') {
      e.preventDefault();
      allSubagentsCursor = Math.min(allSubagentsCursor + 1, allSubagents.length - 1);
    } else if (e.key === 'ArrowUp' || e.key === 'k') {
      e.preventDefault();
      allSubagentsCursor = Math.max(allSubagentsCursor - 1, 0);
    } else if (e.key === 'Enter') {
      e.preventDefault();
      openAllSubagent(allSubagentsCursor);
      return true;
    } else {
      return false;
    }
    const selected = palette.querySelector(`[data-all-sub-idx="${allSubagentsCursor}"]`);
    if (selected) {
      palette.querySelectorAll('.all-subagent-item.selected').forEach(item => item.classList.remove('selected'));
      selected.classList.add('selected');
      selected.scrollIntoView({ block: 'nearest' });
    }
    return true;
  }

  async function showWizardStep1() {
    // Load moneypennies.
    try {
      const resp = await apiCall('list', 'moneypenny', []);
      if (resp.status === 'ok' && resp.data && resp.data.rows) {
        wizardState.moneypennies = resp.data.rows.map(r => ({
          name: r[0], type: r[1], address: r[2], isDefault: r[3] === '*',
        }));
      }
    } catch (e) { /* ignore */ }

    if (wizardState.moneypennies.length === 0) {
      alert('No moneypennies registered. Add one first via the TUI or CLI.');
      return;
    }

    // Prefer the source/parent host when creating a related session.
    if ((wizardState.copy || wizardState.parentId) && wizardState.selectedMP &&
        wizardState.moneypennies.find(m => m.name === wizardState.selectedMP)) {
      // keep source/parent moneypenny
    } else {
      const def = wizardState.moneypennies.find(m => m.isDefault);
      if (def) wizardState.selectedMP = def.name;
      else wizardState.selectedMP = wizardState.moneypennies[0].name;
    }

    // If only one moneypenny, skip to step 2.
    if (wizardState.moneypennies.length === 1) {
      showWizardStep2();
      return;
    }

    renderWizardModal(`
      <h3>${wizardTitle()}</h3>
      <div class="step-label">Step 1 of 3 — Select Moneypenny</div>
      ${wizardState.moneypennies.map(m => `
        <div class="dir-entry${m.name === wizardState.selectedMP ? ' selected' : ''}" data-mp="${escapeAttr(m.name)}">
          📡 ${escapeHtml(m.name)} <span style="color:var(--muted);font-size:0.85em">(${escapeHtml(m.type)})</span>
          ${m.isDefault ? '<span style="color:var(--primary);font-size:0.8em;margin-left:4px">default</span>' : ''}
        </div>
      `).join('')}
      <div class="modal-actions">
        <button class="btn-muted" onclick="window._qewCloseWizard()">Cancel</button>
        <button class="btn" onclick="window._qewWizardStep2()">Next</button>
      </div>
    `);

    document.querySelectorAll('.modal .dir-entry').forEach(el => {
      el.addEventListener('click', () => {
        document.querySelectorAll('.modal .dir-entry').forEach(e => e.classList.remove('selected'));
        el.classList.add('selected');
        wizardState.selectedMP = el.dataset.mp;
      });
    });
  }

  async function showWizardStep2() {
    if (!wizardState.currentPath) wizardState.currentPath = '~';
    await renderPathBrowser();
  }

  function wizardWorktreeDestination() {
    const repo = wizardState.currentPath.replaceAll('\\', '/').replace(/\/+$/, '');
    return repo.substring(0, repo.lastIndexOf('/') + 1) + (wizardState.worktreeFolder || '…');
  }

  async function renderPathBrowser() {
    const mode = wizardState.workspaceMode || 'folder';
    renderWizardModal(`
      <h3>${wizardTitle()}</h3>
      <div class="step-label">Step 2 of 3 — Select Path</div>
      <label for="wizard-workspace-mode">Workspace</label>
        <select id="wizard-workspace-mode">
          <option value="folder"${mode === 'folder' ? ' selected' : ''}>Existing folder</option>
          <option value="scratch"${mode === 'scratch' ? ' selected' : ''}>No folder</option>
          <option value="worktree"${mode === 'worktree' ? ' selected' : ''}>New Git worktree</option>
        </select>
      ${mode === 'scratch' ? '<p>Moneypenny will create a private scratch folder and remove it when you delete this session.</p>' : `
        <div class="dir-current">📂 ${escapeHtml(wizardState.currentPath)}</div>
        <div class="dir-browser" id="wizard-dirs"><div class="loading">Loading...</div></div>`}
      ${mode === 'worktree' ? `
        <p>Select the root of a Git checkout. The new worktree starts from its HEAD.</p>
        <label for="wizard-worktree-folder">Sibling folder name</label>
        <input id="wizard-worktree-folder" value="${escapeAttr(wizardState.worktreeFolder || '')}">
        <label for="wizard-worktree-branch">New branch</label>
        <input id="wizard-worktree-branch" value="${escapeAttr(wizardState.worktreeBranch || '')}">
        <p id="wizard-worktree-destination" aria-live="polite"></p>` : ''}
      <div class="modal-actions">
        <button class="btn-muted" onclick="window._qewWizardBack()">Back</button>
        <button class="btn" id="wizard-confirm-path" onclick="window._qewWizardStep3()"${mode === 'worktree' ? ' disabled' : ''}>${mode === 'folder' ? 'Use this path' : 'Continue'}</button>
      </div>
    `);
    const modeSelector = document.getElementById('wizard-workspace-mode');
    modeSelector?.addEventListener('change', () => {
      wizardState.workspaceMode = modeSelector.value;
      renderPathBrowser();
    });
    if (mode === 'scratch') return;

    const browser = document.getElementById('wizard-dirs');
    const preview = document.getElementById('wizard-worktree-destination');
    const updatePreview = () => {
      if (preview) preview.textContent = 'Destination: ' + wizardWorktreeDestination();
    };
    for (const [id, key] of [['wizard-worktree-folder', 'worktreeFolder'], ['wizard-worktree-branch', 'worktreeBranch']]) {
      const input = document.getElementById(id);
      input?.addEventListener('input', () => {
        wizardState[key] = input.value.trim();
        updatePreview();
      });
    }
    updatePreview();
    try {
      const resp = await apiCall('list-directory', '', ['-m', wizardState.selectedMP, '--path', wizardState.currentPath]);
      if (!browser.isConnected) return;
      if (resp.status === 'ok' && resp.data) {
        wizardState.triedHome = false;
        wizardState.currentPath = resp.data.path || wizardState.currentPath;
        document.querySelector('.dir-current').textContent = '📂 ' + wizardState.currentPath;
        updatePreview();
        document.getElementById('wizard-confirm-path').disabled = false;
        const entries = (resp.data.entries || []).filter(e => e.is_dir);
        let html = '';
        html += `<div class="dir-entry" data-path="..">📁 ..</div>`;
        for (const entry of entries) {
          html += `<div class="dir-entry" data-path="${escapeAttr(entry.name)}">📁 ${escapeHtml(entry.name)}</div>`;
        }
        if (mode !== 'worktree') html += `<div class="dir-entry dir-add" id="wizard-add-folder">➕ Add folder</div>`;
        browser.innerHTML = html;
        document.querySelectorAll('#wizard-dirs .dir-entry').forEach(el => {
          if (el.id === 'wizard-add-folder') {
            el.addEventListener('click', async () => {
              const name = (prompt('New folder name:') || '').trim();
              if (!name) return;
              try {
                const cr = await apiCall('create-directory', '', ['-m', wizardState.selectedMP, '--path', wizardState.currentPath, '--name', name]);
                if (cr.status === 'ok' && cr.data && cr.data.path) {
                  wizardState.currentPath = cr.data.path;
                  renderPathBrowser();
                } else {
                  alert(cr.message ? cr.message : 'Could not create folder');
                }
              } catch (e) {
                alert('Error: ' + e.message);
              }
            });
            return;
          }
          el.addEventListener('click', () => {
            const name = el.dataset.path;
            if (name === '..') {
              const parts = wizardState.currentPath.replaceAll('\\', '/').split('/');
              if (!parts.at(-1)) parts.pop();
              parts.pop();
              const parent = parts.join('/');
              if (parent) wizardState.currentPath = /^[A-Za-z]:$/.test(parent) ? parent + '/' : parent;
              else if (!/^[A-Za-z]:[\\/]$/.test(wizardState.currentPath)) wizardState.currentPath = '/';
            } else {
              wizardState.currentPath = wizardState.currentPath.replace(/[\\/]$/, '') + '/' + name;
            }
            renderPathBrowser();
          });
        });
      } else {
        // The prefilled path (e.g. inherited from a duplicated session) may no
        // longer exist on the target moneypenny. Fall back once to its home.
        if (!wizardState.triedHome && wizardState.currentPath !== '~') {
          wizardState.triedHome = true;
          wizardState.currentPath = '~';
          await renderPathBrowser();
          return;
        }
        const errMsg = resp.message ? escapeHtml(resp.message) : 'Could not list directory';
        browser.innerHTML = `<div class="empty-state">${errMsg}</div>`;
      }
    } catch (e) {
      if (browser.isConnected) browser.innerHTML = `<div class="empty-state">Error: ${escapeHtml(e.message)}</div>`;
    }
  }

  function showWizardStep3() {
    const workspaceLabel = wizardState.workspaceMode === 'scratch' ? 'No folder (private scratch)' :
      wizardState.workspaceMode === 'worktree' ? `${wizardWorktreeDestination()} (${wizardState.worktreeBranch})` :
        wizardState.currentPath;
    const copy = wizardState.copy;
    const src = copy ? (wizardState.source || {}) : {};
    const srcProject = copy ? (src.project || '') : (wizardState.parentProject || '');
    let projectOpts = wizardState.projects.filter(p => p.status !== 'done')
      .map(p => `<option value="${escapeAttr(p.name)}"${p.name === srcProject ? ' selected' : ''}>${escapeHtml(p.name)}</option>`).join('');
    // Ensure the source's project is selectable even if it's done/archived.
    if (srcProject && !wizardState.projects.some(p => p.name === srcProject && p.status !== 'done')) {
      projectOpts += `<option value="${escapeAttr(srcProject)}" selected>${escapeHtml(srcProject)}</option>`;
    }

    const srcAgent = copy ? (src.agent || 'copilot') : '';
    const agents = copy ? ['copilot', 'claude', 'opencode'] : ['', 'copilot', 'claude', 'opencode'];
    if (!agents.includes(srcAgent)) agents.push(srcAgent);
    const agentOpts = agents.map(a => `<option value="${escapeAttr(a)}"${a === srcAgent ? ' selected' : ''}>${escapeHtml(a || 'Auto (use defaults)')}</option>`).join('');

    const defName = copy ? ('Copy of ' + (src.name || '')) : '';
    const sourceCompactionMode = (copy && src.compaction_mode) || 'agent';
    const sourceCompactionThreshold = copy
      ? effectiveCompactionThreshold(src.compaction_threshold_tokens, src.context_tier || '')
      : COMPACTION_THRESHOLD_DEFAULT;
    const promptLabel = copy ? 'Prompt (optional)' : 'Prompt *';
    const promptPlaceholder = copy ? 'Leave blank to acknowledge summary' : 'What should the agent do?';
    const submitLabel = copy ? 'Duplicate Agent' : wizardState.parentId ? 'Deploy Subagent' : 'Deploy Agent';
    // Seed the model dropdown with the source model so syncWizardAgentDeps
    // preserves it (it only keeps the prior selection if still valid for the
    // chosen agent).
    const modelSeed = copy && src.model
      ? `<option value="${escapeAttr(src.model)}" selected>${escapeHtml(src.model)}</option>`
      : '<option value="">(default)</option>';

    renderWizardModal(`
      <h3>${wizardTitle()}</h3>
      <div class="step-label">Step 3 of 3 — Session Details</div>
      <div style="font-size:0.85em;color:var(--muted);margin-bottom:8px">
        📡 ${escapeHtml(wizardState.selectedMP)} &nbsp; 📂 ${escapeHtml(workspaceLabel)}
      </div>
      <label for="wiz-prompt">${promptLabel}</label>
      <textarea id="wiz-prompt" rows="3" placeholder="${escapeAttr(promptPlaceholder)}"></textarea>
      ${copy ? `<label><input type="checkbox" id="wiz-copy-history" style="width:auto"> Copy conversation history</label>
        <div class="step-label">Copies chat turns to the selected Moneypenny.</div>
        <label><input type="checkbox" id="wiz-copy-artifacts" style="width:auto"> Copy artifacts</label>
        <div class="step-label">Copies published session artifacts, not shared project artifacts or workspace files.</div>` : ''}
      <label for="wiz-name">Name (optional)</label>
      <input id="wiz-name" type="text" placeholder="Auto-generated from prompt" value="${escapeAttr(defName)}">
      <label for="wiz-nick">Nick (optional)</label>
      <input id="wiz-nick" type="text" placeholder="short alias">
      <label for="wiz-project">Project</label>
      <select id="wiz-project"><option value="">${wizardState.parentId ? '(inherit parent)' : '(none)'}</option>${projectOpts}</select>
      <label for="wiz-agent">Agent</label>
      <select id="wiz-agent">${agentOpts}</select>
      <label for="wiz-model">Model</label>
      <select id="wiz-model">${modelSeed}</select>
      <label for="wiz-effort">Effort</label>
      <select id="wiz-effort">${effortOptionsHtml(srcAgent, copy ? (src.effort || '') : '')}</select>
      <label for="wiz-context" id="wiz-context-label">Context</label>
      <select id="wiz-context">${contextTierOptionsHtml(srcAgent, copy ? (src.context_tier || '') : '')}</select>
      <label for="wiz-sysprompt">System Prompt (optional)</label>
      <textarea id="wiz-sysprompt" rows="2" placeholder="">${copy ? escapeHtml(src.system_prompt || '') : ''}</textarea>
      <label for="wiz-env">Environment (NAME=VALUE per line)</label>
      <textarea id="wiz-env" rows="3" placeholder="PLAYWRIGHT_MCP_EXTENSION_TOKEN=value">${copy ? escapeHtml(Object.entries(src.environment || {}).filter(([name]) => !name.startsWith('JAMES_HEM_')).sort(([a], [b]) => a.localeCompare(b)).map(([name, value]) => name + '=' + value).join('\n')) : ''}</textarea>
      <div class="toggle-row">
        <input type="checkbox" id="wiz-yolo"${copy && src.yolo ? ' checked' : ''}>
        <label for="wiz-yolo" style="margin:0;color:var(--text)">License to Kill (skip permission prompts)</label>
      </div>
      ${gadgetCapabilities.render('wiz', copy ? src.gadget_capabilities : undefined)}
      <label for="wiz-compaction">Compaction</label>
      <select id="wiz-compaction">
        <option value="agent"${sourceCompactionMode === 'agent' ? ' selected' : ''}>Agent (rely on the agent's own compaction)</option>
        <option value="custom"${sourceCompactionMode === 'custom' ? ' selected' : ''}>Custom (distill to memory, then summarize)</option>
      </select>
      <label for="wiz-compaction-threshold" id="wiz-compaction-threshold-label">Custom compaction threshold</label>
      <div id="wiz-compaction-threshold-control" style="display:flex;align-items:center;gap:8px"><input id="wiz-compaction-threshold" type="number" min="${COMPACTION_THRESHOLD_MIN}" max="${COMPACTION_THRESHOLD_MAX}" step="0.001" value="${sourceCompactionThreshold}"><span>k tokens</span></div>
      ${traitsCache.length ? `<label>Traits</label><div id="wiz-traits" style="display:flex;flex-direction:column;gap:4px">` +
        traitsCache.map(t => { const checked = copy ? (Array.isArray(src.traits) && src.traits.includes(t.id)) : t.def; return `<div class="toggle-row"><input type="checkbox" class="wiz-trait" id="wiz-trait-${escapeAttr(t.id)}" value="${escapeAttr(t.id)}"${checked ? ' checked' : ''}><label for="wiz-trait-${escapeAttr(t.id)}" style="margin:0;color:var(--text)" title="${escapeAttr(t.preview)}">${escapeHtml(t.name)}</label></div>`; }).join('') +
        `</div>` : ''}
      <label>Ponsonby shared memories</label>
      <div id="wiz-ponsonbies"><span>Loading available Ponsonbies...</span></div>
      <small>Publishing stores receive this conversation, including existing history. Choose Read only to consult without sharing.</small>
      <div class="modal-actions">
        <button class="btn-muted" onclick="window._qewWizardBackToPath()">Back</button>
        <button class="btn" id="wiz-submit">${submitLabel}</button>
      </div>
    `);
    populatePonsonbySelector('wiz', src.ponsonbies, !copy);

    // Stash the prefilled system prompt so copy mode can detect user edits and
    // only override (skipping backend marker stripping) when actually changed.
    if (copy) wizardState.origSysPrompt = src.system_prompt || '';

    // If a project is pre-selected from the filter, select it — but in copy
    // mode the source's project takes precedence.
    const includedProjects = dashboardProjectOptions().filter(name => name && !excludedProjects.has(name));
    if (excludedProjects.size && includedProjects.length === 1 && !copy && !wizardState.parentId) {
      document.getElementById('wiz-project').value = includedProjects[0];
    }

    document.getElementById('wiz-submit').addEventListener('click', submitCreateSession);
    document.getElementById('wiz-agent').addEventListener('change', syncWizardAgentDeps);
    document.getElementById('wiz-context').addEventListener('change', syncWizardThresholdDefault);
    document.getElementById('wiz-compaction-threshold').addEventListener('input', () => {
      wizardState.thresholdDefaultDerived = false;
    });
    document.getElementById('wiz-compaction').addEventListener('change', () => {
      syncCompactionThreshold('wiz-compaction', 'wiz-compaction-threshold', 'wiz-compaction-threshold-label');
    });
    syncCompactionThreshold('wiz-compaction', 'wiz-compaction-threshold', 'wiz-compaction-threshold-label');
    syncWizardAgentDeps();
  }

  // syncWizardAgentDeps repopulates the model and effort dropdowns to match the
  // currently selected agent (effort lists differ per agent; models are fetched
  // from the selected moneypenny).
  async function syncWizardAgentDeps() {
    const agentSel = document.getElementById('wiz-agent');
    if (!agentSel) return;
    const agent = agentSel.value;
    const effortSel = document.getElementById('wiz-effort');
    if (effortSel) effortSel.innerHTML = effortOptionsHtml(agent, effortSel.value);
    // Context tier is copilot-only — hide the field for other agents.
    const contextSel = document.getElementById('wiz-context');
    const contextLabel = document.getElementById('wiz-context-label');
    if (contextSel) {
      if (agent === 'copilot') {
        contextSel.style.display = '';
        if (contextLabel) contextLabel.style.display = '';
        contextSel.innerHTML = contextTierOptionsHtml(agent, contextSel.value);
      } else {
        contextSel.style.display = 'none';
        if (contextLabel) contextLabel.style.display = 'none';
        contextSel.value = '';
        contextSel.innerHTML = contextTierOptionsHtml(agent, '');
      }
    }
    syncWizardThresholdDefault();
    const modelSel = document.getElementById('wiz-model');
    if (modelSel) {
      if (!agent) {
        modelSel.innerHTML = modelOptionsHtml([], '');
        return;
      }
      const cur = modelSel.value;
      modelSel.innerHTML = '<option value="">(loading…)</option>';
      let models = [];
      let modelError = '';
      try {
        models = await loadModels(wizardState.selectedMP, agent);
      } catch (error) {
        modelError = modelLoadErrorOption(error);
      }
      // Guard against a stale fetch if the agent changed again meanwhile.
      if (agentSel.value !== agent) return;
      // Drop a previously-picked model that isn't valid for the new agent so
      // we never submit e.g. a copilot model with --agent claude. (Unlike the
      // edit dialog, there's no pre-existing session model worth preserving.)
      const keep = models.includes(cur) ? cur : '';
      modelSel.innerHTML = modelOptionsHtml(models, keep) + modelError;
    }
  }

  async function submitCreateSession() {
    const copy = wizardState.copy;
    const submitLabel = copy ? 'Duplicate Agent' : wizardState.parentId ? 'Deploy Subagent' : 'Deploy Agent';
    const prompt = document.getElementById('wiz-prompt').value.trim();
    if (!copy && !prompt) {
      alert('Prompt is required');
      return;
    }

    // Copy mode leads with the source session ID (a positional arg the
    // `copy session` verb expects); create mode has no positional source.
    const parentId = wizardState.parentId;
    const args = copy ? [wizardState.sourceId] : parentId ? [parentId] : [];
    if (copy && document.getElementById('wiz-copy-history')?.checked) args.push('--copy-history');
    if (copy && document.getElementById('wiz-copy-artifacts')?.checked) args.push('--copy-artifacts');
    args.push('-m', wizardState.selectedMP, '--async');
    if (wizardState.workspaceMode === 'scratch') args.push('--no-folder');
    else args.push('--path', wizardState.currentPath);
    if (wizardState.workspaceMode === 'worktree') {
      args.push('--worktree-folder=' + wizardState.worktreeFolder, '--worktree-branch=' + wizardState.worktreeBranch);
    }
    const name = document.getElementById('wiz-name').value.trim();
    if (name) args.push('--name', name);
    // Nick is a create-only field (the copy verb has no --nick flag).
    if (!copy) {
      const nickEl = document.getElementById('wiz-nick');
      const nick = nickEl ? nickEl.value.trim() : '';
      if (nick) args.push('--nick', nick);
    }
    const project = document.getElementById('wiz-project').value;
    if (project) args.push('--project', project);
    const agent = document.getElementById('wiz-agent').value.trim();
    if (agent) args.push('--agent', agent);
    const model = document.getElementById('wiz-model').value;
    if (model) args.push('--model', model);
    const effort = document.getElementById('wiz-effort').value;
    if (effort) args.push('--effort', effort);
    const contextEl = document.getElementById('wiz-context');
    const contextTier = contextEl ? contextEl.value : '';
    if (contextTier && agent === 'copilot') args.push('--context', contextTier);
    const sysprompt = document.getElementById('wiz-sysprompt').value.trim();
    if (copy) {
      // Only override the system prompt when the user actually edited it;
      // otherwise let the backend inherit + strip injected markers itself.
      if (sysprompt !== (wizardState.origSysPrompt || '').trim()) {
        args.push('--system-prompt', sysprompt);
      }
    } else if (sysprompt) {
      args.push('--system-prompt', sysprompt);
    }
    const environment = document.getElementById('wiz-env').value;
    for (const line of environment.split('\n')) {
      if (line.trim()) args.push('--env', line);
    }
    const yolo = document.getElementById('wiz-yolo').checked;
    if (copy) {
      // Emit an explicit boolean so unchecking genuinely disables a yolo
      // source (omitting --yolo would inherit the source's value).
      args.push('--yolo=' + (yolo ? 'true' : 'false'));
    } else if (parentId || yolo) {
      args.push('--yolo=' + (yolo ? 'true' : 'false'));
    }
    args.push(...gadgetCapabilities.args('wiz'));
    const compaction = document.getElementById('wiz-compaction').value;
    if (compaction) args.push('--compaction', compaction);
    const compactionThreshold = document.getElementById('wiz-compaction-threshold').value;
    const thresholdError = validateCompactionThreshold(compactionThreshold);
    if (thresholdError) {
      alert(thresholdError);
      return;
    }
    args.push('--compaction-threshold-tokens', String(window.jamesCompactionThreshold.toTokens(compactionThreshold)));
    // Only emit explicit --traits once traits have loaded; emitting an empty
    // selection before traits are known would suppress backend default/source
    // traits. In copy mode also preserve any source traits not shown in the
    // checkbox list (e.g. a since-deleted trait definition).
    if (traitsCache.length) {
      let selTraits = Array.from(document.querySelectorAll('.wiz-trait:checked')).map(c => c.value);
      if (copy && Array.isArray(wizardState.source && wizardState.source.traits)) {
        const visible = new Set(traitsCache.map(t => t.id));
        const unknown = wizardState.source.traits.filter(id => !visible.has(id));
        selTraits = selTraits.concat(unknown);
      }
      args.push('--traits', selTraits.join(','));
    }
    // Prompt is the trailing positional; optional in copy mode.
    let memories;
    try { memories = selectedPonsonbies('wiz'); }
    catch (e) { alert(e.message); return; }
    args.push('--ponsonbies', memories || 'none');
    if (prompt || !copy) args.push(prompt);

    const btn = document.getElementById('wiz-submit');
    btn.disabled = true;
    btn.textContent = copy ? 'Duplicating...' : 'Creating...';

    try {
      const resp = await apiCall(copy ? 'copy' : 'create', parentId ? 'subsession' : 'session', args);
      if (resp.status === 'error') {
        alert('Error: ' + resp.message);
        btn.disabled = false;
        btn.textContent = submitLabel;
        return;
      }
      closeWizard();
      if (parentId) {
        const sid = resp.data && resp.data.session_id;
        if (sid) {
          window._openSubagent(sid, name || sid.substring(0, 12));
        } else {
          lastChatHTML = '';
          await loadChat();
        }
      } else {
        await loadDashboard();
      }
    } catch (e) {
      alert('Error: ' + e.message);
      btn.disabled = false;
      btn.textContent = submitLabel;
    }
  }

  function renderWizardModal(content, modalClass) {
    let overlay = document.querySelector('.modal-overlay');
    if (!overlay) {
      overlay = document.createElement('div');
      overlay.className = 'modal-overlay';
      // Dismiss only when the press both starts AND ends on the backdrop
      // itself. Using a bare `click` closes the modal even when the press
      // began inside the modal (e.g. selecting text in a field) and the mouse
      // was released over the backdrop, since the resulting `click` retargets
      // to the common ancestor (the overlay) — the source of accidental closes.
      let downOnOverlay = false;
      overlay.addEventListener('mousedown', (e) => { downOnOverlay = e.target === overlay; });
      overlay.addEventListener('click', (e) => {
        if (e.target === overlay && downOnOverlay) closeWizard();
        downOnOverlay = false;
      });
      document.body.appendChild(overlay);
    }
    overlay.innerHTML = `<div class="modal${modalClass ? ' ' + modalClass : ''}">${content}</div>`;
    // Auto-focus the first text input/textarea so keyboard users (and the
    // "new trait" / form modals) can start typing immediately. Skipped when an
    // element opts out via [autofocus] elsewhere or when there is none.
    const modalEl = overlay.querySelector('.modal');
    if (modalEl) {
      const first = modalEl.querySelector(
        'input:not([type=checkbox]):not([type=radio]):not([disabled]), textarea:not([disabled]), select:not([disabled])');
      if (first) {
        // Defer to ensure the element is laid out before focusing.
        requestAnimationFrame(() => { try { first.focus(); } catch (e) {} });
      }
    }
  }

  // Expose wizard functions for inline onclick handlers.
  window._qewCloseWizard = closeWizard;
  window._qewWizardStep2 = showWizardStep2;
  window._qewWizardStep3 = function() {
    if (wizardState.workspaceMode === 'worktree' && (!wizardState.worktreeFolder || !wizardState.worktreeBranch)) {
      alert('Enter a folder name and a new branch.');
      return;
    }
    showWizardStep3();
  };
  window._qewWizardBack = function() {
    if (wizardState.moneypennies.length === 1) { closeWizard(); return; }
    showWizardStep1();
  };
  window._qewWizardBackToPath = showWizardStep2;

  // --- Git Actions ---

  // Git diff review state (clickable lines + inline comments). `mode` is
  // 'diff' (working-tree diff) or 'commit' (a specific commit's contents);
  // `commit` holds the hash in commit mode. `view` is 'diff' (unified diff,
  // whole tree or a single file) or 'files' (changed-files list). `selectedFile`
  // filters the diff to one file; `fileList` holds the parsed per-file entries;
  // `reviewed` tracks per-file reviewed marks. Marks are persisted locally only
  // when the hash of the file's diff still matches. `visibleSeqs` maps the
  // currently rendered diff lines back to
  // their global line index so the cursor/comments stay aligned when filtered.
  const emptyDiffReview = () => ({
    text: '', lines: [], comments: {}, branch: '', mode: 'diff', commit: '', cursor: 0,
    view: 'diff', selectedFile: '', fileList: [], fileCursor: 0, reviewed: {}, fileHashes: {}, visibleSeqs: [],
    marks: {}, redundancy: { lines: 0, blocks: 0, files: {} },
  });
  let diffReview = emptyDiffReview();
  // Threshold (total changed lines) above which a multi-file diff opens on the
  // files list rather than the full unified diff. Mirrors hem's filesAutoThreshold.
  const FILES_AUTO_THRESHOLD = 400;
  // Monotonic token guarding against stale async responses (log -> commit ->
  // back -> another commit) overwriting the current view.
  let gitViewToken = 0;

  function parseHunkHeader(line) {
    const m = line.match(/@@ -(\d+)(?:,\d+)? \+(\d+)(?:,\d+)? @@/);
    if (!m) return [0, 0];
    return [parseInt(m[1], 10), parseInt(m[2], 10)];
  }

  // parseDiffLines mirrors hem's parseDiffMeta: walks the unified diff tracking
  // the current file and old/new line numbers so each line carries the metadata
  // needed to build a review comment (file, real line number, code). When
  // opts.commitPreamble is set (commit view, fed by `git show --stat --patch`),
  // lines before the first patch header (commit metadata + diffstat) are left
  // non-commentable since they carry no file/line context.
  function parseDiffLines(text, opts) {
    opts = opts || {};
    const lines = text.split('\n');
    const out = [];
    let currentFile = '';
    let oldLine = 0, newLine = 0;
    let inPatch = !opts.commitPreamble; // diff mode is always "in patch"
    for (let raw of lines) {
      raw = raw.replace(/\r+$/, '');
      const meta = { raw, file: currentFile, lineNum: 0, code: '', side: '', cls: '', commentable: false };
      if (raw.startsWith('+++ b/')) { currentFile = raw.slice(6); meta.file = currentFile; meta.cls = 'diff-header'; }
      else if (raw.startsWith('+++ ') || raw.startsWith('--- ')) { meta.cls = 'diff-header'; }
      else if (raw.startsWith('diff ')) {
        inPatch = true;
        const idx = raw.indexOf(' b/');
        if (idx >= 0) currentFile = raw.slice(idx + 3);
        meta.file = currentFile; meta.cls = 'diff-header';
      } else if (raw.startsWith('@@')) {
        const h = parseHunkHeader(raw); oldLine = h[0]; newLine = h[1];
        meta.cls = 'diff-hunk';
      } else if (raw.startsWith('+')) {
        meta.lineNum = newLine; meta.side = '+'; meta.code = raw.slice(1); meta.cls = 'diff-add';
        newLine++;
      } else if (raw.startsWith('-')) {
        meta.lineNum = oldLine; meta.side = '-'; meta.code = raw.slice(1); meta.cls = 'diff-del';
        oldLine++;
      } else if (raw.length > 0 && raw[0] === ' ') {
        meta.lineNum = newLine; meta.side = ' '; meta.code = raw.slice(1);
        oldLine++; newLine++;
      }
      meta.commentable = raw.trim() !== '' && inPatch;
      out.push(meta);
    }
    return out;
  }

  // buildFileList walks parsed diff lines and produces one entry per changed
  // file (in order of appearance) with +/- counts. Mirrors hem's buildFileList.
  function buildFileList(lines) {
    const entries = [];
    const idx = {};
    lines.forEach((lm) => {
      if (!lm.file) return;
      let pos = idx[lm.file];
      if (pos === undefined) {
        pos = entries.length; idx[lm.file] = pos;
        entries.push({ name: lm.file, added: 0, removed: 0, binary: false });
      }
      const e = entries[pos];
      if (lm.side === '+') e.added++;
      else if (lm.side === '-') e.removed++;
    });
    // Files with no +/- lines are binary / mode-only changes.
    entries.forEach(e => { if (e.added === 0 && e.removed === 0) e.binary = true; });
    return entries;
  }

  // normalizeAddedLine keeps the redundancy signal structural rather than
  // formatting-sensitive. Short, punctuation-only, and single-word lines are
  // omitted from line-level matching to avoid common identifiers and literals.
  function normalizeAddedLine(line) {
    const normalized = line.code.trim().replace(/\s+/g, ' ');
    const words = normalized.match(/[A-Za-z0-9]+/g) || [];
    return normalized.length >= 16 && words.length >= 2 ? normalized : '';
  }

  // findDiffRedundancy detects exact normalized additions and repeated runs of
  // three consecutive meaningful additions. It is a local review hint only:
  // source text never leaves the browser and no attempt is made to infer intent.
  function findDiffRedundancy(lines) {
    const lineLocations = new Map();
    const blockLocations = new Map();
    for (let i = 0; i < lines.length; i++) {
      const line = lines[i];
      const normalized = line.side === '+' ? normalizeAddedLine(line) : '';
      if (normalized) {
        const locations = lineLocations.get(normalized) || [];
        locations.push(line.file);
        lineLocations.set(normalized, locations);
      }

      if (!normalized || i + 2 >= lines.length) continue;
      const next = lines[i + 1];
      const afterNext = lines[i + 2];
      if (next.file !== line.file || afterNext.file !== line.file ||
          next.side !== '+' || afterNext.side !== '+') continue;
      const block = [normalized, normalizeAddedLine(next), normalizeAddedLine(afterNext)];
      if (block.some(part => !part)) continue;
      const key = block.join('\n');
      const locations = blockLocations.get(key) || [];
      locations.push(line.file);
      blockLocations.set(key, locations);
    }

    const files = {};
    const add = (file, kind) => {
      if (!files[file]) files[file] = { lines: 0, blocks: 0 };
      files[file][kind]++;
    };
    let duplicateLines = 0;
    for (const locations of lineLocations.values()) {
      if (locations.length < 2) continue;
      duplicateLines++;
      new Set(locations).forEach(file => add(file, 'lines'));
    }
    let duplicateBlocks = 0;
    for (const locations of blockLocations.values()) {
      if (locations.length < 2) continue;
      duplicateBlocks++;
      new Set(locations).forEach(file => add(file, 'blocks'));
    }
    return { lines: duplicateLines, blocks: duplicateBlocks, files };
  }

  // fnv1a64 returns a compact, deterministic fingerprint for a file's complete
  // unified-diff section. It is used only to invalidate stale local UI state.
  function fnv1a64(text) {
    let hash = 0xcbf29ce484222325n;
    for (let i = 0; i < text.length; i++) {
      hash ^= BigInt(text.charCodeAt(i));
      hash = BigInt.asUintN(64, hash * 0x100000001b3n);
    }
    return hash.toString(16).padStart(16, '0');
  }

  function reviewedFilesStorageKey(sessionID) {
    return `qewReviewedDiffFiles:${sessionID}`;
  }

  // restoreReviewedFiles retains a marker only while the corresponding file
  // diff is byte-for-byte unchanged. It also removes stale persisted entries.
  function restoreReviewedFiles() {
    const hashes = {};
    diffReview.lines.forEach(line => {
      if (line.file) hashes[line.file] = (hashes[line.file] || '') + line.raw + '\n';
    });
    diffReview.fileHashes = {};
    Object.keys(hashes).forEach(file => { diffReview.fileHashes[file] = fnv1a64(hashes[file]); });

    let persisted = {};
    try {
      persisted = JSON.parse(localStorage.getItem(reviewedFilesStorageKey(currentSession)) || '{}');
    } catch (_) {
      localStorage.removeItem(reviewedFilesStorageKey(currentSession));
    }
    diffReview.reviewed = {};
    Object.keys(diffReview.fileHashes).forEach(file => {
      if (persisted[file] === diffReview.fileHashes[file]) diffReview.reviewed[file] = true;
    });
    localStorage.setItem(reviewedFilesStorageKey(currentSession), JSON.stringify(
      Object.fromEntries(Object.entries(diffReview.reviewed).map(([file]) => [file, diffReview.fileHashes[file]])),
    ));
  }

  function persistReviewedFiles() {
    localStorage.setItem(reviewedFilesStorageKey(currentSession), JSON.stringify(
      Object.fromEntries(Object.entries(diffReview.reviewed).map(([file]) => [file, diffReview.fileHashes[file]])),
    ));
  }

  function pendingCommentsStorageKey(sessionID) {
    return `qewPendingDiffComments:${sessionID}`;
  }

  // persistPendingComments stores saved inline comments with the fingerprint of
  // their complete file diff. This lets a page reload restore review work while
  // avoiding comments being applied to a file whose diff has since changed.
  function persistPendingComments() {
    if (diffReview.mode !== 'diff') return;
    const perFile = {};
    Object.entries(diffReview.comments).forEach(([seq, text]) => {
      const line = diffReview.lines[Number(seq)];
      if (!line || !line.file || !diffReview.fileHashes[line.file]) return;
      if (!perFile[line.file]) perFile[line.file] = { hash: diffReview.fileHashes[line.file], comments: [] };
      const occurrence = diffReview.lines.slice(0, Number(seq) + 1)
        .filter(candidate => candidate.file === line.file).length - 1;
      perFile[line.file].comments.push({ occurrence, text });
    });
    localStorage.setItem(pendingCommentsStorageKey(currentSession), JSON.stringify(perFile));
  }

  function restorePendingComments() {
    let persisted = {};
    try {
      persisted = JSON.parse(localStorage.getItem(pendingCommentsStorageKey(currentSession)) || '{}');
    } catch (_) {
      localStorage.removeItem(pendingCommentsStorageKey(currentSession));
    }
    diffReview.comments = {};
    Object.entries(persisted).forEach(([file, saved]) => {
      if (!saved || saved.hash !== diffReview.fileHashes[file] || !Array.isArray(saved.comments)) return;
      const seqs = [];
      diffReview.lines.forEach((line, seq) => { if (line.file === file) seqs.push(seq); });
      saved.comments.forEach(comment => {
        const seq = seqs[comment.occurrence];
        if (Number.isInteger(seq) && typeof comment.text === 'string' && comment.text.trim()) {
          diffReview.comments[seq] = comment.text;
        }
      });
    });
    // Prune comments for removed or changed file diffs.
    persistPendingComments();
  }

  function totalChangedLines(list) {
    return (list || []).reduce((s, f) => s + f.added + f.removed, 0);
  }

  function commentCountForFile(file) {
    let n = 0;
    Object.keys(diffReview.comments).forEach(seq => {
      const m = diffReview.lines[seq];
      if (m && m.file === file) n++;
    });
    return n;
  }

  // renderDiffReview emits one .diff-line (+ comment slot) per diff line. When
  // selectedFile is set, only that file's lines are rendered; visibleSeqs records
  // the global line index for each rendered line so cursor nav and comment slots
  // (keyed by global seq) stay correct even when filtered.
  function renderDiffReview() {
    diffReview.visibleSeqs = [];
    const parts = [];
    diffReview.lines.forEach((m, seq) => {
      if (diffReview.selectedFile && m.file !== diffReview.selectedFile) return;
      diffReview.visibleSeqs.push(seq);
      const escaped = escapeHtml(m.raw);
      const inner = m.cls ? `<span class="${m.cls}">${escaped}</span>` : escaped;
      const has = diffReview.comments[seq] != null;
      const cls = 'diff-line' + (m.commentable ? ' commentable' : '') + (has ? ' has-comment' : '');
      const attr = m.commentable ? ` data-seq="${seq}"` : '';
      parts.push(`<div class="${cls}"${attr}>${inner || ' '}</div><div class="diff-comment-slot" id="dcs-${seq}"></div>`);
    });
    return parts.join('');
  }

  // renderFilesRows renders the changed-files list (✔ reviewed marker, +/- counts,
  // and a comment count when the file has inline comments).
  function renderFilesRows() {
    return diffReview.fileList.map(f => {
      const mark = diffReview.reviewed[f.name]
        ? '<span class="diff-file-mark">\u2714</span>'
        : '<span class="diff-file-mark"></span>';
      const stats = f.binary
        ? '<span class="diff-file-bin">binary</span>'
        : `<span class="diff-file-add">+${f.added}</span> <span class="diff-file-del">-${f.removed}</span>`;
      const cc = commentCountForFile(f.name);
      const cmt = cc > 0 ? ` <span class="diff-file-cmt">[${cc} comment${cc > 1 ? 's' : ''}]</span>` : '';
      const redundancy = diffReview.redundancy.files[f.name];
      const repeated = redundancy
        ? ` <span class="diff-file-dup" title="Potential duplicated additions: ${redundancy.lines} repeated line pattern${redundancy.lines === 1 ? '' : 's'}, ${redundancy.blocks} repeated 3-line block${redundancy.blocks === 1 ? '' : 's'}">↻ ${redundancy.lines}L ${redundancy.blocks}B</span>`
        : '';
      return `<div class="diff-file-row" data-file="${escapeHtml(f.name)}">${mark}<span class="diff-file-name">${escapeHtml(f.name)}</span>${stats}${cmt}${repeated}</div>`;
    }).join('');
  }

  // renderFilesView shows the changed-files list; selecting a file opens its diff,
  // and space toggles its reviewed mark.
  function renderFilesView() {
    const reviewedCount = diffReview.fileList.filter(f => diffReview.reviewed[f.name]).length;
    const branch = diffReview.branch ? '(' + escapeHtml(diffReview.branch) + ')' : '';
    const redundancy = diffReview.redundancy;
    const duplicationHint = redundancy.lines || redundancy.blocks
      ? ` · ↻ ${redundancy.lines} repeated line${redundancy.lines === 1 ? '' : 's'}, ${redundancy.blocks} repeated 3-line block${redundancy.blocks === 1 ? '' : 's'}`
      : '';
    renderWizardModal(`
      <h3>Changed files <span class="diff-file-title">${branch} ${reviewedCount}/${diffReview.fileList.length} reviewed${duplicationHint}</span></h3>
      <div class="diff-content" id="diff-files-list">${renderFilesRows()}</div>
      <div class="modal-actions">
        <button class="btn-muted" onclick="window._qewCloseWizard()">Close</button>
        <button class="btn-muted" onclick="window._qewDiffShowAll()">View all</button>
        <button class="btn" onclick="window._qewCommitFromDiff()">Commit</button>
        <button class="btn" onclick="window._qewCommitAndPush()">Commit &amp; Push</button>
        <button class="btn-muted" onclick="window._qewAmend()">Amend</button>
        <button class="btn" id="diff-send-comments" style="display:none" onclick="window._qewDiffSendStep()">Send comments</button>
      </div>
    `, 'modal-large');
    const list = document.getElementById('diff-files-list');
    if (list) {
      list.addEventListener('click', (e) => {
        const row = e.target.closest('.diff-file-row');
        if (!row || !list.contains(row)) return;
        const idx = Array.prototype.indexOf.call(list.querySelectorAll('.diff-file-row'), row);
        if (idx >= 0) { diffReview.fileCursor = idx; openSelectedFile(); }
      });
      list.addEventListener('mousemove', (e) => {
        const row = e.target.closest('.diff-file-row');
        if (!row || !list.contains(row)) return;
        const idx = Array.prototype.indexOf.call(list.querySelectorAll('.diff-file-row'), row);
        if (idx >= 0 && idx !== diffReview.fileCursor) { diffReview.fileCursor = idx; applyFileCursor(false); }
      });
    }
    updateSendBtn();
    if (diffReview.fileCursor == null || diffReview.fileCursor < 0) diffReview.fileCursor = 0;
    if (diffReview.fileCursor >= diffReview.fileList.length) diffReview.fileCursor = Math.max(0, diffReview.fileList.length - 1);
    applyFileCursor(false);
  }

  function applyFileCursor(scroll) {
    const list = document.getElementById('diff-files-list');
    if (!list) return;
    list.querySelectorAll('.diff-file-row.selected').forEach(el => el.classList.remove('selected'));
    const el = list.querySelectorAll('.diff-file-row')[diffReview.fileCursor];
    if (!el) return;
    el.classList.add('selected');
    if (scroll) el.scrollIntoView({ block: 'nearest' });
  }

  function moveFileCursor(delta) {
    const n = diffReview.fileList.length;
    if (!n) return;
    let c = diffReview.fileCursor;
    if (c == null || c < 0) c = 0;
    diffReview.fileCursor = Math.min(n - 1, Math.max(0, c + delta));
    applyFileCursor(true);
  }

  function openSelectedFile() {
    const f = diffReview.fileList[diffReview.fileCursor];
    if (!f) return;
    diffReview.selectedFile = f.name;
    diffReview.view = 'diff';
    renderDiffView();
  }

  function toggleReviewedFile() {
    const f = diffReview.fileList[diffReview.fileCursor];
    if (!f) return;
    if (diffReview.reviewed[f.name]) delete diffReview.reviewed[f.name];
    else diffReview.reviewed[f.name] = true;
    persistReviewedFiles();
    renderFilesView();
  }

  function showFilesView() {
    diffReview.view = 'files';
    renderFilesView();
  }

  function showAllDiff() {
    diffReview.view = 'diff';
    diffReview.selectedFile = '';
    renderDiffView();
  }

  // handleFilesListKey: keyboard nav for the changed-files list. j/k/arrows move
  // (auto-repeat allowed), Enter opens the file, space toggles reviewed, Tab views
  // the whole diff. Escape is handled upstream (closes the modal).
  function handleFilesListKey(e) {
    const list = diffReview.fileList || [];
    if (!list.length) return false;
    if (e.metaKey || e.altKey) return false;
    const ctrlDown = e.ctrlKey && e.key.toLowerCase() === 'j';
    const ctrlUp = e.ctrlKey && e.key.toLowerCase() === 'k';
    const isNav = (e.key === 'ArrowDown' || e.key === 'j' || e.key === 'ArrowUp' || e.key === 'k' ||
      ctrlDown || ctrlUp);
    if (e.repeat && !isNav) return true;
    switch (e.key) {
      case 'ArrowDown': case 'j': e.preventDefault(); moveFileCursor(1); return true;
      case 'ArrowUp':   case 'k': e.preventDefault(); moveFileCursor(-1); return true;
      case 'Enter':     e.preventDefault(); openSelectedFile(); return true;
      case ' ':         e.preventDefault(); toggleReviewedFile(); return true;
      case 'Tab':       e.preventDefault(); showAllDiff(); return true;
    }
    if (ctrlDown) { e.preventDefault(); moveFileCursor(1); return true; }
    if (ctrlUp) { e.preventDefault(); moveFileCursor(-1); return true; }
    return false;
  }

  // renderDiffView is the dispatcher: in working-tree diff mode it may show the
  // changed-files list; otherwise it renders the unified diff (whole tree, a
  // single file, or a commit) with the inline-comment review UI.
  function renderDiffView() {
    if (diffReview.mode === 'diff' && diffReview.view === 'files') { renderFilesView(); return; }
    renderFileDiffView();
  }

  function renderFileDiffView() {
    const isCommit = diffReview.mode === 'commit';
    const single = diffReview.mode === 'diff' && !!diffReview.selectedFile;
    const hasFiles = diffReview.mode === 'diff' && diffReview.fileList && diffReview.fileList.length > 0;
    let title;
    if (isCommit) {
      title = `Commit <span style="color:var(--muted);font-size:0.85em">${escapeHtml((diffReview.commit || '').slice(0, 12))}</span>`;
    } else if (single) {
      title = `Git Diff <span class="diff-file-title">${escapeHtml(diffReview.selectedFile)}</span>`;
    } else {
      title = `Git Diff <span id="diff-branch-label" style="color:var(--muted);font-size:0.85em">${diffReview.branch ? '(' + escapeHtml(diffReview.branch) + ')' : ''}</span>`;
    }
    let actions;
    if (isCommit) {
      actions = `
        <button class="btn-muted" onclick="window._qewBackToLog()">Back</button>
        <button class="btn" id="diff-send-comments" style="display:none" onclick="window._qewDiffSendStep()">Send comments</button>`;
    } else {
      const nav = single
        ? `<button class="btn-muted" onclick="window._qewDiffShowFiles()">Back</button>`
        : `<button class="btn-muted" onclick="window._qewCloseWizard()">Close</button>` +
          (hasFiles ? `<button class="btn-muted" onclick="window._qewDiffShowFiles()">Files</button>` : '');
      actions = `
        ${nav}
        <button class="btn" onclick="window._qewCommitFromDiff()">Commit</button>
        <button class="btn" onclick="window._qewCommitAndPush()">Commit &amp; Push</button>
        <button class="btn-muted" onclick="window._qewAmend()">Amend</button>
        <button class="btn" id="diff-send-comments" style="display:none" onclick="window._qewDiffSendStep()">Send comments</button>`;
    }
    renderWizardModal(`
      <h3>${title}</h3>
      <div class="diff-content" id="diff-review-content">${renderDiffReview()}</div>
      <div class="modal-actions">${actions}</div>
    `, 'modal-large');
    const content = document.getElementById('diff-review-content');
    content.addEventListener('click', (e) => {
      const lineEl = e.target.closest('.diff-line.commentable');
      if (!lineEl || !content.contains(lineEl)) return;
      openCommentEditor(parseInt(lineEl.dataset.seq, 10));
    });
    // The cursor follows the mouse: hovering a diff line moves the selection
    // there (without scrolling) so keyboard nav resumes from where you point.
    content.addEventListener('mousemove', (e) => {
      const lineEl = e.target.closest('.diff-line');
      if (!lineEl || !content.contains(lineEl)) return;
      const idx = Array.prototype.indexOf.call(content.querySelectorAll('.diff-line'), lineEl);
      if (idx >= 0 && idx !== diffReview.cursor) {
        diffReview.cursor = idx;
        applyDiffCursor(false);
      }
    });
    Object.keys(diffReview.comments).forEach(seq => renderSavedComment(parseInt(seq, 10)));
    updateSendBtn();
    // Start the keyboard cursor on the first commentable visible line.
    diffReview.cursor = diffReview.visibleSeqs.findIndex(seq => diffReview.lines[seq] && diffReview.lines[seq].commentable);
    if (diffReview.cursor < 0) diffReview.cursor = 0;
    applyDiffCursor(false);
    applyMarkBadges();
  }

  // applyDiffCursor highlights the line at diffReview.cursor and, when scroll is
  // true, keeps it within the scrollable diff pane. The Nth .diff-line element
  // corresponds to line sequence N (renderDiffReview emits them in order).
  function applyDiffCursor(scroll) {
    const content = document.getElementById('diff-review-content');
    if (!content) return;
    content.querySelectorAll('.diff-line.cursor').forEach(el => el.classList.remove('cursor'));
    const el = content.querySelectorAll('.diff-line')[diffReview.cursor];
    if (!el) return;
    el.classList.add('cursor');
    if (scroll) el.scrollIntoView({ block: 'nearest' });
  }

  // diffPageLines estimates how many lines fit in the visible diff pane, used
  // for half-page (ctrl+u/d) and full-page (PageUp/Down) cursor movement.
  function diffPageLines(content) {
    const ref = content.querySelector('.diff-line.cursor') || content.querySelector('.diff-line');
    const lh = ref && ref.offsetHeight ? ref.offsetHeight : 20;
    return Math.max(1, Math.floor(content.clientHeight / Math.max(1, lh)));
  }

  function moveDiffCursor(delta) {
    const n = (diffReview.visibleSeqs && diffReview.visibleSeqs.length)
      ? diffReview.visibleSeqs.length : diffReview.lines.length;
    if (!n) return;
    let c = diffReview.cursor;
    if (c == null || c < 0) c = 0;
    diffReview.cursor = Math.min(n - 1, Math.max(0, c + delta));
    applyDiffCursor(true);
  }

  // applyMarkBadges renders the numbered mark badges in the left gutter of the
  // diff. Marks are keyed by mark number (1-9) -> global line seq; a badge is
  // drawn on whichever visible line currently holds that seq.
  function applyMarkBadges() {
    const content = document.getElementById('diff-review-content');
    if (!content) return;
    content.querySelectorAll('.diff-mark').forEach(el => el.remove());
    const seqToMark = {};
    Object.keys(diffReview.marks).forEach(n => { seqToMark[diffReview.marks[n]] = n; });
    const lineEls = content.querySelectorAll('.diff-line');
    diffReview.visibleSeqs.forEach((seq, i) => {
      const n = seqToMark[seq];
      if (n != null && lineEls[i]) {
        const badge = document.createElement('span');
        badge.className = 'diff-mark';
        badge.textContent = n;
        lineEls[i].prepend(badge);
      }
    });
  }

  // setMark records mark n at the current cursor line (in-memory, view-scoped).
  function setMark(n) {
    if (!diffReview.visibleSeqs || !diffReview.visibleSeqs.length) return;
    const seq = diffReview.visibleSeqs[diffReview.cursor];
    if (seq == null) return;
    diffReview.marks[n] = seq;
    applyMarkBadges();
  }

  // jumpMark moves the cursor to mark n's line (if it is currently visible).
  function jumpMark(n) {
    const seq = diffReview.marks[n];
    if (seq == null) return;
    const idx = diffReview.visibleSeqs.indexOf(seq);
    if (idx < 0) return;
    diffReview.cursor = idx;
    applyDiffCursor(true);
  }

  function openCommentEditorAtCursor() {
    const seq = (diffReview.visibleSeqs && diffReview.visibleSeqs.length)
      ? diffReview.visibleSeqs[diffReview.cursor] : diffReview.cursor;
    const m = diffReview.lines[seq];
    if (m && m.commentable) openCommentEditor(seq);
  }

  // handleDiffModalKey provides TUI-parity keyboard navigation for the git diff
  // review modal: j/k/arrows move one line, PageUp/Down a full page, ctrl+u/d a
  // half page, r opens the comment editor on the cursor line, f/tab toggle the
  // changed-files list. Returns true if it consumed the event. In files-list mode
  // it delegates to handleFilesListKey. Typing in the inline comment editor is
  // never hijacked.
  function handleDiffModalKey(e) {
    if (!diffReview.lines || !diffReview.lines.length) return false;
    const tag = (e.target.tagName || '').toLowerCase();
    if (tag === 'textarea' || tag === 'input' || e.target.isContentEditable) return false;
    // Files-list mode is only active when its container is actually mounted.
    if (document.getElementById('diff-files-list')) return handleFilesListKey(e);
    const content = document.getElementById('diff-review-content');
    if (!content) return false;
    if (e.altKey) return false;
    if ((e.ctrlKey || e.metaKey) && (e.key === 'd' || e.key === 'D')) {
      e.preventDefault(); moveDiffCursor(Math.max(1, Math.floor(diffPageLines(content) / 2))); return true;
    }
    if ((e.ctrlKey || e.metaKey) && (e.key === 'u' || e.key === 'U')) {
      e.preventDefault(); moveDiffCursor(-Math.max(1, Math.floor(diffPageLines(content) / 2))); return true;
    }
    if (e.ctrlKey && e.key.toLowerCase() === 'j') {
      e.preventDefault(); moveDiffCursor(1); return true;
    }
    if (e.ctrlKey && e.key.toLowerCase() === 'k') {
      e.preventDefault(); moveDiffCursor(-1); return true;
    }
    if (e.ctrlKey || e.metaKey) return false;
    // Numbered marks: Shift+N sets mark N at the cursor line; N jumps to it.
    // Uses e.code so it is keyboard-layout independent (Shift+1 may be "!").
    const dm = e.code && e.code.match(/^Digit([1-9])$/);
    if (dm && !e.altKey) {
      e.preventDefault();
      if (e.shiftKey) setMark(dm[1]); else jumpMark(dm[1]);
      return true;
    }
    const canFiles = diffReview.mode === 'diff' && diffReview.fileList && diffReview.fileList.length > 0;
    switch (e.key) {
      case 'PageDown': e.preventDefault(); moveDiffCursor(diffPageLines(content)); return true;
      case 'PageUp':   e.preventDefault(); moveDiffCursor(-diffPageLines(content)); return true;
      case 'ArrowDown': case 'j': e.preventDefault(); moveDiffCursor(1); return true;
      case 'ArrowUp':   case 'k': e.preventDefault(); moveDiffCursor(-1); return true;
      case 'r': e.preventDefault(); openCommentEditorAtCursor(); return true;
      case 'f': case 'F': case 'Tab':
        if (canFiles) { e.preventDefault(); showFilesView(); return true; }
        break;
    }
    return false;
  }

  function openCommentEditor(seq) {
    const slot = document.getElementById('dcs-' + seq);
    if (!slot) return;
    const existing = diffReview.comments[seq] || '';
    slot.innerHTML = `
      <div class="diff-comment-editor">
        <textarea id="dce-${seq}" rows="2" placeholder="Comment on this line...">${escapeHtml(existing)}</textarea>
        <div class="modal-actions">
          <button class="btn-muted" onclick="window._qewDiffCancelComment(${seq})">Cancel</button>
          ${existing ? `<button class="btn-muted" onclick="window._qewDiffRemoveComment(${seq})">Remove</button>` : ''}
          <button class="btn" onclick="window._qewDiffSaveComment(${seq})">Save</button>
        </div>
      </div>`;
    const ta = document.getElementById('dce-' + seq);
    ta.focus();
    ta.setSelectionRange(ta.value.length, ta.value.length);
    ta.addEventListener('keydown', (e) => {
      if ((e.ctrlKey || e.metaKey) && e.key === 'Enter') { e.preventDefault(); saveComment(seq); }
    });
  }

  function markLine(seq, on) {
    const el = document.querySelector(`.diff-line[data-seq="${seq}"]`);
    if (el) el.classList.toggle('has-comment', !!on);
  }

  function renderSavedComment(seq) {
    const slot = document.getElementById('dcs-' + seq);
    if (!slot) return;
    markLine(seq, true);
    const txt = diffReview.comments[seq] || '';
    slot.innerHTML = `
      <div class="diff-comment-saved">
        <div class="cmt-text">${escapeHtml(txt)}</div>
        <div class="cmt-actions">
          <a onclick="window._qewDiffEditComment(${seq})">Edit</a>
          <a onclick="window._qewDiffRemoveComment(${seq})">Remove</a>
        </div>
      </div>`;
  }

  function saveComment(seq) {
    const ta = document.getElementById('dce-' + seq);
    if (!ta) return;
    const val = ta.value.trim();
    if (!val) { removeComment(seq); return; }
    diffReview.comments[seq] = val;
    persistPendingComments();
    renderSavedComment(seq);
    updateSendBtn();
  }

  function removeComment(seq) {
    delete diffReview.comments[seq];
    persistPendingComments();
    markLine(seq, false);
    const slot = document.getElementById('dcs-' + seq);
    if (slot) slot.innerHTML = '';
    updateSendBtn();
  }

  function cancelComment(seq) {
    if (diffReview.comments[seq] != null) renderSavedComment(seq);
    else { const slot = document.getElementById('dcs-' + seq); if (slot) slot.innerHTML = ''; }
  }

  function updateSendBtn() {
    const btn = document.getElementById('diff-send-comments');
    if (!btn) return;
    const n = Object.keys(diffReview.comments).length;
    if (n > 0) { btn.style.display = ''; btn.textContent = `Send comments (${n})`; }
    else { btn.style.display = 'none'; }
  }

  function showSendCommentsStep() {
    const n = Object.keys(diffReview.comments).length;
    if (n === 0) return;
    renderWizardModal(`
      <h3>Send ${n} review comment${n > 1 ? 's' : ''}</h3>
      <label for="diff-overall">Overall comment (optional)</label>
      <textarea id="diff-overall" rows="4" placeholder="Add an overall instruction for the agent (optional)..."></textarea>
      <div class="modal-actions">
        <button class="btn-muted" onclick="window._qewDiffBackToReview()">Back</button>
        <button class="btn" id="diff-send-submit" onclick="window._qewDiffSubmitReview()">Send to agent</button>
      </div>
    `);
    const ta = document.getElementById('diff-overall');
    if (ta) ta.focus();
  }

  // formatReviewComment / buildReviewPrompt mirror hem/pkg/ui/diff.go so the
  // prompt sent to the agent is identical to the TUI's.
  function formatReviewComment(n, lineNum, code, comment) {
    let b = lineNum > 0
      ? `\n### Comment ${n} - line ${lineNum}\n\n`
      : `\n### Comment ${n} - file header\n\n`;
    if (code && code.trim() !== '') {
      b += '```\n' + code + '\n```\n\n';
    }
    b += comment.trim() + '\n';
    return b;
  }

  function buildReviewPrompt(overall) {
    let b = '';
    if (overall && overall.trim() !== '') b += overall + '\n\n';
    if (diffReview.mode === 'commit') {
      b += "Here are some review comments on the changes in commit `" + (diffReview.commit || '') + "`. ";
      b += "If comments are questions, answer those questions. ";
      b += "If comments are unclear, or shouldn't be addressed, ask for feedback and confirmation. ";
      b += "Else address the comments.\n";
    } else {
      b += "Here are some review comments on the code currently in `git diff`. ";
      b += "If comments are questions, answer those questions. ";
      b += "If comments are unclear, or shouldn't be integrated, ask for feedback and confirmation. ";
      b += "Else integrate the comments.\n";
    }
    const grouped = Object.keys(diffReview.comments).map(seq => {
      const m = diffReview.lines[seq];
      return { file: m.file, lineNum: m.lineNum, code: m.code, comment: diffReview.comments[seq] };
    });
    grouped.sort((a, c) => a.file !== c.file ? (a.file < c.file ? -1 : 1) : a.lineNum - c.lineNum);
    let currentFile = null;
    grouped.forEach((fc, i) => {
      if (fc.file !== currentFile) {
        currentFile = fc.file;
        if (fc.file) b += `\n## ${fc.file}\n`;
      }
      b += formatReviewComment(i + 1, fc.lineNum, fc.code, fc.comment);
    });
    return b;
  }

  async function submitReview() {
    const n = Object.keys(diffReview.comments).length;
    if (n === 0 || !currentSession) return;
    const overallEl = document.getElementById('diff-overall');
    const overall = overallEl ? overallEl.value : '';
    const prompt = buildReviewPrompt(overall);
    const sessionID = currentSession;
    const generation = chatGeneration;
    const btn = document.getElementById('diff-send-submit');
    if (btn) { btn.disabled = true; btn.textContent = 'Sending...'; }
    try {
      await sendSessionPrompt([sessionID, '--async', prompt]);
      if (currentSession !== sessionID || chatGeneration !== generation) return;
      localStorage.removeItem(pendingCommentsStorageKey(sessionID));
      closeWizard();
      lastChatHTML = '';
      await refreshQueuedChat(sessionID, generation);
    } catch (e) {
      alert('Send error: ' + e.message);
      if (btn) { btn.disabled = false; btn.textContent = 'Send to agent'; }
    }
  }

  async function showDiff() {
    if (!currentSession) return;
    diffReview = emptyDiffReview();
    const token = ++gitViewToken;
    const session = currentSession;
    renderWizardModal(`
      <h3>Git Diff <span id="diff-branch-label" style="color:var(--muted);font-size:0.85em"></span></h3>
      <div class="diff-content"><div class="loading">Loading diff...</div></div>
      <div class="modal-actions">
        <button class="btn-muted" onclick="window._qewCloseWizard()">Close</button>
      </div>
    `, 'modal-large');

    // Fetch branch name in parallel.
    apiCall('git-info', 'session', [currentSession]).then(resp => {
      if (resp.status === 'ok' && resp.data && resp.data.branch) {
        diffReview.branch = resp.data.branch;
        const el = document.getElementById('diff-branch-label');
        if (el) el.textContent = '(' + resp.data.branch + ')';
      }
    }).catch(() => {});

    try {
      const resp = await apiCall('diff', 'session', [currentSession]);
      if (token !== gitViewToken || currentSession !== session) return;
      const diffContainer = document.querySelector('.diff-content');
      if (resp.status === 'error') {
        if (diffContainer) diffContainer.innerHTML = `<span style="color:var(--danger)">${escapeHtml(resp.message)}</span>`;
        return;
      }
      const diffText = resp.data && resp.data.message ? resp.data.message : '';
      if (!diffText.trim()) {
        if (diffContainer) diffContainer.innerHTML = '<span style="color:var(--muted)">No changes (working tree clean)</span>';
        return;
      }
      diffReview.text = diffText;
      diffReview.lines = parseDiffLines(diffText);
      diffReview.fileList = buildFileList(diffReview.lines);
      diffReview.redundancy = findDiffRedundancy(diffReview.lines);
      restoreReviewedFiles();
      restorePendingComments();
      // Large multi-file diffs open on the files list (mirrors the hem TUI).
      diffReview.view = (diffReview.fileList.length > 1 &&
        totalChangedLines(diffReview.fileList) > FILES_AUTO_THRESHOLD) ? 'files' : 'diff';
      renderDiffView();
    } catch (e) {
      if (token !== gitViewToken || currentSession !== session) return;
      const c = document.querySelector('.diff-content');
      if (c) c.innerHTML = `<span style="color:var(--danger)">Error: ${escapeHtml(e.message)}</span>`;
    }
  }

  async function showGitLog() {
    if (!currentSession) return;
    const token = ++gitViewToken;
    const session = currentSession;
    renderWizardModal(`
      <h3>Git Log <span id="git-log-branch-label" style="color:var(--muted);font-size:0.85em"></span></h3>
      <div class="diff-content"><div class="loading">Loading git log...</div></div>
      <div class="modal-actions">
        <button class="btn-muted" onclick="window._qewCloseWizard()">Close</button>
      </div>
    `, 'modal-large');

    // Fetch branch name in parallel.
    apiCall('git-info', 'session', [currentSession]).then(resp => {
      if (token !== gitViewToken || currentSession !== session) return;
      if (resp.status === 'ok' && resp.data && resp.data.branch) {
        const el = document.getElementById('git-log-branch-label');
        if (el) el.textContent = '(' + resp.data.branch + ')';
      }
    }).catch(() => {});

    try {
      const resp = await apiCall('git-log', 'session', [currentSession]);
      if (token !== gitViewToken || currentSession !== session) return;
      const container = document.querySelector('.diff-content');
      if (resp.status === 'error') {
        container.innerHTML = `<span style="color:var(--danger)">${escapeHtml(resp.message)}</span>`;
        return;
      }
      const logText = resp.data && resp.data.message ? resp.data.message : '';
      if (!logText) {
        container.innerHTML = '<span style="color:var(--muted)">No commits</span>';
        return;
      }
      container.innerHTML = formatGitLog(logText);
      // Clicking a commit line opens that commit's contents for review.
      container.addEventListener('click', (e) => {
        const el = e.target.closest('.log-commit');
        if (el && el.dataset.hash) showCommit(el.dataset.hash);
      });
    } catch (e) {
      if (token !== gitViewToken || currentSession !== session) return;
      document.querySelector('.diff-content').innerHTML =
        `<span style="color:var(--danger)">Error: ${escapeHtml(e.message)}</span>`;
    }
  }

  // showCommit fetches a commit's contents (git show) and renders them in the
  // same review UI as the working-tree diff, so the user can leave inline
  // comments and send them to the agent.
  async function showCommit(hash) {
    if (!currentSession || !hash) return;
    const branch = diffReview.branch;
    diffReview = emptyDiffReview();
    diffReview.branch = branch;
    diffReview.mode = 'commit';
    diffReview.commit = hash;
    const token = ++gitViewToken;
    const session = currentSession;
    renderWizardModal(`
      <h3>Commit <span style="color:var(--muted);font-size:0.85em">${escapeHtml(hash.slice(0, 12))}</span></h3>
      <div class="diff-content"><div class="loading">Loading commit...</div></div>
      <div class="modal-actions">
        <button class="btn-muted" onclick="window._qewBackToLog()">Back</button>
      </div>
    `, 'modal-large');
    try {
      const resp = await apiCall('git-show', 'session', [currentSession, '--hash', hash]);
      if (token !== gitViewToken || currentSession !== session) return;
      const container = document.querySelector('.diff-content');
      if (resp.status === 'error') {
        if (container) container.innerHTML = `<span style="color:var(--danger)">${escapeHtml(resp.message)}</span>`;
        return;
      }
      const showText = resp.data && resp.data.message ? resp.data.message : '';
      if (!showText.trim()) {
        if (container) container.innerHTML = '<span style="color:var(--muted)">Empty commit</span>';
        return;
      }
      diffReview.text = showText;
      diffReview.lines = parseDiffLines(showText, { commitPreamble: true });
      renderDiffView();
    } catch (e) {
      if (token !== gitViewToken || currentSession !== session) return;
      const c = document.querySelector('.diff-content');
      if (c) c.innerHTML = `<span style="color:var(--danger)">Error: ${escapeHtml(e.message)}</span>`;
    }
  }

  function formatGitLog(text) {
    return text.split('\n').map(line => {
      const escaped = escapeHtml(line);
      // Color graph characters (*, |, /, \) and wrap commit lines so they're
      // clickable (the captured hash is hex, safe to embed as an attribute).
      return escaped.replace(/^([*|/\\ ]+)([0-9a-f]{7,})(.*)$/, (_, graph, hash, rest) => {
        let msg = rest;
        // Color decorations like (HEAD -> main)
        msg = msg.replace(/\(([^)]+)\)/g, '<span style="color:var(--success)">($1)</span>');
        return `<span class="log-commit" data-hash="${hash}"><span style="color:var(--warning)">${graph}</span><span style="color:var(--info)">${hash}</span>${msg}</span>`;
      });
    }).join('\n');
  }

  let gitPushAfterCommit = false;

  function showCommitModal(pushAfter) {
    gitPushAfterCommit = !!pushAfter;
    renderWizardModal(`
      <h3>${gitPushAfterCommit ? 'Commit & Push' : 'Git Commit'}</h3>
      <label for="git-commit-msg">Commit message</label>
      <textarea id="git-commit-msg" rows="3" placeholder="Describe your changes..."></textarea>
      <div class="modal-actions">
        <button class="btn-muted" onclick="window._qewCloseWizard()">Cancel</button>
        <button class="btn" id="git-commit-submit">${gitPushAfterCommit ? 'Commit & Push' : 'Commit'}</button>
      </div>
    `);
    document.getElementById('git-commit-msg').focus();
    document.getElementById('git-commit-submit').addEventListener('click', submitCommit);
  }

  // commitFileArgs returns ['--file', name, ...] for the files a commit/amend
  // from the diff view should be scoped to: any files marked reviewed in the
  // changed-files view (intersected with the diff's file list so stale marks
  // don't produce bad pathspecs), plus the currently-open single file (so
  // amending while viewing one file's diff only touches that file). Empty when
  // viewing the whole tree with nothing marked, in which case the commit/amend
  // stages all changes as before.
  function commitFileArgs() {
    const names = new Set();
    (diffReview.fileList || []).forEach(f => {
      if (diffReview.reviewed[f.name]) names.add(f.name);
    });
    if (diffReview.mode === 'diff' && diffReview.selectedFile) {
      names.add(diffReview.selectedFile);
    }
    const args = [];
    names.forEach(name => args.push('--file', name));
    return args;
  }

  async function submitCommit() {
    const msg = document.getElementById('git-commit-msg').value.trim();
    if (!msg) { alert('Commit message is required'); return; }
    if (!currentSession) return;

    const btn = document.getElementById('git-commit-submit');
    btn.disabled = true;
    btn.textContent = 'Committing...';

    try {
      const resp = await apiCall('commit', 'session', [currentSession, '-m', msg, ...commitFileArgs()]);
      if (resp.status === 'error') {
        alert('Commit error: ' + resp.message);
        btn.disabled = false;
        btn.textContent = gitPushAfterCommit ? 'Commit & Push' : 'Commit';
        return;
      }
      if (gitPushAfterCommit) {
        btn.textContent = 'Pushing...';
        const pushResp = await apiCall('push', 'session', [currentSession]);
        if (pushResp.status === 'error') {
          showGitResult('Committed but push failed: ' + pushResp.message);
          return;
        }
        const pushOutput = pushResp.data && pushResp.data.message ? pushResp.data.message : 'Push complete';
        const commitOutput = resp.data && resp.data.message ? resp.data.message : '';
        showGitResult(commitOutput + '\n' + pushOutput);
      } else {
        showGitResult(resp.data && resp.data.message ? resp.data.message : 'Committed');
      }
    } catch (e) {
      alert('Error: ' + e.message);
      btn.disabled = false;
      btn.textContent = gitPushAfterCommit ? 'Commit & Push' : 'Commit';
    }
  }

  // gitAmend stages changes and amends the previous commit, reusing its
  // message (git add; git commit --amend --no-edit). One-click, no message
  // prompt; confirms first because it rewrites the last commit. When files are
  // marked reviewed (or a single file's diff is open), only those are staged
  // and amended; otherwise all changes.
  async function gitAmend() {
    if (!currentSession) return;
    const fileArgs = commitFileArgs();
    const scope = fileArgs.length
      ? `the ${fileArgs.length / 2} selected file(s)`
      : 'all changes';
    if (!confirm(`Stage ${scope} and amend the last commit (keeping its message)?`)) return;
    try {
      const resp = await apiCall('commit', 'session', [currentSession, '--amend', '--no-edit', ...fileArgs]);
      if (resp.status === 'error') { alert('Amend error: ' + resp.message); return; }
      closeWizard();
      showGitResult(resp.data && resp.data.message ? resp.data.message : 'Amended last commit');
    } catch (e) {
      alert('Error: ' + e.message);
    }
  }

  function showBranchModal() {
    if (!currentSession) return;
    renderWizardModal(`
      <h3>Git Branch</h3>
      <label for="git-branch-name">Branch name</label>
      <input id="git-branch-name" type="text" placeholder="feature/my-branch">
      <div class="modal-actions">
        <button class="btn-muted" onclick="window._qewCloseWizard()">Cancel</button>
        <button class="btn" id="git-branch-submit">Create & Switch</button>
      </div>
    `);
    document.getElementById('git-branch-name').focus();
    document.getElementById('git-branch-submit').addEventListener('click', async () => {
      const name = document.getElementById('git-branch-name').value.trim();
      if (!name) { alert('Branch name is required'); return; }
      const btn = document.getElementById('git-branch-submit');
      btn.disabled = true;
      btn.textContent = 'Creating...';
      try {
        const resp = await apiCall('branch', 'session', [currentSession, '--name', name]);
        if (resp.status === 'error') {
          alert('Branch error: ' + resp.message);
          btn.disabled = false;
          btn.textContent = 'Create & Switch';
          return;
        }
        showGitResult(resp.data && resp.data.message ? resp.data.message : 'Branch created');
      } catch (e) {
        alert('Error: ' + e.message);
        btn.disabled = false;
        btn.textContent = 'Create & Switch';
      }
    });
  }

  async function gitPush() {
    if (!currentSession) return;
    renderWizardModal(`
      <h3>Git Push</h3>
      <div class="loading">Pushing...</div>
    `);
    try {
      const resp = await apiCall('push', 'session', [currentSession]);
      if (resp.status === 'error') {
        showGitResult('Push failed: ' + resp.message);
        return;
      }
      showGitResult(resp.data && resp.data.message ? resp.data.message : 'Push complete');
    } catch (e) {
      showGitResult('Error: ' + e.message);
    }
  }

  function showGitResult(output) {
    renderWizardModal(`
      <h3>Result</h3>
      <div class="git-output">${escapeHtml(output)}</div>
      <div class="modal-actions">
        <button class="btn" onclick="window._qewCloseWizard()">OK</button>
      </div>
    `);
  }

  // showOverridePicker opens a keyboard-navigable modal for the per-conversation
  // model (esc-o) or effort (esc-f) override, mirroring the hem TUI's pickers.
  // The native <select> in the header remains for mouse users; this avoids
  // relying on <select>.showPicker() which is unsupported in Firefox/Safari and
  // flaky right after a modal closes (so esc-o/esc-f appeared to do nothing).
  async function showOverridePicker(kind) {
    if (!currentSession) return;
    let options; // [{value, label}], value '' = default
    if (kind === 'effort') {
      options = effortOptions(currentSessionAgent).map(o => ({
        value: o,
        label: o === '' ? `Default (${sessionDefaultEffort || 'agent default'})` : o,
      }));
    } else if (kind === 'context') {
      if (currentSessionAgent !== 'copilot') return; // copilot-only
      options = contextTierOptions(currentSessionAgent).map(o => ({
        value: o,
        label: o === '' ? `Default (${contextTierLabel(sessionDefaultContext) || 'default'})` : contextTierLabel(o),
      }));
    } else {
      renderWizardModal(`
        <div class="cmd-palette" tabindex="-1" role="dialog" aria-modal="true" aria-label="Model override">
          <h3>Model Override</h3>
          <div class="cmd-list"><div class="loading">Loading models…</div></div>
        </div>
      `);
      const sessAtStart = currentSession;
      let models;
      try {
        models = await loadModels(currentSessionMP, currentSessionAgent);
      } catch (error) {
        renderWizardModal(`<h3>Model Override</h3><div class="empty-state">${escapeHtml(`Could not load models: ${error.message}`)}</div>`);
        return;
      }
      if (currentSession !== sessAtStart) return;
      options = [{ value: '', label: `Default (${sessionDefaultModel || 'agent default'})` }]
        .concat(models.map(m => ({ value: m, label: m })));
      if (overrideModel && !models.includes(overrideModel)) {
        options.push({ value: overrideModel, label: `${overrideModel} (current)` });
      }
    }
    const current = kind === 'effort' ? overrideEffort : (kind === 'context' ? overrideContext : overrideModel);
    let cursor = options.findIndex(o => o.value === current);
    if (cursor < 0) cursor = 0;
    overridePicker = { kind, options, cursor };
    renderOverridePicker();
  }

  function renderOverridePicker() {
    if (!overridePicker) return;
    const { kind, options, cursor } = overridePicker;
    const title = kind === 'effort' ? 'Effort Override' : (kind === 'context' ? 'Context Override' : 'Model Override');
    const items = options.map((o, i) => `
      <button class="cmd-item override-item${i === cursor ? ' selected' : ''}" data-idx="${i}">${escapeHtml(o.label)}</button>
    `).join('');
    renderWizardModal(`
      <div class="cmd-palette" tabindex="-1" role="dialog" aria-modal="true" aria-label="${title}">
        <h3>${title}</h3>
        <div class="cmd-list">${items}</div>
        <div class="modal-actions"><button class="btn-muted" onclick="window._qewCloseOverridePicker()">Close (Esc)</button></div>
      </div>
    `);
    const pal = document.querySelector('.cmd-palette');
    if (pal) {
      pal.addEventListener('click', (e) => {
        const btn = e.target.closest('.override-item');
        if (btn) applyOverride(parseInt(btn.dataset.idx, 10));
      });
      pal.focus();
      const sel = pal.querySelector('.override-item.selected');
      if (sel) sel.scrollIntoView({ block: 'nearest' });
    }
  }

  function applyOverride(idx) {
    if (!overridePicker) return;
    const { kind, options } = overridePicker;
    const opt = options[idx];
    if (opt) {
      if (kind === 'effort') overrideEffort = opt.value;
      else if (kind === 'context') overrideContext = opt.value;
      else overrideModel = opt.value;
      // Refresh the header dropdowns so they reflect the chosen override.
      populateOverrideSelects();
    }
    closeOverridePicker(true);
  }

  function closeOverridePicker(focusInput) {
    overridePicker = null;
    closeWizard();
    if (focusInput) {
      const inp = document.getElementById('chat-input');
      if (inp) inp.focus();
    }
  }
  window._qewCloseOverridePicker = function() { closeOverridePicker(true); };

  // handleOverridePickerKey gives the override picker keyboard navigation
  // (j/k/arrows move, Enter applies, Esc closes). Returns true if it handled it.
  function handleOverridePickerKey(e) {
    if (!overridePicker) return false;
    if (e.key === 'Escape') { e.preventDefault(); closeOverridePicker(true); return true; }
    if (e.metaKey || e.altKey) return true; // swallow while open
    if (e.repeat && e.key === 'Enter') return true;
    const n = overridePicker.options.length;
    if (e.key === 'ArrowDown' || e.key === 'j' ||
        (e.ctrlKey && e.key.toLowerCase() === 'j')) {
      overridePicker.cursor = Math.min(n - 1, overridePicker.cursor + 1);
      e.preventDefault(); renderOverridePicker(); return true;
    }
    if (e.key === 'ArrowUp' || e.key === 'k' ||
        (e.ctrlKey && e.key.toLowerCase() === 'k')) {
      overridePicker.cursor = Math.max(0, overridePicker.cursor - 1);
      e.preventDefault(); renderOverridePicker(); return true;
    }
    if (e.key === 'Enter') { e.preventDefault(); applyOverride(overridePicker.cursor); return true; }
    return true; // modal is exclusive; ignore other keys
  }

  // --- Session omnibar (quick switcher) ---
  //
  // A dashboard quick-switcher opened with `o`. Lists all cached sessions
  // (agents) sorted by recency; typing filters by nickname + name; up/down move
  // the selection and Enter opens the highlighted session. Built entirely from
  // the cached dashboard payload (lastDashboardData) — no extra network call.
  function openOmnibar() {
    if (!lastDashboardData || !Array.isArray(lastDashboardData.rows)) return;
    const items = lastDashboardData.rows
      .map(row => ({
        sessionId: row[0] || '',
        name: row[1] || '',
        project: row[2] || '',
        statusRaw: row[3] || '',
        moneypenny: row[4] || '',
        // The dashboard's "Last Activity" column is the timestamp of the
        // latest conversation turn; use it for omnibar recency rather than
        // the preceding "Created" column.
        lastActive: row[6] || '',
        parent: row[7] || '',
        agent: row[8] || '',
        nick: row[9] || '',
      }))
      // Sort by recency (most recent first); undated rows sink to the bottom.
      .sort((a, b) => (Date.parse(b.lastActive) || 0) - (Date.parse(a.lastActive) || 0));
    omnibar = { items, filtered: items, cursor: 0, query: '' };
    renderOmnibar();
  }

  function filterOmnibarItems(items, query) {
    const q = query.trim();
    if (!q) return items;
    // Preserve recency within each group while placing nickname matches ahead
    // of title-only matches, so aliases are the quickest route to a session.
    return items
      .map((item, index) => ({
        item,
        index,
        nickMatch: fuzzyMatch(q, item.nick),
        nameMatch: fuzzyMatch(q, item.name),
      }))
      .filter(match => match.nickMatch || match.nameMatch)
      .sort((a, b) => Number(b.nickMatch) - Number(a.nickMatch) || a.index - b.index)
      .map(match => match.item);
  }

  function renderOmnibar() {
    if (!omnibar) return;
    renderWizardModal(`
      <div class="cmd-palette omni" tabindex="-1" role="dialog" aria-modal="true" aria-label="Switch session">
        <h3>Switch Session</h3>
        <input id="omni-input" type="text" placeholder="Type to filter by nickname or name…"
          autocomplete="off" spellcheck="false" value="${escapeAttr(omnibar.query)}">
        <div class="cmd-list omni-list" id="omni-list"></div>
        <div class="modal-actions"><span style="color:var(--muted);font-size:0.85em;margin-right:auto"><kbd>↑</kbd>/<kbd>↓</kbd> move · <kbd>↵</kbd> open · <kbd>Esc</kbd> close</span><button class="btn-muted" onclick="window._qewCloseOmnibar()">Close</button></div>
      </div>
    `, 'modal-omni');
    updateOmniList();
    const input = document.getElementById('omni-input');
    if (input) {
      input.addEventListener('input', () => {
        omnibar.query = input.value;
        omnibar.filtered = filterOmnibarItems(omnibar.items, input.value);
        omnibar.cursor = 0;
        updateOmniList();
      });
      input.addEventListener('keydown', (e) => {
        if (e.ctrlKey && !e.metaKey && !e.altKey && e.key.toLowerCase() === 'j') {
          e.preventDefault(); e.stopPropagation();
          omnibar.cursor = Math.min(omnibar.filtered.length - 1, omnibar.cursor + 1);
          updateOmniList();
        } else if (e.ctrlKey && !e.metaKey && !e.altKey && e.key.toLowerCase() === 'k') {
          e.preventDefault(); e.stopPropagation();
          omnibar.cursor = Math.max(0, omnibar.cursor - 1);
          updateOmniList();
        } else if (e.key === 'ArrowDown') {
          e.preventDefault(); e.stopPropagation();
          omnibar.cursor = Math.min(omnibar.filtered.length - 1, omnibar.cursor + 1);
          updateOmniList();
        } else if (e.key === 'ArrowUp') {
          e.preventDefault(); e.stopPropagation();
          omnibar.cursor = Math.max(0, omnibar.cursor - 1);
          updateOmniList();
        } else if (e.key === 'Enter') {
          e.preventDefault(); e.stopPropagation();
          omniOpenSelected();
        } else if (e.key === 'Escape') {
          e.preventDefault(); e.stopPropagation();
          closeOmnibar();
        }
      });
      // Focus after layout (renderWizardModal's auto-focus already targets the
      // first input, but call explicitly so the cursor lands reliably).
      requestAnimationFrame(() => { try { input.focus(); } catch (e) {} });
    }
    const list = document.getElementById('omni-list');
    if (list) {
      list.addEventListener('click', (e) => {
        const btn = e.target.closest('[data-omni-idx]');
        if (btn) { omnibar.cursor = parseInt(btn.dataset.omniIdx, 10); omniOpenSelected(); }
      });
    }
  }

  // updateOmniList re-renders only the results list (and selection), leaving the
  // input element — and its focus/caret — untouched.
  function updateOmniList() {
    const list = document.getElementById('omni-list');
    if (!list || !omnibar) return;
    if (omnibar.filtered.length === 0) {
      list.innerHTML = `<div class="empty-state" style="padding:12px">No sessions match</div>`;
      return;
    }
    list.innerHTML = omnibar.filtered.map((it, i) => {
      const display = it.name || (it.sessionId ? it.sessionId.substring(0, 12) : '?');
      const nick = window.jamesAgentFace.render(it.sessionId) +
        (it.nick ? `<span class="session-nick">${escapeHtml(it.nick)}</span> ` : '');
      const sub = [it.agent, it.moneypenny, relativeTime(it.lastActive || '')]
        .filter(Boolean).join(' · ');
      return `<button class="cmd-item omni-item${i === omnibar.cursor ? ' selected' : ''}" data-omni-idx="${i}">
        <span class="omni-main">${nick}${escapeHtml(display)}</span>
        <span class="omni-sub">${escapeHtml(sub)}</span>
      </button>`;
    }).join('');
    const sel = list.querySelector('.omni-item.selected');
    if (sel) sel.scrollIntoView({ block: 'nearest' });
  }

  function omniOpenSelected() {
    if (!omnibar) return;
    const it = omnibar.filtered[omnibar.cursor];
    if (!it) return;
    closeOmnibar();
    openDashEntry({ sessionId: it.sessionId, name: it.name, mp: it.moneypenny, parent: it.parent });
  }

  function closeOmnibar() {
    omnibar = null;
    closeWizard();
  }
  window._qewCloseOmnibar = closeOmnibar;


  // a tree of nodes (slash-delimited paths); each node has an optional
  // title/description and a body. Cmd/Ctrl+Enter saves in the editor; Esc backs
  // out (editor → tree → close).
  async function openMemoryModal() {
    if (!currentSession) return;
    const sid = currentSession;
    const state = { sid, nodes: [], view: 'browse', search: { term: '', results: [], done: false } };

    renderWizardModal(`<h3>Memory</h3><div class="loading">Loading...</div>`, 'modal-mem');
    await loadMemTree();
    if (currentSession !== sid) return;
    renderBrowse();

    async function loadMemTree() {
      try {
        const resp = await apiCall('show', 'memory', [sid]);
        if (resp.status === 'ok' && resp.data) {
          const nodes = Array.isArray(resp.data.nodes) ? resp.data.nodes : [];
          // Prepend a synthetic "(root)" row so the root README is browsable
          // and editable like any other node. Its body travels in resp.data.node.
          const rootDesc = resp.data.node ? (resp.data.node.description || '') : '';
          state.root = resp.data.node || { path: '', body: '' };
          state.nodes = [{ path: '', title: '(root)', description: rootDesc, _root: true }].concat(nodes);
        } else {
          state.nodes = [];
        }
      } catch (e) { state.nodes = []; }
    }

    function nodeRowsHtml(nodes, withIndent) {
      if (!nodes.length) return `<div class="mem-empty">(empty — create the first memory node)</div>`;
      return nodes.map(n => {
        const isRoot = n.path === '';
        const depth = (withIndent && !isRoot) ? (n.path.split('/').length - 1) : 0;
        const leaf = isRoot ? '(root)' : (withIndent ? n.path.split('/').pop() : n.path);
        const desc = n.description || n.title || '';
        return `<div class="mem-node" data-path="${escapeHtml(n.path)}">` +
          `<span class="mem-path" style="padding-left:${depth * 16}px">${escapeHtml(leaf)}</span>` +
          `<span class="mem-desc">${escapeHtml(desc)}</span></div>`;
      }).join('');
    }

    function renderBrowse() {
      state.view = 'browse';
      const listHtml = state.search.done
        ? (state.search.error
            ? `<div class="mem-empty">Search error: ${escapeHtml(state.search.error)}</div>`
            : nodeRowsHtml(state.search.results, false))
        : nodeRowsHtml(state.nodes, true);
      renderWizardModal(`
        <h3>Memory</h3>
        <div class="mem-toolbar">
          <input id="mem-search" type="text" placeholder="Search memory…" value="${escapeHtml(state.search.term)}">
          <button class="btn-muted" id="mem-claims">Claims</button>
          <button class="btn-muted" id="mem-new">New node</button>
        </div>
        ${state.search.done ? `<div class="step-label">Results for "${escapeHtml(state.search.term)}" — Esc-clear search</div>` : ''}
        <div class="mem-tree" id="mem-tree">${listHtml}</div>
        <div class="modal-actions">
          <button class="btn-muted" onclick="window._qewCloseWizard()">Close</button>
        </div>
      `, 'modal-mem');

      const searchBox = document.getElementById('mem-search');
      if (searchBox) {
        searchBox.focus();
        searchBox.addEventListener('keydown', async (e) => {
          if (e.key === 'Enter') {
            e.preventDefault();
            const term = searchBox.value.trim();
            if (!term) { state.search = { term: '', results: [], done: false }; renderBrowse(); return; }
            try {
              const resp = await apiCall('search', 'memory', [sid, term]);
              if (resp.status === 'error') {
                state.search = { term, results: [], done: true, error: resp.message || 'search failed' };
              } else {
                const results = (resp.status === 'ok' && resp.data && Array.isArray(resp.data.results)) ? resp.data.results : [];
                state.search = { term, results, done: true };
              }
            } catch (err) { state.search = { term, results: [], done: true, error: err.message }; }
            renderBrowse();
          } else if (e.key === 'Escape' && state.search.done) {
            e.preventDefault();
            e.stopPropagation();
            state.search = { term: '', results: [], done: false };
            renderBrowse();
          }
        });
      }
      const newBtn = document.getElementById('mem-new');
      if (newBtn) newBtn.addEventListener('click', () => openEditor(null));
      document.getElementById('mem-claims').addEventListener('click', openClaims);
      document.querySelectorAll('#mem-tree .mem-node').forEach(el => {
        el.addEventListener('click', () => openEditor(el.getAttribute('data-path')));
      });
    }

    function openClaims() {
      state.view = 'claims';
      renderWizardModal(`
        <h3>Memory claims</h3>
        <form id="mem-claim-filters" class="mem-toolbar">
          <input id="mem-claim-text" type="search" aria-label="Search claims" placeholder="Search claims…">
          <label><input id="mem-claim-stale" type="checkbox"> Due for review only</label>
          <button class="btn-muted" type="submit">Search</button>
        </form>
        <div class="mem-tree" id="mem-claim-results" aria-live="polite"></div>
        <div class="modal-actions"><button class="btn-muted" id="mem-back">Back</button>
          <button class="btn-muted" onclick="window._qewCloseWizard()">Close</button></div>
      `, 'modal-mem');
      const results = document.getElementById('mem-claim-results');
      const active = () => results.isConnected && currentSession === sid;
      let request = 0;
      let args = [sid];
      document.getElementById('mem-back').addEventListener('click', renderBrowse);
      document.getElementById('mem-claim-filters').addEventListener('submit', event => {
        event.preventDefault();
        const text = document.getElementById('mem-claim-text').value.trim();
        args = [sid];
        if (text) args.push('--text=' + text);
        if (document.getElementById('mem-claim-stale').checked) args.push('--stale');
        loadClaims();
      });

      async function loadClaims(cursor) {
        const serial = ++request;
        if (!cursor) results.textContent = 'Loading claims…';
        try {
          const resp = await apiCall('list', 'memory-claim', cursor ? [...args, '--cursor=' + cursor] : args);
          if (!active() || serial !== request) return;
          if (resp.status !== 'ok' || !Array.isArray(resp.data?.items)) throw new Error(resp.message || 'Invalid claim list');
          results.replaceChildren();
          for (const claim of resp.data.items) {
            const row = document.createElement('button');
            row.type = 'button';
            row.className = 'btn-muted mem-claim-row';
            row.textContent = `${claim.title} · ${claim.path} · ${claim.status}${claim.stale ? ' · Review due' : ''}`;
            row.addEventListener('click', () => showClaim(claim.id, cursor));
            results.append(row);
          }
          if (!resp.data.items.length) results.textContent = 'No matching claims.';
          if (resp.data.next_cursor) {
            const next = document.createElement('button');
            next.type = 'button';
            next.className = 'btn-muted';
            next.textContent = 'Next page';
            next.addEventListener('click', () => loadClaims(resp.data.next_cursor));
            results.append(next);
          }
        } catch (error) {
          if (active() && serial === request) results.textContent = `Could not load claims: ${error.message}`;
        }
      }

      async function showClaim(id, cursor) {
        const serial = ++request;
        try {
          const resp = await apiCall('show', 'memory-claim', [sid, id]);
          if (!active() || serial !== request) return;
          if (resp.status !== 'ok' || !resp.data) throw new Error(resp.message || 'Claim not found');
          const claim = resp.data;
          const details = [
            `${claim.path} · ${claim.kind} · ${claim.status} · ${claim.confidence} confidence · ${claim.importance}`,
            claim.recorded_at && `Recorded: ${claim.recorded_at}`,
            claim.verified_at && `Verified: ${claim.verified_at}`,
            claim.review_after && `Review after: ${claim.review_after}${claim.stale ? ' (due)' : ''}`,
          ].filter(Boolean);
          const references = (entries, format) => (entries || []).map(entry => `<li>${escapeHtml(format(entry))}</li>`).join('');
          results.innerHTML = `
            <button type="button" class="btn-muted" id="mem-claims-back">Back to claims</button>
            <h4>${escapeHtml(claim.title)}</h4><p>${details.map(escapeHtml).join('<br>')}</p>
            <div class="msg-content">${formatContent(claim.body)}</div>
            <h4>Evidence</h4><ul>${references(claim.provenance, p => `${p.method}: ${p.source}${p.timestamp ? ' · ' + p.timestamp : ''}`)}</ul>
            <h4>Related claims</h4><ul>${references(claim.links, l => `${l.relation}: ${l.title || l.target}`)}
            ${references(claim.backlinks, l => `Incoming ${l.relation}: ${l.title || l.target}`)}</ul>
            <small>Claim ID: ${escapeHtml(claim.id)}</small>`;
          const back = document.getElementById('mem-claims-back');
          back.addEventListener('click', () => loadClaims(cursor));
          back.focus();
        } catch (error) {
          if (active() && serial === request) alert(`Could not load claim: ${error.message}`);
        }
      }

      loadClaims();
    }

    async function openEditor(path) {
      // path === null  -> new node (from the "New node" button)
      // path === ''     -> the root README (cached in state.root)
      // path === 'a/b'  -> an existing named node (fetched)
      let node = { path: '', title: '', description: '', body: '' };
      const isNew = path === null || path === undefined;
      const isRoot = path === '';
      if (isRoot) {
        node = state.root || { path: '', body: '' };
      } else if (!isNew) {
        try {
          const resp = await apiCall('show', 'memory', [sid, path]);
          if (resp.status === 'ok' && resp.data && resp.data.node) node = resp.data.node;
          else { alert('Memory error: ' + (resp.message || 'node not found')); return; }
        } catch (e) { alert('Error: ' + e.message); return; }
      }
      if (currentSession !== sid) return;
      state.view = 'editor';
      const title = isNew ? 'New Memory Node' : (isRoot ? 'Edit Root Note' : 'Edit Node');
      const reviewDate = (node.review_after || '').slice(0, 10);
      renderWizardModal(`
        <h3>${title}</h3>
        <label for="mem-f-path">Path (slash-delimited, e.g. project/conventions)</label>
        <input id="mem-f-path" type="text" value="${escapeHtml(node.path)}" ${isNew ? '' : 'readonly'} ${isRoot ? 'placeholder="(root)"' : ''}>
        ${isNew ? '' : `<div class="step-label">Created: ${escapeHtml(node.created_at || 'Unknown')} · Updated: ${escapeHtml(node.updated_at || 'Unknown')}</div>`}
        <label for="mem-f-review">Review after (UTC, optional)</label>
        <input id="mem-f-review" type="date" value="${escapeHtml(reviewDate)}">
        <label for="mem-f-body">Memory note (Markdown; maximum 4000 Unicode characters)</label>
        <textarea id="mem-f-body" placeholder="Keep a concise summary and index of child node paths. Aim for 2000 characters in the root; split larger notes before saving.">${escapeHtml(node.body || '')}</textarea>
        <div class="modal-actions">
          <button class="btn-muted" id="mem-back">Back</button>
          ${(isNew || isRoot) ? '' : '<button class="btn-muted" id="mem-delete">Delete</button>'}
          <button class="btn" id="mem-save">Save</button>
        </div>
      `, 'modal-mem');

      const pathEl = document.getElementById('mem-f-path');
      const bodyEl = document.getElementById('mem-f-body');
      if (isNew && pathEl) pathEl.focus(); else if (bodyEl) bodyEl.focus();

      document.getElementById('mem-back').addEventListener('click', () => renderBrowse());

      const delBtn = document.getElementById('mem-delete');
      if (delBtn) {
        delBtn.addEventListener('click', async () => {
          const p = node.path;
          if (!confirm(`Delete "${p}" and all descendants?`)) return;
          try {
            const resp = await apiCall('delete', 'memory', [sid, p, '--recursive']);
            if (resp.status === 'error') { alert('Memory error: ' + resp.message); return; }
          } catch (e) { alert('Error: ' + e.message); return; }
          await loadMemTree();
          state.search = { term: '', results: [], done: false };
          renderBrowse();
        });
      }

      const saveBtn = document.getElementById('mem-save');
      saveBtn.addEventListener('click', async () => {
        const p = document.getElementById('mem-f-path').value.trim();
        const body = document.getElementById('mem-f-body').value;
        // The root note has an empty path; every other node requires one.
        if (!p && !isRoot) { alert('Path is required.'); return; }
        saveBtn.disabled = true;
        saveBtn.textContent = 'Saving...';
        // sid + path first, then body positional (the README content).
        const date = document.getElementById('mem-f-review').value;
        const args = [sid, p];
        if (date !== reviewDate) args.push('--review-after=' + (date ? date + 'T00:00:00Z' : ''));
        args.push('--', body);
        try {
          const resp = await apiCall('update', 'memory', args);
          if (resp.status === 'error') {
            alert('Memory error: ' + resp.message);
            saveBtn.disabled = false;
            saveBtn.textContent = 'Save';
            return;
          }
        } catch (e) {
          alert('Error: ' + e.message);
          saveBtn.disabled = false;
          saveBtn.textContent = 'Save';
          return;
        }
        await loadMemTree();
        state.search = { term: '', results: [], done: false };
        renderBrowse();
      });
    }
  }

  // --- Passkeys (WebAuthn) ---

  function _b64urlToBuf(s) {
    s = s.replace(/-/g, '+').replace(/_/g, '/');
    while (s.length % 4) s += '=';
    const bin = atob(s);
    const b = new Uint8Array(bin.length);
    for (let i = 0; i < bin.length; i++) b[i] = bin.charCodeAt(i);
    return b.buffer;
  }
  function _bufToB64url(buf) {
    const b = new Uint8Array(buf);
    let s = '';
    for (let i = 0; i < b.length; i++) s += String.fromCharCode(b[i]);
    return btoa(s).replace(/\+/g, '-').replace(/\//g, '_').replace(/=+$/, '');
  }
  const _waHeaders = { 'Content-Type': 'application/json', 'X-Requested-With': 'QewClient' };

  async function registerPasskey() {
    if (!window.PublicKeyCredential) { alert('This browser does not support passkeys.'); return; }
    const label = window.prompt('Name this passkey (e.g. "MacBook", "iPhone"):', 'passkey');
    if (label === null) return;
    try {
      const r = await fetch('/webauthn/register/begin', { method: 'POST', headers: _waHeaders });
      if (!r.ok) throw new Error('Could not start registration');
      const opts = (await r.json()).publicKey;
      opts.challenge = _b64urlToBuf(opts.challenge);
      opts.user.id = _b64urlToBuf(opts.user.id);
      if (opts.excludeCredentials) opts.excludeCredentials.forEach(c => c.id = _b64urlToBuf(c.id));
      const cred = await navigator.credentials.create({ publicKey: opts });
      const body = {
        id: cred.id, rawId: _bufToB64url(cred.rawId), type: cred.type,
        response: {
          attestationObject: _bufToB64url(cred.response.attestationObject),
          clientDataJSON: _bufToB64url(cred.response.clientDataJSON),
        },
      };
      const f = await fetch('/webauthn/register/finish?label=' + encodeURIComponent(label),
        { method: 'POST', headers: _waHeaders, body: JSON.stringify(body) });
      if (!f.ok) throw new Error('Registration failed');
      openPasskeyModal();
    } catch (e) {
      alert('Passkey error: ' + (e.message || e));
    }
  }

  async function deletePasskey(id) {
    if (!confirm('Remove this passkey?')) return;
    try {
      const r = await fetch('/webauthn/credentials/delete',
        { method: 'POST', headers: _waHeaders, body: JSON.stringify({ id }) });
      if (!r.ok) throw new Error('Could not delete');
      openPasskeyModal();
    } catch (e) {
      alert('Error: ' + (e.message || e));
    }
  }
  window._qewDeletePasskey = deletePasskey;

  async function openPasskeyModal() {
    renderWizardModal(`<h3>Passkeys</h3><div class="loading">Loading...</div>`);
    let list = [];
    try {
      const r = await fetch('/webauthn/credentials', { headers: _waHeaders });
      if (r.ok) list = await r.json();
      else throw new Error('Passkeys are not available (no password configured).');
    } catch (e) {
      renderWizardModal(`
        <h3>Passkeys</h3>
        <div class="empty-state">${escapeHtml(e.message || 'Unavailable')}</div>
        <div class="modal-actions"><button class="btn-muted" onclick="window._qewCloseWizard()">Close</button></div>
      `);
      return;
    }
    const rows = (list && list.length)
      ? list.map(c => `
          <div class="passkey-row" style="display:flex;align-items:center;justify-content:space-between;padding:8px 0;border-bottom:1px solid var(--surface2)">
            <span>${escapeHtml(c.label || 'passkey')}<br><span style="color:var(--muted);font-size:0.85em">${new Date(c.createdAt).toLocaleString()}</span></span>
            <button class="btn-muted" onclick="window._qewDeletePasskey('${escapeHtml(c.id)}')">Remove</button>
          </div>`).join('')
      : `<div class="empty-state">No passkeys registered yet.</div>`;
    renderWizardModal(`
      <h3>Passkeys</h3>
      <p style="color:var(--muted);margin-bottom:12px">Register this device so you can sign in without the password.</p>
      ${rows}
      <div class="modal-actions">
        <button class="btn-muted" onclick="window._qewCloseWizard()">Close</button>
        <button class="btn" id="passkey-register-btn">+ Register a passkey</button>
      </div>
    `);
    const rb = document.getElementById('passkey-register-btn');
    if (rb) rb.addEventListener('click', registerPasskey);
  }

  async function createNewSubagent() {
    if (!currentSession) return;
    const parentId = currentSession;
    renderWizardModal('<h3>New Subagent</h3><div class="loading">Loading...</div>');
    try {
      const resp = await apiCall('show', 'session', [parentId]);
      if (resp.status === 'error') {
        throw new Error(resp.message);
      }
      const parent = resp.data || {};
      wizardState = {
        step: 1, moneypennies: [], selectedMP: parent.moneypenny || '',
        currentPath: parent.path || '~', projects: projectsCache,
        copy: false, source: null, sourceId: '', parentId, parentProject: parent.project || '', thresholdDefaultDerived: true,
      };
      if (traitsCache.length === 0) await loadTraitsCache();
      await showWizardStep1();
    } catch (e) {
      renderWizardModal(`<h3>New Subagent</h3><div class="empty-state">Error: ${escapeHtml(e.message)}</div>
        <div class="modal-actions"><button class="btn-muted" onclick="window._qewCloseWizard()">Close</button></div>`);
    }
  }

  async function adoptSession() {
    if (!currentSession) return;
    try {
      const sessAtStart = currentSession;
      const dashboard = await apiCall('dashboard', '', ['--all', '--show-subs']);
      if (currentSession !== sessAtStart) return;
      if (dashboard.status === 'error') throw new Error(dashboard.message);

      const sessions = (dashboard.data && dashboard.data.rows ? dashboard.data.rows : [])
        .map(row => ({
          id: row[0] || '',
          name: (row[1] || '').replace(/^↳\s*/, ''),
          moneypenny: row[4] || '',
          parentID: row[7] || '',
        }));
      const parentsByID = new Map(sessions.map(session => [session.id, session.parentID]));
      const isDescendant = (sessionID) => {
        const visited = new Set();
        for (let parentID = parentsByID.get(sessionID); parentID && !visited.has(parentID); parentID = parentsByID.get(parentID)) {
          if (parentID === sessAtStart) return true;
          visited.add(parentID);
        }
        return false;
      };
      const parents = sessions.filter(session => session.id && session.id !== sessAtStart &&
        !isDescendant(session.id) && (!currentSessionMP || session.moneypenny === currentSessionMP));

      if (parents.length === 0) {
        renderWizardModal(`
          <h3>Make Subsession</h3>
          <div class="empty-state">No other sessions are available on this Moneypenny.</div>
          <div class="modal-actions"><button class="btn-muted" id="adopt-cancel">Close</button></div>`);
        document.getElementById('adopt-cancel').addEventListener('click', closeWizard);
        return;
      }

      const options = parents.map(session =>
        `<option value="${escapeAttr(session.id)}">${escapeHtml(session.name || session.id)} (${escapeHtml(session.id.substring(0, 12))})</option>`).join('');
      renderWizardModal(`
        <h3>Make Subsession</h3>
        <p style="color:var(--muted);margin-bottom:12px">Choose the parent session.</p>
        <select id="adopt-parent" style="width:100%">${options}</select>
        <div class="modal-actions">
          <button class="btn-muted" id="adopt-cancel">Cancel</button>
          <button class="btn" id="adopt-confirm">Make Subsession</button>
        </div>`);
      document.getElementById('adopt-cancel').addEventListener('click', closeWizard);
      document.getElementById('adopt-confirm').addEventListener('click', async () => {
        const parentID = document.getElementById('adopt-parent').value;
        try {
          const resp = await apiCall('adopt', 'session', [sessAtStart, '--parent', parentID]);
          if (resp.status === 'error') throw new Error(resp.message);
          closeWizard();
          await loadDashboard();
          await loadChat();
        } catch (err) {
          alert('Error: ' + err.message);
        }
      });
    } catch (err) {
      alert('Error: ' + err.message);
    }
  }

  async function promoteSession() {
    if (!currentSession) return;
    if (!window.confirm('Make this subsession top-level? Its own subsessions will remain attached.')) return;
    try {
      const resp = await apiCall('promote', 'session', [currentSession]);
      if (resp.status === 'error') throw new Error(resp.message);
      await loadDashboard();
      await loadChat();
    } catch (err) {
      alert('Error: ' + err.message);
    }
  }

  // openSchedulesModal lists the session's pending scheduled tasks and lets the
  // user create new ones or delete existing ones. Mirrors the hem TUI schedule
  // picker (chat.go), backed by the `list schedule` / `schedule session` /
  // `cancel schedule` commands. Opened with `h` in the chat command palette.
  async function openSchedulesModal() {
    if (!currentSession) return;
    const sid = currentSession;

    renderWizardModal(`<h3>⏰ Scheduled Tasks</h3><div class="loading">Loading…</div>`, 'modal-mem');
    await renderList();

    async function loadSchedules() {
      try {
        const resp = await apiCall('list', 'schedule', ['--session-id', sid]);
        if (resp.status === 'ok' && resp.data) {
          // Prefer the exact structured schedules (full untruncated prompt,
          // cron, channel) so the edit form can prefill accurately.
          if (Array.isArray(resp.data.schedules)) {
            return resp.data.schedules.map(s => ({
              id: s.id, status: s.status, scheduledAt: s.scheduled_at,
              prompt: s.prompt || '', cron: s.cron_expr || '',
              channelId: s.reply_channel_id || 0, markReady: !!s.mark_ready,
            }));
          }
          if (Array.isArray(resp.data.rows)) {
            return resp.data.rows.map(r => ({
              id: r[0], status: r[1], scheduledAt: r[2], prompt: r[3], cron: r[4] || '', channelId: 0,
            }));
          }
        }
      } catch (e) { /* ignore */ }
      return [];
    }

    async function loadScheduleChannels() {
      try {
        const resp = await apiCall('list', 'channel', ['--session-id', sid]);
        if (resp.status === 'error') {
          alert(resp.message);
          return [];
        }
        if (resp.status === 'ok' && resp.data && Array.isArray(resp.data.rows)) {
          return resp.data.rows.map(r => ({
            id: r[0], provider: r[1], label: r[2], targetId: r[3],
          }));
        }
      } catch (e) { alert('Error: ' + e.message); }
      return [];
    }

    async function renderList() {
      const all = await loadSchedules();
      if (currentSession !== sid) return;
      const pending = all.filter(s => s.status === 'pending');
      lastSchedules = pending;
      syncSchedulesToggle(pending);
      const rowsHtml = pending.length
        ? pending.map((s, i) => `
            <div class="sched-row">
              <div class="sched-info">
                <span class="sched-when">⏰ ${escapeHtml(formatScheduleTime(s.scheduledAt))}${s.cron ? ` <span class="sched-cron">↻ ${escapeHtml(s.cron)}</span>` : ''}</span>
                <span class="sched-prompt">${escapeHtml(s.prompt)}</span>
              </div>
              <div class="sched-actions">
                <button class="btn-muted sched-edit" data-idx="${i}">Edit</button>
                <button class="btn-muted sched-del" data-id="${escapeAttr(String(s.id))}">Delete</button>
              </div>
            </div>`).join('')
        : `<div class="mem-empty">(no scheduled tasks)</div>`;
      renderWizardModal(`
        <h3>⏰ Scheduled Tasks</h3>
        <div class="sched-list">${rowsHtml}</div>
        <div class="modal-actions">
          <button class="btn-muted" onclick="window._qewCloseWizard()">Close</button>
          <button class="btn" id="sched-new">+ New task</button>
        </div>
      `, 'modal-mem');
      const newBtn = document.getElementById('sched-new');
      if (newBtn) newBtn.addEventListener('click', () => renderForm());
      document.querySelectorAll('.sched-edit').forEach(btn => {
        btn.addEventListener('click', () => {
          const idx = parseInt(btn.dataset.idx, 10);
          renderForm(pending[idx]);
        });
      });
      document.querySelectorAll('.sched-del').forEach(btn => {
        btn.addEventListener('click', async () => {
          const id = btn.dataset.id;
          if (!confirm('Delete this scheduled task?')) return;
          btn.disabled = true;
          try {
            const resp = await apiCall('cancel', 'schedule', [id, '--session-id', sid]);
            if (resp.status === 'error') { alert('Delete error: ' + resp.message); btn.disabled = false; return; }
          } catch (e) { alert('Error: ' + e.message); btn.disabled = false; return; }
          await renderList();
        });
      });
    }

    // renderForm shows the create/edit form. Pass an existing schedule object to
    // edit it in place (prefilled); omit it to create a new task.
    async function renderForm(editSched) {
      const editing = !!editSched;
      const heading = editing ? 'Edit Scheduled Task' : 'New Scheduled Task';
      renderWizardModal(`<h3>${heading}</h3><div class="loading">Loading…</div>`, 'modal-mem');
      const channels = await loadScheduleChannels();
      if (currentSession !== sid) return;
      const curChannel = editing ? String(editSched.channelId || '') : '';
      const channelSelect = channels.length ? `
        <label for="sched-channel">Channel (optional)</label>
        <select id="sched-channel">
          <option value="">(no channel)</option>
          ${channels.map(c => {
            const label = c.label || c.targetId || c.id;
            const sel = String(c.id) === curChannel ? ' selected' : '';
            return `<option value="${escapeAttr(String(c.id))}"${sel}>${escapeHtml(`${c.provider}: ${label}`)}</option>`;
          }).join('')}
        </select>` : '';
      const atVal = editing ? isoToScheduleLocal(editSched.scheduledAt) : defaultScheduleLocal();
      renderWizardModal(`
        <h3>${heading}</h3>
        <label for="sched-at">When</label>
        <input id="sched-at" type="datetime-local" value="${escapeAttr(atVal)}">
        <label for="sched-cron">Repeat (cron, optional)</label>
        <input id="sched-cron" type="text" placeholder="e.g. 0 9 * * *  (every day at 09:00)" value="${editing ? escapeAttr(editSched.cron || '') : ''}">
        <label class="check-label"><input id="sched-mark-ready" type="checkbox"${editing && editSched.markReady ? ' checked' : ''}> Mark result Ready when the agent finishes</label>
        ${channelSelect}
        <label for="sched-prompt">Prompt</label>
        <textarea id="sched-prompt" rows="4" placeholder="What should the agent do?">${editing ? escapeHtml(editSched.prompt || '') : ''}</textarea>
        <div class="modal-actions">
          <button class="btn-muted" id="sched-back">Back</button>
          <button class="btn" id="sched-create">${editing ? 'Save' : 'Create'}</button>
        </div>
      `, 'modal-mem');
      document.getElementById('sched-back').addEventListener('click', () => renderList());
      document.getElementById('sched-create').addEventListener('click', () => saveSchedule(editing ? editSched : null));
    }

    async function saveSchedule(editSched) {
      const editing = !!editSched;
      const atLocal = document.getElementById('sched-at').value;
      const cron = document.getElementById('sched-cron').value.trim();
      const prompt = document.getElementById('sched-prompt').value.trim();
      if (!atLocal) { alert('Please pick a date/time.'); return; }
      if (!prompt) { alert('A prompt is required.'); return; }
      const d = new Date(atLocal);
      if (isNaN(d.getTime())) { alert('Invalid date/time.'); return; }
      const iso = d.toISOString();
      const btn = document.getElementById('sched-create');
      const restore = editing ? 'Save' : 'Create';
      btn.disabled = true;
      btn.textContent = editing ? 'Saving…' : 'Creating…';
      const channelEl = document.getElementById('sched-channel');
      const channelVal = channelEl ? channelEl.value : '';
      const markReady = document.getElementById('sched-mark-ready').checked;
      let verb, noun, args;
      if (editing) {
        // Edit in place; pass all fields so cron/channel can be changed or
        // cleared ("" cron and 0 channel clear on the server).
        verb = 'edit'; noun = 'schedule';
        args = [String(editSched.id), '--session-id', sid, '--at', iso, '--cron', cron, '--channel', channelVal || '0', '--mark-ready=' + markReady, '--prompt', prompt];
      } else {
        verb = 'schedule'; noun = 'session';
        args = [sid, '--at', iso];
        if (cron) args.push('--cron', cron);
        if (channelVal) args.push('--channel', channelVal);
        if (markReady) args.push('--mark-ready');
        args.push('--prompt', prompt);
      }
      try {
        const resp = await apiCall(verb, noun, args);
        if (resp.status === 'error') {
          alert('Schedule error: ' + resp.message);
          btn.disabled = false; btn.textContent = restore;
          return;
        }
      } catch (e) {
        alert('Error: ' + e.message);
        btn.disabled = false; btn.textContent = restore;
        return;
      }
      await renderList();
      lastChatHTML = '';
      loadChat();
    }
  }

  // openChannelsModal manages the external communication channels bound to the
  // current session. Backed by the `list/create/search/enable/disable/delete channel`
  // hem commands exposed through /api.
  async function openChannelsModal() {
    if (!currentSession) return;
    const sid = currentSession;

    renderWizardModal(`<h3>📣 Channels</h3><div class="loading">Loading…</div>`, 'modal-mem');
    await renderList();

    async function loadChannels() {
      try {
        const resp = await apiCall('list', 'channel', ['--session-id', sid]);
        if (resp.status === 'error') {
          alert(resp.message);
          return [];
        }
        if (resp.status === 'ok' && resp.data && Array.isArray(resp.data.rows)) {
          return resp.data.rows.map(r => ({
            id: r[0], provider: r[1], label: r[2], targetId: r[3],
            enabled: r[4] === 'yes',
            mention: (r[5] && r[5] !== '' ? String(r[5]).replace(/^@/, '') : ''),
            allowAnyone: r[6] === 'anyone',
            error: r[7] || '',
          }));
        }
      } catch (e) { alert('Error: ' + e.message); }
      return [];
    }

    async function loadProviders() {
      try {
        const resp = await apiCall('list', 'channel-provider', ['--session-id', sid]);
        if (resp.status === 'error') {
          alert(resp.message);
          return [];
        }
        if (resp.status === 'ok' && resp.data && Array.isArray(resp.data.rows)) {
          return resp.data.rows.map(r => ({
            name: r[0], search: r[1] === 'yes', byId: r[2] === 'yes',
          }));
        }
      } catch (e) { alert('Error: ' + e.message); }
      return [];
    }

    async function renderList() {
      const channels = await loadChannels();
      if (currentSession !== sid) return;
      const rowsHtml = channels.length
        ? channels.map(c => `
            <div class="sched-row">
              <div class="sched-info">
                <span class="sched-when">${escapeHtml(c.provider)}: ${escapeHtml(c.label || '(no label)')} <span style="color:var(--muted)">(${escapeHtml(c.enabled ? 'enabled' : 'disabled')})</span></span>
                <span class="sched-prompt" title="${escapeAttr(String(c.targetId || ''))}">${escapeHtml(c.targetId || '')}</span>
                <span style="color:var(--muted);font-size:0.85em">Mention: ${c.mention ? escapeHtml('@' + c.mention) : '(any)'} · Senders: ${c.allowAnyone ? 'anyone' : 'owner only'}</span>
                ${c.error ? `<span style="color:var(--danger);font-size:0.85em">${escapeHtml(c.error)}</span>` : ''}
              </div>
              <button class="btn-muted chan-edit" data-id="${escapeAttr(String(c.id))}">Edit</button>
              <button class="btn-muted chan-toggle" data-id="${escapeAttr(String(c.id))}" data-enabled="${c.enabled ? 'yes' : 'no'}">${c.enabled ? 'Disable' : 'Enable'}</button>
              <button class="btn-muted chan-del" data-id="${escapeAttr(String(c.id))}">Delete</button>
            </div>`).join('')
        : `<div class="mem-empty">(no channels)</div>`;
      renderWizardModal(`
        <h3>📣 Channels</h3>
        <div class="sched-list">${rowsHtml}</div>
        <div class="modal-actions">
          <button class="btn-muted" onclick="window._qewCloseWizard()">Close</button>
          <button class="btn" id="chan-add">+ Add channel</button>
        </div>
      `, 'modal-mem');
      const addBtn = document.getElementById('chan-add');
      if (addBtn) addBtn.addEventListener('click', () => renderProviderStep());
      document.querySelectorAll('.chan-edit').forEach(btn => {
        btn.addEventListener('click', () => {
          const c = channels.find(x => String(x.id) === String(btn.dataset.id));
          if (c) renderEditStep(c);
        });
      });
      document.querySelectorAll('.chan-toggle').forEach(btn => {
        btn.addEventListener('click', async () => {
          const id = btn.dataset.id;
          const verb = btn.dataset.enabled === 'yes' ? 'disable' : 'enable';
          btn.disabled = true;
          try {
            const resp = await apiCall(verb, 'channel', [id, '--session-id', sid]);
            if (resp.status === 'error') { alert(resp.message); btn.disabled = false; return; }
          } catch (e) { alert('Error: ' + e.message); btn.disabled = false; return; }
          await renderList();
        });
      });
      document.querySelectorAll('.chan-del').forEach(btn => {
        btn.addEventListener('click', async () => {
          const id = btn.dataset.id;
          if (!confirm('Delete this channel?')) return;
          btn.disabled = true;
          try {
            const resp = await apiCall('delete', 'channel', [id, '--session-id', sid]);
            if (resp.status === 'error') { alert(resp.message); btn.disabled = false; return; }
          } catch (e) { alert('Error: ' + e.message); btn.disabled = false; return; }
          await renderList();
        });
      });
    }

    async function renderProviderStep() {
      renderWizardModal(`<h3>Add Channel</h3><div class="loading">Loading providers…</div>`, 'modal-mem');
      const providers = await loadProviders();
      if (currentSession !== sid) return;
      const rowsHtml = providers.length
        ? providers.map(p => `
            <button class="cmd-item chan-provider" data-provider="${escapeAttr(p.name)}">
              ${escapeHtml(p.name)} <span style="color:var(--muted);margin-left:auto">Search: ${p.search ? 'yes' : 'no'} · By-ID: ${p.byId ? 'yes' : 'no'}</span>
            </button>`).join('')
        : `<div class="mem-empty">(no channel providers)</div>`;
      renderWizardModal(`
        <h3>Add Channel</h3>
        <label>Provider</label>
        <div class="cmd-list">${rowsHtml}</div>
        <div class="modal-actions">
          <button class="btn-muted" id="chan-back">Back</button>
        </div>
      `, 'modal-mem');
      document.getElementById('chan-back').addEventListener('click', () => renderList());
      document.querySelectorAll('.chan-provider').forEach(btn => {
        btn.addEventListener('click', () => {
          const provider = providers.find(p => p.name === btn.dataset.provider);
          if (provider) renderMethodStep(provider);
        });
      });
    }

    function renderMethodStep(provider) {
      if (provider.search && !provider.byId) { renderSearchStep(provider, null, '', false); return; }
      if (!provider.search && provider.byId) { renderByIdStep(provider, false); return; }
      if (!provider.search && !provider.byId) {
        renderWizardModal(`
          <h3>Add Channel</h3>
          <div class="mem-empty">Provider "${escapeHtml(provider.name)}" has no available selection methods.</div>
          <div class="modal-actions">
            <button class="btn-muted" id="chan-provider-back">Back</button>
          </div>
        `, 'modal-mem');
        document.getElementById('chan-provider-back').addEventListener('click', () => renderProviderStep());
        return;
      }
      renderWizardModal(`
        <h3>Add Channel</h3>
        <label>${escapeHtml(provider.name)} selection method</label>
        <div class="cmd-list">
          <button class="cmd-item" id="chan-method-search">Search</button>
          <button class="cmd-item" id="chan-method-id">Provide ID</button>
        </div>
        <div class="modal-actions">
          <button class="btn-muted" id="chan-provider-back">Back</button>
        </div>
      `, 'modal-mem');
      document.getElementById('chan-provider-back').addEventListener('click', () => renderProviderStep());
      document.getElementById('chan-method-search').addEventListener('click', () => renderSearchStep(provider, null, '', true));
      document.getElementById('chan-method-id').addEventListener('click', () => renderByIdStep(provider, true));
    }

    function renderSearchStep(provider, results, query, backToMethods) {
      const resultRows = results && results.length
        ? results.map(t => `
            <button class="cmd-item chan-target" data-id="${escapeAttr(String(t.id))}" data-label="${escapeAttr(String(t.label || ''))}">
              <span>${escapeHtml(t.label || t.id)}</span>
              <span style="color:var(--muted);margin-left:auto">${escapeHtml(t.detail || t.id)}</span>
            </button>`).join('')
        : (query ? `<div class="mem-empty">(no targets found)</div>` : '');
      renderWizardModal(`
        <h3>Add ${escapeHtml(provider.name)} Channel</h3>
        <label for="chan-query">Search</label>
        <div style="display:flex;gap:8px">
          <input id="chan-query" type="text" value="${escapeAttr(query || '')}" placeholder="Search chats or channels">
          <button class="btn" id="chan-search" style="flex:0 0 auto">Search</button>
        </div>
        <div class="cmd-list" style="margin-top:12px">${resultRows}</div>
        <div class="modal-actions">
          <button class="btn-muted" id="chan-method-back">Back</button>
        </div>
      `, 'modal-mem');
      const input = document.getElementById('chan-query');
      const runSearch = async () => {
        const q = input.value.trim();
        if (!q) { alert('Search text is required.'); return; }
        const btn = document.getElementById('chan-search');
        btn.disabled = true; btn.textContent = 'Searching…';
        try {
          const resp = await apiCall('search', 'channel', ['--provider', provider.name, '--query', q, '--session-id', sid]);
          if (resp.status === 'error') { alert(resp.message); btn.disabled = false; btn.textContent = 'Search'; return; }
          const targets = (resp.data && Array.isArray(resp.data.rows))
            ? resp.data.rows.map(r => ({ id: r[0], label: r[1], detail: r[2] }))
            : [];
          renderSearchStep(provider, targets, q, backToMethods);
        } catch (e) {
          alert('Error: ' + e.message);
          btn.disabled = false; btn.textContent = 'Search';
        }
      };
      document.getElementById('chan-search').addEventListener('click', runSearch);
      input.addEventListener('keydown', e => {
        if (e.key === 'Enter') { e.preventDefault(); runSearch(); }
      });
      document.getElementById('chan-method-back').addEventListener('click', () => {
        if (backToMethods) renderMethodStep(provider); else renderProviderStep();
      });
      document.querySelectorAll('.chan-target').forEach(btn => {
        btn.addEventListener('click', () => renderGatingStep(provider, btn.dataset.id, btn.dataset.label, () => renderSearchStep(provider, results, query, backToMethods)));
      });
    }

    // renderGatingStep collects the optional @mention gate and sender policy
    // before binding a new channel.
    function renderGatingStep(provider, targetId, label, back) {
      renderWizardModal(`
        <h3>Add ${escapeHtml(provider.name)} Channel</h3>
        <label for="chan-mention">Reply to @mention (optional)</label>
        <input id="chan-mention" type="text" value="${escapeAttr(currentSessionNick || '')}" placeholder="e.g. james — blank forwards all messages">
        <div style="font-size:0.8em;color:var(--muted);margin:-4px 0 8px">${currentSessionNick ? 'Defaulted to this session\u2019s nick. ' : ''}Blank forwards all messages.</div>
        <label style="display:flex;align-items:center;gap:8px;margin-top:12px">
          <input id="chan-allow-anyone" type="checkbox">
          Accept messages from anyone (default: only me)
        </label>
        <div class="modal-actions">
          <button class="btn-muted" id="chan-gating-back">Back</button>
          <button class="btn" id="chan-gating-create">Create</button>
        </div>
      `, 'modal-mem');
      document.getElementById('chan-gating-back').addEventListener('click', back);
      document.getElementById('chan-gating-create').addEventListener('click', () => {
        const mention = document.getElementById('chan-mention').value.trim();
        const allowAnyone = document.getElementById('chan-allow-anyone').checked;
        createChannel(provider, targetId, label, mention, allowAnyone);
      });
    }

    // renderEditStep updates an existing channel's mention gate and sender policy.
    function renderEditStep(c) {
      renderWizardModal(`
        <h3>Edit Channel</h3>
        <div style="color:var(--muted);margin-bottom:8px">${escapeHtml(c.provider)}: ${escapeHtml(c.label || c.targetId)}</div>
        <label for="chan-mention">Reply to @mention (optional)</label>
        <input id="chan-mention" type="text" value="${escapeAttr(c.mention || '')}" placeholder="e.g. james — blank forwards all messages">
        <label style="display:flex;align-items:center;gap:8px;margin-top:12px">
          <input id="chan-allow-anyone" type="checkbox" ${c.allowAnyone ? 'checked' : ''}>
          Accept messages from anyone (default: only me)
        </label>
        <div class="modal-actions">
          <button class="btn-muted" id="chan-edit-back">Back</button>
          <button class="btn" id="chan-edit-save">Save</button>
        </div>
      `, 'modal-mem');
      document.getElementById('chan-edit-back').addEventListener('click', () => renderList());
      document.getElementById('chan-edit-save').addEventListener('click', async () => {
        const mention = document.getElementById('chan-mention').value.trim();
        const allowAnyone = document.getElementById('chan-allow-anyone').checked;
        const args = [String(c.id), '--session-id', sid, '--mention', mention];
        args.push(allowAnyone ? '--allow-anyone' : '--owner-only');
        const btn = document.getElementById('chan-edit-save');
        btn.disabled = true;
        try {
          const resp = await apiCall('set', 'channel', args);
          if (resp.status === 'error') { alert(resp.message); btn.disabled = false; return; }
        } catch (e) { alert('Error: ' + e.message); btn.disabled = false; return; }
        await renderList();
      });
    }

    function renderByIdStep(provider, backToMethods) {
      renderWizardModal(`
        <h3>Add ${escapeHtml(provider.name)} Channel</h3>
        <label for="chan-target-id">Target ID</label>
        <input id="chan-target-id" type="text" placeholder="External channel/chat id">
        <label for="chan-label">Label (optional)</label>
        <input id="chan-label" type="text" placeholder="Friendly name">
        <div class="modal-actions">
          <button class="btn-muted" id="chan-method-back">Back</button>
          <button class="btn" id="chan-create">Create</button>
        </div>
      `, 'modal-mem');
      document.getElementById('chan-method-back').addEventListener('click', () => {
        if (backToMethods) renderMethodStep(provider); else renderProviderStep();
      });
      document.getElementById('chan-create').addEventListener('click', () => {
        const targetId = document.getElementById('chan-target-id').value.trim();
        const label = document.getElementById('chan-label').value.trim();
        if (!targetId) { alert('Target ID is required.'); return; }
        renderGatingStep(provider, targetId, label, () => renderByIdStep(provider, backToMethods));
      });
    }

    async function createChannel(provider, targetId, label, mention, allowAnyone) {
      const args = ['--session-id', sid, '--provider', provider.name, '--target-id', targetId];
      if (label) args.push('--label', label);
      // Always send --mention (even empty) so a cleared field forwards all
      // messages instead of the backend re-defaulting the gate to the nick.
      args.push('--mention', mention);
      if (allowAnyone) args.push('--allow-anyone');
      const btn = document.getElementById('chan-gating-create') || document.getElementById('chan-create') || document.querySelector('.chan-target:focus');
      if (btn) btn.disabled = true;
      try {
        const resp = await apiCall('create', 'channel', args);
        if (resp.status === 'error') { alert(resp.message); if (btn) btn.disabled = false; return; }
      } catch (e) { alert('Error: ' + e.message); if (btn) btn.disabled = false; return; }
      await renderList();
    }
  }

  async function stopSession() {
    if (!currentSession) return;
    try {
      const resp = await apiCall('stop', 'session', [currentSession]);
      if (resp.status === 'error') {
        alert('Stop error: ' + resp.message);
        return;
      }
      lastChatHTML = '';
      await loadChat();
    } catch (e) {
      alert('Error: ' + e.message);
    }
  }

  async function compactSession() {
    if (!currentSession) return;
    try {
      const resp = await apiCall('compact', 'session', [currentSession]);
      if (resp.status === 'error') {
        alert('Compaction error: ' + resp.message);
        return;
      }
      lastChatHTML = '';
      await loadChat();
    } catch (e) {
      alert('Error: ' + e.message);
    }
  }

  async function distillSession() {
    if (!currentSession) return;
    try {
      const resp = await apiCall('distillate', 'session', [currentSession]);
      if (resp.status === 'error') {
        alert('Distillation error: ' + resp.message);
        return;
      }
      lastChatHTML = '';
      await loadChat();
    } catch (e) {
      alert('Error: ' + e.message);
    }
  }

  async function completeSession(sessionId) {
    const sid = sessionId || currentSession;
    if (!sid) return;
    try {
      const resp = await apiCall('complete', 'session', [sid]);
      if (resp.status === 'error') {
        alert('Complete error: ' + resp.message);
        return;
      }
      if (sid === currentSession) closeChat();
      else loadDashboard();
    } catch (e) {
      alert('Error: ' + e.message);
    }
  }

  // markReady marks a session as "ready" (unread) so it resurfaces in the Ready
  // group, mirroring the TUI `u` binding. Pure hem-store flag — no moneypenny call.
  async function markReady(sessionId) {
    const sid = sessionId || currentSession;
    if (!sid) return;
    try {
      const resp = await apiCall('mark', 'session', [sid]);
      if (resp.status === 'error') {
        alert('Mark ready error: ' + resp.message);
        return;
      }
      if (sid === currentSession) closeChat();
      else loadDashboard();
    } catch (e) {
      alert('Error: ' + e.message);
    }
  }

  window._qewCommitFromDiff = function() { showCommitModal(false); };
  window._qewCommitAndPush = function() { showCommitModal(true); };
  window._qewAmend = gitAmend;
  window._qewDiffSendStep = showSendCommentsStep;
  window._qewDiffBackToReview = renderDiffView;
  window._qewDiffSubmitReview = submitReview;
  window._qewDiffSaveComment = saveComment;
  window._qewDiffRemoveComment = removeComment;
  window._qewDiffCancelComment = cancelComment;
  window._qewDiffEditComment = openCommentEditor;
  window._qewDiffShowFiles = showFilesView;
  window._qewDiffShowAll = showAllDiff;
  window._qewBackToLog = function() {
    // Warn before discarding unsent commit comments (Back navigates away).
    if (Object.keys(diffReview.comments).length > 0 &&
        !confirm('Discard unsent comments and return to the log?')) {
      return;
    }
    showGitLog();
  };

  // --- Session Edit & Delete ---

  async function showEditSessionModal(sessionId) {
    const sid = sessionId || currentSession;
    if (!sid) return;
    // Render the loading modal immediately (before any await) so opening from
    // a closed command palette never leaves a gap with no modal showing.
    renderWizardModal(`
      <h3>Edit Session</h3>
      <div class="loading">Loading...</div>
    `);
    if (traitsCache.length === 0) await loadTraitsCache();
    try {
      const resp = await apiCall('show', 'session', [sid]);
      if (resp.status === 'error') {
        renderWizardModal(`<h3>Edit Session</h3><div class="empty-state">Error: ${escapeHtml(resp.message)}</div>
          <div class="modal-actions"><button class="btn-muted" onclick="window._qewCloseWizard()">Close</button></div>`);
        return;
      }
      const s = resp.data || {};
      const selectedTraits = Array.isArray(s.traits) ? s.traits : [];
      let thresholdDefaultDerived = !s.compaction_threshold_tokens ||
        s.compaction_threshold_tokens === defaultCompactionThreshold(s.context_tier || '');
      const projectOpts = projectsCache.filter(p => p.status !== 'done')
        .map(p => `<option value="${escapeAttr(p.name)}"${p.name === (s.project || '') ? ' selected' : ''}>${escapeHtml(p.name)}</option>`).join('');

      renderWizardModal(`
        <h3>Edit Session</h3>
        <div style="font-size:0.85em;color:var(--muted);margin-bottom:8px">
          🕴️ ${escapeHtml(s.agent || 'copilot')} &nbsp; 📡 ${escapeHtml(s.moneypenny || '')}
        </div>
        <label for="es-name">Name</label>
        <input id="es-name" type="text" value="${escapeAttr(s.name || '')}">
        <label for="es-nick">Nick</label>
        <input id="es-nick" type="text" value="${escapeAttr(s.nick || '')}" placeholder="short alias (optional)">
        <label for="es-path">Path 📂</label>
        <input id="es-path" type="text" value="${escapeAttr(s.path || '')}">
        <div style="font-size:0.8em;color:var(--muted);margin:-4px 0 8px">Only repoints James to the folder — move the folder yourself first. The moneypenny rejects a path that doesn't exist.</div>
        <label for="es-project">Project</label>
        <select id="es-project"><option value="">(none)</option>${projectOpts}</select>
        <label for="es-model">Model</label>
        <select id="es-model"><option value="">(loading…)</option></select>
        <label for="es-effort">Effort</label>
        <select id="es-effort">${effortOptionsHtml(s.agent || 'copilot', s.effort || '')}</select>
        ${(s.agent || 'copilot') === 'copilot' ? `<label for="es-context">Context</label>
        <select id="es-context">${contextTierOptionsHtml(s.agent || 'copilot', s.context_tier || '')}</select>` : ''}
        <label for="es-sysprompt">System Prompt</label>
        <textarea id="es-sysprompt" rows="6">${escapeHtml(s.system_prompt || '')}</textarea>
        <label for="es-env">Environment (NAME=VALUE per line)</label>
        <textarea id="es-env" rows="3" placeholder="PLAYWRIGHT_MCP_EXTENSION_TOKEN=value">${escapeHtml(Object.entries(s.environment || {}).filter(([name]) => !name.startsWith('JAMES_HEM_')).sort(([a], [b]) => a.localeCompare(b)).map(([name, value]) => name + '=' + value).join('\n'))}</textarea>
        <div class="toggle-row">
          <input type="checkbox" id="es-yolo" ${s.yolo ? 'checked' : ''}>
          <label for="es-yolo" style="margin:0;color:var(--text)">License to Kill</label>
        </div>
        ${gadgetCapabilities.render('es', s.gadget_capabilities)}
        <label for="es-compaction">Compaction</label>
        <select id="es-compaction">
          <option value="agent"${(s.compaction_mode || 'agent') === 'agent' ? ' selected' : ''}>Agent (rely on the agent's own compaction)</option>
          <option value="custom"${(s.compaction_mode || 'agent') === 'custom' ? ' selected' : ''}>Custom (distill to memory, then summarize)</option>
        </select>
        <label for="es-compaction-threshold" id="es-compaction-threshold-label">Custom compaction threshold</label>
        <div id="es-compaction-threshold-control" style="display:flex;align-items:center;gap:8px"><input id="es-compaction-threshold" type="number" min="${COMPACTION_THRESHOLD_MIN}" max="${COMPACTION_THRESHOLD_MAX}" step="0.001" value="${effectiveCompactionThreshold(s.compaction_threshold_tokens, s.context_tier || '')}"><span>k tokens</span></div>
        ${traitsCache.length ? `<label>Traits</label><div id="es-traits" style="display:flex;flex-direction:column;gap:4px">` +
          traitsCache.map(t => `<div class="toggle-row"><input type="checkbox" class="es-trait" id="es-trait-${escapeAttr(t.id)}" value="${escapeAttr(t.id)}"${selectedTraits.includes(t.id) ? ' checked' : ''}><label for="es-trait-${escapeAttr(t.id)}" style="margin:0;color:var(--text)" title="${escapeAttr(t.preview)}">${escapeHtml(t.name)}</label></div>`).join('') +
          `</div>` : ''}
        <label>Ponsonby shared memories</label>
        <div id="es-ponsonbies"><span>Loading available Ponsonbies...</span></div>
        <small>Publishing stores receive unprocessed conversation history. Removing a store stops future sharing, not previously accepted work.</small>
        <div class="modal-actions">
          <button class="btn-muted" onclick="window._qewCloseWizard()">Cancel</button>
          <button class="btn" id="es-submit">Save</button>
        </div>
      `, 'modal-edit');

      populatePonsonbySelector('es', s.ponsonbies, false);
      // Populate the model dropdown asynchronously from the session's
      // moneypenny + agent, preserving the session's current model.
      (async () => {
        let models = [];
        let modelError = '';
        try {
          models = await loadModels(s.moneypenny, s.agent);
        } catch (error) {
          modelError = modelLoadErrorOption(error);
        }
        const sel = document.getElementById('es-model');
        if (sel) sel.innerHTML = modelOptionsHtml(models, s.model || '') + modelError;
      })();

      document.getElementById('es-submit').addEventListener('click', async () => {
        const args = [sid];
        const name = document.getElementById('es-name').value.trim();
        if (name && name !== (s.name || '')) args.push('--name', name);
        const nick = document.getElementById('es-nick').value.trim();
        if (nick !== (s.nick || '')) args.push('--nick', nick);
        const path = document.getElementById('es-path').value.trim();
        if (path && path !== (s.path || '')) args.push('--path', path);
        const project = document.getElementById('es-project').value;
        if (project !== (s.project || '')) args.push('--project', project);
        const model = document.getElementById('es-model').value;
        if (model && model !== (s.model || '')) args.push('--model', model);
        const effort = document.getElementById('es-effort').value;
        // Empty selection clears any override; the backend uses "none" as the
        // clear sentinel (an empty value is treated as "unchanged").
        if (effort !== (s.effort || '')) args.push('--effort', effort === '' ? 'none' : effort);
        const contextEl = document.getElementById('es-context');
        if (contextEl) {
          const contextTier = contextEl.value;
          if (contextTier !== (s.context_tier || '')) args.push('--context', contextTier === '' ? 'none' : contextTier);
        }
        const sysprompt = document.getElementById('es-sysprompt').value.trim();
        const yolo = document.getElementById('es-yolo').checked;
        if (yolo !== !!s.yolo) args.push('--yolo', yolo ? 'true' : 'false');
        args.push(...gadgetCapabilities.args('es', s.gadget_capabilities || null));
        if (sysprompt !== (s.system_prompt || '')) {
          args.push('--system-prompt', sysprompt);
        }
        const environment = document.getElementById('es-env').value;
        const originalEnvironment = Object.entries(s.environment || {}).filter(([name]) => !name.startsWith('JAMES_HEM_')).sort(([a], [b]) => a.localeCompare(b)).map(([name, value]) => name + '=' + value).join('\n');
        if (environment !== originalEnvironment) {
          let hasEnvironment = false;
          for (const line of environment.split('\n')) {
            if (line.trim()) {
              args.push('--env', line);
              hasEnvironment = true;
            }
          }
          if (!hasEnvironment) args.push('--env', '');
        }
        // Traits: emit --traits (possibly empty) only when the selection changed.
        const newTraits = Array.from(document.querySelectorAll('.es-trait:checked')).map(c => c.value);
        const origSorted = [...selectedTraits].sort().join(',');
        const newSorted = [...newTraits].sort().join(',');
        if (origSorted !== newSorted) args.push('--traits', newTraits.join(','));
        let memories;
        try { memories = selectedPonsonbies('es'); }
        catch (e) { alert(e.message); return; }
        if (memories.split(',').sort().join(',') !== sharedMemorySpec(s.ponsonbies).split(',').sort().join(',')) args.push('--ponsonbies', memories || 'none');
        const compaction = document.getElementById('es-compaction').value;
        if (compaction !== (s.compaction_mode || 'agent')) args.push('--compaction', compaction);
        const compactionThreshold = document.getElementById('es-compaction-threshold').value;
        const originalCompactionThreshold = effectiveCompactionThreshold(s.compaction_threshold_tokens, s.context_tier || '');
        const thresholdError = validateCompactionThreshold(compactionThreshold);
        if (thresholdError) {
          alert(thresholdError);
          return;
        }
        if (Number(compactionThreshold) !== originalCompactionThreshold) {
          args.push('--compaction-threshold-tokens', String(window.jamesCompactionThreshold.toTokens(compactionThreshold)));
        }

        if (args.length <= 1) { closeWizard(); return; }

        const btn = document.getElementById('es-submit');
        btn.disabled = true;
        btn.textContent = 'Saving...';
        try {
          const resp = await apiCall('update', 'session', args);
          if (resp.status === 'error') {
            alert('Error: ' + resp.message);
            btn.disabled = false;
            btn.textContent = 'Save';
            return;
          }
          closeWizard();
          // Update displayed name/nick if changed (only when editing the open chat).
          if (sid === currentSession) {
            let titleDirty = false;
            if (name && name !== currentSessionName) {
              currentSessionName = name;
              titleDirty = true;
            }
            if (nick !== currentSessionNick) {
              currentSessionNick = nick;
              titleDirty = true;
            }
            if (titleDirty) setChatTitle();
          } else {
            loadDashboard();
          }
        } catch (e) {
          alert('Error: ' + e.message);
          btn.disabled = false;
          btn.textContent = 'Save';
        }
      });
      document.getElementById('es-compaction').addEventListener('change', () => {
        syncCompactionThreshold('es-compaction', 'es-compaction-threshold', 'es-compaction-threshold-label');
      });
      const editContext = document.getElementById('es-context');
      if (editContext) {
        editContext.addEventListener('change', () => {
          if (thresholdDefaultDerived) {
            document.getElementById('es-compaction-threshold').value =
              defaultCompactionThreshold(editContext.value);
          }
        });
      }
      document.getElementById('es-compaction-threshold').addEventListener('input', () => {
        thresholdDefaultDerived = false;
      });
      syncCompactionThreshold('es-compaction', 'es-compaction-threshold', 'es-compaction-threshold-label');
    } catch (e) {
      renderWizardModal(`<h3>Edit Session</h3><div class="empty-state">Error: ${escapeHtml(e.message)}</div>
        <div class="modal-actions"><button class="btn-muted" onclick="window._qewCloseWizard()">Close</button></div>`);
    }
  }

  async function deleteSession(sessionId, name) {
    const sid = sessionId || currentSession;
    const sname = name || currentSessionName;
    if (!sid) return;
    if (!confirm('Delete session "' + sname + '"? This cannot be undone.')) return;
    try {
      const resp = await apiCall('delete', 'session', [sid]);
      if (resp.status === 'error') {
        alert('Delete error: ' + resp.message);
        return;
      }
      if (sid === currentSession) closeChat();
      else loadDashboard();
    } catch (e) {
      alert('Error: ' + e.message);
    }
  }

  function showMoveToProjectModal() {
    if (!currentSession) return;
    const projectOpts = projectsCache.filter(p => p.status !== 'done')
      .map(p => `<option value="${escapeAttr(p.name)}">${escapeHtml(p.name)}</option>`).join('');

    renderWizardModal(`
      <h3>Move to Project</h3>
      <label for="move-project">Project</label>
      <select id="move-project"><option value="">(none — remove from project)</option>${projectOpts}</select>
      <div class="modal-actions">
        <button class="btn-muted" onclick="window._qewCloseWizard()">Cancel</button>
        <button class="btn" id="move-project-submit">Move</button>
      </div>
    `);

    document.getElementById('move-project-submit').addEventListener('click', async () => {
      const project = document.getElementById('move-project').value;
      const btn = document.getElementById('move-project-submit');
      btn.disabled = true;
      btn.textContent = 'Moving...';
      try {
        const resp = await apiCall('update', 'session', [currentSession, '--project', project]);
        if (resp.status === 'error') {
          alert('Error: ' + resp.message);
          btn.disabled = false;
          btn.textContent = 'Move';
          return;
        }
        closeWizard();
      } catch (e) {
        alert('Error: ' + e.message);
        btn.disabled = false;
        btn.textContent = 'Move';
      }
    });
  }

  // --- Ponsonby Management ---

  let ponsonbiesCache = [];

  function showPonsonbiesView() {
    document.getElementById('dashboard-view').style.display = 'none';
    document.getElementById('ponsonbies-view').style.display = 'flex';
    stopDashboardPoll();
    mgmtCursor = 0;
    loadPonsonbies();
  }

  function hidePonsonbiesView() {
    document.getElementById('ponsonbies-view').style.display = 'none';
    document.getElementById('dashboard-view').style.display = 'flex';
    loadDashboard();
    startDashboardPoll();
  }

  async function loadPonsonbies() {
    const container = document.getElementById('ponsonby-content');
    container.innerHTML = '<div class="loading">Loading...</div>';
    try {
      const resp = await apiCall('list', 'ponsonby', []);
      if (resp.status === 'error') throw new Error(resp.message);
      ponsonbiesCache = (resp.data.rows || []).map(r => ({
        id: r[0], name: r[1], purpose: r[2], moneypenny: r[3],
        default: r[4] === 'yes', agent: r[5], model: r[6],
      }));
      container.innerHTML = ponsonbiesCache.length ? ponsonbiesCache.map(p => `
        <div class="mgmt-row" data-ponsonby-id="${escapeAttr(p.id)}">
          <span class="mgmt-name">${escapeHtml(p.name)}</span>
          <span class="mgmt-detail">${escapeHtml(p.purpose)} — ${escapeHtml(p.moneypenny)} · ${escapeHtml(p.agent)} / ${escapeHtml(p.model)}</span>
          ${p.default ? '<span class="mgmt-badge default">default</span>' : ''}
          <span class="mgmt-actions">
            <button data-id="${escapeAttr(p.id)}" data-action="show">Details</button>
            <button data-id="${escapeAttr(p.id)}" data-action="edit">Edit</button>
            <button data-id="${escapeAttr(p.id)}" data-action="default">${p.default ? 'Remove Default' : 'Set Default'}</button>
            <button data-id="${escapeAttr(p.id)}" data-action="delete" class="danger">Delete</button>
          </span>
        </div>`).join('') : '<div class="empty-state">No Ponsonbies. Create a shared store with New Ponsonby.</div>';
      container.querySelectorAll('.mgmt-actions button').forEach(button => button.addEventListener('click', () => {
        const { id, action } = button.dataset;
        if (action === 'show') showPonsonbyDetail(id);
        else if (action === 'edit') showPonsonbyForm(id);
        else if (action === 'default') togglePonsonbyDefault(id);
        else if (action === 'delete') deletePonsonby(id);
      }));
      applyMgmtCursor(container, false);
    } catch (e) {
      container.innerHTML = `<div class="empty-state">Error: ${escapeHtml(e.message)}</div>`;
    }
  }

  async function showPonsonbyForm(id) {
    try {
      let p = { name: '', purpose: '', agent: 'copilot', model: '', default: false };
      let hosts = [];
      if (id) {
        const resp = await apiCall('show', 'ponsonby', [id]);
        if (resp.status === 'error') throw new Error(resp.message);
        p = resp.data;
      } else {
        const resp = await apiCall('list', 'moneypenny', []);
        if (resp.status === 'error') throw new Error(resp.message);
        hosts = resp.data.rows || [];
        if (!hosts.length) throw new Error('Register a Moneypenny before creating a Ponsonby.');
      }
      renderWizardModal(`
        <h3>${id ? 'Edit' : 'New'} Ponsonby</h3>
        <label for="pn-name">Name</label>
        <input id="pn-name" value="${escapeAttr(p.name)}"${id ? ' disabled' : ''}>
        <label for="pn-purpose">Purpose: what should this store remember?</label>
        <textarea id="pn-purpose">${escapeHtml(p.purpose)}</textarea>
        <label for="pn-host">Moneypenny (store location)</label>
        ${id ? `<input id="pn-host" value="${escapeAttr(p.moneypenny)}" disabled>` :
          `<select id="pn-host">${hosts.map(r => `<option value="${escapeAttr(r[0])}"${r[3] === '*' ? ' selected' : ''}>${escapeHtml(r[0])}</option>`).join('')}</select>`}
        <label for="pn-agent">Curator provider</label>
        <select id="pn-agent">${['copilot', 'claude', 'opencode'].map(a => `<option${a === p.agent ? ' selected' : ''}>${a}</option>`).join('')}</select>
        <label for="pn-model">Curator model (required; choose an inexpensive model)</label>
        <select id="pn-model">${modelOptionsHtml([], p.model, 'Select a model')}</select>
        <button type="button" class="btn-muted" id="pn-model-refresh">Refresh models</button>
        <span id="pn-model-status" role="status"></span>
        <div class="toggle-row"><input id="pn-default" type="checkbox"${p.default ? ' checked' : ''}><label for="pn-default">Assign to new agents by default</label></div>
        <p>Assigned publishing stores receive conversation history on their host and configured LLM provider. Agents can opt out or use :read. Defaults affect only new agents.</p>
        <div class="modal-actions"><button class="btn-muted" onclick="window._qewCloseWizard()">Cancel</button><button class="btn" id="pn-save">Save</button></div>
      `);
      const modelSelect = document.getElementById('pn-model');
      let modelHost = document.getElementById('pn-host').value;
      let modelProvider = p.agent;
      let modelGeneration = 0;
      const refreshModels = async () => {
        const generation = ++modelGeneration;
        const select = document.getElementById('pn-model');
        const host = document.getElementById('pn-host').value;
        const provider = document.getElementById('pn-agent').value;
        const selected = host === modelHost && provider === modelProvider ? select.value : '';
        modelHost = host;
        modelProvider = provider;
        select.disabled = true;
        document.getElementById('pn-model-status').textContent = 'Loading models...';
        try {
          const models = await loadModels(host, provider);
          if (generation !== modelGeneration || document.getElementById('pn-model') !== select) return;
          select.innerHTML = modelOptionsHtml(models, selected, 'Select a model');
          select.value = selected;
          document.getElementById('pn-model-status').textContent = '';
        } catch (e) {
          if (generation !== modelGeneration || document.getElementById('pn-model') !== select) return;
          select.innerHTML = modelOptionsHtml([], selected, 'Select a model') + modelLoadErrorOption(e);
          select.value = selected;
          document.getElementById('pn-model-status').textContent = 'Could not load models: ' + e.message;
        } finally {
          if (generation === modelGeneration && document.getElementById('pn-model') === select) select.disabled = false;
        }
      };
      document.getElementById('pn-host').addEventListener('change', refreshModels);
      document.getElementById('pn-agent').addEventListener('change', refreshModels);
      document.getElementById('pn-model-refresh').addEventListener('click', refreshModels);
      await refreshModels();
      if (document.getElementById('pn-model') !== modelSelect) return;
      document.getElementById('pn-save').addEventListener('click', async () => {
        const value = field => document.getElementById('pn-' + field).value.trim();
        const name = value('name'), purpose = value('purpose'), host = value('host'), model = value('model');
        if (document.getElementById('pn-model').disabled) { alert('Wait for model discovery to finish.'); return; }
        if (!name || !purpose || !host || !model) { alert('Name, purpose, Moneypenny and model are required.'); return; }
        const args = id ? [id] : ['--name', name, '--moneypenny', host];
        args.push('--purpose', purpose, '--agent', value('agent'), '--model', model,
          '--default=' + document.getElementById('pn-default').checked);
        const button = document.getElementById('pn-save');
        button.disabled = true;
        try {
          const resp = await apiCall(id ? 'update' : 'create', 'ponsonby', args);
          if (resp.status === 'error') throw new Error(resp.message);
          closeWizard();
          await loadPonsonbies();
        } catch (e) {
          alert('Error: ' + e.message);
          button.disabled = false;
        }
      });
    } catch (e) { alert('Error: ' + e.message); }
  }

  async function showPonsonbyDetail(id) {
    try {
      const resp = await apiCall('show', 'ponsonby', [id]);
      if (resp.status === 'error') throw new Error(resp.message);
      const p = resp.data;
      renderWizardModal(`
        <h3>${escapeHtml(p.name)}</h3>
        <p>${escapeHtml(p.purpose)}</p>
        <p>${escapeHtml(p.moneypenny)} · ${escapeHtml(p.agent)} / ${escapeHtml(p.model)}</p>
        <h4>Current introduction</h4><pre>${escapeHtml(p.introduction || 'No introduction yet.')}</pre>
        <h4>Retained requests</h4>
        ${(p.jobs || []).map(j => `<div class="mgmt-row"><span class="mgmt-detail">${escapeHtml(j.kind)} · ${escapeHtml(j.status)} · ${escapeHtml(j.id)}${j.error ? ': ' + escapeHtml(j.error) : ''}</span>${j.status === 'failed' ? `<button data-request="${escapeAttr(j.id)}">Retry</button>` : ''}</div>`).join('') || '<p>No retained requests.</p>'}
        <div class="modal-actions"><button class="btn-muted" onclick="window._qewCloseWizard()">Close</button><button class="btn" id="pn-detail-refresh">Refresh</button></div>
      `);
      document.getElementById('pn-detail-refresh').addEventListener('click', () => showPonsonbyDetail(id));
      document.querySelectorAll('button[data-request]').forEach(button => button.addEventListener('click', async () => {
        button.disabled = true;
        try {
          const result = await apiCall('retry', 'ponsonby', [id, '--request', button.dataset.request]);
          if (result.status === 'error') throw new Error(result.message);
          await showPonsonbyDetail(id);
        } catch (e) { alert('Error: ' + e.message); button.disabled = false; }
      }));
    } catch (e) { alert('Error: ' + e.message); }
  }

  async function togglePonsonbyDefault(id) {
    const p = ponsonbiesCache.find(p => p.id === id);
    if (!p) return;
    try {
      const resp = await apiCall('update', 'ponsonby', [id, '--default=' + !p.default]);
      if (resp.status === 'error') throw new Error(resp.message);
      await loadPonsonbies();
    } catch (e) { alert('Error: ' + e.message); }
  }

  async function deletePonsonby(id) {
    if (!confirm('Permanently delete this Ponsonby, all its shared memory and all associated jobs? Active curator work will be cancelled. Remove session assignments first.')) return;
    try {
      const resp = await apiCall('delete', 'ponsonby', [id]);
      if (resp.status === 'error') throw new Error(resp.message);
      await loadPonsonbies();
    } catch (e) { alert('Error: ' + e.message); }
  }

  // --- Moneypennies Management ---

  function showMoneypenniesView() {
    document.getElementById('dashboard-view').style.display = 'none';
    document.getElementById('moneypennies-view').style.display = 'flex';
    stopDashboardPoll();
    mgmtCursor = 0;
    loadMoneypennies();
  }

  function hideMoneypenniesView() {
    document.getElementById('moneypennies-view').style.display = 'none';
    document.getElementById('dashboard-view').style.display = 'flex';
    loadDashboard();
    startDashboardPoll();
  }

  async function loadMoneypennies() {
    const container = document.getElementById('mp-content');
    container.innerHTML = '<div class="loading">Loading...</div>';
    try {
      const resp = await apiCall('list', 'moneypenny', []);
      if (resp.status === 'error') {
        container.innerHTML = `<div class="empty-state">Error: ${escapeHtml(resp.message)}</div>`;
        return;
      }
      const rows = (resp.data && resp.data.rows) || [];
      if (rows.length === 0) {
        container.innerHTML = '<div class="empty-state">No moneypennies registered</div>';
        return;
      }
      let html = '';
      for (const r of rows) {
        const name = r[0], type = r[1], addr = r[2], isDef = r[3] === '*';
        const enabled = r.length > 4 ? r[4] !== 'false' : true;
        html += `
          <div class="mgmt-row${!enabled ? ' disabled' : ''}">
            <span class="mgmt-name">${escapeHtml(name)}</span>
            <span class="mgmt-detail">${escapeHtml(type)}${addr ? ' — ' + escapeHtml(addr) : ''}</span>
            ${isDef ? '<span class="mgmt-badge default">default</span>' : ''}
            ${!enabled ? '<span class="mgmt-badge danger">disabled</span>' : ''}
            <span class="mgmt-actions">
              <button data-mp="${escapeAttr(name)}" data-action="ping">Ping</button>
              <button data-mp="${escapeAttr(name)}" data-action="refresh-models">Refresh Models</button>
              <button data-mp="${escapeAttr(name)}" data-action="rename">Rename</button>
              <button data-mp="${escapeAttr(name)}" data-action="toggle-enabled">${enabled ? 'Disable' : 'Enable'}</button>
              ${!isDef ? `<button data-mp="${escapeAttr(name)}" data-action="set-default">Set Default</button>` : ''}
              <button data-mp="${escapeAttr(name)}" data-action="delete" class="danger">Delete</button>
            </span>
          </div>`;
      }
      container.innerHTML = html;
      container.querySelectorAll('.mgmt-actions button').forEach(btn => {
        btn.addEventListener('click', (e) => {
          e.stopPropagation();
          const mp = btn.dataset.mp;
          const action = btn.dataset.action;
          if (action === 'ping') pingMoneypenny(mp);
          else if (action === 'refresh-models') refreshMoneypennyModels(mp, btn);
          else if (action === 'rename') showRenameMoneypennyModal(mp);
          else if (action === 'toggle-enabled') toggleMoneypennyEnabled(mp);
          else if (action === 'set-default') setDefaultMoneypenny(mp);
          else if (action === 'delete') deleteMoneypenny(mp);
        });
      });
      applyMgmtCursor(container, false);
    } catch (e) {
      container.innerHTML = `<div class="empty-state">Error: ${escapeHtml(e.message)}</div>`;
    }
  }

  async function pingMoneypenny(name) {
    try {
      const resp = await apiCall('ping', 'moneypenny', ['-n', name]);
      if (resp.status === 'error') alert('Ping failed: ' + resp.message);
      else alert('Ping OK: ' + (resp.data && resp.data.message ? resp.data.message : 'success'));
    } catch (e) { alert('Error: ' + e.message); }
  }

  async function refreshMoneypennyModels(name, button) {
    button.disabled = true;
    button.textContent = 'Refreshing…';
    const agents = ['opencode', 'copilot'];
    try {
      const results = await Promise.allSettled(agents.map(async agent => {
        const resp = await apiCall('refresh-models', '', ['-m', name, '--agent', agent]);
        if (resp.status !== 'ok' || typeof resp.data?.message !== 'string') {
          throw new Error(resp.message || 'Invalid refresh response');
        }
        return resp.data.message;
      }));
      alert(results.map((result, i) => result.status === 'fulfilled'
        ? result.value
        : `${agents[i]} refresh failed: ${result.reason.message}`).join('\n'));
    } finally {
      button.disabled = false;
      button.textContent = 'Refresh Models';
    }
  }

  function showRenameMoneypennyModal(name) {
    renderWizardModal(`
      <h3>Rename Moneypenny</h3>
      <label for="mp-new-name">Name *</label>
      <input id="mp-new-name" type="text" value="${escapeAttr(name)}">
      <div class="modal-actions">
        <button class="btn-muted" onclick="window._qewCloseWizard()">Cancel</button>
        <button class="btn" id="mp-rename-submit">Rename</button>
      </div>
    `);
    document.getElementById('mp-rename-submit').addEventListener('click', async () => {
      const newName = document.getElementById('mp-new-name').value.trim();
      if (!newName || newName === name) {
        alert('Enter a different name');
        return;
      }
      const btn = document.getElementById('mp-rename-submit');
      btn.disabled = true;
      try {
        const resp = await apiCall('rename', 'moneypenny', ['-n', name, '--new-name', newName]);
        if (resp.status === 'error') {
          alert('Error: ' + resp.message);
          return;
        }
        closeWizard();
        loadMoneypennies();
      } catch (e) {
        alert('Error: ' + e.message);
      } finally {
        btn.disabled = false;
      }
    });
  }

  async function toggleMoneypennyEnabled(name) {
    try {
      // Check current state by looking at the button text.
      const btn = Array.from(document.querySelectorAll('button[data-action="toggle-enabled"]'))
        .find(button => button.dataset.mp === name);
      const verb = btn && btn.textContent.trim() === 'Disable' ? 'disable' : 'enable';
      const resp = await apiCall(verb, 'moneypenny', ['-n', name]);
      if (resp.status === 'error') alert('Error: ' + resp.message);
      else loadMoneypennies();
    } catch (e) { alert('Error: ' + e.message); }
  }

  async function setDefaultMoneypenny(name) {
    try {
      const resp = await apiCall('set-default', 'moneypenny', ['-n', name]);
      if (resp.status === 'error') alert('Error: ' + resp.message);
      else loadMoneypennies();
    } catch (e) { alert('Error: ' + e.message); }
  }

  async function deleteMoneypenny(name) {
    if (!confirm('Delete moneypenny "' + name + '"? This will also remove all tracked sessions for it.')) return;
    try {
      const resp = await apiCall('delete', 'moneypenny', ['-n', name]);
      if (resp.status === 'error') alert('Error: ' + resp.message);
      else loadMoneypennies();
    } catch (e) { alert('Error: ' + e.message); }
  }

  function moneypennySetupCommand(platform, artifact, address, fingerprint, replace) {
    if (!artifact || !/^https:\/\/github\.com\/cfe84\/james\/releases\/download\/[^/\s]+\/james-(darwin-arm64\.tar\.gz|windows-amd64\.zip)$/.test(artifact.url) ||
        !/^[a-f0-9]{64}$/.test(artifact.sha256)) throw new Error('Invalid verified release metadata');
    if (!artifact.url.endsWith(platform === 'mac' ? '/james-darwin-arm64.tar.gz' : '/james-windows-amd64.zip')) throw new Error('Release does not match setup platform');
    if (!/^[^/\s]+\/[A-Za-z0-9._-]+$/.test(address)) throw new Error('Use a relay address and a unique session ID: host:port/my-computer');
    if (!/^SHA256:[A-Za-z0-9+/]{43}=?$/.test(fingerprint)) throw new Error('A valid MI6 server SHA256 fingerprint is required');
    if (platform === 'mac') {
      const quote = text => "'" + text.replaceAll("'", "'\\''") + "'";
      const script = [
        'set -eu',
        '[ "$(uname -s)" = Darwin ] && [ "$(uname -m)" = arm64 ] || { echo "This release requires an Apple Silicon Mac" >&2; exit 1; }',
        'work=$(mktemp -d)',
        'trap \'rm -f "$work/release.tar.gz" && rmdir "$work" || echo "Warning: could not clean up setup download directory: $work" >&2\' EXIT',
        `curl --fail --location --proto '=https' --tlsv1.2 ${quote(artifact.url)} -o "$work/release.tar.gz"`,
        `echo ${quote(artifact.sha256 + '  ')}"$work/release.tar.gz" | shasum -a 256 -c -`,
        'dest="$HOME/.local/bin"',
        'set -- moneypenny mi6-client hem gadgets',
        'for name in "$@"; do if [ -e "$dest/$name" ] || [ -L "$dest/$name" ]; then echo "Refusing to overwrite $dest/$name" >&2; exit 1; fi; done',
        'mkdir -p "$dest"',
        'tar -xkzf "$work/release.tar.gz" -C "$dest" --strip-components=1 "${@/#/james-darwin-arm64/}"',
        '"$dest/moneypenny" --show-public-key',
        `"$dest/moneypenny" install --non-interactive --user --auto-update --mi6 ${quote(address)} --mi6-server-fingerprint ${quote(fingerprint)}${replace ? ' --force' : ''}`,
        'echo "Moneypenny installed at $dest/moneypenny. Add $dest to PATH if needed."',
        'echo "Paste this public key into Qew, then add and check connectivity. Agent CLIs and provider sign-in are separate."',
        '"$dest/moneypenny" --show-public-key',
      ].join('; ');
      return '/bin/bash -c ' + quote(script);
    }
    if (platform !== 'windows') throw new Error('Unsupported setup platform');
    const quote = text => "'" + text.replaceAll("'", "''") + "'";
    return '& { ' + [
      "$ErrorActionPreference = 'Stop'",
      "if (-not [Environment]::Is64BitOperatingSystem) { throw 'Windows x64 is required' }",
      "$archive = Join-Path ([IO.Path]::GetTempPath()) ([guid]::NewGuid().ToString() + '.zip')",
      'try {',
      `Invoke-WebRequest -UseBasicParsing -Uri ${quote(artifact.url)} -OutFile $archive`,
      `if ((Get-FileHash -Algorithm SHA256 $archive).Hash.ToLowerInvariant() -ne ${quote(artifact.sha256)}) { throw 'Release checksum mismatch' }`,
      "$dest = Join-Path $env:LOCALAPPDATA ('james\\moneypenny-' + [guid]::NewGuid().ToString())",
      'Expand-Archive -Path $archive -DestinationPath $dest',
      "$bin = Join-Path $dest 'james-windows-amd64\\moneypenny.exe'",
      "& $bin --show-public-key; if ($LASTEXITCODE -ne 0) { throw 'Public key generation failed' }",
      `& $bin install --non-interactive --user --auto-update --mi6 ${quote(address)} --mi6-server-fingerprint ${quote(fingerprint)}${replace ? ' --force' : ''}`,
      "if ($LASTEXITCODE -ne 0) { throw 'Service installation failed' }",
      "Write-Host 'Paste this public key into Qew, then add and check connectivity. Agent CLIs and provider sign-in are separate.'",
      "& $bin --show-public-key; if ($LASTEXITCODE -ne 0) { throw 'Reading public key failed' }",
      '} finally { if (Test-Path -LiteralPath $archive) { try { Remove-Item -LiteralPath $archive -ErrorAction Stop } catch { Write-Warning ("Could not remove setup download: " + $_.Exception.Message) } } }',
    ].join('\n') + '\n}';
  }

  async function showAddMoneypennyModal() {
    renderWizardModal(`
      <h3>Add Moneypenny</h3>
      <label for="mp-name">Name *</label>
      <input id="mp-name" type="text" placeholder="my-moneypenny">
      <label for="mp-type">Type</label>
      <select id="mp-type">
        <option value="local">Local (default FIFO)</option>
        <option value="fifo">FIFO (custom path)</option>
        <option value="mi6">MI6 (remote)</option>
      </select>
      <div id="mp-fifo-fields" style="display:none">
        <label for="mp-fifo-folder">FIFO Folder</label>
        <input id="mp-fifo-folder" type="text" placeholder="~/.config/james/moneypenny/fifo">
      </div>
      <div id="mp-mi6-fields" style="display:none">
        <label for="mp-mi6-addr">MI6 Address</label>
        <input id="mp-mi6-addr" type="text" placeholder="host:port/session_id">
        <label for="mp-mi6-server-fingerprint">MI6 Server Fingerprint</label>
        <input id="mp-mi6-server-fingerprint" type="text" placeholder="SHA256:...">
        <label for="mp-platform">Set up a target computer</label>
        <select id="mp-platform">
          <option value="mac">macOS (Apple Silicon, Terminal)</option>
          <option value="windows">Windows x64 (PowerShell)</option>
        </select>
        <label><input id="mp-replace" type="checkbox" style="width:auto"> Replace an existing user-level Moneypenny service</label>
        <button class="btn-muted" id="mp-setup" type="button">Generate setup command</button>
        <textarea id="mp-setup-command" readonly aria-label="Target computer setup command" style="display:none"></textarea>
        <button class="btn-muted" id="mp-copy-setup" type="button" style="display:none">Copy command</button>
        <p>Run once as your normal user, not an administrator. Installs a user-level service with automatic updates.
        Existing keys and session data are preserved. Agent CLIs and provider credentials must be set up separately.</p>
        <label for="mp-public-key">Moneypenny public key (optional)</label>
        <textarea id="mp-public-key" placeholder="ecdsa-sha2-nistp256 AAAA..."></textarea>
        <p>Paste only the public key printed by setup, never a private key.
        Authorizing it requires Hem's MI6 identity to be a relay administrator.
        The server fingerprint above pins the relay; this key authorizes the target computer.</p>
      </div>
      <p id="mp-onboarding-status" role="status" aria-live="polite"></p>
      <div class="modal-actions">
        <button class="btn-muted" id="mp-close" onclick="window._qewCloseWizard()">Cancel</button>
        <button class="btn" id="mp-submit">Add</button>
      </div>
    `);

    const typeSelect = document.getElementById('mp-type');
    const setupCommand = document.getElementById('mp-setup-command');
    const setupStatus = document.getElementById('mp-onboarding-status');
    const clearSetup = () => {
      setupCommand.value = '';
      setupCommand.style.display = 'none';
      document.getElementById('mp-copy-setup').style.display = 'none';
    };
    for (const id of ['mp-platform', 'mp-replace', 'mp-mi6-addr', 'mp-mi6-server-fingerprint']) {
      document.getElementById(id).addEventListener('input', clearSetup);
    }
    document.getElementById('mp-setup').addEventListener('click', async () => {
      clearSetup();
      const button = document.getElementById('mp-setup');
      button.disabled = true;
      setupStatus.textContent = 'Verifying latest release manifest...';
      try {
        const resp = await apiCall('setup', 'moneypenny', []);
        if (resp.status === 'error') throw new Error(resp.message);
        const platform = document.getElementById('mp-platform').value;
        const artifactName = platform === 'mac' ? 'james-darwin-arm64.tar.gz' : 'james-windows-amd64.zip';
        setupCommand.value = moneypennySetupCommand(platform, resp.data.artifacts[artifactName],
          document.getElementById('mp-mi6-addr').value.trim(),
          document.getElementById('mp-mi6-server-fingerprint').value.trim(),
          document.getElementById('mp-replace').checked);
        setupCommand.style.display = 'block';
        document.getElementById('mp-copy-setup').style.display = 'inline-block';
        setupStatus.textContent = 'Run the command on the target, then paste its public key below. No registration or trust changes have been made yet.';
      } catch (e) {
        setupStatus.textContent = 'Setup command failed: ' + e.message;
      } finally {
        button.disabled = false;
      }
    });
    document.getElementById('mp-copy-setup').addEventListener('click', async () => {
      try {
        await navigator.clipboard.writeText(setupCommand.value);
        setupStatus.textContent = 'Setup command copied.';
      } catch (e) {
        setupCommand.focus();
        setupCommand.select();
        setupStatus.textContent = 'Clipboard unavailable. Copy the selected command manually.';
      }
    });
    typeSelect.addEventListener('change', () => {
      document.getElementById('mp-fifo-fields').style.display = typeSelect.value === 'fifo' ? 'block' : 'none';
      document.getElementById('mp-mi6-fields').style.display = typeSelect.value === 'mi6' ? 'block' : 'none';
    });

    try {
      const resp = await apiCall('diagnose', '', []);
      if (resp.status === 'error') throw new Error(resp.message);
      if (resp.status === 'ok' && resp.data) {
        const control = resp.data.mi6_control || '';
        const fingerprint = resp.data.mi6_server_fingerprint || '';
        const addr = document.getElementById('mp-mi6-addr');
        const pin = document.getElementById('mp-mi6-server-fingerprint');
        // A Moneypenny must use its own session, never Hem's control session.
        // Retain the configured relay endpoint and prompt for that final segment.
        if (addr && control) {
          const slash = control.lastIndexOf('/');
          addr.value = slash >= 0 ? control.substring(0, slash + 1) : control;
        }
        if (pin && fingerprint) pin.value = fingerprint;
      }
    } catch (e) {
      setupStatus.textContent = 'Could not load relay defaults: ' + e.message + '. Enter the relay address and fingerprint manually.';
    }

    document.getElementById('mp-submit').addEventListener('click', async () => {
      const name = document.getElementById('mp-name').value.trim();
      if (!name) { alert('Name is required'); return; }
      const type = typeSelect.value;
      const mi6Address = document.getElementById('mp-mi6-addr').value.trim();
      const mi6Fingerprint = document.getElementById('mp-mi6-server-fingerprint').value.trim();
      const args = ['-n', name];
      if (type === 'local') args.push('--local');
      else if (type === 'fifo') {
        const folder = document.getElementById('mp-fifo-folder').value.trim();
        if (!folder) { alert('FIFO folder is required'); return; }
        args.push('--fifo-folder', folder);
      } else if (type === 'mi6') {
        if (!/^[^/\s]+\/[A-Za-z0-9._-]+$/.test(mi6Address)) { alert('MI6 address must include a unique session ID: host:port/my-computer'); return; }
        if (!mi6Fingerprint) { alert('MI6 server fingerprint is required'); return; }
        args.push('--mi6', mi6Address);
        args.push('--mi6-server-fingerprint', mi6Fingerprint);
      }

      const btn = document.getElementById('mp-submit');
      btn.disabled = true;
      btn.textContent = 'Adding...';
      let trusted = false;
      try {
        if (type === 'mi6') {
          const key = document.getElementById('mp-public-key').value.trim();
          if (key) {
            if (!/^(ecdsa-sha2-nistp256|ssh-ed25519|ssh-rsa) [A-Za-z0-9+/=]+(?: [^\r\n]*)?$/.test(key)) {
              throw new Error('Paste one SSH public key line, not a private key or fingerprint.');
            }
            setupStatus.textContent = 'Authorizing target public key on MI6...';
            const trust = await apiCall('add', 'mi6-key', [key, '--mi6', mi6Address.substring(0, mi6Address.indexOf('/')),
              '--mi6-server-fingerprint', mi6Fingerprint]);
            if (trust.status === 'error') throw new Error('Trust failed; registration not attempted: ' + trust.message);
            trusted = true;
          }
        }
        setupStatus.textContent = (trusted ? 'Public key authorized. ' : '') + 'Registering Moneypenny and checking connectivity...';
        const resp = await apiCall('add', 'moneypenny', args);
        if (resp.status === 'error') {
          throw new Error(resp.message);
        }
        setupStatus.textContent = (trusted ? 'Trust: authorized. ' : 'Trust: unchanged. ') + 'Registration: added. Connectivity: reachable.';
        btn.textContent = 'Added';
        document.getElementById('mp-close').textContent = 'Close';
        await loadMoneypennies();
      } catch (e) {
        setupStatus.textContent = (trusted ? 'Public key remains authorized. ' : '') +
          e.message;
        btn.disabled = false;
        btn.textContent = 'Add';
      }
    });
  }

  // --- Projects Management ---

  function showProjectsView() {
    document.getElementById('dashboard-view').style.display = 'none';
    document.getElementById('projects-view').style.display = 'flex';
    stopDashboardPoll();
    mgmtCursor = 0;
    loadProjectsList();
  }

  function hideProjectsView() {
    document.getElementById('projects-view').style.display = 'none';
    document.getElementById('dashboard-view').style.display = 'flex';
    loadProjects(); // refresh cache
    loadDashboard();
    startDashboardPoll();
  }

  async function loadProjectsList() {
    const container = document.getElementById('proj-content');
    container.innerHTML = '<div class="loading">Loading...</div>';
    try {
      const resp = await apiCall('list', 'project', []);
      if (resp.status === 'error') {
        container.innerHTML = `<div class="empty-state">Error: ${escapeHtml(resp.message)}</div>`;
        return;
      }
      const rows = (resp.data && resp.data.rows) || [];
      cacheProjects(rows, resp.data.category_defaults, resp.data.category_filter_overrides);
      const categories = resp.data.category_order ||
        [...new Set(['', ...projectsCache.map(p => p.category)])].sort((a, b) => a.localeCompare(b));
      let html = `<details class="project-category-defaults"><summary>Category defaults</summary>
        <p>Display sets initial visibility. Override filter reveals hidden sessions with unresolved attention requests.</p>
        ${categories.map((category, i) => `<div class="category-display-row">
          <span>${escapeHtml(category || 'Uncategorized')}</span>
          <div class="category-default-controls">
            <label><input type="checkbox" aria-label="Display ${escapeAttr(category || 'Uncategorized')}" data-category-setting="display" data-category-index="${i}" ${categoryDefaults[category] === false ? '' : 'checked'}> Display</label>
            <label><input type="checkbox" aria-label="Override filter ${escapeAttr(category || 'Uncategorized')}" data-category-setting="override-filter" data-category-index="${i}" ${categoryFilterOverrides[category] === true ? 'checked' : ''}> Override filter</label>
          </div>
        </div>`).join('')}</details>`;
      for (const [categoryIndex, categoryName] of categories.entries()) {
        const projects = rows.filter(r => (r[6] || '') === categoryName);
        if (!rows.length) continue;
        html += `<section class="project-category" data-category-index="${categoryIndex}">
          <h3 class="project-category-heading"><button class="project-reorder-handle" data-reorder-kind="category" data-reorder-id="${categoryIndex}"
            aria-label="Reorder category ${escapeAttr(categoryName || 'Uncategorized')}" title="Drag to reorder, or use Up and Down arrow keys">&#9776;</button>${escapeHtml(categoryName || 'Uncategorized')}</h3>`;
        for (const r of projects) {
          const name = r[1], status = r[9] || r[2], mp = r[3], agent = r[4];
          html += `
          <div class="mgmt-row project-row" data-project-name="${escapeAttr(name)}" data-project-id="${escapeAttr(r[0])}" style="cursor:pointer">
            <button class="project-reorder-handle" data-reorder-kind="project" data-reorder-id="${escapeAttr(r[0])}"
              aria-label="Reorder project ${escapeAttr(name)}" title="Drag within category, or use Up and Down arrow keys">&#9776;</button>
            <span class="mgmt-name">${escapeHtml(name)}</span>
            <span class="mgmt-badge ${status}">${escapeHtml(status)}</span>
            ${r.length > 8 ? `<span class="mgmt-detail project-counts">${escapeHtml(r[7])} active · ${escapeHtml(r[8])} completed</span>` : ''}
            ${mp ? `<span class="mgmt-detail">${escapeHtml(mp)}</span>` : ''}
            ${agent ? `<span class="mgmt-detail">${escapeHtml(agent)}</span>` : ''}
            <span class="mgmt-actions">
              <button type="button" data-action="artifacts">Artifacts</button>
              <button data-proj-name="${escapeAttr(name)}" data-action="edit">Edit</button>
              <button data-proj-name="${escapeAttr(name)}" data-action="delete" class="danger">Delete</button>
            </span>
          </div>`;
        }
        html += '</section>';
      }
      if (!rows.length) html += '<div class="empty-state">No projects</div>';
      container.innerHTML = html;
      container.querySelectorAll('[data-category-setting]').forEach(input => {
        input.addEventListener('change', async () => {
          const checked = input.checked;
          input.disabled = true;
          try {
            const response = await apiCall('update', 'category', [
              '--name=' + categories[Number(input.dataset.categoryIndex)], '--' + input.dataset.categorySetting + '=' + checked,
            ]);
            if (response.status === 'error') throw new Error(response.message);
            await loadProjects();
          } catch (error) {
            input.checked = !checked;
            alert('Error updating category defaults: ' + error.message);
          } finally {
            input.disabled = false;
          }
        });
      });
      // Click row to filter dashboard by project.
      container.querySelectorAll('.project-row').forEach(row => {
        row.addEventListener('click', (e) => {
          if (e.target.closest('.mgmt-actions, .project-reorder-handle')) return;
          const projName = row.dataset.projectName;
          selectOnlyProject(projName);
          hideProjectsView();
        });
      });
      container.querySelectorAll('.mgmt-actions button').forEach(btn => {
        btn.addEventListener('click', (e) => {
          e.stopPropagation();
          const projName = btn.dataset.projName;
          const action = btn.dataset.action;
          if (action === 'edit') showEditProjectModal(projName);
          else if (action === 'delete') deleteProject(projName);
          else if (action === 'artifacts') {
            const row = btn.closest('.project-row');
            openArtifactsModal(row.dataset.projectId, row.dataset.projectName);
          }
        });
      });
      setupProjectReordering(container, rows, categories);
      applyMgmtCursor(container, false);
    } catch (e) {
      container.innerHTML = `<div class="empty-state">Error: ${escapeHtml(e.message)}</div>`;
    }
  }

  function setupProjectReordering(container, rows, categories) {
    let saving = false;
    const scroller = container.parentElement;
    const handles = container.querySelectorAll('.project-reorder-handle');
    handles.forEach(handle => {
      const kind = handle.dataset.reorderKind;
      const id = handle.dataset.reorderId;
      const source = handle.closest(kind === 'project' ? '.project-row' : '.project-category');
      const peers = kind === 'project'
        ? Array.from(source.parentElement.querySelectorAll('.project-row'))
        : Array.from(container.querySelectorAll('.project-category'));
      const itemID = element => kind === 'project' ? element.dataset.projectId : element.dataset.categoryIndex;
      let drag = null;
      const clearTarget = () => {
        drag?.target?.classList.remove('reorder-before', 'reorder-after');
      };
      const updateTarget = () => {
        clearTarget();
        const target = document.elementFromPoint(drag.x, drag.y)?.closest(
          kind === 'project' ? '.project-row' : '.project-category');
        drag.target = peers.includes(target) && target !== source ? target : null;
        if (drag.target) {
          const rect = (kind === 'category' ? target.querySelector('.project-category-heading') : target).getBoundingClientRect();
          drag.after = drag.y > rect.top + rect.height / 2;
          target.classList.add(drag.after ? 'reorder-after' : 'reorder-before');
        }
      };
      const scroll = () => {
        const rect = scroller.getBoundingClientRect();
        const delta = drag.y < rect.top + 44 ? -12 : drag.y > rect.bottom - 44 ? 12 : 0;
        if (delta) {
          scroller.scrollTop += delta;
          updateTarget();
        }
        drag.frame = requestAnimationFrame(scroll);
      };
      const cancel = () => {
        clearTarget();
        if (drag) cancelAnimationFrame(drag.frame);
        drag = null;
      };
      const save = async (target, after) => {
        if (saving || target === source) return;
        const order = kind === 'project' ? rows.map(row => row[0]) : categories.map((_, i) => String(i));
        order.splice(order.indexOf(id), 1);
        order.splice(order.indexOf(itemID(target)) + Number(after), 0, id);
        saving = true;
        handles.forEach(button => { button.disabled = true; });
        const scrollTop = scroller.scrollTop;
        try {
          const response = await apiCall('reorder', kind, [
            '--order=' + JSON.stringify(kind === 'project' ? order : order.map(index => categories[Number(index)])),
          ]);
          if (response.status === 'error') throw new Error(response.message);
          await loadProjectsList();
          scroller.scrollTop = scrollTop;
          Array.from(container.querySelectorAll('.project-reorder-handle')).find(button =>
            button.dataset.reorderKind === kind && button.dataset.reorderId ===
              (kind === 'project' ? id : String(order.indexOf(id))))?.focus({ preventScroll: true });
        } catch (error) {
          alert('Error saving order: ' + error.message);
        } finally {
          saving = false;
          handles.forEach(button => { button.disabled = false; });
        }
      };
      handle.addEventListener('click', event => event.stopPropagation());
      handle.addEventListener('keydown', event => {
        if (event.key !== 'ArrowUp' && event.key !== 'ArrowDown') return;
        event.preventDefault();
        event.stopPropagation();
        const after = event.key === 'ArrowDown';
        const target = peers[peers.indexOf(source) + (after ? 1 : -1)];
        if (target) return save(target, after);
      });
      handle.addEventListener('pointerdown', event => {
        if (event.button !== 0 || saving || drag) return;
        event.stopPropagation();
        drag = { pointerId: event.pointerId, x: event.clientX, y: event.clientY, active: false, target: null, after: false };
        handle.setPointerCapture(event.pointerId);
      });
      handle.addEventListener('pointermove', event => {
        if (!drag || event.pointerId !== drag.pointerId) return;
        if (!drag.active && Math.hypot(event.clientX - drag.x, event.clientY - drag.y) < 5) return;
        if (!drag.active) drag.frame = requestAnimationFrame(scroll);
        drag.active = true;
        drag.x = event.clientX;
        drag.y = event.clientY;
        event.preventDefault();
        updateTarget();
      });
      handle.addEventListener('pointerup', event => {
        if (!drag || event.pointerId !== drag.pointerId) return;
        const { target, after } = drag;
        cancel();
        if (target) return save(target, after);
      });
      handle.addEventListener('pointercancel', cancel);
      handle.addEventListener('lostpointercapture', cancel);
    });
  }

  async function deleteProject(name) {
    if (!confirm('Delete project "' + name + '"?')) return;
    try {
      const resp = await apiCall('delete', 'project', [name]);
      if (resp.status === 'error') alert('Error: ' + resp.message);
      else loadProjectsList();
    } catch (e) { alert('Error: ' + e.message); }
  }

  let projFormState = { selectedMP: '', currentPath: '', moneypennies: [] };

  function projectCategoryField(id, value = '') {
    const categories = [...new Set(projectsCache.map(p => p.category).filter(Boolean))].sort((a, b) => a.localeCompare(b));
    return `<label for="${id}">Category</label>
      <input id="${id}" list="${id}-options" value="${escapeAttr(value)}" placeholder="Uncategorized">
      <datalist id="${id}-options">${categories.map(category => `<option value="${escapeAttr(category)}"></option>`).join('')}</datalist>`;
  }

  async function showCreateProjectModal() {
    projFormState = { selectedMP: '', currentPath: '', moneypennies: [] };

    // Load moneypennies for dropdown.
    try {
      const resp = await apiCall('list', 'moneypenny', []);
      if (resp.status === 'ok' && resp.data && resp.data.rows) {
        projFormState.moneypennies = resp.data.rows.map(r => ({
          name: r[0], type: r[1], isDefault: r[3] === '*',
        }));
        const def = projFormState.moneypennies.find(m => m.isDefault);
        if (def) projFormState.selectedMP = def.name;
        else if (projFormState.moneypennies.length > 0) projFormState.selectedMP = projFormState.moneypennies[0].name;
      }
    } catch (e) { /* ignore */ }

    const mpOpts = projFormState.moneypennies
      .map(m => `<option value="${escapeAttr(m.name)}"${m.name === projFormState.selectedMP ? ' selected' : ''}>${escapeHtml(m.name)} (${escapeHtml(m.type)})</option>`).join('');

    renderWizardModal(`
      <h3>New Project</h3>
      <label for="proj-name">Name *</label>
      <input id="proj-name" type="text" placeholder="my-project">
      ${projectCategoryField('proj-category')}
      <label for="proj-mp">Default Moneypenny</label>
      <select id="proj-mp"><option value="">(none)</option>${mpOpts}</select>
      <label>Path</label>
      <div style="display:flex;align-items:center;gap:8px;margin-bottom:4px">
        <input id="proj-path" type="text" placeholder="(none)" style="flex:1" readonly>
        <button class="btn-muted" id="proj-browse-btn">Browse</button>
      </div>
      <div id="proj-dir-browser" style="display:none">
        <div class="dir-current" id="proj-dir-current"></div>
        <div class="dir-browser" id="proj-dirs"></div>
      </div>
      <label for="proj-agent">Agent</label>
      <input id="proj-agent" type="text" placeholder="Auto (use defaults)">
      <label for="proj-sysprompt">System Prompt</label>
      <textarea id="proj-sysprompt" rows="2" placeholder="(optional)"></textarea>
      <div class="modal-actions">
        <button class="btn-muted" onclick="window._qewCloseWizard()">Cancel</button>
        <button class="btn" id="proj-submit">Create</button>
      </div>
    `);

    document.getElementById('proj-browse-btn').addEventListener('click', () => {
      const mp = document.getElementById('proj-mp').value;
      if (!mp) { alert('Select a moneypenny first to browse paths'); return; }
      projFormState.selectedMP = mp;
      if (!projFormState.currentPath) projFormState.currentPath = '~';
      document.getElementById('proj-dir-browser').style.display = 'block';
      loadProjDirBrowser();
    });

    document.getElementById('proj-submit').addEventListener('click', submitCreateProject);
  }

  async function loadProjDirBrowser() {
    const dirsEl = document.getElementById('proj-dirs');
    const currentEl = document.getElementById('proj-dir-current');
    dirsEl.innerHTML = '<div class="loading">Loading...</div>';
    currentEl.textContent = '📂 ' + projFormState.currentPath;

    try {
      const resp = await apiCall('list-directory', '', ['-m', projFormState.selectedMP, '--path', projFormState.currentPath]);
      if (resp.status === 'ok' && resp.data) {
        projFormState.currentPath = resp.data.path || projFormState.currentPath;
        currentEl.textContent = '📂 ' + projFormState.currentPath;
        document.getElementById('proj-path').value = projFormState.currentPath;
        const entries = (resp.data.entries || []).filter(e => e.is_dir);
        let html = '<div class="dir-entry" data-path="..">📁 ..</div>';
        for (const entry of entries) {
          html += `<div class="dir-entry" data-path="${escapeAttr(entry.name)}">📁 ${escapeHtml(entry.name)}</div>`;
        }
        dirsEl.innerHTML = html;
        dirsEl.querySelectorAll('.dir-entry').forEach(el => {
          el.addEventListener('click', () => {
            const name = el.dataset.path;
            if (name === '..') {
              const parts = projFormState.currentPath.split('/');
              parts.pop();
              projFormState.currentPath = parts.join('/') || '/';
            } else {
              projFormState.currentPath = projFormState.currentPath.replace(/\/$/, '') + '/' + name;
            }
            loadProjDirBrowser();
          });
        });
      } else {
        const errMsg = resp.message ? escapeHtml(resp.message) : 'Could not list directory';
        dirsEl.innerHTML = `<div class="empty-state">${errMsg}</div>`;
      }
    } catch (e) {
      dirsEl.innerHTML = `<div class="empty-state">Error: ${escapeHtml(e.message)}</div>`;
    }
  }

  async function submitCreateProject() {
    const name = document.getElementById('proj-name').value.trim();
    if (!name) { alert('Name is required'); return; }
    const args = ['--name', name];
    const category = document.getElementById('proj-category').value.trim();
    if (category) args.push('--category', category);
    const mp = document.getElementById('proj-mp').value;
    if (mp) args.push('-m', mp);
    const path = document.getElementById('proj-path').value.trim();
    if (path) args.push('--path', path);
    const agent = document.getElementById('proj-agent').value.trim();
    if (agent) args.push('--agent', agent);
    const sysprompt = document.getElementById('proj-sysprompt').value.trim();
    if (sysprompt) args.push('--system-prompt', sysprompt);

    const btn = document.getElementById('proj-submit');
    btn.disabled = true;
    btn.textContent = 'Creating...';
    try {
      const resp = await apiCall('create', 'project', args);
      if (resp.status === 'error') {
        alert('Error: ' + resp.message);
        btn.disabled = false;
        btn.textContent = 'Create';
        return;
      }
      closeWizard();
      await loadProjects();
      loadProjectsList();
    } catch (e) {
      alert('Error: ' + e.message);
      btn.disabled = false;
      btn.textContent = 'Create';
    }
  }

  async function showEditProjectModal(name) {
    const proj = projectsCache.find(p => p.name === name);
    projFormState = { selectedMP: proj ? proj.moneypenny : '', currentPath: proj ? proj.paths : '', moneypennies: [] };

    // Load moneypennies for dropdown.
    try {
      const resp = await apiCall('list', 'moneypenny', []);
      if (resp.status === 'ok' && resp.data && resp.data.rows) {
        projFormState.moneypennies = resp.data.rows.map(r => ({ name: r[0], type: r[1], isDefault: r[3] === '*' }));
      }
    } catch (e) { /* ignore */ }

    const mpOpts = projFormState.moneypennies
      .map(m => `<option value="${escapeAttr(m.name)}"${m.name === projFormState.selectedMP ? ' selected' : ''}>${escapeHtml(m.name)} (${escapeHtml(m.type)})</option>`).join('');

    renderWizardModal(`
      <h3>Edit Project</h3>
      <label for="eproj-name">Name</label>
      <input id="eproj-name" type="text" value="${escapeAttr(proj ? proj.name : name)}">
      ${projectCategoryField('eproj-category', proj?.category || '')}
      <label for="eproj-status">Status</label>
      <select id="eproj-status">
        <option value="active"${proj && proj.status === 'active' ? ' selected' : ''}>Active</option>
        <option value="paused"${proj && proj.status === 'paused' ? ' selected' : ''}>Paused</option>
        <option value="done"${proj && proj.status === 'done' ? ' selected' : ''}>Done</option>
      </select>
      <label for="eproj-mp">Default Moneypenny</label>
      <select id="eproj-mp"><option value="">(none)</option>${mpOpts}</select>
      <label>Path</label>
      <div style="display:flex;align-items:center;gap:8px;margin-bottom:4px">
        <input id="eproj-path" type="text" value="${escapeAttr(proj ? proj.paths : '')}" style="flex:1" readonly>
        <button class="btn-muted" id="eproj-browse-btn">Browse</button>
      </div>
      <div id="eproj-dir-browser" style="display:none">
        <div class="dir-current" id="eproj-dir-current"></div>
        <div class="dir-browser" id="eproj-dirs"></div>
      </div>
      <label for="eproj-agent">Agent</label>
      <input id="eproj-agent" type="text" value="${escapeAttr(proj ? proj.agent : '')}">
      <div class="modal-actions">
        <button class="btn-muted" onclick="window._qewCloseWizard()">Cancel</button>
        <button class="btn" id="eproj-submit">Save</button>
      </div>
    `);

    document.getElementById('eproj-browse-btn').addEventListener('click', () => {
      const mp = document.getElementById('eproj-mp').value;
      if (!mp) { alert('Select a moneypenny first to browse paths'); return; }
      projFormState.selectedMP = mp;
      if (!projFormState.currentPath) projFormState.currentPath = '~';
      document.getElementById('eproj-dir-browser').style.display = 'block';
      loadEditProjDirBrowser();
    });

    document.getElementById('eproj-submit').addEventListener('click', async () => {
      const args = [name];
      const newName = document.getElementById('eproj-name').value.trim();
      if (newName && newName !== name) args.push('--name', newName);
      const category = document.getElementById('eproj-category').value.trim();
      if (proj && category !== (proj.category || '')) args.push('--category=' + category);
      const status = document.getElementById('eproj-status').value;
      if (proj && status !== proj.status) args.push('--status', status);
      const mp = document.getElementById('eproj-mp').value;
      if (proj && mp !== proj.moneypenny) args.push('-m', mp);
      const agent = document.getElementById('eproj-agent').value.trim();
      if (proj && agent !== proj.agent) args.push('--agent=' + agent);
      const path = document.getElementById('eproj-path').value.trim();
      if (proj && path !== proj.paths) args.push('--path', path);

      if (args.length <= 1) { closeWizard(); return; }

      const btn = document.getElementById('eproj-submit');
      btn.disabled = true;
      btn.textContent = 'Saving...';
      try {
        const resp = await apiCall('update', 'project', args);
        if (resp.status === 'error') {
          alert('Error: ' + resp.message);
          btn.disabled = false;
          btn.textContent = 'Save';
          return;
        }
        closeWizard();
        await loadProjects();
        loadProjectsList();
      } catch (e) {
        alert('Error: ' + e.message);
        btn.disabled = false;
        btn.textContent = 'Save';
      }
    });
  }

  async function loadEditProjDirBrowser() {
    const dirsEl = document.getElementById('eproj-dirs');
    const currentEl = document.getElementById('eproj-dir-current');
    dirsEl.innerHTML = '<div class="loading">Loading...</div>';
    currentEl.textContent = '📂 ' + projFormState.currentPath;

    try {
      const resp = await apiCall('list-directory', '', ['-m', projFormState.selectedMP, '--path', projFormState.currentPath]);
      if (resp.status === 'ok' && resp.data) {
        projFormState.currentPath = resp.data.path || projFormState.currentPath;
        currentEl.textContent = '📂 ' + projFormState.currentPath;
        document.getElementById('eproj-path').value = projFormState.currentPath;
        const entries = (resp.data.entries || []).filter(e => e.is_dir);
        let html = '<div class="dir-entry" data-path="..">📁 ..</div>';
        for (const entry of entries) {
          html += `<div class="dir-entry" data-path="${escapeAttr(entry.name)}">📁 ${escapeHtml(entry.name)}</div>`;
        }
        dirsEl.innerHTML = html;
        dirsEl.querySelectorAll('.dir-entry').forEach(el => {
          el.addEventListener('click', () => {
            const entryName = el.dataset.path;
            if (entryName === '..') {
              const parts = projFormState.currentPath.split('/');
              parts.pop();
              projFormState.currentPath = parts.join('/') || '/';
            } else {
              projFormState.currentPath = projFormState.currentPath.replace(/\/$/, '') + '/' + entryName;
            }
            loadEditProjDirBrowser();
          });
        });
      } else {
        const errMsg = resp.message ? escapeHtml(resp.message) : 'Could not list directory';
        dirsEl.innerHTML = `<div class="empty-state">${errMsg}</div>`;
      }
    } catch (e) {
      dirsEl.innerHTML = `<div class="empty-state">Error: ${escapeHtml(e.message)}</div>`;
    }
  }

  // --- Traits Management ---

  function showTraitsView() {
    document.getElementById('dashboard-view').style.display = 'none';
    document.getElementById('traits-view').style.display = 'flex';
    stopDashboardPoll();
    mgmtCursor = 0;
    loadTraitsList();
  }

  function hideTraitsView() {
    document.getElementById('traits-view').style.display = 'none';
    document.getElementById('dashboard-view').style.display = 'flex';
    loadTraitsCache(); // refresh cache
    loadDashboard();
    startDashboardPoll();
  }

  async function loadTraitsList() {
    const container = document.getElementById('trait-content');
    container.innerHTML = '<div class="loading">Loading...</div>';
    try {
      const resp = await apiCall('list', 'trait', []);
      if (resp.status === 'error') {
        container.innerHTML = `<div class="empty-state">Error: ${escapeHtml(resp.message)}</div>`;
        return;
      }
      const rows = (resp.data && resp.data.rows) || [];
      traitsCache = rows.map(r => ({ id: r[0], name: r[1], preview: r[2], def: r[3] === 'yes' }));
      if (rows.length === 0) {
        container.innerHTML = '<div class="empty-state">No traits. Create one to get started.</div>';
        return;
      }
      let html = '';
      for (const r of rows) {
        const id = r[0], name = r[1], preview = r[2], def = r[3] === 'yes';
        html += `
          <div class="mgmt-row">
            <span class="mgmt-name">${escapeHtml(name)}${def ? ' <span title="Enabled by default for new agents" style="color:var(--accent)">✔</span>' : ''}</span>
            <span class="mgmt-detail" style="flex:1">${escapeHtml(preview)}</span>
            <span class="mgmt-actions">
              <button data-trait-id="${escapeAttr(id)}" data-action="edit">Edit</button>
              <button data-trait-id="${escapeAttr(id)}" data-trait-name="${escapeAttr(name)}" data-action="delete" class="danger">Delete</button>
            </span>
          </div>`;
      }
      container.innerHTML = html;
      container.querySelectorAll('.mgmt-actions button').forEach(btn => {
        btn.addEventListener('click', (e) => {
          e.stopPropagation();
          const id = btn.dataset.traitId;
          const action = btn.dataset.action;
          if (action === 'edit') showEditTraitModal(id);
          else if (action === 'delete') deleteTrait(id, btn.dataset.traitName);
        });
      });
      applyMgmtCursor(container, false);
    } catch (e) {
      container.innerHTML = `<div class="empty-state">Error: ${escapeHtml(e.message)}</div>`;
    }
  }

  async function deleteTrait(id, name) {
    if (!confirm('Delete trait "' + (name || id) + '"?')) return;
    try {
      const resp = await apiCall('delete', 'trait', [id]);
      if (resp.status === 'error') alert('Error: ' + resp.message);
      else loadTraitsList();
    } catch (e) { alert('Error: ' + e.message); }
  }

  function showCreateTraitModal() {
    renderWizardModal(`
      <h3>New Trait</h3>
      <label for="trait-name">Name *</label>
      <input id="trait-name" type="text" placeholder="e.g. Concise commits">
      <label for="trait-prompt">Prompt</label>
      <textarea id="trait-prompt" rows="14" placeholder="System-prompt snippet describing how the agent should behave..."></textarea>
      <div class="toggle-row"><input type="checkbox" id="trait-default"><label for="trait-default" style="margin:0;color:var(--text)">Enable by default for new agents</label></div>
      <div class="modal-actions">
        <button class="btn-muted" onclick="window._qewCloseWizard()">Cancel</button>
        <button class="btn" id="trait-submit">Create</button>
      </div>
    `);
    document.getElementById('trait-submit').addEventListener('click', async () => {
      const name = document.getElementById('trait-name').value.trim();
      if (!name) { alert('Name is required'); return; }
      const prompt = document.getElementById('trait-prompt').value;
      const def = document.getElementById('trait-default').checked;
      const btn = document.getElementById('trait-submit');
      btn.disabled = true; btn.textContent = 'Creating...';
      try {
        const resp = await apiCall('create', 'trait', ['--name', name, '--prompt', prompt, `--default=${def}`]);
        if (resp.status === 'error') {
          alert('Error: ' + resp.message);
          btn.disabled = false; btn.textContent = 'Create';
          return;
        }
        closeWizard();
        await loadTraitsCache();
        loadTraitsList();
      } catch (e) {
        alert('Error: ' + e.message);
        btn.disabled = false; btn.textContent = 'Create';
      }
    });
  }

  async function showEditTraitModal(id) {
    renderWizardModal(`<h3>Edit Trait</h3><div class="loading">Loading...</div>`);
    let t;
    try {
      const resp = await apiCall('show', 'trait', [id]);
      if (resp.status === 'error') {
        renderWizardModal(`<h3>Edit Trait</h3><div class="empty-state">Error: ${escapeHtml(resp.message)}</div>
          <div class="modal-actions"><button class="btn-muted" onclick="window._qewCloseWizard()">Close</button></div>`);
        return;
      }
      t = resp.data || {};
    } catch (e) {
      renderWizardModal(`<h3>Edit Trait</h3><div class="empty-state">Error: ${escapeHtml(e.message)}</div>
        <div class="modal-actions"><button class="btn-muted" onclick="window._qewCloseWizard()">Close</button></div>`);
      return;
    }
    renderWizardModal(`
      <h3>Edit Trait</h3>
      <label for="trait-name">Name</label>
      <input id="trait-name" type="text" value="${escapeAttr(t.name || '')}">
      <label for="trait-prompt">Prompt</label>
      <textarea id="trait-prompt" rows="14">${escapeHtml(t.prompt || '')}</textarea>
      <div class="toggle-row"><input type="checkbox" id="trait-default"${t.enabled_by_default ? ' checked' : ''}><label for="trait-default" style="margin:0;color:var(--text)">Enable by default for new agents</label></div>
      <div class="modal-actions">
        <button class="btn-muted" onclick="window._qewCloseWizard()">Cancel</button>
        <button class="btn" id="trait-submit">Save</button>
      </div>
    `);
    document.getElementById('trait-submit').addEventListener('click', async () => {
      const args = [id];
      const name = document.getElementById('trait-name').value.trim();
      if (name !== (t.name || '')) args.push('--name', name);
      const prompt = document.getElementById('trait-prompt').value;
      if (prompt !== (t.prompt || '')) args.push('--prompt', prompt);
      const def = document.getElementById('trait-default').checked;
      if (def !== !!t.enabled_by_default) args.push(`--default=${def}`);
      if (args.length <= 1) { closeWizard(); return; }
      const btn = document.getElementById('trait-submit');
      btn.disabled = true; btn.textContent = 'Saving...';
      try {
        const resp = await apiCall('update', 'trait', args);
        if (resp.status === 'error') {
          alert('Error: ' + resp.message);
          btn.disabled = false; btn.textContent = 'Save';
          return;
        }
        closeWizard();
        await loadTraitsCache();
        loadTraitsList();
      } catch (e) {
        alert('Error: ' + e.message);
        btn.disabled = false; btn.textContent = 'Save';
      }
    });
  }

  // --- Polling ---

  function clearBackendRecovery() {
    if (backendRecoveryTimer) {
      clearTimeout(backendRecoveryTimer);
      backendRecoveryTimer = null;
    }
  }

  function scheduleBackendRecovery() {
    if (!PUSH_FIRST || backendRecoveryTimer) return;
    backendRecoveryTimer = setTimeout(() => {
      backendRecoveryTimer = null;
      return currentSession ? loadChat() : loadDashboard();
    }, 1000);
  }

  function connectPushStream() {
    if (ws && (ws.readyState === WebSocket.OPEN || ws.readyState === WebSocket.CONNECTING)) return;
    const generation = ++pushGeneration;
    const scheme = window.location.protocol === 'https:' ? 'wss://' : 'ws://';
    const socket = new WebSocket(scheme + window.location.host + '/ws');
    ws = socket;
    socket.onopen = () => {
      if (generation !== pushGeneration || ws !== socket) {
        socket.close();
        return;
      }
      // Socket liveness does not imply end-to-end Moneypenny event delivery.
      stopChatPoll();
      stopDashboardPoll();
      if (pushHeartbeatTimer) clearInterval(pushHeartbeatTimer);
      pushHeartbeatTimer = setInterval(() => {
        if (ws && ws.readyState === WebSocket.OPEN) {
          try { ws.send(JSON.stringify({verb: 'ping'})); } catch (_) { socket.close(); }
        }
      }, 20000);
      requestActiveWatch();
      // Events are invalidation hints and may have been lost while the socket
      // was reconnecting. Re-read the active lane immediately.
      if (currentSession) loadChat();
      else loadDashboard();
    };
    socket.onmessage = event => {
      if (generation !== pushGeneration || ws !== socket) return;
      let msg;
      try { msg = JSON.parse(event.data); } catch (_) { return; }
      if (msg.verb === 'pong') return;
      if (msg.verb === 'watch' && msg.noun === 'session' && msg.status === 'ok' &&
          msg.request_id === activeWatchRequestID && msg.data &&
          msg.data.session_id === currentSession) {
        activeWatchID = msg.data.watch_id || null;
        activeWatchRequestID = null;
        return;
      }
      if (msg.verb === 'watch' && msg.noun === 'session' && msg.status === 'ok' &&
          msg.data && msg.data.watch_id &&
          (msg.request_id !== activeWatchRequestID || msg.data.session_id !== currentSession)) {
        try {
          if (ws && ws.readyState === WebSocket.OPEN) {
            ws.send(JSON.stringify({verb: 'unwatch', noun: 'watch', args: [msg.data.watch_id]}));
          }
        } catch (_) {}
        return;
      }
      if (msg.event === 'resync_required') {
        if (currentSession) loadChat(); else loadDashboard();
        return;
      }
      if (msg.event === 'avatars_changed') {
        refreshAvatars();
        return;
      }
      if (msg.event === 'chat_queue') {
        if (currentSession && msg.session_id === currentSession) refreshQueuedChat(currentSession, chatGeneration);
        return;
      }
      if (msg.event === 'session_attention' && msg.session_id && currentSession && msg.session_id !== currentSession) {
        loadAttention(msg.session_id);
        return;
      }
      if (currentSession && msg.session_id === currentSession && msg.data &&
          msg.data.reset_required) {
        chatConversation = [];
        chatTotal = 0;
        delete sessionWatermarks[currentSession];
        renderChat(false);
        return;
      }
      if (currentSession && msg.session_id === currentSession && msg.data &&
          typeof msg.data.revision === 'number') {
        const seen = sessionWatermarks[currentSession];
        if (seen && seen.generation === (msg.data.generation || 0) &&
            msg.data.revision <= seen.revision) return;
      }
      // Broadcasts are hints, not transcript payloads. Fetch only the active
      // lane and let the normal generation/session guard reject stale results.
      if (msg.noun === 'dashboard' || msg.verb === 'refresh') {
        if (currentSession) loadChat();
        else loadDashboard();
      } else if (currentSession && msg.data && msg.data.session_id === currentSession) {
        loadChat();
      } else if (currentSession && msg.session_id === currentSession) {
        loadChat();
      }
    };
    socket.onclose = () => {
      if (generation !== pushGeneration || ws !== socket) return;
      ws = null;
      activeWatchID = null;
      activeWatchRequestID = null;
      if (pushHeartbeatTimer) { clearInterval(pushHeartbeatTimer); pushHeartbeatTimer = null; }
      if (PUSH_FIRST) {
        // Unhealthy push-first clients use only bounded recovery polling.
        if (currentSession) startChatPoll();
        else startDashboardPoll();
      } else {
        // Legacy clients retain their original frequent full polling cadence.
        if (currentSession) startLegacyChatPoll();
        else startLegacyDashboardPoll();
      }
      // Do not wait for the first interval: the authoritative HTTP read also
      // closes the gap between the last hint and this disconnect.
      if (currentSession) loadChat();
      else loadDashboard();
      if (pushReconnectTimer) clearTimeout(pushReconnectTimer);
      pushReconnectTimer = setTimeout(connectPushStream, 1000);
    };
    socket.onerror = () => { try { socket.close(); } catch (_) {} };
  }

  function startDashboardPoll() {
    stopChatPoll();
    stopDashboardPoll();
    if (PUSH_FIRST && ws && ws.readyState === WebSocket.OPEN) return;
    pollTimer = setInterval(loadDashboard, PUSH_FIRST ? RECOVERY_POLL_INTERVAL : POLL_INTERVAL);
  }

  function startLegacyDashboardPoll() {
    stopChatPoll();
    stopDashboardPoll();
    pollTimer = setInterval(loadDashboard, POLL_INTERVAL);
  }

  function stopDashboardPoll() {
    if (pollTimer) { clearInterval(pollTimer); pollTimer = null; }
  }

  function startChatPoll() {
    stopDashboardPoll();
    stopChatPoll();
    if (PUSH_FIRST && ws && ws.readyState === WebSocket.OPEN) return;
    chatPollTimer = setInterval(loadChat, PUSH_FIRST ? RECOVERY_POLL_INTERVAL : 3000);
  }

  function startLegacyChatPoll() {
    stopDashboardPoll();
    stopChatPoll();
    chatPollTimer = setInterval(loadChat, 3000);
  }

  function stopChatPoll() {
    if (chatPollTimer) { clearInterval(chatPollTimer); chatPollTimer = null; }
    if (todoRefreshTimer !== null) { clearTimeout(todoRefreshTimer); todoRefreshTimer = null; }
  }

  // --- Helpers ---

  function relativeTime(ts) {
    if (!ts) return '';
    // Try parsing "Jan 02 15:04" (add current year) or ISO format.
    let d;
    const isoMatch = ts.match(/^\d{4}-\d{2}-\d{2}/);
    if (isoMatch) {
      d = new Date(ts);
    } else {
      // "Jan 02 15:04" format — add current year.
      d = new Date(ts + ' ' + new Date().getFullYear());
      if (isNaN(d.getTime())) return ts;
      // If parsed date is more than 1 day in the future, it's probably last year.
      if (d > new Date(Date.now() + 86400000)) {
        d = new Date(ts + ' ' + (new Date().getFullYear() - 1));
      }
    }
    if (isNaN(d.getTime())) return ts;
    const secs = (Date.now() - d.getTime()) / 1000;
    if (secs < 60) return 'just now';
    if (secs < 3600) return Math.floor(secs / 60) + 'm ago';
    if (secs < 86400) return Math.floor(secs / 3600) + 'h ago';
    if (secs < 604800) return Math.floor(secs / 86400) + 'd ago';
    return d.toLocaleDateString('en-US', { month: 'short', day: '2-digit' });
  }

  // formatTurnTime renders a raw UTC ISO turn timestamp as local wall-clock time
  // (e.g. "15:04:05"). Timestamps not from today are prefixed with a friendly
  // date ("Yesterday - 15:04:05", "Aug 21 - …", or "Jan 02, 2025 - …" when the
  // year differs). Falls back to the raw string if unparsable.
  function formatTurnTime(iso) {
    if (!iso) return '';
    const d = new Date(iso);
    if (isNaN(d.getTime())) return iso;
    const clock = d.toLocaleTimeString('en-US', {
      hour: '2-digit', minute: '2-digit', second: '2-digit', hour12: false,
    });
    const now = new Date();
    const sameDay = (a, b) =>
      a.getFullYear() === b.getFullYear() &&
      a.getMonth() === b.getMonth() &&
      a.getDate() === b.getDate();
    if (sameDay(d, now)) return clock;
    const yesterday = new Date(now);
    yesterday.setDate(now.getDate() - 1);
    if (sameDay(d, yesterday)) return 'Yesterday - ' + clock;
    const opts = d.getFullYear() === now.getFullYear()
      ? { month: 'short', day: '2-digit' }
      : { month: 'short', day: '2-digit', year: 'numeric' };
    return d.toLocaleDateString('en-US', opts) + ' - ' + clock;
  }

  // formatScheduleTime renders an RFC3339 schedule timestamp as a friendly local
  // date/time (e.g. "Jun 23, 15:00"). Falls back to the raw string if unparsable.
  function formatScheduleTime(iso) {
    if (!iso) return '';
    const d = new Date(iso);
    if (isNaN(d.getTime())) return iso;
    return d.toLocaleString('en-US', {
      month: 'short', day: '2-digit', hour: '2-digit', minute: '2-digit', hour12: false,
    });
  }

  // defaultScheduleLocal returns a "YYYY-MM-DDTHH:MM" string one hour from now in
  // local time, for seeding the datetime-local input in the New task form.
  function defaultScheduleLocal() {
    const d = new Date(Date.now() + 3600000);
    const pad = n => String(n).padStart(2, '0');
    return `${d.getFullYear()}-${pad(d.getMonth() + 1)}-${pad(d.getDate())}T${pad(d.getHours())}:${pad(d.getMinutes())}`;
  }

  // isoToScheduleLocal converts an ISO timestamp to a "YYYY-MM-DDTHH:MM" string
  // in local time, for seeding the datetime-local input when editing a schedule.
  function isoToScheduleLocal(iso) {
    const d = new Date(iso);
    if (isNaN(d.getTime())) return defaultScheduleLocal();
    const pad = n => String(n).padStart(2, '0');
    return `${d.getFullYear()}-${pad(d.getMonth() + 1)}-${pad(d.getDate())}T${pad(d.getHours())}:${pad(d.getMinutes())}`;
  }

  function escapeHtml(s) {
    const div = document.createElement('div');
    div.textContent = s;
    return div.innerHTML;
  }

  function escapeAttr(s) {
    return s.replace(/&/g, '&amp;').replace(/"/g, '&quot;').replace(/'/g, '&#39;')
            .replace(/</g, '&lt;').replace(/>/g, '&gt;').replace(/`/g, '&#96;');
  }

  function safeLinkHref(url) {
    try {
      const parsed = new URL(url);
      return parsed.protocol === 'https:' || parsed.protocol === 'http:' ? escapeAttr(url) : '';
    } catch (_) {
      return '';
    }
  }

  function formatContent(text) {
    // All content is HTML-escaped first, then structural markdown is applied.
    // Since escapeHtml runs first, all user content is safe — regexes only
    // wrap already-escaped text in HTML tags.
    let html = escapeHtml(text).replace(/\0/g, '&#0;');
    const code = [];
    const protectCode = content => {
      code.push(content);
      return '\0' + (code.length - 1) + '\0';
    };
    // Keep code out of every later Markdown rule, including newline conversion.
    html = html.replace(/^ {0,3}(`{3,}|~{3,})[^\r\n]*\r?\n([\s\S]*?)(?:^ {0,3}\1[ \t]*(?=\r?$)|(?![\s\S]))/gm,
      (match, fence, content) => protectCode('<pre><code>' + content + '</code></pre>'));
    // Line-ending PowerShell backticks are literal, not multiline code delimiters.
    html = html.replace(/(^|[^`])(`+)(?!`)([^\r\n]*?)\2(?!`)/g,
      (match, prefix, delimiter, content) => prefix + protectCode('<code>' + content + '</code>'));
    // Headings: # ## ### #### (must be at start of line)
    html = html.replace(/(^|\n)####\s+(.+)/g, '$1<h4>$2</h4>');
    html = html.replace(/(^|\n)###\s+(.+)/g, '$1<h3>$2</h3>');
    html = html.replace(/(^|\n)##\s+(.+)/g, '$1<h2>$2</h2>');
    html = html.replace(/(^|\n)#\s+(.+)/g, '$1<h1>$2</h1>');
    // Blockquotes: consecutive lines starting with "> " (escaped to "&gt; ").
    // A bare "&gt;" is a blank quoted line. Group runs into one <blockquote>,
    // splitting paragraphs on blank quoted lines.
    html = html.replace(/(^|\n)((?:&gt;(?: .*)?(?:\n|$))+)/g, function(match, prefix, block) {
      const lines = block.replace(/\n$/, '').split('\n').map(l => l.replace(/^&gt;( ?)/, ''));
      const paras = [];
      let cur = [];
      for (const l of lines) {
        if (l === '') { if (cur.length) { paras.push(cur.join('\n')); cur = []; } }
        else cur.push(l);
      }
      if (cur.length) paras.push(cur.join('\n'));
      const inner = paras.map(p => `<p>${p}</p>`).join('');
      return prefix + '<blockquote>' + inner + '</blockquote>';
    });
    // Tables: lines of | col | col |
    html = html.replace(/(^|\n)(\|.+\|(?:\n\|.+\|)+)/g, function(match, prefix, table) {
      const rows = table.trim().split('\n');
      let out = '<table>';
      for (let i = 0; i < rows.length; i++) {
        const cells = rows[i].split('|').slice(1, -1);
        if (cells.every(c => /^\s*[-:]+\s*$/.test(c))) continue;
        const tag = i === 0 ? 'th' : 'td';
        // Cell content is already HTML-escaped from the initial escapeHtml call.
        out += '<tr>' + cells.map(c => `<${tag}>${c.trim()}</${tag}>`).join('') + '</tr>';
      }
      out += '</table>';
      return prefix + out;
    });
    // Bold: **...**
    html = html.replace(/\*\*([^*]+)\*\*/g, '<strong>$1</strong>');
    // Italic: *...* or _..._ (after bold so ** is already consumed). Requires
    // non-word boundaries and non-space inner edges so snake_case identifiers
    // and arithmetic like "2 * 3" are left untouched.
    html = html.replace(/(^|[^\w*])\*(\S|\S[^*\n]*?\S)\*(?!\w)/g, '$1<em>$2</em>');
    html = html.replace(/(^|[^\w_])_(\S|\S[^_\n]*?\S)_(?!\w)/g, '$1<em>$2</em>');
    // Links: [text](url) — opens in a new tab only for safe web URLs.
    html = html.replace(/\[([^\]]+)\]\(([^)]+)\)/g, function(match, label, url) {
      const href = safeLinkHref(url);
      return href ? `<a href="${href}" target="_blank" rel="noopener">${label}</a>` : match;
    });
    // Bare URLs: https://... or http://... (not already inside a tag)
    html = html.replace(/(^|[^"=])((https?:\/\/)[^\s<]+)/g, function(match, prefix, url) {
      const href = safeLinkHref(url);
      return href ? `${prefix}<a href="${href}" target="_blank" rel="noopener">${url}</a>` : match;
    });
    // CSS pre-wrap displays source newlines but does not represent them in the
    // HTML clipboard payload. Use explicit breaks so applications such as Teams
    // retain the intended paragraphs when a rendered message is pasted.
    return html.replace(/\n/g, '<br>').replace(/\0(\d+)\0/g, (match, index) => code[Number(index)]);
  }

  // --- Auto-resize textarea ---

  function autoResize(el) {
    el.style.height = 'auto';
    el.style.height = Math.min(el.scrollHeight, 120) + 'px';
  }

  // --- Notifications ---

  async function playNotificationSound() {
    if (!soundEnabled) return;
    try {
      await new Audio('james.wav').play();
    } catch (error) {
      console.warn('Unable to play notification sound', error);
    }
  }

  async function showNotification(sessionName, sessionId, label, reason) {
    playNotificationSound();
    const message = sessionName + ': ' + reason;
    // Pop-over notification — clickable to open session.
    const popover = document.createElement('div');
    popover.className = 'notification-popover';
    popover.textContent = label + ': ' + message;
    if (sessionId) {
      popover.addEventListener('click', () => {
        popover.remove();
        openChat(sessionId, sessionName);
      });
    }
    document.body.appendChild(popover);
    setTimeout(() => popover.classList.add('show'), 10);
    setTimeout(() => {
      popover.classList.remove('show');
      setTimeout(() => popover.remove(), 300);
    }, 4000);
    // Browser notification (works when tab is in background).
    if (typeof Notification === 'undefined' ||
        document.getElementById('push-toggle')?.getAttribute('aria-pressed') === 'true') return;
    try {
      if (Notification.permission === 'granted') {
        new Notification(label, { body: message });
      } else if (Notification.permission !== 'denied') {
        await Notification.requestPermission();
      }
    } catch (error) {
      console.warn('Unable to deliver browser notification', error);
    }
  }

  function toggleSound() {
    soundEnabled = !soundEnabled;
    const btn = document.getElementById('sound-toggle');
    btn.textContent = soundEnabled ? '🔔' : '🔕';
    btn.title = soundEnabled ? 'Sound on (click to mute)' : 'Sound off (click to unmute)';
  }

  function applyAvatarVersions(versions) {
    avatarVersions = versions;
    window.jamesAgentFace.setAvatars(versions);
    if (currentSession) {
      setChatTitle();
      renderChat(false);
    }
    else if (lastDashboardData) renderDashboard(lastDashboardData);
  }

  async function refreshAvatars() {
    const request = ++avatarRequest;
    try {
      const resp = await apiCall('list', 'avatar', []);
      if (resp.status !== 'ok' || !resp.data || typeof resp.data !== 'object' || Array.isArray(resp.data)) {
        throw new Error(resp.message || 'Avatar list unavailable');
      }
      if (request === avatarRequest) applyAvatarVersions(resp.data);
    } catch (error) {
      console.warn('Could not load avatars:', error.message);
    }
  }

  function openUserLabelModal() {
    openAvatarModal('user');
  }

  function openAvatarModal(id) {
    if (!id) return;
    const user = id === 'user';
    const faces = window.jamesAgentFace;
    const legacy = user && avatarVersions && !Object.hasOwn(avatarVersions, 'user') ? userPhoto : '';
    const hasPhoto = faces.avatarURL(id) || legacy;
    renderWizardModal(`
      <h3>${user ? 'Your conversation profile' : 'Agent avatar'}</h3>
      ${user ? `<label for="user-label-input">Name</label>
      <input id="user-label-input" type="text" value="${escapeAttr(userLabel === 'you' ? '' : userLabel)}" placeholder="you">` : ''}
      <div class="avatar-preview">${user ? faces.renderUserPhoto(userPhoto) : faces.render(id)}</div>
      <label for="user-photo-input">Photo (PNG, JPEG or WebP, up to 5 MiB)</label>
      <input id="user-photo-input" type="file" accept="image/png,image/jpeg,image/webp">
      ${hasPhoto ? `<label class="avatar-remove"><input id="user-photo-remove" type="checkbox"> ${user ? 'Remove current photo' : 'Restore generated avatar'}</label>` : ''}
      ${legacy ? '<small>Saving will move your existing browser photo to Hem.</small>' : ''}
      <div id="user-profile-error" role="status"></div>
      <div class="modal-actions">
        <button class="btn-muted" id="user-label-cancel">Cancel</button>
        <button class="btn" id="user-label-save">Save</button>
      </div>`);
    const input = document.getElementById('user-label-input');
    input?.focus();
    document.getElementById('user-label-cancel').addEventListener('click', closeWizard);
    const photoInput = document.getElementById('user-photo-input');
    const remove = document.getElementById('user-photo-remove');
    const error = document.getElementById('user-profile-error');
    const save = document.getElementById('user-label-save');
    save.addEventListener('click', async () => {
      save.disabled = true;
      error.textContent = '';
      const file = photoInput.files[0];
      try {
        const photo = file ? await faces.readPhoto(file) : remove?.checked ? '' : legacy || undefined;
        if (!save.isConnected) return;
        if (photo !== undefined) {
          const resp = await apiCall('set', 'avatar', [id, photo]);
          if (resp.status !== 'ok') throw new Error(resp.message || 'Could not save avatar');
          if (user) {
            userPhoto = '';
            localStorage.removeItem('qewUserPhoto');
          }
          ++avatarRequest;
          applyAvatarVersions({ ...avatarVersions, [id]: resp.data.version });
          refreshAvatars();
        }
        if (user) {
          const label = input.value.trim() || 'you';
          localStorage.setItem('qewUserLabel', label);
          userLabel = label;
        }
      } catch (e) {
        error.textContent = e.message;
        save.disabled = false;
        return;
      }
      if (save.isConnected) closeWizard();
      if (currentSession) renderChat(false);
    });
  }

  function toggleThoughts() {
    thoughtMode = nextThoughtMode();
    localStorage.setItem('qewThoughtMode', thoughtMode);
    syncThoughtsToggle();
    renderChat(false);
  }

  function nextThoughtMode() {
    return thoughtModes[(thoughtModes.indexOf(thoughtMode) + 1) % thoughtModes.length];
  }

  function toggleComposeMode() {
    if (!currentSession) return;
    multilineCompose = !multilineCompose;
    localStorage.setItem(`qewMultilineCompose:${currentSession}`, multilineCompose ? '1' : '0');
    syncComposeModeToggle();
  }

  function syncComposeModeToggle() {
    const btn = document.getElementById('chat-compose-mode');
    if (!btn) return;
    btn.classList.toggle('active', multilineCompose);
    btn.setAttribute('aria-pressed', String(multilineCompose));
    btn.title = multilineCompose
      ? 'Multiline mode: Enter adds a line; Cmd/Ctrl+Enter sends (Ctrl+P toggles)'
      : 'Send-on-Enter mode: Enter sends; Shift+Enter adds a line (Ctrl+P toggles)';
  }

  function syncThoughtsToggle() {
    const btn = document.getElementById('thoughts-toggle');
    if (!btn) return;
    btn.textContent = { Hidden: '💤', Compact: '💭', Full: '🧾', Historic: '📜' }[thoughtMode];
    btn.title = `Train of thought: ${thoughtMode} (click for ${nextThoughtMode()}) — T`;
    btn.setAttribute('aria-label', btn.title);
    btn.classList.toggle('active', thoughtMode !== 'Hidden');
  }

  function supportsTodos(agent) {
    return agent === 'copilot' || agent === 'opencode';
  }

  function syncTodosToggle() {
    const btn = document.getElementById('todos-toggle');
    if (!btn) return;
    btn.hidden = !supportsTodos(currentSessionAgent);
    btn.textContent = expandedTodos ? '☑️' : '⏹️';
    btn.title = expandedTodos ? 'Todos: Full (click for Compact)' : 'Todos: Compact (click for Full)';
    btn.setAttribute('aria-label', btn.title);
    btn.classList.toggle('active', expandedTodos);
  }

  function syncSchedulesToggle(schedules) {
    const btn = document.getElementById('schedules-toggle');
    const dot = document.getElementById('schedules-pending-dot');
    if (!btn || !dot) return;
    const count = Array.isArray(schedules) ? schedules.length : 0;
    dot.classList.toggle('active', count > 0);
    btn.title = count > 0
      ? `Scheduled tasks (${count} pending) — H`
      : 'Scheduled tasks — H';
    btn.setAttribute('aria-label', count > 0
      ? `Scheduled tasks, ${count} pending`
      : 'Scheduled tasks');
  }

  // --- Init ---

  document.getElementById('chat-back').addEventListener('click', closeChat);
  document.getElementById('chat-send').addEventListener('click', sendMessage);
  document.getElementById('chat-compose-mode').addEventListener('click', toggleComposeMode);
  document.getElementById('user-label-btn').addEventListener('click', openUserLabelModal);
  document.getElementById('sound-toggle').addEventListener('click', toggleSound);
  document.getElementById('passkey-mgmt-btn').addEventListener('click', openPasskeyModal);
  document.getElementById('thoughts-toggle').addEventListener('click', toggleThoughts);
  document.getElementById('todos-toggle').addEventListener('click', () => {
    expandedTodos = !expandedTodos;
    localStorage.setItem('qewExpandedTodos', expandedTodos ? '1' : '0');
    syncTodosToggle();
    renderChat(false);
  });
  document.getElementById('schedules-toggle').addEventListener('click', openSchedulesModal);
  document.getElementById('chat-messages').addEventListener('click', event => {
    const queueButton = event.target.closest('[data-edit-queued], [data-cancel-queued]');
    if (queueButton) manageQueuedMessage(queueButton);
    else deleteArtifact(event, currentSession);
  });
  syncThoughtsToggle();
  syncTodosToggle();
  syncSchedulesToggle([]);
  document.getElementById('new-session-btn').addEventListener('click', openCreateWizard);
  document.getElementById('nav-moneypennies-btn').addEventListener('click', showMoneypenniesView);
  document.getElementById('nav-ponsonbies-btn').addEventListener('click', showPonsonbiesView);
  document.getElementById('ponsonby-back-btn').addEventListener('click', hidePonsonbiesView);
  document.getElementById('ponsonby-add-btn').addEventListener('click', () => showPonsonbyForm());
  document.getElementById('ponsonby-refresh-btn').addEventListener('click', loadPonsonbies);
  document.getElementById('nav-projects-btn').addEventListener('click', showProjectsView);
  document.getElementById('nav-traits-btn').addEventListener('click', showTraitsView);
  const manageBtn = document.getElementById('manage-btn');
  const manageMenu = document.getElementById('manage-menu');
  function closeManageMenu() {
    manageMenu.classList.remove('open');
    manageBtn.setAttribute('aria-expanded', 'false');
  }
  manageBtn.addEventListener('click', e => {
    e.stopPropagation();
    const open = manageMenu.classList.toggle('open');
    manageBtn.setAttribute('aria-expanded', String(open));
  });
  document.addEventListener('click', closeManageMenu);
  manageMenu.addEventListener('click', closeManageMenu);
  manageBtn.parentElement.addEventListener('keydown', e => {
    if (e.key === 'Escape') {
      e.stopPropagation();
      closeManageMenu();
      manageBtn.focus();
    }
  });
  document.getElementById('dash-all-sessions-btn').addEventListener('click', e => {
    dashAllSessions = !dashAllSessions;
    e.currentTarget.textContent = dashAllSessions ? 'Workstreams' : 'All sessions';
    if (lastDashboardData) renderDashboard(lastDashboardData);
  });
  document.getElementById('dash-completed-btn').addEventListener('click', e => {
    dashShowCompleted = !dashShowCompleted;
    e.currentTarget.textContent = dashShowCompleted ? 'Hide completed' : 'Show completed';
    loadDashboard();
  });
  document.getElementById('dash-group-project-btn').addEventListener('click', e => {
    dashGroupByProject = !dashGroupByProject;
    e.currentTarget.setAttribute('aria-pressed', String(dashGroupByProject));
    if (lastDashboardData) renderDashboard(lastDashboardData);
  });
  document.getElementById('mp-back-btn').addEventListener('click', hideMoneypenniesView);
  document.getElementById('mp-add-btn').addEventListener('click', showAddMoneypennyModal);
  document.getElementById('proj-back-btn').addEventListener('click', hideProjectsView);
  document.getElementById('proj-add-btn').addEventListener('click', showCreateProjectModal);
  document.getElementById('trait-back-btn').addEventListener('click', hideTraitsView);
  document.getElementById('trait-add-btn').addEventListener('click', showCreateTraitModal);

  // Actions dropdown menu.
  const menuBtn = document.getElementById('chat-menu-btn');
  const menu = document.getElementById('chat-menu');
  menuBtn.addEventListener('click', (e) => {
    e.stopPropagation();
    menu.classList.toggle('open');
  });
  document.addEventListener('click', () => menu.classList.remove('open'));
  menu.addEventListener('click', (e) => {
    const btn = e.target.closest('[data-action]');
    if (!btn) return;
    menu.classList.remove('open');
    const action = btn.dataset.action;
    if (action === 'diff') showDiff();
    else if (action === 'git-log') showGitLog();
    else if (action === 'commit') showCommitModal(false);
    else if (action === 'commit-push') showCommitModal(true);
    else if (action === 'amend') gitAmend();
    else if (action === 'branch') showBranchModal();
    else if (action === 'push') gitPush();
    else if (action === 'new-subagent') createNewSubagent();
    else if (action === 'artifacts') openArtifactsModal();
    else if (action === 'adopt') adoptSession();
    else if (action === 'promote') promoteSession();
    else if (action === 'channels') openChannelsModal();
    else if (action === 'schedules') openSchedulesModal();
    else if (action === 'memory') openMemoryModal();
    else if (action === 'compact') compactSession();
    else if (action === 'distill') distillSession();
    else if (action === 'duplicate') openDuplicateWizard();
    else if (action === 'edit') showEditSessionModal();
    else if (action === 'avatar') openAvatarModal(currentSession);
    else if (action === 'move-project') showMoveToProjectModal();
    else if (action === 'stop') stopSession();
    else if (action === 'complete') completeSession();
    else if (action === 'delete') deleteSession();
  });

  document.getElementById('project-filter').addEventListener('click', openProjectFilter);

  const chatInput = document.getElementById('chat-input');
  const skillPanel = document.getElementById('chat-skill-suggestions');
  let skillCatalog;
  let skillChoices = [];
  let skillSelection = 0;

  function dismissSkillSuggestions() {
    skillPanel.hidden = true;
    skillChoices = [];
    if (skillCatalog?.error) skillCatalog = undefined;
    chatInput.removeAttribute('aria-activedescendant');
  }

  function skillPrefix() {
    return /^\/([a-z0-9_-]*(?::[a-z0-9_-]*)?)$/i.exec(chatInput.value)?.[1].toLowerCase();
  }

  function renderSkillSuggestions(catalog) {
    const prefix = skillPrefix();
    skillChoices = catalog.items?.filter(skill => skill.name.toLowerCase().startsWith(prefix)).slice(0, 8) || [];
    skillSelection = 0;
    skillPanel.replaceChildren();
    if (!skillChoices.length) {
      const notice = document.createElement('p');
      notice.setAttribute('role', 'status');
      notice.textContent = catalog.error || (catalog.items ? 'No matching skills' : 'Loading skills…');
      skillPanel.append(notice);
      chatInput.removeAttribute('aria-activedescendant');
      return;
    }
    for (const [index, skill] of skillChoices.entries()) {
      const option = document.createElement('button');
      option.type = 'button';
      option.tabIndex = -1;
      option.id = `chat-skill-option-${index}`;
      option.setAttribute('role', 'option');
      const name = document.createElement('strong');
      name.textContent = `/${skill.name}`;
      const description = document.createElement('span');
      description.textContent = skill.description;
      option.append(name, description);
      option.addEventListener('mousedown', e => e.preventDefault());
      option.addEventListener('click', () => insertSkillSuggestion(index));
      skillPanel.append(option);
    }
    highlightSkillSuggestion();
  }

  function highlightSkillSuggestion() {
    for (const [index, option] of Array.from(skillPanel.children).entries()) {
      option.setAttribute('aria-selected', String(index === skillSelection));
    }
    const selected = skillPanel.children[skillSelection];
    chatInput.setAttribute('aria-activedescendant', selected.id);
    selected.scrollIntoView({ block: 'nearest' });
  }

  function insertSkillSuggestion(index) {
    const skill = skillChoices[index];
    if (!skill || skillPrefix() === undefined) return;
    chatInput.value = `/${skill.name} `;
    chatInput.focus();
    chatInput.setSelectionRange(chatInput.value.length, chatInput.value.length);
    autoResize(chatInput);
    dismissSkillSuggestions();
  }

  function refreshSkillSuggestions() {
    if (!currentSession || currentSessionAgent !== 'copilot' ||
        document.activeElement !== chatInput || skillPrefix() === undefined) {
      dismissSkillSuggestions();
      return;
    }
    skillPanel.hidden = false;
    if (skillCatalog?.generation !== chatGeneration) {
      const catalog = { generation: chatGeneration };
      skillCatalog = catalog;
      apiCall('list', 'skill', [currentSession]).then(resp => {
        if (resp.status !== 'ok' || !Array.isArray(resp.data)) throw new Error(resp.message || 'Invalid response');
        catalog.items = resp.data;
      }).catch(error => {
        catalog.error = `Could not load skills: ${error.message}`;
      }).finally(() => {
        if (catalog === skillCatalog && catalog.generation === chatGeneration && !skillPanel.hidden) {
          renderSkillSuggestions(catalog);
        }
      });
    }
    renderSkillSuggestions(skillCatalog);
  }

  chatInput.addEventListener('keydown', e => {
    if (e.isComposing || e.defaultPrevented) return;
    if (!skillPanel.hidden && !e.ctrlKey && !e.metaKey && !e.altKey) {
      if (e.key === 'Escape') {
        e.preventDefault();
        e.stopPropagation();
        dismissSkillSuggestions();
        return;
      }
      if (skillChoices.length && !e.shiftKey) {
        if (e.key === 'ArrowDown' || e.key === 'ArrowUp') {
          e.preventDefault();
          skillSelection = (skillSelection + skillChoices.length + (e.key === 'ArrowDown' ? 1 : -1)) % skillChoices.length;
          highlightSkillSuggestion();
          return;
        }
        if (e.key === 'Tab' || e.key === 'Enter') {
          e.preventDefault();
          if (!e.repeat) insertSkillSuggestion(skillSelection);
          return;
        }
      }
    }
    if (e.key !== 'Enter') return;
    if (e.repeat) return;
    if (e.metaKey || e.ctrlKey) {
      dismissSkillSuggestions();
      e.preventDefault();
      sendMessage();
    } else if (!multilineCompose && !e.shiftKey) {
      dismissSkillSuggestions();
      e.preventDefault();
      sendMessage();
    }
  });
  chatInput.addEventListener('input', e => {
    autoResize(chatInput);
    if (!e.isComposing) refreshSkillSuggestions();
  });
  chatInput.addEventListener('blur', dismissSkillSuggestions);
  // Clicking/focusing the input exits keyboard nav mode.
  chatInput.addEventListener('focus', () => { chatNavMode = false; });

  // Attachments: 📎 button → hidden file input; paste images/files; drag-drop.
  const fileInput = document.getElementById('chat-file-input');
  const attachBtn = document.getElementById('chat-attach');
  if (attachBtn && fileInput) {
    attachBtn.addEventListener('click', () => fileInput.click());
    fileInput.addEventListener('change', () => {
      addPendingFiles(fileInput.files);
      fileInput.value = ''; // allow re-selecting the same file
    });
  }
  chatInput.addEventListener('paste', e => {
    const files = e.clipboardData && e.clipboardData.files;
    if (files && files.length > 0) {
      e.preventDefault();
      addPendingFiles(files);
    }
  });
  const chatView = document.getElementById('chat-view');
  if (chatView) {
    chatView.addEventListener('dragover', e => {
      if (e.dataTransfer && Array.from(e.dataTransfer.types || []).includes('Files')) {
        e.preventDefault();
        chatView.classList.add('drag-over');
      }
    });
    chatView.addEventListener('dragleave', e => {
      if (e.target === chatView) chatView.classList.remove('drag-over');
    });
    chatView.addEventListener('drop', e => {
      chatView.classList.remove('drag-over');
      if (e.dataTransfer && e.dataTransfer.files && e.dataTransfer.files.length > 0) {
        e.preventDefault();
        addPendingFiles(e.dataTransfer.files);
      }
    });
  }

  // Override dropdowns: store the temporary override and refocus the input.
  const modelOverrideSel = document.getElementById('chat-model-override');
  if (modelOverrideSel) {
    modelOverrideSel.addEventListener('change', (e) => {
      overrideModel = e.target.value;
      chatInput.focus();
    });
  }
  const effortOverrideSel = document.getElementById('chat-effort-override');
  if (effortOverrideSel) {
    effortOverrideSel.addEventListener('change', (e) => {
      overrideEffort = e.target.value;
      chatInput.focus();
    });
  }
  const contextOverrideSel = document.getElementById('chat-context-override');
  if (contextOverrideSel) {
    contextOverrideSel.addEventListener('change', (e) => {
      overrideContext = e.target.value;
      chatInput.focus();
    });
  }

  // Load older history when the user scrolls to the top of the chat.
  const chatMessagesEl = document.getElementById('chat-messages');
  chatMessagesEl.addEventListener('scroll', () => {
    if (chatMessagesEl.scrollTop < 60 && !chatLoadingMore && chatConversation.length < chatTotal) {
      loadOlderHistory();
    }
  });

  // --- Keyboard navigation ---

  // Escape inside a modal triggers its Close/Cancel/Back/OK button so the
  // button's own logic (e.g. the diff review's unsaved-comment confirmation)
  // still runs. Returns true if a button was clicked.
  function escapeCloseModal() {
    const overlay = document.querySelector('.modal-overlay');
    if (!overlay) return false;
    const labels = ['close', 'cancel', 'back', 'ok'];
    const pick = (root) => {
      const btns = Array.from(root.querySelectorAll('button'));
      for (const label of labels) {
        const btn = btns.find(b => {
          const text = b.textContent.trim().toLowerCase();
          return text === label || text.startsWith(label + ' ');
        });
        if (btn) return btn;
      }
      return null;
    };
    // If focus is in the inline diff comment editor, cancel just that editor
    // rather than discarding the whole review.
    const active = document.activeElement;
    if (active) {
      const editor = active.closest('.diff-comment-editor');
      if (editor && overlay.contains(editor)) {
        const btn = pick(editor);
        if (btn) { btn.click(); return true; }
      }
    }
    // Otherwise click the modal's primary action-row close button.
    // Wizard-rendered command palettes are nested inside the generic modal
    // wrapper, so prefer the palette when locating its action row.
    const closeRoot = overlay.querySelector('.cmd-palette') || overlay.querySelector('.modal');
    if (closeRoot) {
      const rows = closeRoot.querySelectorAll(':scope > .modal-actions');
      for (const row of rows) {
        const btn = pick(row);
        if (btn) { btn.click(); return true; }
      }
    }
    return false;
  }

  // Cmd/Ctrl+Enter inside a modal triggers its primary call-to-action button
  // (the single non-muted .btn in the modal's action row), mirroring Escape's
  // dismiss behaviour. Does nothing when the CTA is ambiguous (zero or several
  // primary buttons, e.g. the git diff view's multiple actions). Returns true
  // if a button was clicked.
  function submitModalCTA() {
    const overlay = document.querySelector('.modal-overlay');
    if (!overlay) return false;
    const modal = overlay.querySelector('.modal');
    if (!modal) return false;
    const rows = modal.querySelectorAll(':scope > .modal-actions');
    for (const row of rows) {
      const btns = Array.from(row.querySelectorAll('button.btn:not(.btn-muted)'))
        .filter(b => b.offsetParent !== null && !b.disabled);
      if (btns.length === 1) { btns[0].click(); return true; }
    }
    return false;
  }

  document.addEventListener('keydown', (e) => {
    // Ignore IME composition and auto-repeat for shortcut handling.
    if (e.isComposing) return;

    const chatActive = currentSession &&
      document.getElementById('chat-view').style.display !== 'none';
    const conversationCommandsOpen = cmdPaletteOpen &&
      document.querySelector('.cmd-palette[aria-label="Session commands"]');
    const dashboardShortcutsOpen = document.querySelector('.cmd-palette[aria-label="Session list shortcuts"]');
    if (chatActive && (conversationCommandsOpen || !document.querySelector('.modal-overlay'))) {
      if (e.ctrlKey && !e.metaKey && !e.altKey && !e.repeat && e.key.toLowerCase() === 'p') {
        e.preventDefault();
        if (conversationCommandsOpen) closeCmdPalette(false);
        toggleComposeMode();
        return;
      }
      if (!e.ctrlKey && !e.metaKey && !e.altKey && !e.repeat &&
          e.key.toLowerCase() === 'i' && document.activeElement !== document.getElementById('chat-input')) {
        e.preventDefault();
        if (conversationCommandsOpen) closeCmdPalette(false);
        exitChatNavMode(true);
        return;
      }
      if (e.ctrlKey && !e.metaKey && !e.altKey && ['j', 'k'].includes(e.key.toLowerCase())) {
        e.preventDefault();
        enterChatNavMode();
        chatScrollLine(e.key.toLowerCase() === 'j' ? 1 : -1);
        return;
      }
      if ((e.ctrlKey || e.metaKey) && ['d', 'u'].includes(e.key.toLowerCase())) {
        e.preventDefault();
        chatScroll(e.key.toLowerCase() === 'd' ? 1 : -1);
        return;
      }
    }

    // The in-conversation command palette captures single-key actions while open.
    if (conversationCommandsOpen) {
      if (e.key === 'Escape') { e.preventDefault(); closeCmdPalette(true); return; }
      if (e.ctrlKey || e.metaKey || e.altKey) return;
      // j/k (or arrows) leave the palette and enter keyboard nav mode, scrolling
      // the transcript with the input blurred.
      if (e.key === 'j' || e.key === 'ArrowDown') { e.preventDefault(); enterChatNavMode(); chatScrollLine(1); return; }
      if (e.key === 'k' || e.key === 'ArrowUp') { e.preventDefault(); enterChatNavMode(); chatScrollLine(-1); return; }
      if (e.repeat) return;
      // 1-9 open the Nth subagent (mirrors the hem TUI command-mode digits).
      if (e.key >= '1' && e.key <= '9') {
        const idx = parseInt(e.key, 10) - 1;
        if (idx < lastSubagents.length) {
          e.preventDefault();
          const sub = lastSubagents[idx];
          const name = sub.name || (sub.sessionId ? sub.sessionId.substring(0, 12) : sub.sessionId);
          cmdPaletteOpen = false;
          closeWizard();
          window._openSubagent(sub.sessionId, name);
        }
        return;
      }
      const map = { c: 'complete', u: 'markready', r: 'resolveattention', e: 'edit', y: 'duplicate', a: 'artifacts', A: 'latestartifact', l: 'allsubagents', p: 'project', g: 'diff', t: 'thoughts', o: 'model', f: 'effort', w: 'context', m: 'memory', n: 'channels', h: 'schedules', K: 'compact', D: 'distill', s: 'stop', d: 'delete', q: 'back' };
      const cmd = map[e.key];
      if (cmd) { e.preventDefault(); runCmd(cmd); }
      return;
    }

    // The model/effort override picker (esc-o / esc-f) captures navigation keys.
    if (overridePicker && document.querySelector('.cmd-palette')) {
      if (handleOverridePickerKey(e)) return;
    }

    // While any other modal is open, Escape triggers its close button; the git
    // diff review modal additionally supports keyboard navigation. All other
    // keys are left to the modal's own handlers.
    if (document.querySelector('.modal-overlay') && !dashboardShortcutsOpen) {
      if (handleProjectFilterKey(e)) return;
      if (e.key === 'Escape') {
        if (escapeCloseModal()) e.preventDefault();
        return;
      }
      // Cmd/Ctrl+Enter submits the modal's primary action. The diff comment
      // editor has its own Cmd/Ctrl+Enter (save comment), so defer to it when
      // focus is inside that editor.
      if ((e.ctrlKey || e.metaKey) && e.key === 'Enter') {
        const active = document.activeElement;
        if (active && active.closest('.diff-comment-editor')) return;
        if (submitModalCTA()) e.preventDefault();
        return;
      }
      if (handleAllSubagentsKey(e)) return;
      if (handleDiffModalKey(e)) return;
      handleWizardListKey(e);
      return;
    }

    if (chatActive) {
      if ((e.key === 'a' || e.key === 'A') && !e.repeat && !e.ctrlKey && !e.metaKey && !e.altKey &&
          !e.target.closest('input, textarea, select, [contenteditable="true"]') && !e.target.isContentEditable) {
        e.preventDefault();
        if (e.key === 'A') viewLatestArtifact();
        else openArtifactsModal();
        return;
      }
      // Keyboard nav mode: input is blurred; j/k (or arrows) scroll the
      // transcript, Escape returns to the input.
      if (chatNavMode) {
        if (e.key === 'Escape') { e.preventDefault(); exitChatNavMode(true); return; }
        if (!e.ctrlKey && !e.metaKey && !e.altKey) {
          if (e.key === 'j' || e.key === 'ArrowDown') { e.preventDefault(); chatScrollLine(1); return; }
          if (e.key === 'k' || e.key === 'ArrowUp') { e.preventDefault(); chatScrollLine(-1); return; }
        }
      }
      if (e.key === 'Escape') { e.preventDefault(); openCmdPalette(); return; }
      return;
    }

    // Moneypennies / traits / projects management list views: list navigation + shortcuts.
    const mgmt = activeMgmtList();
    if (mgmt) {
      if (e.metaKey || e.altKey) return;
      const tag = (e.target.tagName || '').toLowerCase();
      if (tag === 'input' || tag === 'textarea' || tag === 'select' || e.target.isContentEditable) return;
      const ctrlDown = e.ctrlKey && e.key.toLowerCase() === 'j';
      const ctrlUp = e.ctrlKey && e.key.toLowerCase() === 'k';
      const isNav = e.key === 'ArrowDown' || e.key === 'j' || e.key === 'ArrowUp' || e.key === 'k' ||
        ctrlDown || ctrlUp;
      // Allow auto-repeat for navigation (holding j/k scrolls a long list), but
      // ignore it for every action key (a held key must not fire repeatedly).
      if (e.repeat && !isNav) return;
      if (e.key === 'Escape') {
        e.preventDefault();
        if (mgmt.kind === 'mp') hideMoneypenniesView();
        else if (mgmt.kind === 'ponsonby') hidePonsonbiesView();
        else if (mgmt.kind === 'project') hideProjectsView();
        else hideTraitsView();
        return;
      }
      // 'q' backs out of the projects view to the session list (mirrors chat).
      if (e.key === 'q' && mgmt.kind === 'project') { e.preventDefault(); hideProjectsView(); return; }
      if (e.key === 'ArrowDown' || e.key === 'j') { e.preventDefault(); mgmtMove(1); return; }
      if (e.key === 'ArrowUp' || e.key === 'k') { e.preventDefault(); mgmtMove(-1); return; }
      if (ctrlDown) { e.preventDefault(); mgmtMove(1); return; }
      if (ctrlUp) { e.preventDefault(); mgmtMove(-1); return; }
      // Let Enter activate a focused row/toolbar button natively (e.g. after a
      // mouse click) instead of hijacking it for the selected-row action.
      if (e.key === 'Enter' && (tag === 'button' || tag === 'a')) return;
      if (mgmtAction(e.key)) e.preventDefault();
      return;
    }

    // Dashboard list navigation + shortcuts (only when the dashboard is the
    // active view and focus is not in a form field).
    const dashActive = document.getElementById('dashboard-view').style.display !== 'none';
    if (!dashActive) return;
    const tag = (e.target.tagName || '').toLowerCase();
    const typingText = !dashboardShortcutsOpen && (tag === 'input' || tag === 'textarea' || tag === 'select' ||
      e.target.isContentEditable);
    if (!typingText && e.ctrlKey && !e.metaKey && !e.altKey) {
      if (e.key.toLowerCase() === 'j') {
        e.preventDefault();
        dashScrollLine(1);
      } else if (e.key.toLowerCase() === 'k') {
        e.preventDefault();
        dashScrollLine(-1);
      }
      return;
    }
    if (e.ctrlKey || e.metaKey || e.altKey) return;
    const typingFocus = !dashboardShortcutsOpen && (typingText || tag === 'button' || tag === 'a' || tag === 'summary');
    // Allow auto-repeat for list navigation (holding j/k scrolls a long list),
    // but ignore it for every other key (action keys must not fire repeatedly).
    const dashIsNav = e.key === 'ArrowDown' || e.key === 'j' || e.key === 'ArrowUp' || e.key === 'k';
    if (e.repeat && !dashIsNav) return;

    // Enter activates the selected row, but only when focus isn't on a button/link
    // (so toolbar buttons keep their native Enter behaviour).
    if (e.key === 'Enter') {
      if (!typingFocus) {
        e.preventDefault();
        if (dashboardShortcutsOpen) window._qewCloseDashboardShortcuts();
        dashOpenSelected();
      }
      return;
    }
    if (typingText) return;
    const foldWorkstream = () => {
      const selected = dashEntries.find(entry => entry.sessionId === dashSelectedId);
      const rootId = (e.target.dataset || {}).expand || (selected && selected.rootId);
      if (rootId) toggleWorkstream(rootId, e.key === 'ArrowRight' || e.key === 'l');
    };
    const actions = {
      ArrowDown: () => dashMove(1), j: () => dashMove(1),
      ArrowUp: () => dashMove(-1), k: () => dashMove(-1),
      ArrowRight: foldWorkstream, ArrowLeft: foldWorkstream, h: foldWorkstream, l: foldWorkstream,
      Escape: dashboardShortcutsOpen ? () => {} : showDashboardShortcuts,
      '/': openProjectFilter, q: clearProjectFilter,
      m: showMoneypenniesView, P: showPonsonbiesView, b: toggleSound,
      n: openCreateWizard, p: showProjectsView, o: openOmnibar, t: showTraitsView,
      c: () => dashAction('complete'), C: () => dashAction('complete'),
      u: () => dashAction('markready'), d: () => dashAction('delete'),
      e: () => dashAction('edit'), y: () => dashAction('duplicate'),
    };
    if (Object.prototype.hasOwnProperty.call(actions, e.key)) {
      e.preventDefault();
      if (dashboardShortcutsOpen) window._qewCloseDashboardShortcuts();
      actions[e.key]();
    }
  });

  // --- Routing ---

  function initializeRouteHistory() {
    if (history.state && history.state.qewSession) return;
    const hash = window.location.hash;
    history.replaceState(null, '', window.location.pathname + window.location.search);
    if (/^#\/session\/(.+)$/.test(hash)) {
      history.pushState({ qewSession: true, parents: [] }, '', hash);
    }
  }

  function handleRoute() {
    const hash = window.location.hash;
    const match = hash.match(/^#\/session\/(.+)$/);
    if (match) {
      const sessionId = match[1];
      // If already viewing this session, do nothing.
      if (currentSession === sessionId) return;
      parentSessionStack = ((history.state && history.state.parents) || []).slice();
      openChat(sessionId);
    } else if (currentSession) {
      closeChat(false);
    }
  }

  window.addEventListener('hashchange', handleRoute);

  initializeRouteHistory();

  // Display the Qew version in the header.
  fetch('/version').then(r => r.ok ? r.text() : '').then(v => {
    if (v) {
      const el = document.getElementById('app-version');
      if (el) el.textContent = 'v' + v.trim();
    }
  }).catch(() => {});

  // Initial load.
  refreshAvatars();
  Promise.all([loadProjects(), loadTraitsCache(), loadDashboard()]).then(() => {
    setConnectionState(true);
    connectPushStream();
    startDashboardPoll();
    // Check initial hash route after dashboard is loaded.
    handleRoute();
  }).catch(() => {
    setConnectionState(false);
  });
})();
