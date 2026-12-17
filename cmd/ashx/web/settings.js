'use strict';
// Settings: everything ash.json holds, edited in the browser -- the models
// ASH talks to and their keys, the MCP servers it connects to, how its agents
// work, how replies are drafted, and the skills agents may load.
//
// The server writes ash.json (keeping ash.json.bak) and keeps keys apart in
// a secrets file readable only by its owner. Secrets are never sent to the
// page: they are shown masked, and a masked value sent back means "keep it".

const MASK = '••••••';

const st = {
  doc: null, error: null, msg: null,
  skills: null,
  prompt: null,
  tests: {},     // MCP server name -> { loading, doc, error }
  agentsDraft: null, solveDraft: null, dirsDraft: null,
};

async function loadSettings() {
  try {
    const [doc, sk] = await Promise.all([api('/api/settings'), api('/api/skills')]);
    st.doc = doc; st.skills = sk; st.error = null;
    st.agentsDraft = null; st.solveDraft = null; st.dirsDraft = null;
  } catch (e) { st.error = e.message; }
  render();
  refreshAuth().then(() => { if (route().page === 'settings') render(); });
}

function flash(msg) { st.msg = msg; render(); setTimeout(() => { if (st.msg === msg) { st.msg = null; render(); } }, 4000); }

async function save(path, body, okMsg) {
  try { await api(path, body); st.error = null; await loadSettings(); if (okMsg) flash(okMsg); return true; } catch (e) { st.error = e.message; render(); return false; }
}

// modelsReady reports whether any model can be called; the Cases page uses
// it to point a new installation here.
function modelsReady() {
  if (!st.doc || st.doc.error) return null;
  return Object.values(st.doc.providers).some((p) => p.credentials);
}

const SETTINGS_TABS = [['models', 'Models'], ['mcp', 'MCP servers'], ['agents', 'Agents'], ['approvals', 'Approvals'], ['replies', 'Replies'],
  ['skills', 'Skills'], ['notify', 'Notifications'], ['secrets', 'Keys & secrets'], ['general', 'General']];

function viewSettings(r) {
  if (!st.doc && !st.error) loadSettings();
  const tab = r.a || 'models';
  const root = el('div', { class: 'settings' });
  const nav = el('nav', { class: 'settings-nav' }, SETTINGS_TABS.map(([k, l]) =>
    el('a', { href: '#/settings/' + k, class: tab === k ? 'on' : '' }, l)),
  el('a', { href: '#/logs' }, 'Server log ↗'));
  const body = el('div', { class: 'settings-body' });
  root.append(el('div', { class: 'settings-layout' }, nav, body));
  const add = (...n) => body.append(...n.filter(Boolean));
  if (st.error) add(el('div', { class: 'note err' }, st.error, ' ', el('button', { class: 'link', onclick: () => { st.error = null; render(); } }, 'dismiss')));
  if (st.msg) add(el('div', { class: 'note' }, '✓ ', st.msg));
  if (!st.doc) { add(el('p', { class: 'empty' }, 'Loading…')); return root; }
  if (st.doc.error) { add(el('div', { class: 'note err' }, 'ash.json: ', st.doc.error)); return root; }
  if (!st.doc.editable) add(el('div', { class: 'note' }, 'ASH is listening beyond loopback, so settings are read-only here. Edit ', el('span', { class: 'mono' }, st.doc.path), ' on the server.'));
  add(el('p', { class: 'dim' }, 'Settings live in ', el('span', { class: 'mono' }, st.doc.path), ' (the previous version is kept as .bak); keys in ',
    el('span', { class: 'mono' }, st.doc.secrets.path), '. Changes apply to the next run.'));
  const view = { models: tabModels, mcp: tabMCP, agents: tabAgents, approvals: tabApprovals, replies: tabReplies, skills: tabSkills,
    notify: tabNotify, secrets: tabSecrets, general: tabGeneral }[tab] || tabModels;
  add(view());
  return root;
}

// ---------------------------------------------------------------------------
// small form parts
// ---------------------------------------------------------------------------

const SOURCE_LABEL = { env: 'from the environment', stored: 'stored by ASH', '': 'missing' };

function sourceTag(src, none) {
  if (!src && none) return el('span', { class: 'tag' }, none);
  return el('span', { class: 'tag ' + (src ? 'good' : 'bad') }, SOURCE_LABEL[src || '']);
}

// kvEditor edits a string map in place: header names and values, env.
// Values shown as MASK are kept by the server unless replaced.
function kvEditor(obj, keyPh, valPh, secret) {
  const box = el('div', { class: 'kv-edit' });
  const draw = () => {
    fill(box,
      Object.keys(obj).map((k) => el('div', { class: 'row kv-row' },
        el('input', { value: k, class: 'mono', placeholder: keyPh, spellcheck: 'false', onchange: (e) => {
          const nk = e.target.value.trim();
          if (nk && nk !== k) { obj[nk] = obj[k]; delete obj[k]; draw(); }
        } }),
        el('input', { value: obj[k], class: 'mono grow', type: secret && obj[k] !== MASK ? 'password' : 'text', placeholder: valPh, spellcheck: 'false',
          onfocus: (e) => { if (e.target.value === MASK) e.target.select(); },
          oninput: (e) => { obj[k] = e.target.value; } }),
        el('button', { type: 'button', class: 'link', onclick: () => { delete obj[k]; draw(); } }, 'remove'))),
      el('button', { type: 'button', class: 'link', onclick: () => { let n = 'name', i = 1; while (n in obj) n = 'name' + ++i; obj[n] = ''; draw(); } }, '+ add'));
  };
  draw();
  return box;
}

const lines = (arr) => (arr || []).join('\n');
const unlines = (s) => s.split('\n').map((x) => x.trim()).filter(Boolean);
const orUndef = (v) => (v === '' || v == null ? undefined : v);
const numOrUndef = (v) => (v === '' ? undefined : +v);

function field(obj, label, key, attrs = {}) {
  const isNum = attrs.type === 'number';
  return el('label', { class: attrs.wide ? 'grow' : '' }, label, el('input', { value: obj[key] ?? '', spellcheck: 'false', ...attrs, wide: null,
    oninput: (e) => { obj[key] = isNum ? numOrUndef(e.target.value) : orUndef(e.target.value.trim()); } }));
}

function select(obj, label, key, options, blank) {
  return el('label', {}, label, el('select', { onchange: (e) => { obj[key] = orUndef(e.target.value); } },
    blank != null && el('option', { value: '' }, blank),
    options.map((o) => { const [v, l] = Array.isArray(o) ? o : [o, o]; return el('option', { value: v, selected: (obj[key] ?? '') === v }, l); })));
}

function check(obj, label, key) {
  return el('label', { class: 'check' }, el('input', { type: 'checkbox', checked: !!obj[key], onchange: (e) => { obj[key] = e.target.checked || undefined; } }), label);
}

// fill replaces a node's children the way el() adds them: arrays are
// flattened, and null and false are skipped.
function fill(node, ...kids) {
  node.replaceChildren(...kids.flat(Infinity).filter((k) => k != null && k !== false && k !== ''));
}

function errBox() { return el('div', {}); }
function showErr(box, msg) { box.replaceChildren(el('div', { class: 'note err' }, msg)); }

// ---------------------------------------------------------------------------
// models
// ---------------------------------------------------------------------------

function tabModels() {
  const d = st.doc;
  const names = Object.keys(d.providers).sort();
  const box = el('div', {});
  box.append(el('p', { class: 'dim' }, 'The models ASH talks to. The anthropic kind is Claude; the openai kind speaks the Chat Completions API — OpenAI, Azure, OpenRouter, vLLM, llama.cpp, Ollama. ',
    'Which model each agent uses is set under Agents; replies under Replies.'));
  if (!names.length) box.append(el('div', { class: 'note' }, 'No model is set up yet. Add one to start working cases.'));
  else box.append(el('table', {}, el('thead', {}, el('tr', {}, ['Name', 'Kind', 'Model', 'Endpoint', 'Key', 'Health', ''].map((h) => el('th', {}, h)))),
    el('tbody', {}, names.map((n) => {
      const p = d.providers[n];
      const local = p.spec.base_url && !p.spec.api_key_env;
      return el('tr', {},
        el('td', { class: 'mono' }, n, d.default === n ? el('span', { class: 'tag' }, 'default') : ''),
        el('td', {}, p.spec.kind), el('td', { class: 'mono' }, p.spec.model),
        el('td', { class: 'mono dim' }, p.spec.base_url || '—'),
        el('td', {}, local && !p.key_source ? el('span', { class: 'dim' }, 'none needed') : [sourceTag(p.key_source), ' ', el('span', { class: 'mono dim' }, p.key_env)]),
        el('td', {}, healthCell(n), (p.spec.fallback || []).length ? el('div', { class: 'dim small' }, 'falls back to ', p.spec.fallback.join(' → ')) : ''),
        el('td', { class: 'num' }, d.editable && [
          el('button', { class: 'link', onclick: () => providerDialog(n, p) }, 'edit'), ' ',
          d.default !== n && el('button', { class: 'link', onclick: () => save('/api/settings/general', { default: n }, n + ' is the default') }, 'make default'), ' ',
          el('button', { class: 'link', onclick: () => confirm('Remove model ' + n + '?') && save('/api/settings/provider', { name: n, delete: true }, 'removed ' + n) }, 'remove')]));
    }))));
  if (d.editable) box.append(el('div', { class: 'row', style: 'margin-top:12px' },
    el('button', { class: 'primary', onclick: () => providerDialog('', { spec: { kind: 'anthropic', model: 'claude-opus-5-5', effort: 'high' } }) }, 'Add a model')));
  return box;
}

const MODEL_PRESETS = {
  'Claude (Anthropic)': { kind: 'anthropic', model: 'claude-opus-5-5', effort: 'high', thinking: 'adaptive' },
  'Claude, faster': { kind: 'anthropic', model: 'claude-sonnet-5-5', effort: 'medium' },
  'OpenAI': { kind: 'openai', model: 'gpt-5' },
  'Ollama (local)': { kind: 'openai', model: 'qwen2.5-coder', base_url: 'http://localhost:11434/v1' },
};

function providerDialog(name, info) {
  let n = name;
  const p = JSON.parse(JSON.stringify(info.spec));
  p.headers = p.headers || {};
  const key = { value: '', forget: false };
  const err = errBox();
  const form = el('form', { class: 'dlg-form' });
  const draw = () => fill(form,
    !name && el('div', { class: 'row' }, el('span', { class: 'dim' }, 'Start from:'), Object.entries(MODEL_PRESETS).map(([k, v]) =>
      el('button', { type: 'button', class: 'link', onclick: () => { Object.assign(p, { base_url: undefined, effort: undefined, thinking: undefined }, v); draw(); } }, k))),
    el('label', {}, 'Name — used by -provider and the agent roles', el('input', { value: n, disabled: !!name, required: true, spellcheck: 'false', oninput: (e) => { n = e.target.value.trim(); } })),
    el('div', { class: 'inputs' }, select(p, 'Kind', 'kind', ['anthropic', 'openai']), field(p, 'Model', 'model', { required: true, wide: true })),
    field(p, 'Base URL — blank for the provider\'s own endpoint', 'base_url', { placeholder: p.kind === 'openai' ? 'https://api.openai.com/v1' : 'https://api.anthropic.com' }),
    el('fieldset', {}, el('legend', {}, 'API key'),
      el('p', { class: 'dim' }, 'Read from the environment variable ', el('span', { class: 'mono' }, p.api_key_env || (p.kind === 'anthropic' ? 'ANTHROPIC_API_KEY' : 'OPENAI_API_KEY')),
        ' when ashx runs with it set; otherwise from the key stored here. ', name ? ['Now: ', sourceTag(info.key_source, p.base_url ? 'none needed' : null)] : ''),
      el('input', { type: 'password', autocomplete: 'off', placeholder: info.key_source === 'stored' ? 'stored — type to replace' : 'paste the key to store it', oninput: (e) => { key.value = e.target.value; } }),
      info.key_source === 'stored' && el('label', { class: 'check' }, el('input', { type: 'checkbox', onchange: (e) => { key.forget = e.target.checked; } }), 'forget the stored key'),
      field(p, 'Variable name (optional; give each provider its own to keep their keys apart)', 'api_key_env', { placeholder: p.kind === 'anthropic' ? 'ANTHROPIC_API_KEY' : 'OPENAI_API_KEY' })),
    el('div', { class: 'inputs' },
      field(p, 'Max output tokens', 'max_tokens', { type: 'number', min: 0, placeholder: '16000' }),
      p.kind === 'anthropic' && select(p, 'Effort', 'effort', ['low', 'medium', 'high', 'xhigh', 'max'], '(default)'),
      select(p, 'Thinking', 'thinking', ['adaptive', 'summarized', 'off'], '(default)'),
      p.kind === 'openai' && field(p, 'Temperature', 'temperature', { type: 'number', step: '0.1', min: 0, max: 2 })),
    el('fieldset', {}, el('legend', {}, 'Extra request headers (for a gateway)'), kvEditor(p.headers, 'header', 'value', true)),
    el('fieldset', {}, el('legend', {}, 'Reliability and network'),
      el('div', { class: 'inputs' },
        field(p, 'Retries on a network error, 429 or 5xx (-1: none)', 'retries', { type: 'number', min: -1, max: 10, placeholder: '2' }),
        field(p, 'Proxy (blank: the global one; "direct": none)', 'proxy', { wide: true, placeholder: st.doc.proxy || 'http://proxy.internal:3128' })),
      el('div', {}, el('div', { class: 'dim' }, 'When this model fails before calling any tool, try these in order:'),
        fallbackPicker(p, n))),
    err, el('div', { class: 'row' }, el('button', { class: 'primary' }, 'Save'), el('button', { type: 'button', onclick: () => $('#dialog').close() }, 'Cancel')));
  form.addEventListener('submit', async (e) => {
    e.preventDefault();
    if (p.kind !== 'anthropic') delete p.effort;
    if (p.kind !== 'openai') delete p.temperature;
    try {
      await api('/api/settings/provider', { name: n, provider: p, api_key: key.value, forget_key: key.forget });
      $('#dialog').close(); await loadSettings(); flash('saved ' + n);
    } catch (x) { showErr(err, x.message); }
  });
  draw();
  dialog(name ? 'Model ' + name : 'Add a model', form);
}

// ---------------------------------------------------------------------------
// MCP servers
// ---------------------------------------------------------------------------

const MCP_TEMPLATES = {
  'ServiceNow (OAuth)': { url: 'https://<instance>.service-now.com/sncapps/mcp-server/mcp/<server>', auth: { type: 'oauth', client_id: '', token_auth_method: 'none', redirect_uri: 'http://localhost:8347/callback', auth_url: 'https://<instance>.service-now.com/oauth_auth.do', token_url: 'https://<instance>.service-now.com/oauth_token.do', revocation_url: 'https://<instance>.service-now.com/oauth_revoke.do' } },
  'HTTP, OAuth discovered': { url: 'https://mcp.example.com/mcp', auth: { type: 'oauth', client_id: '' } },
  'HTTP with an API key': { url: 'https://mcp.example.com/mcp', headers: { Authorization: 'Bearer …' } },
  'Local command (stdio)': { command: '/usr/local/bin/some-mcp', args: [], env: {} },
};

function tabMCP() {
  const d = st.doc;
  const auth = {};
  ((state.auth && state.auth.servers) || []).forEach((s) => { auth[s.server] = s; });
  const box = el('div', {});
  box.append(el('p', { class: 'dim' }, 'Agents reach these servers\' tools through the approval gate: the ticket tool runs, restricted to the case\'s tickets; tools whose names read like writes are denied; the rest wait for your approval (Agents → approval rules overrides that).'));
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
        d.editable && el('button', { onclick: () => save('/api/settings/mcp', { name: m.name, server: { ...s, disabled: !s.disabled || undefined } }, (s.disabled ? 'enabled ' : 'disabled ') + m.name) }, s.disabled ? 'Enable' : 'Disable'),
        d.editable && el('button', { onclick: () => confirm('Remove MCP server ' + m.name + '?') && save('/api/settings/mcp', { name: m.name, delete: true }, 'removed ' + m.name) }, 'Remove')),
      t && t.error && el('div', { class: 'note err' }, t.error),
      t && t.doc && (t.doc.ok ? toolSwitches(m, t.doc) : el('div', { class: 'note err' }, t.doc.error))));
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

// mcpDialog edits a server as a form, or as JSON in the shape Claude Desktop
// uses, so a definition from elsewhere can be pasted in.
function mcpDialog(name, spec) {
  let n = name;
  let s = JSON.parse(JSON.stringify(spec || MCP_TEMPLATES['ServiceNow (OAuth)']));
  let asJSON = false;
  const err = errBox();
  const form = el('form', { class: 'dlg-form' });
  const norm = () => {
    for (const k of ['headers', 'headers_env', 'env']) if (s[k] && !Object.keys(s[k]).length) delete s[k];
    for (const k of ['args', 'tools']) if (s[k] && !s[k].length) delete s[k];
    if (s.auth && !s.auth.type) delete s.auth;
  };
  const draw = () => {
    const transport = s.command != null && s.url == null ? 'command' : 'url';
    const a = s.auth || {};
    const body = asJSON ? [
      el('label', {}, 'Definition (url or command; headers, headers_env, env, auth, tools, timeout_seconds, disabled). ' + MASK + ' keeps a secret as it is. A whole Claude Desktop "mcpServers" block works too.',
        el('textarea', { rows: 18, spellcheck: 'false', class: 'mono', value: JSON.stringify(s, null, 2), oninput: (e) => { form.dataset.json = e.target.value; } })),
    ] : [
      el('div', { class: 'row' }, el('span', { class: 'dim' }, 'Transport:'),
        el('label', { class: 'check' }, el('input', { type: 'radio', name: 'tr', checked: transport === 'url', onchange: () => { s.url = s.url || ''; delete s.command; delete s.args; delete s.env; draw(); } }), 'HTTP (streamable)'),
        el('label', { class: 'check' }, el('input', { type: 'radio', name: 'tr', checked: transport === 'command', onchange: () => { s.command = s.command || ''; delete s.url; delete s.headers; delete s.headers_env; delete s.auth; draw(); } }), 'local command (stdio)')),
      transport === 'url' ? [
        el('div', { class: 'inputs' }, field(s, 'URL', 'url', { required: true, wide: true, placeholder: 'https://…/mcp' }),
          select(s, 'Protocol', 'transport', [['sse', 'HTTP + SSE (older servers)']], 'streamable HTTP')),
        check(s, 'skip TLS certificate verification (an internal server with a self-signed certificate)', 'insecure'),
        el('fieldset', {}, el('legend', {}, 'Headers sent with every request (an API key, a gateway token)'), kvEditor(s.headers = s.headers || {}, 'x-sn-apikey', 'value', true)),
        el('fieldset', {}, el('legend', {}, 'Headers read from a variable — set its value under Keys & secrets'), kvEditor(s.headers_env = s.headers_env || {}, 'Authorization', 'VARIABLE_NAME', false)),
        el('fieldset', {}, el('legend', {}, 'Login'),
          el('div', { class: 'row' },
            el('label', { class: 'check' }, el('input', { type: 'radio', name: 'au', checked: !s.auth, onchange: () => { delete s.auth; draw(); } }), 'none'),
            el('label', { class: 'check' }, el('input', { type: 'radio', name: 'au', checked: !!s.auth, onchange: () => { s.auth = { type: 'oauth', client_id: '' }; draw(); } }), 'OAuth (authorisation code + PKCE)')),
          s.auth && [
            el('p', { class: 'dim' }, 'The server\'s administrator registers an OAuth client for ASH. Its redirect URI must match exactly; http://localhost:8347/callback lets this page take the login back itself. Endpoints left blank are discovered from the server.'),
            el('div', { class: 'inputs' }, field(a, 'Client ID', 'client_id', { required: true, wide: true }),
              select(a, 'Client authentication', 'token_auth_method', [['none', 'none (public client, PKCE)'], ['client_secret_basic', 'secret, HTTP Basic'], ['client_secret_post', 'secret, in the form']], '(automatic)')),
            el('div', { class: 'inputs' },
              el('label', { class: 'grow' }, 'Client secret (confidential clients only)', el('input', { type: a.client_secret === MASK ? 'text' : 'password', value: a.client_secret || '', autocomplete: 'off',
                onfocus: (e) => { if (e.target.value === MASK) e.target.select(); }, oninput: (e) => { a.client_secret = orUndef(e.target.value); } })),
              field(a, '…or the variable holding it', 'client_secret_env', { placeholder: 'SN_CLIENT_SECRET' })),
            el('div', { class: 'inputs' }, field(a, 'Redirect URI', 'redirect_uri', { wide: true, placeholder: 'http://localhost:8765/callback' }),
              el('label', {}, 'Scopes (space-separated)', el('input', { value: (a.scopes || []).join(' '), oninput: (e) => { a.scopes = e.target.value.split(/\s+/).filter(Boolean); if (!a.scopes.length) delete a.scopes; } }))),
            field(a, 'Authorisation endpoint', 'auth_url', { placeholder: 'discovered' }),
            field(a, 'Token endpoint', 'token_url', { placeholder: 'discovered' }),
            field(a, 'Revocation endpoint (used at logout)', 'revocation_url', { placeholder: 'discovered' }),
            field(a, 'Resource parameter (RFC 8707; blank sends the URL, - sends none)', 'resource')]),
      ] : [
        field(s, 'Command', 'command', { required: true, placeholder: '/usr/local/bin/percona-tickets-mcp' }),
        el('label', {}, 'Arguments, one per line', el('textarea', { rows: 3, spellcheck: 'false', value: lines(s.args), oninput: (e) => { s.args = unlines(e.target.value); } })),
        el('fieldset', {}, el('legend', {}, 'Environment'), kvEditor(s.env = s.env || {}, 'NAME', 'value', true)),
      ],
      el('label', {}, 'Only these tools, one per line (blank: all the server offers)', el('textarea', { rows: 3, spellcheck: 'false', value: lines(s.tools), oninput: (e) => { s.tools = unlines(e.target.value); } })),
      el('div', { class: 'inputs' }, field(s, 'Seconds a tool call may take', 'timeout_seconds', { type: 'number', min: 0, placeholder: '120' }),
        check(s, 'disabled (kept, not connected)', 'disabled')),
    ];
    fill(form,
      el('label', {}, 'Name — its tools are called <name>__<tool>', el('input', { value: n, disabled: !!name, required: true, spellcheck: 'false', oninput: (e) => { n = e.target.value.trim(); } })),
      el('div', { class: 'row' },
        !name && !asJSON && [el('span', { class: 'dim' }, 'Start from:'), Object.keys(MCP_TEMPLATES).map((k) =>
          el('button', { type: 'button', class: 'link', onclick: () => { s = JSON.parse(JSON.stringify(MCP_TEMPLATES[k])); draw(); } }, k))],
        el('button', { type: 'button', class: 'link', style: 'margin-left:auto', onclick: () => {
          if (asJSON) {
            try { if (form.dataset.json) s = fromPasted(JSON.parse(form.dataset.json)); } catch (x) { showErr(err, 'Not valid JSON: ' + x.message); return; }
          } else norm();
          delete form.dataset.json; asJSON = !asJSON; err.replaceChildren(); draw();
        } }, asJSON ? 'Edit as a form' : 'Edit as JSON')),
      body, err,
      el('div', { class: 'row' }, el('button', { class: 'primary' }, 'Save'), el('button', { type: 'button', onclick: () => $('#dialog').close() }, 'Cancel')));
  };
  // A pasted Claude Desktop block carries the name around the definition.
  const fromPasted = (v) => {
    if (v && v.mcpServers) { const k = Object.keys(v.mcpServers)[0]; if (!n) n = k; return v.mcpServers[k]; }
    return v;
  };
  form.addEventListener('submit', async (e) => {
    e.preventDefault();
    if (asJSON && form.dataset.json) {
      try { s = fromPasted(JSON.parse(form.dataset.json)); } catch (x) { showErr(err, 'Not valid JSON: ' + x.message); return; }
    }
    norm();
    try { await api('/api/settings/mcp', { name: n, server: s }); $('#dialog').close(); await loadSettings(); flash('saved ' + n); } catch (x) { showErr(err, x.message); }
  });
  draw();
  dialog(name ? 'MCP server ' + name : 'Add an MCP server', form);
}

function ticketForm() {
  const d = st.doc;
  const t = JSON.parse(JSON.stringify(d.ticket || {}));
  let argsText = t.args ? JSON.stringify(t.args, null, 2) : '';
  const known = Object.entries(st.tests).flatMap(([, v]) => (v.doc && v.doc.tools ? v.doc.tools.map((x) => x.name.replace('__', '.')) : []));
  const err = errBox();
  return el('form', { class: 'card', onsubmit: (e) => {
    e.preventDefault();
    try { t.args = argsText.trim() ? JSON.parse(argsText) : undefined; } catch (x) { showErr(err, 'Fixed arguments: not valid JSON: ' + x.message); return; }
    save('/api/settings/general', { ticket: t }, 'saved the ticket tool');
  } },
  el('p', { class: 'dim' }, 'The MCP tool that fetches a ticket by number. Cases read the customer\'s words through it, and agents may use it to read the precedents — only those.'),
  el('div', { class: 'inputs' },
    el('label', { class: 'grow' }, 'Tool (server.tool)', el('input', { value: t.tool || '', list: 'known-tools', placeholder: 'tickets.get_ticket', spellcheck: 'false', oninput: (e) => { t.tool = orUndef(e.target.value.trim()); } }),
      el('datalist', { id: 'known-tools' }, known.map((k) => el('option', { value: k })))),
    field(t, 'Argument taking the ticket number', 'arg', { placeholder: 'ticket_id' })),
  el('label', {}, 'Fixed arguments sent with every fetch (JSON object, optional)', el('textarea', { rows: 2, spellcheck: 'false', value: argsText, placeholder: '{"include_comments": true}', oninput: (e) => { argsText = e.target.value; } })),
  !known.length && el('p', { class: 'dim' }, 'Test a server above to pick its tools from a list.'),
  err, d.editable && el('div', { class: 'row', style: 'margin-top:8px' }, el('button', { class: 'primary' }, 'Save')));
}

// ---------------------------------------------------------------------------
// agents
// ---------------------------------------------------------------------------

function providerOptions() {
  return Object.keys(st.doc.providers).sort();
}

function agentsDraft() {
  const d = st.doc;
  if (!st.agentsDraft) {
    st.agentsDraft = JSON.parse(JSON.stringify(d.agents || {}));
    const a = st.agentsDraft;
    a.approval = a.approval || {}; a.rules = a.rules || []; a.prompts = a.prompts || {};
    a.instructions = a.instructions || {}; a.tools = a.tools || {};
  }
  return st.agentsDraft;
}

function saveAgents(msg) {
  const a = JSON.parse(JSON.stringify(st.agentsDraft));
  for (const k of ['prompts', 'instructions']) {
    for (const r of Object.keys(a[k])) if (!String(a[k][r]).trim()) delete a[k][r];
  }
  for (const r of Object.keys(a.tools)) if (!(a.tools[r].disabled || []).length) delete a.tools[r];
  return save('/api/settings/general', { agents: a }, msg);
}

const ROLE_LABEL = { planner: 'Planner', worker: 'Workers', reporter: 'Reporter', chat: 'Chat assistant' };
const ROLE_DOC = {
  planner: 'Forms hypotheses from the brief and assigns checks; wakes whenever the case changes.',
  worker: 'Carries out one check with ASH\'s tools and records facts and findings.',
  reporter: 'Drafts the customer reply. Its instructions are added to the reply instructions (Replies).',
  chat: 'Answers the engineer in a case\'s chat and turns their direction into hints.',
};

function tabAgents() {
  const d = st.doc;
  const a = agentsDraft();
  const fallback = `(${d.solve.provider || d.default || 'the default model'})`;
  const editable = d.editable;
  st.agentRole = st.agentRole || 'planner';
  const role = st.agentRole;
  const box = el('form', { onsubmit: (e) => { e.preventDefault(); saveAgents('saved the agent settings'); } });

  box.append(el('h3', { style: 'margin-top:0' }, 'Agents'),
    el('div', { class: 'role-cards' }, config_roles().map((r) => el('a', { href: '#', class: 'card role-card' + (r === role ? ' on' : ''),
      onclick: (e) => { e.preventDefault(); st.agentRole = r; render(); } },
    el('h4', {}, ROLE_LABEL[r], (a.prompts[r] || '').trim() ? el('span', { class: 'tag' }, 'custom prompt') : el('span', { class: 'tag' }, 'built-in')),
    el('div', { class: 'dim small' }, ROLE_DOC[r]),
    el('div', { class: 'small' }, 'model: ', el('span', { class: 'mono' }, a[r] || fallback))))));

  // the selected role
  const rb = el('div', { class: 'card' }, el('h4', {}, ROLE_LABEL[role]));
  rb.append(el('div', { class: 'inputs' }, select(a, 'Model', role, providerOptions(), fallback),
    role === 'planner' && field(a, 'Tool steps per wake', 'planner_steps', { type: 'number', min: 1, placeholder: '14' }),
    role === 'worker' && field(a, 'Workers at once', 'workers', { type: 'number', min: 1, max: 16, placeholder: '3' }),
    role === 'worker' && field(a, 'Tool steps per check', 'worker_steps', { type: 'number', min: 1, placeholder: '20' })));
  const builtin = d.prompts[role] || '';
  const current = (a.prompts[role] || '').trim() ? a.prompts[role] : builtin;
  rb.append(el('label', { style: 'margin-top:10px' }, (a.prompts[role] || '').trim() ? 'Instructions (custom)' : 'Instructions (built-in — edit to replace them)',
    el('textarea', { rows: 16, spellcheck: 'false', value: current, oninput: (e) => { a.prompts[role] = e.target.value === builtin ? '' : e.target.value; } })),
  el('div', { class: 'row', style: 'margin-top:4px' },
    (a.prompts[role] || '').trim() && el('button', { type: 'button', class: 'link', onclick: () => { a.prompts[role] = ''; render(); } }, 'go back to the built-in instructions'),
    el('span', { class: 'dim small' }, 'The output language, standing instructions and the skills list are added after these.')));
  rb.append(el('label', { style: 'margin-top:10px' }, 'Standing instructions for this role only',
    el('textarea', { rows: 3, value: a.instructions[role] || '', placeholder: role === 'planner' ? 'At most four hypotheses; always check the redo log sizing first.' : '',
      oninput: (e) => { a.instructions[role] = e.target.value; } })));
  rb.append(el('h4', { style: 'margin-top:14px' }, 'Tools this role may use'), toolAccess(a, role));
  box.append(rb);

  box.append(el('h3', {}, 'For every agent'),
    el('label', {}, 'Standing instructions (constraints) added to every role',
      el('textarea', { rows: 3, value: a.instructions.all || '', placeholder: 'Never recommend restarting a production server without a maintenance window.',
        oninput: (e) => { a.instructions.all = e.target.value; } })),
    el('div', { class: 'inputs', style: 'margin-top:8px' },
      field(a, 'Checks per case', 'max_intents', { type: 'number', min: 1, placeholder: '24' }),
      field(a, 'Hypotheses seeded from matched shapes', 'seed_hypotheses', { type: 'number', min: -1, max: 20, placeholder: '6' }),
      field(a, 'Case database (SQLite file)', 'cases_db', { wide: true, placeholder: 'ash-cases.db' })),
    el('div', { style: 'margin-top:8px' }, check(a, 'Require a precedent ticket before investigating (stage #4 decline stops the agents)', 'require_precedent')),
    el('p', { class: 'dim small' }, 'Off: a case is worked from its own data. The strongest shapes ASH matched become hypotheses, workers check each against the raw series, and the draft says “no cause established” when none is confirmed. -1 seeds none and leaves hypotheses to the planner.'),
    el('p', { class: 'dim' }, 'Case database in use: ', el('span', { class: 'mono' }, d.cases_db), '; a new path applies when ashx serve is restarted.'));
  if (editable) box.append(el('div', { class: 'row sticky-save' }, el('button', { class: 'primary' }, 'Save'),
    el('button', { type: 'button', onclick: () => { st.agentsDraft = null; render(); } }, 'Discard changes')));
  return box;
}

function config_roles() { return st.doc.roles || ['planner', 'worker', 'reporter', 'chat']; }

// toolAccess is the switches for one role: each of ASH's tools, skills, and
// each MCP server. What is off becomes a glob in agents.tools.<role>.disabled.
function toolAccess(a, role) {
  const d = st.doc;
  a.tools[role] = a.tools[role] || { disabled: [] };
  const off = a.tools[role].disabled = a.tools[role].disabled || [];
  const toggle = (pat, on) => {
    const i = off.indexOf(pat);
    if (on && i >= 0) off.splice(i, 1);
    if (!on && i < 0) off.push(pat);
  };
  const sw = (pat, label, doc) => el('label', { class: 'check tool-switch', title: doc || '' },
    el('input', { type: 'checkbox', checked: !off.includes(pat), onchange: (e) => toggle(pat, e.target.checked) }), el('span', { class: 'mono' }, label));
  return el('div', { class: 'tool-access' },
    el('div', {}, el('div', { class: 'dim small' }, 'ASH analysis tools'), (d.ash_tools || []).map((t) => sw(t.name, t.name.replace('ash__', ''), t.description))),
    el('div', {}, el('div', { class: 'dim small' }, 'Skills'), sw('skill__*', 'load skills')),
    el('div', {}, el('div', { class: 'dim small' }, 'MCP servers (calls still pass the approval gate)'),
      d.mcp.length ? d.mcp.map((m) => sw(m.name + '__*', m.name)) : el('span', { class: 'muted small' }, 'none configured')),
    el('div', { class: 'dim small' }, 'The case tools (recording facts, hypotheses, hints) are always available: they are how each role does its job.'));
}

// ---------------------------------------------------------------------------
// approvals: the gate's rules
// ---------------------------------------------------------------------------

function tabApprovals() {
  const d = st.doc;
  const a = agentsDraft();
  const rules = a.rules;
  const move = (i, by) => { const j = i + by; if (j < 0 || j >= rules.length) return; [rules[i], rules[j]] = [rules[j], rules[i]]; render(); };
  const box = el('form', { onsubmit: (e) => { e.preventDefault(); saveAgents('saved the approval rules'); } });
  box.append(el('p', { class: 'dim' }, 'Every MCP tool call an agent makes is judged here. Rules are checked top to bottom; the first enabled one that matches decides. ',
    'Without a match: the ticket tool is allowed (restricted to the case\'s tickets), names that read like writes (create, update, comment, work_note, close, assign…) are denied, and everything else asks you in the case view. ASH drafts — it does not post.'));
  box.append(el('table', { class: 'rules-table' }, el('thead', {}, el('tr', {}, ['', 'On', 'Name', 'Match', 'Pattern', 'Action', 'When denied, tell the model', 'If nobody answers', ''].map((h) => el('th', {}, h)))),
    el('tbody', {}, rules.map((r, i) => el('tr', { class: r.disabled ? 'off' : '' },
      el('td', { class: 'nowrap' }, el('button', { type: 'button', class: 'link', disabled: i === 0, onclick: () => move(i, -1) }, '↑'), ' ',
        el('button', { type: 'button', class: 'link', disabled: i === rules.length - 1, onclick: () => move(i, 1) }, '↓')),
      el('td', {}, el('input', { type: 'checkbox', checked: !r.disabled, onchange: (e) => { r.disabled = !e.target.checked || undefined; } })),
      el('td', {}, el('input', { value: r.name || '', placeholder: 'rule name', oninput: (e) => { r.name = orUndef(e.target.value); } })),
      el('td', {}, el('select', { onchange: (e) => { const [t, m] = e.target.value.split(':'); r.target = t === 'tool' ? undefined : t; r.match = m; } },
        [['tool:glob', 'tool name, glob'], ['tool:regex', 'tool name, regex'], ['input:contains', 'arguments contain'], ['input:regex', 'arguments, regex']].map(([v, l]) =>
          el('option', { value: v, selected: v === `${r.target || 'tool'}:${r.match || (r.target === 'input' ? 'contains' : 'glob')}` }, l)))),
      el('td', {}, el('input', { class: 'mono', value: r.pattern || '', required: true, placeholder: 'tickets__*', spellcheck: 'false', oninput: (e) => { r.pattern = e.target.value; } })),
      el('td', {}, el('select', { onchange: (e) => { r.action = e.target.value; render(); } }, ['allow', 'ask', 'deny'].map((p) => el('option', { value: p, selected: p === r.action }, p)))),
      el('td', {}, r.action === 'deny' ? el('input', { value: r.message || '', placeholder: 'e.g. production systems are off limits', oninput: (e) => { r.message = orUndef(e.target.value); } }) : ''),
      el('td', { class: 'nowrap' }, r.action === 'ask' ? [
        el('input', { type: 'number', min: 10, class: 'narrow', value: r.timeout_seconds ?? '', placeholder: 's', title: 'seconds to wait', oninput: (e) => { r.timeout_seconds = numOrUndef(e.target.value); } }), ' ',
        el('select', { onchange: (e) => { r.timeout_action = orUndef(e.target.value); } }, el('option', { value: '' }, 'default'),
          ['deny', 'allow'].map((x) => el('option', { value: x, selected: r.timeout_action === x }, x)))] : ''),
      el('td', {}, el('button', { type: 'button', class: 'link', onclick: () => { rules.splice(i, 1); render(); } }, 'remove')))))));
  box.append(el('div', { class: 'row', style: 'margin-top:8px' },
    el('button', { type: 'button', onclick: () => { rules.push({ pattern: '', action: 'ask' }); render(); } }, 'Add a rule'),
    el('span', { class: 'dim small' }, 'Examples: tickets__search_* allow · arguments contain "prod" deny · kb__* ask')));

  box.append(el('h3', {}, 'Waiting for an answer'),
    el('div', { class: 'inputs' },
      field(a, 'Seconds a call waits for approval', 'approval_timeout_seconds', { type: 'number', min: 10, placeholder: '900' }),
      select(a, 'Then', 'approval_timeout_action', [['allow', 'allow the call']], 'deny the call')));

  const simple = Object.entries(a.approval).sort(([x], [y]) => x.localeCompare(y));
  if (simple.length) {
    box.append(el('h3', {}, 'Simple rules (checked after the rules above)'),
      el('table', { class: 'inner rules' }, el('tbody', {}, simple.map(([pat, pol]) => el('tr', {}, el('td', { class: 'mono' }, pat),
        el('td', {}, el('select', { onchange: (e) => { a.approval[pat] = e.target.value; } }, ['allow', 'ask', 'deny'].map((p) => el('option', { value: p, selected: p === pol }, p)))),
        el('td', {}, el('button', { type: 'button', class: 'link', onclick: () => { delete a.approval[pat]; render(); } }, 'remove')))))));
  }
  box.append(el('p', { class: 'dim' }, 'To see how each tool of a server would be judged, use Test on the MCP servers page.'));
  if (d.editable) box.append(el('div', { class: 'row sticky-save' }, el('button', { class: 'primary' }, 'Save'),
    el('button', { type: 'button', onclick: () => { st.agentsDraft = null; render(); } }, 'Discard changes')));
  return box;
}

// ---------------------------------------------------------------------------
// replies: solve's defaults and the reply instructions
// ---------------------------------------------------------------------------

async function loadPrompt() {
  try { st.prompt = await api('/api/settings/prompt'); } catch (e) { st.prompt = { error: e.message, text: '' }; }
  render();
}

function tabReplies() {
  const d = st.doc;
  if (!st.solveDraft) st.solveDraft = { ...d.solve };
  const s = st.solveDraft;
  if (!st.prompt) loadPrompt();
  const box = el('div', {});
  box.append(el('form', { onsubmit: (e) => { e.preventDefault(); save('/api/settings/general', { solve: s }, 'saved the reply settings'); } },
    el('p', { class: 'dim' }, 'How replies are drafted — by a case\'s reporter, by ashx solve, and on the Analyse page.'),
    el('div', { class: 'inputs' },
      select(s, 'Model', 'provider', providerOptions(), `(${d.default || 'the default model'})`),
      select(s, 'Length', 'brevity', [['normal', 'normal'], ['brief', 'brief (about 250 words)'], ['terse', 'terse (about 120 words)']], '(normal)'),
      field(s, 'Tool steps per reply (solve)', 'max_steps', { type: 'number', min: 1, placeholder: '24' })),
    el('div', { style: 'margin-top:8px' },
      check(s, 'Let solve call MCP tools (the ticket tool, restricted to the ticket and its precedents)', 'allow_tools'),
      check(s, 'Ask the model even when stage #4 declines — not recommended: declining is how ASH avoids guessing', 'ask_without_precedents')),
    d.editable && el('div', { class: 'row', style: 'margin-top:12px' }, el('button', { class: 'primary' }, 'Save'))));

  box.append(el('h3', {}, 'Reply instructions'));
  const p = st.prompt;
  if (!p) { box.append(el('p', { class: 'muted' }, 'Loading…')); return box; }
  let text = p.text;
  box.append(el('p', { class: 'dim' }, p.custom ? ['Custom instructions from ', el('span', { class: 'mono' }, p.file), '.'] : 'The built-in instructions. Saving a change writes them to a file beside ash.json and uses that from then on.'),
    p.error && el('div', { class: 'note err' }, p.error),
    el('form', { onsubmit: async (e) => { e.preventDefault(); if (await save('/api/settings/prompt', { text }, 'saved the reply instructions')) loadPrompt(); } },
      el('textarea', { rows: 22, spellcheck: 'false', value: text, oninput: (e) => { text = e.target.value; } }),
      d.editable && el('div', { class: 'row', style: 'margin-top:8px' }, el('button', { class: 'primary' }, 'Save instructions'),
        p.custom && el('button', { type: 'button', onclick: async () => { if (confirm('Go back to the built-in instructions? The file is kept.') && await save('/api/settings/prompt', { reset: true }, 'using the built-in instructions')) loadPrompt(); } }, 'Use the built-in ones'))));
  return box;
}

// ---------------------------------------------------------------------------
// skills
// ---------------------------------------------------------------------------

function tabSkills() {
  const sk = st.skills || { skills: [], dirs: [] };
  const editable = st.doc.editable;
  const box = el('div', {});
  box.append(el('p', { class: 'dim' }, 'A skill is a folder with a SKILL.md: Percona know-how about gathering and reading data. Agents see each enabled skill\'s one-line description and load the rest when a case calls for it. Installs go to ',
    el('span', { class: 'mono' }, sk.install_dir), '.'));
  if (editable) box.append(installForm());
  if (!sk.skills.length) box.append(el('p', { class: 'muted' }, 'No skills yet.'));
  const usage = sk.usage || {};
  if (sk.skills.length) box.append(el('table', {}, el('thead', {}, el('tr', {}, ['On', 'Skill', 'Description', 'Used', 'Source', ''].map((h) => el('th', {}, h)))),
    el('tbody', {}, sk.skills.map((s) => el('tr', {},
      el('td', {}, el('input', { type: 'checkbox', checked: s.enabled, disabled: !editable || !!s.error,
        onchange: (e) => save('/api/skills/toggle', { name: s.name, enabled: e.target.checked }, (e.target.checked ? 'enabled ' : 'disabled ') + s.name) })),
      el('td', { class: 'mono' }, el('a', { href: '#', onclick: (e) => { e.preventDefault(); showSkill(s.name); } }, s.name)),
      el('td', {}, s.error ? el('span', { class: 'bad' }, s.error) : s.description),
      el('td', { class: 'num dim', title: usage[s.name] ? 'last ' + new Date(usage[s.name].last).toLocaleString() : '' },
        usage[s.name] ? `${usage[s.name].loads}× in ${usage[s.name].cases} case${usage[s.name].cases > 1 ? 's' : ''}` : '—'),
      el('td', { class: 'dim mono' }, s.source ? `${s.source.repo}${s.source.path ? '/' + s.source.path : ''}${s.source.ref ? '@' + s.source.ref : ''}` : 'local'),
      el('td', { class: 'num' }, editable && [
        el('button', { class: 'link', onclick: () => skillEditor(s.name) }, 'edit'), ' ',
        s.source && el('button', { class: 'link', onclick: () => installSkill(`${s.source.repo}${s.source.path ? '/' + s.source.path : ''}${s.source.ref ? '@' + s.source.ref : ''}`, true) }, 'update'), ' ',
        el('button', { class: 'link', onclick: () => confirm('Delete the skill folder ' + s.dir + '?') && save('/api/skills/remove', { name: s.name }, 'removed ' + s.name) }, 'remove')]))))));
  if (editable) box.append(newSkillForm());
  if (st.dirsDraft == null) st.dirsDraft = lines((st.doc.skills && st.doc.skills.dirs) || []);
  box.append(el('form', { class: 'card', onsubmit: (e) => { e.preventDefault(); save('/api/settings/general', { skills: { dirs: unlines(st.dirsDraft) } }, 'saved the skill folders'); } },
    el('h4', {}, 'Skill folders'),
    el('label', {}, 'Searched in order, one per line; the first takes installs. Blank: ./skills, then ~/.config/ash/skills.',
      el('textarea', { rows: 3, spellcheck: 'false', value: st.dirsDraft, placeholder: lines(sk.dirs), oninput: (e) => { st.dirsDraft = e.target.value; } })),
    editable && el('div', { class: 'row', style: 'margin-top:8px' }, el('button', {}, 'Save'))));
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
    el('p', { class: 'dim' }, 'Every SKILL.md under the path becomes a skill. A private repository needs a GITHUB_TOKEN — set it under Keys & secrets. Skills are text agents read as guidance: ASH runs none of their scripts.'));
}

function newSkillForm() {
  const f = { name: '', description: '', body: '' };
  const err = errBox();
  return el('details', { class: 'card' }, el('summary', {}, el('strong', {}, 'Write a new skill')),
    el('form', { onsubmit: async (e) => {
      e.preventDefault();
      try { await api('/api/skills/create', f); await loadSettings(); flash('created ' + f.name); } catch (x) { showErr(err, x.message); }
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

// ---------------------------------------------------------------------------
// keys and secrets
// ---------------------------------------------------------------------------

function setSecretDialog(name, use) {
  let n = name || '', v = '';
  const err = errBox();
  dialog(name ? 'Set ' + name : 'Store a secret', el('form', { class: 'dlg-form', onsubmit: async (e) => {
    e.preventDefault();
    if (!v) { showErr(err, 'Paste the value.'); return; }
    try { await api('/api/settings/secret', { name: n, value: v }); $('#dialog').close(); await loadSettings(); flash('stored ' + n); } catch (x) { showErr(err, x.message); }
  } },
  use && el('p', { class: 'dim' }, 'Used as the ', use, '.'),
  el('label', {}, 'Variable name', el('input', { value: n, disabled: !!name, required: true, spellcheck: 'false', placeholder: 'GITHUB_TOKEN', oninput: (e) => { n = e.target.value.trim(); } })),
  el('label', {}, 'Value', el('input', { type: 'password', autocomplete: 'off', required: true, oninput: (e) => { v = e.target.value; } })),
  el('p', { class: 'dim' }, 'Stored in ', el('span', { class: 'mono' }, st.doc.secrets.path), ' (readable only by you), never in ash.json. A variable of the same name set in the environment of ashx takes precedence.'),
  err, el('div', { class: 'row' }, el('button', { class: 'primary' }, 'Store'))));
}

function tabSecrets() {
  const d = st.doc, sec = d.secrets;
  const box = el('div', {});
  box.append(el('p', { class: 'dim' }, 'ash.json names secrets by environment variable — model keys, MCP headers, OAuth client secrets — so it can be shared without them. ',
    'Each is read from the environment of ashx, or from the value stored here.'));
  box.append(el('h3', {}, 'What the configuration needs'));
  if (!sec.refs.length) box.append(el('p', { class: 'muted' }, 'Nothing configured reads a secret yet.'));
  else box.append(el('table', {}, el('thead', {}, el('tr', {}, ['Variable', 'Used as', 'Value', ''].map((h) => el('th', {}, h)))),
    el('tbody', {}, sec.refs.map((r) => el('tr', {},
      el('td', { class: 'mono' }, r.name), el('td', {}, r.use), el('td', {}, sourceTag(r.source)),
      el('td', { class: 'num' }, d.editable && r.source !== 'env' && el('button', { class: 'link', onclick: () => setSecretDialog(r.name, r.use) }, r.source ? 'replace' : 'set')))))));
  box.append(el('h3', {}, 'Stored by ASH'));
  if (!sec.stored.length) box.append(el('p', { class: 'muted' }, 'None.'));
  else box.append(el('table', { class: 'inner' }, el('tbody', {}, sec.stored.map((name) => el('tr', {},
    el('td', { class: 'mono' }, name), el('td', { class: 'dim' }, MASK),
    el('td', { class: 'num' }, d.editable && [el('button', { class: 'link', onclick: () => setSecretDialog(name) }, 'replace'), ' ',
      el('button', { class: 'link', onclick: () => confirm('Forget ' + name + '?') && save('/api/settings/secret', { name, value: '' }, 'forgot ' + name) }, 'forget')]))))));
  if (d.editable) box.append(el('div', { class: 'row', style: 'margin-top:12px' },
    el('button', { onclick: () => setSecretDialog('') }, 'Store another secret'),
    el('span', { class: 'dim' }, 'e.g. GITHUB_TOKEN for installing skills from a private repository')));
  return box;
}

// ---------------------------------------------------------------------------
// model health and fallbacks
// ---------------------------------------------------------------------------

st.health = {};

function healthCell(name) {
  const h = st.health[name];
  const test = el('button', { class: 'link', onclick: () => testModel(name) }, h && h.loading ? 'testing…' : 'test');
  if (!h || h.loading) return [el('span', { class: 'dim' }, h ? '' : 'not tested '), test];
  return [h.ok ? el('span', { class: 'tag good', title: h.text }, `ok · ${(h.ms / 1000).toFixed(1)} s`) : el('span', { class: 'tag bad', title: h.error }, 'failing'), ' ', test,
    !h.ok && el('div', { class: 'small bad' }, h.error.length > 160 ? h.error.slice(0, 160) + '…' : h.error)];
}

async function testModel(name) {
  st.health[name] = { loading: true }; render();
  try { st.health[name] = await api('/api/settings/provider/test', { name }); } catch (e) { st.health[name] = { ok: false, error: e.message }; }
  render();
}

function fallbackPicker(p, self) {
  p.fallback = p.fallback || [];
  const box = el('div', { class: 'fallback' });
  const draw = () => {
    const others = providerOptions().filter((x) => x !== self && !p.fallback.includes(x));
    fill(box,
      p.fallback.map((f, i) => el('div', { class: 'row kv-row' }, el('span', { class: 'mono' }, `${i + 1}. ${f}`),
        el('button', { type: 'button', class: 'link', onclick: () => { p.fallback.splice(i, 1); draw(); } }, 'remove'))),
      others.length ? el('select', { onchange: (e) => { if (e.target.value) { p.fallback.push(e.target.value); draw(); } } },
        el('option', { value: '' }, '+ add a fallback model'), others.map((o) => el('option', { value: o }, o))) : el('span', { class: 'muted small' }, p.fallback.length ? '' : 'no other models'));
  };
  draw();
  return box;
}

// toolSwitches lists a tested server's tools: each can be switched off for
// every agent (the server's tools allowlist), with the gate's verdict on it.
function toolSwitches(m, doc) {
  const s = JSON.parse(JSON.stringify(m.spec));
  const on = new Set(doc.tools.filter((x) => x.enabled).map((x) => x.tool));
  const saveTools = () => {
    s.tools = on.size === doc.tools.length ? undefined : [...on].sort();
    save('/api/settings/mcp', { name: m.name, server: s }, `saved the tools of ${m.name}`).then(() => testMCP(m.name));
  };
  return el('div', {},
    el('p', { class: 'dim small' }, `${on.size} of ${doc.tools.length} tools offered to agents · connected in ${doc.ms} ms`),
    el('table', { class: 'inner tools' }, el('tbody', {}, doc.tools.map((x) => el('tr', { class: x.enabled ? '' : 'off' },
      el('td', {}, el('input', { type: 'checkbox', checked: x.enabled, disabled: !st.doc.editable, onchange: (e) => { if (e.target.checked) on.add(x.tool); else on.delete(x.tool); saveTools(); } })),
      el('td', { class: 'mono' }, x.name),
      el('td', {}, el('span', { class: 'policy p-' + x.policy, title: x.why }, x.policy), x.by_input ? el('span', { class: 'dim small', title: 'some rules look at the call\'s arguments' }, ' *') : ''),
      el('td', { class: 'dim' }, x.description))))));
}

// ---------------------------------------------------------------------------
// skill editor: SKILL.md and its files
// ---------------------------------------------------------------------------

async function skillEditor(name) {
  const s = (st.skills.skills || []).find((x) => x.name === name);
  if (!s) return;
  const files = ['SKILL.md', ...(s.files || [])];
  let cur = 'SKILL.md', content = '', dirty = false;
  const msg = el('div', {});
  const area = el('textarea', { rows: 24, spellcheck: 'false', class: 'mono', oninput: () => { dirty = true; } });
  const list = el('div', { class: 'file-list' });
  const editable = st.doc.editable;
  const load = async (f) => {
    if (dirty && !confirm('Discard unsaved changes to ' + cur + '?')) return;
    try { content = (await api(`/api/skills/file?name=${encodeURIComponent(name)}&path=${encodeURIComponent(f)}`)).content; } catch (e) { showErr(msg, e.message); return; }
    cur = f; area.value = content; dirty = false; msg.replaceChildren(); drawList();
  };
  const drawList = () => fill(list, files.map((f) => el('a', { href: '#', class: f === cur ? 'on' : '', onclick: (e) => { e.preventDefault(); load(f); } }, f)),
    editable && el('button', { type: 'button', class: 'link', onclick: () => {
      const f = prompt('New file, relative to the skill folder (e.g. reference/queries.sql):');
      if (!f) return;
      if (!files.includes(f)) files.push(f);
      cur = f; area.value = ''; dirty = true; drawList();
    } }, '+ new file'));
  const write = async (del) => {
    try {
      const r = await api('/api/skills/file', { name, path: cur, content: area.value, delete: del });
      dirty = false;
      if (del) { files.splice(files.indexOf(cur), 1); await load('SKILL.md'); }
      msg.replaceChildren(el('div', { class: 'note' }, '✓ ', del ? 'deleted' : 'saved ' + cur,
        r.skill && r.skill.error ? el('span', { class: 'bad' }, ' — but the skill now has an error: ' + r.skill.error) : ''));
      const sk = await api('/api/skills'); st.skills = sk;
    } catch (e) { showErr(msg, e.message); }
  };
  dialog('skill ' + name, el('div', { class: 'skill-editor' },
    el('p', { class: 'dim' }, s.description, ' — ', el('span', { class: 'mono' }, s.dir)),
    el('div', { class: 'skill-edit-cols' }, list, el('div', {}, area,
      editable && el('div', { class: 'row', style: 'margin-top:6px' },
        el('button', { class: 'primary', onclick: () => write(false) }, 'Save'),
        el('button', { onclick: () => { if (cur !== 'SKILL.md' && confirm('Delete ' + cur + '?')) write(true); } }, 'Delete file'),
        el('span', { class: 'dim small' }, 'SKILL.md needs front matter with name and description.')),
      msg))));
  drawList();
  load('SKILL.md');
  $('#dialog').addEventListener('close', () => { if (route().page === 'settings') render(); }, { once: true });
}

// ---------------------------------------------------------------------------
// notifications
// ---------------------------------------------------------------------------

function tabNotify() {
  const d = st.doc;
  if (!st.notifyDraft) st.notifyDraft = JSON.parse(JSON.stringify(d.notify || {}));
  const n = st.notifyDraft;
  n.channels = n.channels || [];
  const events = d.events || [];
  const EV = { drafted: 'a draft is ready', approval: 'a call waits for approval', declined: 'stage #4 declined', failed: 'a case failed', concluded: 'the planner concluded' };
  const box = el('form', { onsubmit: async (e) => { e.preventDefault(); if (await save('/api/settings/general', { notify: n }, 'saved the notifications')) st.notifyDraft = null; } });
  box.append(el('p', { class: 'dim' }, 'Tell people when a case needs them: a Slack or Teams channel (incoming webhook), or any service that accepts a JSON POST.'),
    el('div', { class: 'inputs' }, field(n, 'This interface\'s address, for links in messages', 'base_url', { wide: true, placeholder: 'http://ash.internal:8347' })));
  n.channels.forEach((ch, i) => {
    ch.events = ch.events || [];
    const res = st.notifyTest && st.notifyTest[ch.name];
    box.append(el('div', { class: 'card' + (ch.disabled ? ' off' : '') },
      el('div', { class: 'inputs' },
        field(ch, 'Name', 'name', { required: true }),
        select(ch, 'Kind', 'kind', [['slack', 'Slack webhook'], ['teams', 'Teams webhook'], ['webhook', 'JSON webhook']]),
        el('label', { class: 'grow' }, 'Webhook URL (a credential — or name a secret below)', el('input', { value: ch.url || '', type: ch.url === MASK ? 'text' : 'password', autocomplete: 'off',
          onfocus: (e) => { if (e.target.value === MASK) e.target.select(); }, oninput: (e) => { ch.url = orUndef(e.target.value); } })),
        field(ch, '…or the secret holding it', 'url_env', { placeholder: 'SLACK_WEBHOOK_URL' })),
      el('div', { class: 'row', style: 'margin-top:6px' }, el('span', { class: 'dim' }, 'Send when'),
        events.map((ev) => el('label', { class: 'check' }, el('input', { type: 'checkbox', checked: ch.events.length ? ch.events.includes(ev) : ['drafted', 'approval', 'failed'].includes(ev),
          onchange: (e) => {
            if (!ch.events.length) ch.events = ['drafted', 'approval', 'failed'];
            ch.events = e.target.checked ? [...new Set([...ch.events, ev])] : ch.events.filter((x) => x !== ev);
          } }), EV[ev] || ev))),
      el('div', { class: 'row', style: 'margin-top:6px' }, check(ch, 'paused', 'disabled'),
        el('button', { type: 'button', onclick: async () => {
          st.notifyTest = st.notifyTest || {};
          st.notifyTest[ch.name] = { loading: true }; render();
          try { st.notifyTest[ch.name] = await api('/api/settings/notify/test', { name: ch.name }); } catch (x) { st.notifyTest[ch.name] = { ok: false, error: x.message }; }
          render();
        } }, 'Send a test'),
        res && (res.loading ? el('span', { class: 'dim' }, 'sending…') : res.ok ? el('span', { class: 'good' }, '✓ delivered') : el('span', { class: 'bad' }, res.error + ' (save first if you just added it)')),
        el('button', { type: 'button', class: 'link', style: 'margin-left:auto', onclick: () => { n.channels.splice(i, 1); render(); } }, 'remove'))));
  });
  box.append(el('div', { class: 'row', style: 'margin-top:8px' },
    el('button', { type: 'button', onclick: () => { n.channels.push({ name: 'channel-' + (n.channels.length + 1), kind: 'slack', events: [] }); render(); } }, 'Add a channel')));
  if (d.editable) box.append(el('div', { class: 'row sticky-save' }, el('button', { class: 'primary' }, 'Save'),
    el('button', { type: 'button', onclick: () => { st.notifyDraft = null; render(); } }, 'Discard changes')));
  return box;
}

// ---------------------------------------------------------------------------
// general: language and network
// ---------------------------------------------------------------------------

const LANGUAGES = ['English', 'Polish', 'German', 'Spanish', 'Portuguese', 'French', 'Italian', 'Japanese', 'Chinese', 'Korean'];

function tabGeneral() {
  const d = st.doc;
  const g = { language: d.language || '', proxy: d.proxy || '' };
  const custom = g.language && !LANGUAGES.includes(g.language);
  return el('form', { onsubmit: (e) => { e.preventDefault(); save('/api/settings/general', { language: g.language, proxy: g.proxy }, 'saved'); } },
    el('h3', { style: 'margin-top:0' }, 'Output language'),
    el('p', { class: 'dim' }, 'The language of everything people read: replies, summaries, facts, chat answers. Commands, configuration, metric names and logs stay as they are. ',
      'Blank leaves it to the model — usually the language of the ticket.'),
    el('div', { class: 'inputs' },
      el('label', {}, 'Language', el('select', { onchange: (e) => { g.language = e.target.value === '*' ? g.language : e.target.value; if (e.target.value === '*') { const v = prompt('Language:', g.language); if (v != null) g.language = v.trim(); render(); } } },
        el('option', { value: '' }, '(the ticket\'s language)'), LANGUAGES.map((l) => el('option', { value: l, selected: g.language === l }, l)),
        el('option', { value: '*', selected: custom }, custom ? g.language : 'other…')))),
    el('h3', {}, 'Network'),
    el('p', { class: 'dim' }, 'An HTTP(S) proxy for everything ASH connects to: models, MCP servers over HTTP, GitHub, notifications. A model\'s own proxy wins. Blank uses HTTPS_PROXY from the environment, if set.'),
    el('div', { class: 'inputs' }, el('label', { class: 'grow' }, 'Proxy', el('input', { value: g.proxy, placeholder: 'http://proxy.internal:3128', spellcheck: 'false', oninput: (e) => { g.proxy = e.target.value.trim(); } }))),
    d.editable && el('div', { class: 'row', style: 'margin-top:12px' }, el('button', { class: 'primary' }, 'Save')),
    el('h3', {}, 'Files'),
    el('table', { class: 'kv' }, el('tbody', {},
      el('tr', {}, el('th', {}, 'Configuration'), el('td', { class: 'mono' }, d.path)),
      el('tr', {}, el('th', {}, 'Stored keys'), el('td', { class: 'mono' }, d.secrets.path)),
      el('tr', {}, el('th', {}, 'Cases'), el('td', { class: 'mono' }, d.cases_db)),
      el('tr', {}, el('th', {}, 'Skills'), el('td', { class: 'mono' }, (d.skill_dirs || []).join(', '))))));
}

// ---------------------------------------------------------------------------
// the server log
// ---------------------------------------------------------------------------

const lg = { lines: [], last: 0, timer: 0, q: '', paused: false };

async function pollLogs() {
  if (route().page !== 'logs') { lg.timer = 0; return; }
  if (!lg.paused) {
    try {
      const r = await api('/api/logs?after=' + lg.last);
      if (r.lines.length) {
        lg.lines.push(...r.lines); lg.last = r.lines[r.lines.length - 1].n;
        if (lg.lines.length > 3000) lg.lines = lg.lines.slice(-3000);
        const box = $('.log-box');
        const atEnd = box && box.scrollHeight - box.scrollTop - box.clientHeight < 40;
        rerender();
        const nb = $('.log-box'); if (nb && atEnd) nb.scrollTop = nb.scrollHeight;
      }
    } catch { /* restarting */ }
  }
  lg.timer = setTimeout(pollLogs, 2000);
}

function viewLogs() {
  if (!lg.timer) { lg.timer = setTimeout(pollLogs, 0); }
  const q = lg.q.toLowerCase();
  const shown = lg.lines.filter((l) => !q || l.text.toLowerCase().includes(q));
  const kind = (t) => (/error|failed|refused|panic/i.test(t) ? 'err' : /warning|unavailable|denied/i.test(t) ? 'warn' : '');
  const errs = lg.lines.filter((l) => kind(l.text) === 'err').length;
  const box = el('div', { class: 'log-box' }, shown.length ? shown.map((l) => el('div', { class: 'log-line ' + kind(l.text) },
    el('span', { class: 'dim' }, new Date(l.at).toLocaleTimeString() + ' '), l.text)) : el('p', { class: 'muted' }, 'Nothing logged yet.'));
  setTimeout(() => { if (!lg.paused) box.scrollTop = box.scrollHeight; }, 0);
  return el('div', {},
    el('h2', { style: 'margin-top:0' }, 'Server log'),
    el('div', { class: 'row', style: 'align-items:center;margin-bottom:8px' },
      el('input', { id: 'log-filter', value: lg.q, placeholder: 'filter', oninput: (e) => { lg.q = e.target.value; rerender(); } }),
      el('button', { onclick: () => { lg.paused = !lg.paused; render(); } }, lg.paused ? 'Resume' : 'Pause'),
      el('button', { onclick: () => { lg.lines = []; render(); } }, 'Clear'),
      el('span', { class: 'dim' }, `${lg.lines.length} lines · ${errs} errors`)),
    box);
}
