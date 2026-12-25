// Backpocket Setup page. It shows the state the program sends (server-sent events) and posts the user's answers.
// It decides nothing itself. Texts come from the JSON catalogs in /assets/i18n (README.md there is for translators).
(() => {
  'use strict';

  const token = new URLSearchParams(location.search).get('t') || '';
  // The 14 languages of Pocket Router, by native name. Keep in step with i18n/*.json.
  const LANGS = {
    en: 'English', ru: 'Русский', uk: 'Українська', de: 'Deutsch', pl: 'Polski', es: 'Español', fr: 'Français',
    it: 'Italiano', 'pt-BR': 'Português (Brasil)', nl: 'Nederlands', tr: 'Türkçe', ar: 'العربية',
    'zh-Hans': '简体中文', 'zh-Hant': '繁體中文',
  };
  const RTL = new Set(['ar']);
  const APP_URL = 'https://apps.apple.com/app/id6842612310';

  let en = {};
  let dict = {};
  let lang = 'en';
  let state = null;
  let shownSeq = -1;
  let pending = false;
  let kind = 'install';
  let lockTimer = null;
  let closed = false;

  const $ = (sel, root = document) => root.querySelector(sel);
  const esc = (s) => String(s ?? '').replace(/[&<>"']/g, (c) => ({ '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;', "'": '&#39;' })[c]);

  // t is plain text with {name} placeholders filled in.
  function t(key, vars) {
    let s = dict[key] ?? en[key] ?? key;
    if (vars) for (const [k, v] of Object.entries(vars)) s = s.split('{' + k + '}').join(String(v));
    return s;
  }

  // T is HTML: the text escaped, each value isolated in <bdi>, so a path, a
  // version or a browser name keeps its own direction inside Arabic text.
  function T(key, vars) {
    const s = dict[key] ?? en[key] ?? key;
    if (!vars) return esc(s);
    return s.split(/(\{[a-zA-Z]+\})/).map((part) => {
      const m = /^\{([a-zA-Z]+)\}$/.exec(part);
      return m && m[1] in vars ? `<bdi>${esc(vars[m[1]])}</bdi>` : esc(part);
    }).join('');
  }

  // Plurals: "<key>.<category>" by Intl.PluralRules for the language, falling
  // back to "<key>.other". {n} is the number, formatted for the language.
  function pluralKey(key, n) {
    const cat = new Intl.PluralRules(locale()).select(n);
    const k = `${key}.${cat}`;
    return (dict[k] ?? en[k]) !== undefined ? k : `${key}.other`;
  }
  const TP = (key, n, vars = {}) => T(pluralKey(key, n), { ...vars, n: num(n) });

  // ---------- Numbers in the chosen language ----------
  const locale = () => lang;
  const num = (n, opts) => new Intl.NumberFormat(locale(), opts).format(n);
  const megabytes = (bytes) => num(bytes / 1048576, {
    style: 'unit', unit: 'megabyte', unitDisplay: 'short', minimumFractionDigits: 1, maximumFractionDigits: 1,
  });
  const percent = (fraction) => num(fraction, { style: 'percent', maximumFractionDigits: 0 });

  // ---------- Icons (stroke icons, 24 px grid) ----------
  const I = {
    search: '<svg viewBox="0 0 24 24"><circle cx="11" cy="11" r="6.5"/><path d="M20 20l-4.2-4.2"/></svg>',
    wifiOff: '<svg viewBox="0 0 24 24"><path d="M3 3l18 18M8.5 16.4a5 5 0 016.2-.6M5 12.9a10 10 0 015.1-2.7M19 12.9a10 10 0 00-2.3-1.6M2 9a15 15 0 014.4-2.7M22 9a15 15 0 00-9.6-4"/><circle cx="12" cy="20" r="1"/></svg>',
    router: '<svg viewBox="0 0 24 24"><rect x="5" y="3" width="14" height="18" rx="3.5"/><path d="M9 7.5h6M10 17.5h4"/><circle cx="12" cy="12" r="1.6"/></svg>',
    lock: '<svg viewBox="0 0 24 24"><rect x="4.5" y="10.5" width="15" height="10" rx="2.5"/><path d="M8 10.5V7.5a4 4 0 018 0v3"/><circle cx="12" cy="15.5" r="1.3"/></svg>',
    download: '<svg viewBox="0 0 24 24"><path d="M12 3.5v11M7.5 10l4.5 4.5 4.5-4.5M4.5 17.5v1.5a1.5 1.5 0 001.5 1.5h12a1.5 1.5 0 001.5-1.5v-1.5"/></svg>',
    cable: '<svg viewBox="0 0 24 24"><path d="M9 2.5v4M15 2.5v4M7 6.5h10v4a5 5 0 01-10 0zM12 15.5v3a3 3 0 003 3h1.5"/></svg>',
    usb: '<svg viewBox="0 0 24 24"><path d="M12 21V4M9 6.5L12 3.5l3 3M12 17l-5-3V10M12 14l5-3V8.5"/><circle cx="7" cy="9" r="1.4"/><rect x="15.6" y="6" width="2.8" height="2.6" rx=".5"/><circle cx="12" cy="20.5" r="1.4"/></svg>',
    check: '<svg viewBox="0 0 24 24"><path d="M5 12.5l4.5 4.5L19 7.5"/></svg>',
    checkCircle: '<svg viewBox="0 0 24 24"><circle cx="12" cy="12" r="9"/><path d="M8 12.3l2.8 2.8L16.2 9.6"/></svg>',
    x: '<svg viewBox="0 0 24 24"><path d="M7 7l10 10M17 7L7 17"/></svg>',
    alert: '<svg viewBox="0 0 24 24"><path d="M12 3.8l9 15.7H3z"/><path d="M12 10v4.2"/><circle cx="12" cy="17" r=".6"/></svg>',
    info: '<svg viewBox="0 0 24 24"><circle cx="12" cy="12" r="9"/><path d="M12 11v5.5"/><circle cx="12" cy="7.8" r=".6"/></svg>',
    shield: '<svg viewBox="0 0 24 24"><path d="M12 3l7.5 3v5.5c0 4.6-3.1 8.3-7.5 9.5-4.4-1.2-7.5-4.9-7.5-9.5V6z"/><path d="M9 12l2.2 2.2L15.5 10"/></svg>',
    box: '<svg viewBox="0 0 24 24"><path d="M3.8 7.5L12 3.5l8.2 4v9L12 20.5l-8.2-4z"/><path d="M3.8 7.5L12 11.5l8.2-4M12 11.5v9"/></svg>',
    wrench: '<svg viewBox="0 0 24 24"><path d="M14.7 6.3a4 4 0 00-5.2 5.2l-5.6 5.6a1.8 1.8 0 002.6 2.6l5.6-5.6a4 4 0 005.2-5.2l-2.5 2.5-2.4-.4-.4-2.4z"/></svg>',
    trash: '<svg viewBox="0 0 24 24"><path d="M4.5 7h15M10 3.5h4M6.5 7l.9 12a1.8 1.8 0 001.8 1.6h5.6a1.8 1.8 0 001.8-1.6l.9-12M10 11v6M14 11v6"/></svg>',
    doc: '<svg viewBox="0 0 24 24"><path d="M14 3.5H7.5a2 2 0 00-2 2v13a2 2 0 002 2h9a2 2 0 002-2V8z"/><path d="M14 3.5V8h4.5M9 13h6M9 16.5h4"/></svg>',
    refresh: '<svg viewBox="0 0 24 24"><path d="M19.5 12a7.5 7.5 0 11-2.2-5.3M19.5 4.5v4h-4"/></svg>',
    chevron: '<svg viewBox="0 0 24 24" class="chev"><path d="M9.5 6l6 6-6 6"/></svg>',
    external: '<svg viewBox="0 0 24 24"><path d="M14 4.5h5.5V10M19.5 4.5L11 13M18 14v4.5a1.5 1.5 0 01-1.5 1.5h-11A1.5 1.5 0 014 18.5v-11A1.5 1.5 0 015.5 6H10"/></svg>',
    phone: '<svg viewBox="0 0 24 24"><rect x="7" y="2.5" width="10" height="19" rx="2.5"/><path d="M10.5 5h3"/><circle cx="12" cy="18.3" r=".8"/></svg>',
    folder: '<svg viewBox="0 0 24 24"><path d="M3.5 7a2 2 0 012-2h4l2 2.2h7a2 2 0 012 2V17a2 2 0 01-2 2h-13a2 2 0 01-2-2z"/></svg>',
    sparkle: '<svg viewBox="0 0 24 24"><path d="M12 3.5l1.9 5 5 1.9-5 1.9-1.9 5-1.9-5-5-1.9 5-1.9zM18.5 15.5l.8 2 2 .8-2 .8-.8 2-.8-2-2-.8 2-.8z"/></svg>',
    copy: '<svg viewBox="0 0 24 24"><rect x="8" y="8" width="12" height="12" rx="2.5"/><path d="M16 8V6a2 2 0 00-2-2H6a2 2 0 00-2 2v8a2 2 0 002 2h2"/></svg>',
  };

  const DEVICE = `<svg viewBox="0 0 64 64" aria-hidden="true">
    <defs><linearGradient id="dv" x1="0" y1="0" x2="1" y2="1"><stop offset="0" stop-color="#e9f1f5"/><stop offset="1" stop-color="#b9c7d1"/></linearGradient></defs>
    <rect x="14" y="4" width="36" height="56" rx="10" fill="url(#dv)"/>
    <rect x="18" y="9" width="28" height="22" rx="5" fill="#0b1a2a"/>
    <path d="M26.5 22.5a8 8 0 0111 0M23.5 19a12.5 12.5 0 0117 0" fill="none" stroke="#3be3b2" stroke-width="2" stroke-linecap="round"/>
    <circle cx="32" cy="25.5" r="1.6" fill="#3be3b2"/>
    <rect x="28" y="52" width="8" height="2.4" rx="1.2" fill="#8a9aa6"/>
  </svg>`;

  const CABLE_ART = `<svg viewBox="0 0 360 120" aria-hidden="true">
    <defs><linearGradient id="cv" x1="0" y1="0" x2="1" y2="1"><stop offset="0" stop-color="#e9f1f5"/><stop offset="1" stop-color="#b9c7d1"/></linearGradient>
    <linearGradient id="cw" x1="0" y1="0" x2="1" y2="0"><stop offset="0" stop-color="#3be3b2"/><stop offset="1" stop-color="#7dd3fc"/></linearGradient></defs>
    <rect x="30" y="14" width="56" height="92" rx="14" fill="url(#cv)"/>
    <rect x="37" y="22" width="42" height="34" rx="7" fill="#0b1a2a"/>
    <path d="M51 42a10 10 0 0114 0M47 37.5a16 16 0 0122 0" fill="none" stroke="#3be3b2" stroke-width="2.4" stroke-linecap="round"/>
    <rect x="50" y="104" width="16" height="7" rx="2" fill="#4b5b67"/>
    <path d="M58 111c0 22 40 4 80 4s70-48 108-48" fill="none" stroke="url(#cw)" stroke-width="5" stroke-linecap="round" stroke-dasharray="1 0"/>
    <rect x="246" y="60" width="14" height="14" rx="3" fill="#4b5b67"/>
    <rect x="262" y="26" width="84" height="56" rx="7" fill="#0b1a2a" stroke="#4b5b67" stroke-width="3"/>
    <rect x="268" y="32" width="72" height="44" rx="3" fill="#123247"/>
    <path d="M250 86h108l-6 8H256z" fill="#7b8d99"/>
    <circle cx="304" cy="54" r="9" fill="none" stroke="#3be3b2" stroke-width="2.4"/>
    <path d="M300 54l3 3 5-6" fill="none" stroke="#3be3b2" stroke-width="2.4" stroke-linecap="round" stroke-linejoin="round"/>
  </svg>`;

  // ---------- Small builders ----------
  function hero(icon, tone, title, lead, spin) {
    const inner = icon === 'brand' ? '<img src="/assets/icon.svg" alt="">' : I[icon] || '';
    return `<div class="hero tone-${tone}"><div class="hero-icon${spin ? ' spin' : ''}">${inner}</div>` +
      `<h1>${title}</h1>${lead ? `<p class="lead">${lead}</p>` : ''}</div>`;
  }
  const btn = (action, label, cls = 'primary', icon = '') =>
    `<button type="button" class="btn ${cls}" data-action="${esc(action)}">${icon ? I[icon] : ''}${label}</button>`;
  const callout = (cls, icon, html) => `<div class="callout ${cls}">${I[icon]}<div>${html}</div></div>`;

  function stepsList(steps) {
    if (!steps) return '';
    let html = '<ol class="steps">' + steps.map((s) => {
      let label = t('step.' + s.id);
      if (s.id === 'files' && state.data && state.data.copy === false) label = t('step.files.keep');
      const mark = s.state === 'done' ? I.check : s.state === 'failed' ? I.x : '';
      return `<li class="s-${esc(s.state)}"><span class="sdot">${mark}</span><span class="slabel">${esc(label)}</span></li>`;
    }).join('') + '</ol>';
    // The router is restarting: the Mac's USB network takes a while to come
    // back, and a quiet minute looks like a dead router.
    const online = steps.find((s) => s.id === 'online' && s.state === 'active');
    if (online) {
      const since = online.since || Date.now();
      html += `<div class="callout info wait-note">${I.info}<div><p>${T('wait.restart')}</p>` +
        `<p class="elapsed">${T('wait.elapsed')} <b data-since="${since}">${fmtTime((Date.now() - since) / 1000)}</b></p>` +
        `<p class="late" data-late="${since}" hidden>${T('wait.late')}</p></div></div>`;
    }
    return html;
  }

  // Ticks every second: elapsed times, and the late hint after 3 minutes.
  setInterval(() => {
    for (const el of document.querySelectorAll('[data-since]')) {
      el.textContent = fmtTime((Date.now() - Number(el.dataset.since)) / 1000);
    }
    for (const el of document.querySelectorAll('[data-late]')) {
      el.hidden = Date.now() - Number(el.dataset.late) < 180000;
    }
  }, 1000);

  // ---------- Can this browser reach the router? ----------
  // macOS 15+ blocks each app's local network access until the user allows it
  // (System Settings → Privacy & Security → Local Network): the browser then
  // can't open Backpocket's page even though Setup reached it. The probe also
  // makes macOS ask, when the user hasn't decided yet.
  const reach = {}; // url -> 'checking' | 'ok' | 'blocked'

  function browserName() {
    const ua = navigator.userAgent;
    const brands = ((navigator.userAgentData && navigator.userAgentData.brands) || []).map((b) => b.brand).join(' ');
    if (/Edg\//.test(ua)) return 'Microsoft Edge';
    if (/\bArc\b/.test(brands)) return 'Arc';
    if (/Firefox\//.test(ua)) return 'Firefox';
    if (/OPR\//.test(ua)) return 'Opera';
    if (/Chrome\//.test(ua)) return 'Google Chrome';
    if (/Safari\//.test(ua)) return 'Safari';
    return '';
  }

  async function probe(url) {
    const ctl = new AbortController();
    const timer = setTimeout(() => ctl.abort(), 4000);
    try {
      await fetch(url.replace(/\/$/, '') + '/', { mode: 'no-cors', cache: 'no-store', signal: ctl.signal });
      return true;
    } catch {
      return false;
    } finally {
      clearTimeout(timer);
    }
  }

  // routerLink is the "Open Backpocket" button, shown once the probe passed.
  function routerLink(url, label) {
    return `<div class="reach" data-url="${esc(url)}" data-label="${esc(label)}">${reachView(url, label)}</div>`;
  }

  function reachView(url, label) {
    const st = reach[url] || 'checking';
    if (st === 'ok') return `<a class="btn primary" href="${esc(url)}" target="_blank" rel="noopener">${esc(label)}${I.external}</a>`;
    if (st === 'checking') return `<div class="reach-wait"><span class="mini-spin"></span>${T('reach.checking')}</div>`;
    const again = `<button type="button" class="btn primary" data-recheck="${esc(url)}">${I.refresh}${T('reach.again')}</button>`;
    if (state && state.os === 'darwin') {
      const b = browserName() || t('reach.your_browser');
      return `<div class="callout warn">${I.lock}<div><b>${T('reach.mac.title')}</b><p>${T('reach.mac.body', { browser: b })}</p>` +
        `<ol class="numbered small-list">${['step1', 'step2', 'step3'].map((k) => `<li><span>${T('reach.mac.' + k, { browser: b })}</span></li>`).join('')}</ol>` +
        `<p class="muted small">${T('reach.mac.prompt', { browser: b })}</p></div></div>` + again;
    }
    return `<div class="callout warn">${I.alert}<div><b>${T('reach.other.title')}</b><p>${T('reach.other.body')}</p></div></div>` + again;
  }

  function wireReach() {
    for (const el of document.querySelectorAll('#card .reach')) {
      const url = el.dataset.url;
      if (reach[url]) continue; // known, or a probe is on its way
      reach[url] = 'checking';
      probe(url).then((ok) => {
        reach[url] = ok ? 'ok' : 'blocked';
        for (const box of document.querySelectorAll('#card .reach')) {
          if (box.dataset.url === url) box.innerHTML = reachView(url, box.dataset.label);
        }
      });
    }
  }

  function progressBar(p) {
    const total = p && p.total > 0 ? p.total : 0;
    const done = p ? p.done : 0;
    const frac = total ? Math.min(1, done / total) : 0;
    return `<div><div class="bar${total ? '' : ' indeterminate'}"><i data-width="${Math.round(frac * 100)}"></i></div>` +
      (total ? `<div class="bar-label"><span>${esc(megabytes(done))} / ${esc(megabytes(total))}</span><span>${esc(percent(frac))}</span></div>` : '') + '</div>';
  }

  function fmtTime(sec) {
    sec = Math.max(0, Math.ceil(sec));
    return num(Math.floor(sec / 60)) + ':' + num(sec % 60, { minimumIntegerDigits: 2 });
  }

  function routerCard(r) {
    const badge = r.tested ? `<span class="badge">${T('home.tested')}</span>` : `<span class="badge warn">${T('home.untested')}</span>`;
    return `<div class="router"><div class="router-art">${DEVICE}</div><div>` +
      `<div class="router-name">ZTE U60 Pro <span class="muted">${esc(r.model)}</span></div>` +
      `<div class="router-fw">${T('home.firmware', { fw: r.firmware || '?' })} ${badge}</div>` +
      `<div class="router-fw"><bdi class="ltr">${esc(r.host)}</bdi></div></div></div>`;
  }

  function tile(action, icon, title, sub, cls = '') {
    return `<button type="button" class="tile ${cls}" data-action="${esc(action)}"><span class="ti">${I[icon]}</span>` +
      `<span class="tt"><b>${title}</b>${sub ? `<span>${sub}</span>` : ''}</span>${I.chevron}</button>`;
  }

  function errorBlock(err) {
    if (!err) return '';
    let html = `<p class="center">${T(err.key, { url: (state.router && state.router.url) || '' })}</p>`;
    if (err.detail) html += `<details><summary>${T('btn.details')}</summary><pre>${esc(err.detail)}</pre></details>`;
    return html;
  }

  const has = (a) => state.actions.includes(a);

  // ---------- Screens ----------
  const screens = {
    searching: () => ({ head: hero('search', 'info', T('searching.title'), T('searching.body'), true) }),

    'no-router': () => ({
      head: hero('wifiOff', 'warn', T('no_router.title'), T('no_router.body')),
      body: `<ul class="plain small">${['tip1', 'tip2', 'tip3'].map((k) => `<li>${T('no_router.' + k)}</li>`).join('')}</ul>`,
      actions: btn('rescan', T('no_router.rescan'), 'primary', 'refresh'),
    }),

    unsupported: (s) => ({
      head: hero('router', 'warn', T('unsupported.title'),
        T('unsupported.body', { model: (s.router && s.router.model) || t('unsupported.unknown') })),
      actions: btn('rescan', T('unsupported.rescan'), 'secondary', 'refresh'),
    }),

    home: (s) => {
      const r = s.router;
      const st = r.backpocket;
      const statusCls = st === 'current' ? 'on' : st === 'legacy' ? 'old' : '';
      let body = routerCard(r) + `<div class="status ${statusCls}"><span class="dot"></span><span>${T('home.status.' + st)}</span></div>`;
      let primary = '';
      if (st === 'absent') primary = btn('install', T('home.install'), 'primary', 'download');
      else if (st === 'legacy') primary = btn('update', T('home.update.legacy'), 'primary', 'sparkle');
      else primary = routerLink(r.url, t('home.open'));
      body += primary;
      const tiles = [];
      if (has('repair')) tiles.push(tile('repair', 'wrench', T('home.repair'), T('home.repair.sub'), 'good'));
      if (st === 'current' && has('update')) tiles.push(tile('update', 'refresh', T('home.update.current'), T('home.update.current.sub')));
      if (has('diagnostics')) tiles.push(tile('diagnostics', 'doc', T('home.diagnostics'), T('home.diagnostics.sub')));
      if (has('remove')) tiles.push(tile('remove', 'trash', T('home.remove'), T('home.remove.sub'), 'danger'));
      body += `<div class="section-label">${T('home.more')}</div><div class="tiles">${tiles.join('')}</div>`;
      body += callout('info', 'shield', T('home.how'));
      if (s.os === 'windows') body += callout('warn', 'alert', T('home.windows_beta'));
      return { head: hero('brand', 'brand', T('home.title')), body, actions: btn('rescan', T('home.rescan'), 'quiet') };
    },

    untested: (s) => ({
      head: hero('alert', 'warn', T('untested.title'), T('untested.body', { fw: s.router.firmware })),
      body: callout('info', 'shield', T('untested.safe')) +
        `<label class="check"><input type="checkbox" id="untested-ok"><div><b>${T('untested.confirm')}</b></div></label>`,
      actions: btn('continue', T('btn.continue'), 'warn') + btn('home', T('btn.home'), 'quiet'),
      after: () => {
        const box = $('#untested-ok');
        const go = $('[data-action="continue"]');
        go.disabled = true;
        box.addEventListener('change', () => { go.disabled = !box.checked; });
      },
    }),

    password: (s) => {
      const d = s.data || {};
      let msg = '';
      if (d.lockSeconds > 0) msg = `<p class="msg bad" id="pw-msg">${I.lock}<span id="lock-text"></span></p>`;
      else if (d.wrong) msg = `<p class="msg bad" id="pw-msg"><span>${TP('password.wrong', d.attemptsLeft)}</span></p>`;
      else if (d.empty) msg = `<p class="msg bad" id="pw-msg">${T('password.empty')}</p>`;
      const body = `<div class="field"><label for="pw">${T('password.label')}</label>` +
        `<div class="pw"><input id="pw" type="password" autocomplete="current-password" spellcheck="false" ${d.wrong ? 'class="bad"' : ''}>` +
        `<button type="button" class="reveal" id="pw-reveal">${T('password.show')}</button></div></div>${msg}`;
      return {
        head: hero('lock', 'info', T('password.title'), T('password.body')),
        body,
        actions: btn('submit', T('password.submit')) + btn('home', T('btn.home'), 'quiet'),
        after: () => {
          const input = $('#pw');
          const submit = $('[data-action="submit"]');
          input.focus();
          input.addEventListener('keydown', (e) => { if (e.key === 'Enter') { e.preventDefault(); submit.click(); } });
          $('#pw-reveal').addEventListener('click', () => {
            const show = input.type === 'password';
            input.type = show ? 'text' : 'password';
            $('#pw-reveal').textContent = t(show ? 'password.hide' : 'password.show');
            input.focus();
          });
          if (d.lockSeconds > 0) startLock(d.lockSeconds, submit);
        },
      };
    },

    'signing-in': () => ({ head: hero('lock', 'info', T('signing_in.title'), T('signing_in.body'), true) }),

    prepare: (s) => ({
      head: hero('download', 'info', T('prepare.title'), T('prepare.body'), true),
      body: progressBar(s.progress),
      actions: has('cancel') ? btn('cancel', T('btn.cancel'), 'quiet') : '',
    }),

    cable: () => ({
      head: hero('cable', 'info', T('cable.title'), T('cable.body')),
      body: `<div class="illus">${CABLE_ART}</div>` + callout('warn', 'alert', T('cable.warn')) + callout('info', 'info', T('cable.note')),
      actions: btn('continue', T('cable.continue'), 'primary', 'usb') + btn('home', T('btn.home'), 'quiet'),
    }),

    connecting: () => ({
      head: hero('usb', 'info', T('connecting.title'), T('connecting.body'), true),
      actions: has('cancel') ? btn('cancel', T('btn.cancel'), 'quiet') : '',
    }),

    'no-device': (s) => {
      const reason = (s.data && s.data.reason) || 'none';
      let body = '';
      if (reason === 'none') {
        body = `<p class="center muted">${T('no_device.none.body')}</p><ul class="plain">` +
          ['tip1', 'tip2', 'tip3'].map((k) => `<li>${T('no_device.none.' + k)}</li>`).join('') + '</ul>';
        if (s.os === 'windows') body += callout('info', 'info', T('no_device.windows'));
      } else if (reason === 'permission') {
        const rule = `echo 'SUBSYSTEM=="usb", ATTR{idVendor}=="19d2", MODE="0660", GROUP="plugdev", TAG+="uaccess"' | sudo tee /etc/udev/rules.d/51-backpocket.rules\nsudo udevadm control --reload-rules && sudo udevadm trigger`;
        body = `<p class="muted">${T('no_device.permission.body')}</p><div class="codebox"><pre id="udev">${esc(rule)}</pre>` +
          `<button type="button" class="btn secondary small copy" id="copy-udev">${I.copy}</button></div>`;
      } else {
        body = `<p class="center muted">${T('no_device.' + reason + '.body')}</p>`;
      }
      let actions = btn('retry', T('btn.retry'), 'primary', 'refresh');
      if (has('driver')) actions += btn('driver', T('no_device.driver'), 'secondary', 'download');
      actions += btn('cancel', T('no_device.cancel'), 'quiet') + `<span class="btn-sub">${T('no_device.cancel.sub')}</span>`;
      return {
        head: hero('usb', 'warn', T('no_device.title')),
        body,
        actions,
        after: () => {
          const c = $('#copy-udev');
          if (c) c.addEventListener('click', () => navigator.clipboard && navigator.clipboard.writeText($('#udev').textContent));
        },
      };
    },

    'driver-download': (s) => ({
      head: hero('download', 'info', T('driver_download.title'), T('driver_download.body'), true),
      body: progressBar(s.progress),
    }),

    driver: (s) => {
      const d = s.data || {};
      const steps = ['step1', 'step2', 'step3', 'step4', 'step5'].map((k) => `<li><span>${T('driver.' + k)}</span></li>`).join('');
      return {
        head: hero('wrench', 'info', T('driver.title'), d.added ? T('driver.added') : T('driver.not_added')),
        body: `<ol class="numbered">${steps}</ol><pre>${esc(d.folder)}</pre>` +
          `<div class="row2">${btn('devmgr', T('driver.devmgr'), 'secondary')}${btn('folder', T('driver.folder'), 'secondary', 'folder')}</div>`,
        actions: btn('retry', T('driver.done'), 'primary', 'refresh') + btn('cancel', T('btn.cancel'), 'quiet'),
      };
    },

    'no-usb-debug': () => ({
      head: hero('lock', 'bad', T('no_usb_debug.title'), T('no_usb_debug.body')),
      body: `<p class="center muted small">${T('no_usb_debug.why')}</p>`,
      actions: btn('home', T('btn.home'), 'secondary'),
    }),

    checking: (s) => ({ head: hero('shield', 'info', T('checking.title'), T('checking.body'), true), body: stepsList(s.steps) }),

    problems: (s) => {
      const list = ((s.data && s.data.problems) || []).map((code) => {
        const key = 'problem.' + code;
        const text = (dict[key] ?? en[key]) ? t(key) : t('problem.other', { code });
        return `<li>${esc(text)}</li>`;
      }).join('');
      return {
        head: hero('shield', 'warn', T('problems.title'), T('problems.body')),
        body: `<ul class="plain">${list}</ul><p class="center muted small">${T('problems.after')}</p>`,
        actions: btn('home', T('btn.home'), 'secondary'),
      };
    },

    conflicts: (s) => ({
      head: hero('alert', 'warn', T('conflicts.title'), T('conflicts.body')),
      body: `<ul class="plain">${((s.data && s.data.conflicts) || []).map((c) => {
        const key = 'conflict.' + c;
        return `<li>${esc((dict[key] ?? en[key]) ? t(key) : c)}</li>`;
      }).join('')}</ul>`,
      actions: btn('continue', T('conflicts.continue'), 'warn') + btn('home', T('conflicts.stop'), 'secondary'),
    }),

    ready: (s) => {
      const d = s.data || {};
      kind = !d.copy ? 'repair' : d.from || d.migrate ? 'update' : 'install';
      const version = d.copy && d.from ? T('ready.version_update', { from: d.from, to: d.to }) : T('ready.version', { v: d.copy ? d.to : d.from });
      const items = [d.copy ? t('ready.copy') : t('ready.keep', { v: d.from })];
      if (d.migrate) items.push(t('ready.migrate'));
      items.push(t('ready.hook'), t('ready.restart'));
      let body = `<p class="center"><span class="badge">${version}</span></p>` +
        `<ul class="checks">${items.map((x) => `<li>${I.check}<span>${esc(x)}</span></li>`).join('')}</ul>`;
      if (d.autoUpdates === '1') {
        body += `<label class="check"><input type="checkbox" id="updates-off" checked><div><b>${T('ready.updates.label')}</b>` +
          `<span>${T('ready.updates.help')}</span></div></label>`;
      } else if (d.autoUpdates === '0') {
        body += callout('info', 'info', T('ready.updates.off'));
      } else {
        body += callout('info', 'info', T('ready.updates.unknown'));
      }
      body += `<label class="check"><input type="checkbox" id="risk-ok"><div><b>${T('ready.risk')}</b></div></label>`;
      return {
        head: hero('box', 'ok', T('ready.title.' + kind)),
        body,
        actions: btn('install', T('ready.go.' + kind), 'primary') + btn('home', T('btn.home'), 'quiet'),
        after: () => {
          const box = $('#risk-ok');
          const go = $('[data-action="install"]');
          go.disabled = true;
          box.addEventListener('change', () => { go.disabled = !box.checked; });
        },
      };
    },

    working: (s) => ({
      head: hero('box', 'info', T('working.title.' + kind), T('working.body'), true),
      body: stepsList(s.steps),
    }),

    done: (s) => {
      const d = s.data || {};
      return {
        head: hero('checkCircle', 'ok', T('done.title.' + kind), T('done.body', { v: d.version })),
        body: `<p class="center muted small">${T('done.ota')}</p>` +
          `<a class="app" href="${APP_URL}" target="_blank" rel="noopener"><span class="ai">${I.phone}</span>` +
          `<span><b>${T('done.app_link')}</b><span>${T('done.app')}</span></span></a>` +
          `<p class="center muted small">${T('done.cable')}</p>`,
        actions: routerLink(d.url, t('done.open')) +
          btn('home', T('btn.home'), 'quiet'),
      };
    },

    'remove-confirm': () => ({
      head: hero('trash', 'bad', T('remove_confirm.title'), T('remove_confirm.body')),
      actions: btn('continue', T('remove_confirm.go'), 'danger') + btn('home', T('remove_confirm.back'), 'secondary'),
    }),

    removing: (s) => ({ head: hero('trash', 'info', T('removing.title'), T('working.body'), true), body: stepsList(s.steps) }),

    removed: (s) => ({
      head: hero('checkCircle', 'ok', T('removed.title'), T('removed.body')),
      body: (s.data && s.data.hookLeft ? callout('info', 'info', T('removed.hook_left')) : '') +
        `<p class="center muted small">${T('removed.updates')}</p><p class="center muted small">${T('done.cable')}</p>`,
      actions: btn('home', T('btn.home'), 'secondary'),
    }),

    collecting: (s) => ({ head: hero('doc', 'info', T('collecting.title'), '', true), body: stepsList(s.steps) }),

    'diag-done': (s) => {
      const d = s.data || {};
      return {
        head: hero('checkCircle', 'ok', T('diag_done.title'), T('diag_done.body')),
        body: `<pre>${esc(d.path)}</pre>`,
        actions: btn('reveal', T('diag_done.reveal'), 'primary', 'folder') +
          `<a class="btn secondary" href="${esc(d.issue)}" target="_blank" rel="noopener">${T('diag_done.issue')}${I.external}</a>` +
          btn('home', T('btn.home'), 'quiet'),
      };
    },

    failed: (s) => ({
      head: hero('alert', 'bad', T('failed.title')),
      body: errorBlock(s.error),
      actions: (has('retry') ? btn('retry', T('btn.retry'), 'primary', 'refresh') : '') +
        (has('home') ? btn('home', T('btn.home'), has('retry') ? 'quiet' : 'secondary') : ''),
    }),

    broken: (s) => ({ head: hero('alert', 'bad', T('broken.title')), body: errorBlock(s.error) }),
  };

  // ---------- Rendering ----------
  const INPUT_SCREENS = new Set(['password', 'untested', 'ready']);

  function render(force) {
    if (!state || closed) return;
    const card = $('#card');
    const sameScreen = state.seq === shownSeq;
    if (sameScreen && INPUT_SCREENS.has(state.screen) && !force) return;
    if (!sameScreen && !force) {
      for (const k of Object.keys(reach)) if (reach[k] !== 'checking') delete reach[k]; // a new screen probes again
    }
    const fn = screens[state.screen] || screens.failed;
    const view = fn(state);
    card.classList.toggle('static', sameScreen || !!force);
    if (!sameScreen && !force) { card.style.animation = 'none'; void card.offsetWidth; card.style.animation = ''; }
    card.innerHTML = view.head + `<div class="content">${view.body || ''}</div>` + (view.actions ? `<div class="actions">${view.actions}</div>` : '');
    for (const el of card.querySelectorAll('[data-width]')) el.style.width = el.dataset.width + '%';
    if (lockTimer && !sameScreen) { clearInterval(lockTimer); lockTimer = null; }
    if (view.after) view.after();
    wireReach();
    shownSeq = state.seq;
    card.dataset.screen = state.screen;
    pending = false;
    const pill = $('#pill');
    if (state.dev) { pill.hidden = false; pill.textContent = t('app.dev'); }
    else if (state.os === 'windows') { pill.hidden = false; pill.textContent = t('app.beta_windows'); }
    else pill.hidden = true;
  }

  function startLock(seconds, submit) {
    const until = Date.now() + seconds * 1000;
    submit.disabled = true;
    const tick = () => {
      const left = (until - Date.now()) / 1000;
      const el = $('#lock-text');
      if (!el) return;
      if (left <= 0) {
        clearInterval(lockTimer);
        lockTimer = null;
        submit.disabled = false;
        const msg = $('#pw-msg');
        msg.className = 'msg ok';
        msg.textContent = t('password.unlocked');
        return;
      }
      el.textContent = t('password.locked', { time: fmtTime(left) });
    };
    tick();
    lockTimer = setInterval(tick, 500);
  }

  async function send(action) {
    if (pending || !state) return;
    const answer = { seq: state.seq, action };
    if (state.screen === 'password' && action === 'submit') {
      const input = $('#pw');
      answer.password = input.value;
      input.value = '';
    }
    if (state.screen === 'ready' && action === 'install') {
      const box = $('#updates-off');
      answer.options = { autoUpdatesOff: !!(box && box.checked) };
    }
    pending = true;
    for (const b of document.querySelectorAll('#card .btn, #card .tile')) b.classList.add('wait');
    try {
      const res = await fetch('/api/answer', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json', 'X-Setup-Token': token },
        body: JSON.stringify(answer),
      });
      if (!res.ok) throw new Error(String(res.status));
    } catch {
      pending = false;
      for (const b of document.querySelectorAll('#card .btn, #card .tile')) b.classList.remove('wait');
    }
  }

  document.addEventListener('click', (e) => {
    const again = e.target.closest('[data-recheck]');
    if (again && $('#card').contains(again)) {
      delete reach[again.dataset.recheck];
      wireReach();
      for (const box of document.querySelectorAll('#card .reach')) box.innerHTML = reachView(box.dataset.url, box.dataset.label);
      return;
    }
    const el = e.target.closest('[data-action]');
    if (el && $('#card').contains(el) && !el.disabled) {
      e.preventDefault();
      send(el.dataset.action);
    }
  });

  // ---------- Language ----------
  async function loadLang(code) {
    const res = await fetch(`/assets/i18n/${code}.json`);
    return res.ok ? res.json() : {};
  }

  // matchLang maps a browser language tag to one of LANGS, or "".
  function matchLang(tag) {
    const parts = String(tag).toLowerCase().split(/[-_]/);
    if (parts[0] === 'zh') {
      return parts.some((p) => p === 'hant' || p === 'tw' || p === 'hk' || p === 'mo') ? 'zh-Hant' : 'zh-Hans';
    }
    if (parts[0] === 'pt') return 'pt-BR';
    return LANGS[parts[0]] ? parts[0] : '';
  }

  function pickLang() {
    const saved = localStorage.getItem('bp-setup-lang');
    if (saved && LANGS[saved]) return saved;
    for (const l of navigator.languages || [navigator.language || 'en']) {
      const m = matchLang(l);
      if (m) return m;
    }
    return 'en';
  }

  async function setLang(code) {
    lang = code;
    dict = code === 'en' ? en : await loadLang(code);
    document.documentElement.lang = code;
    document.documentElement.dir = RTL.has(code) ? 'rtl' : 'ltr';
    document.title = t('app.title');
    $('#lang-name').textContent = LANGS[code];
    for (const a of document.querySelectorAll('#lang-list [data-lang]')) {
      if (a.dataset.lang === code) a.setAttribute('aria-current', 'true');
      else a.removeAttribute('aria-current');
    }
    $('#foot-line').textContent = t('footer.line');
    $('#about-btn').textContent = t('footer.about');
    $('#about-title').textContent = t('about.title');
    $('#about-site').textContent = t('about.site');
    $('#about-close').textContent = t('about.close');
    updateAbout();
    render(true);
  }

  // The switcher: a compact menu of native names; the choice is remembered.
  function langMenu() {
    const menu = $('#lang-menu');
    const list = $('#lang-list');
    for (const [code, name] of Object.entries(LANGS)) {
      const li = document.createElement('li');
      const b = document.createElement('button');
      b.type = 'button';
      b.dataset.lang = code;
      b.lang = code;
      b.dir = RTL.has(code) ? 'rtl' : 'ltr';
      b.textContent = name;
      li.appendChild(b);
      list.appendChild(li);
    }
    list.addEventListener('click', (e) => {
      const b = e.target.closest('[data-lang]');
      if (!b) return;
      menu.open = false;
      localStorage.setItem('bp-setup-lang', b.dataset.lang);
      setLang(b.dataset.lang);
    });
    document.addEventListener('click', (e) => { if (menu.open && !menu.contains(e.target)) menu.open = false; });
    document.addEventListener('keydown', (e) => { if (e.key === 'Escape') menu.open = false; });
  }

  function updateAbout() {
    $('#about-body').textContent = t('about.body', { setup: (state && state.setup) || '', version: (state && state.version) || '' });
  }

  // ---------- Connection ----------
  function banner(text) {
    const b = $('#banner');
    b.hidden = !text;
    b.textContent = text || '';
  }

  function showClosed() {
    closed = true;
    banner('');
    if (lockTimer) { clearInterval(lockTimer); lockTimer = null; }
    $('#card').innerHTML = hero('brand', 'brand', T('app.closed.title'), T('app.closed.body'));
    $('#card').dataset.screen = 'closed';
  }

  // The stream is also how the page knows Setup still runs. When it drops,
  // the browser retries on its own; after 10 s without Setup (or at once when
  // the browser gives up), the tab says Setup was closed and stops waiting.
  function connect() {
    const es = new EventSource('/api/events?t=' + encodeURIComponent(token));
    let giveUp = null;
    const closeTab = () => {
      clearTimeout(giveUp);
      es.close();
      showClosed();
    };
    es.onmessage = (e) => {
      clearTimeout(giveUp);
      giveUp = null;
      banner('');
      state = JSON.parse(e.data);
      updateAbout();
      render();
    };
    es.addEventListener('bye', closeTab);
    es.onerror = () => {
      if (closed) return;
      if (es.readyState === EventSource.CLOSED) { closeTab(); return; }
      banner(t('app.reconnecting'));
      if (!giveUp) giveUp = setTimeout(closeTab, 10000);
    };
  }

  async function init() {
    en = await loadLang('en');
    langMenu();
    $('#about-btn').addEventListener('click', () => $('#about').showModal());
    await setLang(pickLang());
    connect();
  }

  init();
})();
