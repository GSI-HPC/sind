#!/usr/bin/env python3
# SPDX-License-Identifier: LGPL-3.0-or-later
"""Tests of check-citation.py: python3 check-citation_test.py"""
import copy
import importlib.util
import pathlib
import unittest

spec = importlib.util.spec_from_file_location(
    "check_citation", pathlib.Path(__file__).with_name("check-citation.py"))
citation = importlib.util.module_from_spec(spec)
spec.loader.exec_module(citation)

AUTHOR = {
    "@id": "https://orcid.org/0000-0000-0000-0000",
    "@type": "Person",
    "givenName": "Ada",
    "familyName": "Lovelace",
}

# CITATION.cff as cffconvert converts it.
CFF = {
    "name": "tool: A tool",
    "author": [dict(AUTHOR, affiliation={
        "@type": "Organization", "legalName": "Lab"})],
    "license": "https://spdx.org/licenses/MIT",
    "codeRepository": "https://example.org/tool",
    "url": "https://example.org/docs",
    "keywords": ["a", "b"],
}

META = {
    "name": "tool",
    "description": "A tool.",
    "author": [dict(AUTHOR, affiliation={
        "@type": "Organization", "name": "Lab"})],
    "maintainer": [AUTHOR],
    "license": "https://spdx.org/licenses/MIT",
    "softwareVersion": "1.2.3",
    "datePublished": "2026-12-01",
    "readme": "https://example.org/tool/README.md",
    "codeRepository": "https://example.org/tool",
    "url": "https://example.org/docs",
    "keywords": ["a", "b"],
}


def keys(cff=None, meta=None):
    """Returns the keys that the check reports for CFF and META with the
    changes cff and meta, where a value of None removes the key."""
    c, m = copy.deepcopy(CFF), copy.deepcopy(META)
    for base, change in ((c, cff or {}), (m, meta or {})):
        for key, value in change.items():
            if value is None:
                base.pop(key, None)
            else:
                base[key] = value
    return [key for key, _ in citation.problems(c, m)]


class CheckCitationTest(unittest.TestCase):
    def test_agree(self):
        self.assertEqual(keys(), [])

    def test_name(self):
        self.assertEqual(keys(cff={"name": "tool"}), [])
        for title in ("tools: A tool", "A tool", ""):
            with self.subTest(title=title):
                self.assertEqual(keys(cff={"name": title}), ["name"])

    def test_required(self):
        for key in citation.REQUIRED:
            with self.subTest(key=key):
                self.assertIn(key, keys(meta={key: None}))

    def test_differences(self):
        for key, value in (
                ("license", "https://spdx.org/licenses/GPL-3.0-only"),
                ("codeRepository", "https://example.org/other"),
                ("url", "https://example.org/other"),
                ("keywords", ["b", "a"])):
            with self.subTest(key=key):
                self.assertEqual(keys(meta={key: value}), [key])

    def test_authors(self):
        other = dict(AUTHOR, **{"@id": "https://orcid.org/1"})
        self.assertEqual(keys(meta={"author": [other]}), ["author"])
        self.assertEqual(keys(meta={"author": META["author"] * 2}),
                         ["author"])
        moved = dict(AUTHOR, affiliation={"name": "Other lab"})
        self.assertEqual(keys(meta={"author": [moved]}), ["author"])

    def test_version_and_date(self):
        self.assertEqual(keys(meta={"softwareVersion": "v1.2.3"}),
                         ["softwareVersion"])
        self.assertEqual(keys(meta={"datePublished": "1 December 2026"}),
                         ["datePublished"])


if __name__ == "__main__":
    unittest.main()
