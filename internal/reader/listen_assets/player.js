// InkShelfs listen mode: the player in the offline reader.
//
// Go renders a chapter into short-then-longer WAV blocks plus a timing map
// (listen/<n> polls it while it renders). This script plays the blocks back
// to back on two <audio> elements (the next one preloads, so joins are
// seamless), highlights the sentence being read with the CSS Custom
// Highlight API, follows it down the page, lets a tap on any sentence play
// from there, and moves to the next chapter in place: a page load would
// stop the audio and drop the Windows media controls.
(function () {
  'use strict';
  const body = document.body;
  if (!body.dataset.listen) return;

  const slug = body.dataset.slug;
  const bookTitle = body.dataset.book || '';
  const base = '/library/' + encodeURIComponent(slug) + '/';
  let ch = Number(body.dataset.ch);
  // The chapter heading in the text ("Chapter 3: Status Open!") beats the
  // bare title from the chapter list ("Chapter 3").
  const headingOr = fallback => {
    const h = document.querySelector('#ch-text h1, #ch-text h2, #ch-text h3');
    const t = h && h.textContent.trim();
    return t && t.length < 120 ? t : fallback;
  };
  let chTitle = headingOr(document.title.split(' · ')[0]);
  const reduceMotion = matchMedia('(prefers-reduced-motion: reduce)').matches;

  // ---- preferences --------------------------------------------------------
  const PREFS = 'na-listen';
  let prefs = { rate: 1, follow: true };
  try { prefs = Object.assign(prefs, JSON.parse(localStorage.getItem(PREFS) || '{}')); } catch (e) {}
  const savePrefs = () => { try { localStorage.setItem(PREFS, JSON.stringify(prefs)); } catch (e) {} };
  const SPEEDS = [0.75, 1, 1.1, 1.25, 1.5, 1.75, 2, 2.5, 3];

  // ---- state --------------------------------------------------------------
  let segs = null;        // [{id, block, start, end, kind, len}]
  let segById = new Map();
  let blocks = [];        // from blocks.json
  let timeline = [];      // [{id, start, end}] in chapter ms, ordered
  let timeOf = new Map(); // seg id -> {start, end}
  let key = '';
  let complete = false;
  let state = 'idle';     // last server state
  let open = false;
  let pending = null;     // {seg, play}: start here once the audio exists
  let waiting = false;    // ran out of rendered blocks while playing
  let curBlock = -1;
  let curSeg = -1;
  let wantPlaying = false;
  let pollTimer = 0;
  let lastSaved = 0;
  let userScrollUntil = 0;
  let sleep = null;       // {mode: 'min'|'chapter', left: ms}

  const A = [new Audio(), new Audio()];
  let cur = 0;
  const el = () => A[cur];
  const other = () => A[1 - cur];
  A.forEach(a => { a.preload = 'auto'; a.preservesPitch = true; });

  // ---- UI -----------------------------------------------------------------
  const icon = {
    play: '<svg viewBox="0 0 24 24" aria-hidden="true"><path d="M8 5v14l11-7z" fill="currentColor"/></svg>',
    pause: '<svg viewBox="0 0 24 24" aria-hidden="true"><path d="M7 5h4v14H7zM13 5h4v14h-4z" fill="currentColor"/></svg>',
    back: '<svg viewBox="0 0 24 24" aria-hidden="true"><path d="M12 5V2L7 6l5 4V7a6 6 0 1 1-6 6H4a8 8 0 1 0 8-8z" fill="currentColor"/></svg>',
    fwd: '<svg viewBox="0 0 24 24" aria-hidden="true"><path d="M12 5V2l5 4-5 4V7a6 6 0 1 0 6 6h2a8 8 0 1 1-8-8z" fill="currentColor"/></svg>',
    prev: '<svg viewBox="0 0 24 24" aria-hidden="true"><path d="M6 5h2v14H6zM20 5v14L9 12z" fill="currentColor"/></svg>',
    next: '<svg viewBox="0 0 24 24" aria-hidden="true"><path d="M16 5h2v14h-2zM4 5v14l11-7z" fill="currentColor"/></svg>',
    moon: '<svg viewBox="0 0 24 24" aria-hidden="true"><path d="M20 15.5A8.5 8.5 0 0 1 8.5 4 8.5 8.5 0 1 0 20 15.5z" fill="currentColor"/></svg>',
    close: '<svg viewBox="0 0 24 24" aria-hidden="true"><path d="M6 6l12 12M18 6L6 18" stroke="currentColor" stroke-width="2" stroke-linecap="round"/></svg>',
  };
  const bar = document.createElement('div');
  bar.className = 'lp';
  bar.hidden = true;
  bar.setAttribute('role', 'region');
  bar.setAttribute('aria-label', 'Listening');
  bar.innerHTML =
    '<div class="lp-in">' +
    ' <div class="lp-status"><b class="lp-title"></b><span class="lp-msg" role="status"></span></div>' +
    ' <div class="lp-time"><span class="lp-pos">0:00</span>' +
    '  <div class="lp-track"><div class="lp-ahead"></div><input class="lp-seek" type="range" min="0" max="1" step="1" value="0" aria-label="Position in chapter"></div>' +
    '  <span class="lp-dur">0:00</span></div>' +
    ' <div class="lp-row">' +
    '  <div class="lp-main">' +
    '   <button type="button" class="lp-prevch lp-hide-sm" aria-label="Previous chapter">' + icon.prev + '</button>' +
    '   <button type="button" class="lp-skip lp-back" aria-label="Back 15 seconds">' + icon.back + '<small>15</small></button>' +
    '   <button type="button" class="lp-play" aria-label="Play">' + icon.play + '</button>' +
    '   <button type="button" class="lp-skip lp-fwd" aria-label="Forward 30 seconds"><small>30</small>' + icon.fwd + '</button>' +
    '   <button type="button" class="lp-nextch lp-hide-sm" aria-label="Next chapter">' + icon.next + '</button>' +
    '  </div>' +
    '  <div class="lp-side">' +
    '   <button type="button" class="lp-chip lp-speed" aria-haspopup="true" aria-expanded="false" aria-label="Playback speed">1×</button>' +
    '   <button type="button" class="lp-chip lp-sleep" aria-haspopup="true" aria-expanded="false" aria-label="Sleep timer: off">' + icon.moon + '<span class="lp-sleep-t"></span></button>' +
    '   <button type="button" class="lp-close" aria-label="Stop listening">' + icon.close + '</button>' +
    '  </div>' +
    ' </div>' +
    ' <div class="lp-menu" role="menu" hidden></div>' +
    ' <div class="lp-sr" aria-live="polite"></div>' +
    '</div>';
  document.body.appendChild(bar);
  const $ = s => bar.querySelector(s);
  const ui = {
    title: $('.lp-title'), msg: $('.lp-msg'), pos: $('.lp-pos'), dur: $('.lp-dur'), seek: $('.lp-seek'),
    ahead: $('.lp-ahead'), play: $('.lp-play'), speed: $('.lp-speed'), sleep: $('.lp-sleep'),
    sleepT: $('.lp-sleep-t'), menu: $('.lp-menu'), live: $('.lp-sr'), prevch: $('.lp-prevch'), nextch: $('.lp-nextch'),
  };
  const toggleBtn = document.getElementById('listen');

  const fmt = ms => {
    const s = Math.max(0, Math.round(ms / 1000));
    const h = Math.floor(s / 3600), m = Math.floor(s / 60) % 60, ss = String(s % 60).padStart(2, '0');
    return h ? h + ':' + String(m).padStart(2, '0') + ':' + ss : m + ':' + ss;
  };
  const words = ms => {
    const s = Math.round(ms / 1000), m = Math.floor(s / 60);
    return m ? m + ' min ' + (s % 60) + ' s' : s + ' s';
  };
  function say(text) { ui.live.textContent = ''; setTimeout(() => { ui.live.textContent = text; }, 30); }
  function message(text, opts) {
    opts = opts || {};
    ui.msg.innerHTML = '';
    ui.msg.className = 'lp-msg' + (opts.error ? ' err' : '');
    if (opts.busy) { const s = document.createElement('span'); s.className = 'lp-spin'; ui.msg.appendChild(s); }
    if (text) ui.msg.appendChild(document.createTextNode(' ' + text));
    ui.msg.style.display = text || opts.busy ? '' : 'none';
  }

  // ---- text and highlighting ----------------------------------------------
  const textRoot = () => document.getElementById('ch-text');
  const supportsHighlight = typeof Highlight === 'function' && CSS.highlights;

  function rangeFor(seg) {
    const root = textRoot();
    if (!root || seg.block < 0) return null;
    const blockEl = root.children[seg.block];
    if (!blockEl) return null;
    const walker = document.createTreeWalker(blockEl, NodeFilter.SHOW_TEXT);
    const r = document.createRange();
    let pos = 0, started = false, n;
    while ((n = walker.nextNode())) {
      const len = n.data.length; // UTF-16, like the offsets Go computed
      if (!started && seg.start <= pos + len) { r.setStart(n, Math.max(0, seg.start - pos)); started = true; }
      if (started && seg.end <= pos + len) { r.setEnd(n, Math.max(0, seg.end - pos)); return r; }
      pos += len;
    }
    if (started) { r.setEnd(blockEl, blockEl.childNodes.length); return r; }
    return null;
  }

  function highlight(id) {
    if (id === curSeg) return;
    curSeg = id;
    if (!supportsHighlight) return;
    const seg = segById.get(id);
    const r = seg && rangeFor(seg);
    if (!r) { CSS.highlights.delete('listen-now'); return; }
    CSS.highlights.set('listen-now', new Highlight(r));
    follow(r);
  }

  function follow(r) {
    if (!prefs.follow || Date.now() < userScrollUntil) return;
    const rc = r.getBoundingClientRect();
    if (!rc.height) return;
    const top = (document.querySelector('.bar') || {}).offsetHeight || 56;
    const bottom = innerHeight - bar.offsetHeight;
    if (rc.top < top + 12 || rc.bottom > bottom - 12) {
      window.scrollTo({ top: scrollY + rc.top - top - (bottom - top) * 0.3, behavior: reduceMotion ? 'auto' : 'smooth' });
    }
  }
  // A reader scrolling by hand takes over for a few seconds.
  ['wheel', 'touchmove'].forEach(ev => addEventListener(ev, () => { userScrollUntil = Date.now() + 6000; }, { passive: true }));

  // The sentence under a tap or click, as a segment id.
  function segAtPoint(x, y) {
    let node, offset;
    if (document.caretPositionFromPoint) {
      const p = document.caretPositionFromPoint(x, y);
      if (!p) return -1;
      node = p.offsetNode; offset = p.offset;
    } else if (document.caretRangeFromPoint) {
      const r = document.caretRangeFromPoint(x, y);
      if (!r) return -1;
      node = r.startContainer; offset = r.startOffset;
    } else return -1;
    const root = textRoot();
    let top = node;
    while (top && top.parentNode !== root) top = top.parentNode;
    if (!top || top.nodeType !== 1) return -1;
    const block = Array.prototype.indexOf.call(root.children, top);
    let pos = 0;
    if (node.nodeType === 3) {
      const walker = document.createTreeWalker(top, NodeFilter.SHOW_TEXT);
      let n;
      while ((n = walker.nextNode()) && n !== node) pos += n.data.length;
      pos += offset;
    }
    let best = -1;
    for (const s of segs || []) {
      if (s.block < block) continue;
      if (s.block > block) { if (best < 0) best = s.id; break; }
      if (pos < s.end || best < 0) { best = s.id; if (pos < s.end) break; }
    }
    return best;
  }

  // The first sentence visible at the top of the page (reading -> listening).
  function firstVisibleSeg() {
    const top = ((document.querySelector('.bar') || {}).offsetHeight || 56) + 8;
    for (const s of segs || []) {
      const r = rangeFor(s);
      if (r && r.getBoundingClientRect().bottom > top) return s.id;
    }
    return 0;
  }

  // ---- timing ---------------------------------------------------------------
  function rebuildTimeline() {
    timeOf = new Map();
    for (const b of blocks) {
      for (const s of b.segs) {
        const t = timeOf.get(s.id);
        const start = b.startMs + s.start, end = b.startMs + s.end;
        if (t) t.end = end; else timeOf.set(s.id, { start, end });
      }
    }
    timeline = Array.from(timeOf.entries()).map(([id, t]) => ({ id, start: t.start, end: t.end }));
    timeline.sort((a, b) => a.start - b.start);
  }
  const renderedMs = () => blocks.reduce((t, b) => t + b.durationMs, 0);
  function totalMs() {
    const done = renderedMs();
    if (complete || !segs || !timeline.length) return done;
    // Estimate the rest from how long the rendered sentences took per character.
    let chars = 0, all = 0;
    for (const s of segs) { all += s.len; if (timeOf.has(s.id)) chars += s.len; }
    return chars ? Math.max(done, Math.round(done * all / chars)) : done;
  }
  function absMs() {
    if (curBlock < 0 || !blocks[curBlock]) return 0;
    return blocks[curBlock].startMs + el().currentTime * 1000;
  }
  function segAt(ms) {
    let lo = 0, hi = timeline.length - 1, best = -1;
    while (lo <= hi) {
      const mid = (lo + hi) >> 1;
      if (timeline[mid].start <= ms) { best = mid; lo = mid + 1; } else hi = mid - 1;
    }
    return best < 0 ? (timeline[0] ? timeline[0].id : -1) : timeline[best].id;
  }
  function blockAt(ms) {
    let b = 0;
    for (let i = 0; i < blocks.length; i++) if (blocks[i].startMs <= ms) b = i;
    return b;
  }

  // ---- playback -------------------------------------------------------------
  const blockSrc = i => base + 'listen/' + ch + '/' + blocks[i].file + '?k=' + key;

  function preloadNext() {
    const n = curBlock + 1;
    if (n < blocks.length && other().dataset.src !== blockSrc(n)) {
      other().dataset.src = blockSrc(n);
      other().src = blockSrc(n);
      other().load();
    }
  }

  function loadBlock(i, offsetSec, play) {
    const src = blockSrc(i);
    if (el().dataset.src !== src && other().dataset.src === src) {
      el().pause();
      cur = 1 - cur;
    } else if (el().dataset.src !== src) {
      el().dataset.src = src;
      el().src = src;
    }
    curBlock = i;
    el().playbackRate = prefs.rate;
    try { el().currentTime = offsetSec; } catch (e) {}
    if (play) doPlay();
    preloadNext();
    tick();
  }

  function doPlay() {
    wantPlaying = true;
    const p = el().play();
    if (p && p.catch) p.catch(err => {
      if (err && err.name === 'NotAllowedError') { wantPlaying = false; message('Press play to start.'); paint(); }
    });
    paint();
  }

  function pause() {
    wantPlaying = false;
    A.forEach(a => a.pause());
    savePosition(true);
    paint();
  }

  function play() {
    if (curBlock < 0) { startAt(curSeg > 0 ? curSeg : firstVisibleSeg(), true); return; }
    if (waiting) { wantPlaying = true; paint(); return; }
    doPlay();
  }

  // Start (or jump) to a sentence; waits if that part isn't rendered yet.
  function startAt(id, playNow) {
    pending = { seg: id, play: playNow };
    tryPending();
  }
  function tryPending() {
    if (!pending || !blocks.length) {
      if (pending && pending.play) { wantPlaying = true; paint(); }
      return;
    }
    const t = timeOf.get(pending.seg);
    if (!t) {
      if (complete) pending.seg = segAt(0); else { message('Preparing that part…', { busy: true }); return; }
    }
    const start = (timeOf.get(pending.seg) || { start: 0 }).start;
    const b = blockAt(start);
    // At high speeds playback can outrun the voice early in a chapter:
    // start once a couple of blocks are ready past this point.
    if (!complete && pending.play && prefs.rate > 1.25 && blocks.length - b < 3) {
      message('Preparing the voice…', { busy: true });
      return;
    }
    const play = pending.play;
    pending = null;
    curSeg = -1;
    loadBlock(b, Math.max(0, start - blocks[b].startMs) / 1000, play);
    highlight(segAt(start + 1));
  }

  function seek(ms) {
    if (!blocks.length) return;
    const limit = renderedMs() - 250;
    ms = Math.max(0, Math.min(ms, limit));
    const b = blockAt(ms);
    curSeg = -1;
    loadBlock(b, (ms - blocks[b].startMs) / 1000, wantPlaying);
    highlight(segAt(ms));
    if (!complete && ms >= limit) message('Still preparing the rest of the chapter…', { busy: true });
  }
  const skip = d => { if (blocks.length) seek(absMs() + d); };

  function stepSentence(d) {
    if (!timeline.length) return;
    const i = timeline.findIndex(t => t.id === segAt(absMs()));
    const j = Math.max(0, Math.min(timeline.length - 1, i + d));
    seek(timeline[j].start + 1);
  }

  function onEnded(e) {
    if (e.target !== el()) return;
    const n = curBlock + 1;
    if (n < blocks.length) { loadBlock(n, 0, true); return; }
    if (complete) { chapterEnded(); return; }
    waiting = true; // the next block is still rendering
    message('Preparing the voice…', { busy: true });
    paint();
  }
  A.forEach(a => {
    a.addEventListener('ended', onEnded);
    a.addEventListener('playing', () => {
      if (a !== el()) return;
      if (waiting) { waiting = false; message(complete ? '' : 'Preparing ahead…'); }
      paint();
    });
    a.addEventListener('pause', () => { if (a === el()) paint(); });
    a.addEventListener('error', () => {
      if (a === el() && a.dataset.src) message('Couldn\'t play this part of the chapter.', { error: true });
    });
  });

  function chapterEnded() {
    // Heard to the end: this chapter's audio is the first the cache frees.
    fetch(base + 'listen/' + ch + '/position?done=1&seg=' + Math.max(0, curSeg), { cache: 'no-store' }).catch(() => {});
    if (sleep && sleep.mode === 'chapter') {
      sleep = null;
      pause();
      say('Sleep timer: stopped at the end of the chapter.');
      paintSleep();
      return;
    }
    const next = navTarget('next');
    if (next) goChapter(next, true);
    else { pause(); message('That was the last downloaded chapter.'); }
  }

  // ---- render status --------------------------------------------------------
  async function poll() {
    clearTimeout(pollTimer);
    const want = ch;
    let st;
    try {
      st = await (await fetch(base + 'listen/' + want, { cache: 'no-store' })).json();
    } catch (e) {
      message('Couldn\'t reach the voice. Retrying…', { error: true });
      pollTimer = setTimeout(poll, 2000);
      return;
    }
    if (want !== ch) return; // the chapter changed while we waited
    state = st.state;
    if (st.state === 'novoice') {
      message('Listening needs the Phonon voice, which isn\'t installed yet.', { error: true });
      return;
    }
    if (st.state === 'notext') { message('This chapter has no English text to read aloud.', { error: true }); return; }
    if (st.state === 'error') { message('The voice stopped: ' + (st.error || 'unknown error'), { error: true }); return; }
    if (st.chapter) {
      if (key && st.chapter.key !== key) { curBlock = -1; A.forEach(a => { a.removeAttribute('src'); a.dataset.src = ''; }); }
      key = st.chapter.key;
      blocks = st.chapter.blocks || [];
      complete = st.state === 'ready' && st.chapter.complete;
      rebuildTimeline();
    }
    if (!blocks.length) message('Preparing the voice…', { busy: true });
    else if (!waiting && !pending && ui.msg.className.indexOf('err') < 0) message(complete ? '' : 'Preparing ahead…');
    if (pending) tryPending();
    if (waiting && curBlock + 1 < blocks.length) { waiting = false; loadBlock(curBlock + 1, 0, wantPlaying); }
    else if (waiting && complete) { waiting = false; chapterEnded(); }
    preloadNext();
    paint();
    if (!complete) pollTimer = setTimeout(poll, blocks.length ? 1500 : 400);
  }

  async function loadScript() {
    const want = ch;
    try {
      const j = await (await fetch(base + 'listen/' + want + '/script', { cache: 'no-store' })).json();
      if (want !== ch) return;
      segs = j.segments.map(a => ({ id: a[0], block: a[1], start: a[2], end: a[3], kind: a[4], len: a[5] }));
      segById = new Map(segs.map(s => [s.id, s]));
    } catch (e) { segs = []; }
  }

  // ---- chapters ---------------------------------------------------------------
  function navTarget(rel) {
    const a = document.querySelector('.nav a[rel=' + rel + ']');
    if (!a) return 0;
    const n = parseInt(a.getAttribute('href'), 10);
    return isNaN(n) ? 0 : n;
  }

  async function goChapter(n, playNow) {
    if (!n) return;
    savePosition(true);
    A.forEach(a => { a.pause(); a.removeAttribute('src'); a.dataset.src = ''; });
    let j;
    try { j = await (await fetch(base + n + '?part=json', { cache: 'no-store' })).json(); }
    catch (e) { message('Couldn\'t open the next chapter.', { error: true }); return; }
    const root = textRoot();
    if (root) root.innerHTML = j.html || '';
    ch = j.number;
    body.dataset.ch = ch;
    chTitle = headingOr(j.title);
    document.title = j.title + ' · ' + j.book;
    const t = document.querySelector('.bar .title');
    if (t) t.textContent = j.book + ' — ' + j.number + '/' + j.total;
    const nav = document.querySelector('.nav');
    if (nav) {
      nav.innerHTML = '';
      const link = (num, rel, label) => {
        const x = document.createElement(num ? 'a' : 'span');
        if (num) { x.href = String(num); x.rel = rel; }
        x.textContent = label;
        nav.appendChild(x);
      };
      link(j.prev, 'prev', '← Previous');
      link(j.next, 'next', 'Next →');
    }
    history.replaceState(null, '', base + ch);
    try { localStorage.setItem('na-last-' + slug, String(ch)); } catch (e) {}
    window.scrollTo(0, 0);
    // Reset and load the new chapter.
    segs = null; segById = new Map(); blocks = []; timeline = []; timeOf = new Map(); key = ''; complete = false;
    curBlock = -1; curSeg = -1; waiting = false;
    if (supportsHighlight) CSS.highlights.delete('listen-now');
    setMeta();
    paint();
    if (!j.listen) {
      message('This chapter has no English text to read aloud.', { error: true });
      wantPlaying = false;
      paint();
      return;
    }
    await loadScript();
    startAt(0, playNow);
    poll();
  }

  // ---- position -------------------------------------------------------------
  function savePosition(force) {
    if (curSeg < 0) return;
    const now = Date.now();
    if (!force && now - lastSaved < 5000) return;
    lastSaved = now;
    fetch(base + 'listen/' + ch + '/position?seg=' + curSeg, { cache: 'no-store' }).catch(() => {});
  }

  // ---- the loop ---------------------------------------------------------------
  let lastPaint = 0;
  let looping = false;
  function loop() {
    if (looping) return;
    looping = true;
    const step = () => {
      tick();
      if (open && !el().paused) requestAnimationFrame(step); else looping = false;
    };
    requestAnimationFrame(step);
  }
  function tick() {
    if (!open) return;
    if (curBlock >= 0) {
      const ms = absMs();
      highlight(segAt(ms));
      if (!el().paused) savePosition(false);
    }
    const now = performance.now();
    if (now - lastPaint > 250) { lastPaint = now; paintTime(); }
  }
  A.forEach(a => a.addEventListener('play', loop));
  A.forEach(a => a.addEventListener('seeked', tick));

  // Sleep timer: counts listening time, fades out over the last 10 s.
  setInterval(() => {
    if (!sleep || sleep.mode !== 'min' || el().paused) return;
    sleep.left -= 1000;
    if (sleep.left <= 10000) A.forEach(a => { a.volume = Math.max(0, sleep.left / 10000); });
    if (sleep.left <= 0) {
      sleep = null;
      pause();
      A.forEach(a => { a.volume = 1; });
      say('Sleep timer: paused.');
    }
    paintSleep();
  }, 1000);

  // ---- painting ---------------------------------------------------------------
  function paintTime() {
    const tot = totalMs(), pos = Math.min(absMs(), tot || 0);
    ui.pos.textContent = fmt(pos);
    ui.dur.textContent = (complete ? '' : '~') + fmt(tot);
    if (document.activeElement !== ui.seek) {
      ui.seek.max = String(Math.max(1, Math.round(tot / 1000)));
      ui.seek.value = String(Math.round(pos / 1000));
    }
    ui.seek.setAttribute('aria-valuetext', 'Chapter ' + ch + ', ' + words(pos) + ' of ' + words(tot));
    ui.ahead.style.width = (tot ? Math.min(100, renderedMs() / tot * 100) : 0) + '%';
    setPosition(pos, tot);
  }
  function paint() {
    const playing = wantPlaying && (!el().paused || waiting || !!pending);
    ui.play.innerHTML = playing ? icon.pause : icon.play;
    ui.play.setAttribute('aria-label', playing ? 'Pause' : 'Play');
    ui.speed.textContent = prefs.rate + '×';
    ui.title.textContent = 'Ch. ' + ch + ' · ' + chTitle;
    ui.prevch.disabled = !navTarget('prev');
    ui.nextch.disabled = !navTarget('next');
    if (toggleBtn) toggleBtn.setAttribute('aria-pressed', String(open));
    if ('mediaSession' in navigator) navigator.mediaSession.playbackState = playing ? 'playing' : 'paused';
    paintTime();
  }
  function paintSleep() {
    let label = 'Sleep timer: off', t = '';
    if (sleep && sleep.mode === 'chapter') { label = 'Sleep timer: end of chapter'; t = 'Ch'; }
    else if (sleep) { t = fmt(sleep.left); label = 'Sleep timer: ' + words(sleep.left) + ' left'; }
    ui.sleepT.textContent = t;
    ui.sleep.setAttribute('aria-label', label);
  }

  // ---- menus ------------------------------------------------------------------
  let menuFor = null;
  function closeMenu() {
    ui.menu.hidden = true;
    if (menuFor) menuFor.setAttribute('aria-expanded', 'false');
    menuFor = null;
  }
  function showMenu(btn, title, items) {
    if (menuFor === btn) { closeMenu(); return; }
    closeMenu();
    menuFor = btn;
    btn.setAttribute('aria-expanded', 'true');
    ui.menu.innerHTML = '';
    const h = document.createElement('h3');
    h.textContent = title;
    ui.menu.appendChild(h);
    for (const it of items) {
      if (it === '-') { const s = document.createElement('div'); s.className = 'lp-sep'; ui.menu.appendChild(s); continue; }
      const b = document.createElement('button');
      b.type = 'button';
      b.setAttribute('role', it.checked === undefined ? 'menuitem' : 'menuitemradio');
      if (it.checked !== undefined) b.setAttribute('aria-checked', String(it.checked));
      b.textContent = it.label;
      b.addEventListener('click', () => { it.run(); closeMenu(); btn.focus(); });
      ui.menu.appendChild(b);
    }
    ui.menu.hidden = false;
    const first = ui.menu.querySelector('[aria-checked=true]') || ui.menu.querySelector('button');
    if (first) first.focus();
  }
  function setRate(r) {
    prefs.rate = r;
    savePrefs();
    A.forEach(a => { a.playbackRate = r; });
    say('Speed ' + r + ' times');
    paint();
  }
  ui.speed.addEventListener('click', () => showMenu(ui.speed, 'Speed', SPEEDS.map(r => ({
    label: r + '×' + (r === 1 ? ' (normal)' : ''), checked: r === prefs.rate, run: () => setRate(r),
  }))));
  ui.sleep.addEventListener('click', () => {
    const set = (mode, min) => () => {
      sleep = mode ? { mode, left: (min || 0) * 60000 } : null;
      A.forEach(a => { a.volume = 1; });
      say(mode === 'chapter' ? 'Sleep timer: end of chapter' : mode ? 'Sleep timer: ' + min + ' minutes' : 'Sleep timer off');
      paintSleep();
    };
    const items = [{ label: 'Off', checked: !sleep, run: set(null) }];
    [5, 10, 15, 30, 45, 60].forEach(m => items.push({ label: m + ' minutes', checked: false, run: set('min', m) }));
    items.push({ label: 'End of chapter', checked: !!sleep && sleep.mode === 'chapter', run: set('chapter') });
    if (sleep && sleep.mode === 'min') {
      items.push('-');
      [5, 15, 30].forEach(m => items.push({ label: '+' + m + ' minutes', run: () => { sleep.left += m * 60000; A.forEach(a => { a.volume = 1; }); paintSleep(); say('Sleep timer extended'); } }));
    }
    showMenu(ui.sleep, sleep && sleep.mode === 'min' ? 'Sleep timer · ' + fmt(sleep.left) + ' left' : 'Sleep timer', items);
  });
  document.addEventListener('click', e => { if (menuFor && !bar.contains(e.target)) closeMenu(); });

  // ---- controls ---------------------------------------------------------------
  ui.play.addEventListener('click', () => { if (wantPlaying && !el().paused) pause(); else play(); });
  $('.lp-back').addEventListener('click', () => skip(-15000));
  $('.lp-fwd').addEventListener('click', () => skip(30000));
  ui.prevch.addEventListener('click', () => goChapter(navTarget('prev'), wantPlaying));
  ui.nextch.addEventListener('click', () => goChapter(navTarget('next'), wantPlaying));
  $('.lp-close').addEventListener('click', () => setOpen(false));
  ui.seek.addEventListener('input', () => { ui.pos.textContent = fmt(Number(ui.seek.value) * 1000); });
  ui.seek.addEventListener('change', () => { seek(Number(ui.seek.value) * 1000); ui.seek.blur(); });

  // Tap a sentence to play from it.
  document.addEventListener('click', e => {
    if (!open || !segs) return;
    const root = textRoot();
    if (!root || !root.contains(e.target) || e.target.closest('a')) return;
    const sel = window.getSelection();
    if (sel && !sel.isCollapsed) return; // selecting text, not tapping
    const id = segAtPoint(e.clientX, e.clientY);
    if (id >= 0) { userScrollUntil = 0; startAt(id, true); }
  });

  if (toggleBtn) toggleBtn.addEventListener('click', e => { e.stopPropagation(); setOpen(!open, true); });

  // Keys while listening (captured before the reader's own arrow-key paging).
  addEventListener('keydown', e => {
    const t = e.target;
    if (t && (t.tagName === 'INPUT' && t !== ui.seek || t.tagName === 'TEXTAREA' || t.tagName === 'SELECT' || t.isContentEditable)) return;
    if ((e.key === 'l' || e.key === 'L') && !e.ctrlKey && !e.metaKey && !e.altKey) { e.preventDefault(); setOpen(!open, true); return; }
    if (!open) return;
    let handled = true;
    switch (e.key) {
      case ' ': case 'k': if (t && t.tagName === 'BUTTON' && e.key === ' ') { handled = false; break; }
        if (wantPlaying && !el().paused) pause(); else play(); break;
      case 'ArrowLeft': if (e.shiftKey) stepSentence(-1); else skip(-15000); break;
      case 'ArrowRight': if (e.shiftKey) stepSentence(1); else skip(30000); break;
      case '[': setRate(SPEEDS[Math.max(0, SPEEDS.indexOf(prefs.rate) - 1)] || 1); break;
      case ']': setRate(SPEEDS[Math.min(SPEEDS.length - 1, SPEEDS.indexOf(prefs.rate) + 1)] || 1); break;
      case 'Escape': if (menuFor) closeMenu(); else handled = false; break;
      case 'PageUp': case 'PageDown': case 'ArrowUp': case 'ArrowDown': case 'Home': case 'End':
        userScrollUntil = Date.now() + 6000; handled = false; break;
      default: handled = false;
    }
    if (handled) { e.preventDefault(); e.stopImmediatePropagation(); }
  }, true);

  // ---- Windows media controls (flyout, lock screen, media keys) --------------
  function setMeta() {
    if (!('mediaSession' in navigator)) return;
    navigator.mediaSession.metadata = new MediaMetadata({
      title: chTitle, artist: bookTitle, album: 'InkShelfs',
      artwork: [{ src: base + 'cover', sizes: '512x768', type: 'image/jpeg' }],
    });
  }
  function setPosition(pos, tot) {
    if (!('mediaSession' in navigator) || !navigator.mediaSession.setPositionState || !tot) return;
    try {
      navigator.mediaSession.setPositionState({ duration: tot / 1000, playbackRate: prefs.rate, position: Math.min(pos, tot) / 1000 });
    } catch (e) {}
  }
  if ('mediaSession' in navigator) {
    const on = (name, fn) => { try { navigator.mediaSession.setActionHandler(name, fn); } catch (e) {} };
    on('play', () => play());
    on('pause', () => pause());
    on('stop', () => pause());
    on('seekbackward', d => skip(-((d && d.seekOffset) || 15) * 1000));
    on('seekforward', d => skip(((d && d.seekOffset) || 30) * 1000));
    on('seekto', d => seek(d.seekTime * 1000));
    // Next/previous: chapters (Windows doesn't pass fast-forward/rewind to
    // web pages, so skips live on the player bar and keyboard).
    on('previoustrack', () => { if (absMs() > 5000) seek(0); else goChapter(navTarget('prev'), true); });
    on('nexttrack', () => goChapter(navTarget('next'), true));
  }

  // ---- open / close -----------------------------------------------------------
  async function setOpen(v, fromUser) {
    if (v === open) return;
    open = v;
    bar.hidden = !v;
    body.classList.toggle('listening', v);
    if (!v) {
      pause();
      if (supportsHighlight) CSS.highlights.delete('listen-now');
      clearTimeout(pollTimer);
      closeMenu();
      paint();
      return;
    }
    setMeta();
    paintSleep();
    paint();
    if (!segs) await loadScript();
    // Pick up where the reader is: the saved listening place, or the first
    // sentence on screen if they've scrolled.
    let start = 0;
    const saved = Number(body.dataset.seg || 0);
    if (curBlock >= 0) start = -1;
    else if (scrollY > 200) start = firstVisibleSeg();
    else if (saved > 0) start = saved;
    if (start >= 0) startAt(start, !!fromUser);
    else if (fromUser) play();
    poll();
    ui.play.focus();
  }

  window.addEventListener('pagehide', () => savePosition(true));
  if (/[?&]listen=1/.test(location.search)) {
    history.replaceState(null, '', location.pathname);
    setOpen(true, true);
  }
})();
