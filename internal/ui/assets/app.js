/* The Sennit web UI. Alpine's CSP build reads only simple expressions from the
   page, so whatever needs more is a method here. */
'use strict';

document.addEventListener('alpine:init', () => {
  const every = 3000; // overview refresh, ms
  const staleAfter = 10000;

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

    bucketName: '',
    path: '',
    crumbs: [],
    entries: null,
    next: '',

    users: null,
    userForm: null,
    secret: null,
    copied: false,

    ask: { title: '', text: '', ok: '', kind: '', danger: false, target: null, value: 0, writes: 0 },

    async init() {
      window.addEventListener('hashchange', () => this.route());
      document.addEventListener('visibilitychange', () => { if (!document.hidden) this.poll(); });
      setInterval(() => { this.now = Date.now(); }, 1000);
      setInterval(() => { if (!document.hidden) this.poll(); }, every);
      try {
        const s = await this.api('GET', 'api/session');
        if (s.authenticated) this.enter(); else this.toLogin();
      } catch (e) {
        this.toLogin();
        this.loginError = e.message;
      }
    },

    async api(method, url, body) {
      const opts = { method, headers: { 'X-Sennit': '1' }, credentials: 'same-origin', cache: 'no-store', signal: AbortSignal.timeout(method === 'GET' ? 8000 : 40000) };
      if (body !== undefined) {
        opts.headers['Content-Type'] = 'application/json';
        opts.body = JSON.stringify(body);
      }
      let res, data = null;
      try {
        res = await fetch(url, opts);
        data = await res.json();
      } catch (e) {
        if (!res) throw new Error('The UI server can’t be reached.');
      }
      if (res.status === 401 && url !== 'api/login') {
        this.toLogin();
        throw new Error('Sign in again.');
      }
      if (!res.ok) throw new Error((data && data.error) || 'Request failed (' + res.status + ').');
      if (data === null) throw new Error('The answer can’t be read.');
      return data;
    },

    // ---- login

    toLogin() {
      this.screen = 'login';
      this.status = null;
      this.statusAt = 0;
      this.buckets = this.entries = this.users = null;
      this.bucketForm = this.userForm = null;
      this.closeSecret();
      this.closeAsk();
      this.focus('password');
    },

    async login() {
      this.busy = true;
      this.loginError = '';
      try {
        await this.api('POST', 'api/login', { password: this.password });
        this.password = '';
        this.enter();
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

    enter() {
      this.screen = 'app';
      this.route();
      this.poll();
    },

    focus(id) {
      setTimeout(() => { const el = document.getElementById(id); if (el) el.focus(); }, 30);
    },

    // ---- navigation

    route() {
      if (this.screen !== 'app') return;
      const parts = location.hash.replace(/^#\/?/, '').split('/');
      this.error = this.notice = '';
      this.bucketForm = this.userForm = null;
      if (parts[0] === 'files' && parts[1]) {
        this.tab = 'files';
        this.bucketName = decodeURIComponent(parts[1]);
        this.path = parts.slice(2).join('/');
        this.entries = null;
        this.crumbs = [];
        this.next = '';
        this.loadFiles();
      } else if (parts[0] === 'buckets') {
        this.tab = 'buckets';
        this.loadBuckets();
      } else if (parts[0] === 'users') {
        this.tab = 'users';
        this.loadUsers();
      } else {
        this.tab = 'overview';
      }
    },

    current(t) {
      return this.tab === t || (t === 'buckets' && this.tab === 'files') ? 'page' : false;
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
    },

    stale() {
      return this.statusError !== '' || (this.statusAt > 0 && this.now - this.statusAt > staleAfter);
    },

    staleText() {
      const why = this.statusError || 'No fresh answer.';
      if (!this.statusAt) return why + ' There is nothing to show yet.';
      return why + ' What is shown is from ' + this.clock(this.statusAt) + ', ' + this.seconds((this.now - this.statusAt) / 1000) + ' ago, and may no longer be true.';
    },

    health() {
      if (this.stale()) return 'Not answering';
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

    allWell() {
      return !this.stale() && this.status && this.status.alerts.length === 0;
    },

    // Counts from before the first full round may be short, so none isn't
    // shown as zero.
    count(k) {
      const r = this.status.repair;
      return !r.checked && !r[k] ? '–' : this.number(r[k]);
    },

    countClass(k, level) {
      return this.status.repair[k] > 0 && level ? 'stat stat-' + level : 'stat';
    },

    checkedText() {
      const r = this.status.repair;
      if (!r.checked) return 'No full check of the chunks has finished since this master became active.';
      return 'Last full check ' + this.ago(r.checked) + ', of ' + this.number(r.scanned) + ' chunks. Since this master became active: ' +
        this.number(r.copiesMade) + ' copies made, ' + this.number(r.copiesCut) + ' removed.' +
        (r.waiting ? ' ' + this.number(r.waiting) + ' chunks just written get their other copies now.' : '');
    },

    masterClass(m) {
      if (!m.reachable) return 'pill-bad';
      if (m.mode === 'active') return 'pill-good';
      return m.mode === 'following' ? '' : 'pill-warn';
    },

    masterMode(m) {
      return m.reachable ? m.mode : 'unreachable';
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
      return this.bytes(d.total - d.free) + ' used, ' + this.bytes(d.free) + ' free of ' + this.bytes(d.total);
    },

    askDrain(s) {
      const drain = !s.draining;
      this.open({
        kind: 'drain', target: { id: s.id, drain }, danger: drain,
        title: (drain ? 'Drain ' : 'Stop draining ') + s.id + '?',
        text: drain ? 'Its chunks are copied to other servers and no new ones are put on it. This moves data over the network.'
          : 'New chunks can be put on it again.',
        ok: drain ? 'Drain' : 'Stop draining',
      });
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
      this.bucketForm = { name: '', copies: 2, writeCopies: 2, uid: 0, gid: 0, fileMode: '0644', dirMode: '0755' };
      this.focus('b-name');
    },

    closeBucket() {
      this.bucketForm = null;
    },

    async createBucket() {
      const f = this.bucketForm;
      await this.change(async () => {
        await this.api('POST', 'api/buckets', { name: f.name, copies: Number(f.copies), writeCopies: Math.min(f.writeCopies, f.copies), uid: Number(f.uid), gid: Number(f.gid), fileMode: f.fileMode, dirMode: f.dirMode });
        this.bucketForm = null;
        this.notice = 'Bucket ' + f.name + ' created.';
      });
      this.loadBuckets();
    },

    askCopies(b) {
      this.open({ kind: 'copies', target: b.name, value: b.copies, writes: b.writeCopies, title: 'Copies of ' + b.name, text: 'Each chunk is kept on this many machines. Raising it copies data; lowering it removes copies. A write waits for some of them, and the chunk servers make the others right after.', ok: 'Change' });
    },

    askDeleteBucket(b) {
      this.open({ kind: 'bucket', target: b.name, danger: true, title: 'Delete bucket ' + b.name + '?', text: 'Only an empty bucket can be deleted. This can’t be undone.', ok: 'Delete bucket' });
    },

    bucketLink(b) {
      return '#/files/' + encodeURIComponent(b.name);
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
      this.open({ kind: 'file', target: this.filesURL('files', this.join(e.key)), danger: true, title: 'Delete ' + (e.kind === 'link' ? 'link' : 'file') + '?', text: e.name, ok: 'Delete' });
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
      if (u.admin) return 'Admin: everything';
      if (!u.grants.length) return 'No buckets';
      return u.grants.map(g => (g.bucket === '*' ? 'all buckets' : g.bucket) + (g.write ? ' (read, write)' : ' (read)')).join(', ');
    },

    editUser(u) {
      this.error = this.notice = '';
      const has = new Map((u ? u.grants : []).map(g => [g.bucket, g.write ? 'write' : 'read']));
      const names = ['*'].concat((this.buckets || []).map(b => b.name));
      for (const n of has.keys()) if (!names.includes(n)) names.push(n);
      this.userForm = {
        key: u ? u.key : '', name: u ? u.name : '', admin: u ? u.admin : false, uid: u ? u.uid : 0, gid: u ? u.gid : 0,
        rows: names.map((n, i) => ({ bucket: n, id: 'grant-' + i, label: n === '*' ? 'All buckets' : n, access: has.get(n) || 'none' })),
      };
      this.focus('u-name');
    },

    newUser() {
      this.editUser(null);
    },

    closeUser() {
      this.userForm = null;
    },

    userTitle() {
      return this.userForm.key ? 'Edit ' + this.userForm.key : 'New S3 user';
    },

    async saveUser() {
      const f = this.userForm;
      const body = {
        name: f.name, admin: f.admin, uid: Number(f.uid), gid: Number(f.gid),
        grants: f.rows.filter(r => r.access !== 'none').map(r => ({ bucket: r.bucket, write: r.access === 'write' })),
      };
      await this.change(async () => {
        if (f.key) {
          await this.api('PATCH', 'api/users/' + encodeURIComponent(f.key), body);
          this.notice = 'User saved. S3 servers apply it within 30 s.';
        } else {
          const made = await this.api('POST', 'api/users', body);
          this.showSecret(made);
        }
        this.userForm = null;
      });
      this.loadUsers();
    },

    askDeleteUser(u) {
      this.open({ kind: 'user', target: u.key, danger: true, title: 'Delete user ' + u.name + '?', text: 'Access key ' + u.key + ' stops working within 30 s. This can’t be undone.', ok: 'Delete user' });
    },

    showSecret(made) {
      this.secret = made;
      this.copied = false;
      document.getElementById('secret-dialog').showModal();
    },

    closeSecret() {
      this.secret = null;
      const d = document.getElementById('secret-dialog');
      if (d && d.open) d.close();
    },

    secretKey() {
      return this.secret ? this.secret.key : '';
    },

    secretValue() {
      return this.secret ? this.secret.secret : '';
    },

    async copySecret() {
      const field = document.getElementById('secret-value');
      try {
        await navigator.clipboard.writeText(this.secret.secret);
        this.copied = true;
      } catch (e) {
        // Without HTTPS there is no clipboard to write to.
        field.focus();
        field.select();
        this.copied = document.execCommand('copy');
      }
    },

    copyLabel() {
      return this.copied ? 'Copied' : 'Copy';
    },

    // ---- confirming and doing

    open(ask) {
      this.error = this.notice = '';
      this.ask = Object.assign({ title: '', text: '', ok: 'OK', kind: '', danger: false, target: null, value: 0, writes: 0 }, ask);
      document.getElementById('ask-dialog').showModal();
    },

    closeAsk() {
      const d = document.getElementById('ask-dialog');
      if (d && d.open) d.close();
    },

    asksCopies() {
      return this.ask.kind === 'copies';
    },

    async confirm() {
      const { kind, target, value, writes } = this.ask;
      this.closeAsk();
      await this.change(async () => {
        if (kind === 'drain') {
          await this.api('POST', 'api/servers/' + encodeURIComponent(target.id) + '/drain', { drain: target.drain });
          this.notice = target.id + (target.drain ? ' is being drained.' : ' is no longer draining.');
        } else if (kind === 'copies') {
          await this.api('PATCH', 'api/buckets/' + encodeURIComponent(target), { copies: Number(value), writeCopies: Math.min(writes, value) });
          this.notice = 'Copies of ' + target + ' set to ' + value + '.';
        } else if (kind === 'bucket') {
          await this.api('DELETE', 'api/buckets/' + encodeURIComponent(target));
          this.notice = 'Bucket ' + target + ' deleted.';
        } else if (kind === 'file') {
          await this.api('DELETE', target);
          this.notice = 'Deleted.';
        } else if (kind === 'user') {
          await this.api('DELETE', 'api/users/' + encodeURIComponent(target));
          this.notice = 'User deleted.';
        }
      });
      if (kind === 'drain') this.poll();
      else if (kind === 'file') this.loadFiles();
      else if (kind === 'user') this.loadUsers();
      else this.loadBuckets();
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
      return (i === 0 || n >= 100 ? Math.round(n) : n.toFixed(1)) + ' ' + units[i];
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
