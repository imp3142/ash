'use strict';
// Cases: a ticket worked by ASH's agents. Loaded before app.js; it uses the
// helpers defined there (el, api, markdown, dialog, browse, state, render,
// go) only from inside functions, so the order of definition does not
// matter.
//
// One event stream (/api/case/events?id=0) carries every case's changes: the
// open case view applies them as they come, and the header badge counts the
// tool calls waiting for approval.

const STATUS_LABEL = {
  new: 'new', analysing: 'analysing', declined: 'declined', investigating: 'investigating',
  reporting: 'drafting', drafted: 'drafted', idle: 'ready', stopped: 'stopped', failed: 'failed',
};
const RUNNING = new Set(['analysing', 'investigating', 'reporting']);

const cs = {
  list: null, listError: null,
  id: 0, doc: null, error: null, activity: [], lastAct: 0,
  tab: 'investigation', roleFilter: '',
  chatDraft: '', reviseDraft: '', hintDraft: '',
  form: { ticket: '', title: '', dir: '', question: '', ticket_text: '', investigate: true },
  approvals: [],
  es: null,
  pendingRender: 0,
};

function statusBadge(s) {
  return el('span', { class: 'cstatus st-' + s }, RUNNING.has(s) && el('span', { class: 'spinner' }), STATUS_LABEL[s] || s);
}

// Re-render without losing the text field being typed in.
function rerender() {
  const a = document.activeElement;
  const id = a && a.id, from = a && a.selectionStart, to = a && a.selectionEnd;
  render();
  if (id) {
    const n = document.getElementById(id);
    if (n) { n.focus(); try { n.setSelectionRange(from, to); } catch { /* not a text field */ } }
  }
}
function soon() {
  if (cs.pendingRender) return;
  cs.pendingRender = setTimeout(() => { cs.pendingRender = 0; if (route().page === 'cases') rerender(); }, 120);
}

// ---------------------------------------------------------------------------
// the event stream
// ---------------------------------------------------------------------------

function connectEvents() {
  if (cs.es) return;
  const es = new EventSource('/api/case/events?id=0');
  cs.es = es;
  const on = (type, fn) => es.addEventListener(type, (m) => { try { fn(JSON.parse(m.data)); } catch { /* bad event */ } });
  on('case', (e) => {
    if (cs.list) {
      const i = cs.list.findIndex((c) => c.id === e.case_id);
      if (i >= 0) cs.list[i] = { ...cs.list[i], ...e.data };
    }
    if (cs.doc && e.case_id === cs.id) cs.doc.case = { ...cs.doc.case, ...e.data };
    soon();
  });
  on('node', (e) => {
    if (!cs.doc || e.case_id !== cs.id) return;
    const nodes = cs.doc.graph.nodes;
    const i = nodes.findIndex((n) => n.id === e.data.id);
    if (i >= 0) nodes[i] = e.data; else nodes.push(e.data);
    soon();
  });
  on('activity', (e) => {
    if (!cs.doc || e.case_id !== cs.id) return;
    if (e.data.id > cs.lastAct) { cs.activity.push(e.data); cs.lastAct = e.data.id; }
    soon();
  });
  on('chat', (e) => {
    if (!cs.doc || e.case_id !== cs.id) return;
    if (!cs.doc.chat.some((m) => m.id === e.data.id)) cs.doc.chat.push(e.data);
    if (e.data.who !== 'engineer') cs.doc.thinking = false;
    soon();
  });
  on('approval', (e) => {
    const r = e.data.request;
    cs.approvals = cs.approvals.filter((a) => a.id !== r.id);
    if (!e.data.decided) cs.approvals.push(r);
    if (cs.doc && e.case_id === cs.id) cs.doc.approvals = cs.approvals.filter((a) => a.case_id === cs.id);
    approvalBadge();
    soon();
  });
  es.onerror = () => {
    // The browser reconnects by itself; reload what may have been missed.
    setTimeout(() => { refreshApprovals(); if (cs.id) loadCase(cs.id, true); }, 1500);
  };
}

async function refreshApprovals() {
  try { cs.approvals = (await api('/api/approvals')).approvals; } catch { /* the server is restarting */ }
  approvalBadge();
}

function approvalBadge() {
  const box = $('#approvals-badge');
  if (!box) return;
  const n = cs.approvals.length;
  box.replaceChildren(n ? el('a', { class: 'auth-badge out', href: '#/cases/' + cs.approvals[0].case_id,
    title: cs.approvals.map((a) => `case ${a.case_id}: ${a.tool}`).join('\n') }, `${n} call${n > 1 ? 's' : ''} to approve`) : '');
}

// ---------------------------------------------------------------------------
// the list
// ---------------------------------------------------------------------------

async function loadCases() {
  try { cs.list = (await api('/api/cases')).cases; cs.listError = null; } catch (e) { cs.listError = e.message; }
  render();
}

function viewCases(r) {
  connectEvents();
  if (r.a) return viewCase(+r.a);
  cs.id = 0;
  const root = el('div', {});
  if (cs.list == null && !cs.listError) { loadCases(); }
  if (!st.doc && !st.error) loadSettings();
  if (modelsReady() === false) {
    root.append(el('div', { class: 'note' }, el('strong', {}, 'Set up a model first. '),
      'Cases need an LLM to plan, check and draft. ', el('a', { href: '#/settings/models' }, 'Settings → Models'),
      ' — and, to fetch tickets, ', el('a', { href: '#/settings/mcp' }, 'an MCP server with the ticket tool'), '.'));
  }
  root.append(newCaseForm());
  if (cs.listError) root.append(el('div', { class: 'note err' }, cs.listError));
  const list = cs.list || [];
  root.append(el('h2', {}, 'Cases'));
  if (!list.length) {
    root.append(el('p', { class: 'empty' }, cs.list == null ? 'Loading…' :
      'No cases yet. A case is a ticket and its attachments: ASH analyses them, its agents investigate, and you get a draft reply to review.'));
    return root;
  }
  root.append(el('table', { class: 'cases' },
    el('thead', {}, el('tr', {}, ['#', 'Ticket', 'Problem', 'Status', 'Stage #4', 'Approvals', 'Updated'].map((h) => el('th', {}, h)))),
    el('tbody', {}, list.map((c) => el('tr', { class: 'pick', onclick: () => go('cases', c.id) },
      el('td', { class: 'num' }, c.id),
      el('td', { class: 'mono' }, c.ticket || '—'),
      el('td', {}, c.title || c.question || el('span', { class: 'muted' }, (c.dir || '').split('\n')[0])),
      el('td', {}, statusBadge(c.status)),
      el('td', {}, c.decision ? decisionBadge(c.decision) : ''),
      el('td', { class: 'num' }, c.approvals || ''),
      el('td', { class: 'dim' }, new Date(c.updated).toLocaleString()))))));
  return root;
}

function newCaseForm() {
  const f = cs.form;
  const box = el('details', { class: 'card new-case', open: !(cs.list || []).length },
    el('summary', {}, el('strong', {}, 'New case')));
  const status = el('div', {});
  const submit = async (e) => {
    e.preventDefault();
    status.replaceChildren(el('span', { class: 'spinner' }), 'creating the case…');
    try {
      const c = await api('/api/cases', f);
      cs.form = { ticket: '', title: '', dir: '', question: '', ticket_text: '', investigate: true };
      cs.list = null;
      go('cases', c.id);
    } catch (err) {
      status.replaceChildren(el('div', { class: 'note err' }, err.message));
    }
  };
  box.append(el('form', { onsubmit: submit },
    el('div', { class: 'inputs' },
      el('label', {}, 'Ticket', el('input', { value: f.ticket, placeholder: 'CS0012345', spellcheck: 'false', oninput: (e) => { f.ticket = e.target.value; } })),
      el('label', { class: 'grow' }, 'Short title (optional)', el('input', { value: f.title, placeholder: 'Replica lag after the upgrade', oninput: (e) => { f.title = e.target.value; } }))),
    el('label', { style: 'margin-top:10px' }, 'Attachments — one per line: pt-stalk directories or archives, pmm-dumps, error logs, or the ticket folder',
      el('textarea', { id: 'case-dir', rows: 3, value: f.dir, spellcheck: 'false', oninput: (e) => { f.dir = e.target.value; } })),
    el('div', { class: 'row', style: 'margin:6px 0 10px' },
      el('button', { type: 'button', onclick: () => browse(lastDir(f.dir) || '.', (p) => {
        const lines = f.dir.split('\n').map((x) => x.trim()).filter(Boolean);
        if (!lines.includes(p)) lines.push(p);
        f.dir = lines.join('\n');
      }) }, 'Browse…')),
    el('label', {}, 'What the customer asks (optional — the ticket text is fetched over MCP when a ticket tool is configured)',
      el('textarea', { rows: 2, value: f.question, oninput: (e) => { f.question = e.target.value; } })),
    el('details', { style: 'margin-top:8px' }, el('summary', { class: 'dim' }, 'Paste the ticket text instead'),
      el('textarea', { rows: 6, value: f.ticket_text, oninput: (e) => { f.ticket_text = e.target.value; } })),
    el('div', { class: 'row', style: 'margin-top:10px;align-items:center' },
      el('label', { class: 'check' }, el('input', { type: 'checkbox', checked: f.investigate, onchange: (e) => { f.investigate = e.target.checked; } }),
        'Start the investigation right away'),
      el('button', { class: 'primary' }, 'Create case')),
    status));
  return box;
}

// ---------------------------------------------------------------------------
// one case
// ---------------------------------------------------------------------------

async function loadCase(id, quiet) {
  try {
    const [doc, act] = await Promise.all([api('/api/case?id=' + id), api('/api/case/activity?id=' + id)]);
    if (cs.id !== id) return;
    cs.doc = doc; cs.error = null;
    cs.activity = act.activity; cs.lastAct = act.activity.length ? act.activity[act.activity.length - 1].id : 0;
  } catch (e) {
    if (!quiet) cs.error = e.message;
  }
  rerender();
}

async function caseAction(action, body) {
  try {
    await api('/api/case/' + action, { id: cs.id, ...(body || {}) });
    return true;
  } catch (e) {
    cs.error = e.message; rerender();
    return false;
  }
}

function viewCase(id) {
  if (cs.id !== id) {
    cs.id = id; cs.doc = null; cs.error = null; cs.activity = []; cs.tab = 'investigation';
    loadCase(id);
  }
  const root = el('div', { class: 'case-view' });
  root.append(el('a', { href: '#/cases', class: 'dim' }, '← all cases'));
  if (cs.error) root.append(el('div', { class: 'note err' }, cs.error, ' ', el('button', { class: 'link', onclick: () => { cs.error = null; rerender(); } }, 'dismiss')));
  if (!cs.doc) { root.append(el('p', { class: 'empty' }, el('span', { class: 'spinner' }), 'Loading the case…')); return root; }
  const c = cs.doc.case;
  const nodes = cs.doc.graph.nodes;

  root.append(el('div', { class: 'case-head' },
    el('div', {},
      el('h2', { style: 'margin:6px 0 2px' }, c.ticket ? el('span', { class: 'mono' }, c.ticket + ' ') : '', c.title || nodes.find((n) => n.kind === 'goal')?.title || 'Case ' + c.id),
      el('div', { class: 'row', style: 'align-items:center' }, statusBadge(c.status), c.decision && el('span', { class: 'dim', title: 'stage #4: whether the history holds precedents to reason from' }, 'stage #4:'), c.decision && decisionBadge(c.decision),
        el('span', { class: 'dim mono', title: c.dir }, (c.dir || '').split('\n').length + ' attachment input(s)'))),
    el('div', { class: 'row' }, caseButtons(c))));
  if (c.error) root.append(el('div', { class: 'note err' }, c.error));
  if (c.status === 'declined') {
    root.append(el('div', { class: 'note' }, el('strong', {}, 'Not investigated: '), 'ASH found nothing to reason from (no matched shape, or the settings require a precedent ticket). ',
      (c.reasons || []).length ? el('ul', {}, c.reasons.map((x) => el('li', {}, x))) : '',
      el('p', {}, 'That is a safe answer: this case may need Organic Intelligence. You can still talk to it, or investigate anyway — the draft will rest only on what the agents measure.')));
  }
  const appr = (cs.doc.approvals || []);
  if (appr.length) root.append(approvalsPanel(appr));

  const tab = cs.tab;
  const count = (k) => nodes.filter((n) => n.kind === k).length;
  const tabLink = (id, label, n) => el('a', { href: '#', class: tab === id ? 'on' : '', onclick: (e) => { e.preventDefault(); cs.tab = id; rerender(); } },
    label, n ? el('span', { class: 'count' }, n) : '');
  root.append(el('div', { class: 'case-cols' },
    el('div', { class: 'case-main' },
      el('div', { class: 'tabs' },
        tabLink('investigation', 'Investigation', count('hypothesis')),
        tabLink('draft', 'Draft', count('draft')),
        tabLink('activity', 'Activity', cs.activity.length),
        tabLink('brief', 'Brief')),
      { investigation: tabInvestigation, draft: tabDraft, activity: tabActivity, brief: tabBrief }[tab](c, nodes)),
    el('aside', { class: 'case-side' }, livePanel(), chatPanel(c))));
  return root;
}

function caseButtons(c) {
  const running = RUNNING.has(c.status);
  return [
    c.status === 'declined'
      ? el('button', { onclick: () => caseAction('investigate', { anyway: true }) }, 'Investigate anyway')
      : !running && el('button', { class: 'primary', onclick: () => caseAction('investigate') },
        c.status === 'drafted' ? 'Investigate further' : c.status === 'stopped' || c.status === 'failed' ? 'Resume' : 'Investigate'),
    (running || c.investigating) && el('button', { onclick: () => caseAction('stop') }, 'Stop'),
    el('button', { onclick: async () => {
      if (!confirm(`Delete case ${c.id}${c.ticket ? ' (' + c.ticket + ')' : ''} and everything its agents recorded?`)) return;
      if (await caseAction('delete')) { cs.list = null; go('cases'); }
    } }, 'Delete'),
  ];
}

function approvalsPanel(list) {
  return el('div', { class: 'note approvals' },
    el('strong', {}, 'Waiting for your approval'),
    list.map((a) => el('div', { class: 'approval' },
      el('div', {}, el('span', { class: 'mono' }, a.tool), el('span', { class: 'dim' }, ` — asked by ${a.role}; ${a.reason}`)),
      el('pre', { class: 'mono small' }, prettyJSON(a.input)),
      el('div', { class: 'row' },
        el('button', { class: 'primary', onclick: () => decide(a, true, false) }, 'Allow once'),
        el('button', { onclick: () => decide(a, true, true) }, 'Allow for this case'),
        el('button', { onclick: () => decide(a, false, false) }, 'Deny')))));
}

async function decide(a, allow, remember) {
  try { await api('/api/approve', { id: a.id, allow, remember }); } catch (e) { cs.error = e.message; }
  cs.approvals = cs.approvals.filter((x) => x.id !== a.id);
  if (cs.doc) cs.doc.approvals = (cs.doc.approvals || []).filter((x) => x.id !== a.id);
  approvalBadge(); rerender();
}

function prettyJSON(s) {
  try { return JSON.stringify(JSON.parse(s), null, 2); } catch { return s; }
}

// ---------------------------------------------------------------------------
// the investigation: goal → hypotheses → intents → facts and findings
// ---------------------------------------------------------------------------

const VERDICT = { confirmed: 'good', refuted: 'bad', inconclusive: 'warn', dropped: 'muted', open: '', investigating: 'run' };

function chipStatus(s) { return el('span', { class: 'nstatus v-' + (VERDICT[s] ?? s) }, s); }

function tabInvestigation(c, nodes) {
  const box = el('div', {});
  const kids = (id) => nodes.filter((n) => n.parent === id);
  const goal = nodes.find((n) => n.kind === 'goal');
  if (goal) box.append(el('div', { class: 'card goal' }, el('h4', {}, 'Goal'), el('div', {}, goal.title),
    goal.body && el('div', { class: 'dim pre' }, goal.body.length > 600 ? goal.body.slice(0, 600) + '…' : goal.body)));

  const hints = nodes.filter((n) => n.kind === 'hint');
  box.append(el('form', { class: 'row hint-form', onsubmit: async (e) => {
    e.preventDefault();
    if (!cs.hintDraft.trim()) return;
    if (await caseAction('hint', { text: cs.hintDraft })) cs.hintDraft = '';
    rerender();
  } }, el('input', { id: 'hint-input', class: 'grow', value: cs.hintDraft, placeholder: 'Hint for the planner, e.g. "they already ruled out the network"',
    oninput: (e) => { cs.hintDraft = e.target.value; } }), el('button', {}, 'Add hint')));
  if (hints.length) box.append(el('div', { class: 'hints' }, hints.map((h) => el('div', { class: 'hint' }, '💡 ', h.title))));

  const hyps = nodes.filter((n) => n.kind === 'hypothesis');
  box.append(el('h3', {}, 'Hypotheses'));
  if (!hyps.length) box.append(el('p', { class: 'muted' }, RUNNING.has(c.status) ? 'The planner is reading the brief…' : 'None yet. Start the investigation, or add a hint.'));
  const intentsOf = (hid) => nodes.filter((n) => n.kind === 'intent' && n.data && n.data.hypothesis === hid);
  for (const h of hyps) {
    const card = el('div', { class: 'card hyp' },
      el('h4', {}, el('span', { class: 'mono dim' }, 'H' + h.id), chipStatus(h.status), h.title),
      h.body && el('div', { class: 'dim pre' }, h.body),
      el('div', { class: 'row tiny-actions' }, ['confirmed', 'refuted', 'dropped'].filter((s) => s !== h.status).map((s) =>
        el('button', { class: 'link', title: 'set by you, from your own knowledge', onclick: () => caseAction('node', { node: h.id, status: s }) }, 'mark ' + s))));
    for (const i of intentsOf(h.id)) card.append(intentView(i, kids));
    box.append(card);
  }
  const loose = nodes.filter((n) => n.kind === 'intent' && !(n.data && n.data.hypothesis));
  if (loose.length) {
    box.append(el('h3', {}, 'Other checks'));
    const card = el('div', { class: 'card' });
    loose.forEach((i) => card.append(intentView(i, kids)));
    box.append(card);
  }

  const reqs = nodes.filter((n) => n.kind === 'data_request');
  if (reqs.length) {
    box.append(el('h3', {}, 'Data to ask the customer for'));
    box.append(el('div', { class: 'card' }, reqs.map((d) => el('div', { class: 'dreq' + (d.status === 'dropped' ? ' dropped' : '') },
      el('div', {}, chipStatus(d.status), ' ', el('strong', {}, d.title)),
      d.data && d.data.why && el('div', { class: 'dim' }, 'why: ', d.data.why),
      d.data && d.data.how && el('pre', { class: 'mono small' }, d.data.how),
      el('div', { class: 'row tiny-actions' }, ['included', 'dropped'].filter((s) => s !== d.status).map((s) =>
        el('button', { class: 'link', onclick: () => caseAction('node', { node: d.id, status: s }) }, s === 'included' ? 'include in reply' : 'drop')))))));
  }

  if ((c.todo || []).length) {
    box.append(el('h3', {}, 'Planner\'s todo'));
    box.append(el('ol', { class: 'todo' }, c.todo.map((t) => el('li', { class: 't-' + t.status }, chipStatus(t.status), ' ', t.title,
      t.needs && el('span', { class: 'dim' }, ' — needs ', t.needs), t.intent ? el('span', { class: 'mono dim' }, ' → I' + t.intent) : ''))));
  }
  return box;
}

function intentView(i, kids) {
  const d = i.data || {};
  const ch = kids(i.id);
  return el('div', { class: 'intent' },
    el('div', { class: 'intent-head' }, el('span', { class: 'mono dim' }, 'I' + i.id), chipStatus(i.status),
      el('span', {}, i.title), d.worker && el('span', { class: 'dim' }, d.worker),
      el('button', { class: 'link', onclick: () => showTrace(i) }, 'trace'),
      i.status === 'queued' && el('button', { class: 'link', onclick: () => caseAction('node', { node: i.id, status: 'cancelled' }) }, 'cancel')),
    d.summary && el('div', { class: 'intent-sum' }, d.summary),
    d.error && el('div', { class: 'note err small' }, d.error),
    ch.filter((n) => n.kind === 'fact').map((f) => el('div', { class: 'fact' },
      el('span', { class: 'mono dim' }, 'F' + f.id), ' ', f.title,
      f.data && (f.data.supports || []).length ? el('span', { class: 'rel good' }, ' supports ' + f.data.supports.map((x) => 'H' + x).join(',')) : '',
      f.data && (f.data.contradicts || []).length ? el('span', { class: 'rel bad' }, ' contradicts ' + f.data.contradicts.map((x) => 'H' + x).join(',')) : '',
      f.data && f.data.evidence && el('div', { class: 'evid mono' }, f.data.evidence))),
    ch.filter((n) => n.kind === 'finding').map((f) => el('div', { class: 'finding' }, chipStatus(f.status), ' ', f.body || f.title)));
}

async function showTrace(i) {
  let acts;
  try { acts = (await api(`/api/case/activity?id=${cs.id}&intent=${i.id}`)).activity; } catch (e) { dialog('Trace', el('div', { class: 'note err' }, e.message)); return; }
  dialog(`I${i.id}: ${i.title}`, el('div', { class: 'trace' }, acts.length ? acts.map(activityRow) : el('p', { class: 'muted' }, 'No steps yet.')));
}

// ---------------------------------------------------------------------------
// activity, brief, draft
// ---------------------------------------------------------------------------

const KIND_ICON = { call: '→', result: '←', tool_error: '✗', text: '✎', thinking: '…', summary: '■', status: '•', error: '‼',
  approval: '?', approval_decided: '✓', skill: '📘', concluded: '⚑', drafted: '✉', declined: '⊘', refused: '⊘' };

function activityRow(a) {
  const d = a.data || {};
  const hasDetail = d.output || d.input || d.error;
  const head = el('div', { class: 'act-head' }, el('span', { class: 'act-icon k-' + a.kind }, KIND_ICON[a.kind] || '·'),
    el('span', { class: 'act-role' }, a.role), el('span', { class: 'act-text' }, a.text),
    el('span', { class: 'act-at dim' }, new Date(a.at).toLocaleTimeString()));
  if (!hasDetail) return el('div', { class: 'act k-' + a.kind }, head);
  return el('details', { class: 'act k-' + a.kind }, el('summary', {}, head),
    d.input && el('pre', { class: 'mono small' }, prettyJSON(d.input)),
    d.output && el('pre', { class: 'mono small' }, d.output),
    d.error && el('div', { class: 'note err small' }, d.error));
}

function tabActivity() {
  const roles = [...new Set(cs.activity.map((a) => a.role))].sort();
  const shown = cs.activity.filter((a) => !cs.roleFilter || a.role === cs.roleFilter);
  return el('div', {},
    el('div', { class: 'row', style: 'margin:10px 0' }, el('label', {}, 'Who',
      el('select', { onchange: (e) => { cs.roleFilter = e.target.value; rerender(); } },
        el('option', { value: '' }, 'everyone'), roles.map((r) => el('option', { value: r, selected: r === cs.roleFilter }, r))))),
    el('div', { class: 'activity' }, shown.slice(-600).map(activityRow)));
}

function tabBrief(c) {
  if (!c.brief) return el('p', { class: 'muted' }, 'The brief appears once the attachments are analysed.');
  return el('div', {}, el('p', { class: 'dim' }, 'What every agent reads first: stages #1 to #4 on this case\'s attachments.'), markdown(c.brief));
}

function tabDraft(c, nodes) {
  const drafts = nodes.filter((n) => n.kind === 'draft');
  const box = el('div', {});
  if (!c.draft) {
    box.append(el('p', { class: 'muted' }, c.status === 'reporting' ? 'The reporter is drafting…' : 'No draft yet. It is written when the investigation concludes.'));
    return box;
  }
  const m = c.draft_meta || {};
  box.append(el('div', { class: 'note' }, '✉ A draft for you to review. ASH posts nothing to the ticket. ',
    el('span', { class: 'dim' }, [m.model, m.revisions ? m.revisions + ' revision(s) by ASH\'s check' : '', m.tokens ? m.tokens.toLocaleString() + ' tokens' : ''].filter(Boolean).join(' · '))));
  if (m.basis === 'diagnosis') box.append(el('div', { class: 'note ok' }, el('strong', {}, 'Rests on confirmed findings: '), (m.confirmed || []).join('; ')));
  if (m.basis === 'no_diagnosis') box.append(el('div', { class: 'note warn' }, el('strong', {}, 'No cause established. '), 'No hypothesis was confirmed against the data, so the draft names no cause and asks for what would decide it.'));
  if ((m.unresolved || []).length) box.append(el('div', { class: 'note err' }, 'The draft names rules without a basis in the brief or a tool result: ', m.unresolved.join(', ')));
  if (m.truncated) box.append(el('div', { class: 'note err' }, 'The reporter ran out of steps; the draft may be incomplete.'));
  box.append(el('div', { class: 'card draft' }, markdown(c.draft)));
  box.append(el('div', { class: 'row' },
    el('button', { onclick: (e) => { navigator.clipboard.writeText(c.draft); e.target.textContent = 'Copied'; } }, 'Copy as text')));
  box.append(el('form', { class: 'revise', onsubmit: async (e) => {
    e.preventDefault();
    if (await caseAction('revise', { instructions: cs.reviseDraft })) cs.reviseDraft = '';
    rerender();
  } }, el('label', {}, 'Ask for a revision',
    el('textarea', { id: 'revise-input', rows: 2, value: cs.reviseDraft, placeholder: 'Shorter; lead with the redo log; ask for the slow log too',
      oninput: (e) => { cs.reviseDraft = e.target.value; } })), el('button', { class: 'primary' }, 'Redraft')));
  if (drafts.length > 1) {
    box.append(el('h3', {}, 'Earlier drafts'));
    drafts.slice(0, -1).reverse().forEach((d) => box.append(el('details', { class: 'card' },
      el('summary', {}, d.title, el('span', { class: 'dim' }, ' — ' + new Date(d.created).toLocaleString())), markdown(d.body))));
  }
  return box;
}

// ---------------------------------------------------------------------------
// the side: what is happening now, and the chat
// ---------------------------------------------------------------------------

function livePanel() {
  const last = cs.activity.filter((a) => a.kind !== 'thinking').slice(-8);
  return el('div', { class: 'card live' }, el('h4', {}, 'Now'),
    last.length ? last.map((a) => el('div', { class: 'live-row' }, el('span', { class: 'act-icon k-' + a.kind }, KIND_ICON[a.kind] || '·'),
      el('span', { class: 'act-role' }, a.role), ' ', a.text.length > 140 ? a.text.slice(0, 140) + '…' : a.text))
      : el('p', { class: 'muted' }, 'Nothing yet.'));
}

function chatPanel(c) {
  const msgs = cs.doc.chat || [];
  const list = el('div', { class: 'chat-list' }, msgs.length ? msgs.map((m) => el('div', { class: 'msg ' + (m.who === 'engineer' ? 'me' : 'ash') },
    m.who === 'engineer' ? el('div', { class: 'pre' }, m.text) : markdown(m.text)))
    : el('p', { class: 'muted' }, 'Ask about the analysis, steer the investigation, or ask for a different draft.'),
  cs.doc.thinking && el('div', { class: 'msg ash' }, el('span', { class: 'spinner' }), 'thinking…'));
  setTimeout(() => { list.scrollTop = list.scrollHeight; }, 0);
  const send = async (e) => {
    e.preventDefault();
    const text = cs.chatDraft.trim();
    if (!text) return;
    cs.chatDraft = '';
    cs.doc.thinking = true;
    if (!(await caseAction('chat', { text }))) { cs.doc.thinking = false; cs.chatDraft = text; }
    rerender();
  };
  return el('div', { class: 'card chat' }, el('h4', {}, 'Chat with the case'), list,
    el('form', { onsubmit: send },
      el('textarea', { id: 'chat-input', rows: 2, value: cs.chatDraft, placeholder: c.status === 'declined' ? 'What would it take to answer this?' : 'Why do you think it is the redo log?',
        oninput: (e) => { cs.chatDraft = e.target.value; },
        onkeydown: (e) => { if (e.key === 'Enter' && !e.shiftKey) { e.preventDefault(); send(e); } } }),
      el('div', { class: 'row', style: 'justify-content:flex-end;margin-top:6px' }, el('button', { class: 'primary' }, 'Send'))));
}
