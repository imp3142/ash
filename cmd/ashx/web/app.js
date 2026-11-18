'use strict';
// The ASH web interface. No framework and no build step: this file is served
// as written, from the ashx binary.
//
// Everything that reaches the page from a collection, a ticket or a model is
// untrusted text. It goes through el(), which only ever creates text nodes;
// the single exception is markdown(), which escapes before it formats.

// ---------------------------------------------------------------------------
// helpers
// ---------------------------------------------------------------------------

const $ = (sel, root = document) => root.querySelector(sel);

function el(tag, attrs, ...kids) {
  const n = document.createElement(tag);
  for (const [k, v] of Object.entries(attrs || {})) {
    if (v == null || v === false) continue;
    if (k === 'class') n.className = v;
    else if (k.startsWith('on')) n.addEventListener(k.slice(2), v);
    else if (k === 'value') n.value = v;
    else if (k === 'checked' || k === 'disabled' || k === 'selected' || k === 'open') n[k] = !!v;
    else n.setAttribute(k, v);
  }
  const add = (c) => {
    if (c == null || c === false) return;
    if (Array.isArray(c)) c.forEach(add);
    else n.append(c.nodeType ? c : document.createTextNode(String(c)));
  };
  kids.forEach(add);
  return n;
}

const pct = (x) => (x == null ? '' : Math.round(x * 100) + '%');

function fmt(x) {
  if (x == null || Number.isNaN(x)) return '';
  if (x === 0) return '0';
  const a = Math.abs(x);
  if (a >= 1e9 || a < 1e-3) return x.toExponential(2);
  if (a >= 1000) return Math.round(x).toLocaleString('en-US');
  return String(+x.toPrecision(4));
}

async function api(path, body) {
  const init = body === undefined ? {} : {
    method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(body),
  };
  const r = await fetch(path, init);
  const text = await r.text();
  let doc;
  try { doc = JSON.parse(text); } catch { doc = { error: text.trim() || r.statusText }; }
  if (!r.ok) throw new Error(doc.error || r.statusText);
  return doc;
}

// bar draws a membership degree. cutoff, when given, is marked on the track.
function bar(degree, cutoff) {
  const off = cutoff != null && degree < cutoff;
  return el('div', { class: 'bar' + (off ? ' off' : ''), title: pct(degree) },
    el('i', { style: `width:${Math.max(0, Math.min(1, degree)) * 100}%` }),
    cutoff != null && el('b', { style: `left:calc(${cutoff * 100}% - 1px)`, title: 'cut-off ' + pct(cutoff) }));
}

const tags = (list) => (list || []).map((t) => el('span', { class: 'tag' }, t));

// markdown renders a model's reply. Input is escaped first, so nothing in it
// can become markup other than what the rules below add.
function markdown(src) {
  const esc = (s) => s.replace(/&/g, '&amp;').replace(/</g, '&lt;').replace(/>/g, '&gt;').replace(/"/g, '&quot;');
  const inline = (s) => esc(s)
    .replace(/`([^`]+)`/g, '<code>$1</code>')
    .replace(/\*\*([^*]+)\*\*/g, '<strong>$1</strong>')
    .replace(/(^|[\s(])\*([^*\s][^*]*)\*/g, '$1<em>$2</em>')
    .replace(/\[([^\]]+)\]\((https?:\/\/[^\s)]+)\)/g, '<a href="$2" target="_blank" rel="noopener noreferrer">$1</a>');
  const out = [];
  let list = null, para = [];
  const flush = () => {
    if (para.length) { out.push('<p>' + para.map(inline).join('<br>') + '</p>'); para = []; }
    if (list) { out.push(`</${list}>`); list = null; }
  };
  const lines = src.replace(/\r/g, '').split('\n');
  for (let i = 0; i < lines.length; i++) {
    const line = lines[i];
    if (/^```/.test(line)) {
      flush();
      const code = [];
      for (i++; i < lines.length && !/^```/.test(lines[i]); i++) code.push(lines[i]);
      out.push('<pre><code>' + esc(code.join('\n')) + '</code></pre>');
      continue;
    }
    let m;
    if ((m = /^(#{1,4})\s+(.*)$/.exec(line))) {
      flush();
      out.push(`<h${m[1].length}>${inline(m[2])}</h${m[1].length}>`);
    } else if ((m = /^\s*([-*]|\d+[.)])\s+(.*)$/.exec(line))) {
      const kind = /\d/.test(m[1]) ? 'ol' : 'ul';
      if (para.length || (list && list !== kind)) flush();
      if (!list) { out.push(`<${kind}>`); list = kind; }
      out.push('<li>' + inline(m[2]) + '</li>');
    } else if (!line.trim()) {
      flush();
    } else if (list && /^\s+\S/.test(line)) {
      out.push(inline(line.trim()));
    } else {
      if (list) flush();
      para.push(line);
    }
  }
  flush();
  const div = el('div', { class: 'reply' });
  div.innerHTML = out.join('\n');
  return div;
}

// ---------------------------------------------------------------------------
// state and routing
// ---------------------------------------------------------------------------

const state = {
  meta: null,
  cat: null,          // the rule catalogue, loaded once
  catError: null,
  dir: '', db: '',
  busy: null,         // { since } while stages #1-#3 run
  error: null,
  an: null,           // the analysed collection
  open: new Set(),    // expanded rows, by key
  clsFilter: { q: '', pack: '', status: '' },
  catFilter: { q: '', pack: '', tag: '', type: '', input: '' },
  form: { ticket: '', ticket_text: '', question: '', provider: '', tools: false, anyway: false },
  solve: null,        // { running, log[], steps[], result, abort }
  prompt: null,
  hist: { key: '', loading: false, doc: null, error: null },    // every stored ticket's shape
  ticket: { key: '', loading: false, doc: null, error: null },  // one stored ticket
  shapes: { cutoff: 0.4, all: false, compare: true },
};

function route() {
  const parts = location.hash.replace(/^#\/?/, '').split('/').map(decodeURIComponent);
  return { page: parts[0] || 'cases', a: parts[1] || '', b: parts.slice(2).join('/') };
}
const go = (...parts) => { location.hash = '#/' + parts.map(encodeURIComponent).join('/'); };

function render() {
  const r = route();
  document.querySelectorAll('[data-nav]').forEach((a) => a.classList.toggle('on', a.dataset.nav === r.page));
  const main = $('#main');
  const keep = window.scrollY, listAt = $('.cat-list')?.scrollTop;
  const hmAt = $('.hm-wrap')?.scrollLeft;
  const view = { catalogue: viewCatalogue, tickets: viewTickets, cases: viewCases, settings: viewSettings, logs: viewLogs }[r.page] || viewAnalyse;
  main.replaceChildren(view(r));
  window.scrollTo(0, keep);
  if (hmAt != null && $('.hm-wrap')) $('.hm-wrap').scrollLeft = hmAt;
  const list = $('.cat-list');
  if (list) {
    if (listAt != null) list.scrollTop = listAt;
    $('a.on', list)?.scrollIntoView({ block: 'nearest' });
  }
}

function toggle(key) {
  if (state.open.has(key)) state.open.delete(key); else state.open.add(key);
  render();
}

// ---------------------------------------------------------------------------
// the catalogue's cross-references
// ---------------------------------------------------------------------------

function indexCatalogue(cat) {
  cat.feat = new Map(cat.features.map((f) => [f.name, f]));
  cat.cls = new Map(cat.classifiers.map((c) => [c.name, c]));
  cat.clu = new Map(cat.clusters.map((c) => [c.name, c]));
  cat.act = new Map((cat.actions || []).map((a) => [a.name, a]));
  cat.featUsedBy = new Map();
  cat.clsUsedBy = new Map();
  for (const c of cat.classifiers) {
    c.refs = classifierRefs(cat, c);
    for (const r of c.refs.features) {
      if (!cat.featUsedBy.has(r.feature)) cat.featUsedBy.set(r.feature, new Set());
      cat.featUsedBy.get(r.feature).add(c.name);
    }
  }
  for (const k of cat.clusters) {
    for (const m of [...(k.members || []), ...(k.excludes || [])]) {
      if (!cat.clsUsedBy.has(m.classifier)) cat.clsUsedBy.set(m.classifier, new Set());
      cat.clsUsedBy.get(m.classifier).add(k.name);
    }
  }
}

// classifierRefs finds what a classifier reads: features, as {name} in its
// expressions or as plain selectors, and other classifiers, as {@name.modifier}.
function classifierRefs(cat, c) {
  const features = new Map(), classifiers = new Set();
  const feature = (selector) => {
    // A selector may end in a reducer (.p95) or name an instance; the rule it
    // belongs to is the longest dotted prefix that is a declared feature.
    let name = selector.replace(/\{.*$/, '');
    while (name && !cat.feat.has(name)) name = name.includes('.') ? name.slice(0, name.lastIndexOf('.')) : '';
    if (name && !features.has(selector)) features.set(selector, { selector, feature: name });
  };
  const expr = (s) => {
    for (const m of (s || '').matchAll(/\{(@?)([A-Za-z_][\w.\-]*)/g)) {
      if (!m[1]) feature(m[2]);
      else if (m[2].includes('.')) classifiers.add(m[2].slice(0, m[2].lastIndexOf('.')));
    }
  };
  expr(c.metric); expr(c.applies_when);
  (c.requires || []).forEach(feature);
  for (const g of c.groups || []) {
    [g.over, g.x, g.y, g.from].filter(Boolean).forEach(feature);
    (g.candidates || []).forEach((k) => feature(k.feature));
    (g.modifiers || []).forEach((m) => expr(m.when));
  }
  return { features: [...features.values()], classifiers: [...classifiers].filter((n) => cat.cls.has(n) && n !== c.name) };
}

// ---------------------------------------------------------------------------
// Analyse: stages #1 to #4 for one collection
// ---------------------------------------------------------------------------

async function analyse(force) {
  if (!state.dir.trim() || state.busy) return;
  const sameDir = state.an && state.an.dir === state.dir;
  state.busy = { since: Date.now() };
  state.error = null;
  if (!sameDir) { state.an = null; state.solve = null; state.prompt = null; state.open.clear(); }
  render();
  const tick = setInterval(() => {
    const t = $('#elapsed');
    if (t) t.textContent = Math.round((Date.now() - state.busy.since) / 1000) + ' s';
  }, 500);
  try {
    state.an = await api('/api/analyse', {
      dir: state.dir, db: state.db, force: !!force,
      options: sameDir && state.an ? state.an.selection.options : {},
    });
    try { localStorage.setItem('ash.dir', state.dir); localStorage.setItem('ash.db', state.db); } catch { /* private window */ }
  } catch (e) {
    state.error = e.message;
  } finally {
    clearInterval(tick);
    state.busy = null;
    render();
  }
}

function viewAnalyse(r) {
  const root = el('div');
  const meta = state.meta || { dbs: [] };
  root.append(el('form', { class: 'inputs', onsubmit: (e) => { e.preventDefault(); analyse(false); } },
    el('label', { class: 'grow' }, 'Attachments — one per line: pt-stalk captures, pmm-dumps, error logs, or a ticket folder',
      el('textarea', { rows: Math.min(6, Math.max(1, state.dir.split('\n').length)), placeholder: '/path/to/pt-stalk-capture\n/path/to/pmm-dump.tar.gz\n/path/to/mysqld.err', spellcheck: 'false',
        oninput: (e) => { state.dir = e.target.value; e.target.rows = Math.min(6, Math.max(1, e.target.value.split('\n').length)); },
        onkeydown: (e) => { if (e.key === 'Enter' && (e.ctrlKey || e.metaKey)) { e.preventDefault(); analyse(false); } } }, state.dir)),
    el('button', { type: 'button', onclick: () => browse(lastDir(state.dir) || '.') }, 'Browse…'),
    el('label', {}, 'History database',
      el('input', { value: state.db, list: 'dbs', spellcheck: 'false', oninput: (e) => { state.db = e.target.value; } }),
      el('datalist', { id: 'dbs' }, meta.dbs.map((d) => el('option', { value: d })))),
    el('button', { class: 'primary', disabled: !!state.busy }, 'Analyse'),
    state.an && el('button', { type: 'button', disabled: !!state.busy, onclick: () => analyse(true),
      title: 'Read the attachments and the rule packs again' }, 'Re-read')));

  if (state.busy) {
    root.append(el('div', { class: 'note' }, el('span', { class: 'spinner' }),
      'Running stages #1 to #3 — extracting features, classifying, placing in cluster space. ',
      el('span', { id: 'elapsed', class: 'muted' })));
  }
  if (state.error) root.append(el('div', { class: 'note err' }, state.error));
  const an = state.an;
  if (!an) {
    if (!state.busy) {
      root.append(el('div', { class: 'empty' },
        el('p', {}, 'Point ASH at a ticket\'s attachments: pt-stalk captures, pmm-dumps and MySQL error logs, ' +
          'one per line, or a folder or archive holding them. They may come from different moments. ASH extracts the ' +
          'features, classifies them, reads the attachments together, places the problem in cluster space and picks ' +
          'the stored tickets that could support a reply — or says that none can.'),
        el('p', {}, 'Nothing is stored: a new problem is a question, not a record.')));
    }
    return root;
  }

  const sel = an.selection, col = an.collection;
  const fact = (name) => (an.facts.find((f) => f.name === name) || {}).value;
  const cell = (k, v) => el('div', {}, el('div', { class: 'k' }, k), el('div', { class: 'v', title: typeof v === 'string' ? v : null }, v || '—'));
  root.append(el('div', { class: 'summary' },
    cell('Decision', decisionBadge(sel.decision)),
    cell('Host', fact('host')),
    cell('MySQL', fact('mysql version')),
    cell('Capture', (an.attachments || []).length > 1 ? `${an.attachments.length} attachments`
      : (an.attachments || [])[0]?.kind === 'error-log' ? 'an error log'
        : `${col.iterations.length} iteration(s), ${col.files} files`),
    cell('Trigger', col.trigger),
    cell('History', `${sel.corpus.tickets} ticket(s), ${sel.corpus.annotated} resolved`),
    cell('Obvious actions', actionCount(an.obvious_actions || [])),
    cell('Analysed', `${(an.took_ms / 1000).toFixed(1)} s${an.cached ? ' (cached)' : ''}`)));
  if ((an.attachments || []).length > 1 || (an.attachments || [])[0]?.kind !== 'pt-stalk') {
    root.append(attachmentsView(an.attachments || []));
  }
  for (const w of an.warnings || []) root.append(el('div', { class: 'note err' }, w));
  if (an.db_note) root.append(el('div', { class: 'note err' }, 'History: ' + an.db_note));
  if (an.summary) root.append(inShort(an.summary));

  const tab = r.a || 'clusters';
  const cutoff = sel.options.cluster_cutoff;
  const inProfile = an.clusters.filter((c) => c.degree >= cutoff).length;
  const tabLink = (id, label, count) => el('a', { href: '#/analyse/' + id, class: tab === id ? 'on' : '' },
    label, count != null && el('span', { class: 'count' }, count));
  root.append(el('div', { class: 'tabs' },
    tabLink('clusters', 'Clusters', inProfile),
    tabLink('map', 'Map'),
    tabLink('actions', 'Obvious actions', (an.obvious_actions || []).length),
    tabLink('tickets', 'Selected tickets', sel.selected.length),
    tabLink('classifiers', 'Classifiers', an.classifiers.length),
    tabLink('reply', 'Reply')));
  root.append({ map: tabMap, actions: tabActions, tickets: tabTickets, classifiers: tabClassifiers, reply: tabReply }[tab]?.(an) || tabClusters(an));
  return root;
}

// inShort is the analysis in a few lines: the areas the data points at, the
// figures behind each, what to do first and what the collection cannot
// support. It is built from the data alone, so it is there before any
// history or model is involved.
function inShort(s) {
  const open = (name) => () => { state.open.add('clu:' + name); go('analyse', 'clusters'); };
  const link = (r) => el('a', { href: 'javascript:void 0', onclick: open(r.cluster) }, r.title);
  const list = (rs) => rs.map((r, i) => [i ? '; ' : '', link(r), el('span', { class: 'muted' }, ' ' + pct(r.degree))]);
  const box = el('div', { class: 'in-short' }, el('h3', {}, 'In short', el('span', { class: 'muted' }, ' — from the data alone')));
  if (!s.problems.length) {
    box.append(el('p', { class: 'dim' }, 'No problem stands out: no symptom cluster reached the cut-off.'));
  } else {
    box.append(el('ol', {}, s.problems.map((p) => el('li', {},
      el('span', { class: 'tag area' }, p.area), ' ', el('strong', {}, link(p)), el('span', { class: 'muted' }, ' ' + pct(p.degree)),
      p.from && el('span', { class: 'tag', title: 'The attachment it was read from' }, 'in ' + p.from),
      (p.figures || []).length ? el('div', { class: 'figures mono' }, p.figures.join(' · ')) : null,
      (p.who || []).map((w) => el('div', { class: 'who mono' }, 'who: ', w)),
      (p.also || []).length ? el('div', { class: 'also' }, 'with ', list(p.also)) : null))));
    if (s.more) box.append(el('div', { class: 'muted' }, `and ${s.more} more area(s) — `, el('a', { href: '#/analyse/clusters' }, 'see the clusters')));
  }
  const line = (label, ...kids) => el('div', { class: 'line' }, el('span', { class: 'k' }, label), ' ', ...kids);
  if ((s.notes || []).length) box.append(line('Note', list(s.notes)));
  if ((s.risks || []).length) box.append(line('Risks', list(s.risks)));
  if ((s.urgent || []).length) {
    box.append(line('Do first', s.urgent.map((u, i) => [i ? '; ' : '', severityBadge(u.severity), ' ',
      el('a', { href: '#/analyse/actions' }, u.title)])));
  }
  for (const c of s.caveats || []) box.append(line('Limit', el('span', { class: 'dim' }, c)));
  return box;
}

function decisionBadge(decision) {
  const icon = { answerable: '✓', answerable_with_caveats: '!', declined: '×' }[decision] || '?';
  return el('span', { class: 'badge ' + decision }, el('span', { class: 'dot' }, icon), decision.replace(/_/g, ' '));
}

// --- obvious actions -------------------------------------------------------

const SEVERITY_ICON = { critical: '‼', high: '!', medium: '•', low: '·' };

function severityBadge(sev) {
  return el('span', { class: 'badge sev-' + sev }, el('span', { class: 'dot' }, SEVERITY_ICON[sev] || '?'), sev);
}

function actionCount(list) {
  if (!list.length) return 'none';
  const urgent = list.filter((a) => a.severity === 'critical' || a.severity === 'high').length;
  return `${list.length}${urgent ? `, ${urgent} urgent` : ''}`;
}

// tabActions lists what is worth doing whatever stage #4 decided: settings
// against good practice, and remedies one step from the evidence.
function tabActions(an) {
  const all = an.obvious_actions || [];
  const f = state.actFilter || (state.actFilter = { kind: '', label: '' });
  const list = all.filter((a) => (!f.kind || a.kind === f.kind) && (!f.label || (a.labels || []).includes(f.label)));
  const root = el('div');
  if (all.length) {
    const kinds = [...new Set(all.map((a) => a.kind))].sort();
    const labels = [...new Set(all.flatMap((a) => a.labels || []))].sort();
    const pick = (k, label, values, show) => el('label', {}, label, el('select', { onchange: (e) => { f[k] = e.target.value; render(); } },
      el('option', { value: '' }, 'all'), values.map((v) => el('option', { value: v, selected: f[k] === v }, show ? show(v) : v))));
    root.append(el('div', { class: 'row', style: 'margin:10px 0' }, pick('kind', 'Kind', kinds, kindLabel), pick('label', 'Label', labels),
      el('span', { class: 'muted' }, `${list.length} of ${all.length}`)));
  }
  root.append(el('p', { class: 'dim' }, 'Each of these is either against a rule applied to every server (a violation) or the one clear ' +
    'remedy for something this collection shows (a remedy). None depends on a precedent, so they hold even when stage #4 declines.'));
  if (!list.length) {
    root.append(el('p', { class: 'empty' }, 'No obvious action fired on this collection.'));
    return root;
  }
  for (const a of list) root.append(actionCard(a));
  return root;
}

const kindLabel = (k) => (k === 'rule_of_thumb' ? 'rule of thumb' : k);

function actionCard(a) {
  return el('div', { class: 'card action' + (a.kind === 'rule_of_thumb' ? ' thumb' : '') },
    el('h4', {}, severityBadge(a.severity), el('span', {}, a.title), el('span', { class: 'tag kind' }, kindLabel(a.kind)),
      a.capture && el('span', { class: 'tag', title: 'The capture it fired in' }, 'in ' + a.capture),
      el('a', { class: 'mono muted', href: '#/catalogue/actions/' + encodeURIComponent(a.name) }, a.name)),
    (a.labels || []).length ? el('div', {}, tags(a.labels)) : null,
    kvTable([['Do', a.do], ['Why', el('span', { class: 'dim' }, a.why)], ['Cost', a.cost],
      ['Source', a.source && el('a', { href: a.source, target: '_blank', rel: 'noopener noreferrer' }, a.source)]]),
    (a.evidence || []).length ? el('table', { class: 'kv evidence' }, el('tbody', {}, a.evidence.map((e) =>
      el('tr', {}, el('th', {}, evidenceLink(e.ref)), el('td', { class: 'mono' }, e.value))))) : null);
}

// actionsBanner sits at the top of the pages a reader lands on, so an
// obvious action is never only one tab away from being missed.
function actionsBanner(list) {
  if (!list.length) return null;
  const top = list.slice(0, 3);
  return el('div', { class: 'note actions-banner' },
    el('strong', {}, `${list.length} obvious action(s), whatever the diagnosis: `),
    top.map((a, i) => [i ? '; ' : '', severityBadge(a.severity), ' ', a.title]),
    list.length > top.length ? `; and ${list.length - top.length} more. ` : '. ',
    el('a', { href: '#/analyse/actions' }, 'See them all'));
}

function evidenceLink(ref) {
  if (!ref.startsWith('@')) {
    return el('a', { class: 'mono', href: 'javascript:void 0', onclick: () => openFeature(ref) }, ref);
  }
  let name = ref.slice(1);
  if (state.cat && !state.cat.cls.has(name)) name = name.replace(/\.[^.]+$/, '');
  return el('a', { class: 'mono', href: '#/analyse/classifiers', onclick: () => showClassifier(name) }, ref);
}

// --- stage #3 --------------------------------------------------------------

function tabClusters(an) {
  const root = el('div');
  const o = an.selection.options;
  const cutoff = o.cluster_cutoff;
  root.append(optionsForm(an));

  root.append(actionsBanner(an.obvious_actions || []));

  const symptoms = an.clusters.filter((c) => !c.context && c.degree > 0).sort((a, b) => b.degree - a.degree);
  const standing = an.clusters.filter((c) => c.context && c.degree >= cutoff).sort((a, b) => b.degree - a.degree);
  const above = symptoms.filter((c) => c.degree >= cutoff);
  const below = symptoms.filter((c) => c.degree < cutoff);

  root.append(el('h2', {}, `Symptom clusters (${an.selection.shape.replace(/_/g, ' ')})`));
  if (!above.length) {
    root.append(el('p', { class: 'dim' }, `No symptom cluster reached the ${pct(cutoff)} cut-off: the instance is not showing any shape ASH knows how to name.`));
  } else {
    root.append(clusterTable(cutoff, above));
  }
  if (standing.length) {
    root.append(el('h2', {}, 'Standing facts about this instance'),
      el('p', { class: 'dim' }, 'True of the configuration rather than of today. A fact is not a matter of degree, so these are kept apart from the symptoms they would otherwise outrank.'),
      clusterTable(cutoff, standing));
  }
  if (below.length) {
    root.append(el('details', { open: state.open.has('below'), ontoggle: (e) => {
      if (e.target.open) state.open.add('below'); else state.open.delete('below');
    } },
    el('summary', {}, `${below.length} cluster(s) scored below the cut-off`), clusterTable(cutoff, below)));
  }
  return root;
}

// --- the membership map ----------------------------------------------------

// tabMap draws the clusters this collection lands in beside the classifier
// modifiers they are built from, and for the cluster picked, recomputes its
// membership from those members alone: the score is not taken on trust, it
// is shown to follow from the evidence.
function tabMap(an) {
  const root = el('div');
  const cutoff = an.selection.options.cluster_cutoff;
  const symptoms = an.clusters.filter((c) => !c.context && c.degree > 0).sort((a, b) => b.degree - a.degree);
  const above = symptoms.filter((c) => c.degree >= cutoff);
  const shown = above.concat(symptoms.slice(above.length, Math.max(above.length, 12)),
    an.clusters.filter((c) => c.context && c.degree >= cutoff).sort((a, b) => b.degree - a.degree));
  root.append(el('p', { class: 'dim' }, 'Each cluster on the right is built from the classifier modifiers on the left. A line is ' +
    'thicker the more weight the member carries and stronger the more it held here; dashed lines argue against. ' +
    'Pick a cluster to see its score recomputed from its members.'));
  if (!shown.length) {
    root.append(el('p', { class: 'empty' }, 'No cluster scored above zero, so there is nothing to draw.'));
    return root;
  }
  if (!shown.some((c) => c.cluster === state.mapSel)) state.mapSel = shown[0].cluster;
  const sel = shown.find((c) => c.cluster === state.mapSel);
  const proof = proveMembership(sel, cutoff);
  root.append(el('div', { class: 'diagram-wrap' }, membershipMap(shown, cutoff, proof)));
  root.append(proofView(sel, proof, cutoff));
  return root;
}

const mapRole = (m, against) => (against ? 'against' : m.required ? 'required' : 'supporting');

function membershipMap(shown, cutoff, proof) {
  // Left: one node per member key, ordered by the clusters it feeds so the
  // lines cross as little as they can.
  const nodes = new Map();
  shown.forEach((c, ci) => {
    for (const [list, against] of [[c.members || [], false], [c.excluded || [], true]]) {
      for (const m of list) {
        const n = nodes.get(m.key) || { key: m.key, degree: m.degree, supported: m.supported, at: [] };
        n.at.push(ci);
        nodes.set(m.key, n);
      }
    }
  });
  const left = [...nodes.values()].map((n) => ({ ...n, bary: n.at.reduce((s, x) => s + x, 0) / n.at.length }))
    .sort((a, b) => a.bary - b.bary || a.key.localeCompare(b.key));
  const W = 980, top = 24, LW = 300, RX = 640, RW = 330;
  const H = top + Math.max(left.length * 26, shown.length * 46) + 8;
  const yL = (i) => top + (i + 0.5) * (H - top - 8) / left.length;
  const yR = (i) => top + (i + 0.5) * (H - top - 8) / shown.length;
  const svg = svgEl('svg', { viewBox: `0 0 ${W} ${H}`, class: 'diagram cmap', role: 'img',
    'aria-label': 'Clusters and the classifier modifiers they are built from' });
  svg.append(svgEl('text', { class: 'dg-head', x: 4, y: 14 }, 'CLASSIFIER MODIFIERS · μ'),
    svgEl('text', { class: 'dg-head', x: RX, y: 14 }, 'CLUSTERS · MEMBERSHIP'));
  const leftY = new Map(left.map((n, i) => [n.key, yL(i)]));

  // Edges first, so the nodes sit on top of them.
  const edges = svgEl('g');
  shown.forEach((c, ci) => {
    const on = c.cluster === proof.cluster;
    for (const [list, against] of [[c.members || [], false], [c.excluded || [], true]]) {
      for (const m of list) {
        const y1 = leftY.get(m.key), y2 = yR(ci), x1 = LW + 4, x2 = RX - 4, mx = (x1 + x2) / 2;
        const cls = ['dg-edge', against && 'against', !m.supported && 'unknown', !on && 'faint',
          on && proof.binding === m.key && 'binding'].filter(Boolean).join(' ');
        const term = against ? 1 - m.weight * m.degree : 1 - m.weight * (1 - m.degree);
        edges.append(svgEl('path', { class: cls, d: `M${x1},${y1} C${mx},${y1} ${mx},${y2} ${x2},${y2}`,
          'stroke-width': (0.75 + 3 * m.weight).toFixed(2),
          'stroke-opacity': on ? (m.supported ? 0.3 + 0.7 * m.degree : 0.5).toFixed(2) : 0.35 },
        svgEl('title', {}, `${m.key} → ${c.cluster}\n${mapRole(m, against)}, w ${fmt(m.weight)}` +
          (m.supported ? `, μ ${m.degree.toFixed(2)}, term ${term.toFixed(2)}` : ', not decided'))));
      }
    }
  });
  svg.append(edges);

  const fed = new Set([...(proof.membership.members || []), ...(proof.membership.excluded || [])].map((m) => m.key));
  left.forEach((n) => {
    const y = leftY.get(n.key), g = svgEl('g', { class: 'dg-node' + (fed.has(n.key) ? '' : ' off') });
    const alts = n.key.split('|'), cls = alts[0].slice(0, alts[0].lastIndexOf('.'));
    const label = cls + ' · ' + alts.map((a) => a.slice(a.lastIndexOf('.') + 1)).join('|');
    g.append(svgEl('rect', { x: 4, y: y - 10, width: LW, height: 20, rx: 4, class: n.supported ? '' : 'unknown' }),
      n.supported && svgEl('rect', { class: 'mu', x: 4, y: y - 10, width: Math.max(0, LW * n.degree), height: 20, rx: 4 }),
      svgEl('text', { class: 'mono' + (n.supported ? '' : ' muted'), x: 10, y: y + 4 }, fitText(label, LW - 52, 'mono')),
      svgEl('text', { class: 'mono dim', x: LW - 2, y: y + 4, 'text-anchor': 'end' }, n.supported ? n.degree.toFixed(2) : '—'),
      svgEl('title', {}, n.key + (n.supported ? ` = ${n.degree.toFixed(2)}` : ': not decided for this collection')));
    svg.append(g);
  });

  shown.forEach((c, ci) => {
    const y = yR(ci), on = c.cluster === proof.cluster, below = c.degree < cutoff;
    const g = svgEl('g', { class: 'dg-cluster pick' + (on ? ' on' : '') + (below ? ' below' : ''), tabindex: 0, role: 'button' });
    const bx = RX, bw = RW - 52, by = y + 5;
    g.append(svgEl('rect', { x: RX - 4, y: y - 19, width: RW + 4, height: 38, rx: 5 }),
      svgEl('text', { class: 'strong', x: RX + 2, y: y - 3 }, fitText(c.cluster.replace(/^cluster\./, '') + (c.context ? ' (fact)' : ''), RW - 60, 'strong')),
      svgEl('rect', { class: 'track', x: bx + 2, y: by, width: bw, height: 6, rx: 3 }),
      svgEl('rect', { class: 'fill', x: bx + 2, y: by, width: bw * c.degree, height: 6, rx: 3 }),
      svgEl('line', { class: 'cut', x1: bx + 2 + bw * cutoff, x2: bx + 2 + bw * cutoff, y1: by - 3, y2: by + 9 }),
      svgEl('text', { class: 'strong', x: RX + RW - 4, y: y + 5, 'text-anchor': 'end' }, pct(c.degree)),
      svgEl('title', {}, `${c.title}: ${pct(c.degree)}${c.vetoed ? ' — vetoed: ' + c.vetoed : ''}`));
    const pick = () => { state.mapSel = c.cluster; render(); };
    g.addEventListener('click', pick);
    g.addEventListener('keydown', (e) => { if (e.key === 'Enter' || e.key === ' ') { e.preventDefault(); pick(); } });
    svg.append(g);
  });
  return svg;
}

// proveMembership recomputes a cluster's degree from its members' degrees,
// weights and floors, the aggregate and the gate, independently of the code
// that produced it, and records each step.
function proveMembership(c, cutoff) {
  const agg = c.aggregate || 'weighted_min';
  const p = { cluster: c.cluster, membership: c, agg, rows: [], steps: [], binding: null };
  const members = (c.members || []).filter((m) => m.supported);
  for (const m of c.members || []) {
    const row = { m, role: mapRole(m, false) };
    if (m.supported) {
      row.term = agg === 'min' || agg === 'lukasiewicz' || agg === 'weighted_mean' ? m.degree : 1 - m.weight * (1 - m.degree);
      row.formula = agg === 'weighted_min' || agg === 'product'
        ? `1 − ${fmt(m.weight)}·(1 − ${m.degree.toFixed(2)})` : m.degree.toFixed(2);
    }
    p.rows.push(row);
  }
  // A required member below its floor, or not decided, vetoes the cluster.
  const veto = (c.members || []).find((m) => m.required && (!m.supported || m.degree < (m.min || 0.05)));
  if (veto || !members.length) {
    p.vetoed = veto
      ? (veto.supported ? `${veto.key} = ${veto.degree.toFixed(2)} is below its required ${fmt(veto.min || 0.05)}` : `${veto.key} could not be evaluated`)
      : 'none of the cluster\'s classifiers were decided';
    p.value = 0;
    p.ok = Math.abs(p.value - c.degree) < 1e-6;
    return p;
  }
  const terms = p.rows.filter((r) => r.term != null);
  let base;
  switch (agg) {
    case 'min': case 'weighted_min': base = Math.min(...terms.map((r) => r.term)); break;
    case 'product': base = terms.reduce((s, r) => s * r.term, 1); break;
    case 'lukasiewicz': base = Math.max(0, terms.reduce((s, r) => s + r.term, 0) - (terms.length - 1)); break;
    case 'weighted_mean': {
      const den = members.reduce((s, m) => s + m.weight, 0);
      base = den ? members.reduce((s, m) => s + m.weight * m.degree, 0) / den : 0;
      break;
    }
    default: base = NaN;
  }
  p.steps.push({ label: `${agg.replace(/_/g, ' ')}: ${AGG_TEXT[agg] || agg}`, value: base });
  let value = base;
  if (c.gate === 'soft') {
    let f = 1;
    for (const m of members.filter((m) => m.required)) {
      const floor = m.min || 0.05, full = Math.min(1, Math.max(0.5, floor + 0.25));
      f = Math.min(f, full <= floor ? 1 : Math.min(1, Math.max(0, (m.degree - floor) / (full - floor))));
    }
    value *= f;
    p.steps.push({ label: 'soft gate: required members ramp in from their floor', factor: f, value });
  }
  for (const m of (c.excluded || []).filter((m) => m.supported)) {
    const f = 1 - m.weight * m.degree;
    value *= f;
    p.steps.push({ label: `against ${m.key}: 1 − ${fmt(m.weight)}·${m.degree.toFixed(2)}`, factor: f, value });
  }
  p.value = Math.min(1, Math.max(0, value));
  p.ok = Math.abs(p.value - c.degree) < 1e-6;

  // For the aggregates that take a minimum, the member that set the score,
  // and what it would take to change it.
  if ((agg === 'weighted_min' || agg === 'min') && terms.length) {
    const sorted = [...terms].sort((a, b) => a.term - b.term);
    if (sorted[0].term < 1) {
      const b = sorted[0];
      p.binding = b.m.key;
      const rest = (sorted[1] ? sorted[1].term : 1) * (base > 0 ? p.value / base : 1);
      p.ceiling = rest;
      if (c.degree < cutoff && p.value > 0) {
        // The term the binding member would need for the score to reach the
        // cut-off, given everything else stays as it is.
        const need = cutoff * base / p.value;
        p.need = agg === 'min' ? need : 1 - (1 - need) / b.m.weight;
        p.reachable = rest >= cutoff && p.need <= 1;
      }
    }
  }
  return p;
}

function proofView(c, p, cutoff) {
  const box = el('div', { class: 'card proof' });
  box.append(el('h4', {}, el('span', {}, c.title), el('a', { class: 'mono muted', href: '#/catalogue/clusters/' + encodeURIComponent(c.cluster) }, c.cluster)));
  const verdict = p.ok
    ? el('span', { class: 'badge answerable' }, el('span', { class: 'dot' }, '✓'), `recomputed ${pct(p.value)} = reported ${pct(c.degree)}`)
    : el('span', { class: 'badge declined' }, el('span', { class: 'dot' }, '×'), `recomputed ${(p.value * 100).toFixed(1)}% ≠ reported ${(c.degree * 100).toFixed(1)}%`);
  box.append(el('p', {}, verdict, ' ', el('span', { class: 'dim' },
    c.degree >= cutoff ? `above the ${pct(cutoff)} cut-off` : `below the ${pct(cutoff)} cut-off`)));
  box.append(el('table', { class: 'inner proof-terms' },
    el('thead', {}, el('tr', {}, el('th', {}, 'Member'), el('th', {}, 'Role'), el('th', { class: 'num', style: 'text-transform:none' }, 'μ'),
      el('th', { class: 'num', style: 'text-transform:none' }, 'w'), el('th', {}, 'Term'), el('th', { class: 'num' }, ''))),
    el('tbody', {}, p.rows.map((r) => el('tr', { class: p.binding === r.m.key ? 'binding' : '' },
      el('td', { class: 'mono' }, r.m.key),
      el('td', {}, el('span', { class: 'tag' }, r.role), r.m.required ? el('span', { class: 'muted' }, ` ≥ ${fmt(r.m.min || 0.05)}`) : null),
      el('td', { class: 'num' }, r.m.supported ? r.m.degree.toFixed(2) : '—'),
      el('td', { class: 'num' }, fmt(r.m.weight)),
      el('td', { class: 'mono dim' }, r.m.supported ? r.formula : 'not decided — left out'),
      el('td', { class: 'num' }, r.term != null ? r.term.toFixed(2) : '', p.binding === r.m.key ? el('span', { class: 'tag binding' }, 'sets the score') : null))))));
  if (p.vetoed) {
    box.append(el('p', {}, el('strong', {}, 'Vetoed: '), p.vetoed, ' — so the membership is 0.'));
  } else {
    box.append(el('ol', { class: 'proof-steps' }, p.steps.map((s) => el('li', {},
      s.label, s.factor != null ? ` → × ${s.factor.toFixed(2)}` : '', el('span', { class: 'mono' }, ` = ${s.value.toFixed(3)}`)))));
  }
  if (p.binding) {
    const b = p.rows.find((r) => r.m.key === p.binding);
    const lines = [p.ceiling >= 1 - 1e-9
      ? `${p.binding} sets the score: with it fully present the cluster would score 100%.`
      : `${p.binding} sets the score: with it fully present the cluster would score at most ${pct(p.ceiling)}, held there by the next weakest member.`];
    if (p.need != null) {
      lines.push(p.reachable
        ? `To reach the cut-off it would have to rise from ${b.m.degree.toFixed(2)} to ${Math.max(0, p.need).toFixed(2)}.`
        : 'Raising it alone could not reach the cut-off: another member holds the score below it too.');
    }
    box.append(el('p', { class: 'dim' }, lines.join(' ')));
  }
  box.append(el('p', { class: 'muted' }, `Confidence ${pct(c.confidence)}: ${pct(c.support)} of the members' weight could be evaluated, ` +
    'times how well-sampled their classifiers were.'));
  box.append(whyBlock(c.cluster));
  return box;
}

// clusterTable lists memberships. stored is set for a stored ticket, whose
// classifiers are not the analysed problem's and so link to the catalogue.
function clusterTable(cutoff, rows, stored) {
  const body = el('tbody');
  for (const c of rows) {
    const key = (stored ? 'tclu:' : 'clu:') + c.cluster, open = state.open.has(key);
    body.append(el('tr', { class: 'click' + (c.degree < cutoff ? ' below' : ''), onclick: () => toggle(key) },
      el('td', { class: 'twist' }, open ? '▾' : '▸'),
      el('td', { class: 'name' }, c.cluster.replace(/^cluster\./, ''), el('small', {}, c.title),
        c.from && el('small', { class: 'muted' }, 'strongest in ' + c.from)),
      el('td', { style: 'width:26%' }, bar(c.degree, cutoff)),
      el('td', { class: 'num' }, pct(c.degree)),
      el('td', { class: 'num' }, pct(c.confidence)),
      el('td', { class: 'num' }, pct(c.support))));
    if (open) body.append(el('tr', { class: 'detail' }, el('td', { colspan: 6 }, clusterDetail(c, stored))));
  }
  return el('table', {}, el('thead', {}, el('tr', {},
    el('th'), el('th', {}, 'Cluster'), el('th', {}, 'Membership'), el('th', { class: 'num' }, ''),
    el('th', { class: 'num', title: 'How much of the cluster could be evaluated' }, 'Confidence'),
    el('th', { class: 'num', title: 'Share of member weight that was evaluated' }, 'Support'))), body);
}

function clusterDetail(c, stored) {
  const memberRows = (list) => el('table', { class: 'inner' }, el('tbody', {}, list.map((m) => {
    const alts = m.key.split('|');
    const cls = alts[0].slice(0, alts[0].lastIndexOf('.'));
    const mods = alts.map((a) => a.slice(a.lastIndexOf('.') + 1)).join(' | ');
    return el('tr', {},
      el('td', {}, stored ? catLink('classifiers', cls)
        : el('a', { class: 'chip', href: '#/analyse/classifiers', onclick: () => showClassifier(cls) }, cls), ' ', el('span', { class: 'mono' }, mods)),
      el('td', { style: 'width:160px' }, m.supported ? bar(m.degree) : el('span', { class: 'muted' }, 'not evaluated')),
      el('td', { class: 'num' }, m.supported ? pct(m.degree) : ''),
      el('td', { class: 'dim' }, [m.required && 'required', `weight ${fmt(m.weight)}`, m.reason].filter(Boolean).join(' · ')));
  })));
  return el('div', {},
    c.doc && el('p', {}, c.doc),
    c.vetoed && el('p', {}, el('strong', {}, 'Vetoed: '), c.vetoed),
    el('div', {}, tags(c.tags)),
    (c.members || []).length ? [el('h3', {}, 'Members'), memberRows(c.members)] : null,
    (c.excluded || []).length ? [el('h3', {}, 'Argues against'), memberRows(c.excluded)] : null,
    whyBlock(c.cluster, stored),
    el('p', {}, el('a', { href: '#/catalogue/clusters/' + encodeURIComponent(c.cluster) }, 'Definition')));
}

// ---------------------------------------------------------------------------
// Why a cluster matched: the evidence behind each member
// ---------------------------------------------------------------------------

state.why = state.why || {};

// whyBlock loads, on demand, the explanation of one cluster: for a collection
// under analysis, or for the stored ticket being viewed.
function whyBlock(cluster, stored) {
  const ticket = stored && state.ticket.doc && state.ticket.doc.run.Ticket;
  const key = (stored ? 'ticket:' + ticket : 'dir:' + (state.an && state.an.dir)) + ':' + cluster;
  const box = el('div', { class: 'why' });
  const cached = state.why[key];
  const show = (doc) => {
    box.replaceChildren(el('h3', {}, 'Why — the evidence behind each member'));
    if (doc.error) { box.append(el('div', { class: 'note err' }, doc.error)); return; }
    if (stored && !doc.evidence_recorded) {
      box.append(el('p', { class: 'dim' }, 'This ticket was stored before evidence was recorded. Re-store it to see the data behind each member.'));
    }
    box.append(renderExplanation(doc.explanation || doc));
  };
  if (cached) { show(cached); return box; }
  box.append(el('button', { onclick: async () => {
    box.replaceChildren(el('p', {}, el('span', { class: 'spinner' }), 'gathering the evidence…'));
    const url = stored
      ? `/api/ticket/explain?${histQuery()}&ticket=${encodeURIComponent(ticket)}&cluster=${encodeURIComponent(cluster)}`
      : `/api/explain?dir=${encodeURIComponent(state.an.dir)}&cluster=${encodeURIComponent(cluster)}`;
    try { state.why[key] = await api(url); } catch (e) { state.why[key] = { error: e.message }; }
    show(state.why[key]);
  } }, 'Show the evidence'));
  return box;
}

function memberLine(m) {
  const mods = m.modifiers.join(' | ');
  const deg = m.degree == null ? 'not decided for this capture'
    : m.role === 'required' ? `μ ${m.degree.toFixed(2)} — must reach ${fmt(m.min)}`
      : m.role === 'against' ? `μ ${m.degree.toFixed(2)}, w ${fmt(m.weight)} — scales the score by ${m.term.toFixed(2)}`
        : m.caps ? `μ ${m.degree.toFixed(2)}, w ${fmt(m.weight)} — caps the score at ${m.term.toFixed(2)}`
          : `μ ${m.degree.toFixed(2)}, w ${fmt(m.weight)}`;
  return el('h4', {}, el('span', { class: 'tag' }, m.role),
    el('a', { class: 'mono', href: '#/catalogue/classifiers/' + encodeURIComponent(m.classifier) }, m.classifier),
    el('span', {}, (m.role === 'against' ? 'is not ' : 'is ') + mods),
    el('span', { class: 'dim' }, deg),
    m.from && el('span', { class: 'tag', title: m.from_kind || '' }, 'from ' + m.from),
    m.binding && el('span', { class: 'tag binding' }, 'set the score'));
}

// ---------------------------------------------------------------------------
// A ticket's attachments, on one time axis
// ---------------------------------------------------------------------------

const KIND_LABEL = { 'pt-stalk': 'pt-stalk', 'pmm-dump': 'pmm-dump', 'error-log': 'error log' };

function spanText(a) {
  if (!a.from) return 'time span unknown';
  const f = (t) => t.replace('T', ' ').replace(/(Z|[+-]\d\d:\d\d)$/, '');
  const d = (Date.parse(a.to) - Date.parse(a.from)) / 1000;
  const len = d < 120 ? `${Math.round(d)} s` : d < 7200 ? `${Math.round(d / 60)} min` : d < 172800 ? `${(d / 3600).toFixed(1)} h` : `${Math.round(d / 86400)} days`;
  return `${f(a.from)} → ${f(a.to)} (${len})${a.zoned ? ' UTC' : ', zone not stated'}`;
}

// attachmentsView lists a ticket's attachments with their kinds and spans,
// and draws the spans on one axis: they are often from different moments,
// and which came first is part of the story.
function attachmentsView(list) {
  const box = el('div', { class: 'attachments' });
  box.append(el('table', { class: 'attach-list' }, list.map((a) => el('tr', {},
    el('td', {}, el('span', { class: 'tag' }, KIND_LABEL[a.kind] || a.kind)),
    el('td', { class: 'mono' }, a.name),
    el('td', { class: 'dim' }, spanText(a))))));
  const timed = list.filter((a) => a.from && a.to);
  if (timed.length < 2) return box;
  const t0 = Math.min(...timed.map((a) => Date.parse(a.from))), t1 = Math.max(...timed.map((a) => Date.parse(a.to)));
  const W = 720, L = 150, R = 10, row = 22, H = timed.length * row + 22;
  const X = (t) => L + ((t - t0) / (t1 - t0 || 1)) * (W - L - R);
  const svg = svgEl('svg', { viewBox: `0 0 ${W} ${H}`, class: 'timeline', role: 'img', 'aria-label': 'The attachments on one time axis' });
  timed.forEach((a, i) => {
    const y = i * row + 4, x = X(Date.parse(a.from)), w = Math.max(4, X(Date.parse(a.to)) - x);
    svg.append(svgEl('text', { class: 'axis', x: L - 8, y: y + 12, 'text-anchor': 'end' }, a.name.length > 22 ? '…' + a.name.slice(-21) : a.name),
      svgEl('rect', { class: 'span ' + a.kind, x, y, width: w, height: 14, rx: 3 }, svgEl('title', {}, `${a.name}: ${spanText(a)}`)));
  });
  const fmtT = (t) => new Date(t).toISOString().replace('T', ' ').slice(0, 16);
  svg.append(svgEl('text', { class: 'axis', x: L, y: H - 4 }, fmtT(t0)),
    svgEl('text', { class: 'axis', x: W - R, y: H - 4, 'text-anchor': 'end' }, fmtT(t1)));
  box.append(svg);
  if (timed.some((a) => !a.zoned)) {
    box.append(el('p', { class: 'muted' }, 'Spans whose zone is not stated (pt-stalk, 5.6 and older error logs) are placed as if they were UTC.'));
  }
  return box;
}

function renderExplanation(x) {
  const root = el('div', { class: 'explanation' });
  root.append(el('p', {}, el('strong', {}, `${pct(x.degree)} membership`),
    x.capture ? el('span', { class: 'dim' }, ` — in capture ${x.capture}`) : null,
    x.vetoed ? el('span', { class: 'dim' }, ` — vetoed: ${x.vetoed}`) : null));
  for (const m of x.members || []) {
    const card = el('div', { class: 'card why-member' + (m.binding ? ' binding' : '') }, memberLine(m));
    if (m.doc) card.append(el('p', { class: 'dim' }, m.doc));
    const ev = m.evidence;
    if (!ev) { card.append(el('p', { class: 'muted' }, 'No evidence recorded for this classifier.')); root.append(card); continue; }
    if (!ev.applicable) card.append(el('p', { class: 'dim' }, 'Does not apply: ' + ev.reason));
    else if (ev.unknown) card.append(el('p', { class: 'dim' }, 'Could not be decided: ' + ev.reason));
    for (const g of ev.groups || []) card.append(groupEvidence(ev, g, m.modifiers));
    root.append(card);
  }
  return root;
}

function groupEvidence(ev, g, mods) {
  const box = el('div', { class: 'why-group' });
  const wanted = (g.modifiers || []).filter((mm) => mods.includes(mm.name));
  const facts = [];
  if (g.value != null && (g.type === 'bands' || g.type === 'algo')) {
    facts.push(`${g.name}: ${fmt(g.value)} ${g.unit || ''} (${g.of || 'avg'} of the series)`);
  }
  for (const mm of wanted) {
    let t = `${mm.name} — ${mm.definition || ''}: μ ${mm.degree.toFixed(2)}`;
    if ((mm.windows || []).length) t += `, held in ${Math.round(mm.held * 100)}% of samples`;
    facts.push(t);
  }
  box.append(el('ul', { class: 'why-facts' }, facts.map((f) => el('li', {}, f))));
  if ((g.inputs || []).length) {
    box.append(el('p', { class: 'dim' }, 'Reads ', g.inputs.map((i, k) => [k ? ', ' : '', el('span', { class: 'mono' }, i.ref), ' = ', fmt(i.value)])));
    const quoted = g.inputs.filter((i) => (i.lines || []).length);
    if (quoted.length) {
      box.append(el('div', { class: 'log-lines' }, quoted.map((i) => [
        ...i.lines.map((l) => el('div', {}, el('span', { class: 'dim' }, `${l.file}:${l.line}${l.at ? ' · ' + l.at : ''}  `), el('code', {}, l.text))),
        i.matches > i.lines.length ? el('div', { class: 'muted' }, `${i.ref}: ${i.matches} matching lines in all`) : null])));
    }
  }
  if ((g.refs || []).length) {
    box.append(el('p', { class: 'dim' }, 'Built from ', g.refs.map((r) => catLink('classifiers', r))));
  }
  if ((ev.series || []).length > 1 && (g.type === 'bands' || g.type === 'algo')) {
    box.append(evidencePlot(ev, g, wanted));
  }
  return box;
}

// evidencePlot draws the series a verdict was made from, shading the
// stretches in which the member's condition held, with the band edges as
// dashed lines and the decisive samples marked.
function evidencePlot(ev, g, wanted) {
  const W = 720, H = 170, L = 56, R = 70, T = 10, B = 24;
  const pts = ev.series;
  const timed = pts.every((p) => p.t);
  const xOf = (p) => (timed ? p.t : p.i);
  const x0 = Math.min(...pts.map(xOf)), x1 = Math.max(...pts.map(xOf));
  // Reference lines stretch the axis only when they are near the data: a
  // band edge at 500 must not flatten a series that lives around 12.
  const dMin = Math.min(...pts.map((p) => p.v)), dMax = Math.max(...pts.map((p) => p.v));
  const span = Math.max(dMax - dMin, Math.abs(dMax) * 0.5, 1e-9);
  const near = (v) => v >= dMin - span && v <= dMax + span;
  const lines = (g.lines || []).filter((l) => near(l.v));
  const offScale = (g.lines || []).filter((l) => !near(l.v));
  const vals = pts.map((p) => p.v).concat(lines.map((l) => l.v));
  let y0 = Math.min(...vals), y1 = Math.max(...vals);
  if (y0 > 0 && y0 < (y1 - y0) * 2) y0 = 0;
  if (y1 === y0) { y1 = y0 + 1; }
  const X = (x) => L + ((x - x0) / (x1 - x0 || 1)) * (W - L - R);
  const Y = (y) => T + (1 - (y - y0) / (y1 - y0)) * (H - T - B);
  const step = pts.length > 1 ? (X(xOf(pts[pts.length - 1])) - X(xOf(pts[0]))) / (pts.length - 1) : 4;
  const root = svgEl('svg', { viewBox: `0 0 ${W} ${H}`, class: 'evplot', role: 'img',
    'aria-label': `${ev.classifier} ${g.name} over the capture` });
  // shaded windows first, under the line
  for (const mm of wanted) {
    for (const w of mm.windows || []) {
      const a = X(xOf(w.from)) - step / 2, b = X(xOf(w.to)) + step / 2;
      root.append(svgEl('rect', { class: 'win', x: Math.max(L, a), y: T, width: Math.max(3, Math.min(W - R, b) - Math.max(L, a)), height: H - T - B },
        svgEl('title', {}, `${mm.name} held ${label(w.from)}${w.to.i !== w.from.i ? '–' + label(w.to) : ''}, peak ${fmt(w.peak.v)}`)));
    }
  }
  for (let i = 0; i <= 3; i++) {
    const y = y0 + ((y1 - y0) * i) / 3;
    root.append(svgEl('line', { class: 'grid', x1: L, x2: W - R, y1: Y(y), y2: Y(y) }),
      svgEl('text', { class: 'axis', x: L - 6, y: Y(y) + 4, 'text-anchor': 'end' }, fmt(y)));
  }
  for (const l of lines) {
    root.append(svgEl('line', { class: 'ref', x1: L, x2: W - R, y1: Y(l.v), y2: Y(l.v) }),
      svgEl('text', { class: 'axis', x: W - R + 4, y: Y(l.v) + 4 }, l.label));
  }
  let d = '';
  pts.forEach((p, i) => { d += `${i ? 'L' : 'M'}${X(xOf(p)).toFixed(1)} ${Y(p.v).toFixed(1)}`; });
  root.append(svgEl('path', { class: 'line', d }));
  for (const mk of g.marks || []) {
    root.append(svgEl('circle', { class: 'mark', cx: X(xOf(mk.at)), cy: Y(mk.at.v), r: 4.5 },
      svgEl('title', {}, `${mk.label}: ${fmt(mk.at.v)} at ${label(mk.at)}`)),
    svgEl('text', { class: 'axis', x: X(xOf(mk.at)) + 7, y: Y(mk.at.v) - 6 }, mk.label));
  }
  root.append(svgEl('text', { class: 'axis', x: L, y: H - 6 }, label(pts[0])),
    svgEl('text', { class: 'axis', x: W - R, y: H - 6, 'text-anchor': 'end' }, label(pts[pts.length - 1])));
  function label(p) { return timed ? new Date(p.t).toLocaleTimeString('en-GB', { hour12: false }) : 'sample ' + p.i; }
  const legend = el('div', { class: 'muted ev-legend' }, el('span', { class: 'swatch win' }), ' where the member held',
    lines.length ? ' · dashed: band edges and the value judged' : '', (g.marks || []).length ? ' · dots: the decisive samples' : '',
    offScale.length ? ' · off scale: ' + offScale.map((l) => `${l.label} at ${fmt(l.v)}`).join(', ') : '');
  return el('div', { class: 'evplot-wrap' }, root, legend);
}

function showClassifier(name) {
  state.clsFilter = { q: name, pack: '', status: '' };
  state.open.add('cls:' + name);
}

function optionsForm(an) {
  const o = { ...an.selection.options };
  const apply = async (options) => {
    state.an.selection.options = options;
    await analyse(false);
  };
  const p = (key, label, title) => el('label', { title }, label,
    el('input', { type: 'number', min: 0, max: 100, step: 5, value: Math.round(o[key] * 100),
      onchange: (e) => { o[key] = (+e.target.value || 0) / 100; } }));
  const n = (key, label, title) => el('label', { title }, label,
    el('input', { type: 'number', min: 0, max: 50, step: 1, value: o[key], onchange: (e) => { o[key] = +e.target.value || 0; } }));
  const pick = (key, label, values) => el('label', {}, label,
    el('select', { onchange: (e) => { o[key] = e.target.value; } },
      values.map((v) => el('option', { value: v, selected: o[key] === v }, v))));
  return el('details', { open: state.open.has('opts'), ontoggle: (e) => {
    if (e.target.open) state.open.add('opts'); else state.open.delete('opts');
  } },
  el('summary', {}, `Cut-offs and operators: cluster ${pct(o.cluster_cutoff)}, ticket ${pct(o.ticket_cutoff)}, coverage ${pct(o.require_coverage)}, ${o.tnorm} / ${o.tconorm}`),
  el('form', { class: 'row tight', onsubmit: (e) => { e.preventDefault(); apply(o); } },
    p('cluster_cutoff', 'Cluster cut-off %', 'Membership below which a cluster is not acted on'),
    p('min_cluster_confidence', 'Min confidence %', 'Reject cluster matches resting on less evidence than this'),
    p('ticket_cutoff', 'Ticket cut-off %', 'Relevance a stored ticket needs to be selected'),
    p('require_coverage', 'Coverage %', "Share of the new problem's cluster mass the selection must account for"),
    n('min_tickets', 'Min tickets', 'Precedents wanted before a reply counts as well supported'),
    n('max_tickets', 'Max tickets', 'Cap on the selection'),
    pick('tnorm', 't-norm', ['min', 'product', 'lukasiewicz']),
    pick('tconorm', 't-conorm', ['max', 'probor', 'lukasiewicz']),
    el('button', { class: 'primary' }, 'Apply'),
    el('button', { type: 'button', onclick: () => apply({}) }, 'Defaults')));
}

// --- stage #4 --------------------------------------------------------------

function tabTickets(an) {
  const s = an.selection, root = el('div');
  const declined = s.decision === 'declined';
  root.append(el('div', { class: 'card' },
    el('h4', {}, decisionBadge(s.decision)),
    declined && el('div', { class: 'dave' }, 'I’m sorry Dave, I’m afraid I can’t do that.'),
    (s.reasons || []).length ? el('ul', {}, s.reasons.map((x) => el('li', {}, x))) : null,
    (s.caveats || []).length ? [el('h3', {}, 'Caveats that travel with any reply'), el('ul', {}, s.caveats.map((x) => el('li', {}, x)))] : null,
    declined && el('p', { class: 'dim' }, 'The analysis is complete and worth attaching: what is missing is a basis for a reply, not the data. This one needs Organic Intelligence.')));
  root.append(optionsForm(an));

  const cov = s.coverage.by_cluster || [];
  if (cov.length) {
    root.append(el('h2', {}, `Coverage of the new problem by the selected tickets: ${pct(s.coverage.overall)}`),
      el('table', {}, el('thead', {}, el('tr', {},
        el('th', {}, 'Cluster'), el('th', { class: 'num' }, 'New problem'), el('th', { class: 'num' }, 'Selected'),
        el('th', {}, 'Accounted for'), el('th', { class: 'num' }, ''), el('th', {}, 'By'))),
      el('tbody', {}, cov.map((c) => el('tr', {},
        el('td', { class: 'name' }, c.cluster.replace(/^cluster\./, '')),
        el('td', { class: 'num' }, pct(c.new)), el('td', { class: 'num' }, pct(c.union)),
        el('td', { style: 'width:20%' }, bar(c.covered)), el('td', { class: 'num' }, pct(c.covered)),
        el('td', { class: 'dim' }, (c.tickets || []).join(', ') || '—'))))));
  }

  if (s.selected.length) {
    root.append(el('h2', {}, `The Selected Tickets (${s.selected.length})`),
      el('p', { class: 'dim' }, 'Relevance is the overlap of the two cluster profiles in both directions, weighted by how distinctive each shared cluster is.'));
    s.selected.forEach((t, i) => root.append(ticketCard(t, i + 1)));
  }
  if ((s.rejected || []).length) {
    root.append(el('details', {}, el('summary', {}, `${s.rejected.length} ticket(s) considered and not selected`),
      el('table', {}, el('thead', {}, el('tr', {}, el('th', {}, 'Ticket'), el('th', { class: 'num' }, 'Relevance'), el('th', {}, 'Why not'))),
        el('tbody', {}, s.rejected.map((t) => el('tr', {},
          el('td', { class: 'name' }, t.ticket), el('td', { class: 'num' }, pct(t.relevance)), el('td', {}, t.rejected)))))));
  }
  return root;
}

function ticketCard(t, n) {
  const stat = (v, k) => el('div', {}, el('div', { class: 'v' }, v), el('div', { class: 'k' }, k));
  const list = (label, items) => (items || []).length
    ? el('p', {}, el('span', { class: 'dim' }, label + ' '), items.map((x) => el('span', { class: 'tag' }, x))) : null;
  return el('div', { class: 'card' },
    el('h4', {}, el('span', { class: 'muted' }, n + '.'), el('a', { class: 'mono', href: '#/tickets/' + encodeURIComponent(t.ticket), title: 'This ticket’s shape' }, t.ticket), t.hostname && el('span', { class: 'dim' }, t.hostname)),
    el('div', { class: 'stats' },
      stat(pct(t.relevance), 'relevance'),
      stat(pct(t.inclusion), 'of the new problem accounted for'),
      stat(pct(t.reverse_inclusion), 'of this ticket relevant here'),
      stat(pct(t.similarity), 'classifier similarity')),
    t.summary && el('p', {}, el('span', { class: 'dim' }, 'Summary: '), t.summary),
    el('p', {}, el('span', { class: 'dim' }, 'Resolution: '),
      t.resolution || el('span', { class: 'muted' }, `none recorded — ashx annotate -ticket ${t.ticket} -resolution "..."`)),
    (t.shared_clusters || []).length ? el('table', { class: 'inner' },
      el('thead', {}, el('tr', {}, el('th', {}, 'Shared cluster'), el('th', { class: 'num' }, 'New'), el('th', { class: 'num' }, 'Stored'),
        el('th', { class: 'num' }, 'Joint'), el('th', { class: 'num' }, 'Distinctiveness'))),
      el('tbody', {}, t.shared_clusters.map((c) => el('tr', {},
        el('td', { class: 'mono' }, c.cluster.replace(/^cluster\./, '')),
        el('td', { class: 'num' }, pct(c.new)), el('td', { class: 'num' }, pct(c.stored)),
        el('td', { class: 'num' }, pct(c.joint)), el('td', { class: 'num' }, c.distinctiveness.toFixed(2)))))) : null,
    list('Agrees on', t.agreements), list('Differs on', t.differences));
}

// --- stage #2 --------------------------------------------------------------

const outcome = (c) => (!c.applicable ? 'n/a' : c.unknown ? 'unknown' : 'decided');

function tabClassifiers(an) {
  const f = state.clsFilter, root = el('div');
  const packs = [...new Set(an.classifiers.map((c) => c.pack))].sort();
  const counts = { decided: 0, 'n/a': 0, unknown: 0 };
  an.classifiers.forEach((c) => counts[outcome(c)]++);
  const q = f.q.toLowerCase();
  const rows = an.classifiers.filter((c) =>
    (!f.pack || c.pack === f.pack) && (!f.status || outcome(c) === f.status) &&
    (!q || c.name.toLowerCase().includes(q) || (c.title || '').toLowerCase().includes(q) ||
      c.label.toLowerCase().includes(q) || (c.tags || []).some((t) => t.includes(q))));

  const set = (k) => (e) => { f[k] = e.target.value; refocus(e.target, render); };
  root.append(el('div', { class: 'row', style: 'margin:14px 0 6px' },
    el('label', {}, 'Search', el('input', { id: 'cls-q', value: f.q, placeholder: 'name, verdict or tag', oninput: set('q') })),
    el('label', {}, 'Pack', el('select', { onchange: set('pack') },
      el('option', { value: '' }, 'all'), packs.map((p) => el('option', { value: p, selected: f.pack === p }, p)))),
    el('label', {}, 'Outcome', el('select', { onchange: set('status') },
      el('option', { value: '' }, 'all'),
      Object.entries(counts).map(([k, n]) => el('option', { value: k, selected: f.status === k }, `${k} (${n})`)))),
    el('span', { class: 'muted' }, `${rows.length} of ${an.classifiers.length}`)));

  const body = el('tbody');
  for (const c of rows) {
    const key = 'cls:' + c.name, open = state.open.has(key), oc = outcome(c);
    const g0 = (c.groups || []).find((g) => g.value != null);
    body.append(el('tr', { class: 'click' + (oc === 'decided' ? '' : ' below'), onclick: () => toggle(key) },
      el('td', { class: 'twist' }, open ? '▾' : '▸'),
      el('td', { class: 'name' }, c.name, el('small', {}, c.title)),
      el('td', {}, c.label),
      el('td', { class: 'num' }, g0 ? `${fmt(g0.value)} ${g0.unit || c.unit || ''}` : ''),
      el('td', { class: 'num' }, oc === 'decided' ? pct(c.confidence) : '')));
    if (open) body.append(el('tr', { class: 'detail' }, el('td', { colspan: 5 }, classifierDetail(c))));
  }
  root.append(el('table', {}, el('thead', {}, el('tr', {},
    el('th'), el('th', {}, 'Classifier'), el('th', {}, 'Verdict'), el('th', { class: 'num' }, 'Value'), el('th', { class: 'num' }, 'Confidence'))), body));
  return root;
}

// refocus re-renders without losing the caret in a search box.
function refocus(input, fn) {
  const id = input.id, pos = input.selectionStart;
  fn();
  const again = id && document.getElementById(id);
  if (again) { again.focus(); try { again.setSelectionRange(pos, pos); } catch { /* not a text input */ } }
}

function classifierDetail(c) {
  const def = state.cat && state.cat.cls.get(c.name);
  const box = el('div', {});
  if (c.reason) box.append(el('p', {}, el('strong', {}, outcome(c) + ': '), c.reason));
  for (const g of c.groups || []) {
    box.append(el('h3', {}, g.name, g.value != null && el('span', { class: 'dim', style: 'text-transform:none;letter-spacing:0' }, ` — ${fmt(g.value)} ${g.unit || ''}`)));
    if (g.unknown) { box.append(el('p', { class: 'dim' }, 'unknown' + (g.reason ? ': ' + g.reason : ''))); continue; }
    const mods = (g.modifiers || []).filter((m) => m.degree > 0);
    const zero = (g.modifiers || []).filter((m) => !(m.degree > 0)).map((m) => m.name);
    box.append(el('table', { class: 'inner', style: 'max-width:520px' }, el('tbody', {}, mods.map((m) => el('tr', {},
      el('td', { class: 'mono' }, m.name), el('td', { style: 'width:200px' }, bar(m.degree)), el('td', { class: 'num' }, m.degree.toFixed(2)))))));
    if (zero.length) box.append(el('p', { class: 'muted' }, 'at zero: ' + zero.join(', ')));
    (g.evidence || []).forEach((e) => box.append(el('p', { class: 'dim' }, e)));
    const stats = Object.entries(g.statistics || {});
    if (stats.length) box.append(el('p', { class: 'mono dim' }, stats.map(([k, v]) => `${k}=${fmt(v)}`).join('  ')));
  }
  if (def && def.refs.features.length) {
    box.append(el('h3', {}, 'Features read'),
      el('div', {}, def.refs.features.map((r) => el('button', { class: 'chip', type: 'button', onclick: () => openFeature(r.selector) }, r.selector))));
  }
  if (def && def.refs.classifiers.length) {
    box.append(el('h3', {}, 'Classifiers read'),
      el('div', {}, def.refs.classifiers.map((n) => el('button', { class: 'chip', type: 'button', onclick: () => { showClassifier(n); render(); } }, n))));
  }
  box.append(el('p', {}, el('a', { href: '#/catalogue/classifiers/' + encodeURIComponent(c.name) }, 'Definition')));
  return box;
}

// --- stage #5 --------------------------------------------------------------

function solveBody() {
  const an = state.an, f = state.form;
  const body = { dir: an.dir, db: an.db, options: an.selection.options, ...f };
  body.max_steps = parseInt(f.max_steps, 10) || 0;
  return body;
}

function tabReply(an) {
  const cfg = (state.meta || {}).config || { providers: [], mcp_servers: [], solve: {} };
  const f = state.form, s = state.solve, root = el('div');
  const declined = an.selection.decision === 'declined';
  const bind = (k) => (e) => { f[k] = e.target.type === 'checkbox' ? e.target.checked : e.target.value; };
  const chosen = f.provider || cfg.solve.provider || cfg.default || '';
  const prov = cfg.providers.find((p) => p.name === chosen);

  if (cfg.error) root.append(el('div', { class: 'note err' }, 'Config: ' + cfg.error));
  if (!cfg.providers.length && !cfg.error) {
    root.append(el('div', { class: 'note' }, 'No model is configured. Write a config with ',
      el('code', {}, 'ashx config -example > ash.json'), ' and restart; the brief can still be previewed below.'));
  }
  if (declined) {
    root.append(el('div', { class: 'note' }, el('strong', {}, 'Stage #4 declined. '),
      'ASH will not ask a model for a reply it has no basis for. “Ask anyway” overrides that, and the brief will say plainly that there are no precedents.',
      (an.obvious_actions || []).length ? el('p', {}, `The ${an.obvious_actions.length} obvious action(s) do not depend on precedents and are reported either way.`) : null));
  }

  if ((state.auth && state.auth.servers || []).length) {
    root.append(el('h3', {}, 'Ticket server'), authPanel());
  }
  const canFetch = cfg.ticket_tool && cfg.mcp_servers.length;
  root.append(el('form', { style: 'margin-top:14px', onsubmit: (e) => { e.preventDefault(); solve(); } },
    el('div', { class: 'row' },
      el('label', {}, 'Ticket', el('input', { value: f.ticket, placeholder: 'CS0012345', oninput: bind('ticket') })),
      el('label', {}, 'Model', el('select', { onchange: bind('provider') },
        cfg.providers.map((p) => el('option', { value: p.name, selected: p.name === chosen },
          `${p.name} — ${p.model}${p.credentials ? '' : ' (no credentials)'}`)))),
      el('label', { title: 'How long the reply may be. Brief is about 250 words, terse about 120; obvious actions and precedent citations are kept at every length.' }, 'Length',
        el('select', { onchange: bind('brevity') },
          [['', `default (${cfg.solve.brevity || 'normal'})`], ['normal', 'normal'], ['brief', 'brief — about 250 words'], ['terse', 'terse — about 120 words']]
            .map(([v, label]) => el('option', { value: v, selected: (f.brevity || '') === v }, label)))),
      el('label', { title: 'Tool calls the model may make in this draft (questions to ASH and the ticket system). When they run out it is asked to finish with what it has.' }, 'Max tool calls',
        el('input', { type: 'number', min: 1, max: 100, style: 'width:6em', value: f.max_steps || '',
          placeholder: String(cfg.solve.max_steps || 24), oninput: bind('max_steps') })),
      cfg.mcp_servers.length ? el('label', { class: 'check', title: 'MCP servers: ' + cfg.mcp_servers.join(', ') },
        el('input', { type: 'checkbox', checked: f.tools || cfg.solve.allow_tools, disabled: !!cfg.solve.allow_tools, onchange: bind('tools') }),
        'Let the model call MCP tools') : null,
      declined && el('label', { class: 'check' },
        el('input', { type: 'checkbox', checked: f.anyway, onchange: bind('anyway') }), 'Ask anyway')),
    el('label', { style: 'margin-top:10px' },
      canFetch ? `What the customer reported (leave empty to fetch the ticket with ${cfg.ticket_tool})` : 'What the customer reported',
      el('textarea', { rows: 5, oninput: bind('ticket_text') }, f.ticket_text)),
    el('label', { style: 'margin-top:10px' }, 'A specific question to answer (optional)',
      el('input', { value: f.question, oninput: bind('question') })),
    el('div', { class: 'row', style: 'margin-top:12px' },
      s && s.running
        ? el('button', { type: 'button', onclick: () => s.abort.abort() }, 'Stop')
        : el('button', { class: 'primary', disabled: !prov }, 'Draft reply'),
      el('button', { type: 'button', onclick: showPrompt }, 'Preview the brief'),
      prov && !prov.credentials && el('span', { class: 'dim' }, `No credentials for ${prov.name}: set ${prov.key_env} and restart ashx serve.`))));

  if (state.prompt) {
    root.append(el('details', { open: true },
      el('summary', {}, 'What the model would be sent'),
      el('h3', {}, 'System'), el('pre', {}, state.prompt.system),
      el('h3', {}, 'Brief'), el('pre', {}, state.prompt.brief)));
  }
  if (s) root.append(solveOutput(s));
  return root;
}

async function showPrompt() {
  try {
    state.prompt = await api('/api/brief', solveBody());
  } catch (e) {
    state.prompt = { system: '', brief: 'error: ' + e.message };
  }
  render();
}

function solveOutput(s) {
  const box = el('div', {});
  box.append(el('div', { class: 'log' },
    s.log.map((l) => el('div', { class: l.kind }, l.text))));
  box.append(progressView(s));
  if (s.steps.length && !s.timeline.length) {
    box.append(el('details', {}, el('summary', {}, `${s.steps.length} tool call(s)`),
      s.steps.map((st) => el('div', { class: 'card' },
        el('h4', {}, el('span', { class: 'muted' }, st.n + '.'), el('span', { class: 'mono' }, st.tool),
          el('span', { class: 'dim' }, (st.duration / 1e9).toFixed(2) + ' s'), st.error && el('span', {}, '× ' + st.error)),
        el('pre', {}, st.input), el('pre', {}, (st.output || '').slice(0, 6000))))));
  }
  const r = s.result;
  if (!r) return box;
  if (r.kind === 'declined') {
    box.append(el('div', { class: 'card' }, el('h4', {}, decisionBadge('declined')),
      el('div', { class: 'dave' }, 'I’m sorry Dave, I’m afraid I can’t do that.'),
      el('p', {}, 'ASH analysed the collection but has no basis for a reply, so it has not asked a model to produce one.'),
      (r.reasons || []).length ? el('ul', {}, r.reasons.map((x) => el('li', {}, x))) : null,
      (r.symptoms || []).length ? [
        el('p', {}, 'The analysis itself is not empty — these shapes did match:'),
        el('ul', {}, r.symptoms.map((f) => el('li', {}, el('span', { class: 'mono' }, f.cluster), ` ${f.title} (${pct(f.degree)})`))),
        el('p', { class: 'dim' }, 'What is missing is a stored ticket resembling them closely enough to reason from. Store and annotate more tickets, or answer this one by hand.'),
      ] : null,
      (r.actions || []).length ? [
        el('p', {}, el('strong', {}, 'None of that stops these from being worth doing. '),
          'They rest on rules applied to every server, or on evidence one step from the fix, not on a precedent:'),
        r.actions.map(actionCard),
      ] : null));
  } else if (r.kind === 'refused') {
    box.append(el('div', { class: 'note err' }, el('strong', {}, 'The model declined to answer. '), r.text,
      el('p', { class: 'dim' }, 'A refusal is the model’s answer, not a fault to retry.')));
  } else if (r.kind === 'error') {
    box.append(el('div', { class: 'note err' }, r.text));
  } else if (r.kind === 'stopped') {
    box.append(el('div', { class: 'note' }, 'Stopped.'));
  } else {
    const basis = (r.precedents || []).map((p) => `${p.ticket} (${pct(p.relevance)})`).join(', ');
    box.append(el('div', { class: 'row', style: 'align-items:center;margin-top:14px' },
      decisionBadge(r.decision),
      el('span', { class: 'dim' }, basis ? 'based on ' + basis : 'no precedents'),
      el('button', { type: 'button', style: 'margin-left:auto', onclick: (e) => {
        navigator.clipboard.writeText(r.text).then(() => { e.target.textContent = 'Copied'; });
      } }, 'Copy')));
    if (r.truncated) {
      box.append(el('div', { class: 'note err' }, 'The model still wanted tools after its budget ran out: the answer below may be incomplete. ' +
        'Raise “Max tool calls” below, or solve.max_steps in ash.json.'));
    } else if (r.budget_used) {
      box.append(el('div', { class: 'note' }, `The model used its whole budget of ${(r.steps || []).length} tool calls and was asked to finish with what it had. ` +
        'The reply is complete, but may say what it could not check; raise “Max tool calls” for a deeper look.'));
    }
    if ((r.unresolved || []).length) {
      // The engineer is the last check: names the reply still has no basis
      // for after its revisions are listed above it, not hidden.
      box.append(el('div', { class: 'note err' },
        el('strong', {}, `After ${r.revisions || 0} revision(s) the reply still names rules it had no basis for. `),
        'Verify these before sending it:',
        el('ul', {}, r.unresolved.map((p) => el('li', {}, el('span', { class: 'mono' }, p.name), ': ', p.detail)))));
    } else if (r.revisions) {
      box.append(el('div', { class: 'note' }, `ASH sent the draft back ${r.revisions} time(s) for rule names it had no basis for; this is the revised reply.`));
    }
    if (r.thinking) box.append(el('details', {}, el('summary', {}, 'Reasoning summary'), el('pre', {}, r.thinking)));
    box.append(markdown(r.text || ''));
    const required = (state.an && state.an.obvious_actions) || [];
    if (required.length) {
      // The model was told to carry every one of these; listing them here lets
      // the engineer check that it did before sending the reply.
      box.append(el('details', {}, el('summary', {}, `The ${required.length} obvious action(s) this reply must include`),
        el('ul', {}, required.map((a) => el('li', {}, severityBadge(a.severity), ' ', a.title, ' ',
          el('a', { class: 'mono muted', href: '#/analyse/actions' }, a.name))))));
    }
    const u = r.usage || {};
    box.append(el('p', { class: 'muted' }, `${r.provider}/${r.model}: ${u.input_tokens ?? u.InputTokens ?? '?'} in, ${u.output_tokens ?? u.OutputTokens ?? '?'} out` +
      (r.stop ? `, stop: ${r.stop}` : '')));
  }
  return box;
}

async function solve() {
  const s = state.solve = { running: true, log: [], steps: [], timeline: [], calls: {}, progress: null,
    started: Date.now(), result: null, abort: new AbortController() };
  render();
  // While it runs, the elapsed time ticks.
  const tick = setInterval(() => { if (s.running && state.solve === s) render(); }, 1000);
  const on = (event, data) => {
    if (event === 'status') s.log.push({ kind: '', text: data.text });
    else if (event === 'warning') s.log.push({ kind: 'warn', text: data.text });
    else if (event === 'step') s.steps.push(data);
    else if (event === 'progress') {
      s.progress = data;
      if (data.kind === 'call') {
        const item = { kind: 'call', n: data.step.n, tool: data.step.tool, input: data.step.input, question: data.question, at: Date.now() };
        s.calls[item.n] = item;
        s.timeline.push(item);
      } else if (data.kind === 'result') {
        const item = s.calls[data.step.n];
        if (item) Object.assign(item, { done: true, output: data.step.output, error: data.step.error, duration: data.step.duration });
      } else {
        s.timeline.push({ kind: data.kind, turn: data.turn, text: data.text, at: Date.now() });
      }
    }
    else if (event === 'reply') s.result = { kind: 'reply', ...data };
    else if (event === 'declined') s.result = { kind: 'declined', ...data };
    else if (event === 'refused' || event === 'error') s.result = { kind: event, text: data.text };
    render();
  };
  try {
    const r = await fetch('/api/solve', {
      method: 'POST', headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify(solveBody()), signal: s.abort.signal,
    });
    if (!r.ok) throw new Error((await r.text()).trim() || r.statusText);
    const reader = r.body.getReader(), dec = new TextDecoder();
    let buf = '';
    for (;;) {
      const { done, value } = await reader.read();
      if (done) break;
      buf += dec.decode(value, { stream: true });
      let cut;
      while ((cut = buf.indexOf('\n\n')) >= 0) {
        const block = buf.slice(0, cut);
        buf = buf.slice(cut + 2);
        const event = (/^event: (.*)$/m.exec(block) || [])[1];
        const data = (/^data: (.*)$/m.exec(block) || [])[1];
        if (event && data) on(event, JSON.parse(data));
      }
    }
    if (!s.result) s.result = { kind: 'error', text: 'The connection closed before a reply arrived.' };
  } catch (e) {
    s.result = s.abort.signal.aborted ? { kind: 'stopped' } : { kind: 'error', text: e.message };
  } finally {
    clearInterval(tick);
    s.running = false;
    s.finished = Date.now();
    render();
  }
}

// progressView is the live account of a draft: where the run is, and every
// question the model asked -- of ASH, of the ticket system -- with its answer.
function progressView(s) {
  const p = s.progress;
  const secs = Math.round(((s.finished || Date.now()) - s.started) / 1000);
  const last = s.timeline[s.timeline.length - 1];
  let now = '';
  if (s.running) {
    now = last && last.kind === 'call' && !last.done ? `waiting for ASH: ${last.question}`
      : p ? 'waiting for the model…' : 'preparing…';
  }
  const box = el('div', { class: 'progress-view' });
  box.append(el('div', { class: 'progress-head' },
    s.running && el('span', { class: 'spinner' }),
    el('strong', {}, p ? `Turn ${p.turn}` : 'Starting'),
    p && el('span', { class: 'dim' }, ` · ${p.calls} of ${p.max_steps} tool calls`),
    el('span', { class: 'dim' }, ` · ${secs} s`),
    now && el('span', { class: 'muted' }, ' — ' + now)));
  const questions = s.timeline.filter((i) => i.kind === 'call');
  if (!s.timeline.length) return box;
  box.append(el('ol', { class: 'timeline' }, s.timeline.map((i) => {
    switch (i.kind) {
      case 'turn':
        return i.turn > 1 ? el('li', { class: 'tl-turn' }, `turn ${i.turn}`) : null;
      case 'text':
        return el('li', { class: 'tl-text' }, el('span', { class: 'tag' }, 'model'), el('div', { class: 'said' }, i.text.trim()));
      case 'thinking':
        return el('li', { class: 'tl-text' }, el('details', {}, el('summary', { class: 'dim' }, 'reasoning summary'), el('div', { class: 'said' }, i.text.trim())));
      case 'call':
        return el('li', { class: 'tl-call' + (i.error ? ' failed' : '') },
          el('div', {}, i.done ? el('span', { class: i.error ? 'bad' : 'ok' }, i.error ? '×' : '✓') : el('span', { class: 'spinner' }),
            el('span', {}, ' ' + i.n + '. '), el('span', {}, i.question || i.tool),
            i.done && el('span', { class: 'dim' }, ' — ' + (i.duration / 1e9).toFixed(1) + ' s')),
          el('details', {}, el('summary', { class: 'dim' }, i.done ? (i.error ? 'error and request' : 'answer and request') : 'request'),
            el('div', { class: 'dim' }, el('span', { class: 'mono' }, i.tool)),
            el('pre', {}, i.input),
            i.done && el('pre', {}, (i.error ? i.error : (i.output || '')).slice(0, 6000))));
      default:
        return null;
    }
  })));
  if (!s.running && questions.length) {
    box.append(el('p', { class: 'muted' }, `${questions.length} question(s) asked in ${secs} s.`));
  }
  return box;
}

// ---------------------------------------------------------------------------
// dialogs: one feature of the analysed collection, and the directory picker
// ---------------------------------------------------------------------------

function dialog(title, body) {
  const d = $('#dialog');
  d.replaceChildren(
    el('div', { class: 'dlg-head' }, el('span', { class: 'mono' }, title), el('button', { onclick: () => d.close() }, 'Close')),
    el('div', { class: 'dlg-body' }, body));
  if (!d.open) d.showModal();
  return d;
}

async function openFeature(selector) {
  if (!state.an) return;
  dialog(selector, el('p', {}, el('span', { class: 'spinner' }), 'reading…'));
  let doc;
  try {
    doc = await api(`/api/feature?dir=${encodeURIComponent(state.an.dir)}&select=${encodeURIComponent(selector)}`);
  } catch (e) {
    dialog(selector, el('div', { class: 'note err' }, e.message));
    return;
  }
  const body = el('div');
  const rule = state.cat && doc.values[0] && state.cat.feat.get(doc.values[0].name);
  if (rule && rule.doc) body.append(el('p', { class: 'dim' }, rule.doc));
  if (doc.total > doc.values.length) body.append(el('p', { class: 'muted' }, `Showing ${doc.values.length} of ${doc.total} instances.`));
  if (!doc.values.length) body.append(el('p', { class: 'dim' }, 'Nothing resolved for this selector.'));
  for (const v of doc.values) {
    const title = v.instance ? `${v.name}{${v.instance}}` : v.name;
    if (doc.values.length > 1 || v.instance) body.append(el('h3', { style: 'text-transform:none;letter-spacing:0' }, el('span', { class: 'mono' }, title)));
    if (v.missing) {
      body.append(el('p', { class: 'dim' }, 'Not in this collection' + (v.note ? ': ' + v.note : '.')));
    } else if (v.type === 'timeseries' && (v.points || []).length > 1) {
      body.append(chart(v), statLine(v));
    } else {
      const shown = Array.isArray(v.value) ? v.value.join(', ') : v.value == null && v.stats ? fmt(v.stats.last) : String(v.value);
      body.append(el('p', {}, el('strong', { class: 'mono' }, shown), ' ', el('span', { class: 'dim' }, v.unit || '')));
    }
    if (v.source) body.append(el('p', { class: 'muted' }, 'from ' + v.source));
  }
  if (rule) body.append(el('p', {}, el('a', { href: '#/catalogue/features/' + encodeURIComponent(rule.name), onclick: () => $('#dialog').close() }, 'Definition')));
  dialog(selector, body);
}

function statLine(v) {
  const s = v.stats || {};
  return el('div', { class: 'statline' },
    ['avg', 'min', 'max', 'p95', 'last', 'stddev'].filter((k) => s[k] != null).map((k) => el('span', {}, k + ' ', el('b', {}, fmt(s[k])))),
    s.slope != null && el('span', {}, 'slope ', el('b', {}, fmt(s.slope) + '/s')),
    el('span', {}, `${v.n} samples${v.unit ? ', ' + v.unit : ''}`),
    v.shown === 'rate' && el('span', { class: 'tag', title: 'A cumulative counter: its raw value only says how much since the server started, so it is shown as its per-second rate, with restarts and FLUSH STATUS taken out.' }, 'rate of a counter'));
}

// chart draws one time-series: a single line on one axis, with a crosshair
// and a tooltip. The series is named by the heading above it, so there is no
// legend; the samples are also listed as a table underneath.
function chart(v) {
  const NS = 'http://www.w3.org/2000/svg';
  const svg = (tag, attrs, text) => {
    const n = document.createElementNS(NS, tag);
    for (const [k, val] of Object.entries(attrs || {})) n.setAttribute(k, val);
    if (text != null) n.textContent = text;
    return n;
  };
  const W = 720, H = 200, L = 56, R = 12, T = 10, B = 24;
  const pts = v.points.filter((p) => p[1] != null);
  const xs = v.points.map((p) => p[0]);
  const x0 = Math.min(...xs), x1 = Math.max(...xs);
  let y0 = Math.min(...pts.map((p) => p[1])), y1 = Math.max(...pts.map((p) => p[1]));
  if (y0 > 0 && y0 < (y1 - y0) * 2) y0 = 0;          // start at zero unless that flattens the line
  if (y1 === y0) { y1 = y0 + 1; y0 = y0 - (y0 > 0 ? Math.min(1, y0) : 1); }
  const X = (x) => L + ((x - x0) / (x1 - x0 || 1)) * (W - L - R);
  const Y = (y) => T + (1 - (y - y0) / (y1 - y0)) * (H - T - B);
  const start = v.start ? new Date(v.start).getTime() : null;
  const xLabel = (x) => (start != null
    ? new Date(start + x * 1000).toLocaleTimeString('en-GB', { hour12: false })
    : '+' + Math.round(x) + ' s');

  const root = svg('svg', { viewBox: `0 0 ${W} ${H}`, role: 'img', 'aria-label': `${v.name} over time` });
  for (let i = 0; i <= 3; i++) {
    const y = y0 + ((y1 - y0) * i) / 3;
    root.append(svg('line', { class: 'grid', x1: L, x2: W - R, y1: Y(y), y2: Y(y) }),
      svg('text', { class: 'axis', x: L - 6, y: Y(y) + 4, 'text-anchor': 'end' }, fmt(y)));
  }
  root.append(svg('text', { class: 'axis', x: L, y: H - 6 }, xLabel(x0)),
    svg('text', { class: 'axis', x: W - R, y: H - 6, 'text-anchor': 'end' }, xLabel(x1)));
  let d = '', pen = false;
  for (const p of v.points) {
    if (p[1] == null) { pen = false; continue; }
    d += `${pen ? 'L' : 'M'}${X(p[0]).toFixed(1)} ${Y(p[1]).toFixed(1)}`;
    pen = true;
  }
  root.append(svg('path', { class: 'line', d }));
  const cross = svg('line', { class: 'cross', y1: T, y2: H - B, visibility: 'hidden' });
  const dot = svg('circle', { class: 'pt', r: 4, visibility: 'hidden' });
  root.append(cross, dot);

  const tip = el('div', { class: 'tip', style: 'display:none' });
  const box = el('div', { class: 'chart' }, root, tip);
  const hide = () => { tip.style.display = 'none'; cross.setAttribute('visibility', 'hidden'); dot.setAttribute('visibility', 'hidden'); };
  root.addEventListener('mouseleave', hide);
  root.addEventListener('mousemove', (e) => {
    const rect = root.getBoundingClientRect();
    const x = x0 + (((e.clientX - rect.left) / rect.width) * W - L) / (W - L - R) * (x1 - x0);
    let best = null;
    for (const p of pts) if (!best || Math.abs(p[0] - x) < Math.abs(best[0] - x)) best = p;
    if (!best) return hide();
    cross.setAttribute('x1', X(best[0])); cross.setAttribute('x2', X(best[0])); cross.setAttribute('visibility', 'visible');
    dot.setAttribute('cx', X(best[0])); dot.setAttribute('cy', Y(best[1])); dot.setAttribute('visibility', 'visible');
    tip.replaceChildren(el('strong', {}, fmt(best[1]) + (v.unit ? ' ' + v.unit : '')), el('span', { class: 'muted' }, '  ' + xLabel(best[0])));
    tip.style.display = '';
    tip.style.left = (X(best[0]) / W) * rect.width + 'px';
    tip.style.top = (Y(best[1]) / H) * rect.height + 'px';
  });
  return el('div', {}, box, el('details', {}, el('summary', {}, 'Samples as a table'),
    el('table', { class: 'inner', style: 'max-width:320px' },
      el('thead', {}, el('tr', {}, el('th', {}, 'Time'), el('th', { class: 'num' }, v.unit || 'Value'))),
      el('tbody', {}, v.points.slice(0, 600).map((p) => el('tr', {}, el('td', {}, xLabel(p[0])), el('td', { class: 'num' }, p[1] == null ? '—' : fmt(p[1]))))))));
}

// lastDir is where the browser opens: the folder of the last input given.
function lastDir(inputs) {
  const last = inputs.split('\n').map((x) => x.trim()).filter(Boolean).pop() || '';
  return /\.(err|log|gz|tgz|tar|zip|bz2|txt)$/i.test(last) ? last.replace(/\/[^/]*$/, '') || '/' : last;
}

// browse lists a folder to pick attachments from. Without a target it feeds
// the Analyse page; with one (the Tickets page's add form) it only adds the
// picked path to that target's list.
async function browse(path, target) {
  let doc;
  try {
    doc = await api('/api/browse?path=' + encodeURIComponent(path));
  } catch (e) {
    if (path !== '.') return browse('.', target);
    dialog('Browse', el('div', { class: 'note err' }, e.message));
    return;
  }
  // Analyse replaces the inputs with this one and runs; Add appends it, so a
  // ticket's attachments can be gathered from several places.
  const use = (p) => { state.dir = p; $('#dialog').close(); go('analyse'); analyse(false); };
  const add = target ? (p) => { target(p); $('#dialog').close(); render(); } : (p) => {
    const lines = state.dir.split('\n').map((x) => x.trim()).filter(Boolean);
    if (!lines.includes(p)) lines.push(p);
    state.dir = lines.join('\n');
    $('#dialog').close(); go('analyse'); render();
  };
  const actions = (full) => [
    el('button', { onclick: (e) => { e.stopPropagation(); add(full); } }, 'Add'),
    !target && el('button', { onclick: (e) => { e.stopPropagation(); use(full); } }, 'Analyse')];
  const join = (name) => doc.path.replace(/\/$/, '') + '/' + name;
  const body = el('div', { class: 'browse' },
    el('div', { class: 'row', style: 'margin-bottom:8px;align-items:center' },
      el('button', { class: target ? 'primary' : '', onclick: () => add(doc.path) }, 'Add this folder'),
      !target && el('button', { class: doc.collection ? 'primary' : '', onclick: () => use(doc.path) }, 'Analyse this folder'),
      doc.collection ? el('span', { class: 'dim' }, 'an attachment itself')
        : el('span', { class: 'muted' }, 'attachments below it are found too')),
    doc.parent !== doc.path && el('a', { onclick: () => browse(doc.parent, target) }, el('span', { class: 'mono' }, '..')),
    doc.dirs.map((d) => el('a', { onclick: () => browse(join(d.name), target) }, el('span', { class: 'mono' }, d.name + '/'),
      d.collection && el('span', { class: 'tag' }, KIND_LABEL[d.kind] || 'collection'),
      d.collection && actions(join(d.name)))),
    (doc.archives || []).map((name) => el('a', { onclick: () => add(join(name)) }, el('span', { class: 'mono' }, name),
      el('span', { class: 'tag' }, 'archive'), actions(join(name)))),
    (doc.logs || []).map((name) => el('a', { onclick: () => add(join(name)) }, el('span', { class: 'mono' }, name),
      el('span', { class: 'tag' }, 'log'), actions(join(name)))),
    !doc.dirs.length && !(doc.archives || []).length && !(doc.logs || []).length && el('p', { class: 'muted' }, 'No folders, archives or logs.'));
  dialog(doc.path, body);
}

// ---------------------------------------------------------------------------
// Tickets: the shape of every stored ticket
// ---------------------------------------------------------------------------
//
// A ticket's shape is its position in cluster space, which is what stage #4
// compares a new problem against. The heat map puts every stored ticket's
// shape side by side -- and the analysed problem's, when there is one -- so
// what the history can support is visible before anything is asked of it.

const SHAPES = {
  single_cluster: 'one cluster at 70% or more',
  multi_cluster: 'two or more clusters at 70% or more — a normal outcome, not a sign the clustering is wrong',
  diffuse: 'nothing at 70%, something above the cut-off: a precedent may explain only part of it',
  none: 'no cluster reached the cut-off',
};

// shapeOf is selection.shapeOf, for the analysed problem at this page's cut-off.
function shapeOf(clusters, cut, minConf) {
  const profile = clusters.filter((c) => c.degree >= cut && c.confidence >= minConf);
  if (!profile.length) return 'none';
  const strong = profile.filter((c) => c.degree >= 0.7).length;
  return strong >= 2 ? 'multi_cluster' : strong === 1 ? 'single_cluster' : 'diffuse';
}

// load fetches into one of the state slots, dropping a reply that a newer
// request has overtaken.
async function load(slot, url) {
  const s = state[slot];
  Object.assign(s, { key: url, loading: true, error: null });
  let doc = null, error = null;
  try { doc = await api(url); } catch (e) { error = e.message; }
  if (s.key !== url) return;
  Object.assign(s, { loading: false, doc, error });
  render();
}

const histQuery = () => `db=${encodeURIComponent(state.db)}&cutoff=${state.shapes.cutoff}`;

// heat colours a cell: one hue whose strength is the degree, blue in the
// profile and grey below the cut-off -- the same rule as the membership bars.
const heat = (d, inProfile) => (d > 0
  ? `background:color-mix(in oklab, var(${inProfile ? '--series' : '--muted'}) ${Math.round(12 + d * 88)}%, var(--surface-2))`
  : '');

// The Tickets page lists the history by what each ticket is -- its traits:
// PXC, replica, IO-bound, slow storage... -- with counts that filter the
// list, and its strongest problems. The cluster matrix (every ticket against
// every cluster) is still there, behind a switch: with hundreds of tickets
// and clusters it is for looking up one column, not for reading.
function viewTickets(r) {
  const root = el('div'), h = state.hist, meta = state.meta || { dbs: [] };
  const url = '/api/tickets?' + histQuery();
  if (h.key !== url) load('hist', url);
  const reload = () => { state.hist.key = ''; state.ticket.key = ''; render(); };
  const tv = state.tv || (state.tv = { q: '', traits: new Set(), sort: 'collected', desc: true, matrix: false, add: false });

  root.append(el('form', { class: 'inputs', onsubmit: (e) => { e.preventDefault(); reload(); } },
    el('label', {}, 'History database',
      el('input', { value: state.db, list: 'dbs', spellcheck: 'false', onchange: (e) => { state.db = e.target.value; render(); } }),
      el('datalist', { id: 'dbs' }, meta.dbs.map((d) => el('option', { value: d })))),
    el('button', {}, 'Reload'),
    el('button', { type: 'button', class: tv.add ? '' : 'primary', onclick: () => { tv.add = !tv.add; render(); } },
      tv.add ? 'Close' : '+ Add a ticket')));
  if (tv.add) root.append(addTicketForm(reload));

  if (r.a) {
    root.append(el('p', {}, el('a', { href: '#/tickets' }, '← all tickets')), ticketShape(r.a));
    return root;
  }
  if (h.error) {
    root.append(el('div', { class: 'note err' }, h.error,
      /does not exist/.test(h.error) ? ' — add a ticket to create it.' : ''));
    return root;
  }
  if (!h.doc) { root.append(el('div', { class: 'note' }, el('span', { class: 'spinner' }), 'reading the stored tickets…')); return root; }
  const doc = h.doc;
  if (!doc.tickets.length) {
    root.append(el('div', { class: 'empty' }, el('p', {}, `No tickets are stored in ${doc.db} yet.`),
      el('p', {}, 'Add one with ', el('strong', {}, '+ Add a ticket'), ' above, or ', el('code', {}, 'ashx store -ticket <id> <attachments> -db ' + doc.db), '.')));
    return root;
  }

  const traitOf = new Map(doc.traits.map((t) => [t.key, t]));
  const q = tv.q.trim().toLowerCase();
  const shown = doc.tickets.filter((t) => [...tv.traits].every((k) => t.traits.includes(k)) &&
    (!q || [t.ticket, t.hostname, t.summary, t.resolution, t.mysql_version, ...t.problems.map((p) => p.title)]
      .some((x) => (x || '').toLowerCase().includes(q))));

  // Shown for a while: the list reloads after a removal and repaints.
  if (tv.removed && Date.now() - tv.removed.at < 15000) root.append(el('div', { class: 'note' }, tv.removed.text));
  root.append(traitBar(doc, tv, traitOf));
  root.append(el('div', { class: 'row', style: 'margin:12px 0 6px;align-items:center' },
    el('input', { type: 'search', placeholder: 'Search ticket, host, problem, resolution…', value: tv.q, style: 'flex:1 1 320px',
      oninput: (e) => { tv.q = e.target.value; refocus(e.target, render); } }),
    el('span', { class: 'muted' }, `${shown.length} of ${doc.tickets.length} ticket(s), ` +
      `${doc.tickets.filter((t) => t.resolution).length} with a resolution`),
    el('label', { class: 'check' }, el('input', { type: 'checkbox', checked: tv.matrix,
      onchange: (e) => { tv.matrix = e.target.checked; render(); } }), 'Cluster matrix')));
  root.append(ticketTable(shown, tv, traitOf));
  if (tv.matrix) {
    root.append(el('h2', {}, 'Cluster matrix'), heatmap({ ...doc, tickets: shown }, null));
  }
  return root;
}

const TRAIT_GROUPS = [['product', 'Product'], ['topology', 'Topology'], ['bottleneck', 'Bottleneck'],
  ['storage', 'Storage'], ['queries', 'Queries'], ['state', 'State']];

// traitBar counts each trait over the history; a click filters the list to
// the tickets that have it (several: all of them).
function traitBar(doc, tv, traitOf) {
  const count = new Map();
  for (const t of doc.tickets) for (const k of t.traits) count.set(k, (count.get(k) || 0) + 1);
  return el('div', { class: 'trait-bar' }, TRAIT_GROUPS.map(([g, label]) => {
    const ts = doc.traits.filter((t) => t.group === g && count.get(t.key));
    if (!ts.length) return null;
    return el('div', { class: 'trait-group' }, el('span', { class: 'k' }, label),
      ts.map((t) => el('button', { type: 'button', class: 'trait' + (tv.traits.has(t.key) ? ' on' : ''), title: t.doc,
        onclick: () => { if (tv.traits.has(t.key)) tv.traits.delete(t.key); else tv.traits.add(t.key); render(); } },
      t.label, el('span', { class: 'count' }, count.get(t.key)))));
  }), tv.traits.size ? el('button', { type: 'button', class: 'link', onclick: () => { tv.traits.clear(); render(); } }, 'clear filter') : null);
}

// ticketTable is the history, one line per ticket, sortable by its headers.
function ticketTable(list, tv, traitOf) {
  const keyOf = {
    ticket: (t) => t.ticket,
    collected: (t) => t.collected_at || '',
    version: (t) => t.mysql_version || '',
    problem: (t) => (t.problems[0] || {}).degree || 0,
    resolved: (t) => (t.resolution ? 1 : 0),
  };
  const rows = [...list].sort((a, b) => {
    const x = keyOf[tv.sort](a), y = keyOf[tv.sort](b);
    return (x < y ? -1 : x > y ? 1 : 0) * (tv.desc ? -1 : 1);
  });
  const head = (key, label) => el('th', { class: 'click', onclick: () => {
    if (tv.sort === key) tv.desc = !tv.desc; else { tv.sort = key; tv.desc = key !== 'ticket'; }
    render();
  } }, label, tv.sort === key ? (tv.desc ? ' ↓' : ' ↑') : '');
  const urgent = (t) => (t.actions ? (t.actions.critical || 0) + (t.actions.high || 0) : 0);
  return el('table', { class: 'tickets' },
    el('thead', {}, el('tr', {}, head('ticket', 'Ticket'), head('collected', 'Collected'), head('version', 'MySQL'),
      el('th', {}, 'Traits'), head('problem', 'Strongest problems'), head('resolved', 'Resolved'), el('th', {}, ''))),
    el('tbody', {}, rows.map((t) => el('tr', { class: 'click', onclick: () => go('tickets', t.ticket) },
      el('td', { class: 'name' }, t.ticket, el('small', {}, [t.hostname, t.captures > 1 ? `${t.captures} attachments` : '']
        .filter(Boolean).join(' · '))),
      el('td', { class: 'num' }, (t.collected_at || '').slice(0, 10)),
      el('td', { class: 'mono' }, (t.mysql_version || '').split('-')[0]),
      el('td', {}, t.traits.map((k) => traitOf.get(k)).filter(Boolean).map((x) =>
        el('span', { class: 'tag trait-' + x.group, title: x.doc }, x.label))),
      el('td', {}, t.problems.length ? t.problems.map((p) => el('div', {}, p.title, el('span', { class: 'muted' }, ' ' + pct(p.degree))))
        : el('span', { class: 'muted' }, 'nothing above the cut-off'),
      urgent(t) ? el('div', { class: 'dim' }, `${urgent(t)} urgent obvious action(s)`) : null),
      el('td', {}, t.resolution ? el('span', { title: t.resolution }, '✓') : el('span', { class: 'muted' }, '—')),
      el('td', {}, el('button', { type: 'button', class: 'link muted', title: 'Remove this ticket from the history',
        onclick: (e) => { e.stopPropagation(); removeTicket(t.ticket, t.runs || t.captures); } }, 'Remove…'))))));
}

// removeTicket deletes a ticket from the history after asking: its stored
// attachments and all they hold, its drafted replies, its summary and
// resolution. Nothing can bring it back but storing it again.
async function removeTicket(ticket, runs) {
  const what = `Remove ${ticket} from the history?\n\n` +
    `This deletes its ${runs || 'stored'} stored run(s) and everything they hold, the replies drafted for it, ` +
    'and its summary and resolution. It cannot be undone: to get it back, store its attachments again.';
  if (!window.confirm(what)) return;
  try {
    const r = await api('/api/ticket/delete', { db: state.db, ticket });
    state.tv = state.tv || {};
    state.tv.removed = { at: Date.now(), text: `${ticket} removed: ${r.removed.runs} run(s), ${r.removed.replies} reply(ies)` +
      (r.removed.note ? ', its summary and resolution' : '') + '.' };
  } catch (e) {
    window.alert(`Removing ${ticket} failed: ${e.message}`);
    return;
  }
  state.hist.key = ''; state.ticket.key = '';
  if (route().page === 'tickets' && route().a) go('tickets'); else render();
}

// addTicketForm stores a ticket's attachments in the history, as `ashx
// store` does, with an optional summary and resolution.
function addTicketForm(done) {
  const f = state.addf || (state.addf = { ticket: '', inputs: '', summary: '', resolution: '', replace: false, busy: null, result: null, error: null });
  const addPath = (p) => {
    const lines = f.inputs.split('\n').map((x) => x.trim()).filter(Boolean);
    if (!lines.includes(p)) lines.push(p);
    f.inputs = lines.join('\n');
  };
  const submit = async (e) => {
    e.preventDefault();
    if (f.busy || !f.inputs.trim()) return;
    f.busy = { since: Date.now() }; f.result = null; f.error = null; render();
    const tick = setInterval(() => { const t = $('#store-elapsed'); if (t) t.textContent = Math.round((Date.now() - f.busy.since) / 1000) + ' s'; }, 500);
    try {
      f.result = await api('/api/store', { db: state.db, ticket: f.ticket, inputs: f.inputs, summary: f.summary,
        resolution: f.resolution, replace: f.replace });
      if (f.result.runs.some((r) => r.status === 'stored' || r.status === 'replaced')) { f.inputs = ''; f.summary = ''; f.resolution = ''; }
    } catch (err) { f.error = err.message; }
    clearInterval(tick); f.busy = null; done();
  };
  const res = f.result;
  return el('form', { class: 'card add-ticket', onsubmit: submit },
    el('h4', {}, 'Add a ticket to the history'),
    el('p', { class: 'dim' }, 'Every attachment is analysed and stored as part of the ticket, the same as ',
      el('code', {}, 'ashx store'), '. A ticket folder or archive is searched for its attachments; copies in an "all attachments" bundle are read once.'),
    el('div', { class: 'inputs' },
      el('label', {}, 'Ticket', el('input', { value: f.ticket, placeholder: 'from the file names, e.g. CS0042687', spellcheck: 'false',
        style: 'width:260px', oninput: (e) => { f.ticket = e.target.value; } })),
      el('label', { class: 'grow' }, 'Attachments — one per line',
        el('textarea', { rows: Math.min(6, Math.max(2, f.inputs.split('\n').length)), spellcheck: 'false',
          placeholder: '/path/to/ticket-folder\n/path/to/pt-stalk.tar.gz', oninput: (e) => { f.inputs = e.target.value; } }, f.inputs)),
      el('button', { type: 'button', onclick: () => browse(lastDir(f.inputs) || '.', addPath) }, 'Browse…')),
    el('div', { class: 'inputs', style: 'margin-top:8px' },
      el('label', { class: 'grow' }, 'Summary (optional)', el('input', { value: f.summary, oninput: (e) => { f.summary = e.target.value; } })),
      el('label', { class: 'grow' }, 'Resolution (optional) — what fixed it; makes the ticket a precedent with an answer',
        el('input', { value: f.resolution, oninput: (e) => { f.resolution = e.target.value; } }))),
    el('div', { class: 'row', style: 'margin-top:10px;align-items:center' },
      el('button', { class: 'primary', disabled: !!f.busy }, 'Store in the history'),
      el('label', { class: 'check' }, el('input', { type: 'checkbox', checked: f.replace, onchange: (e) => { f.replace = e.target.checked; } }),
        'Store again what is already there'),
      f.busy ? [el('span', { class: 'spinner' }), 'analysing and storing… ', el('span', { id: 'store-elapsed', class: 'muted' })] : null),
    f.error ? el('div', { class: 'note err' }, f.error) : null,
    res ? el('div', { class: 'note' },
      el('div', {}, `${res.runs.filter((r) => r.status === 'stored' || r.status === 'replaced').length} attachment(s) stored in `,
        el('span', { class: 'mono' }, res.db), res.tickets.length ? [' under ', res.tickets.map((t, i) => [i ? ', ' : '', el('a', { href: '#/tickets/' + encodeURIComponent(t) }, t)])] : ''),
      el('table', { class: 'kv' }, el('tbody', {}, res.runs.map((r) => el('tr', {},
        el('th', {}, el('span', { class: 'mono' }, r.attachment)),
        el('td', {}, r.ticket, ' · ', r.kind, ' · ', r.error ? el('span', { class: 'err-text' }, 'failed: ' + r.error) : r.status))))),
      (res.notes || []).map((n) => el('div', { class: 'dim' }, n))) : null);
}

function heatmap(doc, selected) {
  const o = state.shapes, an = state.an, cut = doc.cutoff;
  const heads = new Map(doc.clusters.map((c) => [c.name, c]));
  const rows = doc.tickets.map((t) => ({ id: t.ticket, label: t.ticket, sub: t.hostname, shape: t.shape, t,
    deg: new Map(t.clusters.map((c) => [c.cluster, c])) }));
  const rel = new Map();
  if (an && o.compare) {
    rows.unshift({ id: '', label: 'this problem', sub: an.dir, isNew: true,
      shape: shapeOf(an.clusters, cut, doc.min_confidence), deg: new Map(an.clusters.map((c) => [c.cluster, c])) });
    for (const t of [...an.selection.selected, ...(an.selection.rejected || [])]) rel.set(t.ticket, t);
  }

  // A column is a cluster some row reaches; the ones most rows share first.
  const floor = o.all ? 1e-9 : cut, seen = new Map();
  for (const row of rows) {
    for (const [name, c] of row.deg) {
      if (c.degree < floor || !heads.has(name)) continue;
      const s = seen.get(name) || { n: 0, max: 0 };
      if (c.degree >= cut) s.n++;
      s.max = Math.max(s.max, c.degree);
      seen.set(name, s);
    }
  }
  const order = (a, b) => seen.get(b).n - seen.get(a).n || seen.get(b).max - seen.get(a).max || a.localeCompare(b);
  const symptoms = [...seen.keys()].filter((n) => !heads.get(n).context).sort(order);
  const standing = [...seen.keys()].filter((n) => heads.get(n).context).sort(order);
  const groups = [['Symptoms', symptoms], ['Standing facts', standing]].filter(([, cols]) => cols.length);
  if (!groups.length) return el('p', { class: 'dim' }, `No stored ticket reaches the ${pct(cut)} cut-off in any cluster.`);

  const tip = el('div', { class: 'hm-tip', style: 'display:none' });
  const hover = (e, row, name, c) => {
    const head = heads.get(name);
    tip.replaceChildren(el('div', {}, el('strong', {}, row.label), el('span', { class: 'muted' }, ' · ' + name.replace(/^cluster\./, ''))),
      el('div', { class: 'dim' }, head.title),
      el('div', {}, c && c.degree > 0 ? `${pct(c.degree)} membership, ${pct(c.confidence)} confidence` : 'not a member',
        c && c.degree > 0 && c.degree < cut ? el('span', { class: 'muted' }, ' — below the cut-off') : null));
    tip.style.display = '';
    tip.style.left = e.clientX + 'px';
    tip.style.top = e.clientY + 'px';
  };
  const open = (row, name) => {
    if (row.isNew) { go('analyse', 'clusters'); if (name) state.open.add('clu:' + name); return; }
    if (name) state.open.add('tclu:' + name);
    go('tickets', row.id);
  };

  const gap = () => el('td', { class: 'gap' });
  const head1 = el('tr', {}, el('th'), el('th'), groups.map(([label, cols], i) => [i ? el('th', { class: 'gap' }) : null,
    el('th', { colspan: cols.length, class: 'grp' }, label)]), el('th'), rel.size ? el('th') : null);
  const head2 = el('tr', {}, el('th', { class: 'corner' }, 'Ticket'),
    el('th', { class: 'corner', title: 'Obvious actions that fired when the ticket was stored' }, 'Actions'), groups.map(([, cols], i) => [i ? el('th', { class: 'gap' }) : null,
    cols.map((n) => el('th', { class: 'col' }, el('a', { href: '#/catalogue/clusters/' + encodeURIComponent(n), title: heads.get(n).title },
      el('span', {}, n.replace(/^cluster\./, '')))))]),
  el('th', { class: 'corner' }, 'Shape'), rel.size ? el('th', { class: 'corner num', title: 'Stage #4 relevance to this problem' }, 'Relevance') : null);

  const body = el('tbody');
  rows.forEach((row, i) => {
    const tr = el('tr', { class: [row.isNew && 'new', row.id && row.id === selected && 'on'].filter(Boolean).join(' ') },
      el('td', { class: 'row-label' }, el('a', { href: row.isNew ? '#/analyse/clusters' : '#/tickets/' + encodeURIComponent(row.id) },
        el('span', { class: 'mono' }, row.label)), row.sub && el('small', {}, row.sub),
      row.t && row.t.captures > 1 ? el('span', { class: 'tag', title: 'Its profile is the union of its captures' }, `${row.t.captures} captures`) : null,
      row.t && row.t.resolution ? el('span', { class: 'tag', title: row.t.resolution }, 'resolved') : null,
      row.t && row.t.packs_stale ? el('span', { class: 'tag', title: 'Stored with older rule packs: re-store to compare like with like' }, 'stale') : null),
      el('td', { class: 'acts' }, row.isNew ? actionTally(countBySeverity(an.obvious_actions || [])) : actionTally(row.t.actions)),
      groups.map(([, cols], g) => [g ? gap() : null, cols.map((n) => {
        const c = row.deg.get(n), d = c ? c.degree : 0;
        return el('td', { class: 'cell', style: heat(d, d >= cut), 'aria-label': `${row.label}, ${n}: ${pct(d)}`,
          onmousemove: (e) => hover(e, row, n, c), onmouseleave: () => { tip.style.display = 'none'; },
          onclick: () => open(row, n) });
      })]),
      el('td', { class: 'shape dim', title: SHAPES[row.shape] }, row.shape.replace(/_/g, ' ')),
      rel.size ? el('td', { class: 'num' }, row.isNew ? '' : rel.has(row.id) ? pct(rel.get(row.id).relevance) : '—') : null);
    body.append(tr);
    if (row.isNew && i === 0 && rows.length > 1) body.append(el('tr', { class: 'sep' }, el('td', { colspan: 99 })));
  });

  const legend = el('div', { class: 'hm-legend' },
    el('span', {}, el('i', { class: 'ramp' }), `in the profile (≥ ${pct(cut)})`),
    el('span', {}, el('i', { class: 'ramp off' }), 'below the cut-off'),
    el('span', {}, el('i', { class: 'ramp none' }), 'not a member'),
    el('span', { class: 'muted' }, `${symptoms.length + standing.length} of ${doc.clusters.length} clusters shown; memberships recomputed with the packs in ${doc.clusters_from}`));
  return el('div', {}, legend, el('div', { class: 'hm-wrap' },
    el('table', { class: 'hm' }, el('thead', {}, head1, head2), body)), tip);
}

function countBySeverity(list) {
  const out = {};
  for (const a of list) out[a.severity] = (out[a.severity] || 0) + 1;
  return out;
}

// actionTally is a heat-map cell: how many obvious actions fired, led by the
// most severe. A run stored before actions were recorded says so rather than
// showing zero, which would read as "nothing to do".
function actionTally(counts) {
  if (!counts) return el('span', { class: 'muted', title: 'Stored before obvious actions were recorded: re-store the ticket to see them' }, '—');
  const order = ['critical', 'high', 'medium', 'low'].filter((k) => counts[k]);
  if (!order.length) return el('span', { class: 'muted' }, 'none');
  const total = order.reduce((n, k) => n + counts[k], 0);
  return el('span', { class: 'badge sev-' + order[0], title: order.map((k) => `${counts[k]} ${k}`).join(', ') },
    el('span', { class: 'dot' }, SEVERITY_ICON[order[0]]), String(total), el('span', { class: 'muted', style: 'font-weight:normal' }, `worst ${order[0]}`));
}

function ticketShape(name) {
  const t = state.ticket, url = `/api/ticket?${histQuery()}&ticket=${encodeURIComponent(name)}`;
  if (t.key !== url) load('ticket', url);
  if (t.error) return el('div', { class: 'note err' }, t.error);
  if (!t.doc || t.loading) return el('div', { class: 'note' }, el('span', { class: 'spinner' }), 'reading ' + name + '…');
  const d = t.doc, run = d.run, cut = d.cutoff, note = d.note || {};
  const byDegree = (a, b) => b.degree - a.degree;
  const symptoms = d.clusters.filter((c) => !c.context).sort(byDegree);
  const above = symptoms.filter((c) => c.degree >= cut), below = symptoms.filter((c) => c.degree < cut);
  const standing = d.clusters.filter((c) => c.context && c.degree >= cut).sort(byDegree);
  const sel = state.an && state.an.selection;
  const vsNew = sel && [...sel.selected, ...(sel.rejected || [])].find((x) => x.ticket === run.Ticket);
  const runs = (state.hist.doc?.tickets.find((x) => x.ticket === run.Ticket) || {}).runs || 1;

  return el('div', { class: 'ticket-shape' },
    el('h2', { class: 'row', style: 'align-items:baseline' }, el('span', { class: 'mono' }, run.Ticket),
      run.Hostname && el('span', { class: 'dim' }, '  ' + run.Hostname),
      el('button', { type: 'button', style: 'margin-left:auto', title: 'Remove this ticket from the history',
        onclick: () => removeTicket(run.Ticket, runs) }, 'Remove from history…')),
    el('p', {}, el('strong', {}, d.shape.replace(/_/g, ' ')), el('span', { class: 'dim' }, ' — ' + SHAPES[d.shape])),
    d.packs_stale && el('div', { class: 'note err' }, 'Stored with rule packs that are no longer the newest: its classifier verdicts may not be comparable. Re-store it to compare like with like.'),
    kvTable([['MySQL', run.MySQLVersion], ['Collected', run.CollectedAt], ['Imported', run.ImportedAt],
      ['Collection', (d.captures || []).length > 1
        ? attachmentsView(d.captures)
        : run.Dir && el('code', {}, run.Dir)], ['Trigger', run.Trigger],
      ['Classifiers', `${run.Decided} of ${run.Classifiers} decided`],
      ['Runs', runs > 1 ? `${runs} stored, the latest (run ${run.ID}) shown` : `run ${run.ID}`],
      ['Summary', note.Summary], ['Tags', note.Tags],
      ['Resolution', note.Resolution || el('span', { class: 'muted' }, `none recorded — ashx annotate -ticket ${run.Ticket} -resolution "..."`)],
      ['Against ' + (state.an ? state.an.dir : ''), vsNew && `${pct(vsNew.relevance)} relevance${vsNew.rejected ? ' — not selected: ' + vsNew.rejected : ' — selected'}`]]),
    el('h2', {}, 'Symptom clusters'),
    above.length ? clusterTable(cut, above, true) : el('p', { class: 'dim' }, `No symptom cluster reached the ${pct(cut)} cut-off.`),
    standing.length ? [el('h2', {}, 'Standing facts'), clusterTable(cut, standing, true)] : null,
    below.length ? el('details', {}, el('summary', {}, `${below.length} cluster(s) below the cut-off`), clusterTable(cut, below, true)) : null,
    el('p', { class: 'muted' }, d.cluster_note + '.'),
    el('h2', {}, 'Obvious actions'),
    !d.actions_recorded
      ? el('p', { class: 'dim' }, 'This run was stored before obvious actions were recorded. Re-store it to see them: ',
        el('code', {}, `ashx store -replace -dir ${run.Dir} -ticket ${run.Ticket} -db ${d.db}`))
      : d.obvious_actions.length
        ? [el('p', { class: 'dim' }, 'As evaluated and worded when the ticket was stored. Unlike the clusters these are not recomputed: most read raw measurements the history does not keep in full.'),
          d.obvious_actions.map(storedActionCard)]
        : el('p', { class: 'dim' }, 'None fired when the ticket was stored.'),
    (d.replies || []).length ? [el('h2', {}, 'Replies drafted by ASH'), d.replies.map(replyCard)] : null);
}

// replyCard is one stored stage #5 outcome: what was decided, from which
// precedents, and the reply and brief behind it.
function replyCard(r) {
  return el('div', { class: 'card' },
    el('h4', {}, decisionBadge(r.decision), el('span', { class: 'dim' }, r.created_at),
      r.model && el('span', { class: 'muted' }, `${r.provider}/${r.model}`)),
    (r.precedents || []).length ? el('p', {}, 'Precedents: ', r.precedents.map((t) =>
      el('a', { class: 'chip', href: '#/tickets/' + encodeURIComponent(t) }, t))) : el('p', { class: 'dim' }, 'No precedents.'),
    r.text ? el('details', { open: true }, el('summary', {}, 'Reply'), markdown(r.text))
      : el('p', { class: 'dim' }, 'No reply: ASH declined, so no model was asked.'),
    el('details', {}, el('summary', {}, 'The brief it was given'), el('pre', {}, r.brief)));
}

// storedActionCard is actionCard for a stored ticket: its evidence cannot be
// opened against a collection that is not loaded, so it is shown as text.
function storedActionCard(a) {
  const card = actionCard({ ...a, evidence: [] });
  if ((a.evidence || []).length) {
    card.append(el('table', { class: 'kv evidence' }, el('tbody', {}, a.evidence.map((e) =>
      el('tr', {}, el('th', { class: 'mono' }, e.ref), el('td', { class: 'mono' }, e.value))))));
  }
  return card;
}

// ---------------------------------------------------------------------------
// Rule catalogue: the three layers, as declared
// ---------------------------------------------------------------------------

const KINDS = {
  features: { label: 'Features', stage: '#1' },
  classifiers: { label: 'Classifiers', stage: '#2' },
  clusters: { label: 'Clusters', stage: '#3' },
  actions: { label: 'Obvious actions', stage: 'beside #4' },
};

function viewCatalogue(r) {
  const root = el('div'), cat = state.cat;
  if (state.catError) { root.append(el('div', { class: 'note err' }, state.catError)); return root; }
  if (!cat) { root.append(el('div', { class: 'note' }, el('span', { class: 'spinner' }), 'loading the rule packs…')); return root; }
  const kind = KINDS[r.a] ? r.a : 'features';
  const items = cat[kind], f = state.catFilter;

  root.append(el('div', { class: 'tabs', style: 'margin-top:0' }, Object.entries(KINDS).map(([k, d]) =>
    el('a', { href: '#/catalogue/' + k, class: k === kind ? 'on' : '' }, d.label, el('span', { class: 'count' }, cat[k].length)))));

  const packs = [...new Set(items.map((i) => i.pack))].sort();
  const allTags = [...new Set(items.flatMap((i) => i.tags || i.labels || []))].sort();
  const q = f.q.toLowerCase();
  const rows = items.filter((i) =>
    (!f.pack || !packs.includes(f.pack) || i.pack === f.pack) &&
    (!f.tag || !allTags.includes(f.tag) || (i.tags || i.labels || []).includes(f.tag)) &&
    (kind !== 'features' || !f.type || i.type === f.type) &&
    (kind !== 'features' || !f.input || featureInputs(i).includes(f.input)) &&
    (!q || i.name.toLowerCase().includes(q) || (i.title || '').toLowerCase().includes(q) || (i.doc || i.why || '').toLowerCase().includes(q)));
  const set = (k) => (e) => { f[k] = e.target.value; refocus(e.target, render); };
  const pick = (k, label, values) => el('label', {}, label, el('select', { onchange: set(k) },
    el('option', { value: '' }, 'all'), values.map((v) => el('option', { value: v, selected: f[k] === v }, v))));
  root.append(el('div', { class: 'row', style: 'margin-top:12px' },
    el('label', {}, 'Search', el('input', { id: 'cat-q', value: f.q, placeholder: 'name or description', oninput: set('q') })),
    pick('pack', 'Pack', packs), pick('tag', 'Tag', allTags),
    kind === 'features' && pick('type', 'Type', ['bool', 'numeric', 'string', 'timeseries', 'enum']),
    kind === 'features' && pick('input', 'Reads from', ['pt-stalk', 'PMM', 'computed']),
    el('span', { class: 'muted' }, `${rows.length} of ${items.length} from ${cat.sources[kind]}`)));

  const list = el('div', { class: 'cat-list' }, rows.map((i) =>
    el('a', { href: `#/catalogue/${kind}/${encodeURIComponent(i.name)}`, class: i.name === r.b ? 'on' : '' },
      el('span', { class: 'mono' }, i.name),
      el('small', {}, kind === 'features' ? `${i.type}${i.unit ? ', ' + i.unit : ''} · ${featureInputs(i).join(' + ')}` : i.title))),
    !rows.length && el('div', { class: 'more' }, 'Nothing matches.'));
  const item = r.b && cat[{ features: 'feat', classifiers: 'cls', clusters: 'clu', actions: 'act' }[kind]].get(r.b);
  const detail = el('div', { class: 'cat-detail' },
    item ? { features: featureDetail, classifiers: classifierDef, clusters: clusterDef, actions: actionDef }[kind](item)
      : el('p', { class: 'empty' }, r.b ? `No ${kind.slice(0, -1)} named ${r.b}.` : `Stage ${KINDS[kind].stage}. Pick an entry to see how it is declared and what refers to it.`));
  root.append(el('div', { class: 'cat' }, list, detail));
  return root;
}

const catLink = (kind, name) => el('a', { class: 'chip', href: `#/catalogue/${kind}/${encodeURIComponent(name)}` }, name);
const kvTable = (pairs) => el('table', { class: 'kv' }, el('tbody', {}, pairs.filter((p) => p && p[1] != null && p[1] !== '' && p[1] !== false)
  .map(([k, v]) => el('tr', {}, el('th', {}, k), el('td', {}, v)))));
const show = (v) => (typeof v === 'object' ? el('code', {}, JSON.stringify(v)) : el('code', {}, String(v)));

// sourceInput names what kind of capture a source reads.
const sourceInput = (s) => (s.kind === 'vm' ? 'PMM' : s.kind === 'expr' ? 'computed' : 'pt-stalk');

// featureInputs lists the capture kinds a feature can be read from.
function featureInputs(f) {
  const kinds = [f.source, ...(f.sources || [])].filter(Boolean).map(sourceInput);
  return [...new Set(kinds)];
}

// sourcesView shows every recipe a feature has: the primary first, then the
// alternatives tried in order when it yields nothing.
function sourcesView(f) {
  const all = [f.source, ...(f.sources || [])].filter(Boolean);
  return [el('h3', {}, all.length > 1 ? `Sources (${all.length}, tried in order)` : 'Source'),
    all.map((src, i) => el('div', { class: 'card source' },
      el('h4', {}, el('span', { class: 'tag' }, sourceInput(src)),
        el('span', { class: 'dim' }, i === 0 ? 'primary' : 'used when the sources above yield nothing')),
      kvTable(Object.entries(src).map(([k, v]) => [k, show(v)]))))];
}

function featureDetail(f) {
  const cat = state.cat, usedBy = [...(cat.featUsedBy.get(f.name) || [])].sort();
  return el('div', {}, el('h2', {}, f.name), f.doc && el('p', {}, f.doc), el('div', {}, tags(f.tags)),
    kvTable([['Type', f.type], ['Unit', f.unit], ['Pack', f.pack],
      ['Bulk', f.bulk && 'yes — a wildcard rule, skipped unless selected explicitly'],
      ['Counter', f.counter && 'yes — the signal is its derivative, ' + f.name + '.rate'],
      ['Enum', f.enum && `${f.enum.name}: ${(f.enum.values || []).join(', ')}${f.enum.multi ? ' (set-valued)' : ''}`]]),
    sourcesView(f),
    f.type === 'timeseries' && [el('h3', {}, 'Reducers'),
      el('p', { class: 'dim' }, 'Resolved on demand as ', el('code', {}, f.name + '.<reducer>'), ': ', (cat.accessors || []).join(', '), ', pNN.')],
    el('h3', {}, `Read by ${usedBy.length} classifier(s)`),
    usedBy.length ? el('div', {}, usedBy.map((n) => catLink('classifiers', n))) : el('p', { class: 'muted' }, 'No classifier reads this feature.'),
    state.an && el('p', {}, el('button', { onclick: () => openFeature(f.name) }, 'Show its value in ' + state.an.dir)));
}

function shape(m) {
  if (m.up) return `rises ${m.up[0]} → ${m.up[1]}`;
  if (m.down) return `falls ${m.down[0]} → ${m.down[1]}`;
  if (m.band) return `band ${m.band.join(' / ')}`;
  if (m.at) return `peak at ${m.at[1]} (${m.at[0]} – ${m.at[2]})`;
  if (m.eq != null) return `equals ${m.eq}`;
  if (m.complement) return 'complement of the others';
  if (m.when) return el('code', {}, m.when);
  if (m.match) return el('code', {}, m.match.join('  |  '));
  return '';
}

function classifierDef(c) {
  const cat = state.cat, usedBy = [...(cat.clsUsedBy.get(c.name) || [])].sort();
  const now = state.an && state.an.classifiers.find((x) => x.name === c.name);
  return el('div', {}, el('h2', {}, c.name), el('p', {}, el('strong', {}, c.title)), c.doc && el('p', {}, c.doc), el('div', {}, tags(c.tags)),
    kvTable([['Pack', c.pack], ['Metric', c.metric && el('code', {}, c.metric)], ['Unit', c.unit],
      ['Applies when', c.applies_when && el('code', {}, c.applies_when)],
      ['Requires', (c.requires || []).length ? el('code', {}, c.requires.join(', ')) : null],
      ['In ' + (state.an ? state.an.dir : ''), now && el('a', { href: '#/analyse/classifiers', onclick: () => showClassifier(c.name) }, now.label)]]),
    (c.groups || []).map((g) => [
      el('h3', {}, `${g.name} — ${g.type || 'bands'}${g.algo ? ' / ' + g.algo : ''}${g.of ? ' of ' + g.of : ''}`),
      g.doc && el('p', { class: 'dim' }, g.doc),
      kvTable([['Over', g.over], ['X', g.x], ['Y', g.y], ['From', g.from], ['Threshold', g.threshold],
        ['Candidates', (g.candidates || []).length ? g.candidates.map((k) => el('div', {}, el('code', {}, k.name + ' = ' + k.feature))) : null]]),
      (g.modifiers || []).length ? el('table', {}, el('tbody', {}, g.modifiers.map((m) => el('tr', {},
        el('td', { class: 'name', style: 'width:180px' }, m.name), el('td', { style: 'white-space:nowrap' }, shape(m)), el('td', { class: 'dim' }, m.doc))))) : null,
    ]),
    c.refs.features.length ? [el('h3', {}, 'Features read'), el('div', {}, c.refs.features.map((r) =>
      el('a', { class: 'chip', href: '#/catalogue/features/' + encodeURIComponent(r.feature) }, r.selector)))] : null,
    c.refs.classifiers.length ? [el('h3', {}, 'Classifiers read'), el('div', {}, c.refs.classifiers.map((n) => catLink('classifiers', n)))] : null,
    el('h3', {}, `Named by ${usedBy.length} cluster(s)`),
    usedBy.length ? el('div', {}, usedBy.map((n) => catLink('clusters', n))) : el('p', { class: 'muted' }, 'No cluster names this classifier.'));
}

function clusterDef(c) {
  const now = state.an && state.an.clusters.find((x) => x.cluster === c.name);
  const members = (list) => el('table', {}, el('thead', {}, el('tr', {},
    el('th', {}, 'Classifier'), el('th', {}, 'Modifier'), el('th', { class: 'num' }, 'Weight'), el('th', {}, ''), el('th', {}, ''))),
  el('tbody', {}, list.map((m) => el('tr', {},
    el('td', {}, catLink('classifiers', m.classifier)),
    el('td', { class: 'mono' }, [m.modifier, ...(m.or || [])].join(' | ')),
    el('td', { class: 'num' }, fmt(m.weight || 1)),
    el('td', {}, m.required ? 'required' + (m.min ? ` ≥ ${m.min}` : '') : ''),
    el('td', { class: 'dim' }, m.doc)))));
  return el('div', {}, el('h2', {}, c.name), el('p', {}, el('strong', {}, c.title)), c.doc && el('p', {}, c.doc), el('div', {}, tags(c.tags)),
    kvTable([['Kind', c.kind || 'symptom'], ['Aggregate', c.aggregate || 'weighted_min'], ['Pack', c.pack],
      ['Decisive', c.decisive && 'yes — its required members settle the matter on their own'],
      ['Discovered', c.discovered && `${c.discovered.method}, from ${c.discovered.runs} run(s)`],
      ['In ' + (state.an ? state.an.dir : ''), now && `${pct(now.degree)} membership, ${pct(now.confidence)} confidence`]]),
    el('h3', {}, 'How it decides'), clusterDiagram(c),
    el('h3', {}, 'Members'), members(c.members || []),
    (c.excludes || []).length ? [el('h3', {}, 'Excludes'), members(c.excludes)] : null);
}

function actionDef(a) {
  const now = state.an && (state.an.obvious_actions || []).find((x) => x.name === a.name);
  return el('div', {}, el('h2', {}, a.name), el('p', {}, el('strong', {}, a.title)), el('div', {}, tags(a.labels)),
    kvTable([['Kind', kindLabel(a.kind)], ['Severity', severityBadge(a.severity)], ['Pack', a.pack],
      ['Source', a.source && el('a', { href: a.source, target: '_blank', rel: 'noopener noreferrer' }, a.source)],
      ['When', el('code', {}, a.when)], ['Applies when', a.applies_when && el('code', {}, a.applies_when)],
      ['Reported at', `${pct(a.min || 0.5)} or more`],
      ['Supersedes', (a.supersedes || []).length ? el('div', {}, a.supersedes.map((n) => catLink('actions', n))) : null],
      ['In ' + (state.an ? state.an.dir : ''), state.an && (now ? `fired at ${pct(now.degree)}` : 'did not fire')]]),
    el('h3', {}, 'Do'), el('p', {}, a.do),
    el('h3', {}, 'Why'), el('p', { class: 'dim' }, a.why),
    a.cost && [el('h3', {}, 'Cost'), el('p', {}, a.cost)],
    (a.evidence || []).length ? [el('h3', {}, 'Evidence shown'), el('div', {}, a.evidence.map((e) => el('span', { class: 'chip' }, e)))] : null);
}

// ---------------------------------------------------------------------------
// Cluster diagram: how a cluster decides, drawn as a flow
// ---------------------------------------------------------------------------

const SVGNS = 'http://www.w3.org/2000/svg';
function svgEl(tag, attrs, ...kids) {
  const n = document.createElementNS(SVGNS, tag);
  for (const [k, v] of Object.entries(attrs || {})) if (v != null && v !== false) n.setAttribute(k, v);
  for (const k of kids.flat()) if (k != null && k !== false) n.append(typeof k === 'string' ? document.createTextNode(k) : k);
  return n;
}

// fitText shortens s with an ellipsis until it fits width pixels in the
// font the diagram draws it with: measured, not estimated, so a long name
// never runs out of its box.
const fitCanvas = document.createElement('canvas').getContext('2d');
function fitText(s, width, cls) {
  const cs = getComputedStyle(document.documentElement);
  const family = (cls || '').includes('mono') ? cs.getPropertyValue('--mono') : cs.getPropertyValue('--sans');
  const size = (cls || '').includes('mono') ? '11.5px' : '12px';
  fitCanvas.font = `${(cls || '').includes('strong') ? '600 ' : ''}${size} ${family || 'sans-serif'}`;
  if (fitCanvas.measureText(s).width <= width) return s;
  let lo = 0, hi = s.length;
  while (lo < hi) {
    const mid = Math.ceil((lo + hi) / 2);
    if (fitCanvas.measureText(s.slice(0, mid) + '…').width <= width) lo = mid; else hi = mid - 1;
  }
  return s.slice(0, lo) + '…';
}

// bandText says in a few words when a modifier holds.
function bandText(m, unit) {
  const u = unit ? ' ' + unit : '';
  if (!m) return '';
  if (m.up) return `rises ${fmt(m.up[0])} → ${fmt(m.up[1])}${u}`;
  if (m.down) return `holds below ${fmt(m.down[0])} → ${fmt(m.down[1])}${u}`;
  if (m.band) return `${fmt(m.band[0])}→${fmt(m.band[1])} … ${fmt(m.band[2])}→${fmt(m.band[3])}${u}`;
  if (m.at) return `peaks at ${fmt(m.at[1])}${u}`;
  if (m.eq != null) return `equals ${fmt(m.eq)}${u}`;
  if (m.complement) return 'none of the others holds';
  if (m.match) return 'matches ' + m.match.join(' | ');
  if (m.when) return m.when;
  return '';
}

function modifierDef(cls, name) {
  for (const g of (cls && cls.groups) || []) {
    for (const m of g.modifiers || []) if (m.name === name) return { g, m };
  }
  return {};
}

const AGG_TEXT = {
  weighted_min: 'min of 1 − w·(1 − μ)',
  min: 'min of μ',
  product: 'Π 1 − w·(1 − μ)',
  lukasiewicz: 'max(0, Σμ − (n − 1))',
  weighted_mean: 'Σ w·μ ÷ Σ w',
};

// clusterDiagram draws how a cluster turns classifier verdicts into its
// membership: what each member reads, the condition it tests, the gate it
// passes through (required, supporting or against), and the aggregate. With a
// collection analysed it also shows each member's degree on the edges, which
// gates held, and which member set the score.
function clusterDiagram(c) {
  const cat = state.cat;
  const live = state.an && state.an.clusters.find((x) => x.cluster === c.name);
  const agg = c.aggregate || 'weighted_min';
  const keyOf = (m) => [m.classifier + '.' + m.modifier, ...(m.or || []).map((o) => m.classifier + '.' + o)].join('|');
  const scoreOf = (m, list) => (list || []).find((x) => x.key === keyOf(m));
  const rows = [
    ...(c.members || []).filter((m) => m.required).map((m) => ({ m, role: 'required' })),
    ...(c.members || []).filter((m) => !m.required).map((m) => ({ m, role: 'supporting' })),
    ...(c.excludes || []).map((m) => ({ m, role: 'against' })),
  ];
  for (const r of rows) {
    r.w = r.m.weight || 1;
    r.score = live && scoreOf(r.m, r.role === 'against' ? live.excluded : live.members);
    r.mu = r.score && r.score.supported ? r.score.degree : null;
    r.term = r.mu == null ? null : r.role === 'against' ? 1 - r.w * r.mu : 1 - r.w * (1 - r.mu);
  }
  // The member that set the score: for the min-type aggregates, the smallest term.
  let binding = null;
  if (live && !live.vetoed && (agg === 'weighted_min' || agg === 'min')) {
    for (const r of rows) {
      if (r.role === 'against' || r.term == null) continue;
      if (!binding || r.term < binding.term) binding = r;
    }
  }

  const ROW = 80, TOP = 30, W = 736;
  const X = { cond: 2, gate: 372, clu: 560 };
  const WID = { cond: 276, gate: 170, clu: 174 };
  const H = TOP + rows.length * ROW + 16;
  const root = svgEl('svg', { viewBox: `0 0 ${W} ${H}`, class: 'diagram', role: 'img',
    'aria-label': `How ${c.name} is decided` });
  const header = (x, t) => svgEl('text', { class: 'dg-head', x, y: 16 }, t);
  root.append(header(X.cond, 'CONDITION, AND WHAT IT READS'), header(X.gate, 'GATE'), header(X.clu, 'CLUSTER'));

  const node = (x, y, w, h, cls, href, lines, tip) => {
    const g = svgEl('g', { class: 'dg-node ' + cls });
    g.append(svgEl('rect', { x, y, width: w, height: h, rx: 6 }));
    lines.forEach((ln, i) => g.append(svgEl('text', { x: x + 10, y: y + 18 + i * 15, class: ln.cls || '' },
      fitText(ln.t, w - 18, ln.cls))));
    if (tip) g.append(svgEl('title', {}, tip));
    if (!href) return g;
    const a = svgEl('a', { href });
    a.append(g);
    return a;
  };
  // Labels sit at the start of their edge, one per row, so the edges can
  // converge on a gate without their labels colliding.
  const edge = (x1, y1, x2, y2, cls, label, width) => {
    const mx = (x1 + x2) / 2;
    const g = svgEl('g', {});
    g.append(svgEl('path', { d: `M${x1} ${y1} C${mx} ${y1} ${mx} ${y2} ${x2} ${y2}`, class: 'dg-edge ' + (cls || ''),
      'stroke-width': width || 1.5 }));
    if (label) g.append(svgEl('text', { class: 'dg-label', x: x1 + 6, y: y1 - 5 }, label));
    return g;
  };

  // gates sit centred on the rows they collect
  const gates = {};
  rows.forEach((r, i) => {
    const g = gates[r.role] || (gates[r.role] = { first: i, last: i });
    g.last = i;
  });
  const rowY = (i) => TOP + i * ROW;
  const gateY = (g) => (rowY(g.first) + rowY(g.last) + ROW) / 2;
  const cluY = TOP + (rows.length * ROW) / 2;

  const edges = svgEl('g', {}), nodes = svgEl('g', {});
  rows.forEach((r, i) => {
    const y = rowY(i), mid = y + (ROW - 12) / 2;
    const cls = cat && cat.cls.get(r.m.classifier);
    const feats = cls ? cls.refs.features.map((f) => f.feature) : [];
    const uniq = [...new Set(feats)];
    const reads = uniq.length ? 'reads ' + uniq.map((f) => f.replace(/^(mysql|os)\./, '')).join(', ') :
      cls ? 'reads other classifiers' : 'unknown classifier';

    const mods = [r.m.modifier, ...(r.m.or || [])];
    const def = modifierDef(cls, r.m.modifier);
    const condLines = [
      { t: r.m.classifier, cls: 'mono strong' },
      { t: (r.role === 'against' ? 'is not ' : 'is ') + mods.join(' | ') },
      { t: bandText(def.m, cls && cls.unit), cls: 'dim' },
      { t: reads, cls: 'muted' },
    ];
    nodes.append(node(X.cond, y, WID.cond, ROW - 12, 'dg-cond ' + (r === binding ? 'binding' : ''),
      '#/catalogue/classifiers/' + encodeURIComponent(r.m.classifier), condLines,
      `${r.m.classifier}.${mods.join('|')}\n${bandText(def.m, cls && cls.unit)}\nreads: ${uniq.join(', ') || '—'}` +
      (r.m.doc ? '\n\n' + r.m.doc : '')));

    // condition -> gate, labelled with the weight and, live, the degree
    const gy = gateY(gates[r.role]);
    let label = r.role === 'required' ? `≥ ${fmt(r.m.min || 0.05)}` : `w ${fmt(r.w)}`;
    let cls2 = '', width = 1.5;
    if (live) {
      if (r.mu == null) { label += ' · not decided'; cls2 = 'unknown'; }
      else {
        label += ` · μ ${r.mu.toFixed(2)}`;
        width = 1 + 4 * (r.role === 'against' ? r.mu : r.mu);
        cls2 = r === binding ? 'binding' : r.role === 'against' && r.mu > 0 ? 'against' : '';
      }
    }
    edges.append(edge(X.cond + WID.cond, mid, X.gate, gy, cls2, label, width));
  });

  const gateText = {
    required: ['REQUIRED', 'all must reach floor', 'or the score is 0'],
    supporting: ['SUPPORTING', 'vetoes by weight w', AGG_TEXT[agg] || agg],
    against: ['AGAINST', 'each scales the score', 'by × (1 − w·μ)'],
  };
  for (const [role, g] of Object.entries(gates)) {
    const gy = gateY(g), h = 62;
    const lines = gateText[role].map((t, i) => ({ t, cls: i === 0 ? 'strong' : 'dim' }));
    let state2 = '';
    if (live && role === 'required') state2 = live.vetoed ? 'failed' : 'held';
    if (live && role === 'against') {
      const f = rows.filter((r) => r.role === 'against' && r.term != null).reduce((p, r) => p * r.term, 1);
      lines[2] = { t: `× ${fmt(f)} now`, cls: 'dim' };
    }
    nodes.append(node(X.gate, gy - h / 2, WID.gate, h, 'dg-gate ' + role + ' ' + state2, null, lines,
      role === 'required' && live && live.vetoed ? 'Vetoed: ' + live.vetoed : null));
    if (state2) nodes.append(svgEl('text', { class: 'dg-status ' + state2, x: X.gate + WID.gate - 10, y: gy - h / 2 + 18,
      'text-anchor': 'end' }, state2 === 'held' ? '✓ held' : '✗ failed'));
    edges.append(edge(X.gate + WID.gate, gy, X.clu, cluY, role === 'against' ? 'against' : ''));
  }

  const cluLines = [
    { t: c.name.replace(/^cluster\./, ''), cls: 'mono strong' },
    { t: c.title || '', cls: 'dim' },
    { t: (c.kind || 'symptom') + (c.decisive ? ', decisive' : ''), cls: 'muted' },
    { t: agg, cls: 'muted' },
  ];
  if (live) {
    cluLines.push({ t: live.vetoed ? 'membership 0% (vetoed)' : `membership ${pct(live.degree)}`, cls: 'strong' });
    if (binding) cluLines.push({ t: 'set by ' + binding.m.classifier, cls: 'dim' });
  }
  const ch = 22 + cluLines.length * 15;
  nodes.append(node(X.clu, cluY - ch / 2, WID.clu, ch, 'dg-cluster', null, cluLines,
    `${c.name}\n${AGG_TEXT[agg] || agg}${live && live.vetoed ? '\nVetoed: ' + live.vetoed : ''}`));

  root.append(edges, nodes);
  const legend = el('p', { class: 'muted' },
    live ? `Read left to right. Each edge shows the member's weight (or required floor) and its degree μ in ${state.an.dir}; ` +
      'thicker edges carry more. ' + (binding ? 'The highlighted member set the score. ' : '')
      : 'Read left to right: the condition each member tests and what it reads, the gate it passes, and how the gates combine. ' +
        'Analyse a collection to see its degrees on the edges. ',
    'Click a condition for its classifier; hover for the full definition.');
  return el('div', { class: 'diagram-wrap' }, root, legend);
}

// ---------------------------------------------------------------------------
// Logging in to the ticket server (an MCP server that wants OAuth)
// ---------------------------------------------------------------------------
//
// The same flow as `ashx mcp login`: the login page opens in a new tab, and
// the page polls until the browser has come back and the tokens are stored.

state.auth = null;

async function refreshAuth() {
  try { state.auth = await api('/api/mcp/auth'); } catch (e) { state.auth = { servers: [], error: e.message }; }
  const box = $('#mcp-auth');
  if (box) box.replaceChildren(authBadge());
  return state.auth;
}

// authBadge is the header indicator: only shown when a server needs a login.
function authBadge() {
  const servers = (state.auth && state.auth.servers) || [];
  if (!servers.length) return '';
  const out = servers.filter((s) => !s.logged_in);
  const label = out.length ? `Ticket server: log in` : `Ticket server: logged in`;
  return el('a', { class: 'auth-badge' + (out.length ? ' out' : ''), href: '#', title: servers.map((s) => s.server + ' — ' + s.url).join('\n'),
    onclick: (e) => { e.preventDefault(); dialog('Ticket server', authPanel()); } }, label);
}

// authPanel lists the servers that need a login, with Log in / Log out.
function authPanel() {
  const box = el('div', { class: 'auth-panel' });
  const draw = () => {
    const a = state.auth || { servers: [] };
    box.replaceChildren(el('div', {},
      a.error ? el('div', { class: 'note err' }, a.error) : null,
      !a.servers.length ? el('p', { class: 'muted' }, 'No MCP server in ash.json asks for a login.') : null,
      a.servers.map((s) => el('div', { class: 'auth-row' },
        el('div', {}, el('strong', { class: 'mono' }, s.server), el('div', { class: 'dim mono' }, s.url)),
        el('div', {}, s.in_progress && s.manual ? pasteBack(s)
          : s.in_progress ? [el('span', { class: 'spinner' }), 'waiting for the login in the other tab… ', el('a', { href: s.auth_url, target: '_blank', rel: 'noopener' }, 'open it again')]
          : s.logged_in ? el('span', {}, '✓ logged in', s.can_renew ? el('span', { class: 'dim' }, ' — renewed automatically') : '')
            : el('span', { class: 'dim' }, 'not logged in'),
          s.error ? el('div', { class: 'note err' }, s.error) : null),
        el('div', {}, !a.login_allowed ? el('span', { class: 'muted' }, `log in on the server: ashx mcp login ${s.server}`)
          : s.logged_in ? el('button', { onclick: () => act(s.server, true) }, 'Log out')
            : el('button', { class: 'primary', disabled: s.in_progress, onclick: () => act(s.server, false) }, 'Log in'))))));
  };
  // A hosted redirect URI sends the browser somewhere ASH cannot listen:
  // the person copies that address back here.
  const pasteBack = (s) => {
    const input = el('input', { placeholder: s.redirect + '?code=…', spellcheck: 'false', style: 'width:100%' });
    return el('div', {},
      el('div', { class: 'dim' }, 'After logging in (', el('a', { href: s.auth_url, target: '_blank', rel: 'noopener' }, 'open the login page'),
        '), the browser lands on ', el('span', { class: 'mono' }, s.redirect), '. Paste that whole address:'),
      el('form', { class: 'row', onsubmit: async (e) => {
        e.preventDefault();
        try { await api('/api/mcp/login', { server: s.server, callback: input.value }); } catch (err) {
          state.auth = { ...(state.auth || {}), error: err.message };
        }
        await refreshAuth(); draw();
      } }, input, el('button', { class: 'primary' }, 'Finish login')));
  };
  const act = async (server, logout) => {
    // Opened now, while the click still counts as the user's: a tab opened
    // after the request returns is often blocked as a popup.
    const tab = logout ? null : window.open('about:blank', '_blank');
    try {
      const r = await api('/api/mcp/login', { server, logout });
      if (r.auth_url) {
        if (tab) { tab.opener = null; tab.location = r.auth_url; } else window.open(r.auth_url, '_blank', 'noopener');
      }
    } catch (e) {
      if (tab) tab.close();
      state.auth = { ...(state.auth || {}), error: e.message }; draw(); return;
    }
    await refreshAuth(); draw();
    // Poll while a login is under way in the other tab; a pasted one
    // finishes from this page.
    for (let i = 0; i < 150 && (state.auth.servers || []).some((s) => s.in_progress && !s.manual); i++) {
      await new Promise((r) => setTimeout(r, 2000));
      await refreshAuth(); draw();
    }
  };
  refreshAuth().then(draw);
  draw();
  return box;
}

// ---------------------------------------------------------------------------
// start
// ---------------------------------------------------------------------------

window.addEventListener('hashchange', render);

(async function start() {
  render();
  try {
    state.meta = await api('/api/meta');
  } catch (e) {
    state.error = e.message;
    render();
    return;
  }
  let saved = {};
  try { saved = { dir: localStorage.getItem('ash.dir'), db: localStorage.getItem('ash.db') }; } catch { /* private window */ }
  const m = state.meta;
  state.dir = m.dir && m.dir !== '.' ? m.dir : saved.dir || '';
  state.db = m.db !== 'ash.db' ? m.db : saved.db || m.db;
  render();
  refreshAuth();
  refreshApprovals();
  connectEvents();
  try {
    const cat = await api('/api/catalogue');
    indexCatalogue(cat);
    state.cat = cat;
  } catch (e) {
    state.catError = e.message;
  }
  render();
})();
