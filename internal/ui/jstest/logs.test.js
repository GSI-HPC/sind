// SPDX-License-Identifier: LGPL-3.0-or-later

// Tests of web/static/js/logs.js (make test-js): what the Logs tab shows
// when its tab is hidden and shown again. The script runs on a panel of
// the elements of logs_tab.tmpl in the document of dom.js; a fake
// EventSource stands for the stream of the server.
'use strict';

const assert = require('node:assert/strict');
const { test } = require('node:test');
const { Element, install } = require('./dom.js');

const page = install();
const streams = [];
globalThis.EventSource = class {
  constructor(url) {
    this.url = url;
    this.closed = false;
    this.on = new Map();
    streams.push(this);
  }
  addEventListener(type, fn) { this.on.set(type, fn); }
  close() { this.closed = true; }
  // send gives the panel lines of the log, as the server does.
  send(...lines) { lines.forEach(data => this.on.get('line')({ data })); }
};
globalThis.MutationObserver = class { observe() {} };
globalThis.addEventListener = () => {};
globalThis.Idiomorph = { defaults: { callbacks: {} } };
globalThis.location = { href: 'http://localhost/clusters/sind/dev?tab=logs' };
globalThis.history = { state: null, replaceState() {} };
require('../web/static/js/logs.js');

// open draws a new Logs tab and starts the script on it, which opens its
// first stream. It returns the elements that the tests read and press.
function open() {
  const add = (parent, tag, attrs) => {
    const e = new Element(tag);
    Object.entries(attrs).forEach(([k, v]) => e.setAttribute(k, v));
    parent.appendChild(e);
    return e;
  };
  page.body.replaceChildren();
  const root = add(page.body, 'section', { 'data-logs': '', 'data-realm': 'sind', 'data-cluster': 'dev', 'data-sind': 'sind', 'data-suffix': '.dev' });
  const p = { root };
  for (const name of ['node', 'source', 'unit', 'lines']) p[name] = add(root, 'select', { ['data-logs-' + name]: '' });
  p.node.value = 'controller';
  p.node.selectedOptions = [];
  p.source.value = 'journal';
  p.lines.value = '200';
  p.lines.options = [{ value: '200' }];
  for (const name of ['unit-fld', 'count', 'said', 'state', 'cmd']) p[name] = add(root, 'span', { ['data-logs-' + name]: '' });
  for (const name of ['q', 'errors']) p[name] = add(root, 'input', { ['data-logs-' + name]: '' });
  for (const name of ['follow', 'pause', 'clear', 'copy', 'copy-lines', 'download']) p[name] = add(root, 'button', { ['data-logs-' + name]: '' });
  p.box = add(root, 'pre', { 'data-logs-box': '' });
  page.dispatch('DOMContentLoaded');
  // The lines reach the box in the next frame.
  p.frame = () => page.frames.splice(0).forEach(fn => fn());
  p.lines = () => p.box.children.map(c => c.textContent);
  return p;
}

test('a panel that follows starts anew with the last lines when its tab is shown', () => {
  const p = open();
  streams.at(-1).send('a', 'b');
  p.frame();
  page.dispatch('sind:sleep');
  assert.ok(streams.at(-1).closed);
  assert.equal(p.state.textContent, 'Paused while the tab is hidden');

  page.dispatch('sind:wake');
  assert.deepEqual(p.lines(), [], 'the stream sends its last lines again');
  assert.equal(streams.at(-1).closed, false, 'a new stream');
  streams.at(-1).send('a', 'b', 'c');
  p.frame();
  assert.deepEqual(p.lines(), ['a\n', 'b\n', 'c\n']);
});

test('a paused panel keeps its lines when its tab is shown, until Follow', () => {
  const p = open();
  streams.at(-1).send('a', 'b');
  p.frame();
  p.pause.dispatch('click');
  streams.at(-1).send('c');
  const before = streams.length;
  page.dispatch('sind:sleep');
  page.dispatch('sind:wake');
  assert.deepEqual(p.lines(), ['a\n', 'b\n'], 'the lines that the user paused to read stay');
  assert.equal(p.count.textContent, '2 lines');
  assert.equal(streams.length, before, 'no new stream while paused');
  assert.equal(p.state.textContent, 'Paused. Follow shows the last lines again.');

  p.follow.dispatch('click');
  assert.equal(streams.length, before + 1, 'Follow opens the stream again');
  assert.deepEqual(p.lines(), [], 'and starts anew');
  assert.equal(p.follow.getAttribute('aria-pressed'), 'true');
  streams.at(-1).send('b', 'c', 'd');
  p.frame();
  assert.deepEqual(p.lines(), ['b\n', 'c\n', 'd\n'], 'each line once');
});

test('a second press of Copy lines gives the button its label back', async () => {
  const timers = new Map();
  const { setTimeout: set, clearTimeout: clear } = globalThis;
  let id = 0;
  globalThis.setTimeout = fn => { timers.set(++id, fn); return id; };
  globalThis.clearTimeout = i => timers.delete(i);
  globalThis.sindCopy = { text: () => Promise.resolve(true) };
  try {
    const p = open();
    const btn = p['copy-lines'];
    btn.textContent = 'Copy lines';
    streams.at(-1).send('a');
    p.frame();
    for (let i = 0; i < 2; i++) {
      btn.dispatch('click', { target: btn });
      await Promise.resolve();
      assert.equal(btn.textContent, 'Copied');
    }
    for (const fn of [...timers.values()]) fn();
    assert.equal(btn.textContent, 'Copy lines');
  } finally {
    globalThis.setTimeout = set;
    globalThis.clearTimeout = clear;
  }
});
