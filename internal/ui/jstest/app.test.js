// SPDX-License-Identifier: LGPL-3.0-or-later

// Tests of web/static/app.js (make test-js): where the focus goes when a
// live update changes the part of the page that has it. The script runs on a page of the elements it reads in the
// document of dom.js; fake streams stand for those of the server.
'use strict';

const assert = require('node:assert/strict');
const { test, mock } = require('node:test');
const { Element, install } = require('./dom.js');

const start = Date.parse('2026-01-02T08:00:00Z');
mock.timers.enable({ apis: ['setTimeout', 'Date'], now: start });

const page = install();
const streams = [];
globalThis.EventSource = class {
  static CONNECTING = 0;
  static OPEN = 1;
  static CLOSED = 2;
  constructor(url) {
    this.url = url;
    this.readyState = 0;
    streams.push(this);
  }
  addEventListener() {}
  removeEventListener() {}
  close() { this.readyState = 2; }
};
globalThis.htmx = {};
globalThis.addEventListener = () => {};
globalThis.location = { href: 'http://localhost/clusters/sind/dev' };
// The server does not answer the probe of a lost connection.
globalThis.fetch = () => new Promise(() => {});

// make builds an element with attributes and children.
function make(tag, attrs, ...children) {
  const e = new Element(tag);
  Object.entries(attrs || {}).forEach(([k, v]) => e.setAttribute(k, v));
  e.append(...children);
  return e;
}

// row is a row of the Nodes tab: the checkbox of a node, and its Copy ssh
// button.
function row(name) {
  return make('tr', { 'data-pg-item': name },
    make('td', {}, make('input', { type: 'checkbox', 'data-pg-sel': name, 'aria-label': 'Select ' + name })),
    make('td', {}, make('button', { type: 'button', 'data-pg-copy-text': 'sind ssh ' + name + '.dev', 'aria-label': 'Copy ssh: ' + name })));
}

// setRow makes the elements of a row those of another node, as idiomorph
// does to the rows, which have no id, by their place.
function setRow(tr, name) {
  const fresh = row(name);
  tr.setAttribute('data-pg-item', name);
  ['input', 'button'].forEach(tag => {
    const to = tr.querySelector(tag);
    fresh.querySelector(tag).attributes.forEach(a => to.setAttribute(a.name, a.value));
  });
}

const h1 = make('h1', {}, 'dev');
const tbody = make('tbody');
const frag = make('section', { id: 'frag' }, make('table', {}, tbody));
const conn = make('div', { id: 'conn' });
page.body.append(make('div', { class: 'app' }, conn, make('main', {}, h1, frag)), make('div', { id: 'say' }));

require('../web/static/app.js');
page.dispatch('DOMContentLoaded');

// morph is a live update of the fragment: change changes the rows.
function morph(change) {
  page.body.dispatch('htmx:sseBeforeMessage', { target: frag });
  change();
  page.body.dispatch('htmx:sseMessage', { target: frag });
}

test('the focus stays on the control of its node when a row above goes', () => {
  tbody.replaceChildren(row('worker-0'), row('worker-1'), row('worker-2'));
  const [r0, r1, r2] = tbody.children;
  r1.querySelector('button').focus();
  morph(() => { setRow(r0, 'worker-1'); setRow(r1, 'worker-2'); r2.remove(); });
  assert.equal(document.activeElement, r0.querySelector('button'));
  assert.equal(document.activeElement.getAttribute('data-pg-copy-text'), 'sind ssh worker-1.dev');
});

test('a control that goes gives the focus to the heading, not to the control of another node', () => {
  tbody.replaceChildren(row('worker-0'), row('worker-1'));
  const [, r1] = tbody.children;
  r1.querySelector('input').focus();
  morph(() => r1.remove());
  assert.equal(document.activeElement, h1);
});
