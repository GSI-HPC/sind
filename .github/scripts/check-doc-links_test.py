#!/usr/bin/env python3
# SPDX-License-Identifier: LGPL-3.0-or-later
"""Tests of check-doc-links.py on small sites: python3 check-doc-links_test.py"""
import contextlib
import importlib.util
import io
import pathlib
import tempfile
import unittest

spec = importlib.util.spec_from_file_location(
    "check_doc_links", pathlib.Path(__file__).with_name("check-doc-links.py"))
links = importlib.util.module_from_spec(spec)
spec.loader.exec_module(links)


def check(files):
    """Writes files into a site under /docs/ and returns the exit status and
    the output of the check."""
    with tempfile.TemporaryDirectory() as tmp:
        site = pathlib.Path(tmp, "public")
        for name, html in files.items():
            path = site / name
            path.parent.mkdir(parents=True, exist_ok=True)
            path.write_text(html, encoding="utf-8")
        config = pathlib.Path(tmp, "hugo.toml")
        config.write_text('baseURL = "https://example.org/docs/"\n')
        out = io.StringIO()
        with contextlib.redirect_stdout(out):
            code = links.main(site, config)
        return code, out.getvalue()


class CheckDocLinksTest(unittest.TestCase):
    def test_fragments(self):
        target = '<h2 id="doctor">Doctor</h2>'
        for href in ("../b/#doctor", "/docs/b/#doctor", "#here"):
            with self.subTest(href=href):
                code, out = check({
                    "a/index.html": f'<p id="here"><a href="{href}">x</a></p>',
                    "b/index.html": target,
                })
                self.assertEqual(code, 0, out)
        for href in ("../b/#gone", "/docs/b/#gone", "../a/../b/#gone"):
            with self.subTest(href=href):
                code, out = check({
                    "a/index.html": f'<a href="{href}">x</a>',
                    "b/index.html": target,
                })
                self.assertEqual(code, 1)
                self.assertIn(f"a/index.html: {href}: no element with the id gone", out)

    def test_missing_page(self):
        code, out = check({"a/index.html": '<a href="../c/">x</a>'})
        self.assertEqual(code, 1)
        self.assertIn("a/index.html: ../c/: no such page", out)

    def test_other_sites(self):
        code, out = check({"a/index.html": '<a href="https://example.com/x">x</a><a href="/other/">y</a>'})
        self.assertEqual(code, 0, out)


if __name__ == "__main__":
    unittest.main()
