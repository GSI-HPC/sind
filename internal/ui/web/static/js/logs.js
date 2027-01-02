// SPDX-License-Identifier: LGPL-3.0-or-later

// The Logs tab of the cluster page: one EventSource on /logs/{realm}/{cluster}
// that appends each line to a <pre> as text. It follows (keeps the scroll at
// the bottom) until the reader scrolls up or presses Pause, and keeps the
// last lines (data-keep). The filter and "errors and warnings only" hide
// lines without dropping them; Copy lines and Download take the lines
// shown. The stream closes when the tab goes away. The node, the source,
// the unit, the line count and the filter go into the address, as the
// server reads them, so that a reload or a shared link shows the same log.
(() => {
  'use strict';

  function init(root) {
    const $ = sel => root.querySelector(sel);
    const nodeSel = $('[data-logs-node]');
    const sourceSel = $('[data-logs-source]');
    const unitFld = $('[data-logs-unit-fld]');
    const unitSel = $('[data-logs-unit]');
    const linesSel = $('[data-logs-lines]');
    const qInp = $('[data-logs-q]');
    const errChk = $('[data-logs-errors]');
    const countEl = $('[data-logs-count]');
    const said = $('[data-logs-said]');
    const followBtn = $('[data-logs-follow]');
    const pauseBtn = $('[data-logs-pause]');
    const box = $('[data-logs-box]');
    const state = $('[data-logs-state]');
    const cmd = $('[data-logs-cmd]');
    const realm = root.dataset.realm;
    const cluster = root.dataset.cluster;
    const sind = root.dataset.sind;
    const suffix = root.dataset.suffix;
    const MAX_LINES = Number(root.dataset.keep) || 10000;
    let es = null;
    let following = true;
    let paused = false;
    let backlog = [];
    let n = 0;
    // total counts the log lines in the box, shown those the filter shows.
    let total = 0;
    let shown = 0;
    let saidTimer = 0;

    function setState(text) { state.textContent = text; }

    function fillUnits() {
      const opt = nodeSel.selectedOptions[0];
      const units = opt && opt.dataset.units ? opt.dataset.units.split(' ') : [];
      const old = unitSel.value;
      unitSel.replaceChildren();
      for (const u of ['', ...units]) {
        const o = document.createElement('option');
        o.value = u;
        o.textContent = u === '' ? 'all units' : u;
        unitSel.append(o);
      }
      if (old === '' || units.includes(old)) unitSel.value = old;
      else unitSel.value = units.length ? units[0] : '';
      showUnit();
    }

    function showUnit() { unitFld.hidden = sourceSel.value !== 'journal'; }

    // showCommand writes the command of a terminal that shows the same log,
    // as LogsTabView.Command in Go does.
    function showCommand() {
      const arg = nodeSel.value + suffix;
      const n = ' -f -n ' + linesSel.value;
      if (sourceSel.value !== 'journal') cmd.textContent = sind + ' logs ' + arg + n;
      else if (unitSel.value) cmd.textContent = sind + ' logs ' + arg + ' ' + unitSel.value + n;
      else cmd.textContent = sind + ' ssh ' + arg + ' -- journalctl' + n;
    }

    // keepInAddress writes the choices into the address of the page.
    function keepInAddress() {
      const u = new URL(location.href);
      const q = u.searchParams;
      q.set('tab', 'logs');
      // The Logs tab of a node page has its node in the path.
      if (root.hasAttribute('data-logs-fixed')) q.delete('node');
      else q.set('node', nodeSel.value);
      if (sourceSel.value === 'journal') {
        q.set('source', 'journal');
        q.set('unit', unitSel.value);
      } else {
        q.delete('source');
        q.delete('unit');
      }
      if (linesSel.value !== linesSel.options[0].value) q.set('lines', linesSel.value);
      else q.delete('lines');
      // The server refuses a value longer than maxlength in bytes (UTF-8),
      // so such a filter stays out of the address.
      if (qInp.value && new TextEncoder().encode(qInp.value).length <= qInp.maxLength) q.set('q', qInp.value);
      else q.delete('q');
      if (errChk.checked) q.set('level', 'warn');
      else q.delete('level');
      history.replaceState(history.state, '', u);
    }

    // matches tells whether the filter shows a line. Notices always show.
    function matches(el) {
      if (!el.classList.contains('logs-line')) return true;
      if (errChk.checked && !el.classList.contains('logs-err') && !el.classList.contains('logs-warn')) return false;
      const q = qInp.value.trim().toLowerCase();
      return q === '' || el.textContent.toLowerCase().includes(q);
    }

    function filtering() { return errChk.checked || qInp.value.trim() !== ''; }

    function showCount() {
      const lines = total === 1 ? ' line' : ' lines';
      countEl.textContent = filtering() ? shown + ' of ' + total + lines : total + lines;
    }

    function addLine(text, cls) {
      const el = document.createElement('span');
      el.className = cls;
      el.textContent = text + '\n';
      el.hidden = !matches(el);
      box.append(el);
      n++;
      if (cls !== 'logs-notice') { total++; if (!el.hidden) shown++; }
      while (n > MAX_LINES) {
        const old = box.firstElementChild;
        if (old.classList.contains('logs-line')) { total--; if (!old.hidden) shown--; }
        old.remove();
        n--;
      }
    }

    // refilter applies the filter to every line, and says how many show.
    function refilter() {
      shown = 0;
      for (const el of box.children) {
        el.hidden = !matches(el);
        if (!el.hidden && el.classList.contains('logs-line')) shown++;
      }
      showCount();
      keepInAddress();
      clearTimeout(saidTimer);
      saidTimer = setTimeout(() => {
        said.textContent = filtering() ? 'Showing ' + shown + ' of ' + total + ' lines.' : 'Showing all ' + total + ' lines.';
      }, 400);
    }

    // shownText is the text of the log lines that the filter shows.
    function shownText() {
      let text = '';
      for (const el of box.querySelectorAll('.logs-line:not([hidden])')) text += el.textContent;
      return text;
    }

    function fileName() {
      let name = nodeSel.value + suffix + '-' + sourceSel.value;
      if (sourceSel.value === 'journal' && unitSel.value) name += '-' + unitSel.value;
      return name + '.log';
    }

    function flash(btn, text) {
      // A second click finds the button at text: its label is the first.
      const label = btn.dataset.logsLabel || btn.textContent;
      btn.dataset.logsLabel = label;
      btn.textContent = text;
      clearTimeout(btn.logsTimer);
      btn.logsTimer = setTimeout(() => { btn.textContent = label; delete btn.dataset.logsLabel; }, 1500);
    }

    function flush() {
      for (const [text, cls] of backlog) addLine(text, cls);
      backlog = [];
      showCount();
      if (following) box.scrollTop = box.scrollHeight;
    }

    function push(text, cls) {
      if (paused) {
        backlog.push([text, cls]);
        if (backlog.length > MAX_LINES) backlog.shift();
        return;
      }
      backlog.push([text, cls]);
      if (backlog.length === 1) requestAnimationFrame(flush);
    }

    function lineClass(text) {
      if (/\b(error|fail(ed|ure)?|fatal|panic)\b/i.test(text)) return 'logs-line logs-err';
      if (/\bwarn(ing)?\b/i.test(text)) return 'logs-line logs-warn';
      return 'logs-line';
    }

    function stop() {
      if (es) { es.close(); es = null; }
    }

    // ended says that the stream ended: no new line comes, so Follow and
    // Pause are off, and the tab of a node that does not run says where
    // its log ends (data-logs-ended).
    function ended() {
      flush();
      for (const b of [followBtn, pauseBtn]) { b.disabled = true; b.setAttribute('aria-pressed', 'false'); }
      setState(root.dataset.logsEnded || 'The log ended');
    }

    function start() {
      stop();
      followBtn.disabled = pauseBtn.disabled = false;
      followBtn.setAttribute('aria-pressed', String(!paused));
      pauseBtn.setAttribute('aria-pressed', String(paused));
      const q = new URLSearchParams({ node: nodeSel.value, source: sourceSel.value, lines: linesSel.value });
      if (sourceSel.value === 'journal' && unitSel.value) q.set('unit', unitSel.value);
      es = new EventSource('/logs/' + encodeURIComponent(realm) + '/' + encodeURIComponent(cluster) + '?' + q);
      const mine = es;
      setState('Connecting…');
      mine.onopen = () => setState(paused ? 'Paused' : 'Following');
      mine.addEventListener('line', ev => push(ev.data, lineClass(ev.data)));
      mine.addEventListener('notice', ev => push(ev.data, 'logs-notice'));
      mine.addEventListener('end', () => { mine.close(); ended(); });
      // The browser would reconnect and send the first lines again.
      mine.onerror = () => { mine.close(); if (es === mine) { es = null; setState('Not connected. Change a choice to connect again.'); } };
    }

    function clear() {
      box.replaceChildren();
      backlog = [];
      n = total = shown = 0;
      showCount();
    }

    function reselect() {
      asleep = false;
      clear();
      showCommand();
      keepInAddress();
      start();
    }

    function setPaused(p) {
      paused = p;
      followBtn.setAttribute('aria-pressed', String(!p));
      pauseBtn.setAttribute('aria-pressed', String(p));
      if (es) setState(p ? 'Paused' : 'Following');
      if (!p) flush();
    }

    nodeSel.addEventListener('change', () => { fillUnits(); reselect(); });
    sourceSel.addEventListener('change', () => { showUnit(); reselect(); });
    unitSel.addEventListener('change', reselect);
    linesSel.addEventListener('change', reselect);
    qInp.addEventListener('input', refilter);
    errChk.addEventListener('change', refilter);
    followBtn.addEventListener('click', () => {
      following = true;
      if (asleep) {
        // A paused panel kept its lines while the tab was hidden: Follow
        // starts anew with the last lines of the stream.
        asleep = false;
        paused = false;
        clear();
        start();
        return;
      }
      setPaused(false);
    });
    pauseBtn.addEventListener('click', () => setPaused(true));
    $('[data-logs-clear]').addEventListener('click', clear);
    $('[data-logs-copy]').addEventListener('click', ev => {
      window.sindCopy.text(cmd.textContent).then(ok => {
        if (!ok) window.sindCopy.select(cmd);
        ev.target.textContent = ok ? 'Copied' : 'Press Ctrl+C';
        setTimeout(() => { ev.target.textContent = 'Copy'; }, 1500);
      });
    });
    $('[data-logs-copy-lines]').addEventListener('click', ev => {
      const text = shownText();
      if (!text) { said.textContent = 'No lines to copy.'; return; }
      window.sindCopy.text(text).then(ok => {
        if (!ok) { said.textContent = 'Could not copy. Use Download.'; return; }
        flash(ev.target, 'Copied');
        said.textContent = 'Copied the lines shown.';
      });
    });
    $('[data-logs-download]').addEventListener('click', ev => {
      const text = shownText();
      if (!text) { said.textContent = 'No lines to download.'; return; }
      const a = document.createElement('a');
      a.href = URL.createObjectURL(new Blob([text], { type: 'text/plain' }));
      a.download = fileName();
      a.click();
      setTimeout(() => URL.revokeObjectURL(a.href), 1000);
      flash(ev.target, 'Saved');
    });
    // Scrolling up stops the pinning; reaching the bottom brings it back.
    box.addEventListener('scroll', () => {
      following = box.scrollTop + box.clientHeight >= box.scrollHeight - 8;
    });
    window.addEventListener('pagehide', stop);
    // A tab that is hidden for a moment lets its streams go (app.js). The
    // stream sends its last lines again when it opens, so the panel starts
    // anew with them when the tab is shown. A paused panel keeps the lines
    // it shows instead, and stays closed until Follow (asleep).
    let slept = false;
    let asleep = false;
    document.addEventListener('sind:sleep', () => {
      if (!es || !root.isConnected) return;
      stop();
      slept = true;
      setState('Paused while the tab is hidden');
    });
    document.addEventListener('sind:wake', () => {
      if (!slept || !root.isConnected) return;
      slept = false;
      if (paused) {
        asleep = true;
        setState('Paused. Follow shows the last lines again.');
        return;
      }
      clear();
      start();
    });

    // The tab can be swapped out of the page: stop when the root leaves.
    new MutationObserver(() => { if (!root.isConnected) stop(); })
      .observe(document.body, { childList: true, subtree: true });

    // The server drew the choices of the address.
    showUnit();
    showCommand();
    showCount();
    start();
  }

  function scan(node) {
    for (const root of node.querySelectorAll('[data-logs]:not([data-logs-ready])')) {
      root.dataset.logsReady = '1';
      init(root);
    }
  }

  // A live update of the page morphs the tab in again: the panel that this
  // script runs stays as it is, with its stream and its lines.
  Idiomorph.defaults.callbacks.beforeNodeMorphed = old =>
    !(old instanceof Element && old.hasAttribute('data-logs-ready'));

  document.addEventListener('DOMContentLoaded', () => scan(document));
  // htmx swaps in a tab body after the page has loaded.
  document.addEventListener('htmx:afterSwap', ev => scan(ev.target));
})();
