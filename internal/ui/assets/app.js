/* The SennitFS web UI. Alpine's CSP build reads only simple expressions from the
   page, so whatever needs more is a method here. */
'use strict';

// ---- graphs

// An element of an SVG. The namespace is taken from the page.
function part(name, at, text) {
  const e = document.createElementNS(document.querySelector('svg').namespaceURI, name);
  for (const k in at) e.setAttribute(k, at[k]);
  if (text !== undefined) e.textContent = text;
  return e;
}

// A round number at or above x.
function roundUp(x) {
  const p = Math.pow(10, Math.floor(Math.log10(x)));
  return [1, 2, 4, 5, 10].find(n => n * p >= x * 0.999) * p;
}

// The frame of a graph over time: made once, then its content is replaced.
function frame(id, p) {
  const box = document.getElementById(id);
  if (!box || !box.clientWidth) return null;
  if (!box.g) {
    const svg = part('svg', { role: 'img', tabindex: 0 });
    const tip = document.createElement('div');
    tip.className = 'tip';
    tip.hidden = true;
    const wait = document.createElement('div');
    wait.className = 'wait';
    box.append(svg, tip, wait);
    box.g = { svg, tip, wait, at: null };
    const g = box.g;
    const move = x => { g.at = x; g.show(); };
    svg.addEventListener('pointermove', e => move(e.clientX - svg.getBoundingClientRect().left));
    svg.addEventListener('pointerleave', () => move(null));
    svg.addEventListener('blur', () => move(null));
    svg.addEventListener('keydown', e => {
      const by = { ArrowLeft: -1, ArrowRight: 1 }[e.key];
      if (!by) return;
      e.preventDefault();
      g.step(by);
    });
  }
  const g = box.g;
  g.wait.textContent = p.at.length < 2 ? 'Collecting data. The first points appear in a few seconds.' : '';
  g.svg.replaceChildren();
  g.w = g.svg.clientWidth;
  g.h = g.svg.clientHeight;
  g.end = Date.now();
  g.begin = g.end - p.seconds * 1000;
  return g;
}

function times(g, left, right, y, clock) {
  const n = g.w < 480 ? 3 : 5;
  for (let i = 0; i < n; i++) {
    const x = left + (right - left) * i / (n - 1);
    g.svg.append(part('text', { x, y, 'text-anchor': i === 0 ? 'start' : i === n - 1 ? 'end' : 'middle' }, clock(g.begin + (g.end - g.begin) * i / (n - 1)).slice(0, 5)));
  }
}

// What is pointed at: the line, the marks and the box with the values.
function pointer(g, p, xs, left, top, bottom, clock, rows, mark) {
  const layer = part('g', {});
  g.svg.append(layer);
  let now = -1;
  g.step = by => { g.at = xs[Math.max(0, Math.min(xs.length - 1, (now < 0 ? xs.length : now) + by))]; g.show(); };
  g.show = () => {
    layer.replaceChildren();
    now = -1;
    if (g.at === null || !xs.length) { g.tip.hidden = true; return; }
    for (let i = 0; i < xs.length; i++) if (now < 0 || Math.abs(xs[i] - g.at) < Math.abs(xs[now] - g.at)) now = i;
    const x = xs[now];
    layer.append(part('line', { x1: x, x2: x, y1: top, y2: bottom, class: 'g-cross' }));
    if (mark) mark(layer, now, x);
    const head = document.createElement('div');
    head.textContent = clock(p.at[now]);
    g.tip.replaceChildren(head, ...rows(now).map(([label, value, key]) => {
      const row = document.createElement('div'), k = document.createElement('i'), b = document.createElement('b'), s = document.createElement('span');
      k.className = 'key ' + key;
      b.textContent = value;
      s.textContent = label;
      s.className = 'dim';
      row.append(k, b, s);
      return row;
    }));
    g.tip.hidden = false;
    const w = g.tip.offsetWidth;
    g.tip.style.left = (x + 28 + w > g.w + 16 ? x + 4 - w : x + 28) + 'px';
  };
}

// graph draws lines over time. A place where nothing is known stays empty.
function graph(id, p, series, show, least, clock) {
  const g = frame(id, p);
  if (!g) return;
  const top = 8, bottom = g.h - 20, right = g.w - 2;
  let most = least;
  for (const [, l] of series) for (const v of l) if (v > most) most = v;
  most = roundUp(most);
  const ticks = [0, most / 2, most];
  const y = v => bottom - (bottom - top) * v / most;
  const labels = ticks.map(v => part('text', { x: 0, y: y(v) + 4 }, show(v)));
  g.svg.append(...labels);
  const left = Math.ceil(Math.max(...labels.map(t => t.getComputedTextLength()))) + 10;
  for (const v of ticks) g.svg.append(part('line', { x1: left, x2: right, y1: y(v), y2: y(v), class: 'g-grid' }));
  const xs = p.at.map(t => Math.max(left, left + (right - left) * (t - g.begin) / (g.end - g.begin)));
  // Further apart than this there was nothing taken: the server was off.
  const gap = Math.max(20000, p.seconds * 1000 / 240 * 3.5);
  for (const [, l, n] of series) {
    let run = [];
    const flush = () => {
      if (run.length) {
        const d = 'M' + run.map(i => xs[i].toFixed(1) + ' ' + y(l[i]).toFixed(1)).join('L');
        if (series.length === 1) g.svg.append(part('path', { d: d + 'V' + bottom + 'H' + xs[run[0]].toFixed(1) + 'z', class: 'g-area f' + n }));
        g.svg.append(part('path', { d: run.length === 1 ? d + 'h.1' : d, class: 'g-line l' + n }));
      }
      run = [];
    };
    l.forEach((v, i) => {
      if (v === null || (run.length && p.at[i] - p.at[i - 1] > gap)) flush();
      if (v !== null) run.push(i);
    });
    flush();
  }
  times(g, left, right, g.h - 3, clock);
  const value = v => (v === null ? 'unknown' : show(v));
  const last = p.at.length - 1;
  g.svg.setAttribute('aria-label', last < 0 ? 'No data yet' : series.map(([name, l]) => name + ' now ' + value(l[last])).join(', ') + '. Use the arrow keys to step through the values.');
  pointer(g, p, xs, left, top, bottom, clock, i => series.map(([name, l, n]) => [name, value(l[i]), 'key-' + n]),
    (layer, i, x) => { for (const [, l, n] of series) if (l[i] !== null) layer.append(part('circle', { cx: x, cy: y(l[i]), r: 5, class: 'g-dot f' + n })); });
  g.show();
}

// strip draws the health over time as a band.
function strip(id, p, name, clock) {
  const g = frame(id, p);
  if (!g) return;
  const right = g.w - 2, step = Math.max(p.seconds * 1000 / 240, 5000);
  const x = t => Math.max(0, right * (t - g.begin) / (g.end - g.begin));
  let i = 0;
  while (i < p.at.length) {
    let n = i;
    while (n + 1 < p.at.length && p.health[n + 1] === p.health[i] && p.at[n + 1] - p.at[n] < step * 3.5) n++;
    const a = x(p.at[i] - step), next = n + 1 < p.at.length && p.at[n + 1] - p.at[n] < step * 3.5;
    const b = next ? x(p.at[n + 1] - step) - 2 : x(p.at[n]);
    g.svg.append(part('rect', { x: a, y: 2, width: Math.max(2, b - a), height: 20, rx: 3, class: 'h' + p.health[i] }));
    i = n + 1;
  }
  times(g, 0, right, g.h - 3, clock);
  const last = p.at.length - 1;
  g.svg.setAttribute('aria-label', last < 0 ? 'No data yet' : 'Health now: ' + name(p.health[last]));
  pointer(g, p, p.at.map(x), 0, 0, 24, clock, k => [['', name(p.health[k]), ['hk0', 'hk1', 'hk2', ''][p.health[k]]]]);
  g.show();
}

document.addEventListener('alpine:init', () => {
  const every = 3000; // overview refresh, ms
  const staleAfter = 10000;
  const chosen = new Map(); // the files being uploaded, by id: Alpine must not wrap them
  let ids = 0;

  Alpine.data('sennit', () => ({
    screen: 'loading', // loading, login, app
    tab: 'overview',
    password: '',
    loginError: '',
    busy: false,
    notice: '',
    error: '',
    now: Date.now(),

    status: null,
    statusAt: 0,
    statusError: '',
    polling: false,

    buckets: null,
    bucketForm: null,
    formError: '',

    bucket: null, // the one that is open, as in buckets
    schedule: null,
    scheduleForm: null,
    lifeRules: null, // of the bucket that is open
    lifeForm: null,
    snapshots: null,
    uploads: [],
    dropping: false,
    snapshot: '',

    bucketName: '',
    path: '',
    crumbs: [],
    entries: null,
    next: '',

    users: null,
    userForm: null,
    secret: null,
    copied: '',
    passwordForm: null,
    me: { name: '', write: false, version: '' },
    loginName: '',
    nobody: false,

    theme: document.documentElement.dataset.theme || 'auto',
    ranges: [{ id: '15m', label: '15 min' }, { id: '1h', label: '1 hour' }, { id: '24h', label: '24 hours' }],
    range: '15m',
    past: null,
    historyError: '',
    asTable: false,
    rows: [],
    sizes: null,

    ask: { title: '', text: '', ok: '', kind: '', danger: false, target: null, value: 0, had: false, label: '', name: '', keep: '0', lock: false },
    noticeAt: 0,

    async init() {
      window.addEventListener('hashchange', () => this.route());
      document.addEventListener('visibilitychange', () => { if (!document.hidden) this.poll(); });
      setInterval(() => {
        this.now = Date.now();
        if (!this.notice) this.noticeAt = 0;
        else if (!this.noticeAt) this.noticeAt = this.now;
        else if (this.now - this.noticeAt > 6000) this.notice = '';
      }, 1000);
      window.addEventListener('beforeunload', (e) => { if (this.uploads.some((u) => u.state === 'sending')) e.preventDefault(); });
      setInterval(() => { if (!document.hidden) this.poll(); }, every);
      this.sizes = new ResizeObserver(() => this.draw());
      try {
        const s = await this.api('GET', 'api/session');
        if (s.authenticated) this.enter(s); else this.toLogin();
        this.nobody = s.empty;
      } catch (e) {
        this.toLogin();
        this.loginError = e.message;
      }
    },

    async api(method, url, body) {
      const opts = { method, headers: { 'X-SennitFS': '1' }, credentials: 'same-origin', cache: 'no-store', signal: AbortSignal.timeout(method === 'GET' ? 8000 : 40000) };
      if (body !== undefined) {
        opts.headers['Content-Type'] = 'application/json';
        opts.body = JSON.stringify(body);
      }
      let res, data = null;
      try {
        res = await fetch(url, opts);
        data = await res.json();
      } catch (e) {
        if (!res) throw new Error('Can’t reach the web UI server.');
      }
      if (res.status === 401 && url !== 'api/login') {
        this.toLogin();
        throw new Error('Please sign in again.');
      }
      if (!res.ok) throw new Error((data && data.error) || 'Request failed (' + res.status + ').');
      if (data === null) throw new Error('Can’t read the server’s response.');
      return data;
    },

    // ---- login

    toLogin() {
      this.screen = 'login';
      document.title = 'Sign in – SennitFS';
      this.status = null;
      this.statusAt = 0;
      this.buckets = this.entries = this.users = this.bucket = this.schedule = this.scheduleForm = this.snapshots = this.lifeRules = this.lifeForm = null;
      this.uploads.forEach((u) => { if (u.stop) u.stop(); });
      this.uploads = [];
      this.closeForm();
      this.closeSecret();
      this.closeAsk();
      this.focus(this.loginName ? 'password' : 'user');
    },

    async login() {
      this.busy = true;
      this.loginError = '';
      try {
        const s = await this.api('POST', 'api/login', { name: this.loginName, password: this.password });
        this.password = '';
        this.enter(s);
      } catch (e) {
        this.loginError = e.message;
        this.focus('password');
      }
      this.busy = false;
    },

    async logout() {
      try {
        await this.api('POST', 'api/logout');
        this.toLogin();
      } catch (e) {
        this.error = e.message;
      }
    },

    enter(who) {
      this.me = who;
      this.nobody = false;
      this.screen = 'app';
      this.route();
      this.poll();
    },

    skip() {
      document.getElementById('main').focus();
    },

    focus(id) {
      setTimeout(() => { const el = document.getElementById(id); if (el) el.focus(); }, 30);
    },

    // ---- navigation

    route() {
      if (this.screen !== 'app') return;
      const parts = location.hash.replace(/^#\/?/, '').split('/');
      this.error = this.notice = '';
      this.closeForm();
      if (['files', 'snapshots', 'settings'].includes(parts[0]) && parts[1]) {
        this.tab = parts[0];
        const name = decodeURIComponent(parts[1]);
        if (name !== this.bucketName) this.uploads = this.uploads.filter((u) => u.state === 'sending');
        this.bucketName = name;
        this.path = parts[0] === 'files' ? parts.slice(2).join('/') : '';
        this.entries = this.snapshots = this.schedule = this.scheduleForm = this.bucket = this.lifeRules = this.lifeForm = null;
        this.crumbs = [];
        this.next = this.snapshot = '';
        this.reload();
      } else if (parts[0] === 'buckets') {
        this.tab = 'buckets';
        this.loadBuckets();
      } else if (parts[0] === 'users' && this.me.write) {
        this.tab = 'users';
        this.loadUsers();
      } else {
        this.tab = parts[0] === 'servers' ? 'servers' : 'overview';
      }
      const part = { overview: 'Overview', servers: 'Servers', buckets: 'Buckets', users: 'Users', files: 'Files of ', snapshots: 'Snapshots of ', settings: 'Settings of ' }[this.tab];
      document.title = part + (this.inBucket() ? this.bucketName : '') + ' – SennitFS';
      window.scrollTo(0, 0);
    },

    // What the open part of a bucket shows, again.
    reload() {
      if (this.tab === 'files') return this.loadFiles();
      if (this.tab === 'snapshots') return this.loadSnapshots();
      return this.loadSettings();
    },

    bucketHeading() {
      return { files: 'Files of ', snapshots: 'Snapshots of ', settings: 'Settings of ' }[this.tab] + this.bucketName;
    },

    inBucket() {
      return ['files', 'snapshots', 'settings'].includes(this.tab);
    },

    current(t) {
      return this.tab === t || (t === 'buckets' && this.inBucket()) ? 'page' : false;
    },

    // The files of a snapshot belong to the snapshots.
    part(t) {
      return (this.tab === 'files' && this.snapshot ? 'snapshots' : this.tab) === t ? 'page' : false;
    },

    // ---- overview

    async poll() {
      if (this.screen !== 'app' || this.polling) return;
      this.polling = true;
      try {
        const s = await this.api('GET', 'api/overview');
        if (this.screen === 'app') {
          this.status = s;
          this.statusAt = Date.now();
          this.statusError = '';
        }
      } catch (e) {
        this.statusError = e.message;
      }
      this.now = Date.now();
      this.polling = false;
      if (this.tab === 'overview') this.loadHistory();
    },

    stale() {
      return this.statusError !== '' || (this.statusAt > 0 && this.now - this.statusAt > staleAfter);
    },

    staleText() {
      const why = this.statusError || 'No recent update.';
      if (!this.statusAt) return why + ' There is no data to show yet.';
      return why + ' You are seeing data from ' + this.clock(this.statusAt) + ', ' + this.seconds((this.now - this.statusAt) / 1000) + ' ago, which may be out of date.';
    },

    health() {
      if (this.stale()) return 'Not responding';
      if (!this.status) return 'Loading';
      const bad = this.status.alerts.filter(a => a.level === 'bad').length;
      if (bad) return bad === 1 ? '1 problem' : bad + ' problems';
      return this.status.alerts.length ? 'Warnings' : 'Healthy';
    },

    healthClass() {
      if (this.stale()) return 'pill-bad';
      if (!this.status) return '';
      if (this.status.alerts.some(a => a.level === 'bad')) return 'pill-bad';
      return this.status.alerts.length ? 'pill-warn' : 'pill-good';
    },

    level() {
      if (!this.status) return '';
      if (this.status.alerts.some(a => a.level === 'bad')) return 'bad';
      return this.status.alerts.length ? 'warn' : 'good';
    },

    lasting(a) {
      return 'For ' + this.seconds((this.now - a.since) / 1000) + '.';
    },

    signClass() {
      return 'sign-' + this.level();
    },

    verdict() {
      return { good: 'Everything is healthy', warn: 'Working, but needs attention', bad: 'There is a problem' }[this.level()];
    },

    summary() {
      const s = this.status;
      const some = (n, all, one, many) => n + ' of ' + all + ' ' + (all === 1 ? one : many);
      const disks = s.servers.flatMap(x => x.disks);
      return some(s.masters.filter(m => m.reachable).length, s.masters.length, 'master', 'masters') + ', ' +
        some(s.servers.filter(x => x.up).length, s.servers.length, 'chunk server', 'chunk servers') + ' and ' +
        some(disks.filter(d => d.up).length, disks.length, 'disk', 'disks') + ' are up.';
    },

    // ---- figures and graphs

    rate(x) {
      return x === null || x === undefined ? '–' : this.bytes(x) + '/s';
    },

    nowRate(what) {
      const l = this.status.servers.map(s => s[what]).filter(x => x !== null);
      return l.length ? this.rate(l.reduce((a, b) => a + b, 0)) : '–';
    },

    // How many of something there are a second.
    times(x, what) {
      return (x === null || x === undefined ? '–' : this.number(Math.round(x))) + ' ' + what + '/s';
    },

    nowTimes(what) {
      const l = this.status.servers.map(s => s[what]).filter(x => x !== null);
      return l.length ? l.reduce((a, b) => a + b, 0) : null;
    },

    iops() {
      const r = this.nowTimes('reads'), w = this.nowTimes('writes');
      return r === null ? '–' : this.number(Math.round(r + w));
    },

    iopsText() {
      return this.times(this.nowTimes('reads'), 'reads') + ', ' + this.times(this.nowTimes('writes'), 'writes');
    },

    lockedText() {
      return this.number(this.status.locked) + (this.status.locked >= 10000 ? '+' : '');
    },

    // Raw: every copy counts, and so do other files on the disks.
    space() {
      let total = 0, free = 0, own = 0, disks = 0;
      for (const s of this.status.servers) for (const d of s.disks) if (d.up) { total += d.total; free += d.free; own += d.used; disks++; }
      return { total, free, own, disks, used: total - free };
    },

    spacePercent() {
      const s = this.space();
      return s.total ? Math.round(s.used / s.total * 100) : 0;
    },

    spaceText() {
      const s = this.space();
      return s.total ? this.bytes(s.own) + ' of ' + this.bytes(s.total) : '–';
    },

    spaceNote() {
      const s = this.space();
      if (!s.total) return '';
      const other = Math.max(s.used - s.own, 0);
      return s.disks + (s.disks === 1 ? ' disk' : ' disks') + ', including all copies. ' + this.bytes(s.free) + ' free' + (other > s.total / 100 ? ', ' + this.bytes(other) + ' other files and reserved.' : '.');
    },

    serversText() {
      const s = this.status.servers;
      return s.length ? s.filter(x => x.up).length + ' of ' + s.length + ' up' : '';
    },

    nextTheme() {
      const l = ['auto', 'light', 'dark'];
      this.theme = l[(l.indexOf(this.theme) + 1) % 3];
      const root = document.documentElement;
      if (this.theme === 'auto') delete root.dataset.theme; else root.dataset.theme = this.theme;
      try { localStorage.setItem('sennit-theme', this.theme); } catch (e) { /* only for this visit then */ }
    },

    themeLabel() {
      return { auto: 'Theme: same as system', light: 'Theme: light', dark: 'Theme: dark' }[this.theme];
    },

    setRange(r) {
      this.range = r;
      this.loadHistory();
    },

    toggleTable() {
      this.asTable = !this.asTable;
      this.makeRows();
      this.$nextTick(() => this.draw());
    },

    async loadHistory() {
      const r = this.range;
      try {
        const p = await this.api('GET', 'api/history?last=' + r);
        if (r !== this.range) return;
        this.past = p;
        this.historyError = '';
      } catch (e) {
        this.historyError = 'Can’t update the graphs. ' + e.message;
        return;
      }
      this.makeRows();
      this.$nextTick(() => {
        const charts = document.querySelector('.charts');
        if (charts) this.sizes.observe(charts); // it may have no size yet
        this.draw();
      });
    },

    healthName(h) {
      return ['Healthy', 'Warning', 'Problem', 'No data'][h];
    },

    makeRows() {
      if (!this.asTable || !this.past) { this.rows = []; return; }
      const p = this.past, many = x => (x === null ? '–' : this.perSecond(x));
      this.rows = p.at.map((at, i) => ({
        at, time: this.clock(at), health: this.healthName(p.health[i]), read: this.rate(p.read[i]), written: this.rate(p.written[i]),
        copied: this.rate(p.copied[i]), reads: many(p.reads[i]), writes: many(p.writes[i]), queries: many(p.queries[i]), changes: many(p.changes[i]), under: p.under[i] === null ? '–' : this.number(Math.round(p.under[i])),
      })).reverse();
    },

    perSecond(x) {
      return (x < 10 ? Number(x.toFixed(1)) : Math.round(x)).toLocaleString('en-GB') + '/s';
    },

    draw() {
      if (!this.past || this.tab !== 'overview' || this.asTable) return;
      const p = this.past;
      const whole = x => this.number(Math.round(x));
      graph('g-traffic', p, [['Read', p.read, 1], ['Write', p.written, 2], ['Copied', p.copied, 3]], x => this.bytes(x) + '/s', 1e6, x => this.clock(x));
      graph('g-iops', p, [['Reads', p.reads, 1], ['Writes', p.writes, 2]], x => this.perSecond(x), 10, x => this.clock(x));
      graph('g-requests', p, [['Lookups', p.queries, 1], ['Changes', p.changes, 2]], x => this.perSecond(x), 10, x => this.clock(x));
      graph('g-under', p, [['Too few copies', p.under, 1]], whole, 10, x => this.clock(x));
      strip('g-health', p, h => this.healthName(h), x => this.clock(x));
    },

    // ---- the rest of the overview

    // Counts from before the first full round may be short, so none isn't
    // shown as zero.
    count(k) {
      const r = this.status.repair;
      return !r.checked && !r[k] ? '–' : this.number(r[k]);
    },

    checkedText() {
      const r = this.status.repair;
      return r.checked ? this.number(r.scanned) + ' chunks, checked ' + this.ago(r.checked) : 'First check not finished yet';
    },

    unusedLabel() {
      const r = this.status.repair;
      if (!r.unused || !r.unusedNext) return 'To be deleted';
      const left = (r.unusedNext - this.now) / 1000;
      return 'To be deleted (' + (left > 60 ? this.seconds(left) : 'soon') + ')';
    },

    // It comes and goes by itself, so it has a place where it moves nothing.
    balanceText() {
      const b = this.status.balance;
      if (b.moving && b.left) return 'Rebalancing storage, about ' + this.bytes(b.left) + ' left';
      if (b.asked) return 'Rebalancing storage, looking for chunks to move';
      if (!b.ended || this.now - b.ended > 600000) return '';
      const moved = b.ends ? this.number(b.ends) + (b.ends === 1 ? ' chunk' : ' chunks') + ' moved. ' : '';
      if (!b.stuck) return 'Rebalancing finished. ' + (moved || 'The disks are already balanced.');
      return (moved ? 'Rebalancing finished. ' + moved + 'No more' : 'No') + ' chunks can be moved: the emptier servers already have a copy, or the space is taken by other files.';
    },

    // What somebody began, and is told of until they end it.
    workText() {
      const b = this.status.balance;
      const t = b.maintenance ? ['Maintenance: Until you end it, the cluster will not rebalance storage or repair under-replicated chunks.'] : [];
      for (const d of b.drains) {
        const what = d.server + (d.disk ? ' ' + d.disk : '');
        t.push('Draining ' + what + ': ' + (!d.known ? 'counting chunks.' : d.left ? this.number(d.left) + ' chunks left' + (d.copied ? ', already copied elsewhere, now being deleted here.' : '.') : 'finished, it is safe to remove.'));
      }
      return t.join(' ');
    },

    masterClass(m) {
      if (!m.reachable) return 'pill-bad';
      if (m.mode === 'active') return 'pill-good';
      return m.mode === 'following' ? '' : 'pill-warn';
    },

    masterMode(m) {
      return m.reachable ? m.mode : 'unreachable';
    },

    // publicAddr is the address of a master or chunk server, and says which of two it is.
    publicAddr(x) {
      return (x.storageAddr ? 'Public: ' : '') + x.addr;
    },

    behind(m) {
      if (!m.reachable) return 'last seen ' + this.seconds(m.seenAgo) + ' ago';
      return m.behind ? this.number(m.behind) + ' behind' : 'up to date';
    },

    serverState(s) {
      if (!s.up) return 'down ' + this.seconds(s.downFor);
      return s.draining ? 'draining' : 'up';
    },

    serverClass(s) {
      if (!s.up) return 'pill-bad';
      return s.draining ? 'pill-warn' : 'pill-good';
    },

    diskState(d) {
      if (d.error) return d.error;
      return d.up ? '' : 'not available';
    },

    diskPercent(d) {
      return d.total ? Math.round((d.total - d.free) / d.total * 100) : 0;
    },

    diskText(d) {
      if (!d.total) return 'size unknown';
      return this.bytes(d.used) + ' used, ' + this.bytes(d.free) + ' free';
    },

    diskOtherText(d) {
      const other = this.diskOther(d);
      return other > d.total / 200 ? this.bytes(other) + ' other files and reserved' : '';
    },

    // What isn't ours, with what the filesystem keeps for root.
    diskOther(d) {
      return Math.max(d.total - d.free - d.used, 0);
    },

    diskPart(d, n) {
      return d.total ? Math.min(n / d.total * 100, 100) : 0;
    },

    // Nothing that is being drained offers to be drained again: not a server
    // whose disks all are, nor a disk of a server that is. For a single disk the
    // server's button does.
    canDrain(s) {
      return s.draining || !s.disks.length || s.disks.some((d) => !d.draining);
    },

    canDrainDisk(s, d) {
      return !s.draining && (d.draining || s.disks.length > 1);
    },

    askDrain(s) {
      const drain = !s.draining;
      this.open({
        kind: 'drain', target: { id: s.id, drain }, danger: drain,
        title: (drain ? 'Drain ' : 'Stop draining ') + s.id + '?',
        text: drain ? 'Its chunks are copied to other servers, and it gets no new ones. This moves data over the network.'
          : 'It can get new chunks again.',
        ok: drain ? 'Drain' : 'Stop draining',
      });
    },

    askMaintenance() {
      const on = !this.status.balance.maintenance;
      this.open({
        kind: 'maintenance', target: on, danger: false,
        title: on ? 'Begin maintenance?' : 'End maintenance?',
        text: on ? 'Until you end it, the cluster will not rebalance storage or repair under-replicated chunks, even if a disk fails. Files can still be read and written, and draining still works.'
          : 'The cluster will repair under-replicated chunks and rebalance storage again.',
        ok: on ? 'Begin' : 'End',
      });
    },

    askBalance() {
      const on = !this.status.balance.asked;
      this.open({
        kind: 'balance', target: on, danger: false,
        title: on ? 'Balance the disks now?' : 'Stop balancing?',
        text: on ? 'Moves chunks until all disks are equally full for their size, even if the difference is small. This moves data over the network.'
          : 'Chunks that have already moved stay where they are. The cluster still rebalances larger differences automatically.',
        ok: on ? 'Balance now' : 'Stop',
      });
    },

    askDrainDisk(s, d) {
      const drain = !d.draining, name = d.path || d.id;
      this.open({
        kind: 'drain', target: { id: s.id, disk: d.id, name: name + ' on ' + s.id, drain }, danger: drain,
        title: (drain ? 'Drain ' : 'Stop draining ') + name + ' on ' + s.id + '?',
        text: drain ? 'Its chunks are moved to other disks, and it gets no new ones. The other disks of ' + s.id + ' stay in use.'
          : 'It can get new chunks again.',
        ok: drain ? 'Drain disk' : 'Stop draining',
      });
    },

    diskDrain(s, d) {
      const x = this.status.balance.drains.find((x) => x.server === s.id && (x.disk === d.path || x.disk === d.id));
      if (!x || !x.known) return 'draining';
      return x.left ? 'draining, ' + this.number(x.left) + ' chunks left' : 'drained, safe to remove';
    },

    // ---- buckets

    async loadBuckets() {
      try {
        this.buckets = await this.api('GET', 'api/buckets');
      } catch (e) {
        this.error = e.message;
      }
    },

    newBucket() {
      this.error = this.notice = '';
      const machines = new Set(((this.status && this.status.servers) || []).map(s => s.machine)).size;
      this.bucketForm = { was: '', name: '', rule: machines === 1 ? '1' : '2', writeCopies: 2, archiveRule: '', archiveDays: 7, quota: '', quotaUnit: '1000000000', permissions: 'bucket', chunkSize: '0', uid: 0, gid: 0, fileMode: '0644', dirMode: '0755', ...this.objectsOf(null) };
      this.openForm('bucket-dialog', 'b-name');
    },

    editBucket(b) {
      this.bucketForm = { was: b.name, name: b.name, rule: b.rule, writeCopies: b.writeCopies, archiveRule: b.archive ? b.archive.rule : '', archiveDays: b.archive ? b.archive.after / 86400 : 7, permissions: b.posix ? 'posix' : 'bucket', had: b.posix ? 'posix' : 'bucket', ...this.inSize(b.quota), ...this.objectsOf(b) };
      this.openForm('bucket-dialog', 'b-rule');
    },

    editsBucket() {
      return this.bucketForm.was !== '';
    },

    hasIds() {
      return this.userForm.hadIds;
    },

    // What is wrong in a part that is folded up has to be seen.
    showInvalid(e) {
      e.target.closest('details').open = true;
    },

    bucketTitle() {
      return this.bucketForm.was ? 'Edit bucket ' + this.bucketForm.was : 'New bucket';
    },

    async saveBucket() {
      const f = this.bucketForm;
      const body = { rule: f.rule, writeCopies: Math.min(f.writeCopies, this.total(f.rule)), archive: this.archiveOf(f), quota: Math.round((Number(f.quota) || 0) * f.quotaUnit), posix: f.permissions === 'posix', ...this.objectsAsked(f) };
      const ok = await this.submit(() => {
        if (f.was) return this.api('PATCH', 'api/buckets/' + encodeURIComponent(f.was), body);
        return this.api('POST', 'api/buckets', Object.assign(body, { name: f.name, chunkSize: Number(f.chunkSize), uid: Number(f.uid), gid: Number(f.gid), fileMode: f.fileMode, dirMode: f.dirMode }));
      });
      if (!ok) return;
      this.notice = 'Bucket ' + f.name + (f.was ? ' saved.' : ' created.');
      if (this.tab === 'settings') this.loadSettings();
      else this.loadBuckets();
    },

    // ---- versions and locks

    objectsOf(b) {
      const versioning = b ? b.versioning : 'off';
      const mode = b && b.lock ? b.lock.mode || 'on' : 'off';
      const days = (b && b.lock && b.lock.days) || 30;
      return { versioning, hadVersioning: versioning, lockMode: mode, hadLock: mode, lockDays: days, hadDays: days };
    },

    locksAll() {
      return ['governance', 'compliance'].includes(this.bucketForm.lockMode);
    },

    // What can be locked has versions.
    lockChanged() {
      if (this.bucketForm.lockMode !== 'off') this.bucketForm.versioning = 'on';
    },

    // Only what was changed is asked for.
    objectsAsked(f) {
      const out = {};
      if (f.versioning !== f.hadVersioning) out.versioning = f.versioning;
      if (f.lockMode !== f.hadLock || (this.locksAll() && Number(f.lockDays) !== f.hadDays)) {
        out.lock = this.locksAll() ? { mode: f.lockMode, days: Number(f.lockDays) } : { mode: '', days: 0 };
      }
      return out;
    },

    versionsFact() {
      const b = this.bucket;
      const kept = { off: 'off', on: 'on', suspended: 'paused' }[b.versioning];
      return kept + (b.oldVersions ? ', ' + b.oldVersions.toLocaleString() + (b.oldVersions === 1 ? ' old version (' : ' old versions (') + this.bytes(b.oldBytes) + ')' : '');
    },

    lockFact() {
      const l = this.bucket.lock;
      if (!l) return 'off';
      return l.mode ? 'all new uploads, for ' + l.days + (l.days === 1 ? ' day (' : ' days (') + l.mode + ' mode)' : 'on, only files that S3 clients choose to lock';
    },

    askDeleteVersions() {
      this.open({ kind: 'versions', danger: true, title: 'Delete old versions of ' + this.bucketName + '?', text: 'You will no longer be able to get back files that were replaced or deleted, unless a snapshot has them.', ok: 'Delete old versions' });
    },

    // A quota in the largest unit that keeps it short.
    inSize(n) {
      const unit = [1e12, 1e9, 1e6].find((u) => n >= u && n % (u / 1000) === 0) || 1e6;
      return { quota: n ? n / unit : '', quotaUnit: String(unit) };
    },

    // What a change of them means for who uses the bucket now.
    permissionsNote() {
      const f = this.bucketForm;
      if (!f.was || f.permissions === f.had) return '';
      if (f.permissions === 'bucket') return 'Everyone with access to this bucket will be able to open all its files over S3, no matter who owns them.';
      return 'Users without a user id will lose access immediately. Other users get access by the current owner, group and mode of each file. To change those, use chown and chmod on a mount.';
    },

    quotaPercent(b) {
      return Math.min(100, Math.round((b.bytes + b.oldBytes) / b.quota * 100));
    },

    quotaFact(b) {
      return b.quota ? this.bytes(b.bytes + b.oldBytes) + ' of ' + this.bytes(b.quota) : 'none';
    },

    // How many copies a rule such as "2 dc=mel, 1 dc=syd" asks for.
    total(rule) {
      return rule.split(',').reduce((n, x) => n + (parseInt(x, 10) || 0), 0) || 1;
    },

    archiveOf(f) {
      if (!f.archiveRule.trim()) return { rule: '' };
      return { rule: f.archiveRule, after: Math.round(f.archiveDays * 86400) };
    },

    copiesText(b) {
      return b.rule + (b.writeCopies < b.copies ? ' (' + b.writeCopies + ' written first)' : '');
    },

    archiveText(b) {
      return b.archive ? 'archive: ' + b.archive.rule + ' after ' + Math.round(b.archive.after / 8640) / 10 + ' days' : '';
    },

    tagsText() {
      const l = new Set();
      for (const s of (this.status && this.status.servers) || []) {
        s.tags.forEach((t) => l.add(t));
        s.disks.forEach((d) => d.tags.forEach((t) => l.add(t)));
      }
      return l.size ? 'Available tags: ' + [...l].sort().join(', ') + '.' : 'No tags yet. You can add them on the Servers page.';
    },

    askTags(s, d) {
      const name = d ? (d.path || d.id) + ' on ' + s.id : s.id;
      this.open({
        kind: 'tags', target: { id: s.id, disk: d ? d.id : '', name }, value: (d || s).tags.join(' '), title: 'Tags for ' + name,
        text: 'Words separated by spaces, like ' + (d ? 'ssd' : 'dc=mel rack=1') + '. ' + (d ? 'The disk also has the tags of its server. ' : 'They apply to all its disks. ') + 'Changing tags moves the copies of buckets that use them.',
        ok: 'Save tags',
      });
    },

    bucketLink(part, name) {
      return '#/' + part + '/' + encodeURIComponent(name);
    },

    // ---- one bucket: its settings

    bucketURL(rest) {
      return 'api/buckets/' + encodeURIComponent(this.bucketName) + (rest || '');
    },

    async loadSettings() {
      const name = this.bucketName;
      try {
        const [l, rules] = await Promise.all([this.api('GET', 'api/buckets'), this.api('GET', this.bucketURL('/lifecycle'))]);
        if (name !== this.bucketName || this.tab !== 'settings') return;
        const b = l.find((x) => x.name === name);
        if (!b) throw new Error('There is no bucket ' + name + '.');
        this.bucket = b;
        this.lifeRules = rules;
      } catch (e) {
        this.error = e.message;
      }
    },

    archiveFact() {
      const a = this.bucket.archive;
      return a ? a.rule + ' after ' + Math.round(a.after / 8640) / 10 + ' days' : 'none';
    },

    chunkText(b) {
      if (!b.chunkSize) return 'cluster default';
      return b.chunkSize >= 1048576 ? b.chunkSize / 1048576 + ' MiB' : b.chunkSize / 1024 + ' KiB';
    },

    askDeleteBucket() {
      this.open({ kind: 'bucket', target: this.bucketName, danger: true, title: 'Delete bucket ' + this.bucketName + '?', text: 'Only an empty bucket can be deleted. This can’t be undone.', ok: 'Delete bucket' });
    },

    // ---- one bucket: what is deleted when it is old

    lifeText(r) {
      return (r.off ? 'Off. ' : '') + (r.which === 'all' ? 'Whole bucket' : r.which) + ': ' + r.what + '.';
    },

    // One with what can only be set over S3 or on the command line keeps that.
    lifeRow(r) {
      const n = (x) => x || '';
      const more = [];
      for (const [k, v] of Object.entries(r.tags || {})) more.push('tag ' + k + '=' + v);
      if (r.min) more.push('files of at least ' + r.min + ' bytes');
      if (r.max) more.push('files smaller than ' + r.max + ' bytes');
      if (r.from) more.push('files are deleted from ' + r.from);
      if (r.markers) more.push('delete markers are removed with the last version');
      if (r.off) more.push('switched off');
      return { id: 'life-' + (++ids), was: r, more: more.length ? 'Also set, outside this web UI: ' + more.join(', ') + '.' : '', prefix: r.prefix, days: n(r.days), oldDays: n(r.oldDays), oldKeep: n(r.oldKeep), uploads: n(r.uploads) };
    },

    editLife() {
      this.lifeForm = { rows: this.lifeRules.map((r) => this.lifeRow(r)) };
      if (!this.lifeForm.rows.length) this.addLife();
      this.openForm('life-dialog');
    },

    addLife() {
      this.lifeForm.rows.push(this.lifeRow({ name: '', prefix: '' }));
    },

    dropLife(r) {
      this.lifeForm.rows = this.lifeForm.rows.filter((x) => x.id !== r.id);
    },

    lifeNote() {
      return this.lifeForm.rows.some((r) => r.days) ? 'Files that are already old enough will be deleted right after you save.' : '';
    },

    async saveLife() {
      const names = new Set(this.lifeForm.rows.map((r) => r.was.name));
      const rules = this.lifeForm.rows.map((r) => {
        let name = r.was.name;
        for (let k = 1; !name; k++) {
          if (!names.has('rule-' + k)) names.add(name = 'rule-' + k);
        }
        return Object.assign({}, r.was, { name, prefix: r.prefix, days: Number(r.days), oldDays: Number(r.oldDays), oldKeep: r.oldDays ? Number(r.oldKeep) : 0, uploads: Number(r.uploads) });
      });
      if (!await this.submit(() => this.api('PUT', this.bucketURL('/lifecycle'), rules))) return;
      this.notice = rules.length ? 'Rules saved.' : 'Automatic deletion is off.';
      this.loadSettings();
    },

    // ---- one bucket: its snapshots

    async loadSnapshots() {
      const name = this.bucketName;
      try {
        const l = await this.api('GET', this.bucketURL('/snapshots'));
        if (name !== this.bucketName || this.tab !== 'snapshots') return;
        this.schedule = l.schedule;
        this.snapshots = l.snapshots;
      } catch (e) {
        this.error = e.message;
      }
    },

    scheduled() {
      return !!(this.schedule && this.schedule.rules.length);
    },

    // The largest unit that a time is a whole number of.
    inUnits(s) {
      const unit = [604800, 86400, 3600, 60].find((u) => s % u === 0) || 60;
      return { n: Math.max(1, Math.round(s / unit)), unit };
    },

    spanText(s, one) {
      const { n, unit } = this.inUnits(s);
      const name = { 604800: 'week', 86400: 'day', 3600: 'hour', 60: 'minute' }[unit];
      return n === 1 ? one + name : n + ' ' + name + 's';
    },

    ruleText(r) {
      return 'Every ' + this.spanText(r.every, '') + ', kept for ' + this.spanText(r.keep, '1 ') + (r.lock ? ', locked' : '');
    },

    ruleRow(every, keep, lock = false) {
      const e = this.inUnits(every), k = this.inUnits(keep);
      return { id: 'rule-' + (++ids), every: e.n, everyUnit: String(e.unit), keep: k.n, keepUnit: String(k.unit), lock };
    },

    editSchedule() {
      this.scheduleForm = { folder: this.schedule.folder, rows: this.schedule.rules.map((r) => this.ruleRow(r.every, r.keep, r.lock)) };
      if (!this.scheduleForm.rows.length) this.commonRules();
      this.openForm('schedule-dialog');
    },

    commonRules() {
      this.scheduleForm.rows = [this.ruleRow(3600, 2 * 86400), this.ruleRow(86400, 30 * 86400), this.ruleRow(604800, 12 * 604800)];
    },

    addRule() {
      this.scheduleForm.rows.push(this.ruleRow(86400, 30 * 86400));
    },

    dropRule(r) {
      this.scheduleForm.rows = this.scheduleForm.rows.filter((x) => x.id !== r.id);
    },

    async saveSchedule() {
      const f = this.scheduleForm;
      const rules = f.rows.map((r) => ({ every: Math.round(r.every * r.everyUnit), keep: Math.round(r.keep * r.keepUnit), lock: r.lock }));
      if (!await this.submit(() => this.api('PUT', this.bucketURL('/snapshots'), { folder: f.folder, rules }))) return;
      this.notice = rules.length ? 'Schedule saved.' : 'Schedule removed. Existing snapshots are kept until their time is over.';
      this.loadSnapshots();
    },

    snapshotsText() {
      const n = this.snapshots ? this.snapshots.length : 0;
      return n ? this.number(n) + ', newest ' + this.ago(this.snapshots[0].at) : '';
    },

    untilText(x) {
      if (x.send) return 'the next send';
      if (!x.until) return 'someone deletes it';
      return this.date(x.until) + (!this.isLocked(x) ? '' : x.locked === x.until ? ', locked' : ', locked until ' + this.date(x.locked));
    },

    isLocked(x) {
      return x.locked > this.now;
    },

    askSnapshot() {
      this.open({ kind: 'snapshot', title: 'New snapshot of ' + this.bucketName, text: 'The snapshot is ready immediately, and its files can’t be changed.', label: 'Name (leave empty to use the current time)', name: '', keep: '2592000', lock: false, ok: 'Create snapshot' });
      this.focus('ask-text');
    },

    asksKeep() {
      return this.ask.kind === 'snapshot';
    },

    askDeleteSnapshot(x) {
      this.open({ kind: 'unsnapshot', target: x.name, danger: true, title: 'Delete snapshot ' + x.name + '?', text: 'Files that only this snapshot still has, such as files deleted since, will be lost. This can’t be undone.', ok: 'Delete snapshot' });
    },

    snapshotTitle() {
      return this.snapshot === 'all' ? 'Snapshots of this bucket.' : 'Snapshot ' + this.snapshot + '.';
    },

    canRestore(e) {
      return this.me.write && this.snapshot !== '' && (e.kind === 'dir' || e.kind === 'file' || e.kind === 'link');
    },

    // It goes beside where it was, with a name that shows what it is.
    askRestore(e) {
      const folder = this.crumbs.slice(2).map((c) => c.name).join('/');
      const dot = e.kind === 'file' ? e.name.lastIndexOf('.') : -1;
      const name = dot > 0 ? e.name.slice(0, dot) + '-restored' + e.name.slice(dot) : e.name + '-restored';
      this.open({ kind: 'restore', target: this.join(e.key), title: 'Restore ' + e.name, text: 'This adds a copy to the bucket ' + this.bucketName + '. Current files are not changed.', label: 'Restore as', name: folder ? folder + '/' + name : name, ok: 'Restore' });
      this.focus('ask-text');
    },

    // ---- uploading

    pickFiles() {
      document.getElementById('pick').click();
    },

    picked() {
      const field = document.getElementById('pick');
      this.upload([...field.files]);
      field.value = '';
    },

    canDrop() {
      return this.me.write && !this.snapshot && this.entries !== null;
    },

    dragOver() {
      this.dropping = this.canDrop();
    },

    dragLeave() {
      this.dropping = false;
    },

    dropped(ev) {
      this.dropping = false;
      if (!this.canDrop()) return;
      // A folder that is dropped looks like a file that can't be read.
      const items = [...ev.dataTransfer.items].filter((x) => x.kind === 'file');
      const folder = items.some((x) => x.webkitGetAsEntry && x.webkitGetAsEntry() && x.webkitGetAsEntry().isDirectory);
      if (folder) {
        this.error = 'You can’t upload folders here. Use a mount, NFS or S3 instead.';
        return;
      }
      this.upload([...ev.dataTransfer.files]);
    },

    upload(files) {
      this.error = '';
      this.uploads = this.uploads.filter((u) => u.state !== 'done');
      for (const file of files) {
        this.uploads.push({ id: 'upload-' + (++ids), name: file.name, size: file.size, percent: 0, state: 'waiting', why: '', taken: false, replace: false, url: this.filesURL('files', this.path) + '&name=' + encodeURIComponent(file.name), at: this.bucketName + '/' + this.path, stop: null });
        chosen.set('upload-' + ids, file);
      }
      this.sendNext();
    },

    // One at a time, in order.
    sendNext() {
      const u = this.uploads.find((x) => x.state === 'waiting');
      if (!u || this.uploads.some((x) => x.state === 'sending')) return;
      const req = new XMLHttpRequest();
      u.state = 'sending';
      u.stop = () => req.abort();
      const end = (state, why) => {
        u.state = state;
        u.why = why;
        u.stop = null;
        if (state === 'done') chosen.delete(u.id);
        if (u.at === this.bucketName + '/' + this.path && this.tab === 'files' && !this.uploads.some((x) => x.state === 'waiting')) this.loadFiles();
        this.sendNext();
      };
      req.upload.onprogress = (e) => { if (e.lengthComputable && e.total) u.percent = Math.round(e.loaded / e.total * 100); };
      req.onload = () => {
        let said = '';
        try { said = JSON.parse(req.responseText).error; } catch (e) { /* no answer of ours */ }
        if (req.status === 401) this.toLogin();
        u.taken = req.status === 409 && !u.replace;
        if (req.status < 300) end('done', ''); else end('failed', said || 'Failed (' + req.status + ').');
      };
      req.onerror = () => end('failed', 'The connection was lost, or the file couldn’t be read.');
      req.onabort = () => end('failed', 'Cancelled.');
      req.open('PUT', u.url + (u.replace ? '&replace=1' : ''));
      req.setRequestHeader('X-SennitFS', '1');
      req.setRequestHeader('Content-Type', 'application/octet-stream');
      req.send(chosen.get(u.id));
    },

    uploadText(u) {
      if (u.state === 'waiting') return 'waiting';
      if (u.state === 'sending') return u.percent < 100 ? u.percent + '% of ' + this.bytes(u.size) : 'saving';
      return u.state === 'done' ? 'done, ' + this.bytes(u.size) : u.why;
    },

    replaceFile(u) {
      u.replace = true;
      u.taken = false;
      u.percent = 0;
      u.state = 'waiting';
      this.sendNext();
    },

    dropUpload(u) {
      if (u.stop) { u.stop(); return; }
      chosen.delete(u.id);
      this.uploads = this.uploads.filter((x) => x.id !== u.id);
    },

    askFolder() {
      this.open({ kind: 'folder', target: this.filesURL('folders', this.path), title: 'New folder', text: 'In ' + [this.bucketName].concat(this.crumbs.map((c) => c.name)).join('/') + '.', label: 'Name', name: '', ok: 'Create folder' });
      this.focus('ask-text');
    },

    // ---- files

    filesURL(what, path) {
      return 'api/buckets/' + encodeURIComponent(this.bucketName) + '/' + what + '?path=' + path;
    },

    async loadFiles(after) {
      const at = this.bucketName + '/' + this.path;
      try {
        const f = await this.api('GET', this.filesURL('files', this.path) + (after ? '&after=' + after : ''));
        if (at !== this.bucketName + '/' + this.path) return; // gone elsewhere
        this.crumbs = f.crumbs;
        this.entries = after ? this.entries.concat(f.entries) : f.entries;
        this.next = f.next;
        this.snapshot = f.snapshot;
      } catch (e) {
        this.error = e.message;
      }
    },

    more() {
      this.loadFiles(this.next);
    },

    join(key) {
      return this.path ? this.path + '/' + key : key;
    },

    folderLink(path) {
      return '#/files/' + encodeURIComponent(this.bucketName) + (path ? '/' + path : '');
    },

    entryLink(e) {
      return this.folderLink(this.join(e.key));
    },

    downloadLink(e) {
      return this.filesURL('download', this.join(e.key));
    },

    askDeleteFile(e) {
      this.open({ kind: 'file', target: this.filesURL('files', this.join(e.key)), danger: true, title: 'Delete ' + ({ link: 'link', dir: 'folder' }[e.kind] || 'file') + '?', text: e.name + (e.kind === 'dir' ? ' must be empty.' : ''), ok: 'Delete' });
    },

    // ---- users

    async loadUsers() {
      try {
        const [users, buckets] = await Promise.all([this.api('GET', 'api/users'), this.api('GET', 'api/buckets')]);
        this.users = users;
        this.buckets = buckets;
      } catch (e) {
        this.error = e.message;
      }
    },

    access(u) {
      if (u.admin) return 'All, can create buckets';
      return this.grantsText(u.grants);
    },

    mounts(u) {
      return u.admin ? 'All' : this.grantsText(u.mounts);
    },

    grantsText(l) {
      return l.map(g => (g.bucket === '*' ? 'all buckets' : g.bucket) + (g.write ? '' : ' (read only)')).join(', ') || '–';
    },

    // Without these the S3 keys, or a token, would be good for nothing.
    usesS3(u) {
      return u.admin || u.grants.length > 0;
    },

    usesToken(u) {
      return u.admin || u.control || u.mounts.length > 0;
    },

    tokenName(u) {
      return u.admin || u.mounts.length ? 'Mount token' : 'Token';
    },

    // The user has a token that this change would leave with nothing to do.
    formEndsToken() {
      const f = this.userForm;
      return f.token !== '' && !f.admin && !f.control && !f.rows.some(r => r.mount !== 'none');
    },

    editUser(u) {
      this.error = this.notice = '';
      const rights = (l) => new Map(l.map(g => [g.bucket, g.write ? 'write' : 'read']));
      const s3 = rights(u ? u.grants : []), mount = rights(u ? u.mounts : []);
      const names = ['*'].concat((this.buckets || []).map(b => b.name));
      for (const n of [...s3.keys(), ...mount.keys()]) if (!names.includes(n)) names.push(n);
      this.userForm = {
        key: u ? u.key : '', was: u ? u.name : '', ui: u ? u.ui : '', had: u ? u.ui !== '' : false, password: '', control: u ? u.control : false, api: u ? u.api : false, hadAPI: u ? u.apiToken : false, token: u ? u.token : '', name: u ? u.name : '', admin: u ? u.admin : false,
        hadIds: !!(u && u.uid), uid: u && u.uid ? String(u.uid) : '', gids: u ? u.gids.join(', ') : '',
        rows: names.map((n, i) => ({ bucket: n, id: 'grant-' + i, label: n === '*' ? 'All buckets' : n, s3: s3.get(n) || 'none', mount: mount.get(n) || 'none' })),
      };
      this.openForm('user-dialog', 'u-name');
    },

    newPassword() {
      this.passwordForm = { was: '', password: '', again: '' };
      this.openForm('password-dialog', 'p-was');
    },

    async savePassword() {
      const f = this.passwordForm;
      const ok = await this.submit(async () => {
        if (f.password !== f.again) throw new Error('The new passwords don’t match.');
        await this.api('POST', 'api/password', { was: f.was, password: f.password });
      });
      if (ok) this.notice = 'Password changed.';
    },

    newUser() {
      this.editUser(null);
    },

    userTitle() {
      return this.userForm.key ? 'Edit ' + this.userForm.was : 'New user';
    },

    passwordHint() {
      return this.userForm.had ? 'leave empty to keep it' : 'leave empty to generate one';
    },

    apiHint() {
      const f = this.userForm;
      if (f.hadAPI && !f.api) return 'Saving this ends their current API token.';
      return 'For programs, with an API token. It allows the same as the web UI access above.';
    },

    controlHint() {
      const f = this.userForm;
      if (this.formEndsToken() || f.token === 'control' && !f.control) return 'Saving this revokes their current token.';
      if (f.token === 'mount' && f.control) return 'Their current token doesn’t allow this. Replace it after saving.';
      return 'The same rights as “Full access” in the web UI, with the sennit command.';
    },

    idsText(u) {
      return 'uid ' + u.uid + ', gid ' + u.gids.join(', ');
    },

    uiText(u) {
      return ({ read: 'Read only', write: 'Full access' }[u.ui] || '–') + (u.api ? ', API' : '');
    },

    tokenText(u) {
      return u.token ? 'Yes' : '–';
    },

    async saveUser() {
      const f = this.userForm;
      const uid = Number(f.uid) || 0;
      const gids = f.gids.split(/[\s,]+/).filter(Boolean).map(Number);
      const body = {
        name: f.name, admin: f.admin, ui: f.ui, password: f.ui ? f.password : '', api: !!f.ui && f.api, control: f.control, uid, gids: gids.length || !uid ? gids : [uid],
        grants: f.rows.filter(r => r.s3 !== 'none').map(r => ({ bucket: r.bucket, write: r.s3 === 'write' })),
        mounts: f.rows.filter(r => r.mount !== 'none').map(r => ({ bucket: r.bucket, write: r.mount === 'write' })),
      };
      let made = null;
      const ok = await this.submit(async () => {
        made = await (f.key ? this.api('PATCH', 'api/users/' + encodeURIComponent(f.key), body) : this.api('POST', 'api/users', body));
      });
      if (!ok) return;
      if (!f.key) this.showSecret(Object.assign({ title: 'User created' }, made));
      else if (made.password || made.secret) this.showSecret({ title: 'New credentials for ' + f.name, key: made.secret ? f.key : '', secret: made.secret, password: made.password });
      if (f.key) this.notice = 'User saved. It can take up to 30 seconds to apply to S3.';
      this.loadUsers();
    },

    askDeleteUser(u) {
      this.open({ kind: 'user', target: u.key, danger: true, title: 'Delete user ' + u.name + '?', text: 'Access key ' + u.key + ' stops working within 30 seconds, and any token stops immediately. This can’t be undone.', ok: 'Delete user' });
    },

    askSecret(u) {
      this.open({ kind: 'secret', target: u.key, title: 'S3 key of ' + u.name, ok: 'Replace',
        text: u.name + ' has the access key ' + u.key + ' and a secret key. If you replace the secret key, everything that uses it stops working within 30 seconds, until it gets the new one. The access key stays the same.' });
    },

    askToken(u) {
      const had = u.token !== '';
      this.open({ kind: 'token', target: u.key, value: u.control, had, title: this.tokenName(u) + ' of ' + u.name, ok: had ? 'Replace' : 'Create',
        text: had ? u.name + ' has a token. If you replace or revoke it, everything that uses it stops working until it gets a new one.'
          : (u.admin || u.mounts.length ? 'With a token, a mount or an NFS server can use the buckets as ' + u.name + '. ' : '')
            + (u.control ? 'With a token, the sennit command can manage the cluster as ' + u.name + '. ' : '') + 'There is no token yet.' });
    },

    askAPIToken(u) {
      this.open({ kind: 'api-token', target: u.key, title: 'API token of ' + u.name, ok: u.apiToken ? 'Replace' : 'Create',
        text: u.apiToken ? u.name + ' has an API token. If you replace it, every program that uses it stops working until it gets the new one.'
          : 'With an API token, a program can do what ' + u.name + ' can do in the web UI. There is no API token yet.' });
    },

    asksToken() {
      return this.ask.kind === 'token';
    },

    async revokeToken() {
      const key = this.ask.target;
      this.closeAsk();
      await this.change(async () => {
        await this.api('DELETE', 'api/users/' + encodeURIComponent(key) + '/token');
        this.notice = 'Token revoked.';
      });
      this.loadUsers();
    },

    showSecret(made) {
      this.secret = made;
      this.copied = '';
      document.getElementById('secret-dialog').showModal();
    },

    closeSecret() {
      this.secret = null;
      const d = document.getElementById('secret-dialog');
      if (d && d.open) d.close();
    },

    secretTitle() {
      return this.secret ? this.secret.title : '';
    },

    secretRows() {
      const s = this.secret || {};
      return [['key', 'Access key'], ['secret', 'Secret key'], ['password', 'Web UI password'], ['token', 'Token'], ['apiToken', 'API token']]
        .filter(x => s[x[0]]).map(x => ({ id: 'secret-' + x[0], label: x[1], value: s[x[0]] }));
    },

    secretIsToken() {
      return !!(this.secret && this.secret.token);
    },

    secretIsAPIToken() {
      return !!(this.secret && this.secret.apiToken);
    },

    async copySecret(s) {
      const field = document.getElementById(s.id);
      try {
        await navigator.clipboard.writeText(s.value);
        this.copied = s.id;
      } catch (e) {
        // Without HTTPS there is no clipboard to write to.
        field.focus();
        field.select();
        this.copied = document.execCommand('copy') ? s.id : '';
      }
    },

    // ---- forms in a popup, one at a time

    openForm(id, first) {
      this.error = this.notice = this.formError = '';
      // Its content is only there once the page has caught up.
      this.$nextTick(() => {
        const d = document.getElementById(id);
        if (!d.open) d.showModal();
        const el = first && document.getElementById(first);
        if (el) el.focus();
      });
    },

    closeForm() {
      const d = document.querySelector('dialog.form[open]');
      if (d) d.close();
      else this.formClosed();
    },

    // Also when it was closed with Escape.
    formClosed() {
      if (document.querySelector('dialog.form[open]')) return; // told late, and another one is open by now
      this.bucketForm = this.userForm = this.scheduleForm = this.lifeForm = this.passwordForm = null;
      this.formError = '';
    },

    // submit does what a form is for and closes it, or says there what is wrong.
    async submit(fn) {
      this.formError = '';
      this.busy = true;
      let ok = false;
      try {
        await fn();
        ok = true;
        this.closeForm();
      } catch (e) {
        this.formError = e.message;
      }
      this.busy = false;
      return ok;
    },

    // ---- confirming and doing

    open(ask) {
      this.error = this.notice = '';
      this.ask = Object.assign({ title: '', text: '', ok: 'OK', kind: '', danger: false, target: null, value: 0, had: false, label: '', name: '', keep: '0', lock: false }, ask);
      document.getElementById('ask-dialog').showModal();
    },

    closeAsk() {
      const d = document.getElementById('ask-dialog');
      if (d && d.open) d.close();
    },

    asksTags() {
      return this.ask.kind === 'tags';
    },

    async confirm() {
      const { kind, target, value, name, keep, lock } = this.ask;
      this.closeAsk();
      await this.change(async () => {
        if (kind === 'drain') {
          await this.api('POST', 'api/servers/' + encodeURIComponent(target.id) + '/drain', { drain: target.drain, disk: target.disk || '' });
          this.notice = (target.name || target.id) + (target.drain ? ' is draining.' : ' is no longer draining.');
        } else if (kind === 'maintenance') {
          await this.api('POST', 'api/maintenance', { on: target });
          this.notice = target ? 'The cluster is in maintenance.' : 'Maintenance has ended.';
        } else if (kind === 'balance') {
          await this.api('POST', 'api/balance', { on: target });
          this.notice = target ? 'Rebalancing started.' : 'Rebalancing stopped.';
        } else if (kind === 'tags') {
          await this.api('POST', 'api/servers/' + encodeURIComponent(target.id) + '/tags', { disk: target.disk, tags: value.split(/\s+/).filter(Boolean) });
          this.notice = 'Tags for ' + target.name + ' saved.';
        } else if (kind === 'snapshot') {
          const x = await this.api('POST', this.bucketURL('/snapshots'), { name, keep: Number(keep), lock: lock && keep !== '0' });
          this.notice = 'Snapshot ' + x.name + ' created.';
        } else if (kind === 'unsnapshot') {
          await this.api('DELETE', this.bucketURL('/snapshots/' + encodeURIComponent(target)));
          this.notice = 'Snapshot ' + target + ' deleted.';
        } else if (kind === 'folder') {
          await this.api('POST', target + '&name=' + encodeURIComponent(name));
          this.notice = 'Folder ' + name + ' created.';
        } else if (kind === 'restore') {
          await this.api('POST', this.bucketURL('/restore'), { from: target, to: name });
          this.notice = 'Restored as ' + name + '.';
        } else if (kind === 'bucket') {
          await this.api('DELETE', 'api/buckets/' + encodeURIComponent(target));
          location.hash = '#/buckets';
          this.buckets = null;
          setTimeout(() => { this.notice = 'Bucket ' + target + ' deleted.'; }, 50);
        } else if (kind === 'versions') {
          const x = await this.api('DELETE', this.bucketURL('/versions'));
          this.notice = x.deleted.toLocaleString() + ' old versions deleted' + (x.locked ? ', ' + x.locked.toLocaleString() + ' locked ones were kept.' : '.');
        } else if (kind === 'file') {
          await this.api('DELETE', target);
          this.notice = 'Deleted.';
        } else if (kind === 'user') {
          await this.api('DELETE', 'api/users/' + encodeURIComponent(target));
          this.notice = 'User deleted.';
        } else if (kind === 'secret') {
          this.showSecret({ title: 'New S3 key', ...await this.api('POST', 'api/users/' + encodeURIComponent(target) + '/secret') });
        } else if (kind === 'token') {
          const made = await this.api('POST', 'api/users/' + encodeURIComponent(target) + '/token');
          this.showSecret({ title: 'New token', token: made.token });
        } else if (kind === 'api-token') {
          const made = await this.api('POST', 'api/users/' + encodeURIComponent(target) + '/api-token');
          this.showSecret({ title: 'New API token', apiToken: made.apiToken });
        }
      });
      if (kind === 'drain' || kind === 'maintenance' || kind === 'balance' || kind === 'tags') this.poll();
      else if (kind === 'file' || kind === 'folder') this.loadFiles();
      else if (kind === 'snapshot' || kind === 'unsnapshot') this.loadSnapshots();
      else if (kind === 'versions') this.loadSettings();
      else if (kind === 'user' || kind === 'token' || kind === 'api-token') this.loadUsers();
    },

    async change(fn) {
      this.busy = true;
      this.error = this.notice = '';
      try {
        await fn();
      } catch (e) {
        this.error = e.message;
        window.scrollTo(0, 0);
      }
      this.busy = false;
    },

    // ---- showing numbers and times

    number(n) {
      return Number(n || 0).toLocaleString('en-GB');
    },

    bytes(n) {
      const units = ['B', 'kB', 'MB', 'GB', 'TB', 'PB'];
      let i = 0;
      n = Number(n || 0);
      while (n >= 1000 && i < units.length - 1) { n /= 1000; i++; }
      return (i === 0 || n >= 100 ? Math.round(n) : n.toFixed(1)) + '\u00a0' + units[i]; // never on two lines
    },

    size(e) {
      return e.kind === 'dir' ? '' : this.bytes(e.size);
    },

    seconds(s) {
      s = Math.max(0, Math.round(s));
      if (s < 120) return s + ' s';
      if (s < 7200) return Math.round(s / 60) + ' min';
      if (s < 172800) return Math.round(s / 3600) + ' h';
      return Math.round(s / 86400) + ' days';
    },

    ago(ms) {
      return this.seconds((this.now - ms) / 1000) + ' ago';
    },

    clock(ms) {
      return new Date(ms).toLocaleTimeString('en-GB');
    },

    date(ms) {
      if (!ms) return '';
      const d = new Date(ms);
      const two = n => String(n).padStart(2, '0');
      return d.getFullYear() + '-' + two(d.getMonth() + 1) + '-' + two(d.getDate()) + ' ' + two(d.getHours()) + ':' + two(d.getMinutes());
    },
  }));
});
