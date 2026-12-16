const test = require('node:test');
const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const vm = require('node:vm');
const thresholds = require('../pkg/web/static/compaction-threshold.js');
const agentFace = require('../pkg/web/static/agent-face.js');

const app = fs.readFileSync(process.env.QEW_APP_SOURCE ||
  path.join(__dirname, '../pkg/web/static/app.js'), 'utf8');

test('memory claims browse filters due claims and shows full evidence', async () => {
  const calls = [];
  const claim = { id: 'claim-1', title: 'Known workaround', path: 'eng', status: 'active', stale: true,
    body: 'Full finding', provenance: [{ method: 'observed', source: '<test output>' }] };
  const element = () => ({
    children: [], events: {}, isConnected: true, value: '',
    addEventListener(name, fn) { this.events[name] = fn; },
    replaceChildren() { this.children = []; },
    append(child) { this.children.push(child); },
    focus() {},
  });
  let elements;
  const context = vm.createContext({
    currentSession: 'giles',
    renderWizardModal() { elements = new Map(); },
    document: {
      getElementById(id) {
        if (!elements.has(id)) elements.set(id, element());
        return elements.get(id);
      },
      querySelectorAll: () => [], createElement: element,
    },
    escapeHtml: value => String(value).replaceAll('<', '&lt;'),
    formatContent: value => value,
    apiCall: async (verb, noun, args) => {
      calls.push([verb, noun, ...args]);
      return { status: 'ok', data: noun === 'memory' ? {} : verb === 'list' ? { items: [claim] } : claim };
    },
  });
  vm.runInContext(app.slice(app.indexOf('  async function openMemoryModal('), app.indexOf('  // --- Passkeys')), context);
  await context.openMemoryModal();
  elements.get('mem-claims').events.click();
  await new Promise(setImmediate);
  assert.deepEqual(calls.at(-1), ['list', 'memory-claim', 'giles']);
  context.document.getElementById('mem-claim-text').value = 'workaround';
  context.document.getElementById('mem-claim-stale').checked = true;
  elements.get('mem-claim-filters').events.submit({ preventDefault() {} });
  await new Promise(setImmediate);
  assert.deepEqual(calls.at(-1), ['list', 'memory-claim', 'giles', '--text=workaround', '--stale']);
  const results = elements.get('mem-claim-results');
  assert.match(results.children[0].textContent, /Known workaround.*Review due/);
  await results.children[0].events.click();
  assert.deepEqual(calls.at(-1), ['show', 'memory-claim', 'giles', 'claim-1']);
  assert.match(results.innerHTML, /Full finding[\s\S]*observed: &lt;test output>/);
});

test('conversation photos render only bounded PNG data URLs', () => {
  const png = 'data:image/png;base64,AAAA';
  assert.match(agentFace.renderPhoto(png), /<img class="user-face" src="data:image\/png;base64,AAAA"/);
  for (const invalid of ['https://example.test/photo', 'data:image/svg+xml;base64,AAAA', `${png}" onerror="x`, png.repeat(30000)]) {
    assert.equal(agentFace.renderPhoto(invalid), '');
  }
});

test('server avatar overrides preserve generated faces and suppress removed legacy photos', () => {
  const version = 'a'.repeat(64);
  const legacy = 'data:image/png;base64,AAAA';
  try {
    agentFace.setAvatars({ agent: version, user: version });
    assert.match(agentFace.render('agent'), /src="\/avatars\/agent\?v=a{64}"/);
    assert.match(agentFace.render('another'), /<svg/);
    assert.match(agentFace.renderUserPhoto(legacy), /src="\/avatars\/user\?v=a{64}"/);
    agentFace.setAvatars({ user: '' });
    assert.match(agentFace.render('agent'), /<svg/);
    assert.equal(agentFace.renderUserPhoto(legacy), '');
  } finally {
    agentFace.setAvatars({});
  }
});

test('chat header shows the selected agent avatar beside escaped labels', () => {
  const title = {};
  const avatar = {};
  const refreshes = [];
  const version = 'a'.repeat(64);
  const context = vm.createContext({
    window: { jamesAgentFace: agentFace },
    document: { getElementById: id => id === 'chat-avatar' ? avatar : title },
    currentSession: 'ian-session',
    renderChat: () => refreshes.push('chat'),
    parentSessionStack: [], currentSessionNick: 'Ian', currentSessionName: '<Review>',
    escapeHtml: text => text.replaceAll('<', '&lt;'),
  });
  vm.runInContext(app.slice(app.indexOf('  function setChatTitle()'),
    app.indexOf('  async function openChat(')), context);
  vm.runInContext(app.slice(app.indexOf('  function applyAvatarVersions('),
    app.indexOf('  async function refreshAvatars(')), context);
  try {
    context.setChatTitle();
    assert.match(title.innerHTML, /class="session-nick">Ian/);
    assert.match(title.innerHTML, /&lt;Review>/);
    assert.match(avatar.innerHTML, /<svg/);
    context.applyAvatarVersions({ 'ian-session': version });
    assert.match(avatar.innerHTML, /src="\/avatars\/ian-session\?v=a{64}"/);
    assert.deepEqual(refreshes, ['chat']);
    context.currentSession = 'other-session';
    context.currentSessionNick = '';
    context.setChatTitle();
    assert.match(avatar.innerHTML, /<svg/);
    assert.doesNotMatch(title.innerHTML, /session-nick/);
  } finally {
    agentFace.setAvatars({});
  }
});

test('artifact cards offer View only for supported files and escape metadata', () => {
  const context = vm.createContext({
    encodeURIComponent,
    escapeHtml: text => String(text).replaceAll('&', '&amp;').replaceAll('<', '&lt;').replaceAll('"', '&quot;'),
  });
  vm.runInContext(app.slice(app.indexOf('  function renderArtifactCard('),
    app.indexOf('  function removePendingAttachment(')), context);
  for (const [view, name, canView] of [
    ['html', '<report>', true], ['pdf', '<report>', true], ['zip', '<report>', true],
    ['markdown', 'report.md', true], ['text', 'report.txt', true],
    [undefined, 'legacy.MD', true], [undefined, 'legacy.LOG', true],
    [undefined, 'invalid.zip', false], ['exe', '<report>', false],
  ]) {
    const result = context.renderArtifactCard(JSON.stringify({
      id: '00000000-0000-0000-0000-000000000001', name, title: '<script>', size: 1024, view,
    }), 'session');
    assert.ok(result.includes('>Download</a>'));
    assert.equal(result.includes('>View</a>'), canView);
    assert.ok(result.includes('&lt;script>'));
    assert.ok(!result.includes('<script>'));
  }
  assert.ok(context.renderArtifactCard('invalid', 'session').includes('could not be read'));
  assert.ok(context.renderArtifactCard('{"id":"../../api"}', 'session').includes('could not be read'));
});

test('conversation artifact list loads the selected session independently of history', async () => {
  const list = { isConnected: true, addEventListener() {}, parentElement: { focus() {} } };
  const artifact = {
    id: '00000000-0000-0000-0000-000000000001', name: 'report.md', title: '<Old report>', size: 1024, view: 'markdown',
    sent_at: '2026-11-20T00:00:00Z',
  };
  const projectArtifact = { ...artifact, id: '00000000-0000-0000-0000-000000000002', title: 'Shared report', project_id: 'p' };
  let response = { status: 'ok', data: [artifact] };
  let confirmed = false;
  const deleted = [];
  let chatReloads = 0;
  const context = vm.createContext({
    currentSession: 'session',
    encodeURIComponent,
    chatRefresh: null,
    confirm: () => confirmed,
    loadChat: async () => { chatReloads++; },
    escapeHtml: text => text.replaceAll('<', '&lt;'),
    escapeAttr: text => text,
    renderWizardModal: html => assert.match(html, /chat-artifact-list/),
    document: { getElementById: () => list },
    apiCall: async (verb, noun, args) => {
      if (verb === 'delete') {
        deleted.push(`${noun} ${args.join(' ')}`);
        return { status: 'ok' };
      }
      if (`${verb} ${noun} ${args}` === 'list artifact project:p') return { status: 'ok', data: [projectArtifact] };
      assert.equal(`${verb} ${noun} ${args}`, 'list artifact session');
      return response;
    },
  });
  vm.runInContext(app.slice(app.indexOf('  function renderArtifactDetails('),
    app.indexOf('  function renderQuestionnaireHistory(')), context);
  await context.openArtifactsModal();
  assert.match(list.innerHTML, /&lt;Old report>/);
  assert.ok(list.innerHTML.includes(`Sent ${new Date(artifact.sent_at).toLocaleString()}`));
  assert.match(list.innerHTML, new RegExp(`data-delete-artifact="${artifact.id}"`));
  for (const action of ['view', 'download']) {
    assert.ok(list.innerHTML.includes(`/artifacts/session/${artifact.id}/${action}`));
  }
  const button = { dataset: { deleteArtifact: artifact.id } };
  const click = { target: { closest: () => button } };
  assert.equal(await context.deleteArtifact(click, 'session'), false);
  assert.deepEqual(deleted, []);
  confirmed = true;
  assert.equal(await context.deleteArtifact(click, 'session'), true);
  assert.deepEqual(deleted, [`artifact session ${artifact.id}`]);
  assert.equal(chatReloads, 1);
  response = { status: 'ok', data: [artifact, projectArtifact] };
  await context.openArtifactsModal();
  assert.match(list.innerHTML, /Old report[\s\S]*Project artifacts[\s\S]*Shared report/);
  await context.openArtifactsModal('p', 'Project P');
  assert.match(list.innerHTML, new RegExp(`/artifacts/project%3Ap/${projectArtifact.id}/view`));
  assert.doesNotMatch(list.innerHTML, /Old report|<h4>/);
  const sharedClick = { target: { closest: () => ({ dataset: { deleteArtifact: projectArtifact.id } }) } };
  assert.equal(await context.deleteArtifact(sharedClick, null, 'p'), true);
  assert.equal(deleted.at(-1), `artifact project:p ${projectArtifact.id}`);
  assert.equal(chatReloads, 1);
  response = { status: 'ok', data: [] };
  await context.openArtifactsModal();
  assert.match(list.innerHTML, /No artifacts published/);
  response = { status: 'error', message: 'host offline' };
  await context.openArtifactsModal();
  assert.equal(list.textContent, 'Could not load artifacts: host offline');
});

test('latest artifact opens the newest personal preview and reports when it cannot', async () => {
  const artifact = (id, fraction, view = 'text') => ({
    id, sent_at: `2026-12-01T10:00:00${fraction}Z`, view, name: 'report.txt',
  });
  const latest = artifact('latest', '.000000002');
  const older = artifact('older', '');
  const shared = { ...artifact('shared', '.1'), project_id: 'p' };
  for (const [items, outcome] of [
    [[latest, shared, older], 'https://qew.test/artifacts/session/latest/view'],
    [[older, { ...latest, view: 'download' }], 'The latest artifact has no preview'],
    [[shared], 'No artifacts published'],
  ]) {
    const calls = [];
    const preview = { opener: {}, close: () => calls.push('close'),
      location: { replace: url => calls.push(url) } };
    const context = vm.createContext({
      currentSession: 'session',
      window: { location: { origin: 'https://qew.test' }, open: url => {
        calls.push(url);
        return preview;
      } },
      alert: message => calls.push(message),
      apiCall: async (verb, noun, args) => {
        assert.deepEqual(calls, ['about:blank']);
        assert.equal(preview.opener, null);
        assert.equal(`${verb} ${noun} ${args}`, 'list artifact session');
        return { status: 'ok', data: items };
      },
    });
    vm.runInContext(app.slice(app.indexOf('  function artifactURL('),
      app.indexOf('  async function deleteArtifact(')), context);
    await context.viewLatestArtifact();
    assert.ok(calls.at(-1).includes(outcome), calls.join(', '));
    assert.equal(calls.includes('close'), !outcome.startsWith('https://'));
  }
});

test('questionnaires require every answer and count Other as text only when selected', () => {
  const context = vm.createContext({ TextEncoder });
  vm.runInContext(app.slice(app.indexOf('  function questionnaireAnswers('),
    app.indexOf('  function renderQuestionnaires(')), context);
  const field = (isText, value = '', selection = null) => ({
    text: { value },
    selection,
    hasAttribute: () => isText,
    querySelector(selector) {
      return selector === 'textarea' ? this.text : this.selection;
    },
  });
  const binary = field(false, 'stale Other draft', { value: '0' });
  const choice = field(false, ' ', { value: 'other' });
  const text = field(true, ' Exclude weekends ');
  const form = { querySelectorAll: () => [binary, choice, text] };
  const answers = () => JSON.parse(JSON.stringify(context.questionnaireAnswers(form)));
  assert.deepEqual(answers(), [{ choice: 0 }, null, { text: 'Exclude weekends' }]);
  assert.equal(binary.text.hidden, true);
  assert.equal(choice.text.hidden, false);
  choice.text.value = 'Use the pilot scope';
  assert.deepEqual(answers(), [{ choice: 0 }, { text: 'Use the pilot scope' }, { text: 'Exclude weekends' }]);
  text.text.value = 'é'.repeat(1001);
  assert.equal(answers()[2], null);
});

test('quick switcher finds completed parents retained for active descendants', () => {
  const opened = [];
  const context = vm.createContext({
    lastDashboardData: { workstreams: [{ sessions: [
      { session_id: 'doug', name: 'chief-of-staff', nick: 'doug', completed: true,
        execution: 'idle', depth: 0, last_activity: '2026-11-10T20:00:00Z' },
      { session_id: 'child', name: 'Chief report', nick: 'helper', parent_session_id: 'doug',
        execution: 'working', depth: 1, last_activity: '2026-11-10T21:00:00Z' },
      { session_id: 'chief', name: 'Coordinator', nick: 'chief', execution: 'idle',
        depth: 0, last_activity: '2026-11-10T19:00:00Z' },
    ] }] },
    omnibar: null, window: {},
    openDashEntry: entry => opened.push(entry),
    closeWizard() {},
  });
  vm.runInContext(app.slice(app.indexOf('  function dashboardRows('),
    app.indexOf('  function attentionLabel(')), context);
  vm.runInContext(app.slice(app.indexOf('  function fuzzyMatch('),
    app.indexOf('  // --- Management list keyboard navigation')), context);
  vm.runInContext(app.slice(app.indexOf('  function openOmnibar('),
    app.indexOf('  // a tree of nodes')), context);
  context.renderOmnibar = () => {};
  context.lastDashboardData.rows = context.dashboardRows(context.lastDashboardData);
  context.openOmnibar();
  assert.deepEqual(Array.from(context.omnibar.items, item => item.sessionId), ['child', 'doug', 'chief']);
  const matches = context.filterOmnibarItems(context.omnibar.items, 'chief');
  assert.deepEqual(Array.from(matches, item => item.sessionId), ['chief', 'child', 'doug']);
  context.omnibar.filtered = context.filterOmnibarItems(context.omnibar.items, 'DOUG');
  context.omniOpenSelected();
  assert.equal(opened[0].sessionId, 'doug');
  assert.equal(context.omnibar, null);
});

test('queued message actions use the selected ID and retain a rejected edit', async () => {
  const calls = [];
  const input = { focus() { calls.push('focus'); } };
  const close = { addEventListener(_name, listener) { this.click = listener; } };
  const save = { isConnected: true, addEventListener(_name, listener) { this.click = listener; } };
  let rejectEdit = true;
  const context = vm.createContext({
    currentSession: 'session', chatGeneration: 1, chatRefresh: null, qewConnected: true,
    queuedMessages: { items: [{ id: '1', prompt: 'same' }, { id: '2', prompt: 'same' }] },
    document: { getElementById: id => id === 'queued-message-save' ? save : id === 'queued-message-close' ? close : input },
    renderWizardModal() {}, closeWizard: () => calls.push('close'),
    alert: message => calls.push(message), confirm: () => true,
    loadChat: async () => calls.push('refresh'),
    apiCall: async (verb, noun, args) => {
      calls.push([verb, noun, ...args]);
      return verb === 'edit' && rejectEdit ? { status: 'error', message: 'Already picked up' } : { status: 'ok' };
    },
  });
  vm.runInContext(app.slice(app.indexOf('  async function refreshQueuedChat('),
    app.indexOf('  // --- Deploy Agent Wizard ---')), context);
  context.manageQueuedMessage({ dataset: { editQueued: '2' } });
  assert.equal(input.value, 'same');
  input.value = 'new text';
  await save.click();
  assert.deepEqual(calls.splice(0), [
    ['edit', 'queued-message', 'session', '2', 'new text'],
    'Could not edit queued message: Already picked up', 'refresh',
  ]);
  assert.equal(input.value, 'new text');
  rejectEdit = false;
  await save.click();
  await context.manageQueuedMessage({ dataset: { cancelQueued: '1' } });
  assert.deepEqual(calls, [
    ['edit', 'queued-message', 'session', '2', 'new text'], 'close', 'focus', 'refresh',
    ['cancel', 'queued-message', 'session', '1'], 'refresh',
  ]);
  context.manageQueuedMessage({ dataset: { editQueued: '2' } });
  close.click();
  assert.deepEqual(calls.slice(-2), ['close', 'focus']);
});

test('message sends refresh the server queue and preserve rejected or newer drafts', async () => {
  for (const scenario of ['accepted', 'rejected', 'transport failure', 'new draft', 'other session']) {
    const input = { value: 'original prompt', style: {} };
    const alerts = [];
    let loads = 0;
    const context = vm.createContext({
      currentSession: 'ssrf', currentSessionStatus: 'idle', qewConnected: true,
      sendInFlight: false, pendingAttachments: [], chatInputCache: { ssrf: input.value },
      overrideModel: null, overrideEffort: null, overrideContext: null,
      chatGeneration: 1, chatRefresh: null,
      document: { getElementById: () => input },
      setConnectionState() {}, newOperationID: () => 'operation',
      clearPendingAttachments() {}, alert: message => alerts.push(message),
      loadChat: async () => { loads++; },
      apiCall: async (verb, noun, args) => {
        assert.deepEqual([verb, noun, ...args],
          ['continue', 'session', 'ssrf', '--async', '--operation-id', 'operation', 'original prompt']);
        if (scenario === 'transport failure') throw new Error('HTTP 502');
        if (scenario === 'rejected') return { status: 'error', message: 'Session unavailable' };
        if (scenario === 'new draft') input.value = 'next prompt';
        if (scenario === 'other session') {
          context.currentSession = 'other';
          input.value = 'other draft';
        }
        return { status: 'ok', data: { accepted: true } };
      },
    });
    vm.runInContext(app.slice(app.indexOf('  async function sendSessionPrompt('),
      app.indexOf('  // --- Deploy Agent Wizard ---')), context);
    await context.sendMessage();
    const failed = scenario === 'rejected' || scenario === 'transport failure';
    const queued = !failed && scenario !== 'other session';
    assert.equal(loads, queued ? 1 : 0, scenario);
    assert.equal(input.value, scenario === 'accepted' ? '' :
      scenario === 'new draft' ? 'next prompt' : scenario === 'other session' ? 'other draft' : 'original prompt', scenario);
    assert.equal(context.sendInFlight, false, scenario);
    assert.deepEqual(alerts, failed ?
      ['Send error: ' + (scenario === 'rejected' ? 'Session unavailable' : 'HTTP 502')] : [], scenario);
  }
});

test('rejected review submissions retain comments and do not appear queued', async () => {
  const button = {};
  const alerts = [];
  const context = vm.createContext({
    currentSession: 'ssrf', diffReview: { comments: { 1: 'review comment' } },
    document: { getElementById: id => id === 'diff-send-submit' ? button : { value: 'overall' } },
    buildReviewPrompt: () => 'review prompt',
    apiCall: async () => ({ status: 'error', message: 'Session unavailable' }),
    localStorage: { removeItem: () => assert.fail('must retain review comments') },
    closeWizard: () => assert.fail('must keep review open'),
    chatGeneration: 1, alert: message => alerts.push(message),
  });
  vm.runInContext(app.slice(app.indexOf('  async function sendSessionPrompt('),
    app.indexOf('  async function sendMessage(')), context);
  vm.runInContext(app.slice(app.indexOf('  async function submitReview('),
    app.indexOf('  async function showDiff(')), context);
  await context.submitReview();
  assert.deepEqual(alerts, ['Send error: Session unavailable']);
  assert.equal(button.disabled, false);
  assert.equal(button.textContent, 'Send to agent');
});

test('session Back/Forward stays in Qew across nested sessions, reloads and deep links', async () => {
  for (const deepLink of [false, true]) {
    const entries = [
      { url: new URL('https://qew.test/login'), state: null },
      { url: new URL('https://qew.test/?filter=active' + (deepLink ? '#/session/parent' : '')), state: null },
    ];
    let index = 1;
    const elements = new Map();
    const context = vm.createContext({
      currentSession: null, currentSessionStatus: '', parentSessionStack: [], chatGeneration: 0,
      chatInputCache: {}, localStorage: { getItem: () => null },
      document: { getElementById(id) {
        if (!elements.has(id)) elements.set(id, { style: {}, value: '', focus() {}, replaceChildren() {} });
        return elements.get(id);
      } },
      releaseActiveWatch() {}, stopDashboardPoll() {}, stopChatPoll() {},
      syncComposeModeToggle() {}, sessionNameFromCache: id => id, sessionNickFromCache: () => '',
      syncSchedulesToggle() {}, syncTodosToggle() {}, setChatTitle() {}, clearPendingAttachments() {}, autoResize() {},
      dismissSkillSuggestions() {},
      loadChat: async () => {}, requestActiveWatch() {}, startChatPoll() {},
      loadDashboard() {}, startDashboardPoll() {},
      window: { addEventListener() {} },
    });
    const location = {};
    for (const key of ['hash', 'pathname', 'search']) {
      Object.defineProperty(location, key, { get: () => entries[index].url[key] });
    }
    context.window.location = location;
    function move(step) {
      const previous = location.hash;
      index += step;
      assert.ok(index >= 0 && index < entries.length);
      if (previous !== location.hash) context.handleRoute();
    }
    context.history = {
      get state() { return entries[index].state; },
      replaceState(state, unused, url) {
        entries[index] = { state, url: new URL(url, entries[index].url) };
      },
      pushState(state, unused, url) {
        const next = { state, url: new URL(url, entries[index].url) };
        entries.splice(index + 1);
        entries.push(next);
        index++;
      },
      back: () => move(-1), forward: () => move(1),
    };
    vm.runInContext(app.slice(app.indexOf('  async function openChat('), app.indexOf('  function loadChat(')), context);
    vm.runInContext(app.slice(app.indexOf('  function openDashEntry('), app.indexOf('  // Re-apply the keyboard selection')), context);
    vm.runInContext(app.slice(app.indexOf('  function initializeRouteHistory('),
      app.indexOf("  window.addEventListener('hashchange'")), context);
    context.initializeRouteHistory();
    if (deepLink) context.handleRoute();
    else await context.openChat('parent', 'Parent', 'mac');
    if (deepLink) context.currentSessionMP = 'mac';
    assert.equal(context.currentSession, 'parent');
    assert.equal(entries[index - 1].url.hash, '');
    assert.equal(entries[index - 1].url.pathname, '/');
    context.document.getElementById('chat-input').value = 'parent draft';
    context.window._openSubagent('child', 'Child');
    assert.equal(context.currentSessionMP, '');
    assert.equal(context.document.getElementById('chat-mp').textContent, '');
    assert.equal(context.parentSessionStack[0].mp, 'mac');
    context.document.getElementById('chat-input').value = 'child draft';
    context.history.back();
    assert.equal(context.currentSession, 'parent');
    assert.equal(context.document.getElementById('chat-input').value, 'parent draft');
    assert.equal(context.parentSessionStack.length, 0);
    context.history.forward();
    assert.equal(context.currentSession, 'child');
    assert.equal(context.document.getElementById('chat-input').value, 'child draft');
    assert.equal(context.parentSessionStack[0].id, 'parent');
    // Reload must reuse the existing entry rather than add another dashboard.
    const length = entries.length;
    context.initializeRouteHistory();
    assert.equal(entries.length, length);
    context.closeChat();
    assert.equal(context.currentSession, 'parent');
    context.closeChat();
    assert.equal(context.currentSession, null);
    assert.equal(location.pathname, '/');
    assert.equal(location.search, '?filter=active');
    assert.equal(location.hash, '');
    context.history.forward();
    assert.equal(context.currentSession, 'parent');
    context.closeChat();
    context.openDashEntry({ sessionId: 'child', name: 'Child', mp: 'windows', parent: 'parent' });
    assert.equal(context.currentSession, 'child');
    assert.equal(context.currentSessionMP, 'windows');
    assert.equal(context.parentSessionStack.length, 0);
    assert.equal(entries[index - 1].url.hash, '');
    context.closeChat();
    assert.equal(context.currentSession, null);
    assert.equal(location.hash, '');
    context.history.forward();
    assert.equal(context.currentSession, 'child');
    assert.equal(context.parentSessionStack.length, 0);
  }
});

test('Markdown preserves literal code and PowerShell continuation backticks', () => {
  const escapeHtml = text => text.replaceAll('&', '&amp;').replaceAll('<', '&lt;').replaceAll('>', '&gt;');
  const context = vm.createContext({ escapeHtml, safeLinkHref: url => url });
  vm.runInContext(app.slice(app.indexOf('  function formatContent('), app.indexOf('  // --- Auto-resize textarea ---')), context);
  const command = [
    'python .\\scripts\\analyze_all_recordings.py `',
    '  "C:\\Users\\charlesfeval\\OneDrive - Microsoft\\20-Current\\video-sharing\\quality-study\\runs\\2026-10-19" `',
    '  --fidelity `',
    '  --ignore-audio `',
    '  --fidelity-starts 40 160 280 400 520 `',
    '  --fidelity-duration 10',
  ].join('\n');
  const literal = '# header\n## nested\n**bold** _italic_ `tick`\n> quote\n| a | b |\n| - | - |\nhttps://example.com [link](https://example.com)\n<script>alert("x")</script>\n' + command;
  for (const fence of ['```powershell', '~~~~text', '````language-with-dashes']) {
    const delimiter = fence.match(/^[`~]+/)[0];
    assert.equal(context.formatContent(fence + '\n' + literal + '\n' + delimiter),
      '<pre><code>' + escapeHtml(literal) + '\n</code></pre>');
  }
  assert.equal(context.formatContent('```powershell\n' + command), '<pre><code>' + command + '</code></pre>');
  assert.equal(context.formatContent(command), command.replaceAll('\n', '<br>'));
  assert.equal(context.formatContent('`# header **literal** https://example.com <tag>`'),
    '<code># header **literal** https://example.com &lt;tag&gt;</code>');
  assert.equal(context.formatContent('``literal `backticks` here``'),
    '<code>literal `backticks` here</code>');
  assert.equal(context.formatContent('# Heading\n**bold** and `code`\nplain'),
    '<h1>Heading</h1><br><strong>bold</strong> and <code>code</code><br>plain');
  assert.equal(context.formatContent('```ps1\r\n# literal\r\n```'),
    '<pre><code># literal\r\n</code></pre>');
  assert.equal(context.formatContent('\0' + '0\0 `safe`'), '&#0;0&#0; <code>safe</code>');
});

test('composer skill suggestions are session-scoped and insert without sending', async () => {
  const requests = [];
  const element = () => ({
    children: [], events: {}, attrs: {},
    append(...children) { this.children.push(...children); },
    replaceChildren() { this.children = []; },
    addEventListener(name, handler) { this.events[name] = handler; },
    setAttribute(name, value) { this.attrs[name] = value; },
    removeAttribute(name) { delete this.attrs[name]; },
    scrollIntoView() {}, focus() {}, setSelectionRange() {},
  });
  const input = element(), panel = element();
  let sent = 0;
  const context = vm.createContext({
    currentSession: 'first', currentSessionAgent: 'copilot', chatGeneration: 1,
    document: {
      activeElement: input,
      getElementById: id => id === 'chat-input' ? input : panel,
      createElement: element,
    },
    apiCall: (verb, noun, args) => new Promise(resolve => requests.push({ call: [verb, noun, ...args], resolve })),
    autoResize() {}, sendMessage: () => sent++, multilineCompose: false,
  });
  vm.runInContext(app.slice(app.indexOf("\n  const chatInput = document.getElementById('chat-input');"),
    app.indexOf('  // Attachments:')), context);
  const type = value => { input.value = value; input.events.input({}); };
  const key = value => {
    const calls = [];
    input.events.keydown({ key: value, preventDefault: () => calls.push('prevent'), stopPropagation: () => calls.push('stop') });
    return calls;
  };
  type('/p');
  type('/pu');
  assert.deepEqual(requests.map(r => r.call), [['list', 'skill', 'first']]);
  context.dismissSkillSuggestions();
  context.currentSession = 'second';
  context.chatGeneration++;
  type('/pu');
  assert.deepEqual(requests[1].call, ['list', 'skill', 'second']);
  requests[0].resolve({ status: 'ok', data: [{ name: 'public', description: 'Wrong workspace' }] });
  await new Promise(setImmediate);
  assert.match(panel.children[0].textContent, /Loading/);
  requests[1].resolve({ status: 'ok', data: [
    { name: 'pull', description: 'Pull changes' },
    { name: 'push', description: 'Commit, version and push' },
    { name: 'review', description: 'Not a prefix match' },
    { name: 'example:report', description: 'A plugin skill' },
  ] });
  await new Promise(setImmediate);
  assert.deepEqual(panel.children.map(option => option.children[0].textContent), ['/pull', '/push']);
  assert.deepEqual(key('ArrowDown'), ['prevent']);
  assert.deepEqual(key('Enter'), ['prevent']);
  assert.equal(input.value, '/push ');
  assert.equal(sent, 0);
  assert.equal(panel.hidden, true);
  type('/example:re');
  assert.deepEqual(panel.children.map(option => option.children[0].textContent), ['/example:report']);
  assert.deepEqual(key('Tab'), ['prevent']);
  assert.equal(input.value, '/example:report ');
  type('/pu');
  assert.deepEqual(key('Escape'), ['prevent', 'stop']);
  assert.equal(input.value, '/pu');
  assert.equal(panel.hidden, true);
  assert.equal(requests.length, 2);

  context.currentSession = 'third';
  context.chatGeneration++;
  type('/');
  requests[2].resolve({ status: 'error', message: 'host offline' });
  await new Promise(setImmediate);
  assert.match(panel.children[0].textContent, /Could not load skills: host offline/);
  key('Escape');
  type('/p');
  assert.deepEqual(requests[3].call, ['list', 'skill', 'third']);
  requests[3].resolve({ status: 'ok', data: [] });
  await new Promise(setImmediate);
  assert.match(panel.children[0].textContent, /No matching skills/);
});

test('conversation help retains action, compose, focus and scrolling shortcuts', () => {
  const source = app.slice(app.indexOf("  document.addEventListener('keydown', (e) => {"), app.indexOf('  // --- Routing ---'));
  const actions = {
    c: 'complete', u: 'markready', r: 'resolveattention', e: 'edit', y: 'duplicate', a: 'artifacts', A: 'latestartifact',
    l: 'allsubagents', p: 'project', g: 'diff', t: 'thoughts', o: 'model',
    f: 'effort', w: 'context', m: 'memory', n: 'channels', h: 'schedules',
    K: 'compact', D: 'distill', s: 'stop', d: 'delete', q: 'back',
  };
  const cases = [
    ...Object.entries(actions).map(([key, action]) => [{ key }, [['command', action]], true]),
    [{ key: '1' }, [['close'], ['subagent', 'child', 'Child']], true],
    [{ key: 'Escape' }, [['close-palette', true]], true],
    [{ key: 'p', ctrlKey: true }, [['close-palette', false], ['compose']], true],
    [{ key: 'i' }, [['close-palette', false], ['focus-input', true]], true],
    ...['j', 'k'].map((key, i) => [{ key, ctrlKey: true, repeat: true }, [['nav'], ['line', i === 0 ? 1 : -1]], true]),
    ...['j', 'ArrowDown', 'k', 'ArrowUp'].map((key, i) => [{ key }, [['nav'], ['line', i < 2 ? 1 : -1]], true]),
    ...['d', 'u'].flatMap((key, i) => ['ctrlKey', 'metaKey'].map(modifier =>
      [{ key, [modifier]: true }, [['page', i === 0 ? 1 : -1]], true])),
    [{ key: 'e', repeat: true }, [], false],
    [{ key: 'p', ctrlKey: true, repeat: true }, [], false],
    [{ key: 'e', isComposing: true }, [], false],
    [{ key: 'e', altKey: true }, [], false],
  ];
  for (const [modal, inputs, expected, prevented] of [
    ...cases.map(([inputs, expected, prevented]) => ['help', inputs, expected, prevented]),
    ['none', { key: 'p', ctrlKey: true }, [['compose']], true],
    ['none', { key: 'i' }, [['focus-input', true]], true],
    ['none', { key: 'd', ctrlKey: true }, [['page', 1]], true],
    ['none', { key: 'a' }, [['artifacts']], true],
    ['none', { key: 'a', target: { closest: () => true } }, [], false],
    ['none', { key: 'A', shiftKey: true }, [['latestartifact']], true],
    ['none', { key: 'A', target: { closest: () => true } }, [], false],
    ['none', { key: 'A', repeat: true }, [], false],
    ['edit', { key: 'A' }, [], false],
    ['subagents', { key: 'a' }, [['new-subagent']], true],
    ['subagents', { key: 'a', repeat: true }, [], false],
    ...['p', 'j', 'k', 'd', 'u'].map(key => ['edit', { key, ctrlKey: true }, [], false]),
    ['edit', { key: 'i' }, [], false],
  ]) {
    const calls = [];
    let listener;
    const input = {};
    const context = vm.createContext({
      currentSession: 'parent', cmdPaletteOpen: modal === 'help', chatNavMode: false,
      overridePicker: null, lastSubagents: [{ sessionId: 'child', name: 'Child' }],
      document: {
        activeElement: {},
        getElementById: id => id === 'chat-input' ? input : { style: { display: 'flex' } },
        querySelector: selector => selector === '.modal-overlay' ? modal !== 'none' :
          selector === '.cmd-palette[aria-label="Session commands"]' ? modal === 'help' :
          selector === '.cmd-palette[aria-label="All subagents"]' ? modal === 'subagents' : null,
        addEventListener: (event, handler) => { listener = handler; },
      },
      closeCmdPalette: focus => calls.push(['close-palette', focus]),
      toggleComposeMode: () => calls.push(['compose']),
      exitChatNavMode: focus => calls.push(['focus-input', focus]),
      enterChatNavMode: () => calls.push(['nav']),
      chatScrollLine: direction => calls.push(['line', direction]),
      chatScroll: direction => calls.push(['page', direction]),
      runCmd: command => calls.push(['command', command]),
      openArtifactsModal: () => calls.push(['artifacts']),
      viewLatestArtifact: () => calls.push(['latestartifact']),
      createNewSubagent: () => calls.push(['new-subagent']),
      allSubagents: [],
      closeWizard: () => calls.push(['close']),
      window: { _openSubagent: (...args) => calls.push(['subagent', ...args]) },
      handleProjectFilterKey: () => false,
      handleDiffModalKey: () => false, handleWizardListKey() {},
    });
    vm.runInContext(app.slice(app.indexOf('  function handleAllSubagentsKey('),
      app.indexOf('  async function showWizardStep1(')), context);
    vm.runInContext(source, context);
    let defaultPrevented = false;
    listener({ ctrlKey: false, metaKey: false, altKey: false, repeat: false, isComposing: false,
      target: { closest: () => null }, ...inputs, preventDefault() { defaultPrevented = true; } });
    assert.deepEqual(calls, expected, `${modal}: ${JSON.stringify(inputs)}`);
    assert.equal(defaultPrevented, prevented, `${modal}: ${JSON.stringify(inputs)}`);
  }
});

test('resolve attention command reuses the banner resolver after closing the palette', () => {
  const calls = [];
  const context = vm.createContext({
    cmdPaletteOpen: true,
    closeWizard: () => calls.push('close'),
    resolveAttention: () => calls.push('resolve'),
  });
  vm.runInContext(app.slice(app.indexOf('  function runCmd('),
    app.indexOf('  function subagentsFromResponse(')), context);
  context.runCmd('resolveattention');
  assert.equal(context.cmdPaletteOpen, false);
  assert.deepEqual(calls, ['close', 'resolve']);
});

test('Add subagent opens the shared create wizard with parent host and path', async () => {
  let step1 = 0;
  const context = vm.createContext({
    currentSession: 'parent', projectsCache: [], traitsCache: [],
    renderWizardModal() {}, escapeHtml: text => text,
    loadTraitsCache: async () => {},
    showWizardStep1: async () => { step1++; },
    apiCall: async (verb, noun, args) => {
      assert.deepEqual([verb, noun, ...args], ['show', 'session', 'parent']);
      return { status: 'ok', data: { moneypenny: 'parent-host', path: '/parent/path' } };
    },
  });
  vm.runInContext(app.slice(app.indexOf('  async function createNewSubagent('), app.indexOf('  async function adoptSession(')), context);
  await context.createNewSubagent();
  assert.equal(step1, 1);
  assert.equal(context.wizardState.parentId, 'parent');
  assert.equal(context.wizardState.selectedMP, 'parent-host');
  assert.equal(context.wizardState.currentPath, '/parent/path');
  assert.equal(context.wizardState.copy, false);
});

test('shared create wizard routes creation modes and retains fields on failure', async () => {
  for (const mode of ['auto', 'create', 'copy', 'copy-history', 'subagent', 'subagent-error', 'scratch', 'worktree', 'copy-scratch', 'copy-worktree']) {
    const copy = mode.startsWith('copy');
    const workspaceMode = mode.replace(/^copy-/, '');
    const values = {
      'wiz-prompt': 'Build it', 'wiz-name': 'worker', 'wiz-nick': 'worker-nick',
      'wiz-project': 'project', 'wiz-agent': 'copilot', 'wiz-model': 'model',
      'wiz-effort': 'high', 'wiz-context': 'long_context', 'wiz-sysprompt': 'instructions',
      'wiz-env': 'SETTING=value', 'wiz-compaction': 'custom', 'wiz-compaction-threshold': '150',
      'wiz-ponsonbies': mode === 'create' ? '' : copy ? 'engineering:read' : 'none',
    };
    const agentFields = [['--agent', 'copilot'], ['--model', 'model'], ['--effort', 'high'], ['--context', 'long_context']];
    if (mode === 'auto') {
      for (const [flag] of agentFields) values['wiz-' + flag.slice(2)] = '';
    }
    const elements = Object.fromEntries(Object.entries(values).map(([id, value]) => [id, { value }]));
    elements['wiz-yolo'] = { checked: false };
    elements['wiz-copy-history'] = { checked: mode === 'copy-history' };
    elements['wiz-copy-artifacts'] = { checked: mode === 'copy-history' || mode === 'copy-scratch' };
    elements['wiz-submit'] = {};
    const subagent = mode.startsWith('subagent');
    const events = [];
    const context = vm.createContext({
      wizardState: { copy, sourceId: 'source', parentId: subagent ? 'parent' : '',
        selectedMP: 'host', currentPath: '/work', workspaceMode, worktreeFolder: 'jamy', worktreeBranch: 'features/jamy' },
      document: {
        getElementById: id => elements[id],
        querySelectorAll: () => [{ value: 'trait' }],
      },
      traitsCache: [{ id: 'trait' }],
      gadgetCapabilities: { args: () => ['--gadget-memory=false'] },
      selectedPonsonbies: () => values['wiz-ponsonbies'],
      validateCompactionThreshold: () => '',
      window: { jamesCompactionThreshold: thresholds,
        _openSubagent: (...args) => events.push(['open', ...args]) },
      closeWizard: () => events.push(['close']),
      loadDashboard: async () => events.push(['dashboard']),
      loadChat: async () => events.push(['chat']),
      alert: message => events.push(['error', message]),
      apiCall: async (verb, noun, args) => {
        events.push([verb, noun, Array.from(args)]);
        return mode === 'subagent-error' ? { status: 'error', message: 'rejected' } :
          { status: 'ok', data: { session_id: 'child' } };
      },
    });
    vm.runInContext(app.slice(app.indexOf('  async function submitCreateSession('), app.indexOf('  function renderWizardModal(')), context);
    await context.submitCreateSession();
    const [verb, noun, args] = events[0];
    assert.equal(verb, copy ? 'copy' : 'create');
    assert.equal(noun, subagent ? 'subsession' : 'session');
    if (subagent) assert.equal(args[0], 'parent');
    if (copy) assert.equal(args[0], 'source');
    assert.equal(args.includes('--copy-history'), mode === 'copy-history');
    assert.equal(args.includes('--copy-artifacts'), mode === 'copy-history' || mode === 'copy-scratch');
    for (const [flag, value] of [
      ['-m', 'host'], ['--name', 'worker'], ['--project', 'project'],
      ...(mode === 'auto' ? [] : agentFields),
      ['--system-prompt', 'instructions'], ['--env', 'SETTING=value'],
      ['--compaction', 'custom'], ['--compaction-threshold-tokens', '150000'], ['--traits', 'trait'],
    ]) assert.equal(args[args.indexOf(flag) + 1], value, flag);
    if (mode === 'auto') {
      for (const [flag] of agentFields) assert.ok(!args.includes(flag), flag);
    }
    if (workspaceMode === 'scratch') {
      assert.ok(args.includes('--no-folder'));
      assert.ok(!args.includes('--path'));
    } else {
      assert.equal(args[args.indexOf('--path') + 1], '/work');
    }
    if (workspaceMode === 'worktree') {
      assert.ok(args.includes('--worktree-folder=jamy'));
      assert.ok(args.includes('--worktree-branch=features/jamy'));
    }
    assert.ok(args.includes('--gadget-memory=false'));
    assert.equal(args[args.indexOf('--ponsonbies') + 1], values['wiz-ponsonbies'] || 'none');
    if (subagent) assert.ok(args.includes('--yolo=false'));
    assert.equal(args.at(-1), 'Build it');
    if (mode === 'subagent-error') {
      assert.deepEqual(events.slice(1), [['error', 'Error: rejected']]);
      assert.equal(elements['wiz-submit'].disabled, false);
      assert.equal(elements['wiz-submit'].textContent, 'Deploy Subagent');
    } else {
      assert.deepEqual(events.slice(1), subagent ? [['close'], ['open', 'child', 'worker']] : [['close'], ['dashboard']]);
    }
  }
});

test('moneypenny setup commands verify downloads and preserve installations by default', () => {
  const context = vm.createContext({});
  vm.runInContext(app.slice(app.indexOf('  function moneypennySetupCommand('), app.indexOf('  async function showAddMoneypennyModal(')), context);
  const pin = 'SHA256:' + 'a'.repeat(43);
  const artifact = name => ({ url: 'https://github.com/cfe84/james/releases/download/v1.2.3/' + name, sha256: 'a'.repeat(64) });
  for (const platform of ['mac', 'windows']) {
    const release = artifact(platform === 'mac' ? 'james-darwin-arm64.tar.gz' : 'james-windows-amd64.zip');
    const command = context.moneypennySetupCommand(platform, release, 'relay:443/laptop', pin, false);
    assert.match(command, /--non-interactive --user --auto-update/);
    assert.match(command, /--show-public-key/);
    assert.doesNotMatch(command, /--force/);
    assert.ok(command.indexOf(platform === 'mac' ? 'shasum' : 'Get-FileHash') < command.indexOf('--show-public-key'));
    assert.match(context.moneypennySetupCommand(platform, release, 'relay:443/laptop', pin, true), /--force/);
    assert.throws(() => context.moneypennySetupCommand(platform, release, 'relay:443/', pin), /session ID/);
    assert.throws(() => context.moneypennySetupCommand(platform, release, 'relay:443/laptop', ''), /fingerprint/);
    assert.throws(() => context.moneypennySetupCommand(platform, { ...release, sha256: '' }, 'relay:443/laptop', pin), /metadata/);
  }
  const { spawnSync } = require('node:child_process');
  const command = context.moneypennySetupCommand('mac', artifact('james-darwin-arm64.tar.gz'), 'relay:443/laptop', pin);
  assert.equal(spawnSync('/bin/bash', ['-n'], { input: command }).status, 0);
});

test('mac setup executes only a verified archive and passes service arguments intact', () => {
  const { spawnSync } = require('node:child_process');
  const crypto = require('node:crypto');
  const os = require('node:os');
  const root = fs.mkdtempSync(path.join(os.tmpdir(), 'james-setup-test-'));
  try {
    const tools = path.join(root, 'tools');
    const bundle = path.join(root, 'james-darwin-arm64');
    fs.mkdirSync(tools);
    fs.mkdirSync(bundle);
    fs.writeFileSync(path.join(tools, 'uname'), '#!/bin/sh\ncase "$1" in -s) echo Darwin;; -m) echo arm64;; esac\n', { mode: 0o755 });
    fs.writeFileSync(path.join(tools, 'curl'), '#!/bin/sh\nwhile [ "$#" -gt 0 ]; do if [ "$1" = -o ]; then cp "$FIXTURE_ARCHIVE" "$2"; exit; fi; shift; done\nexit 1\n', { mode: 0o755 });
    fs.writeFileSync(path.join(bundle, 'moneypenny'), '#!/bin/sh\nprintf "%s\\n" "$@" >> "$FIXTURE_CALLS"\nif [ "$1" = --show-public-key ]; then echo "ssh-ed25519 TEST_PUBLIC_KEY"; fi\n', { mode: 0o755 });
    const companions = ['mi6-client', 'hem', 'gadgets'];
    for (const name of companions) fs.writeFileSync(path.join(bundle, name), '', { mode: 0o755 });
    const archive = path.join(root, 'fixture.tar.gz');
    const packed = spawnSync('tar', ['-czf', archive, '-C', root, 'james-darwin-arm64']);
    assert.equal(packed.status, 0, packed.stderr.toString());
    const context = vm.createContext({});
    vm.runInContext(app.slice(app.indexOf('  function moneypennySetupCommand('), app.indexOf('  async function showAddMoneypennyModal(')), context);
    const pin = 'SHA256:' + 'a'.repeat(43);
    const digest = crypto.createHash('sha256').update(fs.readFileSync(archive)).digest('hex');
    for (const scenario of ['verified', 'bad digest', 'existing binary']) {
      const home = path.join(root, `${scenario} home`);
      fs.mkdirSync(home);
      const bin = path.join(home, '.local/bin');
      const existing = path.join(bin, 'hem');
      if (scenario === 'existing binary') {
        fs.mkdirSync(bin, { recursive: true });
        fs.writeFileSync(existing, 'existing hem');
      }
      const calls = path.join(home, 'calls');
      const command = context.moneypennySetupCommand('mac', {
        url: 'https://github.com/cfe84/james/releases/download/v1.2.3/james-darwin-arm64.tar.gz',
        sha256: scenario === 'bad digest' ? '0'.repeat(64) : digest,
      }, "relay'quoted:443/laptop", pin, false);
      const result = spawnSync('/bin/bash', ['-c', command], {
        env: { ...process.env, HOME: home, PATH: tools + path.delimiter + process.env.PATH, FIXTURE_ARCHIVE: archive, FIXTURE_CALLS: calls },
      });
      if (scenario === 'verified') {
        assert.equal(result.status, 0, result.stderr.toString());
        assert.deepEqual(fs.readdirSync(bin).sort(), [...companions, 'moneypenny'].sort());
        assert.ok(fs.existsSync(calls), result.stdout.toString() + result.stderr.toString());
        assert.equal(fs.readFileSync(calls, 'utf8'), [
          '--show-public-key', 'install', '--non-interactive', '--user', '--auto-update',
          '--mi6', "relay'quoted:443/laptop", '--mi6-server-fingerprint', pin, '--show-public-key', '',
        ].join('\n'));
        assert.match(result.stdout.toString(), /TEST_PUBLIC_KEY/);
      } else {
        assert.notEqual(result.status, 0);
        assert.equal(fs.existsSync(calls), false);
        assert.equal(fs.existsSync(path.join(bin, 'moneypenny')), false);
        if (scenario === 'existing binary') {
          assert.match(result.stderr.toString(), /Refusing to overwrite .*hem/);
          assert.equal(fs.readFileSync(existing, 'utf8'), 'existing hem');
        }
      }
    }
  } finally {
    fs.rmSync(root, { recursive: true, force: true });
  }
});

test('moneypenny onboarding exposes partial outcomes and never rolls trust back', async () => {
  for (const scenario of ['success', 'no-key', 'local', 'trust-failed', 'registration-failed', 'connectivity-failed', 'private-key', 'prefill-failed']) {
    const elements = new Map();
    const element = id => {
      if (!elements.has(id)) elements.set(id, {
        value: '', style: {}, listeners: {},
        addEventListener(event, callback) { this.listeners[event] = callback; },
      });
      return elements.get(id);
    };
    const calls = [];
    const context = vm.createContext({
      document: { getElementById: element },
      renderWizardModal() {}, closeWizard() { throw new Error('Do not hide onboarding outcomes'); },
      loadMoneypennies() {}, alert(message) { throw new Error(message); },
      apiCall: async (verb, noun, args) => {
        calls.push([verb, noun, Array.from(args)]);
        if (verb === 'diagnose') return scenario === 'prefill-failed' ? { status: 'error', message: 'Unavailable' } : { status: 'ok', data: {} };
        const failure = scenario === 'trust-failed' && noun === 'mi6-key' ||
          ['registration-failed', 'connectivity-failed'].includes(scenario) && verb === 'add' && noun === 'moneypenny';
        return failure ? { status: 'error', message: scenario === 'connectivity-failed' ? 'connectivity check failed' : 'Rejected' } : { status: 'ok' };
      },
    });
    vm.runInContext(app.slice(app.indexOf('  async function showAddMoneypennyModal('), app.indexOf('  // --- Projects Management ---')), context);
    await context.showAddMoneypennyModal();
    if (scenario === 'prefill-failed') {
      assert.match(element('mp-onboarding-status').textContent, /Could not load relay defaults.*Unavailable/);
      continue;
    }
    element('mp-name').value = 'laptop';
    element('mp-type').value = scenario === 'local' ? 'local' : 'mi6';
    element('mp-mi6-addr').value = 'relay:443/laptop';
    element('mp-mi6-server-fingerprint').value = 'SHA256:' + 'a'.repeat(43);
    element('mp-public-key').value = scenario === 'private-key' ? '-----BEGIN PRIVATE KEY-----' :
      scenario === 'no-key' || scenario === 'local' ? '' : 'ssh-ed25519 AAAA';
    await element('mp-submit').listeners.click();
    const actions = calls.slice(1).map(([verb, noun]) => `${verb} ${noun}`);
    if (scenario === 'private-key') {
      assert.deepEqual(actions, []);
      assert.match(element('mp-onboarding-status').textContent, /not a private key/);
    } else if (scenario === 'trust-failed') {
      assert.deepEqual(actions, ['add mi6-key']);
      assert.match(element('mp-onboarding-status').textContent, /registration not attempted/);
    } else if (scenario === 'registration-failed' || scenario === 'connectivity-failed') {
      assert.deepEqual(actions, ['add mi6-key', 'add moneypenny']);
      assert.match(element('mp-onboarding-status').textContent, /remains authorized/);
      assert.equal(element('mp-submit').disabled, false);
      if (scenario === 'connectivity-failed') assert.match(element('mp-onboarding-status').textContent, /connectivity check failed/);
    } else {
      assert.deepEqual(actions, scenario === 'no-key' || scenario === 'local' ?
        ['add moneypenny'] : ['add mi6-key', 'add moneypenny']);
      assert.equal(element('mp-submit').disabled, true);
      assert.match(element('mp-onboarding-status').textContent, /Connectivity: reachable/);
    }
    assert.ok(!actions.some(action => action.startsWith('delete')));
    const trust = calls.find(([, noun]) => noun === 'mi6-key');
    if (trust) assert.deepEqual(trust[2], ['ssh-ed25519 AAAA', '--mi6', 'relay:443', '--mi6-server-fingerprint', 'SHA256:' + 'a'.repeat(43)]);
  }
});

test('dashboard completion selects the next visible session before the request', () => {
  for (const [ids, selected, expected] of [
    [['a', 'b', 'c'], 'b', 'c'],
    [['a', 'b'], 'b', 'a'],
    [['a'], 'a', ''],
    [['a', 'c'], 'a', 'c'],
  ]) {
    const calls = [];
    const context = vm.createContext({
      dashEntries: ids.map(sessionId => ({ sessionId })),
      dashSelectedId: selected,
      applyDashSelection() { calls.push(['selection', context.dashSelectedId]); },
      completeSession(id) { calls.push(['complete', id, context.dashSelectedId]); },
    });
    const source = app.slice(app.indexOf('  function dashAction(cmd)'), app.indexOf('  // --- Project filter ---'));
    vm.runInContext(`${source}\ndashAction('complete');`, context);
    assert.deepEqual(calls, [['selection', expected], ['complete', selected, expected]]);
  }
  assert.match(app, /c: \(\) => dashAction\('complete'\), C: \(\) => dashAction\('complete'\)/);
});

test('agent messages and callbacks collapse to a first-line preview without collapsing human chat', () => {
  const disclosures = [
    { dataset: { agentTurn: '1' }, open: false },
    { dataset: { agentTurn: '2' }, open: false },
  ];
  const container = {
    html: '', scrollHeight: 0, scrollTop: 0, clientHeight: 0,
    get innerHTML() { return this.html; },
    set innerHTML(html) {
      this.html = html;
      disclosures.forEach(details => { details.open = false; });
    },
    querySelectorAll(selector) {
      return selector.endsWith('[open]') ? disclosures.filter(details => details.open) : disclosures;
    },
  };
  const context = vm.createContext({
    document: { getElementById: () => container },
    window: { jamesAgentFace: agentFace },
    chatConversation: [
      { id: 1, role: 'user', content: 'agent <prompt>\nmore details', source_session_id: 'sender', source_name: 'cecil' },
      { id: 2, role: 'callback', content: '↩️ Callback from cecil:\r\n\r\nFinished\r\nresult details', source_name: 'cecil' },
      { role: 'user', content: 'human prompt' },
      { role: 'assistant', content: 'reply' },
    ],
    lastSubagents: [], lastActivity: [], lastTodos: null, expandedTodos: false, queuedMessages: { items: [] }, chatTotal: 4,
    currentSession: 'receiver-id', currentSessionNick: '', currentSessionName: 'receiver', currentSessionStatus: 'idle',
    thoughtMode: 'Hidden', userLabel: 'you', userPhoto: 'data:image/png;base64,AAAA',
    lastChatHTML: '', chatForceScrollBottom: false,
    collapseSupersededActivityTurns: turns => turns,
    collapseSupersededActivityEvents: events => events,
    truncateActivityContent: text => text.split('\n')[0],
    formatContent: text => text.replaceAll('<', '&lt;').replaceAll('>', '&gt;'),
    escapeHtml: text => text.replaceAll('<', '&lt;').replaceAll('>', '&gt;'),
    escapeAttr: text => text,
    ensureChatScrollable() {},
  });
  const source = app.slice(app.indexOf('  function renderTodos('), app.indexOf('  // --- Attachments ---'));
  vm.runInContext(`${source}\nrenderChat(false);`, context);
  assert.match(container.innerHTML, /<details class="msg agent-message" data-agent-turn="1">\s*<summary class="msg-role agent-user">cecil<span class="agent-message-preview">: agent &lt;prompt&gt;<\/span><\/summary>\s*<div class="msg-content">agent &lt;prompt&gt;\nmore details<\/div>/);
  assert.match(container.innerHTML, /<details class="msg agent-message callback" data-agent-turn="2">\s*<summary class="msg-role">↩️ cecil<span class="agent-message-preview">: Finished<\/span><\/summary>/);
  assert.ok(container.innerHTML.includes(`${agentFace.render('sender')}<details`));
  assert.ok(container.innerHTML.includes(agentFace.renderPhoto(context.userPhoto)));
  assert.ok(container.innerHTML.includes(agentFace.render('receiver-id')));
  assert.match(container.innerHTML, /msg-role user">you/);
  assert.match(container.innerHTML, /msg-role assistant">receiver/);

  disclosures[1].open = true;
  context.currentSessionNick = 'New nickname';
  context.chatConversation.push({ role: 'assistant', content: 'another reply' });
  context.renderChat(false);
  assert.deepEqual(disclosures.map(details => details.open), [false, true]);
  assert.ok(container.innerHTML.includes(agentFace.render('receiver-id')));

  const css = fs.readFileSync(path.join(__dirname, '../pkg/web/static/index.html'), 'utf8');
  assert.match(css, /\.msg-role\.agent-user\s*\{\s*color:\s*var\(--danger\)/);
  assert.match(css, /\.msg\.callback \{ color: var\(--muted\);/);

  context.chatConversation = [
    { role: 'user', content: 'old prompt' },
    { role: 'thinking', content: 'past thought' },
    { role: 'assistant', content: 'old reply' },
    { role: 'scheduled', content: 'current prompt' },
    { role: 'thinking', content: 'current thought\nfull detail' },
  ];
  context.currentSessionStatus = 'working';
  context.lastActivity = [{ type: 'tool_use', summary: 'live tool' }];
  context.queuedMessages = { items: [{ id: '42', prompt: 'queued follow-up' }] };
  for (const [mode, current, full, past] of [
    ['Hidden', false, false, false],
    ['Compact', true, false, false],
    ['Full', true, true, false],
    ['Historic', true, true, true],
  ]) {
    context.thoughtMode = mode;
    context.renderChat(false);
    for (const [text, visible] of [
      ['current prompt', current], ['current thought', current], ['live tool', current],
      ['full detail', full], ['past thought', past],
    ]) {
      assert.equal(container.innerHTML.includes(text), visible, `${mode}: ${text}`);
    }
    const activity = current ? 'live tool' : 'Working…';
    assert.match(container.innerHTML, new RegExp(`${activity}[\\s\\S]*\\[Queued\\][\\s\\S]*queued follow-up`), mode);
  }
  context.thoughtMode = 'Full';
  context.currentSessionStatus = 'idle';
  context.renderChat(false);
  assert.doesNotMatch(container.innerHTML, /past thought|current thought|live tool/);
});

test('working chat todo summaries show the active position and full lists escape native content', () => {
  const context = vm.createContext({ escapeHtml: text => text.replaceAll('<', '&lt;') });
  const source = app.slice(app.indexOf('  function renderTodos('), app.indexOf('  function renderChat('));
  vm.runInContext(source, context);
  const snapshot = { items: [
    { content: 'plan', status: 'done' },
    { content: '<execute>', status: 'in_progress' },
    { content: 'report', status: 'pending' },
  ] };
  assert.match(context.renderTodos(snapshot, false), /▶️ 2\/3: &lt;execute>/);
  const full = context.renderTodos(snapshot, true);
  assert.match(full, /<s>plan<\/s>/);
  assert.match(full, /In progress.*&lt;execute>/);
  assert.match(full, /Pending.*report/);
  assert.equal(context.renderTodos({ items: [] }, false), '');
  assert.match(context.renderTodos({ unavailable: true }, false), /unavailable/);
  const finished = { items: [
    { content: 'old task', status: 'done' },
    { content: 'skipped task', status: 'cancelled' },
  ] };
  for (const full of [false, true]) {
    assert.equal(context.renderTodos(finished, full), '');
    assert.notEqual(context.renderTodos({ ...finished, truncated: true }, full), '');
  }
});

function dashboardHarness() {
  let html = '';
  let rows = [];
  const container = {
    get innerHTML() { return html; },
    set innerHTML(value) {
      html = value;
      rows = [...value.matchAll(/class="session-row" data-session-id="([^"]+)"/g)].map(match => ({
        dataset: { sessionId: match[1] },
        setAttribute() {}, addEventListener() {},
      }));
    },
    scrollTop: 140,
    querySelector() { return rows[0] || null; },
    querySelectorAll() { return rows; },
  };
  const saved = new Map();
  const context = vm.createContext({
    window: { jamesAgentFace: agentFace },
    document: { getElementById: () => container },
    localStorage: { setItem: (key, value) => saved.set(key, value) },
    escapeAttr: value => String(value).replaceAll('"', '&quot;'),
    escapeHtml: value => String(value).replaceAll('<', '&lt;'),
    relativeTime: () => '',
    fuzzyMatch: (query, target) => target.toLowerCase().includes(query.toLowerCase()),
    applyDashSelection() {},
    excludedProjects: new Set(), projectsCache: [], categoryDefaults: {}, categoryFilterOverrides: {}, projectFilterCursor: 0, projectFilterOptions: [],
    dashSelectedId: '',
    lastDashboardData: null,
    dashEntries: [],
    dashRowSigs: {},
    lastDashRenderSig: null,
    dashExpanded: new Set(), dashAllSessions: false, dashShowCompleted: false, dashGroupByProject: false,
  });
  const source = app.slice(app.indexOf('  function renderDashboard(data)'), app.indexOf('  // Open a dashboard entry'));
  const projectFilter = app.slice(app.indexOf('  function dashboardProjectOptions('), app.indexOf('  // fuzzyMatch returns'));
  const projectLabel = app.slice(app.indexOf('  function cacheProjects('), app.indexOf('  // --- Traits ---'));
  vm.runInContext(`${source}\n${projectFilter}\n${projectLabel}\nglobalThis.render = renderDashboard;`, context);
  return { context, container, saved };
}

test('project list displays server counts and stale state without changing saved status', async () => {
  const { context } = dashboardHarness();
  const inputs = ['display', 'override-filter'].map(setting => ({
    dataset: { categorySetting: setting, categoryIndex: '1' },
    checked: false, disabled: false,
    addEventListener(event, handler) { this[event] = handler; },
  }));
  const container = { innerHTML: '', querySelectorAll: selector => selector === '[data-category-setting]' ? inputs : [] };
  context.document.getElementById = () => container;
  const rows = [
    ['empty', 'Empty', 'active', '', '', '[]', 'Background', '0', '0', 'stale'],
    ['work', 'Work', 'active', '', '', '[]', 'Background', '2', '3', 'active'],
    ['done', 'Done', 'done', '', '', '[]', '', '0', '4', 'done'],
    ['old', 'Older server', 'active', '', '', '[]'],
  ];
  const defaults = { Background: false }, overrides = { Background: true }, updates = [], alerts = [];
  let fail = false;
  let categoryOrder;
  context.apiCall = async (verb, noun, args) => {
    if (verb === 'update') {
      updates.push(args);
      return fail ? { status: 'error', message: 'Save failed' } : { status: 'ok' };
    }
    return { status: 'ok', data: { rows, category_defaults: defaults, category_filter_overrides: overrides, category_order: categoryOrder } };
  };
  context.loadProjects = async () => {};
  context.alert = message => alerts.push(message);
  context.applyMgmtCursor = () => {};
  const source = app.slice(app.indexOf('  async function loadProjectsList()'), app.indexOf('  async function deleteProject('));
  vm.runInContext(source, context);
  await context.loadProjectsList();
  assert.match(container.innerHTML, /mgmt-badge stale">stale/);
  assert.match(container.innerHTML, /0 active · 0 completed/);
  assert.match(container.innerHTML, /2 active · 3 completed/);
  assert.match(container.innerHTML, /0 active · 4 completed/);
  assert.match(container.innerHTML, /Older server/);
  assert.equal((container.innerHTML.match(/data-action="artifacts"/g) || []).length, rows.length);
  assert.equal(context.projectsCache.find(p => p.name === 'Empty').status, 'active');
  assert.equal(context.excludedProjects.has('Empty'), true);
  assert.equal(context.excludedProjects.has('Done'), true);
  assert.ok(container.innerHTML.indexOf('data-project-name="Empty"') < container.innerHTML.indexOf('data-project-name="Work"'));
  assert.ok(container.innerHTML.indexOf('data-project-name="Older server"') < container.innerHTML.indexOf('aria-label="Reorder category Background"'));
  assert.match(container.innerHTML, /aria-label="Override filter Background"[^>]+checked/);
  for (const input of inputs) {
    input.checked = true;
    await input.change();
    assert.equal(input.disabled, false);
    assert.deepEqual(Array.from(updates.at(-1)), ['--name=Background', '--' + input.dataset.categorySetting + '=true']);
    fail = true;
    input.checked = false;
    await input.change();
    assert.equal(input.checked, true, 'failed save rolls the checkbox back');
    assert.equal(input.disabled, false);
    fail = false;
  }
  assert.equal(alerts.length, 2);
  assert.match(alerts[0], /Save failed/);
  categoryOrder = ['Background', ''];
  rows.reverse();
  await context.loadProjectsList();
  assert.ok(container.innerHTML.indexOf('aria-label="Reorder category Background"') < container.innerHTML.indexOf('data-project-name="Older server"'));
  assert.ok(container.innerHTML.indexOf('data-project-name="Work"') < container.innerHTML.indexOf('data-project-name="Empty"'));
});

test('project and category handles save drag and keyboard order without changing groups', async () => {
  const categories = ['Work', '', 'Home'];
  const rows = [['a', 'Alpha', '', '', '', '', 'Work'], ['b', 'Beta', '', '', '', '', 'Work'], ['c', 'Personal', '', '', '', '', 'Home']];
  const makeNode = dataset => {
    const classes = new Set();
    return {
      dataset,
      classList: { add: name => classes.add(name), remove: (...names) => names.forEach(name => classes.delete(name)) },
      getBoundingClientRect: () => ({ top: 0, height: 100 }),
    };
  };
  const groups = categories.map((_, i) => makeNode({ categoryIndex: String(i) }));
  const projectRows = rows.map(row => makeNode({ projectId: row[0] }));
  groups.forEach((group, i) => {
    group.querySelectorAll = () => projectRows.filter((_, j) => rows[j][6] === categories[i]);
    group.querySelector = () => group;
  });
  projectRows.forEach((row, i) => { row.parentElement = groups[categories.indexOf(rows[i][6])]; });
  const handles = [...projectRows, ...groups].map((source, i) => ({
    dataset: { reorderKind: i < rows.length ? 'project' : 'category', reorderId: i < rows.length ? rows[i][0] : String(i - rows.length) },
    closest: () => source,
    addEventListener(event, handler) { this[event] = handler; },
    setPointerCapture() {}, focus() {},
  }));
  const container = {
    parentElement: { scrollTop: 10, getBoundingClientRect: () => ({ top: 0, bottom: 100 }) },
    querySelectorAll: selector => selector === '.project-reorder-handle' ? handles : groups,
  };
  const calls = [], alerts = [];
  let hit, fail = false, reloads = 0, frame;
  const context = vm.createContext({
    document: { elementFromPoint: () => ({ closest: () => hit }) },
    requestAnimationFrame: callback => { frame = callback; return 1; },
    cancelAnimationFrame() { frame = null; },
    apiCall: async (verb, noun, args) => {
      calls.push({ verb, noun, order: JSON.parse(args[0].slice('--order='.length)) });
      return fail ? { status: 'error', message: 'Save failed' } : { status: 'ok' };
    },
    loadProjectsList: async () => { reloads++; },
    alert: message => alerts.push(message),
  });
  vm.runInContext(app.slice(app.indexOf('  function setupProjectReordering('), app.indexOf('  async function deleteProject(')), context);
  context.setupProjectReordering(container, rows, categories);
  const event = fields => ({ preventDefault() {}, stopPropagation() {}, pointerId: 1, button: 0, clientX: 10, clientY: 10, ...fields });
  await handles[0].keydown(event({ key: 'ArrowDown' }));
  assert.deepEqual(calls.at(-1), { verb: 'reorder', noun: 'project', order: ['b', 'a', 'c'] });
  await handles[3].keydown(event({ key: 'ArrowDown' }));
  assert.deepEqual(calls.at(-1), { verb: 'reorder', noun: 'category', order: ['', 'Work', 'Home'] });
  const drag = async (handle, target, type = 'pointerup', y = 90) => {
    handle.pointerdown(event());
    hit = target;
    handle.pointermove(event({ clientY: y }));
    await handle[type](event());
  };
  await drag(handles[1], projectRows[0], 'pointerup', 20);
  assert.deepEqual(calls.at(-1), { verb: 'reorder', noun: 'project', order: ['b', 'a', 'c'] });
  await drag(handles[3], groups[2]);
  assert.deepEqual(calls.at(-1), { verb: 'reorder', noun: 'category', order: ['', 'Home', 'Work'] });
  const count = calls.length;
  await drag(handles[0], projectRows[2]);
  await drag(handles[0], projectRows[1], 'pointercancel');
  await handles[0].keydown(event({ key: 'ArrowUp' }));
  assert.equal(calls.length, count, 'cross-category drops, cancelled drags and boundary keys do not save');
  handles[0].pointerdown(event());
  hit = projectRows[1];
  handles[0].pointermove(event({ clientY: 90 }));
  hit = projectRows[0];
  handles[0].pointermove(event());
  await handles[0].pointerup(event());
  assert.equal(calls.length, count, 'returning to the source clears the previous drop target');
  handles[0].pointerdown(event());
  hit = projectRows[1];
  handles[0].pointermove(event({ clientY: 90 }));
  frame();
  assert.equal(container.parentElement.scrollTop, 22, 'dragging near the lower edge scrolls the list');
  handles[0].pointercancel(event());
  assert.equal(frame, null, 'cancelling stops the animation loop');
  fail = true;
  await handles[0].keydown(event({ key: 'ArrowDown' }));
  assert.equal(reloads, count, 'failed saves do not change the displayed order');
  assert.match(alerts[0], /Save failed/);
  assert.ok(handles.every(handle => !handle.disabled));
  assert.deepEqual(rows.map(row => row[0]), ['a', 'b', 'c'], 'authoritative source rows remain unchanged');
});

test('dashboard shows the selected model and refreshes the row when it changes', () => {
  const { context, container } = dashboardHarness();
  const data = model => ({ rows: [['session', 'Arnold', '', 'idle', 'mac', '', '', '', 'opencode', '', model]] });
  context.render(data('azure/gpt-6-luna'));
  const rowElement = container.querySelector();
  assert.match(container.innerHTML, /opencode · azure\/gpt-6-luna/);
  context.render(data('azure/gpt-6-sol'));
  assert.match(rowElement.innerHTML, /opencode · azure\/gpt-6-sol/);
  context.render(data(''));
  assert.match(rowElement.innerHTML, />opencode<\/span>/);
  assert.doesNotMatch(rowElement.innerHTML, /opencode ·/);
  context.render(data('<unsafe>'));
  assert.match(rowElement.innerHTML, /&lt;unsafe>/);
});

test('workstream arrows follow visible descendants across completion and refresh', () => {
  const { context, container } = dashboardHarness();
  const child = { session_id: 'child', name: 'Review', execution: 'idle', depth: 1 };
  const data = { workstreams: [{
    root_session_id: 'parent', section: 'quiet', active: 1, running: 0, unread: 0,
    sessions: [{ session_id: 'parent', name: 'James', execution: 'idle', depth: 0 }, child],
  }] };
  context.render(data);
  const row = container.querySelector();
  assert.match(container.innerHTML, /data-expand="parent"/);
  child.completed = true;
  context.render(data);
  assert.doesNotMatch(row.innerHTML, /data-expand=/);
  context.dashShowCompleted = true;
  context.render(data);
  assert.match(row.innerHTML, /data-expand="parent"/);
  context.dashShowCompleted = false;
  context.render(data);
  assert.doesNotMatch(row.innerHTML, /data-expand=/);
  child.attention = { kind: 'needs_action', reason: 'Resolve blocker' };
  context.render(data);
  assert.match(row.innerHTML, /data-expand="parent"/);
  child.attention = null;
  child.completed = false;
  context.render(data);
  assert.match(row.innerHTML, /data-expand="parent"/);
});

test('workstreams retain hierarchy, independent state, expansion, selection and filter context', () => {
  const { context, container, saved } = dashboardHarness();
  const data = { workstreams: [{
    root_session_id: 'parent', section: 'needs_you', active: 3, running: 1, unread: 1, unavailable: 0,
    sessions: [
      { session_id: 'parent', name: 'Research', nick: 'ian', execution: 'idle', depth: 0, moneypenny: 'mac' },
      { session_id: 'child', parent_session_id: 'parent', name: 'Collect', execution: 'working', depth: 1, moneypenny: 'mac' },
      { session_id: 'nested', parent_session_id: 'child', name: 'Findings', execution: 'idle', unread: true, depth: 2, moneypenny: 'mac' },
      { session_id: 'done', parent_session_id: 'parent', name: 'Archived', execution: 'idle', completed: true, depth: 1, moneypenny: 'mac' },
    ],
  }] };
  context.render(data);
  assert.deepEqual(Array.from(context.dashEntries, e => e.sessionId), ['parent']);
  assert.match(container.innerHTML, /Needs you/);
  assert.match(container.innerHTML, /<span class="session-nick">ian<\/span> Research/);
  assert.ok(container.innerHTML.includes(agentFace.render('parent')));
  assert.doesNotMatch(container.innerHTML, /workstream-nick/);
  assert.match(container.innerHTML, /3 active · 1 running · 1 unread/);
  assert.match(container.innerHTML, /class="session-status idle">idle<\/span>/);
  assert.doesNotMatch(container.innerHTML, /class="session-status working"/);
  assert.equal(container.scrollTop, 140);
  assert.equal(data.rows.length, 4, 'quick switcher cache retains collapsed descendants');
  context.toggleWorkstream('parent', true);
  assert.deepEqual(Array.from(context.dashEntries, e => e.sessionId), ['parent', 'child', 'nested']);
  assert.equal((container.innerHTML.match(/Needs you/g) || []).length, 1);
  assert.equal(saved.get('qewExpandedWorkstreams'), 'parent');
  context.dashSelectedId = 'nested';
  context.render(data);
  assert.equal(context.dashSelectedId, 'nested');
  context.toggleWorkstream('parent', false);
  assert.equal(context.dashSelectedId, 'parent');
  context.dashAllSessions = true;
  context.render(data);
  assert.equal(context.dashEntries.length, 3);
  context.dashShowCompleted = true;
  context.render(data);
  assert.equal(context.dashEntries.length, 4);
  // Completed ancestors are retained, but unrelated completed branches are not.
  data.workstreams[0].sessions[0].completed = true;
  data.workstreams[0].sessions.splice(3, 0,
    { session_id: 'completed-branch', parent_session_id: 'parent', name: 'Old branch', execution: 'idle', completed: true, depth: 1 });
  context.dashShowCompleted = false;
  context.render(data);
  assert.deepEqual(Array.from(context.dashEntries, e => e.sessionId), ['parent', 'child', 'nested']);
  data.workstreams[0].sessions[2].name = '<unsafe>';
  context.render(data);
  assert.match(container.querySelectorAll()[2].innerHTML, /&lt;unsafe>/);
});

function dashboardKeyboardHarness() {
  const calls = [];
  let listener, modal = false;
  const list = { tagName: 'DIV', focus() { context.document.activeElement = list; } };
  const button = { tagName: 'BUTTON' };
  const context = vm.createContext({
    currentSession: null, cmdPaletteOpen: false, overridePicker: null,
    dashEntries: [{ sessionId: 'parent', rootId: 'parent' }],
    dashSelectedId: 'parent',
    toggleWorkstream: (id, expanded) => calls.push([id, expanded]),
    activeMgmtList: () => null,
    document: {
      activeElement: list,
      getElementById: id => id === 'dash-content' ? list : { style: { display: 'flex' } },
      querySelector: selector => modal && (selector === '.modal-overlay' ||
        selector === '.cmd-palette[aria-label="Session list shortcuts"]') ? {} : null,
      addEventListener: (event, handler) => { listener = handler; },
    },
    window: {}, closeWizard: () => { modal = false; calls.push(['close']); },
    showDashboardShortcuts: () => { modal = true; context.document.activeElement = button; },
    dashMove: delta => calls.push(['move', delta]),
    dashOpenSelected: () => calls.push(['open']),
    dashAction: action => calls.push(['action', action]),
    openProjectFilter: () => calls.push(['filter']),
    clearProjectFilter: () => calls.push(['clear']),
    showMoneypenniesView() {}, showPonsonbiesView() {}, toggleSound() {},
    openCreateWizard: () => calls.push(['new']),
    showProjectsView() {}, openOmnibar() {}, showTraitsView() {},
  });
  vm.runInContext(app.slice(app.indexOf('  function focusDashboard('),
    app.indexOf('  function openAllSubagent(')), context);
  vm.runInContext(app.slice(app.indexOf("  document.addEventListener('keydown', (e) => {"),
    app.indexOf('  // --- Routing ---')), context);
  return { context, calls, list, button, press(key, extra = {}) {
    let prevented = false;
    listener({ key, target: context.document.activeElement, preventDefault() { prevented = true; }, ...extra });
    return prevented;
  } };
}

test('dashboard help executes list shortcuts and restores list focus on dismissal', () => {
  for (const [key, expected] of [['c', ['action', 'complete']], ['n', ['new']],
    ['/', ['filter']], ['j', ['move', 1]], ['Enter', ['open']], ['Escape', null]]) {
    const { context, calls, list, press } = dashboardKeyboardHarness();
    assert.equal(press('Escape'), true);
    for (const extra of [{ ctrlKey: true }, { metaKey: true }, { altKey: true },
      { repeat: true }, { isComposing: true }]) {
      assert.equal(press('c', extra), false);
      assert.deepEqual(calls, []);
    }
    assert.equal(press('z'), false);
    assert.equal(press(key), true);
    assert.deepEqual(calls, expected ? [['close'], expected] : [['close']]);
    assert.equal(context.document.activeElement, list);
    if (key === 'Escape') {
      assert.equal(press('Enter'), true);
      assert.deepEqual(calls.at(-1), ['open']);
    }
  }
  const { context, calls, button, press } = dashboardKeyboardHarness();
  context.document.activeElement = button;
  assert.equal(press('Enter'), false, 'ordinary toolbar buttons retain native Enter');
  assert.deepEqual(calls, []);
});

test('dashboard h/l reuse directional workstream folding shortcuts', () => {
  const { calls, press } = dashboardKeyboardHarness();
  for (const [key, expanded] of [['h', false], ['l', true], ['ArrowLeft', false], ['ArrowRight', true]]) {
    assert.equal(press(key), true);
    assert.deepEqual(calls.pop(), ['parent', expanded]);
  }
});

test('Manage project grouping affects only Quiet and preserves workstreams, selection and refresh', () => {
  const { context, container } = dashboardHarness();
  const workstream = (id, project, section = 'quiet', children = []) => ({
    root_session_id: id, section, active: 1 + children.length, running: section === 'in_progress' ? 1 : 0,
    sessions: [
      { session_id: id, name: id, project, depth: 0, moneypenny: 'mac', execution: 'idle' },
      ...children,
    ],
  });
  const data = { workstreams: [
    workstream('attention-z', 'Zulu', 'needs_you'),
    workstream('attention-a', 'Alpha', 'needs_you'),
    workstream('running-z', 'Zulu', 'in_progress'),
    workstream('running-a', 'Alpha', 'in_progress'),
    workstream('none', ''),
    workstream('zulu', 'Zulu'),
    workstream('alpha', 'Alpha', 'quiet', [
      { session_id: 'child', name: 'child', project: 'Zulu', depth: 1, moneypenny: 'mac', execution: 'idle' },
    ]),
    workstream('alpha-two', 'Alpha'),
    workstream('done', 'Alpha', 'completed'),
  ] };
  data.workstreams.at(-1).sessions[0].completed = true;
  const original = JSON.stringify(data.workstreams);
  context.render(data);
  assert.doesNotMatch(container.innerHTML, /session-project-heading/);
  const button = { addEventListener(event, handler) { this[event] = handler; }, setAttribute(key, value) { this[key] = value; } };
  context.document.getElementById = id => id === 'dash-group-project-btn' ? button : container;
  const start = app.indexOf("  document.getElementById('dash-group-project-btn').addEventListener");
  vm.runInContext(app.slice(start, app.indexOf("  document.getElementById('mp-back-btn')", start)), context);
  context.dashSelectedId = 'zulu';
  button.click({ currentTarget: button });
  assert.equal(button['aria-pressed'], 'true');
  assert.deepEqual(Array.from(context.dashEntries, e => e.sessionId), [
    'attention-z', 'attention-a', 'running-z', 'running-a', 'alpha', 'alpha-two', 'zulu', 'none',
  ]);
  assert.equal(context.dashSelectedId, 'zulu');
  assert.equal((container.innerHTML.match(/session-project-heading/g) || []).length, 3);
  assert.match(container.innerHTML, /session-project-heading">No project/);
  assert.ok(container.innerHTML.indexOf('session-project-heading') > container.innerHTML.indexOf('data-session-id="running-a"'));
  context.dashExpanded.add('alpha');
  context.render(data);
  assert.deepEqual(Array.from(context.dashEntries, e => e.sessionId).slice(4, 8), ['alpha', 'child', 'alpha-two', 'zulu']);
  assert.equal((container.innerHTML.match(/session-project-heading/g) || []).length, 3, 'child stays under root project');
  context.dashAllSessions = true;
  context.render(data);
  assert.equal((container.innerHTML.match(/session-project-heading/g) || []).length, 3);
  data.workstreams.find(w => w.root_session_id === 'alpha').sessions[0].project = '<Beta>';
  context.render(data);
  assert.match(container.innerHTML, /session-project-heading">&lt;Beta>/);
  button.click({ currentTarget: button });
  assert.equal(button['aria-pressed'], 'false');
  assert.doesNotMatch(container.innerHTML, /session-project-heading/);
  data.workstreams.find(w => w.root_session_id === 'alpha').sessions[0].project = 'Alpha';
  assert.equal(JSON.stringify(data.workstreams), original, 'grouping does not reorder authoritative workstreams');
});

test('project exclusions keep matching descendants, accurate counts and untouched cached data', () => {
  const { context, container } = dashboardHarness();
  const data = { workstreams: [{
    root_session_id: 'parent', section: 'needs_you', active: 3, unread: 1, running: 1, requests: 1,
    sessions: [
      { session_id: 'parent', name: 'Root', project: 'Hidden', depth: 0, execution: 'working',
        attention: { kind: 'needs_answer', reason: 'Excluded question', revision: 1 } },
      { session_id: 'child', name: 'Child', project: 'Keep', depth: 1, execution: 'working' },
      { session_id: 'other', name: 'Other', project: 'Hidden', depth: 1, execution: 'idle', unread: true },
      { session_id: 'none', name: 'Unassigned', depth: 1, execution: 'idle' },
      { session_id: 'archived', project: 'Archived', depth: 1, completed: true, execution: 'idle' },
    ],
  }] };
  const original = JSON.stringify(data);
  context.excludedProjects.add('Hidden');
  context.excludedProjects.add('');
  const filtered = context.filterDashboardProjects(data);
  assert.equal(JSON.stringify(data), original);
  assert.deepEqual(Array.from(filtered.workstreams[0].sessions, s => s.session_id), ['parent', 'child']);
  assert.equal(filtered.workstreams[0].active, 1);
  assert.equal(filtered.workstreams[0].unread, 0);
  assert.equal(filtered.workstreams[0].requests, 0);
  assert.equal(filtered.workstreams[0].section, 'in_progress');
  assert.equal(filtered.workstreams[0].sessions[0].attention, null);
  assert.equal(filtered.workstreams[0].sessions[0].projectContext, true);
  data.workstreams[0].sessions[1].execution = 'idle';
  context.render(data);
  assert.match(container.innerHTML, /Quiet/);
  assert.match(container.innerHTML, /Parent context · Hidden \(excluded\)/);
  assert.match(container.innerHTML, />context<\/span>/);
  assert.doesNotMatch(container.innerHTML, /session-status working|Excluded question/);
  context.excludedProjects.clear();
  context.render(data);
  assert.doesNotMatch(container.innerHTML, /Parent context|>context<\/span>/);
  assert.match(container.innerHTML, /session-status working/);
  context.excludedProjects.add('Hidden');
  context.excludedProjects.add('');
  context.excludedProjects.add('Keep');
  assert.equal(context.filterDashboardProjects(data).workstreams.length, 0);
  context.dashShowCompleted = true;
  assert.deepEqual(Array.from(context.filterDashboardProjects(data).workstreams[0].sessions, s => s.session_id), ['parent', 'archived']);
  assert.deepEqual(Array.from(context.filterDashboardProjects({ rows: [
    ['one', '', 'Keep'], ['two', '', 'Hidden'], ['three', '', ''],
  ] }).rows), []);
  context.excludedProjects.clear();
  assert.equal(context.filterDashboardProjects(data), data);
});

test('category attention override reveals only unresolved requests and restores exclusions after resolution', () => {
  const { context } = dashboardHarness();
  context.cacheProjects([
    ['p', 'Hidden', 'active', '', '', '', 'Background'],
    ['q', 'Other', 'active', '', '', '', 'Private'],
  ], { Background: false, Private: false }, { Background: true });
  context.excludedProjects.add('');
  const parent = { session_id: 'parent', project: 'Hidden', depth: 0, execution: 'working', unread: true };
  const child = { session_id: 'child', project: 'Hidden', depth: 1, completed: true, execution: 'idle',
    attention: { kind: 'failed', reason: 'Background failed', revision: 1 } };
  const data = { workstreams: [{
    root_session_id: 'parent', sessions: [
      parent, child,
      { session_id: 'sibling', project: 'Hidden', depth: 1, execution: 'idle' },
      { session_id: 'private', project: 'Other', depth: 1, attention: { kind: 'needs_action' } },
    ],
  }] };
  for (const kind of ['failed', 'needs_answer', 'needs_action']) {
    child.attention.kind = kind;
    const before = JSON.stringify(data);
    const filtered = context.filterDashboardProjects(data);
    assert.equal(JSON.stringify(data), before, 'projection must not mutate authoritative data');
    const w = filtered.workstreams[0];
    assert.deepEqual(Array.from(w.sessions, s => s.session_id), ['parent', 'child']);
    assert.equal(w.sessions[0].projectContext, true);
    assert.equal(w.sessions[0].attention, null);
    assert.equal(w.sessions[1].attention.kind, kind);
    assert.equal(w.sessions[1].projectContext, undefined);
    assert.equal(w.requests, 1);
    assert.equal(w.active, 0);
    assert.equal(w.running, 0);
    assert.equal(w.unread, 0);
    assert.equal(w.section, 'needs_you');
    assert.equal(context.excludedProjects.has('Hidden'), true, 'attention does not select the project');
  }
  context.cacheProjects([
    ['p', 'Hidden', 'active', '', '', '', 'Background'],
    ['q', 'Other', 'active', '', '', '', 'Private'],
  ], { Background: false, Private: false });
  assert.equal(context.filterDashboardProjects(data).workstreams.length, 0, 'override defaults off');
  context.categoryFilterOverrides.Background = true;
  child.attention = null;
  assert.equal(context.filterDashboardProjects(data).workstreams.length, 0, 'unread/running are not explicit requests');
  context.categoryFilterOverrides[''] = true;
  parent.project = '';
  parent.attention = { kind: 'needs_action' };
  assert.equal(context.filterDashboardProjects(data).workstreams[0].requests, 1, 'Uncategorized includes No project');
});

test('project picker groups categories, folds completed projects and supports batch and individual selection', () => {
  const { context, container } = dashboardHarness();
  let controls = [], rows = [], open = false, focus, markup = '';
  let completed;
  const buttons = new Map();
  const button = id => {
    if (!buttons.has(id)) buttons.set(id, {
      addEventListener(event, handler) { this[event] = handler; },
      focus() { focus = id; },
    });
    return buttons.get(id);
  };
  const list = {
    closest: () => ({ setAttribute() {} }),
    querySelectorAll: selector => {
      if (selector === '.mgmt-row') return rows;
      if (selector === 'input, summary') return controls;
      if (selector === 'input') return controls.filter(input => input.tagName === 'INPUT');
      return controls.filter(input => selector === '[data-project-index]'
        ? input.dataset.projectIndex !== undefined : input.dataset.projectGroup !== undefined);
    },
  };
  container.focus = () => { focus = container; };
  vm.runInContext(app.slice(app.indexOf('  function focusDashboard('),
    app.indexOf('  window._qewCloseDashboardShortcuts')), context);
  context.document.getElementById = id => id === 'dash-content' ? container
    : id === 'project-filter-list' ? open ? list : null : button(id);
  context.closeWizard = () => { open = false; };
  let modalClass;
  context.renderWizardModal = (content, className) => {
    open = true;
    markup = content;
    modalClass = className;
    completed = { open: false };
    const completedStart = content.indexOf('<details');
    controls = [...content.matchAll(/<input type="checkbox" data-project-(index|group)="(\d+)"[^>]*>|<summary[^>]*>/g)].map(match => {
      const summary = match[0].startsWith('<summary');
      const row = { classList: { toggle() {}, add() {}, remove() {} }, scrollIntoView() {} };
      const handlers = {};
      return {
        tagName: summary ? 'SUMMARY' : 'INPUT',
        checked: match[0].includes(' checked'),
        dataset: summary ? {} : { [match[1] === 'index' ? 'projectIndex' : 'projectGroup']: match[2] },
        closest: selector => selector === 'details' ? match.index > completedStart ? completed : null : row,
        addEventListener(event, handler) { handlers[event] = handler; },
        focus() { focus = this; handlers.focus?.(); },
        click() {
          if (summary) completed.open = !completed.open;
          else { this.checked = !this.checked; handlers.change(); }
        },
      };
    });
    rows = controls.map(input => input.closest('.mgmt-row'));
  };
  const projects = [
    ['a', 'Alpha', 'active', '', '', '', 'Work'],
    ['b', '<Beta>', 'done', '', '', '', 'Work'],
    ['c', 'Gamma', 'paused', '', '', '', 'Work'],
  ];
  context.cacheProjects(projects);
  const data = { rows: [['one', 'One', 'Alpha'], ['two', 'Two', '<Beta>'], ['three', 'Three', ''], ['four', 'Four', 'Gamma']] };
  context.render(data);
  assert.equal(context.excludedProjects.has('<Beta>'), true, 'completed projects default off before opening picker');
  const press = (key, extra = {}) => {
    let prevented = false;
    assert.equal(context.handleProjectFilterKey({ key, preventDefault() { prevented = true; }, ...extra }), true);
    return prevented;
  };
  context.openProjectFilter();
  const project = name => controls.find(input => context.projectFilterOptions[Number(input.dataset.projectIndex)] === name);
  const groups = () => controls.filter(input => input.dataset.projectGroup !== undefined);
  assert.equal(modalClass, 'modal-project-filter');
  assert.match(markup, /No project/);
  assert.match(markup, /&lt;Beta>/);
  assert.match(markup, /Completed projects/);
  assert.ok(markup.indexOf('Completed projects') > markup.indexOf('Gamma'));
  assert.equal(completed.open, false);
  assert.equal(context.projectFilterControls().includes(project('<Beta>')), false);
  assert.equal(focus, groups()[0]);
  assert.equal(press(' ', { target: { tagName: 'BUTTON' } }), false, 'buttons retain native Space activation');
  press('k');
  assert.equal(focus, groups()[0]);
  press('j');
  assert.equal(focus, project(''));
  press(' ');
  assert.equal(context.excludedProjects.has(''), true);
  assert.deepEqual(Array.from(context.dashEntries, e => e.sessionId), ['one', 'four']);
  press(' ', { repeat: true });
  assert.equal(project('').checked, false, 'held Space must not repeatedly toggle');
  press('j');
  const work = focus;
  assert.equal(work, groups()[1]);
  press(' ');
  assert.equal(context.dashEntries.length, 0, 'category toggles all its active and paused projects');
  project('Alpha').click();
  assert.equal(work.indeterminate, true);
  work.click();
  assert.equal(work.indeterminate, false);
  assert.equal(project('Gamma').checked, true);
  assert.equal(project('<Beta>').checked, false, 'active category does not select hidden completed members');
  for (let i = 0; i < controls.length && focus.tagName !== 'SUMMARY'; i++) press('j', { repeat: true });
  assert.equal(focus.tagName, 'SUMMARY', 'navigation reaches completed fold without entering hidden rows');
  press(' ');
  assert.equal(completed.open, true);
  press('j');
  press(' ');
  assert.equal(project('<Beta>').checked, true, 'completed category can be selected explicitly');
  press('Escape');
  assert.equal(open, false);
  assert.equal(focus, container);
  context.openProjectFilter();
  assert.equal(completed.open, false, 'completed fold resets on reopen');
  assert.equal(project('<Beta>').checked, true, 'closing preserves explicit choices');
  press('q');
  assert.equal(open, true, 'clear does not close the picker');
  assert.equal(context.excludedProjects.size, 0);
  assert.equal(context.dashEntries.length, 4);
  context.cacheProjects(projects);
  assert.equal(context.excludedProjects.size, 0, 'refresh does not undo explicit completed selection');
  press('n');
  assert.equal(open, true, 'deselect all does not close the picker');
  assert.ok(controls.filter(input => input.tagName === 'INPUT').every(input => !input.checked));
  assert.equal(context.dashEntries.length, 0);
  press('j');
  press(' ');
  assert.equal(context.dashEntries.length, 1, 'a project can be enabled after deselecting all');
  press('n', { repeat: true });
  assert.equal(context.dashEntries.length, 1, 'held n is ignored');
  buttons.get('project-filter-none').click();
  assert.equal(context.dashEntries.length, 0, 'mouse action also deselects all');
  press('q');
  assert.equal(context.dashEntries.length, 4);
  press('d');
  assert.equal(context.excludedProjects.has('<Beta>'), true, 'defaults exclude completed projects again');
  assert.equal(context.dashEntries.length, 3);
  context.categoryDefaults.Work = false;
  buttons.get('project-filter-default').click();
  assert.deepEqual([...context.excludedProjects].sort(), ['<Beta>', 'Alpha', 'Gamma']);
  assert.equal(context.dashEntries.length, 1, 'defaults restore category Display settings');
  press('q');
  press('Escape');
  context.selectOnlyProject('Alpha');
  assert.deepEqual(Array.from(context.dashEntries, e => e.sessionId), ['one']);
  context.clearProjectFilter();
  assert.equal(context.dashEntries.length, 4);
  context.cacheProjects(projects.map(row => row[1] === 'Alpha' ? [row[0], row[1], 'done', ...row.slice(3)] : row));
  assert.equal(context.excludedProjects.has('Alpha'), true, 'newly completed projects default off');
  assert.equal(context.excludedProjects.has('<Beta>'), false, 'existing explicit completed selection is retained');
  assert.doesNotMatch(app, /id="dash-filter"|function openDashFilter|function initDashFilter/);
  assert.match(app, /'\/': openProjectFilter, q: clearProjectFilter/);
});

test('category Display defaults initialize filters without undoing explicit page selections on refresh', () => {
  const { context } = dashboardHarness();
  const rows = [
    ['a', 'Alpha', 'active', '', '', '', 'Work'],
    ['b', 'Beta', 'done', '', '', '', 'Work'],
    ['n', 'Notes', 'active', '', '', '', 'Personal'],
    ['l', 'Loose', 'active', '', '', '', ''],
  ];
  context.cacheProjects(rows, { Work: false, '': false });
  assert.deepEqual([...context.excludedProjects].sort(), ['', 'Alpha', 'Beta', 'Loose']);
  context.clearProjectFilter();
  context.cacheProjects(rows, { Work: false, '': false });
  assert.equal(context.excludedProjects.size, 0, 'manual Show all survives refresh');
  context.cacheProjects([...rows, ['x', 'New work', 'active', '', '', '', 'Work']], { Work: false, '': false });
  assert.equal(context.excludedProjects.has('New work'), true, 'new project inherits category default');
  context.cacheProjects(rows, { Work: true, '': true });
  assert.equal(context.excludedProjects.has('Alpha'), false);
  context.cacheProjects(rows, { Work: false });
  assert.equal(context.excludedProjects.has('Alpha'), true, 'changing the shared default reapplies it');
  context.cacheProjects(rows, { Work: true });
  assert.equal(context.excludedProjects.has('Alpha'), false);
  assert.equal(context.excludedProjects.has(''), false);
  context.cacheProjects(rows.map(row => row[1] === 'Notes' ? [...row.slice(0, 6), 'Hidden'] : row), { Hidden: false });
  assert.equal(context.excludedProjects.has('Notes'), true, 'moving a project into a hidden category applies its default');
  context.cacheProjects(rows, { Hidden: false });
  assert.equal(context.excludedProjects.has('Notes'), false, 'moving to a displayed category restores default visibility');
});

test('collapsed workstreams show and refresh child requests, including completed blockers', () => {
  const { context, container } = dashboardHarness();
  const child = { session_id: 'child', name: 'Deploy', depth: 1, completed: true, execution: 'idle',
    attention: { kind: 'needs_answer', reason: 'Which <host>?', revision: 1 } };
  const data = { workstreams: [{
    root_session_id: 'parent', section: 'needs_you', active: 0, running: 0, unread: 0, requests: 1,
    sessions: [{ session_id: 'parent', name: 'Rollout', summary: 'Checking deployment', depth: 0, completed: true, execution: 'idle' }, child],
  }] };
  context.render(data);
  assert.match(container.innerHTML, /1 need attention/);
  assert.match(container.innerHTML, /Checking deployment/);
  assert.match(container.innerHTML, /Deploy · Needs answer: Which &lt;host>\?/);
  child.attention = { kind: 'needs_action', reason: 'Sign in.', revision: 2 };
  context.render(data);
  assert.match(container.querySelector().innerHTML, /Deploy · Needs action: Sign in\./);
  context.dashExpanded.add('parent');
  context.render(data);
  assert.deepEqual(Array.from(context.dashEntries, e => e.sessionId), ['parent', 'child']);
});

test('dashboard falls back only when the server does not support the workstream view', async () => {
  for (const message of ['flag provided but not defined: -view', 'database unavailable']) {
    const calls = [];
    const rendered = [];
    const errors = [];
    const context = vm.createContext({
      dashboardLegacy: false, dashboardRefresh: null, dashShowCompleted: false, projectFilter: '',
      lastSessionStates: {}, lastDashboardData: null,
      document: { getElementById: () => ({ style: {} }) },
      apiCall: async (verb, noun, args) => {
        calls.push(Array.from(args));
        return calls.length === 1 ? { status: 'error', message } : { status: 'ok', data: { rows: [] } };
      },
      renderDashboard: data => rendered.push(data), showDashboardError: error => errors.push(error),
      setConnectionState() {}, clearBackendRecovery() {}, scheduleBackendRecovery() {},
    });
    vm.runInContext(app.slice(app.indexOf('  function loadDashboard()'), app.indexOf('  function showDashboardError(')), context);
    await context.loadDashboard();
    assert.deepEqual(calls[0], ['--view=workstreams']);
    if (message.includes('-view')) {
      assert.equal(calls.length, 2);
      assert.ok(!calls[1].some(arg => arg.includes('--view')));
      assert.equal(rendered.length, 1);
      await context.loadDashboard();
      assert.ok(!calls[2].some(arg => arg.includes('--view')));
    } else {
      assert.equal(calls.length, 1);
      assert.equal(rendered.length, 0);
      assert.deepEqual(errors, [message]);
    }
  }
});

test('show completed reloads the dashboard projection and discards a superseded response', async () => {
  const calls = [], rendered = [];
  let finishFirst;
  const context = vm.createContext({
    dashboardLegacy: false, dashboardRefresh: null, dashShowCompleted: false,
    document: { getElementById: () => ({ style: {} }) },
    apiCall: async (_verb, _noun, args) => {
      calls.push(Array.from(args));
      if (calls.length === 1) await new Promise(resolve => { finishFirst = resolve; });
      return { status: 'ok', data: { rows: [Array.from(args)] } };
    },
    renderDashboard: data => rendered.push(data.rows[0]),
    showDashboardError: error => assert.fail(error),
    setConnectionState() {}, clearBackendRecovery() {}, scheduleBackendRecovery() {},
  });
  vm.runInContext(app.slice(app.indexOf('  function loadDashboard()'), app.indexOf('  function showDashboardError(')), context);
  const initial = context.loadDashboard();
  context.dashShowCompleted = true;
  assert.equal(context.loadDashboard(), initial);
  finishFirst();
  await initial;
  assert.deepEqual(calls, [['--view=workstreams'], ['--view=workstreams', '--all']]);
  assert.deepEqual(rendered, [['--view=workstreams', '--all']]);
});

test('model picker refreshes a cold cache and surfaces discovery failures', async () => {
  const calls = [];
  const responses = [
    { status: 'ok', data: { models: [] } },
    { status: 'ok', data: { models: [{ name: 'Azure Luna', value: 'azure/GPT-5.6-luna' }] } },
    { status: 'ok', data: { models: [{ name: 'Cached', value: 'azure/cached' }] } },
    { status: 'ok', data: { models: [] } },
    { status: 'error', message: 'opencode model discovery returned no models' },
  ];
  const context = vm.createContext({
    apiCall: async (verb, noun, args) => {
      calls.push({ verb, noun, args: Array.from(args) });
      return responses.shift();
    },
    escapeHtml: value => value,
  });
  const source = app.slice(app.indexOf('  // Hem returns an empty list immediately'), app.indexOf('  // populateOverrideSelects'));
  vm.runInContext(`${source}\nglobalThis.loadModels = loadModels;`, context);
  assert.deepEqual(Array.from(await context.loadModels('personal', 'opencode')), ['azure/GPT-5.6-luna']);
  assert.deepEqual(calls.map(call => call.args), [
    ['-m', 'personal', '--agent', 'opencode'],
    ['-m', 'personal', '--agent', 'opencode', '--refresh'],
  ]);
  assert.deepEqual(Array.from(await context.loadModels('personal', 'opencode')), ['azure/cached']);
  assert.deepEqual(calls[2].args, ['-m', 'personal', '--agent', 'opencode']);
  await assert.rejects(context.loadModels('personal', 'opencode'), /opencode model discovery returned no models/);
});

// Run the application's refresh and socket handlers, substituting only browser
// services, API responses and rendering so timer behavior is deterministic.
function browser({ stableReconcile = false, reconcileRevision = 1, pushFirst = true, storage = new Map() } = {}) {
  const intervals = new Map();
  const timeouts = new Map();
  const calls = [];
  const rendered = [];
  const sockets = [];
  const socketMessages = [];
  const notifications = [], errors = [];
  let timerID = 0;
  let history = { conversation: [], total: 0 };
  let report = {};
  let sessionDetails;
  let queue;
  let pending = null;
  let rejectNext = false;
  const elements = new Map();
  const context = vm.createContext({
    localStorage: { getItem: key => storage.get(key) || null, setItem: (key, value) => storage.set(key, value) },
    console,
    currentSessionName: 'Agent',
    window: { location: { protocol: 'https:', host: 'qew.test' }, jamesCompactionThreshold: thresholds },
    document: {
      getElementById(id) {
        if (!elements.has(id)) elements.set(id, { style: {}, innerHTML: '', addEventListener(event, handler) { this[event] = handler; } });
        return elements.get(id);
      },
    },
    WebSocket: class {
      static OPEN = 1;
      static CONNECTING = 0;
      constructor() { this.readyState = 0; sockets.push(this); }
      send(message) { socketMessages.push(JSON.parse(message)); }
      close() { this.readyState = 3; this.onclose(); }
    },
    setInterval(fn, ms) { const id = ++timerID; intervals.set(id, { fn, ms }); return id; },
    clearInterval(id) { intervals.delete(id); },
    setTimeout(fn, ms) { const id = ++timerID; timeouts.set(id, { fn, ms }); return id; },
    clearTimeout(id) { timeouts.delete(id); },
    apiCall(verb, noun, args) {
      calls.push({ verb, noun, args: Array.from(args) });
      if (rejectNext) { rejectNext = false; return Promise.reject(new Error('offline')); }
      if (verb === 'resolve') {
        if (Number(args[2]) !== report.attention.revision) {
          return Promise.resolve({ status: 'error', message: 'attention changed; refresh before updating' });
        }
        report = { attention: { revision: report.attention.revision + 1, kind: '' } };
        return Promise.resolve({ status: 'ok', data: report });
      }
      const response = verb === 'history'
        ? { status: 'ok', data: { ...history, ...report } }
        : verb === 'reconcile' && stableReconcile
          ? { status: 'ok', data: { session_id: 'session', conversation: null, total: 1, revision: reconcileRevision, generation: 1, ...report } }
          : { status: 'ok', data: verb === 'show' ? { name: 'Other agent', ...report } : { rows: [] } };
      if (pending) {
        const blocked = pending;
        pending = null;
        return blocked.then(() => response);
      }
      return Promise.resolve(response);
    },
    optionalCall: async (verb, noun, args) => {
      if (verb === 'show' && sessionDetails) return { status: 'ok', data: sessionDetails };
      return verb === 'activity' && args.includes('--queue') && queue
        ? { status: 'ok', data: { activity: [], queue } } : null;
    },
    refreshSkillSuggestions() {},
    populateOverrideSelects() { calls.push({ modelsFor: context.controls.host() }); },
    supportsTodos: agent => agent === 'copilot' || agent === 'opencode',
    syncTodosToggle() {},
    syncSchedulesToggle() {},
    setConnectionState() {},
    mergeRecentHistory(data) { context.latestHistory = data; },
    renderChat() { rendered.push(context.latestHistory); },
    renderDashboard() {},
    showNotification: (...args) => notifications.push(args),
    alert: message => errors.push(message),
    escapeHtml: value => String(value).replaceAll('<', '&lt;'),
  });
  const source = pushFirst ? app : app.replace('const PUSH_FIRST = true;', 'const PUSH_FIRST = false;');
  const state = source.slice(source.indexOf("'use strict';"), source.indexOf('  function setConnectionState'));
  const ack = source.slice(source.indexOf('  function acknowledgeRenderedSnapshot'), source.indexOf('  // Optional panels'));
  const dashboard = source.slice(source.indexOf('  // --- Dashboard ---'), source.indexOf('  function renderDashboard'));
  const attention = source.slice(source.indexOf('  function attentionLabel('), source.indexOf('  function toggleWorkstream('));
  const chat = source.slice(source.indexOf('  function renderAttentionBanner('), source.indexOf('  // mergeRecentHistory'));
  const polling = source.slice(source.indexOf('  // --- Polling ---'), source.indexOf('  // --- Helpers ---'));
  const queueRefresh = source.slice(source.indexOf('  async function refreshQueuedChat('), source.indexOf('  function manageQueuedMessage('));
  vm.runInContext(`${state}\n${ack}\n${dashboard}\n${attention}\n${chat}\n${queueRefresh}\n${polling}
    globalThis.controls = {
      loadChat, loadDashboard, connectPushStream, startChatPoll, startDashboardPoll,
      resolveAttention,
      acknowledgeRenderedSnapshot,
      host() { return currentSessionMP; },
      navigate(id, host) {
        currentSession = id;
        currentSessionMP = host || '';
        if (typeof chatGeneration !== 'undefined') chatGeneration++;
        if (typeof generation !== 'undefined') generation = chatGeneration;
        requestActiveWatch();
      },
      cachePanels() {
        currentSessionStatus = 'working';
        lastActivity = [{ summary: 'last good activity' }];
        lastSchedules = [{ id: 1 }];
        allSubagents = [{ sessionId: 'child', status: 'working' }];
      },
      seedDashboard() {
        lastDashboardData = { rows: [['session', 'Agent', '', 'ready', 'mp']] };
      },
      dashboardHTML() { return document.getElementById('dash-content').innerHTML; },
      panels() { return { currentSessionStatus, lastActivity, lastSchedules, allSubagents, queuedMessages }; }
    };`, context);
  return {
    ...context.controls, calls, rendered, sockets, socketMessages, notifications, errors,
    report(value) { report = value; },
    sessionDetails(value) { sessionDetails = value; },
    hostLabel() { return elements.get('chat-mp')?.textContent; },
    queue(value) { queue = value; },
    banner() { return elements.get('chat-attention'); },
    history(content) {
      history = {
        conversation: [{ role: 'assistant', content }],
        total: 1,
        ...(stableReconcile ? { revision: 1, generation: 1 } : {}),
      };
    },
    blockNext() { let release; pending = new Promise(resolve => { release = resolve; }); return release; },
    failNext() { rejectNext = true; },
    async tick(ms) {
      for (const timer of [...intervals.values()].filter(timer => timer.ms === ms)) await timer.fn();
    },
    timers(ms) { return [...intervals.values()].filter(timer => timer.ms === ms).length; },
    timeouts(ms) { return [...timeouts.values()].filter(timer => timer.ms === ms).length; },
    async fireTimeout(ms) {
      const timers = [...timeouts.entries()].filter(([, timer]) => timer.ms === ms);
      for (const [id, timer] of timers) {
        timeouts.delete(id);
        await timer.fn();
      }
    },
    openSocket() {
      context.controls.connectPushStream();
      const socket = sockets.at(-1);
      socket.readyState = 1;
      socket.onopen();
      return socket;
    },
  };
}

test('durable attention survives reads, deduplicates delivery and resolves only the current revision', async () => {
  const storage = new Map();
  const page = browser({ stableReconcile: true, storage });
  const question = { attention: { kind: 'needs_answer', reason: 'Which <region>?', revision: 1 } };
  page.report(question);
  page.navigate('session');
  page.history('Ready to deploy');
  await page.loadChat();
  assert.equal(page.banner().hidden, false);
  assert.match(page.banner().innerHTML, /Needs answer.*Which &lt;region>\?/s);
  assert.equal(page.notifications.length, 1);
  await page.loadChat();
  assert.equal(page.notifications.length, 1);
  assert.equal(page.calls.filter(c => c.verb === 'history').length, 1, 'unchanged metadata did not fetch history');
  assert.equal(page.banner().hidden, false, 'reading did not clear the question');
  const newer = { attention: { kind: 'needs_action', reason: 'Sign in.', revision: 2 } };
  page.report(newer);
  await page.resolveAttention();
  await page.loadChat();
  assert.match(page.errors[0], /attention changed/);
  assert.match(page.banner().innerHTML, /Needs action.*Sign in/s);
  assert.equal(page.notifications.length, 2);
  await page.resolveAttention();
  await page.loadChat();
  assert.equal(page.banner().hidden, true);
  assert.equal(page.notifications.length, 2, 'resolution did not alert');
  assert.deepEqual(page.calls.filter(c => c.verb === 'resolve').map(c => c.args),
    [['session', '--revision', '1'], ['session', '--revision', '2']]);
  // Reload/reconnect can still display the request, but cannot replay delivery.
  const reloaded = browser({ stableReconcile: true, storage });
  reloaded.navigate('session');
  reloaded.report(newer);
  await reloaded.loadChat();
  assert.equal(reloaded.banner().hidden, false);
  assert.equal(reloaded.notifications.length, 0);
  const socket = reloaded.openSocket();
  reloaded.report({ attention: { kind: 'failed', reason: 'Provider unavailable', revision: 1 } });
  socket.onmessage({ data: JSON.stringify({ event: 'session_attention', session_id: 'other' }) });
  await new Promise(setImmediate);
  assert.ok(reloaded.calls.some(c => c.verb === 'show' && c.args[0] === 'other'));
  assert.deepEqual(reloaded.notifications[0], ['Other agent', 'other', 'Failed', 'Provider unavailable']);
});

test('attention popovers retain the session name and tolerate unavailable sound', async () => {
  const popovers = [], opened = [], warnings = [];
  let backgroundAlerts = false;
  const context = vm.createContext({
    soundEnabled: true,
    Audio: class { async play() { throw new Error('autoplay unavailable'); } },
    Notification: class { static permission = 'denied'; },
    console: { warn: (...args) => warnings.push(args) },
    document: {
      getElementById: () => ({ getAttribute: () => String(backgroundAlerts) }),
      createElement: () => ({ addEventListener(event, handler) { this[event] = handler; }, remove() {} }),
      body: { appendChild: popover => popovers.push(popover) },
    },
    setTimeout() {},
    openChat: (...args) => opened.push(args),
  });
  vm.runInContext(app.slice(app.indexOf('  async function playNotificationSound('), app.indexOf('  function toggleSound(')), context);
  context.showNotification('Deploy', 'session', 'Needs answer', 'Which <host>?');
  await new Promise(setImmediate);
  assert.equal(warnings.length, 1);
  assert.equal(popovers[0].textContent, 'Needs answer: Deploy: Which <host>?');
  popovers[0].click();
  assert.deepEqual(opened[0], ['session', 'Deploy']);
  context.soundEnabled = false;
  for (const notification of [
    undefined,
    class { static permission = 'granted'; constructor() { throw new Error('system notification unavailable'); } },
    class { static permission = 'default'; static async requestPermission() { throw new Error('permission unavailable'); } },
  ]) {
    context.Notification = notification;
    await context.showNotification('Deploy', 'session', 'Needs action', 'Sign in.');
    assert.equal(popovers.at(-1).textContent, 'Needs action: Deploy: Sign in.');
  }
  assert.equal(warnings.length, 3, 'unavailable optional delivery is reported without failing the view');
  backgroundAlerts = true;
  await context.showNotification('Deploy', 'session', 'Needs action', 'Sign in.');
  assert.equal(warnings.length, 3, 'Web Push prevents duplicate system notifications');
});

test('session details replace a stale host hint and refresh host-specific models', async () => {
  const page = browser({ stableReconcile: true });
  page.navigate('child', 'stale-host');
  page.sessionDetails({ agent: 'copilot', moneypenny: 'child-host' });
  await page.loadChat();
  assert.equal(page.hostLabel(), '@ child-host');
  page.sessionDetails({ agent: 'copilot', moneypenny: 'new-host' });
  await page.loadChat();
  assert.equal(page.hostLabel(), '@ new-host');
  assert.deepEqual(page.calls.filter(call => call.modelsFor).map(call => call.modelsFor), ['child-host', 'new-host']);
});

test('a fresh conversation loads its queued messages and updates them without a transcript change', async () => {
  const page = browser({ stableReconcile: true });
  page.navigate('session');
  page.history('last reply');
  page.queue({ items: [{ id: '42', prompt: 'pending after reload' }] });
  await page.loadChat();
  assert.equal(page.panels().queuedMessages.items[0].prompt, 'pending after reload');
  const socket = page.openSocket();
  const release = page.blockNext();
  const inFlight = page.loadChat();
  page.queue({ items: [] });
  socket.onmessage({ data: JSON.stringify({ event: 'chat_queue', session_id: 'session' }) });
  release();
  await inFlight;
  await new Promise(setImmediate);
  assert.equal(page.panels().queuedMessages.items.length, 0);
  assert.equal(page.calls.filter(call => call.verb === 'history').length, 1);
});

test('unchanged reconcile polls do not fetch history or change the transcript', async () => {
  const page = browser({ stableReconcile: true, pushFirst: false });
  page.navigate('session');
  page.history('initial');
  page.startChatPoll();
  await page.loadChat();
  const initialHistoryCalls = page.calls.filter(call => call.verb === 'history').length;
  assert.equal(initialHistoryCalls, 1);
  page.history('should not replace unchanged transcript');
  await page.tick(3000);
  await page.tick(3000);
  assert.equal(page.calls.filter(call => call.verb === 'history').length, initialHistoryCalls);
  assert.equal(page.calls.filter(call => call.verb === 'reconcile').length, 2);
  assert.equal(page.rendered.at(-1).conversation[0].content, 'initial');
});

test('changed revision hint triggers immediate reconcile', async () => {
  const page = browser({ stableReconcile: true, reconcileRevision: 2 });
  page.navigate('session');
  page.history('initial');
  await page.loadChat();
  const before = page.calls.length;
  const socket = page.openSocket();
  socket.onmessage({ data: JSON.stringify({
    event: 'chat_message', session_id: 'session',
    data: { revision: 2, generation: 1 },
  }) });
  await Promise.resolve();
  assert.equal(page.calls.length, before + 1);
  assert.equal(page.calls.at(-1).verb, 'reconcile');
});

test('stale and duplicate revision hints are suppressed', async () => {
  const page = browser({ stableReconcile: true, reconcileRevision: 1 });
  page.navigate('session');
  page.history('initial');
  await page.loadChat();
  const socket = page.openSocket();
  await page.loadChat();
  const before = page.calls.length;
  for (const revision of [1, 0]) {
    socket.onmessage({ data: JSON.stringify({
      event: 'chat_message', session_id: 'session',
      data: { revision, generation: 1 },
    }) });
  }
  await Promise.resolve();
  assert.equal(page.calls.length, before);
});

test('explicit resync marker triggers immediate reconcile', async () => {
  const page = browser({ stableReconcile: true, reconcileRevision: 1 });
  page.navigate('session');
  page.history('initial');
  await page.loadChat();
  const socket = page.openSocket();
  await page.loadChat();
  const before = page.calls.length;
  socket.onmessage({ data: JSON.stringify({ event: 'resync_required' }) });
  await Promise.resolve();
  assert.equal(page.calls.length, before + 1);
  assert.equal(page.calls.at(-1).verb, 'reconcile');
});

for (const withSocket of [false, true]) {
  test(`chat advances without hints (${withSocket ? 'healthy WebSocket' : 'no push backend'})`, async () => {
    const page = browser({ pushFirst: !withSocket, stableReconcile: withSocket });
    page.navigate('session');
    page.history('initial');
    page.startChatPoll();
    if (withSocket) page.openSocket();
    await page.loadChat();
    page.history('new reply');
    await page.tick(withSocket ? 60000 : 3000);
    if (withSocket) {
      assert.equal(page.calls.filter(call => call.verb === 'history').length, 1);
      assert.equal(page.timers(60000), 0);
    } else {
      assert.ok(page.timers(3000) <= 1);
    }
  });
}

test('healthy socket is timer-silent and reconnect does not duplicate recovery timers', async () => {
  const page = browser();
  page.startDashboardPoll();
  const socket = page.openSocket();
  await page.loadDashboard();
  const before = page.calls.length;
  await page.tick(60000);
  assert.equal(page.calls.length, before);
  socket.close();
  page.openSocket();
  await page.loadDashboard();
  assert.equal(page.timers(60000), 0);
});

test('healthy push socket retries an active chat after its authoritative read fails', async () => {
  const page = browser();
  page.navigate('session');
  page.history('initial');
  const socket = page.openSocket();
  await page.loadChat();
  page.failNext();
  await page.loadChat();
  assert.equal(socket.readyState, 1);
  assert.equal(page.timeouts(1000), 1);
  page.history('recovered');
  await page.fireTimeout(1000);
  assert.equal(page.rendered.at(-1).conversation[0].content, 'recovered');
  assert.equal(page.timeouts(1000), 0);
});

test('legacy mode keeps frequent polling cadence', async () => {
  const page = browser({ pushFirst: false });
  page.navigate('session');
  assert.ok(page.timers(3000) <= 1);
  page.navigate('');
  page.startDashboardPoll();
  assert.ok(page.timers(5000) <= 1);
});

test('render acknowledgement is current-session and generation guarded', async () => {
  const page = browser({ pushFirst: false });
  page.navigate('session');
  page.history('rendered');
  await page.loadChat();
  page.acknowledgeRenderedSnapshot('session', { revision: 1, generation: 1 });
  await Promise.resolve();
  await Promise.resolve();
  assert.equal(page.calls.filter(call => call.verb === 'ack').length, 1);
  page.navigate('other');
  await Promise.resolve();
  assert.equal(page.calls.filter(call => call.verb === 'ack').length, 1);
});

test('watch responses are generation-safe and session switches request a new watch', async () => {
  const page = browser({ pushFirst: false });
  page.navigate('session-a');
  const socket = page.openSocket();
  const firstRequest = page.socketMessages.find(message => message.verb === 'watch');
  assert.equal(firstRequest.args[0], 'session-a');
  page.navigate('session-b');
  const watchRequests = page.socketMessages.filter(message => message.verb === 'watch');
  assert.equal(watchRequests.at(-1).args[0], 'session-b');
  socket.onmessage({ data: JSON.stringify({
    verb: 'watch', noun: 'session', status: 'ok', request_id: firstRequest.request_id,
    data: { watch_id: 'stale-watch', session_id: 'session-a' },
  }) });
  assert.deepEqual(page.socketMessages.at(-1), {
    verb: 'unwatch', noun: 'watch', args: ['stale-watch'],
  });
});

test('timer ticks and push bursts share one chat refresh and leave hidden dashboard alone', async () => {
  const page = browser();
  page.navigate('session');
  const release = page.blockNext();
  page.startChatPoll();
  const socket = page.openSocket();
  const read = page.loadChat();
  const tick = page.tick(3000);
  for (let i = 0; i < 10; i++) {
    socket.onmessage({ data: JSON.stringify({ verb: 'refresh', noun: 'dashboard' }) });
  }
  assert.equal(page.calls.length, 1);
  release();
  await Promise.all([read, tick]);
  assert.equal(page.rendered.length, 1);
});

test('dashboard refreshes are single-flight and recover after a failed request', async () => {
  const page = browser();
  const release = page.blockNext();
  const first = page.loadDashboard();
  const second = page.loadDashboard();
  assert.equal(page.calls.length, 1);
  release();
  await Promise.all([first, second]);
  page.failNext();
  await page.loadDashboard();
  await page.loadDashboard();
  assert.equal(page.calls.length, 3);
});

test('dashboard keeps the last conversation list during connection loss', async () => {
  const page = browser();
  page.seedDashboard();
  const content = page.dashboardHTML();
  page.failNext();
  await page.loadDashboard();
  assert.equal(page.dashboardHTML(), content);
});

test('chat rejects A-to-B-to-A stale results and refreshes the selected generation', async () => {
  const page = browser();
  page.navigate('a');
  page.history('old a');
  const release = page.blockNext();
  const first = page.loadChat();
  page.navigate('b');
  const second = page.loadChat();
  page.navigate('a');
  page.history('new a');
  const third = page.loadChat();
  assert.equal(page.calls.length, 1);
  release();
  await Promise.all([first, second, third]);
  assert.equal(page.calls.length, 2);
  assert.equal(page.rendered.length, 1);
  assert.equal(page.rendered[0].conversation[0].content, 'new a');
});

test('optional-panel timeout retains last good activity and failed history retries next tick', async () => {
  const page = browser();
  page.navigate('session');
  page.cachePanels();
  page.history('initial');
  page.startChatPoll();
  await page.loadChat();
  page.startChatPoll();
  page.failNext();
  await page.tick(3000);
  assert.equal(page.rendered.length, 1);
  page.history('recovered');
  await page.tick(3000);
  assert.equal(page.rendered.at(-1).conversation[0].content, 'initial');
  const panels = page.panels();
  assert.equal(panels.currentSessionStatus, 'working');
  assert.equal(panels.lastActivity[0].summary, 'last good activity');
  assert.equal(panels.lastSchedules.length, 1);
  assert.equal(panels.allSubagents.length, 1);
});
