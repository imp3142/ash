'use strict';
// Settings: the models ASH talks to, the MCP servers it connects to, how its
// agents work, and the skills they may load. Every change is written to
// ash.json by the server; secrets are shown masked and kept as they are
// unless replaced.

const MASK = '••••••';

const st = {
  doc: null, error: null, msg: null,
  skills: null, skillsError: null,
  tests: {},     // MCP server name -> { loading, doc, error }
  agentsDraft: null,
};

async function loadSettings() {
  try {
    const [doc, sk] = await Promise.all([api('/api/settings'), api('/api/skills')]);
    st.doc = doc; st.skills = sk; st.error = null;
    st.agentsDraft = null;
  } catch (e) { st.error = e.message; }
  render();
  refreshAuth().then(() => { if (route().page === 'settings') render(); });
}

function flash(msg) { st.msg = msg; render(); setTimeout(() => { if (st.msg === msg) { st.msg = null; render(); } }, 4000); }

async function save(path, body, okMsg) {
  try { await api(path, body); st.error = null; await loadSettings(); if (okMsg) flash(okMsg); return true; } catch (e) { st.error = e.message; render(); return false; }
}

function viewSettings(r) {
  if (!st.doc && !st.error) loadSettings();
  const tab = r.a || 'models';
  const root = el('div', { class: 'settings' });
  root.append(el('div', { class: 'tabs', style: 'margin-top:0' }, [['models', 'Models'], ['mcp', 'MCP servers'], ['agents', 'Agents'], ['skills', 'Skills']].map(([k, l]) =>
    el('a', { href: '#/settings/' + k, class: tab === k ? 'on' : '' }, l))));
  if (st.error) root.append(el('div', { class: 'note err' }, st.error));
  if (st.msg) root.append(el('div', { class: 'note' }, '✓ ', st.msg));
  if (!st.doc) { root.append(el('p', { class: 'empty' }, 'Loading…')); return root; }
  if (st.doc.error) { root.append(el('div', { class: 'note err' }, 'ash.json: ', st.doc.error)); return root; }
  if (!st.doc.editable) root.append(el('div', { class: 'note' }, 'ASH is listening beyond loopback, so settings are read-only here. Edit ', el('span', { class: 'mono' }, st.doc.path), ' on the server.'));
  root.append(el('p', { class: 'dim' }, 'Settings live in ', el('span', { class: 'mono' }, st.doc.path), '; the previous version is kept as .bak. Changes apply to the next run.'));
  root.append({ models: tabModels, mcp: tabMCP, agents: tabAgents, skills: tabSkills }[tab]?.() || tabModels());
  return root;
}

// ---------------------------------------------------------------------------
// models
// ---------------------------------------------------------------------------

function tabModels() {
  const d = st.doc;
  const names = Object.keys(d.providers).sort();
  const box = el('div', {});
  box.append(el('p', { class: 'dim' }, 'API keys are never stored here: each provider reads its key from an environment variable of the process running ashx. ',
    'The openai kind speaks the Chat Completions API — OpenAI, Azure, OpenRouter, vLLM, llama.cpp, Ollama.'));
  box.append(el('table', {}, el('thead', {}, el('tr', {}, ['Name', 'Kind', 'Model', 'Endpoint', 'Key', ''].map((h) => el('th', {}, h)))),
    el('tbody', {}, names.map((n) => {
      const p = d.providers[n];
      return el('tr', {},
        el('td', { class: 'mono' }, n, d.default === n ? el('span', { class: 'tag' }, 'default') : ''),
        el('td', {}, p.spec.kind), el('td', { class: 'mono' }, p.spec.model),
        el('td', { class: 'mono dim' }, p.spec.base_url || '—'),
        el('td', {}, p.credentials ? '✓ ' : el('span', { class: 'bad' }, '✗ '), el('span', { class: 'mono dim' }, p.spec.base_url && !p.spec.api_key_env ? 'none needed' : p.key_env)),
        el('td', { class: 'num' }, d.editable && [
          el('button', { class: 'link', onclick: () => providerDialog(n, p.spec) }, 'edit'), ' ',
          d.default !== n && el('button', { class: 'link', onclick: () => save('/api/settings/general', { default: n }, n + ' is the default') }, 'make default'), ' ',
          el('button', { class: 'link', onclick: () => confirm('Remove provider ' + n + '?') && save('/api/settings/provider', { name: n, delete: true }, 'removed ' + n) }, 'remove')]));
    }))));
  if (d.editable) box.append(el('div', { class: 'row', style: 'margin-top:12px' }, el('button', { class: 'primary', onclick: () => providerDialog('', { kind: 'anthropic', model: 'claude-opus-5-5', effort: 'high' }) }, 'Add a model')));
  return box;
}

function providerDialog(name, spec) {
  const p = { ...spec };
  let n = name;
  const num = (v) => (v === '' ? undefined : +v);
  const field = (label, key, attrs) => el('label', {}, label, el('input', { value: p[key] ?? '', spellcheck: 'false', ...attrs, oninput: (e) => { p[key] = attrs && attrs.type === 'number' ? num(e.target.value) : e.target.value || undefined; } }));
  const err = el('div', {});
  const body = el('form', { class: 'dlg-form', onsubmit: async (e) => {
    e.preventDefault();
    try { await api('/api/settings/provider', { name: n, provider: p }); $('#dialog').close(); await loadSettings(); flash('saved ' + n); } catch (x) { err.replaceChildren(el('div', { class: 'note err' }, x.message)); }
  } },
  el('label', {}, 'Name (used by -provider and the agent roles)', el('input', { value: n, disabled: !!name, required: true, oninput: (e) => { n = e.target.value.trim(); } })),
  el('label', {}, 'Kind', el('select', { onchange: (e) => { p.kind = e.target.value; } }, ['anthropic', 'openai'].map((k) => el('option', { value: k, selected: p.kind === k }, k)))),
  field('Model', 'model', { required: true }),
  field('Base URL (blank for the provider\'s own)', 'base_url'),
  field('Key environment variable (blank: ANTHROPIC_API_KEY or OPENAI_API_KEY)', 'api_key_env'),
  field('Max output tokens', 'max_tokens', { type: 'number', min: 0 }),
  el('label', {}, 'Effort (anthropic)', el('select', { onchange: (e) => { p.effort = e.target.value || undefined; } }, ['', 'low', 'medium', 'high', 'xhigh', 'max'].map((k) => el('option', { value: k, selected: (p.effort || '') === k }, k || '(default)')))),
  el('label', {}, 'Thinking', el('select', { onchange: (e) => { p.thinking = e.target.value || undefined; } }, ['', 'adaptive', 'summarized', 'off'].map((k) => el('option', { value: k, selected: (p.thinking || '') === k }, k || '(default)')))),
  err, el('div', { class: 'row' }, el('button', { class: 'primary' }, 'Save')));
  dialog(name ? 'Model ' + name : 'Add a model', body);
}

// ---------------------------------------------------------------------------
// MCP servers
// ---------------------------------------------------------------------------

const MCP_TEMPLATES = {
  'ServiceNow (OAuth)': { url: 'https://<instance>.service-now.com/sncapps/mcp-server/mcp/<server>', auth: { type: 'oauth', client_id: '<client ID>', token_auth_method: 'none', redirect_uri: 'http://localhost:8347/callback', auth_url: 'https://<instance>.service-now.com/oauth_auth.do', token_url: 'https://<instance>.service-now.com/oauth_token.do', revocation_url: 'https://<instance>.service-now.com/oauth_revoke.do' } },
  'HTTP with OAuth discovery': { url: 'https://mcp.example.com/mcp', auth: { type: 'oauth', client_id: '<client ID>' } },
  'HTTP with an API key': { url: 'https://mcp.example.com/mcp', headers_env: { Authorization: 'EXAMPLE_MCP_TOKEN' } },
  'Local command (stdio)': { command: '/usr/local/bin/some-mcp', args: ['--read-only'], env: {} },
};

function tabMCP() {
  const d = st.doc;
  const auth = {};
  ((state.auth && state.auth.servers) || []).forEach((s) => { auth[s.server] = s; });
  const box = el('div', {});
  box.append(el('p', { class: 'dim' }, 'Agents reach these servers\' tools through the approval gate: the ticket tool (', el('span', { class: 'mono' }, d.ticket.tool || 'not set'),
    ') runs, restricted to the case\'s tickets; tools whose names read like writes are denied; the rest wait for your approval. Agents → approval rules overrides that.'));
  if (!d.mcp.length) box.append(el('p', { class: 'muted' }, 'No MCP servers yet.'));
  for (const m of d.mcp) {
    const s = m.spec;
    const a = auth[m.name];
    const t = st.tests[m.name];
    box.append(el('div', { class: 'card' },
      el('h4', {}, el('span', { class: 'mono' }, m.name), s.disabled && el('span', { class: 'tag' }, 'disabled'),
        el('span', { class: 'dim mono' }, s.url || [s.command, ...(s.args || [])].join(' ')),
        s.auth && (a && a.logged_in ? el('span', { class: 'tag good' }, 'logged in') : el('span', { class: 'tag bad' }, 'not logged in'))),
      el('div', { class: 'row' },
        el('button', { onclick: () => testMCP(m.name) }, t && t.loading ? 'Testing…' : 'Test & list tools'),
        s.auth && el('button', { onclick: () => dialog('Log in', authPanel()) }, a && a.logged_in ? 'Login…' : 'Log in'),
        d.editable && el('button', { onclick: () => mcpDialog(m.name, s) }, 'Edit'),
        d.editable && el('button', { onclick: () => save('/api/settings/mcp', { name: m.name, server: { ...s, disabled: !s.disabled } }, (s.disabled ? 'enabled ' : 'disabled ') + m.name) }, s.disabled ? 'Enable' : 'Disable'),
        d.editable && el('button', { onclick: () => confirm('Remove MCP server ' + m.name + '?') && save('/api/settings/mcp', { name: m.name, delete: true }, 'removed ' + m.name) }, 'Remove')),
      t && t.error && el('div', { class: 'note err' }, t.error),
      t && t.doc && (t.doc.ok ? el('table', { class: 'inner tools' }, el('tbody', {}, t.doc.tools.map((x) => el('tr', {},
        el('td', { class: 'mono' }, x.name), el('td', {}, el('span', { class: 'policy p-' + x.policy, title: x.why }, x.policy)), el('td', { class: 'dim' }, x.description)))))
        : el('div', { class: 'note err' }, t.doc.error))));
  }
  if (d.editable) box.append(el('div', { class: 'row', style: 'margin-top:12px' }, el('button', { class: 'primary', onclick: () => mcpDialog('', null) }, 'Add an MCP server')));
  box.append(el('h3', {}, 'Ticket tool'));
  box.append(ticketForm());
  return box;
}

async function testMCP(name) {
  st.tests[name] = { loading: true }; render();
  try { st.tests[name] = { doc: await api('/api/settings/mcp/test?name=' + encodeURIComponent(name)) }; } catch (e) { st.tests[name] = { error: e.message }; }
  render();
}

function mcpDialog(name, spec) {
  let n = name;
  const text = el('textarea', { rows: 16, spellcheck: 'false', class: 'mono' });
  text.value = JSON.stringify(spec || MCP_TEMPLATES['ServiceNow (OAuth)'], null, 2);
  const err = el('div', {});
  const body = el('form', { class: 'dlg-form', onsubmit: async (e) => {
    e.preventDefault();
    let server;
    try { server = JSON.parse(text.value); } catch (x) { err.replaceChildren(el('div', { class: 'note err' }, 'Not valid JSON: ' + x.message)); return; }
    // A pasted Claude Desktop entry may carry its name around it.
    if (server.mcpServers) { const k = Object.keys(server.mcpServers)[0]; n = n || k; server = server.mcpServers[k]; }
    try { await api('/api/settings/mcp', { name: n, server }); $('#dialog').close(); await loadSettings(); flash('saved ' + n); } catch (x) { err.replaceChildren(el('div', { class: 'note err' }, x.message)); }
  } },
  el('label', {}, 'Name — its tools are called <name>__<tool>', el('input', { value: n, disabled: !!name, required: true, oninput: (e) => { n = e.target.value.trim(); } })),
  !name && el('div', { class: 'row' }, el('span', { class: 'dim' }, 'Start from:'), Object.keys(MCP_TEMPLATES).map((k) =>
    el('button', { type: 'button', class: 'link', onclick: () => { text.value = JSON.stringify(MCP_TEMPLATES[k], null, 2); } }, k))),
  el('label', {}, 'Definition, in the shape Claude Desktop uses (url or command; headers, headers_env, env, auth, tools, disabled). ' + MASK + ' keeps a secret as it is.', text),
  el('p', { class: 'dim' }, 'OAuth: the server administrator registers a client for ASH; its redirect URI must match exactly. When it is this interface\'s own address (http://localhost:8347/callback), the login comes back here.'),
  err, el('div', { class: 'row' }, el('button', { class: 'primary' }, 'Save')));
  dialog(name ? 'MCP server ' + name : 'Add an MCP server', body);
}

function ticketForm() {
  const d = st.doc;
  const t = { ...d.ticket };
  return el('form', { class: 'row', onsubmit: (e) => { e.preventDefault(); save('/api/settings/general', { ticket: t }, 'saved the ticket tool'); } },
    el('label', { class: 'grow' }, 'Tool that fetches a ticket (server.tool)', el('input', { value: t.tool || '', placeholder: 'tickets.get_ticket', spellcheck: 'false', oninput: (e) => { t.tool = e.target.value.trim() || undefined; } })),
    el('label', {}, 'Argument taking the ticket number', el('input', { value: t.arg || '', placeholder: 'ticket_id', spellcheck: 'false', oninput: (e) => { t.arg = e.target.value.trim() || undefined; } })),
    d.editable && el('button', {}, 'Save'));
}

// ---------------------------------------------------------------------------
// agents
// ---------------------------------------------------------------------------

function tabAgents() {
  const d = st.doc;
  if (!st.agentsDraft) st.agentsDraft = { ...d.agents, approval: { ...(d.agents.approval || {}) } };
  const a = st.agentsDraft;
  const providers = Object.keys(d.providers).sort();
  const num = (label, key, ph) => el('label', {}, label, el('input', { type: 'number', min: 0, value: a[key] ?? '', placeholder: ph,
    oninput: (e) => { a[key] = e.target.value === '' ? undefined : +e.target.value; } }));
  const role = (label, key) => el('label', {}, label, el('select', { onchange: (e) => { a[key] = e.target.value || undefined; } },
    el('option', { value: '' }, `(solve.provider, else ${d.default || 'the default'})`), providers.map((p) => el('option', { value: p, selected: a[key] === p }, p))));
  const rules = Object.entries(a.approval).sort(([x], [y]) => x.localeCompare(y));
  let newPat = '', newPol = 'ask';
  return el('form', { onsubmit: (e) => { e.preventDefault(); save('/api/settings/general', { agents: a }, 'saved the agent settings'); } },
    el('h3', {}, 'Roles'),
    el('p', { class: 'dim' }, 'The planner forms hypotheses and assigns checks; workers carry them out with ASH\'s tools; the reporter drafts the reply; the assistant answers you in a case\'s chat. A cheaper model is often enough for workers.'),
    el('div', { class: 'inputs' }, role('Planner', 'planner'), role('Workers', 'worker'), role('Reporter', 'reporter'), role('Chat', 'chat')),
    el('h3', {}, 'Limits'),
    el('div', { class: 'inputs' }, num('Workers at once', 'workers', '3'), num('Planner tool steps per wake', 'planner_steps', '14'),
      num('Worker tool steps per check', 'worker_steps', '20'), num('Checks per case', 'max_intents', '24'),
      num('Seconds a call waits for approval', 'approval_timeout_seconds', '900')),
    el('h3', {}, 'Approval rules'),
    el('p', { class: 'dim' }, 'Globs on <server>__<tool>; the most specific match wins. Without a rule: the ticket tool is allowed, names that read like writes (create, update, comment, work_note, close, assign…) are denied, everything else asks. ASH drafts — it does not post.'),
    el('table', { class: 'inner rules' }, el('tbody', {},
      rules.map(([pat, pol]) => el('tr', {}, el('td', { class: 'mono' }, pat),
        el('td', {}, el('select', { onchange: (e) => { a.approval[pat] = e.target.value; } }, ['allow', 'ask', 'deny'].map((p) => el('option', { value: p, selected: p === pol }, p)))),
        el('td', {}, el('button', { type: 'button', class: 'link', onclick: () => { delete a.approval[pat]; render(); } }, 'remove')))),
      el('tr', {}, el('td', {}, el('input', { placeholder: 'tickets__search_*', spellcheck: 'false', oninput: (e) => { newPat = e.target.value.trim(); } })),
        el('td', {}, el('select', { onchange: (e) => { newPol = e.target.value; } }, ['ask', 'allow', 'deny'].map((p) => el('option', { value: p }, p)))),
        el('td', {}, el('button', { type: 'button', onclick: () => { if (newPat) { a.approval[newPat] = newPol; render(); } } }, 'Add rule'))))),
    el('p', { class: 'dim' }, 'Cases are kept in ', el('span', { class: 'mono' }, d.cases_db), '.'),
    d.editable && el('div', { class: 'row', style: 'margin-top:12px' }, el('button', { class: 'primary' }, 'Save'), el('button', { type: 'button', onclick: () => { st.agentsDraft = null; render(); } }, 'Discard changes')));
}

// ---------------------------------------------------------------------------
// skills
// ---------------------------------------------------------------------------

function tabSkills() {
  const sk = st.skills || { skills: [], dirs: [] };
  const editable = st.doc.editable;
  const box = el('div', {});
  box.append(el('p', { class: 'dim' }, 'A skill is a folder with a SKILL.md: Percona know-how about gathering and reading data. Agents see each enabled skill\'s one-line description and load the rest when a case calls for it. ',
    'Searched in ', sk.dirs.map((x, i) => [i ? ', ' : '', el('span', { class: 'mono' }, x)]), '; installs go to ', el('span', { class: 'mono' }, sk.install_dir), '.'));
  if (editable) box.append(installForm());
  if (!sk.skills.length) box.append(el('p', { class: 'muted' }, 'No skills yet.'));
  else box.append(el('table', {}, el('thead', {}, el('tr', {}, ['On', 'Skill', 'Description', 'Source', ''].map((h) => el('th', {}, h)))),
    el('tbody', {}, sk.skills.map((s) => el('tr', {},
      el('td', {}, el('input', { type: 'checkbox', checked: s.enabled, disabled: !editable || !!s.error,
        onchange: (e) => save('/api/skills/toggle', { name: s.name, enabled: e.target.checked }, (e.target.checked ? 'enabled ' : 'disabled ') + s.name) })),
      el('td', { class: 'mono' }, el('a', { href: '#', onclick: (e) => { e.preventDefault(); showSkill(s.name); } }, s.name)),
      el('td', {}, s.error ? el('span', { class: 'bad' }, s.error) : s.description),
      el('td', { class: 'dim mono' }, s.source ? `${s.source.repo}${s.source.path ? '/' + s.source.path : ''}${s.source.ref ? '@' + s.source.ref : ''}` : 'local'),
      el('td', { class: 'num' }, editable && [
        s.source && el('button', { class: 'link', onclick: () => installSkill(`${s.source.repo}${s.source.path ? '/' + s.source.path : ''}${s.source.ref ? '@' + s.source.ref : ''}`, true) }, 'update'), ' ',
        el('button', { class: 'link', onclick: () => confirm('Delete the skill folder ' + s.dir + '?') && save('/api/skills/remove', { name: s.name }, 'removed ' + s.name) }, 'remove')]))))));
  if (editable) box.append(newSkillForm());
  return box;
}

async function installSkill(spec, replace) {
  st.msg = 'installing ' + spec + '…'; render();
  try {
    const r = await api('/api/skills/install', { spec, replace });
    await loadSettings();
    flash('installed ' + r.installed.map((s) => s.name).join(', ') + ' — review what they say before relying on them');
  } catch (e) { st.msg = null; st.error = e.message; render(); }
}

function installForm() {
  let spec = '', replace = false;
  return el('form', { class: 'card', onsubmit: (e) => { e.preventDefault(); if (spec) installSkill(spec, replace); } },
    el('h4', {}, 'Install from GitHub'),
    el('div', { class: 'row' },
      el('label', { class: 'grow' }, 'owner/repo, owner/repo/path@ref, or a github.com/…/tree/… address', el('input', { placeholder: 'anthropics/skills/skills/pdf', spellcheck: 'false', oninput: (e) => { spec = e.target.value.trim(); } })),
      el('label', { class: 'check' }, el('input', { type: 'checkbox', onchange: (e) => { replace = e.target.checked; } }), 'replace existing'),
      el('button', { class: 'primary' }, 'Install')),
    el('p', { class: 'dim' }, 'Every SKILL.md under the path becomes a skill. A private repository needs GITHUB_TOKEN in the environment of ashx. Skills are text agents read as guidance: ASH runs none of their scripts.'));
}

function newSkillForm() {
  const f = { name: '', description: '', body: '' };
  const err = el('div', {});
  return el('details', { class: 'card' }, el('summary', {}, el('strong', {}, 'Write a new skill')),
    el('form', { onsubmit: async (e) => {
      e.preventDefault();
      try { await api('/api/skills/create', f); await loadSettings(); flash('created ' + f.name); } catch (x) { err.replaceChildren(el('div', { class: 'note err' }, x.message)); }
    } },
    el('div', { class: 'inputs' },
      el('label', {}, 'Name', el('input', { placeholder: 'galera-sst-triage', spellcheck: 'false', required: true, oninput: (e) => { f.name = e.target.value.trim(); } })),
      el('label', { class: 'grow' }, 'When it applies (one line — this is what agents see)', el('input', { required: true, placeholder: 'Diagnose a PXC node that fails to join through SST', oninput: (e) => { f.description = e.target.value; } }))),
    el('label', { style: 'margin-top:8px' }, 'Instructions (Markdown)', el('textarea', { rows: 10, oninput: (e) => { f.body = e.target.value; } })),
    err, el('div', { class: 'row', style: 'margin-top:8px' }, el('button', { class: 'primary' }, 'Create'))));
}

async function showSkill(name) {
  try {
    const r = await api('/api/skills/show?name=' + encodeURIComponent(name));
    dialog('skill ' + name, el('div', {}, el('p', { class: 'dim' }, r.skill.description), el('p', { class: 'mono dim' }, r.skill.dir),
      markdown(r.body), (r.skill.files || []).length && el('div', {}, el('h3', {}, 'Files'), el('ul', {}, r.skill.files.map((f) => el('li', { class: 'mono' }, f))))));
  } catch (e) { dialog('skill ' + name, el('div', { class: 'note err' }, e.message)); }
}
